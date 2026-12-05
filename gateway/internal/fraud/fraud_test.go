package fraud

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	portsv1 "github.com/raphi011/cbs/api/gen/cbs/ports/v1"
	"github.com/raphi011/cbs/gateway/gatewaytest"
	"github.com/raphi011/cbs/gateway/internal/fraud/store"
	"github.com/raphi011/cbs/gateway/internal/relay"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
	"github.com/raphi011/cbs/platform/tenant"
	"github.com/raphi011/cbs/platform/testdb"
)

const (
	broker   = "localhost:19092"
	typeCode = "SIMRAIL_DEBIT"
)

func TestScore(t *testing.T) {
	credit := func(amount int64, from string) store.RecentPostingsRow {
		return store.RecentPostingsRow{Direction: "credit", Amount: money.FromInt64(amount), Counterparty: from}
	}
	debit := func(amount int64) store.RecentPostingsRow {
		return store.RecentPostingsRow{Direction: "debit", Amount: money.FromInt64(amount)}
	}
	spending := []store.RecentPostingsRow{debit(10), debit(30), debit(20), debit(20), debit(40)} // median 20
	for name, c := range map[string]struct {
		amount   int64
		postings []store.RecentPostingsRow // newest first
		points   int
		reasons  []string
	}{
		"no history":                     {amount: 1000},
		"a mule: three senders, all out": {amount: 800, postings: []store.RecentPostingsRow{credit(300, "a"), credit(300, "b"), credit(400, "c")}, points: 70, reasons: []string{PassThrough}},
		"just under the share":           {amount: 799, postings: []store.RecentPostingsRow{credit(300, "a"), credit(300, "b"), credit(400, "c")}},
		"two senders":                    {amount: 1000, postings: []store.RecentPostingsRow{credit(300, "a"), credit(300, "b"), credit(400, "b")}},
		"senders without a name":         {amount: 1000, postings: []store.RecentPostingsRow{credit(300, ""), credit(300, ""), credit(400, "")}},
		"a debit ends the run":           {amount: 1000, postings: []store.RecentPostingsRow{credit(300, "a"), credit(300, "b"), debit(5), credit(400, "c")}},
		"salary, then rent":              {amount: 950, postings: []store.RecentPostingsRow{credit(2800, "payroll"), debit(40), debit(20)}},
		"five times the median":          {amount: 100, postings: spending},
		"more than five times":           {amount: 101, postings: spending, points: 40, reasons: []string{UnusualAmount}},
		"four debits are no habit":       {amount: 10_000, postings: spending[:4]},
		"both": {amount: 1000, postings: append([]store.RecentPostingsRow{credit(300, "a"), credit(300, "b"), credit(400, "c")}, spending...),
			points: 100, reasons: []string{PassThrough, UnusualAmount}},
	} {
		points, reasons := score(money.FromInt64(c.amount), c.postings)
		if points != c.points || !slices.Equal(reasons, c.reasons) {
			t.Errorf("%s: %d %v, want %d %v", name, points, reasons, c.points, c.reasons)
		}
	}
}

type env struct {
	t        *testing.T
	router   *tenant.Router
	scorer   *Scorer
	producer *kgo.Client
	tenant   id.ID
	topic    string
	account  id.ID // Core's
	ledger   id.ID // the same account at the Ledger
	seq      int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := testdb.Pool(t, gatewaytest.DSN(gatewaytest.New(t), "gateway_app"))
	c := clock.NewTest(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	e := &env{t: t, router: &tenant.Router{Default: pool}, tenant: id.New(c), account: id.New(c), ledger: id.New(c)}
	e.scorer = New(pool, Config{Clock: c, Types: []string{typeCode}})
	_, e.topic = relay.Topics(e.tenant.String())
	var err error
	if e.producer, err = kgo.NewClient(kgo.SeedBrokers(broker), kgo.AllowAutoTopicCreation(), kgo.ProducerLinger(0)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.scorer.Run(ctx, []string{broker}, "test-"+e.tenant.String(), 200*time.Millisecond) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("the consumer: %v", err)
		}
		req := kmsg.NewPtrDeleteTopicsRequest()
		req.TopicNames, req.TimeoutMillis = []string{e.topic}, 10_000
		rt := kmsg.NewDeleteTopicsRequestTopic()
		rt.Topic = &e.topic
		req.Topics = append(req.Topics, rt)
		if _, err := req.RequestWith(context.Background(), e.producer); err != nil {
			t.Logf("delete the test's topic: %v", err)
		}
		e.producer.Close()
	})
	return e
}

func (e *env) produce(events ...*eventsv1.Event) {
	e.t.Helper()
	for _, ev := range events {
		value, err := proto.Marshal(ev)
		if err != nil {
			e.t.Fatal(err)
		}
		if err := e.producer.ProduceSync(context.Background(), &kgo.Record{Topic: e.topic, Key: []byte(ev.AggregateId), Value: value}).FirstErr(); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) opened() *eventsv1.Event {
	return &eventsv1.Event{TenantId: e.tenant.String(), AggregateId: e.account.String(), Payload: &eventsv1.Event_AccountOpened{
		AccountOpened: &eventsv1.AccountOpened{AccountId: e.account.String(), LedgerAccountId: e.ledger.String()},
	}}
}

// posted is the event of the account's next posting, as the relay writes
// it: with the other leg of the transaction, which is not the account's.
func (e *env) posted(direction string, amount int64, counterparty string) *eventsv1.Event {
	e.seq++
	other := map[string]string{"debit": "credit", "credit": "debit"}[direction]
	settlement := id.New(clock.System{}).String()
	return &eventsv1.Event{TenantId: e.tenant.String(), AggregateId: e.ledger.String(), Payload: &eventsv1.Event_TransactionPosted{
		TransactionPosted: &eventsv1.TransactionPosted{AccountId: e.ledger.String(), Transaction: &eventsv1.Transaction{
			BookedAt: timestamppb.New(time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC)),
			Postings: []*eventsv1.Posting{
				{AccountId: e.ledger.String(), Seq: e.seq, Direction: direction, Amount: fmt.Sprint(amount)},
				{AccountId: settlement, Seq: 900 + e.seq, Direction: other, Amount: fmt.Sprint(amount)},
			},
			PersonalMetadata: map[string]string{"counterparty_name": counterparty},
		}},
	}}
}

// postings is how many postings the consumer has kept for a tenant.
func (e *env) postings(tenantID id.ID) (n int) {
	e.t.Helper()
	err := e.router.InTx(tenant.With(context.Background(), tenantID), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), "SELECT count(*) FROM fraud_postings").Scan(&n)
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) eventually(want int) {
	e.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); e.postings(e.tenant) != want; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %d postings, have %d", want, e.postings(e.tenant))
		}
	}
}

func (e *env) ask(s *Scorer, key, typeCode string, amount int64) *portsv1.PreCommitResponse {
	e.t.Helper()
	resp, err := s.Hook(context.Background(), e.tenant, &portsv1.PreCommitRequest{
		DecisionKey: key, CommandType: "CreateHold", TypeCode: typeCode, AccountId: e.account.String(), Amount: fmt.Sprint(amount),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

// The path from the events to a verdict: a mule's credits arrive on the
// topic, and the payment that takes them out is vetoed.
func TestHookScoresWhatTheEventsTold(t *testing.T) {
	e := newEnv(t)
	first := e.posted("credit", 3000_00, "J. Doe")
	// A posting comes before the event that says whose account it is, and
	// the same event twice.
	e.produce(first, e.opened(), first, e.posted("credit", 3000_00, " m. rossi "), e.posted("credit", 4000_00, "A. Novak"))
	e.eventually(3)

	veto := e.ask(e.scorer, "k1", typeCode, 9500_00)
	if veto.Verdict != portsv1.Verdict_VERDICT_VETO || veto.Reason != PassThrough || veto.Reference != "rules-v1:score=70" {
		t.Fatalf("the mule's payment out: %v", veto)
	}
	if resp := e.ask(e.scorer, "k2", typeCode, 5000_00); resp.Verdict != portsv1.Verdict_VERDICT_ALLOW || resp.Reference != "rules-v1:score=0" {
		t.Errorf("half of it out: %v", resp)
	}
	if resp := e.ask(e.scorer, "k3", "SIMRAIL_CREDIT", 9500_00); resp.Verdict != portsv1.Verdict_VERDICT_ALLOW || resp.Reference != "" {
		t.Errorf("a type code the scorer does not decide on: %v", resp)
	}
	shadow := New(e.router.Default, Config{Clock: e.scorer.cfg.Clock, Types: []string{typeCode}, Shadow: true})
	if resp := e.ask(shadow, "k4", typeCode, 9500_00); resp.Verdict != portsv1.Verdict_VERDICT_ALLOW || resp.Reference != "rules-v1:score=70:shadow" {
		t.Errorf("in shadow mode: %v", resp)
	}

	// The account moves on: asked anew the payment would pass, but the
	// answer to k1 stands, and so does the shadow's to k4 without shadow.
	e.produce(e.posted("debit", 100_00, "Billa"))
	e.eventually(4)
	if resp := e.ask(e.scorer, "k5", typeCode, 9500_00); resp.Verdict != portsv1.Verdict_VERDICT_ALLOW {
		t.Errorf("after a debit: %v", resp)
	}
	if again := e.ask(e.scorer, "k1", typeCode, 9500_00); !proto.Equal(again, veto) {
		t.Errorf("asked again under k1: %v, first %v", again, veto)
	}
	if again := e.ask(e.scorer, "k4", typeCode, 9500_00); again.Verdict != portsv1.Verdict_VERDICT_ALLOW || again.Reference != "rules-v1:score=70:shadow" {
		t.Errorf("asked again under k4: %v", again)
	}
}

// An event that names another tenant than its topic's writes nothing.
func TestAnotherTenantsEventIsSkipped(t *testing.T) {
	e := newEnv(t)
	other := id.New(clock.System{})
	foreign := e.posted("credit", 1_00, "J. Doe")
	foreign.TenantId = other.String()
	e.produce(foreign, e.posted("credit", 2_00, "J. Doe"))
	e.eventually(1)
	if n := e.postings(other); n != 0 {
		t.Errorf("the other tenant has %d postings", n)
	}
}
