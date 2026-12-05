// Package simrail is the adapter of the simulated rail: a scheme that
// exists in this process only, for dev and tests. It turns the scheme's
// messages into generic commands at Core, which knows no rail: the adapter
// resolves the identifier and decides whether a payment is booked, sent
// back or held in suspense.
//
// A message becomes a row and a job in one transaction; the job calls Core.
// Core being away is a retry of the job. Every call has a key made of the
// step and the payment's reference, so a retry, a second delivery and a
// crash between Core's answer and the row all end in one booking.
//
// The rail is in one asset and settles for one entity. Its type codes and
// the internal accounts behind them are the tenant's posting rules.
package simrail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	gatewayv1 "github.com/raphi011/cbs/api/gen/cbs/gateway/v1"
	"github.com/raphi011/cbs/api/gen/cbs/gateway/v1/gatewayv1connect"
	"github.com/raphi011/cbs/gateway/internal/adapters/simrail/store"
	"github.com/raphi011/cbs/gateway/internal/identcache"
	"github.com/raphi011/cbs/gateway/internal/outbox"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
	"github.com/raphi011/cbs/platform/telemetry"
	"github.com/raphi011/cbs/platform/tenant"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The type codes the rail books with: the tenant has a posting rule for
// each, and Core's allow-list gives the Gateway their prefix.
const (
	TypeCredit    = "SIMRAIL_CREDIT"
	TypeDebit     = "SIMRAIL_DEBIT"
	TypeReturn    = "SIMRAIL_RETURN"
	TypeSettleIn  = "SIMRAIL_SETTLE_IN"
	TypeSettleOut = "SIMRAIL_SETTLE_OUT"
	typeSuspense  = "SIMRAIL_SUSPENSE_" // and the reason in capitals
)

const (
	DefaultGroup            = "cbs-simrail"
	DefaultWorkers          = 10
	DefaultMetadataInterval = 10 * time.Second
	DefaultStepRetry        = 2 * time.Second
	DefaultStepWaits        = 1800 // an hour of DefaultStepRetry
	// queue keeps the rail's jobs apart from the webhooks' in the one
	// Gateway database.
	queue        = "simrail"
	publicTopics = `^cbs\.[0-9a-f-]+\.events$`
	maxMessages  = 1000
	maxText      = 255 // of a field Core stores with the payment
	maxRef       = 100
	typeIBAN     = "iban"
	in, out      = "in", "out"
)

// The verdicts that hold a payment in suspense; every other one sends it
// back. They are Core's suspense reasons.
const (
	unknownAccount = "unknown_account"
	closedAccount  = "closed_account"
)

var suspenseReasons = map[string]corev1.SuspenseReason{
	unknownAccount: corev1.SuspenseReason_SUSPENSE_REASON_UNKNOWN_ACCOUNT,
	closedAccount:  corev1.SuspenseReason_SUSPENSE_REASON_CLOSED_ACCOUNT,
}

type Config struct {
	Addr    string // listen address; loopback only: the listener has no credential
	Brokers []string
	Group   string // the consumer group, one per Gateway database
	Core    corev1connect.CoreServiceClient
	Asset   string // the code of the rail's asset
	Entity  string // the code of the entity the rail settles for
	Clock   clock.Clock
	Workers int
	// StepRetry is how long a message waits for the one it follows before
	// it looks again, StepWaits how often; then it is dropped and logged.
	StepRetry time.Duration
	StepWaits int
	CacheTTL  time.Duration
	// MetadataInterval is how often the broker is asked for new topics.
	MetadataInterval time.Duration
}

// step is one message of the scheme, or one event of Core, to work on.
type step struct {
	TenantID id.ID  `json:"tenant_id"`
	Step     string `json:"step"` // in, hold, accept, undo, cleared, settle
	Ref      string `json:"ref"`  // of the payment; the cycle of a settle
	// Of cleared: what Core's event says.
	ItemID     string `json:"item_id,omitempty"`
	Resolution string `json:"resolution,omitempty"`
	AccountID  string `json:"account_id,omitempty"`
}

func (step) Kind() string                 { return "simrail_step" }
func (step) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: queue} }

var (
	// errWait: the step follows one that has not been worked yet.
	errWait = errors.New("simrail: the step before this one is not done")
	// errMoved: another step moved the payment since this one read it.
	errMoved = errors.New("simrail: the payment was moved meanwhile")
)

type service struct {
	cfg    Config
	router *tenant.Router
	river  *river.Client[pgx.Tx]
	cache  *identcache.Cache
	// entities holds, per tenant, the id of the entity the rail settles for.
	entities sync.Map
}

// Run serves the simulated scheme and works its messages until ctx ends.
func Run(ctx context.Context, pool *pgxpool.Pool, cfg Config) error {
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return fmt.Errorf("simrail: listen address: %w", err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("simrail: listen address %q is not a loopback address", cfg.Addr)
	}
	if cfg.Core == nil || cfg.Clock == nil || cfg.Asset == "" || cfg.Entity == "" {
		return errors.New("simrail: Core, the clock, the asset and the entity must be set")
	}
	if cfg.Group == "" {
		cfg.Group = DefaultGroup
	}
	if cfg.Workers == 0 {
		cfg.Workers = DefaultWorkers
	}
	if cfg.StepRetry == 0 {
		cfg.StepRetry = DefaultStepRetry
	}
	if cfg.StepWaits == 0 {
		cfg.StepWaits = DefaultStepWaits
	}
	if cfg.MetadataInterval == 0 {
		cfg.MetadataInterval = DefaultMetadataInterval
	}
	s := &service{cfg: cfg, router: &tenant.Router{Default: pool}, cache: identcache.New(cfg.Clock, cfg.CacheTTL)}

	workers := river.NewWorkers()
	river.AddWorker(workers, river.WorkFunc(s.work))
	s.river, err = river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues: map[string]river.QueueConfig{queue: {MaxWorkers: cfg.Workers}}, Workers: workers, Logger: slog.Default(),
	})
	if err != nil {
		return err
	}
	// Not the caller's context: cancelling it would cut the calls under way.
	if err := s.river.Start(context.WithoutCancel(ctx)); err != nil {
		return err
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := s.river.Stop(stop); err != nil {
			slog.ErrorContext(ctx, "simrail: stop the jobs", "error", err)
		}
	}()

	mux := http.NewServeMux()
	path, handler := gatewayv1connect.NewSimRailServiceHandler(s, connect.WithInterceptors(telemetry.Interceptor()), connect.WithReadMaxBytes(4<<20))
	mux.Handle(path, handler)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Protocols: protocols, ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The header is trusted: the scheme is this machine.
		tenantID, err := tenant.HeaderResolver{}.Resolve(r)
		if err != nil {
			http.Error(w, "no tenant", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r.WithContext(tenant.With(r.Context(), tenantID)))
	})}
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "simrail: serving", "addr", listener.Addr().String(), "asset", cfg.Asset, "entity", cfg.Entity)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failed := make(chan error, 3)
	go func() { failed <- server.Serve(listener) }()
	go func() { failed <- s.cache.Run(ctx, cfg.Brokers, cfg.MetadataInterval) }()
	go func() { failed <- s.consume(ctx) }()
	err = <-failed
	if ctx.Err() != nil {
		err = nil
	}
	cancel()
	grace, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	return errors.Join(err, server.Shutdown(grace))
}

// consume gives every suspense.item_cleared a job: an item of one of the
// rail's payments was applied or sent back by staff.
func (s *service) consume(ctx context.Context) error {
	kafka, err := kgo.NewClient(
		kgo.SeedBrokers(s.cfg.Brokers...),
		kgo.ConsumerGroup(s.cfg.Group),
		kgo.ConsumeRegex(), kgo.ConsumeTopics(publicTopics),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		// An offset is committed once its event has its job.
		kgo.DisableAutoCommit(),
		kgo.MetadataMaxAge(s.cfg.MetadataInterval), kgo.MetadataMinAge(s.cfg.MetadataInterval),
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
		fetches.EachError(func(topic string, partition int32, err error) {
			slog.WarnContext(ctx, "simrail: read the topic", "topic", topic, "partition", partition, "error", err)
		})
		var jobs []river.InsertManyParams
		fetches.EachRecord(func(r *kgo.Record) {
			var e eventsv1.Event
			if proto.Unmarshal(r.Value, &e) != nil {
				return
			}
			cleared := e.GetSuspenseItemCleared()
			tenantID, err := id.Parse(e.TenantId)
			if cleared == nil || err != nil || cleared.EndToEndRef == "" {
				return
			}
			jobs = append(jobs, river.InsertManyParams{Args: step{
				TenantID: tenantID, Step: "cleared", Ref: cleared.EndToEndRef,
				ItemID: cleared.ItemId, Resolution: cleared.Resolution, AccountID: cleared.AccountId,
			}})
		})
		if len(jobs) > 0 {
			if _, err := s.river.InsertMany(ctx, jobs); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
		if err := kafka.CommitUncommittedOffsets(ctx); err != nil && ctx.Err() == nil {
			// Read again after a restart: a second job for an event finds its payment moved on.
			slog.WarnContext(ctx, "simrail: commit the offsets", "error", err)
		}
	}
}

func invalid(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
}

// payment checks what a message says of a payment, in or out.
func payment(ref, identifierType, identifier, amount, name, text string) (money.Amount, string, error) {
	a, err := money.Parse(amount)
	switch {
	case ref == "" || len(ref) > maxRef:
		return a, "", invalid("ref: must have 1 to %d bytes", maxRef)
	case err != nil || a.Sign() <= 0:
		return a, "", invalid("amount of %s: must be an integer greater than 0", ref)
	case identifier == "" || len(identifier) > maxText || len(identifierType) > maxText || len(name) > maxText || len(text) > maxText:
		return a, "", invalid("payment %s: the identifier must be set, and a text has at most %d bytes", ref, maxText)
	}
	if identifierType == "" {
		identifierType = typeIBAN
	}
	return a, identifierType, nil
}

func (s *service) Deliver(ctx context.Context, req *connect.Request[gatewayv1.DeliverRequest]) (*connect.Response[gatewayv1.DeliverResponse], error) {
	tenantID, _ := tenant.From(ctx)
	messages := req.Msg.Messages
	if len(messages) == 0 || len(messages) > maxMessages {
		return nil, invalid("messages: 1 to %d", maxMessages)
	}
	// The file is taken whole or not at all.
	var payments []store.InsertPaymentParams
	var steps []step
	for i, m := range messages {
		switch k := m.Kind.(type) {
		case *gatewayv1.RailMessage_PaymentIn:
			p := k.PaymentIn
			amount, typ, err := payment(p.GetRef(), p.GetIdentifierType(), p.GetIdentifier(), p.GetAmount(), p.GetCounterpartyName(), p.GetReferenceText())
			if err != nil {
				return nil, err
			}
			payments = append(payments, store.InsertPaymentParams{
				TenantID: tenantID, Ref: p.Ref, Direction: in, Status: "received", Amount: amount,
				IdentifierType: &typ, Identifier: &p.Identifier, CounterpartyName: &p.CounterpartyName, ReferenceText: &p.ReferenceText,
			})
			continue
		case *gatewayv1.RailMessage_Accept:
			steps = append(steps, step{Step: "accept", Ref: k.Accept.GetRef()})
		case *gatewayv1.RailMessage_Reject:
			steps = append(steps, step{Step: "undo", Ref: k.Reject.GetRef()})
		case *gatewayv1.RailMessage_Return:
			steps = append(steps, step{Step: "undo", Ref: k.Return.GetRef()})
		case *gatewayv1.RailMessage_Settle:
			steps = append(steps, step{Step: "settle", Ref: k.Settle.GetCycle()})
		default:
			return nil, invalid("message %d: no kind", i)
		}
		if ref := steps[len(steps)-1].Ref; ref == "" || len(ref) > maxRef {
			return nil, invalid("message %d: the reference must have 1 to %d bytes", i, maxRef)
		}
	}
	entityID := ""
	if len(payments) > 0 {
		var err error
		if entityID, err = s.entity(ctx, tenantID); err != nil {
			return nil, internal(ctx, err)
		}
	}
	resp := &gatewayv1.DeliverResponse{}
	err := s.router.InTx(ctx, func(tx pgx.Tx) error {
		resp.Duplicates = 0
		for _, p := range payments {
			added, err := s.add(ctx, tx, p, "in", entityID)
			if err != nil {
				return err
			}
			if !added {
				resp.Duplicates++
			}
		}
		for _, st := range steps {
			st.TenantID = tenantID
			if _, err := s.river.InsertTx(ctx, tx, st, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, internal(ctx, err)
	}
	return connect.NewResponse(resp), nil
}

// add stores a payment and the job of its first step, unless the rail has
// the reference already. entityID is for the event of one that came in.
func (s *service) add(ctx context.Context, tx pgx.Tx, p store.InsertPaymentParams, first, entityID string) (bool, error) {
	n, err := store.New(tx).InsertPayment(ctx, p)
	if err != nil || n == 0 {
		return false, err
	}
	if p.Direction == in {
		err := s.emit(ctx, tx, p.TenantID, p.Ref, entityID, func(e *eventsv1.Event) {
			e.Payload = &eventsv1.Event_PaymentReceived{PaymentReceived: &eventsv1.PaymentReceived{
				Rail: rail, Ref: p.Ref, AssetCode: s.cfg.Asset, Amount: p.Amount.String(), IdentifierType: text(p.IdentifierType),
				Identifier: text(p.Identifier), CounterpartyName: text(p.CounterpartyName), ReferenceText: text(p.ReferenceText),
			}}
		})
		if err != nil {
			return false, err
		}
	}
	_, err = s.river.InsertTx(ctx, tx, step{TenantID: p.TenantID, Step: first, Ref: p.Ref}, nil)
	return true, err
}

// rail names the adapter in its events.
const rail = "simrail"

// emit writes a fact about a payment to the Gateway's outbox, in the
// transaction that changes the payment. Its events are keyed by the
// payment and carry its reference as the correlation id, as the commands
// the rail sends Core do.
func (s *service) emit(ctx context.Context, tx pgx.Tx, tenantID id.ID, ref, entityID string, payload func(*eventsv1.Event)) error {
	return outbox.Append(ctx, tx, s.cfg.Clock, tenantID, rail+":"+ref, "gateway:"+rail, ref, func(e *eventsv1.Event) {
		e.EntityId = entityID
		payload(e)
	})
}

// entity is the id of the entity the rail settles for, for its events. The
// rail is given the code; Core knows the id, which never changes, so it is
// asked once per tenant and process. Until it has answered, a payment of
// that tenant is not taken: the scheme sends it again.
func (s *service) entity(ctx context.Context, tenantID id.ID) (string, error) {
	if known, ok := s.entities.Load(tenantID); ok {
		return known.(string), nil
	}
	resp, err := s.cfg.Core.ListEntities(tenant.With(ctx, tenantID), connect.NewRequest(&corev1.ListEntitiesRequest{}))
	if err != nil {
		return "", fmt.Errorf("simrail: the entity %s: %w", s.cfg.Entity, err)
	}
	for _, e := range resp.Msg.GetEntities() {
		if e.GetCode() == s.cfg.Entity && e.GetEntityId() != "" {
			s.entities.Store(tenantID, e.GetEntityId())
			return e.GetEntityId(), nil
		}
	}
	return "", fmt.Errorf("simrail: the tenant %s has no entity %s", tenantID, s.cfg.Entity)
}

func (s *service) SendPayment(ctx context.Context, req *connect.Request[gatewayv1.SendPaymentRequest]) (*connect.Response[gatewayv1.SendPaymentResponse], error) {
	tenantID, _ := tenant.From(ctx)
	m := req.Msg
	amount, typ, err := payment(m.GetRef(), m.GetIdentifierType(), m.GetIdentifier(), m.GetAmount(), m.GetCounterpartyName(), m.GetReferenceText())
	if err != nil {
		return nil, err
	}
	resp := &gatewayv1.SendPaymentResponse{}
	err = s.router.InTx(ctx, func(tx pgx.Tx) error {
		added, err := s.add(ctx, tx, store.InsertPaymentParams{
			TenantID: tenantID, Ref: m.Ref, Direction: out, Status: "requested", Amount: amount,
			IdentifierType: &typ, Identifier: &m.Identifier, CounterpartyName: &m.CounterpartyName, ReferenceText: &m.ReferenceText,
		}, "hold", "") // one the bank sends has no event here
		resp.Duplicate = !added
		return err
	})
	if err != nil {
		return nil, internal(ctx, err)
	}
	return connect.NewResponse(resp), nil
}

func (s *service) GetPayment(ctx context.Context, req *connect.Request[gatewayv1.GetPaymentRequest]) (*connect.Response[gatewayv1.GetPaymentResponse], error) {
	tenantID, _ := tenant.From(ctx)
	p, err := s.payment(ctx, tenantID, req.Msg.GetRef())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("payment not found"))
	}
	if err != nil {
		return nil, internal(ctx, err)
	}
	resp := &gatewayv1.GetPaymentResponse{Direction: p.Direction, Status: p.Status, Reason: p.Reason, Amount: p.Amount.String()}
	if p.AccountID != nil {
		resp.AccountId = p.AccountID.String()
	}
	if p.SuspenseItemID != nil {
		resp.SuspenseItemId = p.SuspenseItemID.String()
	}
	return connect.NewResponse(resp), nil
}

func internal(ctx context.Context, err error) error {
	slog.ErrorContext(ctx, "simrail: request failed", "error", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func (s *service) payment(ctx context.Context, tenantID id.ID, ref string) (p store.SimrailPayment, err error) {
	err = s.router.InTx(ctx, func(tx pgx.Tx) error {
		p, err = store.New(tx).GetPayment(ctx, store.GetPaymentParams{TenantID: tenantID, Ref: ref})
		return err
	})
	return p, err
}

// work does one step. A step whose payment is not as far as the step needs
// waits and looks again: the scheme's messages come in any order.
func (s *service) work(ctx context.Context, job *river.Job[step]) error {
	a := job.Args
	ctx = tenant.With(ctx, a.TenantID)
	var err error
	if a.Step == "settle" {
		err = s.settle(ctx, a.TenantID, a.Ref)
	} else {
		var p store.SimrailPayment
		p, err = s.payment(ctx, a.TenantID, a.Ref)
		switch {
		case errors.Is(err, pgx.ErrNoRows) && a.Step == "cleared":
			return nil // an item of another rail, or of none
		case errors.Is(err, pgx.ErrNoRows):
			err = errWait
		case err != nil:
		case a.Step == "in":
			err = s.in(ctx, p)
		case a.Step == "hold":
			err = s.hold(ctx, p)
		case a.Step == "accept":
			err = s.accept(ctx, p)
		case a.Step == "undo":
			err = s.undo(ctx, p)
		case a.Step == "cleared":
			err = s.cleared(ctx, p, a)
		default:
			err = river.JobCancel(fmt.Errorf("simrail: unknown step %q", a.Step))
		}
	}
	if !errors.Is(err, errWait) {
		return err
	}
	var waited struct {
		Snoozes int `json:"snoozes"` // River counts them
	}
	_ = json.Unmarshal(job.Metadata, &waited)
	if waited.Snoozes >= s.cfg.StepWaits {
		slog.ErrorContext(ctx, "simrail: dropped a message whose payment never came as far as it needs", "tenant_id", a.TenantID, "step", a.Step, "ref", a.Ref)
		return river.JobCancel(err)
	}
	return river.JobSnooze(s.cfg.StepRetry)
}

// meta stamps a step with the time of the attempt (G197).
func (s *service) meta(step, ref string) *corev1.CommandMeta {
	return &corev1.CommandMeta{IdempotencyKey: "simrail:" + step + ":" + ref, CorrelationId: ref, IssuedAt: timestamppb.New(s.cfg.Clock.Now())}
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// advance moves the payment on from the status the step read, with the
// posting on the settlement account that the step booked, if it did: leg
// says which way. A payment that another step moved meanwhile stays, and
// the step is done again from what it reads then.
func (s *service) advance(ctx context.Context, p store.SimrailPayment, to store.AdvanceParams, leg string) error {
	to.TenantID, to.Ref, to.FromStatus = p.TenantID, p.Ref, p.Status
	// The payment goes back the way it came: one the rail delivered is
	// not taken, or returned out of suspense; one the bank sent comes
	// back after its capture.
	back, entityID := to.Status == "returned" || (p.Direction == in && to.Status == "rejected"), ""
	if back {
		var err error
		if entityID, err = s.entity(ctx, p.TenantID); err != nil {
			return err
		}
	}
	return s.router.InTx(ctx, func(tx pgx.Tx) error {
		q := store.New(tx)
		n, err := q.Advance(ctx, to)
		if err != nil {
			return err
		}
		if n == 0 {
			return errMoved
		}
		if back {
			err := s.emit(ctx, tx, p.TenantID, p.Ref, entityID, func(e *eventsv1.Event) {
				returned := &eventsv1.PaymentReturned{Rail: rail, Ref: p.Ref, Direction: p.Direction, AssetCode: s.cfg.Asset, Amount: p.Amount.String(), Reason: to.Reason}
				if to.Status == "returned" && p.AccountID != nil {
					returned.AccountId = p.AccountID.String()
				}
				e.Payload = &eventsv1.Event_PaymentReturned{PaymentReturned: returned}
			})
			if err != nil {
				return err
			}
		}
		if leg == "" {
			return nil
		}
		return q.InsertLeg(ctx, store.InsertLegParams{TenantID: p.TenantID, Ref: p.Ref, Step: to.Status, Direction: leg, Amount: p.Amount})
	})
}

// resolve asks what the identifier of a payment names. With an empty
// verdict it is the entry's account, which is active and of the rail's
// asset and entity. A suspense reason as the verdict: the money is the
// bank's to hold. Any other verdict: the payment goes back.
//
// Only credit reads the cache, and only what a credit can be booked on is
// kept there. Core checks the account's status again with the booking, not
// what the identifier names: an entry of a moved identifier books on the
// account it left (G167). A debit asks Core every time.
func (s *service) resolve(ctx context.Context, key identcache.Key, credit, fresh bool) (e identcache.Entry, cached bool, verdict string, err error) {
	if credit && !fresh {
		if e, ok := s.cache.Get(key); ok {
			return e, true, "", nil
		}
	}
	generation := s.cache.Generation()
	resp, err := s.cfg.Core.ResolveIdentifier(ctx, connect.NewRequest(&corev1.ResolveIdentifierRequest{Type: key.Type, Value: key.Value}))
	switch connect.CodeOf(err) {
	case connect.CodeNotFound, connect.CodeInvalidArgument: // no identifier of the tenant, or nothing that could be one
		return e, false, unknownAccount, nil
	}
	if err != nil {
		return e, false, "", err
	}
	m := resp.Msg
	switch {
	case m.AccountStatus == "closed" || m.AccountStatus == "closing":
		return e, false, closedAccount, nil
	case m.Identifier.GetStatus() == "retired": // it names no account any more
		return e, false, unknownAccount, nil
	case m.AccountStatus != "active": // pending, or its opening waits for the checker
		return e, false, "account_not_active", nil
	case m.AssetCode != s.cfg.Asset:
		return e, false, "asset_mismatch", nil
	case m.EntityCode != s.cfg.Entity:
		return e, false, "entity_mismatch", nil
	case credit && m.BlockCredits:
		return e, false, "credits_blocked", nil
	}
	if e.AccountID, err = id.Parse(m.Identifier.GetAccountId()); err != nil {
		return e, false, "", fmt.Errorf("simrail: Core's answer for an identifier: %w", err)
	}
	e.AssetCode, e.EntityCode = m.AssetCode, m.EntityCode
	if !m.BlockCredits {
		s.cache.Put(key, e, generation)
	}
	return e, false, "", nil
}

func key(p store.SimrailPayment) identcache.Key {
	return identcache.Key{TenantID: p.TenantID, Type: text(p.IdentifierType), Value: text(p.Identifier)}
}

// decide records what a payment's first step decided, in place of the
// decision it read, before Core is asked. A retry after an answer that was
// lost finds the decision and repeats the call under its key: deciding
// again could book the payment a second time somewhere else.
func (s *service) decide(ctx context.Context, p *store.SimrailPayment, accountID *id.ID, suspenseReason string) error {
	var reason *string
	if suspenseReason != "" {
		reason = &suspenseReason
	}
	err := s.router.InTx(ctx, func(tx pgx.Tx) error {
		n, err := store.New(tx).Decide(ctx, store.DecideParams{
			TenantID: p.TenantID, Ref: p.Ref, Status: p.Status, AccountID: accountID, SuspenseReason: reason, FromAccountID: p.AccountID,
		})
		if err == nil && n == 0 {
			return errMoved
		}
		return err
	})
	if err == nil {
		p.AccountID, p.SuspenseReason = accountID, reason
	}
	return err
}

// in books a payment in: on the account its identifier names, in suspense,
// or not at all.
func (s *service) in(ctx context.Context, p store.SimrailPayment) error {
	if p.Status != "received" {
		return nil
	}
	details := &corev1.PaymentDetails{EndToEndRef: p.Ref, CounterpartyName: text(p.CounterpartyName), ReferenceText: text(p.ReferenceText), Identifier: text(p.Identifier)}
	refused := "" // why Core refused the credit on the account decided before
	for {
		switch {
		case p.SuspenseReason != nil:
			return s.suspend(ctx, p, *p.SuspenseReason, details)
		case p.AccountID != nil && refused == "":
			resp, err := s.cfg.Core.PostTransaction(ctx, connect.NewRequest(&corev1.PostTransactionRequest{
				Meta: s.meta("credit:"+p.AccountID.String(), p.Ref), TypeCode: TypeCredit, AccountId: p.AccountID.String(), Amount: p.Amount.String(), Details: details,
			}))
			if err != nil {
				return err
			}
			// Vetoed and diverted: Core booked the money to screening
			// suspense and opened the item, as the rail's own suspend does.
			if item := resp.Msg.SuspenseItemId; item != "" {
				itemID, err := id.Parse(item)
				if err != nil {
					return fmt.Errorf("simrail: suspense item of %s: %w", p.Ref, err)
				}
				return s.advance(ctx, p, store.AdvanceParams{Status: "suspense", SuspenseItemID: &itemID}, in)
			}
			if refused = resp.Msg.RejectionReason; refused == "" {
				return s.advance(ctx, p, store.AdvanceParams{Status: "posted"}, in)
			}
			// Core keeps that answer under the key, so nothing is booked on
			// this account: decide again from what Core says now.
			s.cache.Drop(key(p))
			continue
		}
		e, _, verdict, err := s.resolve(ctx, key(p), true, refused != "")
		_, held := suspenseReasons[verdict]
		switch {
		case err != nil:
			return err
		case held:
			err = s.decide(ctx, &p, nil, verdict)
		case verdict != "":
			return s.advance(ctx, p, store.AdvanceParams{Status: "rejected", Reason: verdict}, "")
		case refused != "" && e.AccountID == *p.AccountID:
			return s.advance(ctx, p, store.AdvanceParams{Status: "rejected", Reason: refused}, "")
		default:
			err = s.decide(ctx, &p, &e.AccountID, "")
		}
		if err != nil {
			return err
		}
		refused = ""
	}
}

// suspend books the payment's amount from the settlement account to the
// suspense account of the reason.
func (s *service) suspend(ctx context.Context, p store.SimrailPayment, reason string, details *corev1.PaymentDetails) error {
	resp, err := s.cfg.Core.OpenSuspenseItem(ctx, connect.NewRequest(&corev1.OpenSuspenseItemRequest{
		Meta: s.meta("suspense", p.Ref), Reason: suspenseReasons[reason], TypeCode: typeSuspense + strings.ToUpper(reason),
		AssetCode: s.cfg.Asset, EntityCode: s.cfg.Entity, Amount: p.Amount.String(), Details: details,
	}))
	if err != nil {
		return err
	}
	if rejection := resp.Msg.RejectionReason; rejection != "" {
		if p.Direction == in {
			return s.advance(ctx, p, store.AdvanceParams{Status: "rejected", Reason: rejection}, "")
		}
		// The scheme has paid, and the books take it nowhere: for staff.
		return fmt.Errorf("simrail: payment %s came back and suspense refuses it: %s", p.Ref, rejection)
	}
	itemID, err := id.Parse(resp.Msg.ItemId)
	if err != nil {
		return fmt.Errorf("simrail: Core's suspense item: %w", err)
	}
	return s.advance(ctx, p, store.AdvanceParams{Status: "suspense", SuspenseItemID: &itemID}, in)
}

// hold starts a payment out: a hold on the account the customer named.
func (s *service) hold(ctx context.Context, p store.SimrailPayment) error {
	if p.Status != "requested" {
		return nil
	}
	if p.AccountID == nil {
		e, _, verdict, err := s.resolve(ctx, key(p), false, true)
		if err != nil {
			return err
		}
		if verdict != "" {
			return s.advance(ctx, p, store.AdvanceParams{Status: "refused", Reason: verdict}, "")
		}
		if err := s.decide(ctx, &p, &e.AccountID, ""); err != nil {
			return err
		}
	}
	resp, err := s.cfg.Core.CreateHold(ctx, connect.NewRequest(&corev1.CreateHoldRequest{
		Meta: s.meta("hold", p.Ref), AccountId: p.AccountID.String(), Amount: p.Amount.String(), ExternalRef: p.Ref, TypeCode: TypeDebit,
		Details: &corev1.PaymentDetails{EndToEndRef: p.Ref, CounterpartyName: text(p.CounterpartyName), ReferenceText: text(p.ReferenceText), Identifier: text(p.Identifier)},
	}))
	if err != nil {
		return err
	}
	if reason := resp.Msg.RejectionReason; reason != "" {
		return s.advance(ctx, p, store.AdvanceParams{Status: "refused", Reason: reason}, "")
	}
	holdID, err := id.Parse(resp.Msg.HoldId)
	if err != nil {
		return fmt.Errorf("simrail: Core's hold: %w", err)
	}
	return s.advance(ctx, p, store.AdvanceParams{Status: "held", HoldID: &holdID}, "")
}

// take moves a held payment to the status that says which answer of the
// scheme is being worked, before the step asks Core: the scheme's accept
// and its return of one payment may be worked at once, and only one of them
// may end the hold. The other finds the payment moved.
func (s *service) take(ctx context.Context, p *store.SimrailPayment, status string) error {
	if err := s.advance(ctx, *p, store.AdvanceParams{Status: status}, ""); err != nil {
		return err
	}
	p.Status = status
	return nil
}

// accept captures the hold of a payment out that the scheme took.
func (s *service) accept(ctx context.Context, p store.SimrailPayment) error {
	switch p.Status {
	case "requested":
		return errWait
	case "held":
		if err := s.take(ctx, &p, "capturing"); err != nil {
			return err
		}
	case "capturing": // taken before, and Core's answer lost
	default:
		return nil // done before, released, or never held
	}
	resp, err := s.cfg.Core.CaptureHold(ctx, connect.NewRequest(&corev1.CaptureHoldRequest{
		Meta: s.meta("capture", p.Ref), AccountId: p.AccountID.String(), HoldId: p.HoldID.String(), Amount: p.Amount.String(), TypeCode: TypeDebit,
		Details: &corev1.PaymentDetails{EndToEndRef: p.Ref, CounterpartyName: text(p.CounterpartyName), ReferenceText: text(p.ReferenceText), Identifier: text(p.Identifier)},
	}))
	if err != nil {
		return err
	}
	if reason := resp.Msg.RejectionReason; reason != "" {
		// The scheme will settle a payment the customer has not paid.
		slog.ErrorContext(ctx, "simrail: the capture of an accepted payment was refused", "tenant_id", p.TenantID, "ref", p.Ref, "reason", reason)
		return s.advance(ctx, p, store.AdvanceParams{Status: "failed", Reason: reason}, "")
	}
	return s.advance(ctx, p, store.AdvanceParams{Status: "captured"}, out)
}

// undo takes back a payment out that the scheme or the receiver refused:
// the hold is released, or what was captured is credited again, as a new
// transaction that answers the payment. If the account takes nothing any
// more, the money is held in suspense.
func (s *service) undo(ctx context.Context, p store.SimrailPayment) error {
	switch p.Status {
	case "requested", "capturing": // capturing: it comes back once it is captured
		return errWait
	case "held", "releasing": // releasing: taken before, and Core's answer lost
		if p.Status == "held" {
			if err := s.take(ctx, &p, "releasing"); err != nil {
				return err
			}
		}
		resp, err := s.cfg.Core.ReleaseHold(ctx, connect.NewRequest(&corev1.ReleaseHoldRequest{Meta: s.meta("release", p.Ref), AccountId: p.AccountID.String(), HoldId: p.HoldID.String()}))
		if err != nil {
			return err
		}
		if reason := resp.Msg.RejectionReason; reason != "" {
			return fmt.Errorf("simrail: release the hold of payment %s: %s", p.Ref, reason)
		}
		return s.advance(ctx, p, store.AdvanceParams{Status: "released"}, "")
	case "captured":
		resp, err := s.cfg.Core.PostTransaction(ctx, connect.NewRequest(&corev1.PostTransactionRequest{
			Meta: s.meta("return", p.Ref), TypeCode: TypeReturn, AccountId: p.AccountID.String(), Amount: p.Amount.String(),
			Details: &corev1.PaymentDetails{AnswersRef: p.Ref},
		}))
		if err != nil {
			return err
		}
		if resp.Msg.RejectionReason != "" {
			return s.suspend(ctx, p, closedAccount, &corev1.PaymentDetails{EndToEndRef: p.Ref, AnswersRef: p.Ref})
		}
		return s.advance(ctx, p, store.AdvanceParams{Status: "returned"}, in)
	}
	return nil // done before, a payment in, or never held
}

// cleared follows Core's event: staff applied the payment's suspense item
// to an account, or sent it back, which is a posting to settle.
func (s *service) cleared(ctx context.Context, p store.SimrailPayment, a step) error {
	if p.SuspenseItemID == nil && (p.Status == "received" || p.Status == "captured") {
		return errWait // the step that opened the item has not said so yet
	}
	if p.Status != "suspense" || p.SuspenseItemID.String() != a.ItemID {
		return nil
	}
	if a.Resolution == "returned" {
		return s.advance(ctx, p, store.AdvanceParams{Status: "returned"}, out)
	}
	accountID, err := id.Parse(a.AccountID)
	if err != nil {
		return river.JobCancel(fmt.Errorf("simrail: the account of suspense.item_cleared: %w", err))
	}
	return s.advance(ctx, p, store.AdvanceParams{Status: "applied", AccountID: &accountID}, "")
}

// settle books a cycle of the scheme: what the scheme owes the bank and
// what the bank owes the scheme, each as one transaction between the
// settlement account and the nostro mirror. The cycle takes the postings
// no cycle has yet, once: a second delivery books the same totals under the
// same keys.
func (s *service) settle(ctx context.Context, tenantID id.ID, cycle string) error {
	var totals []store.CycleTotalsRow
	err := s.router.InTx(ctx, func(tx pgx.Tx) error {
		q := store.New(tx)
		// A second job of the cycle waits here for the first to commit.
		n, err := q.InsertCycle(ctx, store.InsertCycleParams{TenantID: tenantID, Cycle: cycle})
		if err != nil {
			return err
		}
		if n == 1 {
			if err := q.TakeLegs(ctx, store.TakeLegsParams{TenantID: tenantID, Cycle: &cycle}); err != nil {
				return err
			}
		}
		totals, err = q.CycleTotals(ctx, store.CycleTotalsParams{TenantID: tenantID, Cycle: &cycle})
		return err
	})
	if err != nil {
		return err
	}
	for _, t := range totals {
		typeCode := TypeSettleIn
		if t.Direction == out {
			typeCode = TypeSettleOut
		}
		resp, err := s.cfg.Core.PostInternalTransaction(ctx, connect.NewRequest(&corev1.PostInternalTransactionRequest{
			Meta: s.meta("settle-"+t.Direction, cycle), TypeCode: typeCode, AssetCode: s.cfg.Asset, EntityCode: s.cfg.Entity, Amount: t.Total.String(),
		}))
		if err != nil {
			return err
		}
		if reason := resp.Msg.RejectionReason; reason != "" {
			return fmt.Errorf("simrail: settle cycle %s: %s", cycle, reason)
		}
	}
	return nil
}
