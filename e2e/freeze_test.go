package e2e

import (
	"testing"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	coreapp "github.com/raphi011/cbs/core/app"
)

func (e *env) freeze(account string) *corev1.FreezeAccountResponse {
	e.t.Helper()
	return call(e.t, e.c.FreezeAccount, &corev1.FreezeAccountRequest{Meta: e.meta(), AccountId: account, AuthorityRef: "order 7"})
}

func (e *env) unfreeze(account string) *corev1.UnfreezeAccountResponse {
	e.t.Helper()
	return call(e.t, e.c.UnfreezeAccount, &corev1.UnfreezeAccountRequest{Meta: e.meta(), AccountId: account})
}

// wantHeld asserts booked, reserved and available of an account.
func (e *env) wantHeld(what, account, booked, reserved, available string) {
	e.t.Helper()
	if b := e.balance(account); b.Booked != booked || b.Reserved != reserved || b.Available != available {
		e.t.Errorf("%s: booked %s, reserved %s, available %s; want %s, %s, %s", what, b.Booked, b.Reserved, b.Available, booked, reserved, available)
	}
}

// A full freeze (ch. 2): debits are blocked and the account's money is in a
// hold that every later credit goes into, so nothing is spendable and all of
// it is on the account. Each step needs a checker. Unfreezing gives it back.
func TestFreeze(t *testing.T) {
	h := &hook{answer: veto}
	e := newEnv(t, withHook(t, h))
	account, other := e.open(), e.open()
	rail := e.service("gateway")
	if got := e.posted(coreapp.TypeDeposit, account, "100"); got != "" {
		t.Fatal(got)
	}
	e.approve(e.limit(account, "40"))

	// Nothing changes before the checker approves.
	asked := e.freeze(account)
	if a := e.account(account); asked.RejectionReason != "" || asked.ApprovalId == "" || a.Frozen || a.BlockDebits {
		t.Fatalf("the request to freeze: %v, account %v", asked, a)
	}
	e.approve(asked.ApprovalId)
	a := e.account(account)
	if !a.Frozen || !a.BlockDebits || a.BlockCredits {
		t.Fatalf("the frozen account: %v", a)
	}
	// The account's own money is held, the overdraft line is not: it is
	// blocked with the debits.
	e.wantHeld("frozen", account, "100", "100", "40")
	events := e.events(account)
	blocked := events[len(events)-1].GetAccountBlocked()
	if blocked == nil || !blocked.Frozen || !blocked.BlockDebits || blocked.FreezeHoldId == "" || blocked.AuthorityRef != "order 7" || blocked.AccountId != account {
		t.Fatalf("the event of the freeze: %v", events[len(events)-1])
	}
	if got := e.posted(coreapp.TypeWithdrawal, account, "1"); got != "debits_blocked" {
		t.Errorf("a withdrawal from a frozen account: %q", got)
	}
	// A credit still books, and is held in its own transaction.
	credit := call(t, e.c.PostTransaction, e.post(coreapp.TypeDeposit, account, "20"))
	e.wantPostings("a credit to a frozen account", credit.TransactionId, "DEPOSIT: cash_clearing D 20, customer C 20")
	e.wantHeld("after a credit", account, "120", "120", "40")

	// The freeze is lifted as a whole, by its own command, and no rail
	// releases its hold. Another change of the constraints keeps it.
	if got := e.freeze(account).RejectionReason; got != "account_frozen" {
		t.Errorf("a second freeze: %q", got)
	}
	if got := call(t, e.c.UnblockAccount, &corev1.UnblockAccountRequest{Meta: e.meta(), AccountId: account, Debits: true}).RejectionReason; got != "account_frozen" {
		t.Errorf("lifting the debit block of a freeze: %q", got)
	}
	if got := call(t, rail.ReleaseHold, &corev1.ReleaseHoldRequest{Meta: e.meta(), AccountId: account, HoldId: blocked.FreezeHoldId}).RejectionReason; got != "hold_not_found" {
		t.Errorf("a rail releasing the freeze hold: %q", got)
	}
	e.approve(e.limit(account, "0"))
	if got := e.posted(coreapp.TypeDeposit, account, "5"); got != "" {
		t.Fatal(got)
	}
	e.wantHeld("after a change of the limit and a credit", account, "125", "125", "0")
	if a := e.account(account); !a.Frozen || !a.BlockDebits {
		t.Errorf("the account after a change of the limit: %v", a)
	}

	// A screening case that ends frozen: the vetoed credit is applied to the
	// frozen account and held there. It needs the freeze, and a screening item.
	policy := call(t, e.c.SetHookPolicy, &corev1.SetHookPolicyRequest{
		Meta: e.meta(), TypeCode: coreapp.TypeRailCredit, Mode: corev1.HookMode_HOOK_MODE_FAIL_CLOSED, TimeoutMs: 2000,
		VetoAction: corev1.VetoAction_VETO_ACTION_DIVERT, DivertTypeCode: coreapp.TypeRailSuspense + "SCREENING",
	})
	if d := e.decide(policy.ApprovalId); policy.RejectionReason != "" || d.RejectionReason != "" {
		t.Fatalf("set the policy: %v, %v", policy, d)
	}
	in := e.post(coreapp.TypeRailCredit, account, "30")
	in.Details = &corev1.PaymentDetails{EndToEndRef: "E2E-1", CounterpartyName: "Evil Corp"}
	diverted := call(t, rail.PostTransaction, in)
	if diverted.RejectionReason != "screening_diverted" || diverted.SuspenseItemId == "" {
		t.Fatalf("a vetoed credit: %v", diverted)
	}
	onto := func(item, account string) *corev1.ClearSuspenseItemResponse {
		t.Helper()
		return call(t, e.c.ClearSuspenseItem, &corev1.ClearSuspenseItemRequest{
			Meta: e.meta(), ItemId: item, Resolution: &corev1.ClearSuspenseItemRequest_FreezeOnAccountId{FreezeOnAccountId: account},
		})
	}
	if got := onto(diverted.SuspenseItemId, other).RejectionReason; got != "account_not_frozen" {
		t.Errorf("frozen on an account that is not: %q", got)
	}
	unknown := e.suspend(rail, corev1.SuspenseReason_SUSPENSE_REASON_UNKNOWN_ACCOUNT, "7", "E2E-2")
	if got := onto(unknown.ItemId, account).RejectionReason; unknown.ItemId == "" || got != "suspense_item_not_screening" {
		t.Errorf("an item that is no screening case, frozen: %q", got)
	}
	cleared := e.decide(onto(diverted.SuspenseItemId, account).ApprovalId)
	if cleared.RejectionReason != "" || cleared.AccountId != account {
		t.Fatalf("freeze the item on the account: %v", cleared)
	}
	e.wantPostings("the frozen item", cleared.TransactionId, "SUSPENSE_APPLY_SCREENING: customer C 30, suspense_screening D 30")
	e.wantHeld("with the frozen item", account, "155", "155", "0")
	if items := e.items("cleared"); len(items) != 1 || items[0].Resolution != "frozen" || items[0].ItemId != diverted.SuspenseItemId {
		t.Errorf("cleared items: %v", items)
	}
	itemEvents := e.events(diverted.SuspenseItemId)
	if c := itemEvents[len(itemEvents)-1].GetSuspenseItemCleared(); c == nil || c.Resolution != "frozen" || c.AccountId != account {
		t.Errorf("the event of the clearing: %v", itemEvents[len(itemEvents)-1])
	}

	// A frozen account does not complete its closure (ch. 9).
	closing := e.open()
	e.approve(e.freeze(closing).ApprovalId)
	e.approve(call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: closing}).ApprovalId)
	if got := e.complete(closing); got != "account_frozen" {
		t.Errorf("closure of a frozen account: %q", got)
	}
	e.approve(e.unfreeze(closing).ApprovalId)
	if got := e.complete(closing); got != "" {
		t.Errorf("closure once the freeze is lifted: %q", got)
	}

	// Unfrozen: the hold is released and the debit block lifted, by a checker.
	lifted := e.unfreeze(account)
	if a := e.account(account); lifted.RejectionReason != "" || !a.Frozen {
		t.Fatalf("the request to unfreeze: %v, account %v", lifted, a)
	}
	e.approve(lifted.ApprovalId)
	if a := e.account(account); a.Frozen || a.BlockDebits {
		t.Errorf("the account after the freeze: %v", a)
	}
	e.wantHeld("unfrozen", account, "155", "0", "155")
	events = e.events(account)
	want := &eventsv1.AccountUnblocked{AccountId: account}
	if got := events[len(events)-1].GetAccountUnblocked(); got == nil || got.Frozen != want.Frozen || got.BlockDebits != want.BlockDebits || got.AccountId != want.AccountId {
		t.Errorf("the event of the unfreeze: %v", events[len(events)-1])
	}
	if got := e.posted(coreapp.TypeWithdrawal, account, "155"); got != "" {
		t.Errorf("a withdrawal after the freeze: %q", got)
	}
	if got := e.posted(coreapp.TypeDeposit, account, "1"); got != "" {
		t.Fatal(got)
	}
	e.wantHeld("a credit after the freeze", account, "1", "0", "1")
	if got := e.unfreeze(account).RejectionReason; got != "account_not_frozen" {
		t.Errorf("unfreezing an account that is not frozen: %q", got)
	}
	// The unknown-account item is still open: one difference less than none.
	e.control(0)
}
