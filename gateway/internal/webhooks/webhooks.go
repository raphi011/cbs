// Package webhooks sends a tenant's events to the endpoints it registered.
// It reads the tenant's topics, the public one for an endpoint and the
// restricted one for a restricted endpoint, and posts each event as signed
// JSON.
//
// An endpoint gets every event at least once. The events of one stream, an
// endpoint and a message key, go one after another in the order of the
// topic: the next is sent when the endpoint has confirmed the one before. An
// event that fails every attempt is parked and holds its stream back, so the
// order of an account survives a failure; the streams of other keys go on.
// Replay sends a parked stream again from that event. The parked rows are
// the dead-letter queue: there is no dead-letter topic.
package webhooks

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/gateway/internal/relay"
	"github.com/raphi011/cbs/gateway/internal/webhooks/store"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/signing"
	"github.com/raphi011/cbs/platform/tenant"
)

// DefaultSchedule is how long an event waits after each failed attempt: ten
// attempts in about a day, then it is parked.
var DefaultSchedule = []time.Duration{
	10 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute, time.Hour,
	2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 8 * time.Hour,
}

// ParseSchedule reads a schedule as comma-separated durations, each greater
// than 0.
func ParseSchedule(s string) ([]time.Duration, error) {
	var schedule []time.Duration
	for part := range strings.SplitSeq(s, ",") {
		d, err := time.ParseDuration(strings.TrimSpace(part))
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("schedule: %q is not a duration greater than 0", part)
		}
		schedule = append(schedule, d)
	}
	return schedule, nil
}

const (
	DefaultTimeout          = 10 * time.Second
	DefaultWorkers          = 20
	DefaultMetadataInterval = 10 * time.Second
	// DefaultGroup is the consumer group: its offsets are what has a
	// delivery row in the one Gateway database.
	DefaultGroup = "cbs-webhooks"
	// topics are what the relay writes, of every tenant.
	topics = `^cbs\.[0-9a-f-]+\.events(\.restricted)?$`
)

type Config struct {
	Brokers []string
	Group   string // the consumer group, one per Gateway database
	// Wrapper unwraps the endpoints' signing keys.
	Wrapper signing.Wrapper
	Clock   clock.Clock
	// AllowPrivate lifts the rule that an endpoint is https at a public
	// address. For dev and tests.
	AllowPrivate bool
	// Schedule is the wait after each failed attempt of an event; it has one
	// attempt more than waits. River looks for waiting jobs every five
	// seconds, so a shorter wait is that long at worst.
	Schedule []time.Duration
	Timeout  time.Duration // of one attempt
	Workers  int           // attempts at a time, over all tenants
	// MetadataInterval is how often the broker is asked for new topics: a
	// new tenant's events wait that long at worst.
	MetadataInterval time.Duration
}

// Queue is the deliveries in the Gateway's database, and what staff do to
// them.
type Queue struct {
	router  *tenant.Router
	river   *river.Client[pgx.Tx]
	wrapper signing.Wrapper // of the endpoints' signing keys
}

// deliver sends one event to one endpoint. A stream has at most one such
// job at a time, for its head.
type deliver struct {
	TenantID   id.ID `json:"tenant_id"`
	EndpointID id.ID `json:"endpoint_id"`
	EventID    id.ID `json:"event_id"`
	// Replay makes the job of a replay another job than the one that parked
	// the event: River may still count that one as running.
	Replay string `json:"replay,omitempty"`
}

func (deliver) Kind() string { return "webhook_deliver" }

// One job per event and endpoint at a time; one that ended does not count.
func (deliver) InsertOpts() river.InsertOpts {
	return river.InsertOpts{UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateScheduled,
		rivertype.JobStateRetryable,
	}}}
}

// Open returns the queue for staff commands: it runs no jobs.
func Open(pool *pgxpool.Pool, wrapper signing.Wrapper) (*Queue, error) {
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{Logger: slog.Default()})
	if err != nil {
		return nil, err
	}
	return &Queue{router: &tenant.Router{Default: pool}, river: client, wrapper: wrapper}, nil
}

// Endpoint is where a tenant's events are sent to.
type Endpoint struct {
	ID         id.ID
	URL        string
	Restricted bool
	Disabled   bool
	// The endpoint's own key signs its deliveries; this is its public half.
	KeyID     string
	PublicKey ed25519.PublicKey
}

// AddEndpoint registers an endpoint and makes its signing key, which is
// stored wrapped. It gets the events that are read from the topic from now
// on.
func (q *Queue) AddEndpoint(ctx context.Context, c clock.Clock, tenantID id.ID, url string, restricted, allowPrivate bool) (Endpoint, error) {
	if err := checkURL(url, allowPrivate); err != nil {
		return Endpoint{}, err
	}
	e := Endpoint{ID: id.New(c), URL: url, Restricted: restricted}
	signer, wrapped, err := q.wrapper.NewKey(keyOwner(tenantID, e.ID))
	if err != nil {
		return Endpoint{}, fmt.Errorf("webhooks: the endpoint's key: %w", err)
	}
	e.KeyID, e.PublicKey = signer.KeyID(), signer.Public()
	return e, q.router.InTx(tenant.With(ctx, tenantID), func(tx pgx.Tx) error {
		return store.New(tx).InsertEndpoint(ctx, store.InsertEndpointParams{
			TenantID: tenantID, EndpointID: e.ID, Url: url, Restricted: restricted, KeyID: e.KeyID, PublicKey: e.PublicKey, SigningKey: wrapped,
		})
	})
}

// keyOwner binds a wrapped signing key to its endpoint: copied to another
// row, it does not unwrap.
func keyOwner(tenantID, endpointID id.ID) []byte {
	return []byte(tenantID.String() + "/" + endpointID.String())
}

func (q *Queue) Endpoints(ctx context.Context, tenantID id.ID) (endpoints []Endpoint, err error) {
	err = q.router.InTx(tenant.With(ctx, tenantID), func(tx pgx.Tx) error {
		rows, err := store.New(tx).ListEndpoints(ctx, tenantID)
		for _, r := range rows {
			endpoints = append(endpoints, Endpoint{
				ID: r.EndpointID, URL: r.Url, Restricted: r.Restricted, Disabled: r.Status != "active", KeyID: r.KeyID, PublicKey: r.PublicKey,
			})
		}
		return err
	})
	return endpoints, err
}

// ErrNotFound says that the tenant has no such active endpoint, or no such
// parked stream.
var ErrNotFound = errors.New("webhooks: not found")

// DisableEndpoint ends an endpoint for good. The events it was still owed
// are dropped, and it gets none from now on.
func (q *Queue) DisableEndpoint(ctx context.Context, tenantID, endpointID id.ID) error {
	return q.router.InTx(tenant.With(ctx, tenantID), func(tx pgx.Tx) error {
		s := store.New(tx)
		n, err := s.DisableEndpoint(ctx, store.DisableEndpointParams{TenantID: tenantID, EndpointID: endpointID})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		_, err = s.DeleteOpenDeliveries(ctx, store.DeleteOpenDeliveriesParams{TenantID: tenantID, EndpointID: endpointID})
		return err
	})
}

// Parked is a stream that waits for a replay: the event that failed, and how
// many wait behind it.
type Parked struct {
	EndpointID id.ID
	StreamKey  string
	EventID    id.ID
	EventType  string
	Attempts   int
	LastError  string
	ReceivedAt time.Time
	Waiting    int64
}

func (q *Queue) Parked(ctx context.Context, tenantID id.ID) (parked []Parked, err error) {
	err = q.router.InTx(tenant.With(ctx, tenantID), func(tx pgx.Tx) error {
		rows, err := store.New(tx).ListParked(ctx, tenantID)
		for _, r := range rows {
			p := Parked{EndpointID: r.EndpointID, StreamKey: r.StreamKey, EventID: r.EventID, EventType: r.EventType,
				Attempts: int(r.Attempts), ReceivedAt: r.ReceivedAt.Time, Waiting: r.Waiting}
			if r.LastError != nil {
				p.LastError = *r.LastError
			}
			parked = append(parked, p)
		}
		return err
	})
	return parked, err
}

// Replay sends a stream again from its head: a parked event gets its
// attempts anew, and the events behind it follow in order. It also starts a
// stream whose job was lost. On a stream that is under way it changes
// nothing.
func (q *Queue) Replay(ctx context.Context, c clock.Clock, tenantID, endpointID id.ID, streamKey string) error {
	return q.router.InTx(tenant.With(ctx, tenantID), func(tx pgx.Tx) error {
		s := store.New(tx)
		if err := s.LockStream(ctx, store.LockStreamParams{TenantID: tenantID, EndpointID: endpointID, StreamKey: streamKey}); err != nil {
			return err
		}
		unparked, err := s.Unpark(ctx, store.UnparkParams{TenantID: tenantID, EndpointID: endpointID, StreamKey: streamKey})
		if err != nil {
			return err
		}
		replay := ""
		if unparked > 0 {
			replay = id.New(c).String()
		}
		started, err := q.startHead(ctx, tx, tenantID, endpointID, streamKey, nil, replay)
		if err == nil && !started {
			return ErrNotFound
		}
		return err
	})
}

// startHead inserts the job of the stream's head, if it has one that is
// pending; with only, if that event is the head. The caller holds the
// stream lock.
func (q *Queue) startHead(ctx context.Context, tx pgx.Tx, tenantID, endpointID id.ID, streamKey string, only *id.ID, replay string) (bool, error) {
	head, err := store.New(tx).Head(ctx, store.HeadParams{TenantID: tenantID, EndpointID: endpointID, StreamKey: streamKey})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || head.Status != "pending" || (only != nil && *only != head.EventID) {
		return false, err
	}
	_, err = q.river.InsertTx(ctx, tx, deliver{TenantID: tenantID, EndpointID: endpointID, EventID: head.EventID, Replay: replay}, nil)
	return err == nil, err
}

type service struct {
	Queue
	cfg      Config
	sender   *sender
	signers  sync.Map // endpoint id to its signing.KeySigner
	attempts metric.Int64Counter
}

// Run reads the topics and sends until ctx ends. It waits for a broker that
// is away; a failure of its own database ends it.
func Run(ctx context.Context, pool *pgxpool.Pool, cfg Config) error {
	if cfg.Clock == nil {
		return errors.New("webhooks: no clock")
	}
	if cfg.Schedule == nil {
		cfg.Schedule = DefaultSchedule
	}
	if cfg.Group == "" {
		cfg.Group = DefaultGroup
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.Workers == 0 {
		cfg.Workers = DefaultWorkers
	}
	if cfg.MetadataInterval == 0 {
		cfg.MetadataInterval = DefaultMetadataInterval
	}
	s := &service{cfg: cfg, sender: newSender(cfg.Clock, cfg.Timeout, cfg.AllowPrivate)}
	s.router, s.wrapper = &tenant.Router{Default: pool}, cfg.Wrapper
	var err error
	s.attempts, err = otel.Meter("github.com/raphi011/cbs/gateway").Int64Counter("gateway.webhooks.attempts",
		metric.WithDescription("Attempts to send an event to an endpoint, by outcome: delivered, failed (it is tried again) or parked (its stream waits for a replay)."))
	if err != nil {
		return err
	}

	workers := river.NewWorkers()
	river.AddWorker(workers, river.WorkFunc(s.work))
	s.river, err = river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues:  map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: cfg.Workers}},
		Workers: workers,
		Logger:  slog.Default(),
		// An attempt is two short transactions around one request. A job
		// that a killed process left running is taken up again after this
		// long, not after River's hour: its stream waits meanwhile.
		JobTimeout: 3 * cfg.Timeout, RescueStuckJobsAfter: 6 * cfg.Timeout,
	})
	if err != nil {
		return err
	}
	// Not the caller's context: cancelling it would cut the attempts under way.
	if err := s.river.Start(context.WithoutCancel(ctx)); err != nil {
		return err
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*cfg.Timeout)
		defer cancel()
		if err := s.river.Stop(stop); err != nil {
			slog.ErrorContext(ctx, "webhooks: stop the jobs", "error", err)
		}
	}()

	kafka, err := kgo.NewClient(
		kgo.SeedBrokers(cfg.Brokers...),
		kgo.ConsumerGroup(cfg.Group),
		kgo.ConsumeRegex(), kgo.ConsumeTopics(topics),
		// A tenant's topics are new to the group with its first event.
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		// An offset is committed once its event has its delivery rows.
		kgo.DisableAutoCommit(),
		kgo.MetadataMaxAge(cfg.MetadataInterval), kgo.MetadataMinAge(cfg.MetadataInterval),
	)
	if err != nil {
		return err
	}
	defer kafka.Close()
	for {
		fetches := kafka.PollFetches(ctx)
		if ctx.Err() != nil {
			return nil
		}
		// The client tries again by itself: a broker that is away is waited for.
		fetches.EachError(func(topic string, partition int32, err error) {
			slog.WarnContext(ctx, "webhooks: read the topic", "topic", topic, "partition", partition, "error", err)
		})
		var failed error
		fetches.EachRecord(func(r *kgo.Record) {
			if failed == nil {
				failed = s.receive(ctx, r)
			}
		})
		if failed != nil {
			if ctx.Err() != nil {
				return nil
			}
			return failed
		}
		if err := kafka.CommitUncommittedOffsets(ctx); err != nil && ctx.Err() == nil {
			// Read again after a restart: an event that has its row is not added twice.
			slog.WarnContext(ctx, "webhooks: commit the offsets", "error", err)
		}
	}
}

// receive gives one event of a topic a delivery for each endpoint it is
// for, and starts the stream if the event is its head.
func (s *service) receive(ctx context.Context, r *kgo.Record) error {
	var e eventsv1.Event
	refuse := func(why string) error {
		// Nothing to deliver and no one to park it for: it is skipped.
		slog.ErrorContext(ctx, "webhooks: skipped a message that is not an event of its topic", "topic", r.Topic, "partition", r.Partition, "offset", r.Offset, "reason", why)
		return nil
	}
	if err := proto.Unmarshal(r.Value, &e); err != nil {
		return refuse(err.Error())
	}
	tenantID, err := id.Parse(e.TenantId)
	if err != nil {
		return refuse("tenant id: " + err.Error())
	}
	eventID, err := id.Parse(e.EventId)
	if err != nil {
		return refuse("event id: " + err.Error())
	}
	// An event goes to its own tenant's endpoints, whatever topic it is on.
	public, restricted := relay.Topics(tenantID.String())
	if r.Topic != public && r.Topic != restricted {
		return refuse("the event of tenant " + tenantID.String())
	}
	streamKey := string(r.Key)
	ctx = tenant.With(ctx, tenantID)
	return s.router.InTx(ctx, func(tx pgx.Tx) error {
		q := store.New(tx)
		endpoints, err := q.ActiveEndpoints(ctx, store.ActiveEndpointsParams{TenantID: tenantID, Restricted: r.Topic == restricted})
		if err != nil {
			return err
		}
		for _, endpointID := range endpoints {
			if err := q.LockStream(ctx, store.LockStreamParams{TenantID: tenantID, EndpointID: endpointID, StreamKey: streamKey}); err != nil {
				return err
			}
			n, err := q.InsertDelivery(ctx, store.InsertDeliveryParams{
				TenantID: tenantID, EndpointID: endpointID, EventID: eventID, StreamKey: streamKey, EventType: e.Type, Event: r.Value,
			})
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			if _, err := s.startHead(ctx, tx, tenantID, endpointID, streamKey, &eventID, ""); err != nil {
				return err
			}
		}
		return nil
	})
}

// work sends the event of a job if it is the head of its stream, and then
// starts the next one.
func (s *service) work(ctx context.Context, job *river.Job[deliver]) error {
	a := job.Args
	ctx = tenant.With(ctx, a.TenantID)
	key := store.GetDeliveryParams{TenantID: a.TenantID, EndpointID: a.EndpointID, EventID: a.EventID}
	var d store.WebhookDelivery
	var url string
	var wrapped []byte
	err := s.router.InTx(ctx, func(tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if d, err = q.GetDelivery(ctx, key); errors.Is(err, pgx.ErrNoRows) || (err == nil && d.Status != "pending") {
			return nil // dropped with its endpoint, delivered by an earlier run of this job, or parked
		} else if err != nil {
			return err
		}
		endpoint, err := q.GetEndpoint(ctx, store.GetEndpointParams{TenantID: a.TenantID, EndpointID: a.EndpointID})
		if err != nil {
			return err
		}
		head, err := q.Head(ctx, store.HeadParams{TenantID: a.TenantID, EndpointID: a.EndpointID, StreamKey: d.StreamKey})
		if err != nil {
			return err
		}
		if endpoint.Status == "active" && head.EventID == a.EventID {
			url, wrapped = endpoint.Url, endpoint.SigningKey
		}
		return nil
	})
	if err != nil || url == "" {
		return err
	}
	// The endpoint's key is unwrapped once per process: deliveries are too
	// many to ask the key management service for each (ch. 6).
	signer, known := s.signers.Load(a.EndpointID)
	if !known {
		unwrapped, err := s.wrapper.Unwrap(wrapped, keyOwner(a.TenantID, a.EndpointID))
		if err != nil {
			return fmt.Errorf("webhooks: endpoint %s: %w", a.EndpointID, err)
		}
		signer, _ = s.signers.LoadOrStore(a.EndpointID, unwrapped)
	}

	sendErr := s.sender.send(ctx, signer.(signing.KeySigner), url, a.EventID, d.Event)
	outcome, wait, dropped := "delivered", time.Duration(0), false
	err = s.router.InTx(ctx, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.LockStream(ctx, store.LockStreamParams{TenantID: a.TenantID, EndpointID: a.EndpointID, StreamKey: d.StreamKey}); err != nil {
			return err
		}
		if sendErr == nil {
			if n, err := q.MarkDelivered(ctx, store.MarkDeliveredParams(key)); err != nil || n == 0 {
				return err
			}
			_, err := s.startHead(ctx, tx, a.TenantID, a.EndpointID, d.StreamKey, nil, "")
			return err
		}
		failure, err := q.RecordFailure(ctx, store.RecordFailureParams{
			TenantID: a.TenantID, EndpointID: a.EndpointID, EventID: a.EventID,
			Error: truncate(sendErr.Error(), 500), MaxAttempts: int32(len(s.cfg.Schedule) + 1),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			// Dropped with its endpoint meanwhile: the attempt failed, and
			// there is no other.
			outcome, dropped = "failed", true
			return nil
		}
		if err != nil {
			return err
		}
		if outcome = "parked"; failure.Status == "pending" {
			outcome, wait = "failed", s.cfg.Schedule[failure.Attempts-1]
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.attempts.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
	switch outcome {
	case "parked":
		slog.ErrorContext(ctx, "webhooks: parked a stream", "tenant_id", a.TenantID, "endpoint_id", a.EndpointID, "stream_key", d.StreamKey, "event_id", a.EventID, "error", sendErr)
	case "failed":
		if !dropped {
			return river.JobSnooze(wait)
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "")
	}
	return s
}
