package outbox

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/core/coretest"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
	"github.com/raphi011/cbs/platform/testdb"
)

func activated(e *eventsv1.Event) {
	e.Payload = &eventsv1.Event_AccountActivated{AccountActivated: &eventsv1.AccountActivated{AccountId: e.AggregateId}}
}

// Every payload of the envelope has a catalogue name, and no two share one.
func TestTypes(t *testing.T) {
	fields := (&eventsv1.Event{}).ProtoReflect().Descriptor().Oneofs().ByName("payload").Fields()
	seen := map[string]bool{}
	for i := range fields.Len() {
		name := types[string(fields.Get(i).Name())]
		if name == "" || seen[name] {
			t.Errorf("payload %s has the type %q", fields.Get(i).Name(), name)
		}
		seen[name] = true
	}
	if len(types) != fields.Len() {
		t.Errorf("%d types for %d payloads", len(types), fields.Len())
	}
}

// Writers that race for one aggregate get the numbers 1 to n, each once,
// and the stored event is the envelope with that number.
func TestAppend(t *testing.T) {
	ctx := context.Background()
	c := clock.NewTest(time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC))
	router := tenant.Router{Default: testdb.Pool(t, coretest.DSN(coretest.New(t), "core_app"))}
	tenantID, account, other := id.New(c), id.New(c), id.New(c)
	as := tenant.With(ctx, tenantID)
	const trace = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	from := Origin{Actor: "someone", CorrelationID: "corr", CausationID: "key", Traceparent: trace}
	appendTo := func(aggregate id.ID, payload func(*eventsv1.Event)) error {
		return router.InTx(as, func(tx pgx.Tx) error { return Append(ctx, tx, c, tenantID, aggregate, from, payload) })
	}

	const writers, each = 8, 5
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for range each {
				if err := appendTo(account, activated); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if err := appendTo(other, activated); err != nil {
		t.Fatal(err)
	}
	type row struct {
		Seq       int64
		EventType string
		Event     []byte
	}
	var rows []row
	err := router.InTx(as, func(tx pgx.Tx) (err error) {
		r, _ := tx.Query(ctx, "SELECT seq, event_type, event FROM outbox WHERE aggregate_id = $1 ORDER BY seq", account)
		rows, err = pgx.CollectRows(r, pgx.RowToStructByPos[row])
		return err
	})
	if err != nil || len(rows) != writers*each {
		t.Fatalf("%d events (%v), want %d", len(rows), err, writers*each)
	}
	ids := map[string]bool{}
	for i, r := range rows {
		var e eventsv1.Event
		if err := proto.Unmarshal(r.Event, &e); err != nil {
			t.Fatal(err)
		}
		ids[e.EventId] = true
		want := &eventsv1.Event{
			EventId: e.EventId, Type: "account.activated", SchemaVersion: 1, TenantId: tenantID.String(), AggregateId: account.String(),
			Sequence: int64(i + 1), OccurredAt: e.OccurredAt, CorrelationId: "corr", CausationId: "key", Traceparent: trace, Actor: "someone",
		}
		activated(want)
		if r.Seq != int64(i+1) || r.EventType != e.Type || !e.OccurredAt.AsTime().Equal(c.Now()) || !proto.Equal(&e, want) {
			t.Fatalf("event %d: seq %d, type %s, %v", i+1, r.Seq, r.EventType, &e)
		}
	}
	if len(ids) != len(rows) {
		t.Errorf("%d event ids for %d events", len(ids), len(rows))
	}

	// A trace header that is not one is left out.
	from.Traceparent = "<script>"
	if err := appendTo(other, activated); err != nil {
		t.Fatal(err)
	}
	var kept []byte
	err = router.InTx(as, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "SELECT event FROM outbox WHERE aggregate_id = $1 AND seq = 2", other).Scan(&kept)
	})
	var second eventsv1.Event
	if err := cmp.Or(err, proto.Unmarshal(kept, &second)); err != nil || second.Traceparent != "" {
		t.Errorf("an invalid trace header was kept: %q (%v)", second.Traceparent, err)
	}

	// An event without a payload is refused, and so is one on a day that
	// has no partition; neither takes a number.
	if err := appendTo(other, func(*eventsv1.Event) {}); err == nil {
		t.Error("an event without a payload was written")
	}
	c.Set(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	if err := appendTo(other, activated); err == nil {
		t.Error("an event was written on a day without a partition")
	}
	c.Set(time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC))
	if err := appendTo(other, activated); err != nil {
		t.Fatal(err)
	}
	var seqs []int64
	err = router.InTx(as, func(tx pgx.Tx) (err error) {
		r, _ := tx.Query(ctx, "SELECT seq FROM outbox WHERE aggregate_id = $1 ORDER BY seq", other)
		seqs, err = pgx.CollectRows(r, pgx.RowTo[int64])
		return err
	})
	if err != nil || !slices.Equal(seqs, []int64{1, 2, 3}) {
		t.Errorf("numbers of the other aggregate: %v (%v)", seqs, err)
	}
}
