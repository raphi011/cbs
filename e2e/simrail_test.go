package e2e

import (
	"bytes"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	gatewayv1 "github.com/raphi011/cbs/api/gen/cbs/gateway/v1"
	"github.com/raphi011/cbs/api/gen/cbs/gateway/v1/gatewayv1connect"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	coreapp "github.com/raphi011/cbs/core/app"
	gatewaydb "github.com/raphi011/cbs/gateway/db"
	"github.com/raphi011/cbs/gateway/gatewaytest"
	"github.com/raphi011/cbs/platform/idempotency"
	"github.com/raphi011/cbs/platform/mtls"
)

// rail is the gateway binary's simulated rail against the env's Core, with
// the relay that brings it Core's events.
type rail struct {
	e  *env
	c  gatewayv1connect.SimRailServiceClient
	db string // the Gateway's database
}

// idle waits until the rail has worked every message it was given.
func (r *rail) idle() {
	r.e.t.Helper()
	eventually(r.e.t, "the rail's jobs done", func() bool {
		return queryDB[struct{ N int }](r.e, gatewaytest.DSN(r.db, "gateway_app"), "SELECT count(*) FROM river_job WHERE finalized_at IS NULL")[0].N == 0
	})
}

// wallClock lets Core, on the test clock, take the commands of the rail,
// which runs as a binary on the system's clock, months ahead.
func wallClock(cfg *coreapp.Config) {
	const year = 365 * 24 * time.Hour
	cfg.Idempotency = idempotency.Window{Window: 24 * time.Hour, Margin: 100 * year, Skew: 50 * year}
}

func startRail(e *env) *rail {
	t := e.t
	t.Helper()
	startGateway(e)
	deleteTopics(t, "cbs."+e.tenant.String()+".events", "cbs."+e.tenant.String()+".events.restricted")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	files := mtls.DevFiles(e.certs, "gateway")
	// The rail runs on the system's clock: its outbox needs today.
	database := e.gatewayDatabase()
	if err := gatewaydb.EnsurePartitions(ctx, gatewaytest.DSN(database, "gateway_owner"), time.Now().AddDate(0, 0, -1), time.Now().AddDate(0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd := exec.Command(gatewayBinary(t), "simrail", "-addr", addr, "-brokers", broker, "-core-url", "https://"+e.core.ServiceAddr(),
		"-core-tls-ca", files.CA, "-core-tls-cert", files.Cert, "-core-tls-key", files.Key,
		// A group of its own: another test's rail takes none of this one's events.
		"-group", "cbs-simrail-"+database, "-metadata-interval", "500ms", "-step-retry", "200ms")
	cmd.Env = append(os.Environ(), "GATEWAY_APP_DSN="+gatewaytest.DSN(database, "gateway_app"), "OTEL_EXPORTER_OTLP_ENDPOINT=")
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("the rail's log:\n%s", stderr.String())
		}
	})
	eventually(t, "the rail listening", func() bool {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
	return &rail{e: e, db: database, c: gatewayv1connect.NewSimRailServiceClient(http.DefaultClient, "http://"+addr, withTenant(&e.tenant))}
}

func paymentIn(ref, identifier, amount string) *gatewayv1.RailMessage {
	return &gatewayv1.RailMessage{Kind: &gatewayv1.RailMessage_PaymentIn{PaymentIn: &gatewayv1.PaymentIn{
		Ref: ref, IdentifierType: "legacy", Identifier: identifier, Amount: amount, CounterpartyName: "Ada Payer", ReferenceText: "invoice " + ref,
	}}}
}

func accept(ref string) *gatewayv1.RailMessage {
	return &gatewayv1.RailMessage{Kind: &gatewayv1.RailMessage_Accept{Accept: &gatewayv1.PaymentAnswer{Ref: ref}}}
}

func reject(ref string) *gatewayv1.RailMessage {
	return &gatewayv1.RailMessage{Kind: &gatewayv1.RailMessage_Reject{Reject: &gatewayv1.PaymentAnswer{Ref: ref}}}
}

func returned(ref string) *gatewayv1.RailMessage {
	return &gatewayv1.RailMessage{Kind: &gatewayv1.RailMessage_Return{Return: &gatewayv1.PaymentAnswer{Ref: ref}}}
}

func settle(cycle string) *gatewayv1.RailMessage {
	return &gatewayv1.RailMessage{Kind: &gatewayv1.RailMessage_Settle{Settle: &gatewayv1.Settle{Cycle: cycle}}}
}

// deliver hands the rail a file and returns how many of its payments the
// rail already had.
func (r *rail) deliver(messages ...*gatewayv1.RailMessage) int32 {
	r.e.t.Helper()
	return call(r.e.t, r.c.Deliver, &gatewayv1.DeliverRequest{Messages: messages}).Duplicates
}

func (r *rail) send(ref, identifier, amount string) bool {
	r.e.t.Helper()
	return call(r.e.t, r.c.SendPayment, &gatewayv1.SendPaymentRequest{
		Ref: ref, IdentifierType: "legacy", Identifier: identifier, Amount: amount, CounterpartyName: "Bob Payee", ReferenceText: "rent",
	}).Duplicate
}

// want waits until the payment has the status and returns it.
func (r *rail) want(ref, status string) *gatewayv1.GetPaymentResponse {
	r.e.t.Helper()
	var p *gatewayv1.GetPaymentResponse
	eventually(r.e.t, "payment "+ref+" "+status, func() bool {
		resp, err := r.c.GetPayment(ctx, connect.NewRequest(&gatewayv1.GetPaymentRequest{Ref: ref}))
		if err != nil {
			return false
		}
		p = resp.Msg
		return p.Status == status
	})
	return p
}

// wantInternal waits until the tenant's internal accounts have the booked
// balances, by code.
func (e *env) wantInternal(want map[string]string) {
	e.t.Helper()
	got := map[string]string{}
	deadline := time.Now().Add(30 * time.Second)
	for same := false; !same && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		same = true
		for _, a := range query[struct{ Code, LedgerAccountID string }](e, "SELECT code, ledger_account_id::text FROM internal_accounts") {
			if _, ok := want[a.Code]; ok {
				got[a.Code] = call(e.t, e.ledger.GetBalances, &ledgerv1.GetBalancesRequest{AccountIds: []string{a.LedgerAccountID}}).Balances[0].Booked
				same = same && got[a.Code] == want[a.Code]
			}
		}
		if same {
			return
		}
	}
	e.t.Errorf("internal accounts: %v, want %v", got, want)
}

// named opens an active account and gives it a legacy number.
func (e *env) named(number string) string {
	e.t.Helper()
	account := e.open()
	if resp := e.assign(account, "legacy", number); resp.RejectionReason != "" {
		e.t.Fatalf("assign %s: %v", number, resp)
	}
	return account
}

// Payments in on the simulated rail: the adapter resolves the identifier
// and books on the account, in suspense or not at all. A file that is
// delivered twice books once, and the suspense accounts hold exactly their
// open items throughout (the control runs when the test ends, too).
func TestRailPaymentsIn(t *testing.T) {
	e := newEnv(t, wallClock, withHook(t, &hook{answer: veto}))
	account := e.named("L-1")
	gone := e.named("L-2")
	e.closeAccount(gone)
	pending := e.approve(e.requestOpen(e.known("someone-unverified"))).AccountId
	e.assign(pending, "legacy", "L-3")
	blocked := e.named("L-4")
	e.block(blocked, false, true)
	r := startRail(e)

	file := []*gatewayv1.RailMessage{
		paymentIn("in-1", "L-1", "100"), paymentIn("in-2", "L-none", "50"), paymentIn("in-3", "L-2", "20"),
		paymentIn("in-4", "L-3", "7"), paymentIn("in-5", "L-4", "8"),
	}
	if n := r.deliver(file...); n != 0 {
		t.Errorf("the first delivery had %d duplicates", n)
	}
	if n := r.deliver(file...); n != 5 {
		t.Errorf("the second delivery had %d duplicates, want 5", n)
	}
	if p := r.want("in-1", "posted"); p.AccountId != account || p.Direction != "in" || p.Amount != "100" {
		t.Errorf("in-1: %v", p)
	}
	unknown, closed := r.want("in-2", "suspense"), r.want("in-3", "suspense")
	if p := r.want("in-4", "rejected"); p.Reason != "account_not_active" {
		t.Errorf("a payment for a pending account: %v", p)
	}
	if p := r.want("in-5", "rejected"); p.Reason != "credits_blocked" {
		t.Errorf("a payment for an account that takes no credits: %v", p)
	}

	// Booked once, with the full posting set and the payment's details.
	e.wantEntries(account, corev1.Direction_DIRECTION_CREDIT, "100")
	credit := e.entries(account)[0].TransactionId
	e.wantPostings("payment in", credit, "SIMRAIL_CREDIT: customer C 100, simrail_settlement D 100")
	if _, meta := e.postings(credit); meta["end_to_end_ref"] != "in-1" {
		t.Errorf("metadata of the payment in: %v", meta)
	}
	if txn := call(t, e.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: credit}); txn.Actor != "service:gateway" {
		t.Errorf("actor of the payment in: %q", txn.Actor)
	}
	items := map[string]*corev1.SuspenseItem{}
	for _, i := range e.items("") {
		items[i.ItemId] = i
	}
	if len(items) != 2 {
		t.Fatalf("%d open items, want 2: %v", len(items), items)
	}
	if i := items[unknown.SuspenseItemId]; i == nil || i.Reason != corev1.SuspenseReason_SUSPENSE_REASON_UNKNOWN_ACCOUNT || i.Amount != "50" ||
		i.Details.GetIdentifier() != "L-none" || i.Details.GetCounterpartyName() != "Ada Payer" || i.Details.GetEndToEndRef() != "in-2" {
		t.Errorf("the item of the unknown account: %v", i)
	} else {
		e.wantPostings("into suspense", i.OpenedTransactionId, "SIMRAIL_SUSPENSE_UNKNOWN_ACCOUNT: simrail_settlement D 50, suspense_unknown_account C 50")
	}
	if i := items[closed.SuspenseItemId]; i == nil || i.Reason != corev1.SuspenseReason_SUSPENSE_REASON_CLOSED_ACCOUNT || i.Amount != "20" {
		t.Errorf("the item of the closed account: %v", i)
	} else {
		e.wantPostings("into suspense", i.OpenedTransactionId, "SIMRAIL_SUSPENSE_CLOSED_ACCOUNT: simrail_settlement D 20, suspense_closed_account C 20")
	}
	e.control(0)
	// Nothing was booked for the two that went back.
	e.wantInternal(map[string]string{"simrail_settlement": "-170", "suspense_unknown_account": "50", "suspense_closed_account": "20"})

	// The rail remembers what L-1 names. When the identifier moves, Core's
	// event makes it ask again: without it the next payments would go to
	// the first account for as long as the entry lives.
	second := e.named("L-9")
	e.approve(e.move("legacy", "L-1", second).ApprovalId)
	paid, n := "100", 0
	eventually(t, "a payment for the moved identifier on its new account", func() bool {
		n++
		ref := "moved-" + strconv.Itoa(n)
		r.deliver(paymentIn(ref, "L-1", "1"))
		p := r.want(ref, "posted")
		if p.AccountId == account {
			paid = strconv.Itoa(100 + n)
		}
		return p.AccountId == second
	})
	e.wantBooked(account, paid)
	e.wantBooked(second, "1")

	// The rail remembers that L-1 names the second account. Once that one
	// is closing, Core refuses the booking: the rail asks again and holds
	// the payment in suspense.
	if got := e.posted(coreapp.TypeWithdrawal, second, "1"); got != "" {
		t.Fatalf("withdraw: %s", got)
	}
	e.approve(call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: second}).ApprovalId)
	r.deliver(paymentIn("in-6", "L-1", "9"))
	late := r.want("in-6", "suspense")
	if got := e.complete(second); got != "" {
		t.Fatalf("closure: %s", got)
	}
	e.control(0)

	// Staff clear the items: Core's event moves the payment on. One is
	// applied to the account, one goes back to the scheme.
	e.decide(e.clear(unknown.SuspenseItemId, account).ApprovalId)
	if p := r.want("in-2", "applied"); p.AccountId != account {
		t.Errorf("the applied payment: %v", p)
	}
	e.decide(e.clear(closed.SuspenseItemId, "").ApprovalId)
	r.want("in-3", "returned")
	e.decide(e.clear(late.SuspenseItemId, "").ApprovalId)
	r.want("in-6", "returned")

	// The rail's own facts, from the Gateway's outbox: a payment is
	// received once however often its file arrives, and one that goes back
	// says so. What the rail said of the parties is on the restricted
	// topic only.
	public, restricted := "cbs."+e.tenant.String()+".events", "cbs."+e.tenant.String()+".events.restricted"
	topics := consume(t, func(got map[string]*published) bool {
		for _, topic := range got {
			if len(topic.byKey["simrail:in-1"]) < 1 || len(topic.byKey["simrail:in-3"]) < 2 || len(topic.byKey["simrail:in-4"]) < 2 {
				return false
			}
		}
		return true
	}, public, restricted)
	for topic, personal := range map[string]bool{public: false, restricted: true} {
		got := topics[topic].byKey
		received := got["simrail:in-1"][0]
		want := &eventsv1.PaymentReceived{Rail: "simrail", Ref: "in-1", AssetCode: "EUR", Amount: "100", IdentifierType: "legacy"}
		if personal {
			want.Identifier, want.CounterpartyName, want.ReferenceText = "L-1", "Ada Payer", "invoice in-1"
		}
		if len(got["simrail:in-1"]) != 1 || received.Type != "payment.received" || received.Sequence != 1 || received.CorrelationId != "in-1" ||
			received.Actor != "gateway:simrail" || received.EntityId != e.entityID() || !proto.Equal(received.GetPaymentReceived(), want) {
			t.Errorf("%s: events of in-1: %v, want one payment.received with %v", topic, got["simrail:in-1"], want)
		}
		for ref, want := range map[string]*eventsv1.PaymentReturned{
			"in-3": {Rail: "simrail", Ref: "in-3", Direction: "in", AssetCode: "EUR", Amount: "20"},
			"in-4": {Rail: "simrail", Ref: "in-4", Direction: "in", AssetCode: "EUR", Amount: "7", Reason: "account_not_active"},
		} {
			events := got["simrail:"+ref]
			if len(events) != 2 || events[0].Type != "payment.received" || events[1].Type != "payment.returned" || events[1].Sequence != 2 ||
				events[1].EntityId != e.entityID() || !proto.Equal(events[1].GetPaymentReturned(), want) {
				t.Errorf("%s: events of %s: %v, want payment.received and payment.returned with %v", topic, ref, events, want)
			}
		}
	}

	// The scheme settles, and says so twice. In: 100 and the n to L-1, 50,
	// 20 and 9 into suspense. Out: the 20 and the 9 that went back.
	total := 100 + n + 50 + 20 + 9
	r.deliver(settle("c1"), settle("c1"))
	e.wantInternal(map[string]string{
		"simrail_settlement": "0", "simrail_nostro": "-" + strconv.Itoa(total-29), "suspense_unknown_account": "0", "suspense_closed_account": "0",
	})
	// A cycle takes its postings once: the first, delivered again after
	// more was booked, changes nothing, and the next takes the rest.
	r.deliver(paymentIn("in-7", "L-none", "3"))
	r.want("in-7", "suspense")
	r.deliver(settle("c1"))
	r.idle()
	e.wantInternal(map[string]string{"simrail_settlement": "-3", "simrail_nostro": "-" + strconv.Itoa(total-29)})
	r.deliver(settle("c2"))
	e.wantInternal(map[string]string{"simrail_settlement": "0", "simrail_nostro": "-" + strconv.Itoa(total-26)})

	// A payment the screening hook vetoes waits in screening suspense. Its
	// case ends frozen: the money is on the frozen account, so for the rail
	// the payment is applied, not sent back.
	policy := call(t, e.c.SetHookPolicy, &corev1.SetHookPolicyRequest{
		Meta: e.meta(), TypeCode: coreapp.TypeRailCredit, Mode: corev1.HookMode_HOOK_MODE_FAIL_CLOSED, TimeoutMs: 2000,
		VetoAction: corev1.VetoAction_VETO_ACTION_DIVERT, DivertTypeCode: coreapp.TypeRailSuspense + "SCREENING",
	})
	e.decide(policy.ApprovalId)
	e.assign(account, "legacy", "L-10") // L-1 has moved to the second account
	r.deliver(paymentIn("in-8", "L-10", "4"))
	vetoed := r.want("in-8", "suspense")
	e.approve(e.freeze(account).ApprovalId)
	frozen := call(t, e.c.ClearSuspenseItem, &corev1.ClearSuspenseItemRequest{
		Meta: e.meta(), ItemId: vetoed.SuspenseItemId, Resolution: &corev1.ClearSuspenseItemRequest_FreezeOnAccountId{FreezeOnAccountId: account},
	})
	if frozen.RejectionReason != "" {
		t.Fatalf("freeze the item of %v: %v, open items %v", vetoed, frozen, e.items("open"))
	}
	e.decide(frozen.ApprovalId)
	if p := r.want("in-8", "applied"); p.AccountId != account {
		t.Errorf("the frozen payment: %v", p)
	}
	if b := e.balance(account); b.Reserved != b.Booked || b.Available != "0" {
		t.Errorf("the frozen account: %v", b)
	}
}

// Payments out on the simulated rail: a hold, then the scheme's answer,
// which may come before the payment, twice, or long after. A payment that
// comes back when its account is closed is held in suspense.
func TestRailPaymentsOut(t *testing.T) {
	e := newEnv(t, wallClock)
	account := e.named("L-1")
	if got := e.posted(coreapp.TypeDeposit, account, "100"); got != "" {
		t.Fatalf("deposit: %s", got)
	}
	r := startRail(e)
	balance := func() *corev1.Balance {
		return call(t, e.c.GetBalance, &corev1.GetBalanceRequest{AccountId: account}).Balance
	}

	// The scheme's answer overtakes the payment: it waits for the hold.
	r.deliver(accept("out-1"))
	time.Sleep(500 * time.Millisecond)
	if r.send("out-1", "L-1", "40") {
		t.Error("the first request of out-1 is a duplicate")
	}
	if p := r.want("out-1", "captured"); p.AccountId != account || p.Direction != "out" {
		t.Errorf("out-1: %v", p)
	}
	capture := e.entries(account)[0].TransactionId
	e.wantPostings("capture", capture, "SIMRAIL_DEBIT: customer D 40, simrail_settlement C 40")
	if _, meta := e.postings(capture); meta["end_to_end_ref"] != "out-1" {
		t.Errorf("metadata of the capture: %v", meta)
	}
	// Asked and answered again: nothing more happens.
	if !r.send("out-1", "L-1", "40") {
		t.Error("the second request of out-1 is not a duplicate")
	}
	r.deliver(accept("out-1"))

	// Rejected before the capture: the hold goes.
	r.send("out-2", "L-1", "30")
	r.want("out-2", "held")
	if b := balance(); b.Booked != "60" || b.Available != "30" {
		t.Errorf("with a hold of 30: %v", b)
	}
	r.deliver(reject("out-2"), reject("out-2"))
	r.want("out-2", "released")
	if b := balance(); b.Booked != "60" || b.Available != "60" {
		t.Errorf("after the release: %v", b)
	}

	// No hold, no payment, whatever the scheme says later.
	r.send("out-3", "L-1", "1000")
	if p := r.want("out-3", "refused"); p.Reason != "insufficient_funds" {
		t.Errorf("a payment beyond the balance: %v", p)
	}
	r.send("out-4", "L-none", "1")
	if p := r.want("out-4", "refused"); p.Reason != "unknown_account" {
		t.Errorf("a payment from an account that does not exist: %v", p)
	}
	r.deliver(accept("out-3"), reject("out-4"))

	// Returned after the capture, twice in one file: one new credit that
	// answers the payment.
	r.deliver(returned("out-1"), returned("out-1"))
	r.want("out-1", "returned")
	e.wantEntries(account, corev1.Direction_DIRECTION_CREDIT, "100", corev1.Direction_DIRECTION_DEBIT, "40", corev1.Direction_DIRECTION_CREDIT, "40")
	back := e.entries(account)[0].TransactionId
	e.wantPostings("return", back, "SIMRAIL_RETURN: customer C 40, simrail_settlement D 40")
	if _, meta := e.postings(back); meta["answers_ref"] != "out-1" {
		t.Errorf("metadata of the return: %v", meta)
	}

	// A late return: the payment is settled and the account closed when it
	// comes back.
	r.send("out-5", "L-1", "60")
	r.want("out-5", "held")
	r.deliver(accept("out-5"))
	r.want("out-5", "captured")
	r.deliver(settle("c1"))
	// Out 40 and 60, in the 40 that came back.
	e.wantInternal(map[string]string{"simrail_settlement": "0", "simrail_nostro": "60"})
	if got := e.posted(coreapp.TypeWithdrawal, account, "40"); got != "" {
		t.Fatalf("withdraw: %s", got)
	}
	e.closeAccount(account)
	r.deliver(returned("out-5"))
	late := r.want("out-5", "suspense")
	items := e.items("")
	if len(items) != 1 || items[0].ItemId != late.SuspenseItemId || items[0].Reason != corev1.SuspenseReason_SUSPENSE_REASON_CLOSED_ACCOUNT ||
		items[0].Amount != "60" || items[0].Details.GetAnswersRef() != "out-5" {
		t.Fatalf("the item of the late return: %v", items)
	}
	e.wantPostings("late return", items[0].OpenedTransactionId, "SIMRAIL_SUSPENSE_CLOSED_ACCOUNT: simrail_settlement D 60, suspense_closed_account C 60")
	e.control(0)
	r.deliver(settle("c2"))
	e.wantInternal(map[string]string{"simrail_settlement": "0", "simrail_nostro": "0", "suspense_closed_account": "60"})
	e.wantEntries(account, corev1.Direction_DIRECTION_CREDIT, "100", corev1.Direction_DIRECTION_DEBIT, "40", corev1.Direction_DIRECTION_CREDIT, "40",
		corev1.Direction_DIRECTION_DEBIT, "60", corev1.Direction_DIRECTION_DEBIT, "40")
}
