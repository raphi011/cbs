package e2e

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/raphi011/cbs/api/events"
	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/core/coretest"
	coredb "github.com/raphi011/cbs/core/db"
	"github.com/raphi011/cbs/gateway/gatewaytest"
	"github.com/raphi011/cbs/ledger/ledgertest"
	"github.com/raphi011/cbs/platform/id"
)

// broker is the Redpanda of `make up`.
const broker = "localhost:19092"

// gateway runs the gateway binary's relay against the env's two databases
// and starts it again whenever it ends, as an orchestrator would. While
// chaos is on it is killed at random points, with SIGKILL: no shutdown code
// runs.
type gateway struct {
	chaos atomic.Bool
	kills atomic.Int32
	exits atomic.Int32 // ends that were not kills
}

func startGateway(e *env) *gateway {
	t := e.t
	t.Helper()
	bin := gatewayBinary(t)
	g := &gateway{}
	// Made here, before the relay's cleanup is registered: the relay stops
	// before its database is dropped.
	gatewayDSN := gatewaytest.DSN(e.gatewayDatabase(), "gateway_relay")
	run, stop := context.WithCancel(ctx)
	var done sync.WaitGroup
	done.Go(func() {
		for run.Err() == nil {
			var stderr bytes.Buffer
			cmd := exec.Command(bin, "relay", "-brokers", broker, "-partitions", "3", "-status-interval", "20ms")
			cmd.Env = append(os.Environ(),
				"GATEWAY_LEDGER_RELAY_DSN="+ledgertest.DSN(e.ledgerDB, "ledger_relay"),
				"GATEWAY_CORE_RELAY_DSN="+coretest.DSN(e.coreDB, "core_relay"),
				"GATEWAY_RELAY_DSN="+gatewayDSN,
				"OTEL_EXPORTER_OTLP_ENDPOINT=")
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Errorf("start the gateway: %v", err)
				return
			}
			exited := make(chan struct{})
			go func() { _ = cmd.Wait(); close(exited) }()
			for running := true; running; {
				select {
				case <-exited:
					// The slot of a relay that was just killed can still be
					// taken for a moment: the next start succeeds.
					g.exits.Add(1)
					if !strings.Contains(stderr.String(), "is active for PID") {
						t.Logf("the relay ended by itself:\n%s", stderr.String())
					}
					time.Sleep(50 * time.Millisecond)
					running = false
				case <-time.After(time.Duration(20+rand.IntN(400)) * time.Millisecond):
					if g.chaos.Load() {
						_ = cmd.Process.Kill()
						<-exited
						g.kills.Add(1)
						running = false
					}
				case <-run.Done():
					_ = cmd.Process.Kill()
					<-exited
					running = false
				}
			}
		}
	})
	// Before the databases are dropped: a slot in use keeps its database.
	t.Cleanup(func() { stop(); done.Wait() })

	// Events from here on are published: the three slots exist.
	for _, dsn := range []string{ledgertest.DSN(e.ledgerDB, "ledger_app"), coretest.DSN(e.coreDB, "core_app"), gatewaytest.DSN(e.gatewayDB, "gateway_app")} {
		eventually(t, "the relay's replication slot", func() bool {
			return queryDB[struct{ N int }](e, dsn, "SELECT count(*) FROM pg_replication_slots WHERE database = current_database()")[0].N == 1
		})
	}
	return g
}

func gatewayBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "gateway")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/raphi011/cbs/gateway/cmd/gateway").CombinedOutput(); err != nil {
		t.Fatalf("build the gateway: %v\n%s", err, out)
	}
	return bin
}

// deleteTopics removes a test's topics when it ends: the broker of `make up`
// has room for few.
func deleteTopics(t *testing.T, topics ...string) {
	t.Cleanup(func() {
		admin, err := kgo.NewClient(kgo.SeedBrokers(broker))
		if err != nil {
			return
		}
		defer admin.Close()
		req := kmsg.NewPtrDeleteTopicsRequest()
		req.TopicNames, req.TimeoutMillis = topics, 10_000
		for _, topic := range topics {
			rt := kmsg.NewDeleteTopicsRequestTopic()
			rt.Topic = new(topic)
			req.Topics = append(req.Topics, rt)
		}
		if _, err := req.RequestWith(ctx, admin); err != nil {
			t.Logf("delete the test's topics: %v", err)
		}
	})
}

// published is what a topic holds: per message key, the events in the order
// of their partition.
type published struct {
	byKey map[string][]*eventsv1.Event
	raw   map[string][]byte // by event id
}

// consume reads the topics from their start until enough says so.
func consume(t *testing.T, enough func(map[string]*published) bool, topics ...string) map[string]*published {
	t.Helper()
	client, err := kgo.NewClient(kgo.SeedBrokers(broker), kgo.ConsumeTopics(topics...), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	out := map[string]*published{}
	for _, topic := range topics {
		out[topic] = &published{byKey: map[string][]*eventsv1.Event{}, raw: map[string][]byte{}}
	}
	deadline, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	for !enough(out) {
		fetches := client.PollFetches(deadline)
		if deadline.Err() != nil {
			t.Errorf("the topics %v do not have every event after a minute", topics)
			return out
		}
		for _, e := range fetches.Errors() {
			t.Fatalf("consume %s: %v", e.Topic, e.Err)
		}
		fetches.EachRecord(func(r *kgo.Record) {
			ev := &eventsv1.Event{}
			if err := proto.Unmarshal(r.Value, ev); err != nil {
				t.Fatalf("%s: a message that is not an event: %v", r.Topic, err)
			}
			p := out[r.Topic]
			// The same event, read twice from the log, is the same message.
			if first, ok := p.raw[ev.EventId]; ok && !bytes.Equal(first, r.Value) {
				t.Errorf("%s: event %s was published in two forms", r.Topic, ev.EventId)
			}
			p.raw[ev.EventId] = r.Value
			p.byKey[string(r.Key)] = append(p.byKey[string(r.Key)], ev)
		})
	}
	return out
}

// name tells an event of the Ledger from the others of its stream, and the
// stream it is ordered in: the account's transactions, or one hold.
func name(ev *eventsv1.Event) (stream, name string) {
	switch p := ev.Payload.(type) {
	case *eventsv1.Event_TransactionPosted:
		return "", "transaction.posted/" + p.TransactionPosted.Transaction.TransactionId
	case *eventsv1.Event_TransactionReversed:
		return "", "transaction.reversed/" + p.TransactionReversed.TransactionId
	case *eventsv1.Event_BalanceChanged:
		return "", "balance.changed/" + p.BalanceChanged.TransactionId
	case *eventsv1.Event_TransactionRejected:
		return "rejected", ev.EventId
	case *eventsv1.Event_HoldCreated, *eventsv1.Event_HoldAdjusted, *eventsv1.Event_HoldCaptured, *eventsv1.Event_HoldReleased, *eventsv1.Event_HoldExpired:
		return ev.AggregateId, fmt.Sprintf("%s/%s/%d", ev.Type, ev.AggregateId, ev.Sequence)
	}
	return "", ev.EventId // Core's: the outbox has the id
}

// The plan's test of the relay. While Core and the Ledger work, the relay is
// killed and started again at random points. Afterwards both topics of the
// tenant have every event at least once, and the events of each stream in
// its order: an event never arrives before the one it follows. What the
// events say is compared with the two databases.
func TestRelay(t *testing.T) {
	e := newEnv(t)
	g := startGateway(e)
	public, restricted := "cbs."+e.tenant.String()+".events", "cbs."+e.tenant.String()+".events.restricted"
	other := e.newTenant()
	topics := []string{public, restricted, "cbs." + other.String() + ".events", "cbs." + other.String() + ".events.restricted"}
	deleteTopics(t, topics...)

	// Core's accounts, and where they are at the Ledger.
	const accounts = 3
	var core, atLedger []string
	var asset, entity string
	for range accounts {
		account := e.open()
		opened := e.events(account)[0].GetAccountOpened()
		core, atLedger = append(core, account), append(atLedger, opened.LedgerAccountId)
		asset, entity = opened.AssetId, opened.EntityId
	}
	// The last account may overdraw: its limit is part of what it has available.
	e.approve(e.limit(core[accounts-1], "500"))
	g.chaos.Store(true)

	// Customers at Core, one worker per account: deposits, withdrawals, and
	// withdrawals the Ledger rejects.
	var work sync.WaitGroup
	const rounds = 60
	for w, account := range core {
		work.Go(func() {
			for i := range rounds {
				typeCode, amount := coreapp.TypeDeposit, "100"
				switch i % 5 {
				case 3:
					typeCode, amount = coreapp.TypeWithdrawal, "1000000"
				case 4:
					typeCode, amount = coreapp.TypeWithdrawal, "30"
				}
				resp, err := e.c.PostTransaction(ctx, connect.NewRequest(&corev1.PostTransactionRequest{
					Meta: &corev1.CommandMeta{IdempotencyKey: fmt.Sprintf("relay-%d-%d", w, i), CorrelationId: "corr", IssuedAt: timestamppb.New(e.clock.Now())}, TypeCode: typeCode, AccountId: account, Amount: amount,
				}))
				if err != nil || (resp.Msg.RejectionReason != "") != (i%5 == 3) {
					t.Errorf("worker %d, round %d: %v, %v", w, i, resp, err)
					return
				}
				time.Sleep(time.Duration(rand.IntN(60)) * time.Millisecond) // so that the work spans many kills
			}
		})
	}

	// Meanwhile, straight at the Ledger, on the first account: a transaction
	// with a personal field, its reversal, holds in every way they end, and
	// rejections with and without an account.
	keys := 0
	meta := func() *ledgerv1.CommandMeta {
		keys++
		return &ledgerv1.CommandMeta{IdempotencyKey: fmt.Sprintf("relay-ledger-%d", keys), Actor: "test", CausationId: "cause", IssuedAt: timestamppb.New(e.clock.Now())}
	}
	a := atLedger[0]
	world := call(t, e.ledger.OpenAccount, &ledgerv1.OpenAccountRequest{Meta: meta(), EntityId: entity, AssetId: asset, NormalSide: ledgerv1.Direction_DIRECTION_CREDIT}).AccountId
	leg := func(account string, d ledgerv1.Direction, amount string) *ledgerv1.PostingInput {
		return &ledgerv1.PostingInput{AccountId: account, EntityId: entity, AssetId: asset, Direction: d, Amount: amount}
	}
	debit, credit := ledgerv1.Direction_DIRECTION_DEBIT, ledgerv1.Direction_DIRECTION_CREDIT
	for field, c := range map[string]ledgerv1.Classification{"counterparty": ledgerv1.Classification_CLASSIFICATION_PERSONAL, "channel": ledgerv1.Classification_CLASSIFICATION_NON_PERSONAL} {
		call(t, e.ledger.DefineMetadataField, &ledgerv1.DefineMetadataFieldRequest{Meta: meta(), Field: field, Type: ledgerv1.MetadataType_METADATA_TYPE_STRING, Classification: c})
	}
	const secret = "Ada Lovelace"
	personal := call(t, e.ledger.PostTransaction, &ledgerv1.PostTransactionRequest{
		Meta: meta(), TypeCode: "transfer_in", Postings: []*ledgerv1.PostingInput{leg(world, debit, "5000"), leg(a, credit, "5000")},
		Metadata: map[string]string{"counterparty": secret, "channel": "app"},
	})
	// Two postings to one account: its seq rises by two.
	twice := call(t, e.ledger.PostTransaction, &ledgerv1.PostTransactionRequest{
		Meta: meta(), TypeCode: "transfer_in", Postings: []*ledgerv1.PostingInput{leg(world, debit, "3"), leg(a, credit, "1"), leg(a, credit, "2")},
	})
	if personal.TransactionId == "" || twice.TransactionId == "" {
		t.Fatalf("postings at the Ledger: %v, %v", personal, twice)
	}
	reversal := call(t, e.ledger.ReverseTransaction, &ledgerv1.ReverseTransactionRequest{Meta: meta(), TransactionId: twice.TransactionId, Overdraw: ledgerv1.Overdraw_OVERDRAW_REJECT})
	reversalKey := keys + 1
	again := call(t, e.ledger.ReverseTransaction, &ledgerv1.ReverseTransactionRequest{Meta: meta(), TransactionId: twice.TransactionId, Overdraw: ledgerv1.Overdraw_OVERDRAW_REJECT})
	if reversal.TransactionId == "" || again.RejectionReason != "already_reversed" {
		t.Fatalf("reversals: %v, %v", reversal, again)
	}
	hold := func(amount string, expires *timestamppb.Timestamp) string {
		t.Helper()
		resp := call(t, e.ledger.CreateHold, &ledgerv1.CreateHoldRequest{
			Meta: meta(), AccountId: a, Kind: ledgerv1.HoldKind_HOLD_KIND_AUTHORISATION, Amount: amount, ExpiresAt: expires, ExternalRef: "auth-1",
		})
		if resp.RejectionReason != "" {
			t.Fatalf("hold of %s: %v", amount, resp)
		}
		return resp.Hold.HoldId
	}
	captured := hold("50", nil)
	call(t, e.ledger.AdjustHold, &ledgerv1.AdjustHoldRequest{Meta: meta(), AccountId: a, HoldId: captured, Amount: "60"})
	capture := call(t, e.ledger.CaptureHold, &ledgerv1.CaptureHoldRequest{
		Meta: meta(), AccountId: a, HoldId: captured, Amount: "40", Remainder: ledgerv1.Remainder_REMAINDER_RELEASE, TypeCode: "card",
		Postings: []*ledgerv1.PostingInput{leg(a, debit, "40"), leg(world, credit, "40")},
	})
	if capture.TransactionId == "" {
		t.Fatalf("capture: %v", capture)
	}
	call(t, e.ledger.ReleaseHold, &ledgerv1.ReleaseHoldRequest{Meta: meta(), AccountId: a, HoldId: hold("70", nil)})
	expiring := hold("80", timestamppb.New(e.clock.Now().Add(time.Minute).Truncate(time.Microsecond)))
	if got := call(t, e.ledger.CreateHold, &ledgerv1.CreateHoldRequest{
		Meta: meta(), AccountId: a, Kind: ledgerv1.HoldKind_HOLD_KIND_AUTHORISATION, Amount: "100000000",
	}).RejectionReason; got != "insufficient_funds" {
		t.Fatalf("a hold beyond the balance: %q", got)
	}

	// Another tenant's transaction goes to that tenant's topics.
	mine := e.tenant
	e.tenant = other
	var elsewhere string
	{
		ids := queryDB[struct{ Entity, Asset string }](e, ledgertest.DSN(e.ledgerDB, "ledger_app"), "SELECT entity_id::text, asset_id::text FROM accounts LIMIT 1")[0]
		var two []string
		for range 2 {
			two = append(two, call(t, e.ledger.OpenAccount, &ledgerv1.OpenAccountRequest{Meta: meta(), EntityId: ids.Entity, AssetId: ids.Asset, NormalSide: ledgerv1.Direction_DIRECTION_CREDIT}).AccountId)
		}
		elsewhere = call(t, e.ledger.PostTransaction, &ledgerv1.PostTransactionRequest{Meta: meta(), TypeCode: "transfer_in", Postings: []*ledgerv1.PostingInput{
			{AccountId: two[0], EntityId: ids.Entity, AssetId: ids.Asset, Direction: debit, Amount: "7"},
			{AccountId: two[1], EntityId: ids.Entity, AssetId: ids.Asset, Direction: credit, Amount: "7"},
		}}).TransactionId
	}
	e.tenant = mine
	// Core's events while the relay is being killed: two more accounts.
	for range 2 {
		e.open()
	}

	work.Wait()
	// The hold expires by the Ledger's worker, which no command caused.
	e.clock.Advance(2 * time.Minute)
	ledgerDSN := ledgertest.DSN(e.ledgerDB, "ledger_app")
	eventually(t, "the expiry of the hold", func() bool {
		return queryDB[struct{ N int }](e, ledgerDSN, "SELECT count(*) FROM hold_events WHERE hold_id = $1 AND event = 'expired'", expiring)[0].N == 1
	})
	g.chaos.Store(false)
	if t.Failed() {
		return
	}

	// What the databases say was committed, per stream in its order.
	want := map[string][]string{} // by message key and stream
	reverses := map[string]string{}
	for _, r := range queryDB[struct{ ID, Reverses string }](e, ledgerDSN, "SELECT transaction_id::text, coalesce(reverses_transaction_id::text, '') FROM transactions") {
		reverses[r.ID] = r.Reverses
	}
	type postingRow struct {
		Account, Transaction string
		Seq                  int64
		Text                 string
	}
	postings := queryDB[postingRow](e, ledgerDSN, `SELECT account_id::text, transaction_id::text, seq,
		concat_ws(' ', account_id, seq, entity_id, asset_id, CASE direction WHEN 'D' THEN 'debit' ELSE 'credit' END, amount, business_date, value_date, balance_after)
		FROM postings ORDER BY account_id, seq`)
	postingsOf := map[string][]string{}   // by transaction
	lastSeq := map[[2]string]int64{}      // by account and transaction
	bookedAfter := map[[2]string]string{} // by account and transaction
	for i, p := range postings {
		postingsOf[p.Transaction] = append(postingsOf[p.Transaction], p.Text)
		lastSeq[[2]string{p.Account, p.Transaction}] = p.Seq
		bookedAfter[[2]string{p.Account, p.Transaction}] = p.Text[strings.LastIndex(p.Text, " ")+1:]
		if i > 0 && postings[i-1].Account == p.Account && postings[i-1].Transaction == p.Transaction {
			continue
		}
		want[p.Account] = append(want[p.Account], "transaction.posted/"+p.Transaction)
		if reverses[p.Transaction] != "" {
			want[p.Account] = append(want[p.Account], "transaction.reversed/"+reverses[p.Transaction])
		}
		want[p.Account] = append(want[p.Account], "balance.changed/"+p.Transaction)
	}
	type holdRow struct {
		Hold, Account, Event string
		Seq                  int64
		Amount, Transaction  string
	}
	holds := map[string]holdRow{}
	for _, h := range queryDB[holdRow](e, ledgerDSN, "SELECT hold_id::text, account_id::text, event, event_seq, amount_after::text, coalesce(transaction_id::text, '') FROM hold_events ORDER BY hold_id, event_seq") {
		n := fmt.Sprintf("hold.%s/%s/%d", h.Event, h.Hold, h.Seq)
		holds[n] = h
		want[h.Account+" "+h.Hold] = append(want[h.Account+" "+h.Hold], n)
	}
	known := map[string]bool{} // the accounts of the Ledger
	for _, r := range queryDB[struct{ Account string }](e, ledgerDSN, "SELECT account_id::text FROM accounts") {
		known[r.Account] = true
	}
	var wantRejected []string
	for _, r := range queryDB[struct{ Key, Text string }](e, ledgerDSN, `SELECT coalesce(account_id::text, idempotency_key),
		concat_ws(' ', coalesce(account_id::text, '-'), command_type, rejection_reason) FROM commands WHERE outcome = 'rejected'`) {
		wantRejected = append(wantRejected, r.Key+" "+r.Text)
	}
	outbox := map[string][]byte{}
	for _, r := range query[struct {
		Aggregate, ID string
		Event         []byte
	}](e, "SELECT aggregate_id::text, event_id::text, event FROM outbox ORDER BY aggregate_id, seq") {
		want[r.Aggregate] = append(want[r.Aggregate], r.ID)
		outbox[r.ID] = r.Event
	}
	if len(want[a+" "+captured]) != 4 || len(want[a+" "+expiring]) != 2 || len(wantRejected) != accounts*rounds/5+2 || len(outbox) < 3*accounts {
		t.Fatalf("the workload left %v of the captured hold, %v of the expiring one, the rejections %v and %d events of Core",
			want[a+" "+captured], want[a+" "+expiring], wantRejected, len(outbox))
	}

	// streams sorts what a topic has into the streams, and reports every
	// event that arrives before the one it follows.
	streams := func(topic string, p *published, report bool) (got map[string][]string, rejected []string) {
		got = map[string][]string{}
		seenRejected := map[string]bool{}
		for key, list := range p.byKey {
			reached := map[string]int{} // by stream: how many of want have arrived
			for _, ev := range list {
				stream, n := name(ev)
				if stream == "rejected" {
					r := ev.GetTransactionRejected()
					if !seenRejected[ev.EventId] {
						rejected = append(rejected, key+" "+cmp.Or(r.AccountId, "-")+" "+r.CommandType+" "+r.Reason)
					}
					seenRejected[ev.EventId] = true
					continue
				}
				k := strings.TrimSpace(key + " " + stream)
				at := slices.Index(want[k], n)
				switch {
				case at < 0 || at > reached[k]:
					if report {
						t.Errorf("%s, stream %s: %s arrives at position %d of the stream, after %d of %d events", topic, k, n, at, reached[k], len(want[k]))
					}
				case at == reached[k]:
					reached[k]++
					got[k] = append(got[k], n)
				}
			}
		}
		return got, rejected
	}
	complete := func(all map[string]*published) bool {
		for _, topic := range []string{public, restricted} {
			got, rejected := streams(topic, all[topic], false)
			for k := range want {
				if len(got[k]) != len(want[k]) {
					return false
				}
			}
			if len(rejected) < len(wantRejected) {
				return false
			}
		}
		return len(all[topics[2]].raw) >= 4 && len(all[topics[3]].raw) >= 4
	}
	all := consume(t, complete, topics...)
	t.Logf("the relay was killed %d times and ended by itself %d times", g.kills.Load(), g.exits.Load())
	if g.kills.Load() < 5 {
		t.Errorf("the relay was killed %d times, want at least 5 for a test of restarts", g.kills.Load())
	}

	for _, topic := range []string{public, restricted} {
		p := all[topic]
		got, rejected := streams(topic, p, true)
		for k, list := range want {
			if len(got[k]) != len(list) {
				t.Errorf("%s, stream %s: %d of %d events arrived", topic, k, len(got[k]), len(list))
			}
		}
		slices.Sort(rejected)
		slices.Sort(wantRejected)
		if !slices.Equal(rejected, wantRejected) {
			t.Errorf("%s: rejections\n got %q\nwant %q", topic, rejected, wantRejected)
		}
		duplicates := 0
		for key, list := range p.byKey {
			duplicates += len(list)
			for _, ev := range list {
				eventID, err := id.Parse(ev.EventId)
				if err != nil || ev.TenantId != e.tenant.String() || ev.SchemaVersion != 1 || ev.Type == "" || events.TypeOf(ev) != ev.Type ||
					ev.Actor == "" || !eventID.Time().Equal(ev.OccurredAt.AsTime().Truncate(time.Millisecond)) {
					t.Fatalf("%s, key %s: envelope %v", topic, key, ev)
				}
				if stored, ok := outbox[ev.EventId]; ok {
					// Core's events are published as Core wrote them; the
					// value of an identifier is on the restricted topic only.
					same := bytes.Equal(stored, p.raw[ev.EventId])
					if assigned := ev.GetAccountIdentifierAssigned(); assigned != nil && topic == public {
						var full eventsv1.Event
						if err := proto.Unmarshal(stored, &full); err != nil {
							t.Fatal(err)
						}
						hidden := assigned.Value == "" && full.GetAccountIdentifierAssigned().GetValue() != ""
						full.GetAccountIdentifierAssigned().Value = ""
						same = hidden && proto.Equal(ev, &full)
					}
					if !same || key != ev.AggregateId {
						t.Errorf("%s: event %s of Core differs from its outbox row, or has the key %s", topic, ev.EventId, key)
					}
					continue
				}
				// Every account here is of the one entity; a rejection about
				// no account, or one the Ledger does not know, has none.
				wantEntity := entity
				if r := ev.GetTransactionRejected(); r != nil && !known[r.AccountId] {
					wantEntity = ""
				}
				if ev.EntityId != wantEntity {
					t.Errorf("%s: %s of %s has the entity %q, want %q", topic, ev.Type, ev.AggregateId, ev.EntityId, wantEntity)
				}
				switch payload := ev.Payload.(type) {
				case *eventsv1.Event_TransactionPosted:
					tx, account := payload.TransactionPosted.Transaction, payload.TransactionPosted.AccountId
					var texts []string
					for _, p := range tx.Postings {
						texts = append(texts, strings.Join([]string{p.AccountId, fmt.Sprint(p.Seq), p.EntityId, p.AssetId, p.Direction, p.Amount, p.BusinessDate, p.ValueDate, p.BalanceAfter}, " "))
					}
					slices.Sort(texts)
					var mine *eventsv1.Balance
					for _, b := range tx.Balances {
						if b.AccountId == account {
							mine = b
						}
					}
					at := [2]string{account, tx.TransactionId}
					if key != account || ev.AggregateId != account || !slices.Equal(texts, postingsOf[tx.TransactionId]) || len(tx.Postings) == 0 ||
						mine == nil || mine.AssetId != asset || ev.Sequence != lastSeq[at] || mine.LastSeq != lastSeq[at] || mine.Booked != bookedAfter[at] ||
						tx.ReversesTransactionId != reverses[tx.TransactionId] || !ev.OccurredAt.AsTime().Equal(tx.BookedAt.AsTime()) {
						t.Errorf("%s: transaction.posted of %s for account %s differs from the Ledger's rows: %v", topic, tx.TransactionId, account, ev)
					}
				case *eventsv1.Event_BalanceChanged:
					b := payload.BalanceChanged
					at := [2]string{b.AccountId, b.TransactionId}
					if key != b.AccountId || ev.AggregateId != key || ev.Sequence != lastSeq[at] || b.Balance.LastSeq != lastSeq[at] || b.Balance.Booked != bookedAfter[at] || b.Balance.AssetId != asset {
						t.Errorf("%s: balance.changed %v", topic, ev)
					}
				case *eventsv1.Event_TransactionReversed:
					r := payload.TransactionReversed
					if key != r.AccountId || reverses[r.ReversalTransactionId] != r.TransactionId || ev.Sequence != lastSeq[[2]string{key, r.ReversalTransactionId}] {
						t.Errorf("%s: transaction.reversed %v", topic, ev)
					}
				case *eventsv1.Event_TransactionRejected:
					if ev.Sequence != 0 || ev.AggregateId != payload.TransactionRejected.AccountId {
						t.Errorf("%s: transaction.rejected %v", topic, ev)
					}
				default:
					_, n := name(ev)
					h, ok := holds[n]
					hold, balance, transaction := holdOf(ev)
					if !ok || key != h.Account || hold.GetAccountId() != h.Account || hold.GetAmount() != h.Amount || hold.GetAssetId() != asset ||
						hold.GetEntityId() != entity || hold.GetKind() != "authorisation" || hold.GetExternalRef() != "auth-1" ||
						balance.GetAccountId() != h.Account || balance.GetAssetId() != asset || (h.Event == "captured" && transaction != h.Transaction) {
						t.Errorf("%s: %s differs from its hold_events row %v: %v", topic, n, h, ev)
					}
				}
			}
		}
		for _, list := range want {
			duplicates -= len(list)
		}
		t.Logf("%s: %d events were published more than once", topic, duplicates-len(wantRejected))
	}

	// Single events, whole.
	find := func(topic, key, n string) *eventsv1.Event {
		t.Helper()
		for _, ev := range all[topic].byKey[key] {
			if _, got := name(ev); got == n {
				return ev
			}
		}
		t.Fatalf("%s: no %s for key %s", topic, n, key)
		return nil
	}
	// The personal field is on the restricted topic and nowhere on the other.
	inClear := find(restricted, a, "transaction.posted/"+personal.TransactionId)
	withheld := find(public, a, "transaction.posted/"+personal.TransactionId)
	if tx := inClear.GetTransactionPosted().Transaction; tx.PersonalMetadata["counterparty"] != secret || len(tx.PersonalMetadata) != 1 ||
		tx.Metadata["channel"] != "app" || len(tx.Metadata) != 1 || tx.TypeCode != "transfer_in" || len(tx.Balances) != 2 {
		t.Errorf("the transaction on the restricted topic: %v", inClear)
	}
	if tx := withheld.GetTransactionPosted().Transaction; len(tx.PersonalMetadata) != 0 || tx.Metadata["channel"] != "app" {
		t.Errorf("the transaction on the public topic: %v", withheld)
	}
	if inClear.EventId != withheld.EventId || inClear.CausationId != "cause" || inClear.Actor != "test" {
		t.Errorf("the transaction's envelopes: %v, %v", inClear, withheld)
	}
	for eventID, raw := range all[public].raw {
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("event %s on the public topic has the personal value", eventID)
		}
	}
	// The rejections name their account, or none.
	for _, r := range []string{a + " " + a + " CreateHold insufficient_funds", "relay-ledger-" + fmt.Sprint(reversalKey) + " - ReverseTransaction already_reversed"} {
		if !slices.Contains(wantRejected, r) {
			t.Errorf("no rejection %q among %q", r, wantRejected)
		}
	}
	// The last balance.changed of an account nobody holds on is its balance
	// now, the limit included.
	limited := atLedger[accounts-1]
	now := call(t, e.ledger.GetBalances, &ledgerv1.GetBalancesRequest{AccountIds: []string{limited}}).Balances[0]
	var last *eventsv1.Balance
	for _, ev := range all[public].byKey[limited] {
		if b := ev.GetBalanceChanged(); b != nil && b.Balance.LastSeq == now.LastSeq {
			last = b.Balance
		}
	}
	if last == nil || now.CreditLimit != "500" || last.Booked != now.Booked || last.PendingDebit != now.PendingDebit || last.Reserved != now.Reserved ||
		last.CreditLimit != now.CreditLimit || last.Available != now.Available {
		t.Errorf("the last balance.changed of account %s is %v, its balance at the Ledger %v", limited, last, now)
	}
	// Two postings to the account: one event, with the seq of the second.
	var seqs []int64
	ev := find(public, a, "transaction.posted/"+twice.TransactionId)
	for _, p := range ev.GetTransactionPosted().Transaction.Postings {
		if p.AccountId == a {
			seqs = append(seqs, p.Seq)
		}
	}
	if !slices.Equal(seqs, []int64{ev.Sequence - 1, ev.Sequence}) {
		t.Errorf("a transaction with two postings to the account has their seqs %v and the sequence %d", seqs, ev.Sequence)
	}
	// A posting through Core carries Core's command.
	fromCore := false
	for _, ev := range all[public].byKey[atLedger[1]] {
		fromCore = fromCore || (ev.GetTransactionPosted() != nil && ev.CausationId == "relay-1-0" && ev.CorrelationId == "corr")
	}
	if !fromCore {
		t.Errorf("no transaction.posted of account %s with the causation relay-1-0", atLedger[1])
	}
	// The capture: the hold event names the transaction, and the rest is released.
	if ev := find(public, a, fmt.Sprintf("hold.captured/%s/3", captured)); ev.GetHoldCaptured().TransactionId != capture.TransactionId || ev.GetHoldCaptured().Hold.Amount != "20" {
		t.Errorf("hold.captured: %v", ev)
	}
	if ev := find(public, a, fmt.Sprintf("hold.released/%s/4", captured)); ev.GetHoldReleased().Hold.Amount != "0" {
		t.Errorf("hold.released: %v", ev)
	}
	if ev := find(public, a, fmt.Sprintf("hold.expired/%s/2", expiring)); ev.GetHoldExpired().Hold.ExpiresAt == nil || ev.CausationId != "" {
		t.Errorf("hold.expired: %v", ev)
	}
	// The other tenant's transaction is on its topics, with the personal
	// topic a copy, and on none of this tenant's.
	for _, topic := range topics[2:] {
		n := 0
		for _, list := range all[topic].byKey {
			for _, ev := range list {
				if ev.TenantId != other.String() || (ev.GetTransactionPosted() == nil && ev.GetBalanceChanged() == nil) {
					t.Errorf("%s: %v", topic, ev)
				}
				if tx := ev.GetTransactionPosted(); tx != nil && tx.Transaction.TransactionId == elsewhere {
					n++
				}
			}
		}
		if n < 2 {
			t.Errorf("%s: %d transaction.posted of the other tenant's transaction, want one per account", topic, n)
		}
	}

	// Core drops the outbox's days before today once this relay has
	// confirmed a position after them, which it does while nothing happens.
	dropped, err := coredb.DropPartitions(ctx, coretest.DSN(e.coreDB, "core_owner"), e.clock.Now(), 20*time.Second)
	if err != nil || len(dropped) != 14 || dropped[13] != "outbox_20260114" {
		t.Errorf("dropping the outbox's old days: %v, %v", dropped, err)
	}

	// The relay made the topics with the partitions it was told.
	admin, err := kgo.NewClient(kgo.SeedBrokers(broker))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	req := kmsg.NewPtrMetadataRequest()
	for _, topic := range topics {
		rt := kmsg.NewMetadataRequestTopic()
		rt.Topic = new(topic)
		req.Topics = append(req.Topics, rt)
	}
	metadata, err := req.RequestWith(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, topic := range metadata.Topics {
		if len(topic.Partitions) != 3 {
			t.Errorf("topic %s has %d partitions, want 3", *topic.Topic, len(topic.Partitions))
		}
	}
}

func holdOf(ev *eventsv1.Event) (hold *eventsv1.Hold, balance *eventsv1.Balance, transactionID string) {
	switch p := ev.Payload.(type) {
	case *eventsv1.Event_HoldCreated:
		return p.HoldCreated.Hold, p.HoldCreated.Balance, ""
	case *eventsv1.Event_HoldAdjusted:
		return p.HoldAdjusted.Hold, p.HoldAdjusted.Balance, ""
	case *eventsv1.Event_HoldCaptured:
		return p.HoldCaptured.Hold, p.HoldCaptured.Balance, p.HoldCaptured.TransactionId
	case *eventsv1.Event_HoldReleased:
		return p.HoldReleased.Hold, p.HoldReleased.Balance, ""
	case *eventsv1.Event_HoldExpired:
		return p.HoldExpired.Hold, p.HoldExpired.Balance, ""
	}
	return nil, nil, ""
}
