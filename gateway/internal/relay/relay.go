// Package relay publishes the events of the Ledger and of Core to the
// broker. It reads each service's publication from the write-ahead log,
// through a replication slot, and never queries a table. Its position is the
// slot's: it confirms a transaction to Postgres once the broker has every
// event of it, so a relay that stops at any point publishes again from the
// first transaction the broker did not confirm. Every event is published at
// least once, and the events of one message key in the order of the log.
//
// The slot is the relay's only state: it has no database of its own. It
// creates a missing slot at its start, and what was committed before that
// is never published. One relay reads a pair of databases: Postgres refuses
// a second one on the same slot.
//
// The lag (gateway.relay.lag, seconds per source) is the time since a
// moment up to which every committed transaction is on the broker: the
// commit time of the last published transaction, or the time of a mark. At
// every status interval the relay writes a logical message into the
// database's log from a second connection; once its position is past that
// mark, everything committed before it is published. The marks also move
// the slot while only other databases of the server write. The lag has no
// value while the relay is down and after a start until it has published or
// caught up, so an alert has to fire on a missing value as on a high one.
package relay

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/platform/fieldcrypt"
)

// The slots and publications are the two services' published interfaces.
// A slot's name is unique in the server, and the databases of dev and of
// the tests share one, so the name is this prefix, "_" and the oid of the
// database. Core's db.RelaySlotName builds the same name.
const (
	LedgerSlot, LedgerPublication = "ledger_relay", "ledger_events"
	CoreSlot, CorePublication     = "core_relay", "core_events"
)

const (
	DefaultPartitions     = 12
	DefaultStatusInterval = time.Second
)

type Config struct {
	LedgerDSN string // connection string for ledger_relay
	CoreDSN   string // connection string for core_relay
	Brokers   []string
	Keys      fieldcrypt.KeyProvider // decrypts the Ledger's personal fields
	// Partitions and Replicas are those of a tenant's topics when the relay
	// creates them. The partition count of a topic must never change: the
	// order per key depends on it. Replicas 0 is the broker's default.
	Partitions int32
	Replicas   int16
	// StatusInterval is how often the position is confirmed to Postgres. A
	// relay that is killed publishes at most this much a second time.
	StatusInterval time.Duration
}

// Topics returns the names of a tenant's two topics.
func Topics(tenantID string) (public, restricted string) {
	return "cbs." + tenantID + ".events", "cbs." + tenantID + ".events.restricted"
}

// row is one inserted or updated row of a published table: its columns as
// text. A column that is NULL is absent.
type row struct {
	table string
	cols  map[string]string
}

// message is one event on its way to a tenant's two topics.
type message struct {
	tenantID string
	key      string
	event    []byte // a serialised Event, for both topics
	// restricted is what the restricted topic gets instead, if the event
	// has personal fields.
	restricted []byte
}

// source is one service's publication.
type source struct {
	name, dsn, slot, publication string // slot: the prefix of its name
	events                       func(ctx context.Context, rows []row) ([]message, error)
	// asOf is a time, on the database's clock, up to which everything
	// committed is published; in Unix nanoseconds. It is 0 until this relay
	// has published a transaction or caught up with the log once.
	asOf atomic.Int64
}

type relay struct {
	cfg    Config
	kafka  *kgo.Client
	mu     sync.Mutex
	topics map[string]bool // that exist
}

// Run publishes until ctx ends or something fails. It waits for a broker
// that is away; any other failure ends it, and a relay that is started again
// continues from the slot.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Keys == nil {
		return errors.New("relay: no keys for the personal fields")
	}
	if cfg.Partitions == 0 {
		cfg.Partitions = DefaultPartitions
	}
	if cfg.StatusInterval == 0 {
		cfg.StatusInterval = DefaultStatusInterval
	}
	if cfg.Replicas == 0 {
		cfg.Replicas = -1
	}
	// No linger: a transaction waits for the broker before the next is read.
	kafka, err := kgo.NewClient(kgo.SeedBrokers(cfg.Brokers...), kgo.ProducerLinger(0))
	if err != nil {
		return err
	}
	defer kafka.Close()
	r := &relay{cfg: cfg, kafka: kafka, topics: map[string]bool{}}
	sources := []*source{
		{name: "ledger", dsn: cfg.LedgerDSN, slot: LedgerSlot, publication: LedgerPublication, events: ledger{cfg.Keys}.events},
		{name: "core", dsn: cfg.CoreDSN, slot: CoreSlot, publication: CorePublication, events: coreEvents},
	}

	meter := otel.Meter("github.com/raphi011/cbs/gateway")
	lag, err := meter.Float64ObservableGauge("gateway.relay.lag", metric.WithUnit("s"),
		metric.WithDescription("How old the relay's published state is, by source: the time since a moment up to which every committed transaction is on the broker. It grows while the relay cannot read the log or the broker does not confirm. There is no value while the relay is not running, and after a start until it has published a transaction or caught up with the log."))
	if err != nil {
		return err
	}
	registration, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		for _, s := range sources {
			if asOf := s.asOf.Load(); asOf != 0 {
				o.ObserveFloat64(lag, time.Since(time.Unix(0, asOf)).Seconds(), metric.WithAttributes(attribute.String("source", s.name)))
			}
		}
		return nil
	}, lag)
	if err != nil {
		return err
	}
	defer func() { _ = registration.Unregister() }()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, len(sources))
	for _, s := range sources {
		go func() {
			err := r.run(ctx, s)
			cancel() // one source down stops the other
			errs <- err
		}()
	}
	for range sources {
		if e := <-errs; e != nil && !errors.Is(e, context.Canceled) {
			err = errors.Join(err, e)
		}
	}
	return err
}

// run reads one source until ctx ends.
func (r *relay) run(ctx context.Context, s *source) error {
	cfg, err := pgconn.ParseConfig(s.dsn)
	if err != nil {
		return fmt.Errorf("relay: %s: %w", s.name, err)
	}
	// The log's values are text in the form of the session.
	cfg.RuntimeParams["replication"] = "database"
	cfg.RuntimeParams["timezone"] = "UTC"
	cfg.RuntimeParams["datestyle"] = "ISO"
	cfg.RuntimeParams["bytea_output"] = "hex"
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("relay: %s: %w", s.name, err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	// The slot holds the position. The relay creates it on its first start:
	// what was committed before that is not published.
	named, err := conn.Exec(ctx, "SELECT '"+s.slot+"_' || oid FROM pg_database WHERE datname = current_database()").ReadAll()
	if err != nil || len(named) == 0 || len(named[0].Rows) != 1 {
		return fmt.Errorf("relay: %s: the name of the slot: %w", s.name, err)
	}
	slot := string(named[0].Rows[0][0])
	found, err := conn.Exec(ctx, "SELECT 1 FROM pg_replication_slots WHERE slot_name = '"+slot+"'").ReadAll()
	if err != nil {
		return fmt.Errorf("relay: %s: %w", s.name, err)
	}
	if len(found) == 0 || len(found[0].Rows) == 0 {
		if _, err := pglogrepl.CreateReplicationSlot(ctx, conn, slot, "pgoutput", pglogrepl.CreateReplicationSlotOptions{}); err != nil {
			return fmt.Errorf("relay: %s: create slot: %w", s.name, err)
		}
		slog.InfoContext(ctx, "relay: created the replication slot; earlier transactions are not published", "source", s.name, "slot", slot)
	}
	// From position 0: the server starts at what the slot has confirmed.
	err = pglogrepl.StartReplication(ctx, conn, slot, 0, pglogrepl.StartReplicationOptions{
		PluginArgs: []string{"proto_version '1'", "publication_names '" + s.publication + "'"},
	})
	if err != nil {
		return fmt.Errorf("relay: %s: start replication: %w", s.name, err)
	}

	// A second connection writes a mark into the log at every interval: a
	// message no publication carries. Once the position is past it, all
	// that was committed before the mark is published. It also moves the
	// slot forward while only other databases of the server write.
	marks, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return fmt.Errorf("relay: %s: %w", s.name, err)
	}
	defer func() { _ = marks.Close(context.WithoutCancel(ctx)) }()
	var mark struct {
		set bool
		lsn pglogrepl.LSN
		at  time.Time
	}

	relations := map[uint32]*pglogrepl.RelationMessage{}
	var rows []row // of the transaction being received
	inTx := false
	var confirmed pglogrepl.LSN // every transaction that ends before it is on the broker
	var nextStatus time.Time
	publishedUpTo := func(at time.Time) {
		if at.UnixNano() > s.asOf.Load() {
			s.asOf.Store(at.UnixNano())
		}
	}
	for {
		if mark.set && confirmed >= mark.lsn {
			publishedUpTo(mark.at)
			mark.set = false
		}
		if !time.Now().Before(nextStatus) {
			if !mark.set {
				var lsn string
				if err := marks.QueryRow(ctx, "SELECT pg_logical_emit_message(false, 'cbs.relay', '', true)::text, now()").Scan(&lsn, &mark.at); err != nil {
					return fmt.Errorf("relay: %s: mark the log: %w", s.name, err)
				}
				if mark.lsn, err = pglogrepl.ParseLSN(lsn); err != nil {
					return err
				}
				mark.set = true
			}
			// The reply is a keepalive with the position the server has
			// sent up to, which moves the relay's while nothing is published.
			err := pglogrepl.SendStandbyStatusUpdate(ctx, conn, pglogrepl.StandbyStatusUpdate{WALWritePosition: confirmed, ReplyRequested: true})
			if err != nil {
				return fmt.Errorf("relay: %s: confirm position: %w", s.name, err)
			}
			nextStatus = time.Now().Add(r.cfg.StatusInterval)
		}
		receive, cancel := context.WithDeadline(ctx, nextStatus)
		raw, err := conn.ReceiveMessage(receive)
		cancel()
		if err != nil {
			if pgconn.Timeout(err) && ctx.Err() == nil {
				continue
			}
			return fmt.Errorf("relay: %s: receive: %w", s.name, err)
		}
		data, ok := raw.(*pgproto3.CopyData)
		if !ok {
			if e, ok := raw.(*pgproto3.ErrorResponse); ok {
				return fmt.Errorf("relay: %s: %w", s.name, pgconn.ErrorResponseToPgError(e))
			}
			return fmt.Errorf("relay: %s: unexpected message %T", s.name, raw)
		}
		switch data.Data[0] {
		case pglogrepl.PrimaryKeepaliveMessageByteID:
			keepalive, err := pglogrepl.ParsePrimaryKeepaliveMessage(data.Data[1:])
			if err != nil {
				return err
			}
			// Between two transactions the server has sent everything up to
			// its position, and all of that is published.
			if !inTx {
				confirmed = max(confirmed, keepalive.ServerWALEnd)
			}
			if keepalive.ReplyRequested {
				nextStatus = time.Time{}
			}
		case pglogrepl.XLogDataByteID:
			xld, err := pglogrepl.ParseXLogData(data.Data[1:])
			if err != nil {
				return err
			}
			msg, err := pglogrepl.Parse(xld.WALData)
			if err != nil {
				return fmt.Errorf("relay: %s: %w", s.name, err)
			}
			switch m := msg.(type) {
			case *pglogrepl.RelationMessage:
				relations[m.RelationID] = m
			case *pglogrepl.BeginMessage:
				rows, inTx = nil, true
			case *pglogrepl.InsertMessage:
				if rows, err = appendRow(rows, relations[m.RelationID], m.Tuple); err != nil {
					return fmt.Errorf("relay: %s: %w", s.name, err)
				}
			case *pglogrepl.UpdateMessage:
				if rows, err = appendRow(rows, relations[m.RelationID], m.NewTuple); err != nil {
					return fmt.Errorf("relay: %s: %w", s.name, err)
				}
			case *pglogrepl.CommitMessage:
				messages, err := s.events(ctx, rows)
				if err != nil {
					return fmt.Errorf("relay: %s: transaction at %s: %w", s.name, m.CommitLSN, err)
				}
				if err := r.publish(ctx, messages); err != nil {
					return fmt.Errorf("relay: %s: transaction at %s: %w", s.name, m.CommitLSN, err)
				}
				confirmed, inTx = m.TransactionEndLSN, false
				publishedUpTo(m.CommitTime)
			}
		}
	}
}

func appendRow(rows []row, rel *pglogrepl.RelationMessage, tuple *pglogrepl.TupleData) ([]row, error) {
	if rel == nil || tuple == nil {
		return nil, errors.New("a row without its relation or its values")
	}
	r := row{table: rel.RelationName, cols: map[string]string{}}
	for i, col := range tuple.Columns {
		switch col.DataType {
		case pglogrepl.TupleDataTypeText:
			r.cols[rel.Columns[i].Name] = string(col.Data)
		case pglogrepl.TupleDataTypeNull:
		default:
			return nil, fmt.Errorf("%s.%s: column sent as %q, want text or null", rel.RelationName, rel.Columns[i].Name, col.DataType)
		}
	}
	return append(rows, r), nil
}

// publish sends the events of one database transaction to both topics of
// their tenant and returns when the broker has all of them. Events of one
// key go one after another, each after the broker has the one before: a
// failure leaves a prefix of the key's events on the topic, never a gap.
func (r *relay) publish(ctx context.Context, messages []message) error {
	var records []*kgo.Record
	for _, m := range messages {
		public, restricted := Topics(m.tenantID)
		if err := r.ensureTopics(ctx, public, restricted); err != nil {
			return err
		}
		forRestricted := m.event
		if m.restricted != nil {
			forRestricted = m.restricted
		}
		records = append(records,
			&kgo.Record{Topic: public, Key: []byte(m.key), Value: m.event},
			&kgo.Record{Topic: restricted, Key: []byte(m.key), Value: forRestricted})
	}
	for len(records) > 0 {
		var now, later []*kgo.Record
		taken := map[string]bool{}
		for _, rec := range records {
			k := rec.Topic + "\x00" + string(rec.Key)
			if taken[k] {
				later = append(later, rec)
				continue
			}
			taken[k] = true
			now = append(now, rec)
		}
		if err := r.kafka.ProduceSync(ctx, now...).FirstErr(); err != nil {
			return fmt.Errorf("publish: %w", err)
		}
		records = later
	}
	return nil
}

// ensureTopics creates the topics that this relay has not seen yet.
func (r *relay) ensureTopics(ctx context.Context, names ...string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	req := kmsg.NewPtrCreateTopicsRequest()
	req.TimeoutMillis = 30_000
	for _, name := range names {
		if r.topics[name] {
			continue
		}
		t := kmsg.NewCreateTopicsRequestTopic()
		t.Topic, t.NumPartitions, t.ReplicationFactor = name, r.cfg.Partitions, r.cfg.Replicas
		req.Topics = append(req.Topics, t)
	}
	if len(req.Topics) == 0 {
		return nil
	}
	// A broker that is away is waited for, as a record is: the relay stays
	// and its lag grows.
	for {
		resp, err := req.RequestWith(ctx, r.kafka)
		if err == nil {
			for _, t := range resp.Topics {
				if err := kerr.ErrorForCode(t.ErrorCode); err != nil && !errors.Is(err, kerr.TopicAlreadyExists) {
					return fmt.Errorf("create topic %s: %w", t.Topic, err)
				}
				r.topics[t.Topic] = true
			}
			return nil
		}
		slog.WarnContext(ctx, "relay: the broker does not create topics; trying again", "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// coreEvents are the rows of Core's outbox: each is an event as Core wrote
// it, keyed by its aggregate. The value of an account identifier is
// personal data and on the restricted topic only.
func coreEvents(_ context.Context, rows []row) ([]message, error) {
	var out []message
	for _, r := range rows {
		if r.table != "outbox" {
			return nil, fmt.Errorf("a row of %s in Core's publication", r.table)
		}
		event, err := bytea(r.cols["event"])
		if err != nil {
			return nil, err
		}
		m := message{tenantID: r.cols["tenant_id"], key: r.cols["aggregate_id"], event: event}
		if t := r.cols["event_type"]; t == "account.identifier_assigned" || t == "account.identifier_retired" {
			var e eventsv1.Event
			if err := proto.Unmarshal(event, &e); err != nil {
				return nil, fmt.Errorf("event %s of Core: %w", r.cols["event_id"], err)
			}
			if p := e.GetAccountIdentifierAssigned(); p != nil {
				p.Value = ""
			}
			if p := e.GetAccountIdentifierRetired(); p != nil {
				p.Value = ""
			}
			m.event, m.restricted = marshal(&e), event
		}
		out = append(out, m)
	}
	return out, nil
}

func marshal(e *eventsv1.Event) []byte {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(e)
	if err != nil {
		panic(err) // a message built here always marshals
	}
	return b
}

// bytea reads a bytea column in the hex form.
func bytea(s string) ([]byte, error) {
	hexed, ok := strings.CutPrefix(s, `\x`)
	if !ok {
		return nil, errors.New("a bytea column that is not in the hex form")
	}
	return hex.DecodeString(hexed)
}
