package e2e

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/devstack"
)

// postings is the full posting set of a Ledger transaction: per posting the
// account (customer, or the code of an internal account), D or C and the
// amount, sorted; and the transaction's metadata that is not personal.
func (e *env) postings(transactionID string) (postings string, metadata map[string]string) {
	e.t.Helper()
	type internal struct{ LedgerAccountID, Code string }
	codes := map[string]string{}
	for _, a := range query[internal](e, "SELECT ledger_account_id::text, code FROM internal_accounts") {
		codes[a.LedgerAccountID] = a.Code
	}
	txn := call(e.t, e.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: transactionID})
	var out []string
	for _, p := range txn.Postings {
		code, ok := codes[p.AccountId]
		if !ok {
			code = "customer"
		}
		out = append(out, fmt.Sprintf("%s %s %s", code, map[bool]string{true: "D", false: "C"}[p.Direction == ledgerv1.Direction_DIRECTION_DEBIT], p.Amount))
	}
	slices.Sort(out)
	return txn.TypeCode + ": " + strings.Join(out, ", "), txn.Metadata
}

func (e *env) wantPostings(what, transactionID, want string) {
	e.t.Helper()
	if got, _ := e.postings(transactionID); got != want {
		e.t.Errorf("%s:\n got %s\nwant %s", what, got, want)
	}
}

// A rail drives Core through the service listener: a payment in, a payment
// out as hold and capture, a release, and the settlement between the rail's
// own accounts. Each books the full posting set of its rule.
func TestRailCommands(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	rail := e.service("gateway")

	details := &corev1.PaymentDetails{EndToEndRef: "E2E-1", CounterpartyName: "Ada Payer", ReferenceText: "invoice 7", Identifier: "AT00"}
	in := &corev1.PostTransactionRequest{Meta: e.meta(), TypeCode: coreapp.TypeRailCredit, AccountId: account, Amount: "100", Details: details}
	credit := call(t, rail.PostTransaction, in)
	if credit.RejectionReason != "" || credit.Balance.GetBooked() != "100" {
		t.Fatalf("payment in: %v", credit)
	}
	e.wantPostings("payment in", credit.TransactionId, "SIMRAIL_CREDIT: customer C 100, simrail_settlement D 100")
	// The references are stored with the transaction, the personal fields
	// apart from it: the query does not return them.
	if _, meta := e.postings(credit.TransactionId); len(meta) != 1 || meta["end_to_end_ref"] != "E2E-1" {
		t.Errorf("metadata of the payment in: %v", meta)
	}
	// The actor of what a service does is the name in its certificate.
	if txn := call(t, e.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: credit.TransactionId}); txn.Actor != "service:gateway" {
		t.Errorf("actor of the payment in: %q", txn.Actor)
	}
	// The details are part of the payload: the key with other details is refused.
	other := proto.Clone(in).(*corev1.PostTransactionRequest)
	other.Details.ReferenceText = "invoice 8"
	if code := codeOf(rail.PostTransaction, other); code != connect.CodeAlreadyExists {
		t.Errorf("same key, other details: %v", code)
	}
	if again := call(t, rail.PostTransaction, in); !proto.Equal(again, credit) {
		t.Errorf("replay: %v, first %v", again, credit)
	}

	// A payment out: a hold lowers what is available, the capture books.
	hold := call(t, rail.CreateHold, &corev1.CreateHoldRequest{Meta: e.meta(), AccountId: account, Amount: "40", ExternalRef: "E2E-2", TypeCode: coreapp.TypeRailDebit})
	if hold.RejectionReason != "" || hold.HoldId == "" || hold.Balance.GetAvailable() != "60" || hold.Balance.GetPendingDebit() != "40" {
		t.Fatalf("hold: %v", hold)
	}
	if resp := call(t, rail.CreateHold, &corev1.CreateHoldRequest{Meta: e.meta(), AccountId: account, Amount: "61", TypeCode: coreapp.TypeRailDebit}); resp.RejectionReason != "insufficient_funds" {
		t.Errorf("a hold beyond what is available: %v", resp)
	}
	capture := &corev1.CaptureHoldRequest{
		Meta: e.meta(), AccountId: account, HoldId: hold.HoldId, Amount: "30", TypeCode: coreapp.TypeRailDebit,
		Details: &corev1.PaymentDetails{EndToEndRef: "E2E-2"},
	}
	captured := call(t, rail.CaptureHold, capture)
	// The 10 the hold had beyond the capture are released with it.
	if captured.RejectionReason != "" || captured.Balance.GetBooked() != "70" || captured.Balance.GetAvailable() != "70" {
		t.Fatalf("capture: %v", captured)
	}
	e.wantPostings("capture", captured.TransactionId, "SIMRAIL_DEBIT: customer D 30, simrail_settlement C 30")
	if txn := call(t, e.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: captured.TransactionId}); txn.HoldId != hold.HoldId {
		t.Errorf("the capture's transaction names the hold %q, want %q", txn.HoldId, hold.HoldId)
	}
	// An entry carries its transaction's type code, references and the hold
	// it captured, so a feed can replace the pending line with it; the
	// balance names the newest entry.
	entries := e.entries(account)
	if len(entries) != 2 {
		t.Fatalf("entries: %v", entries)
	}
	if c, p := entries[0], entries[1]; c.Seq != 2 || c.TypeCode != coreapp.TypeRailDebit || c.HoldId != hold.HoldId || fmt.Sprint(c.Metadata) != "map[end_to_end_ref:E2E-2]" ||
		p.TypeCode != coreapp.TypeRailCredit || p.HoldId != "" || fmt.Sprint(p.Metadata) != "map[end_to_end_ref:E2E-1]" {
		t.Errorf("entries: %v", entries)
	}
	if b := call(t, e.c.GetBalance, &corev1.GetBalanceRequest{AccountId: account}).Balance; b.LastSeq != 2 || captured.Balance.GetLastSeq() != 2 {
		t.Errorf("last_seq: balance %d, capture %d, want 2", b.LastSeq, captured.Balance.GetLastSeq())
	}
	// A hold is captured once.
	capture.Meta = e.meta()
	if resp := call(t, rail.CaptureHold, capture); resp.RejectionReason != "hold_not_found" || resp.TransactionId != "" {
		t.Errorf("a second capture: %v", resp)
	}
	// A rule that credits the customer captures nothing.
	second := call(t, rail.CreateHold, &corev1.CreateHoldRequest{Meta: e.meta(), AccountId: account, Amount: "10", TypeCode: coreapp.TypeRailDebit})
	wrong := call(t, rail.CaptureHold, &corev1.CaptureHoldRequest{Meta: e.meta(), AccountId: account, HoldId: second.HoldId, Amount: "10", TypeCode: coreapp.TypeRailCredit})
	if wrong.RejectionReason != "type_code_not_for_capture" {
		t.Errorf("a capture with a rule that credits the customer: %v", wrong)
	}
	released := call(t, rail.ReleaseHold, &corev1.ReleaseHoldRequest{Meta: e.meta(), AccountId: account, HoldId: second.HoldId})
	if released.RejectionReason != "" || released.Balance.GetAvailable() != "70" || released.Balance.GetPendingDebit() != "0" {
		t.Errorf("release: %v", released)
	}
	e.wantEntries(account, corev1.Direction_DIRECTION_CREDIT, "100", corev1.Direction_DIRECTION_DEBIT, "30")

	// The scheme settles: between the rail's own accounts.
	settle := func(typeCode, amount string) *corev1.PostInternalTransactionResponse {
		return call(t, rail.PostInternalTransaction, &corev1.PostInternalTransactionRequest{
			Meta: e.meta(), TypeCode: typeCode, AssetCode: "EUR", EntityCode: coreapp.EntityMain, Amount: amount,
		})
	}
	e.wantPostings("settlement in", settle(coreapp.TypeRailSettleIn, "100").TransactionId, "SIMRAIL_SETTLE_IN: simrail_nostro D 100, simrail_settlement C 100")
	e.wantPostings("settlement out", settle(coreapp.TypeRailSettleOut, "30").TransactionId, "SIMRAIL_SETTLE_OUT: simrail_nostro C 30, simrail_settlement D 30")
	// What is left on the rail's accounts: nothing in transit, 70 at the scheme.
	want := map[string]string{"simrail_settlement": "0", "simrail_nostro": "-70"}
	for _, a := range query[struct{ Code, LedgerAccountID string }](e, "SELECT code, ledger_account_id::text FROM internal_accounts WHERE code LIKE 'simrail%'") {
		got := call(t, e.ledger.GetBalances, &ledgerv1.GetBalancesRequest{AccountIds: []string{a.LedgerAccountID}}).Balances[0].Booked
		if got != want[a.Code] {
			t.Errorf("%s: booked %s, want %s", a.Code, got, want[a.Code])
		}
	}

	// A rule is for an account or for none.
	for what, got := range map[string]string{
		"a customer's rule without an account": settle(coreapp.TypeRailCredit, "1").RejectionReason,
		"an internal rule on an account":       call(t, rail.PostTransaction, e.post(coreapp.TypeRailSettleIn, account, "1")).RejectionReason,
		"an unknown asset": call(t, rail.PostInternalTransaction, &corev1.PostInternalTransactionRequest{
			Meta: e.meta(), TypeCode: coreapp.TypeRailSettleIn, AssetCode: "XXX", EntityCode: coreapp.EntityMain, Amount: "1"}).RejectionReason,
		"an unknown entity": call(t, rail.PostInternalTransaction, &corev1.PostInternalTransactionRequest{
			Meta: e.meta(), TypeCode: coreapp.TypeRailSettleIn, AssetCode: "EUR", EntityCode: "NONE", Amount: "1"}).RejectionReason,
	} {
		want := map[string]string{
			"a customer's rule without an account": "type_code_needs_account", "an internal rule on an account": "type_code_not_for_account",
			"an unknown asset": "asset_not_found", "an unknown entity": "entity_not_found",
		}[what]
		if got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}
}

// Who may come in at the service listener, and with what: a certificate of
// the CA that is on the allow-list, for the operations and the type codes
// listed there, with a tenant.
func TestServiceListener(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	rail := e.service("gateway")
	deposit := func() *corev1.PostTransactionRequest { return e.post(coreapp.TypeDeposit, account, "5") }

	if code := codeOf(e.service("stranger").PostTransaction, e.post(coreapp.TypeRailCredit, account, "5")); code != connect.CodePermissionDenied {
		t.Errorf("a certificate that is not on the list: %v", code)
	}
	if code := codeOf(rail.OpenAccount, &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: coreapp.EntityMain, PartyId: party}); code != connect.CodePermissionDenied {
		t.Errorf("an operation that is not the Gateway's: %v", code)
	}
	if code := codeOf(rail.ListSuspenseItems, &corev1.ListSuspenseItemsRequest{}); code != connect.CodePermissionDenied {
		t.Errorf("a query that is not the Gateway's: %v", code)
	}
	// The type codes of the rail and no other, in every command that takes one.
	if code := codeOf(rail.PostTransaction, deposit()); code != connect.CodePermissionDenied {
		t.Errorf("a deposit by the rail: %v", code)
	}
	if code := codeOf(rail.PostInternalTransaction, &corev1.PostInternalTransactionRequest{
		Meta: e.meta(), TypeCode: "SUSPENSE_APPLY_UNKNOWN_ACCOUNT", AssetCode: "EUR", EntityCode: coreapp.EntityMain, Amount: "1"}); code != connect.CodePermissionDenied {
		t.Errorf("another type code between internal accounts: %v", code)
	}
	if code := codeOf(rail.CaptureHold, &corev1.CaptureHoldRequest{Meta: e.meta(), AccountId: account, HoldId: account, Amount: "1", TypeCode: coreapp.TypeWithdrawal}); code != connect.CodePermissionDenied {
		t.Errorf("a capture as a withdrawal: %v", code)
	}
	if code := codeOf(rail.OpenSuspenseItem, &corev1.OpenSuspenseItemRequest{
		Meta: e.meta(), Reason: corev1.SuspenseReason_SUSPENSE_REASON_UNKNOWN_ACCOUNT, TypeCode: "OTHER_SUSPENSE", AssetCode: "EUR",
		EntityCode: coreapp.EntityMain, Amount: "1", Details: &corev1.PaymentDetails{EndToEndRef: "r"}}); code != connect.CodePermissionDenied {
		t.Errorf("a suspense item with another type code: %v", code)
	}
	// Staff keep every type code, the rail's among them.
	if got := e.posted(coreapp.TypeRailCredit, account, "5"); got != "" {
		t.Errorf("a payment in by the maker: %q", got)
	}

	// The tenant is the header's; without one there is no caller.
	none := e.tenant
	e.tenant = [16]byte{}
	if code := codeOf(rail.PostTransaction, e.post(coreapp.TypeRailCredit, account, "5")); code != connect.CodeUnauthenticated {
		t.Errorf("no tenant: %v", code)
	}
	e.tenant = e.newTenant()
	// Another tenant's account is not found, as one that does not exist.
	if resp := call(t, rail.PostTransaction, e.post(coreapp.TypeRailCredit, account, "5")); resp.RejectionReason != "account_not_found" {
		t.Errorf("the account of another tenant: %v", resp)
	}
	e.tenant = none

	// The staff listener takes no certificate for a token, and the service
	// listener no token for a certificate.
	_, err := e.as(devstack.Maker).CreateHold(ctx, connect.NewRequest(&corev1.CreateHoldRequest{Meta: e.meta(), AccountId: account, Amount: "1", TypeCode: coreapp.TypeRailDebit}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("a hold by the maker: %v", err)
	}
	plain := corev1connect.NewCoreServiceClient(http.DefaultClient, "https://"+e.core.ServiceAddr(), withTenant(&e.tenant))
	if _, err := plain.PostTransaction(ctx, connect.NewRequest(e.post(coreapp.TypeRailCredit, account, "5"))); err == nil {
		t.Error("a caller without a certificate was served")
	}
	e.wantBooked(account, "5")
}

func (e *env) suspend(rail corev1connect.CoreServiceClient, reason corev1.SuspenseReason, amount, ref string) *corev1.OpenSuspenseItemResponse {
	e.t.Helper()
	return call(e.t, rail.OpenSuspenseItem, &corev1.OpenSuspenseItemRequest{
		Meta: e.meta(), Reason: reason, TypeCode: coreapp.TypeRailSuspense + strings.TrimPrefix(reason.String(), "SUSPENSE_REASON_"),
		AssetCode: "EUR", EntityCode: coreapp.EntityMain, Amount: amount,
		Details: &corev1.PaymentDetails{EndToEndRef: ref, CounterpartyName: "Ada Payer", Identifier: "AT000000000000000000"},
	})
}

func (e *env) items(status string) []*corev1.SuspenseItem {
	e.t.Helper()
	return call(e.t, e.c.ListSuspenseItems, &corev1.ListSuspenseItemsRequest{Status: status}).Items
}

func (e *env) clear(item, account string) *corev1.ClearSuspenseItemResponse {
	e.t.Helper()
	req := &corev1.ClearSuspenseItemRequest{Meta: e.meta(), ItemId: item, Resolution: &corev1.ClearSuspenseItemRequest_ReturnToSender{ReturnToSender: true}}
	if account != "" {
		req.Resolution = &corev1.ClearSuspenseItemRequest_ApplyToAccountId{ApplyToAccountId: account}
	}
	return call(e.t, e.c.ClearSuspenseItem, req)
}

func (e *env) control(wantDifferences int) {
	e.t.Helper()
	if differences, err := e.core.SuspenseControl(ctx, e.tenant); err != nil || len(differences) != wantDifferences {
		e.t.Errorf("suspense control: %v %v, want %d differences", differences, err, wantDifferences)
	}
}

// Funds that cannot be applied are an item on the suspense account of the
// reason, until a maker and a checker apply it to an account or send it
// back. The account's balance is the sum of its open items throughout.
func TestSuspense(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	rail := e.service("gateway")
	unknown, closed := corev1.SuspenseReason_SUSPENSE_REASON_UNKNOWN_ACCOUNT, corev1.SuspenseReason_SUSPENSE_REASON_CLOSED_ACCOUNT
	_, checker := signIn(t, devstack.Checker)

	first := e.suspend(rail, unknown, "50", "E2E-1")
	if first.RejectionReason != "" || first.ItemId == "" {
		t.Fatalf("open an item: %v", first)
	}
	e.wantPostings("into suspense", first.TransactionId, "SIMRAIL_SUSPENSE_UNKNOWN_ACCOUNT: simrail_settlement D 50, suspense_unknown_account C 50")
	if _, meta := e.postings(first.TransactionId); meta["suspense_item_id"] != first.ItemId || meta["end_to_end_ref"] != "E2E-1" {
		t.Errorf("metadata of the posting into suspense: %v", meta)
	}
	asset, entity := e.account(account).AssetId, call(t, e.c.ListEntities, &corev1.ListEntitiesRequest{}).Entities[0].EntityId
	open := e.items("")
	if len(open) != 1 || open[0].ItemId != first.ItemId || open[0].Status != "open" || open[0].Reason != unknown || open[0].Amount != "50" ||
		open[0].Details.GetCounterpartyName() != "Ada Payer" || open[0].OpenedTransactionId != first.TransactionId || open[0].AssetId != asset {
		t.Errorf("open items: %v", open)
	}
	from := &eventsv1.Event{Type: "suspense.item_opened", CorrelationId: "corr", CausationId: e.last(), Actor: "service:gateway", EntityId: entity}
	from.Payload = &eventsv1.Event_SuspenseItemOpened{SuspenseItemOpened: &eventsv1.SuspenseItemOpened{
		ItemId: first.ItemId, Reason: "unknown_account", AssetId: asset, EntityId: entity, Amount: "50", TransactionId: first.TransactionId, EndToEndRef: "E2E-1",
	}}
	e.wantEvents("an item opened", first.ItemId, from)
	e.control(0)

	// Only the suspense commands move a suspense account, and only as the
	// item says.
	for what, got := range map[string]string{
		"into suspense without an item": call(t, rail.PostInternalTransaction, &corev1.PostInternalTransactionRequest{
			Meta: e.meta(), TypeCode: coreapp.TypeRailSuspense + "UNKNOWN_ACCOUNT", AssetCode: "EUR", EntityCode: coreapp.EntityMain, Amount: "1"}).RejectionReason,
		"out of suspense without an item": call(t, rail.PostInternalTransaction, &corev1.PostInternalTransactionRequest{
			Meta: e.meta(), TypeCode: coreapp.TypeRailSuspense + "UNKNOWN_ACCOUNT_RETURN", AssetCode: "EUR", EntityCode: coreapp.EntityMain, Amount: "1"}).RejectionReason,
		"out of suspense to an account": e.posted("SUSPENSE_APPLY_UNKNOWN_ACCOUNT", account, "1"),
	} {
		if got != "type_code_reserved" {
			t.Errorf("%s: %q, want type_code_reserved", what, got)
		}
	}
	for what, typeCode := range map[string]string{
		"the rule of another reason": coreapp.TypeRailSuspense + "CLOSED_ACCOUNT", "a rule that debits suspense": coreapp.TypeRailSuspense + "UNKNOWN_ACCOUNT_RETURN",
		"a rule without suspense": coreapp.TypeRailSettleIn,
	} {
		resp := call(t, rail.OpenSuspenseItem, &corev1.OpenSuspenseItemRequest{
			Meta: e.meta(), Reason: unknown, TypeCode: typeCode, AssetCode: "EUR", EntityCode: coreapp.EntityMain, Amount: "1",
			Details: &corev1.PaymentDetails{EndToEndRef: "x"},
		})
		if resp.RejectionReason != "type_code_not_for_suspense" || resp.ItemId != "" {
			t.Errorf("an item with %s: %v", what, resp)
		}
	}
	if n := len(e.items("")); n != 1 {
		t.Errorf("%d open items after the refusals, want 1", n)
	}

	// Applied to an account: the maker asks, the checker approves.
	if resp := e.clear("019bc186-de00-7eb7-a6f9-8dde13496cbe", account); resp.RejectionReason != "suspense_item_not_found" {
		t.Errorf("clear an item that does not exist: %v", resp)
	}
	apply := e.clear(first.ItemId, account)
	if apply.RejectionReason != "" || apply.ApprovalId == "" {
		t.Fatalf("ask to apply: %v", apply)
	}
	// A second request for the same item, to send it back: whichever is
	// approved first clears it.
	back := e.clear(first.ItemId, "")
	e.wantBooked(account, "0")
	applied := e.decide(apply.ApprovalId)
	if applied.RejectionReason != "" || applied.AccountId != account || applied.TransactionId == "" {
		t.Fatalf("apply: %v", applied)
	}
	e.wantPostings("out of suspense to the account", applied.TransactionId, "SUSPENSE_APPLY_UNKNOWN_ACCOUNT: customer C 50, suspense_unknown_account D 50")
	if _, meta := e.postings(applied.TransactionId); meta["suspense_item_id"] != first.ItemId || meta["end_to_end_ref"] != "E2E-1" {
		t.Errorf("metadata of the posting out of suspense: %v", meta)
	}
	e.wantBooked(account, "50")
	cleared := e.items("cleared")
	if len(cleared) != 1 || cleared[0].Resolution != "applied" || cleared[0].AppliedAccountId != account || cleared[0].ClearedBy != checker ||
		cleared[0].ClearedTransactionId != applied.TransactionId {
		t.Errorf("cleared items: %v", cleared)
	}
	done := &eventsv1.Event{Type: "suspense.item_cleared", CorrelationId: "corr", CausationId: e.last(), Actor: checker, EntityId: entity}
	done.Payload = &eventsv1.Event_SuspenseItemCleared{SuspenseItemCleared: &eventsv1.SuspenseItemCleared{
		ItemId: first.ItemId, Resolution: "applied", AccountId: account, TransactionId: applied.TransactionId, EndToEndRef: "E2E-1",
	}}
	e.wantEvents("an item cleared", first.ItemId, from, done)
	if resp := e.decide(back.ApprovalId); resp.RejectionReason != "suspense_item_not_open" {
		t.Errorf("clear an item a second time: %v", resp)
	}
	if resp := e.clear(first.ItemId, ""); resp.RejectionReason != "suspense_item_not_open" {
		t.Errorf("ask to clear a cleared item: %v", resp)
	}
	e.wantBooked(account, "50")
	e.control(0)

	// Sent back: out of suspense to where it came from.
	second := e.suspend(rail, closed, "20", "E2E-2")
	e.wantPostings("into suspense", second.TransactionId, "SIMRAIL_SUSPENSE_CLOSED_ACCOUNT: simrail_settlement D 20, suspense_closed_account C 20")
	returned := e.decide(e.clear(second.ItemId, "").ApprovalId)
	if returned.RejectionReason != "" || returned.AccountId != "" {
		t.Fatalf("return: %v", returned)
	}
	e.wantPostings("out of suspense to the sender", returned.TransactionId, "SIMRAIL_SUSPENSE_CLOSED_ACCOUNT_RETURN: simrail_settlement C 20, suspense_closed_account D 20")
	// The return answers the payment.
	if _, meta := e.postings(returned.TransactionId); meta["answers_ref"] != "E2E-2" {
		t.Errorf("metadata of the return: %v", meta)
	}
	// Two items of one instant have no order of their own (G4).
	items := e.items("cleared")
	at := slices.IndexFunc(items, func(i *corev1.SuspenseItem) bool { return i.ItemId == second.ItemId })
	if len(items) != 2 || at < 0 || items[at].Resolution != "returned" || items[at].AppliedAccountId != "" {
		t.Errorf("cleared items: %v", items)
	}

	// What the Ledger refuses leaves the item open for another clearing.
	third := e.suspend(rail, unknown, "7", "E2E-3")
	blocked := e.clear(third.ItemId, account)
	e.block(account, false, true)
	if resp := e.decide(blocked.ApprovalId); resp.RejectionReason != "credits_blocked" || resp.TransactionId != "" {
		t.Errorf("apply to an account that takes no credits: %v", resp)
	}
	if items := e.items(""); len(items) != 1 || items[0].ItemId != third.ItemId || items[0].Resolution != "" {
		t.Errorf("open items after the refused clearing: %v", items)
	}
	e.control(0)
	// An account that is not active, or of another tenant, takes no item.
	pending := e.approve(e.requestOpen(e.known("someone-unverified"))).AccountId
	if resp := e.clear(third.ItemId, pending); resp.RejectionReason != "account_not_active" {
		t.Errorf("apply to a pending account: %v", resp)
	}
	if resp := e.clear(third.ItemId, third.ItemId); resp.RejectionReason != "account_not_found" {
		t.Errorf("apply to an account that does not exist: %v", resp)
	}

	// The control: a posting to a suspense account that no item explains.
	type internal struct{ Code, LedgerAccountID string }
	accounts := map[string]string{}
	for _, a := range query[internal](e, "SELECT code, ledger_account_id::text FROM internal_accounts") {
		accounts[a.Code] = a.LedgerAccountID
	}
	stray := func(from, to string) {
		posting := func(code string, d ledgerv1.Direction) *ledgerv1.PostingInput {
			return &ledgerv1.PostingInput{AccountId: accounts[code], EntityId: entity, AssetId: asset, Direction: d, Amount: "3"}
		}
		resp := call(t, e.ledger.PostTransaction, &ledgerv1.PostTransactionRequest{
			Meta: &ledgerv1.CommandMeta{IdempotencyKey: "stray:" + from, Actor: "test", IssuedAt: timestamppb.New(e.clock.Now())}, TypeCode: "STRAY",
			Postings: []*ledgerv1.PostingInput{posting(from, ledgerv1.Direction_DIRECTION_DEBIT), posting(to, ledgerv1.Direction_DIRECTION_CREDIT)},
		})
		if resp.RejectionReason != "" {
			t.Fatalf("stray posting: %v", resp)
		}
	}
	stray("simrail_settlement", "suspense_closed_account")
	e.control(1)
	stray("suspense_closed_account", "simrail_settlement")
	e.control(0)
}
