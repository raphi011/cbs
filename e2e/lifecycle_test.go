package e2e

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
)

const (
	debit  = corev1.Direction_DIRECTION_DEBIT
	credit = corev1.Direction_DIRECTION_CREDIT
)

func (e *env) account(account string) *corev1.Account {
	e.t.Helper()
	return call(e.t, e.c.GetAccount, &corev1.GetAccountRequest{AccountId: account}).Account
}

func (e *env) balance(account string) *corev1.Balance {
	e.t.Helper()
	return call(e.t, e.c.GetBalance, &corev1.GetBalanceRequest{AccountId: account}).Balance
}

// history is the account's statuses in the order it had them.
func (e *env) history(account string) []string {
	e.t.Helper()
	type row struct{ Status string }
	var out []string
	for _, r := range query[row](e, "SELECT status FROM account_state_history WHERE account_id = $1 ORDER BY seq", account) {
		out = append(out, r.Status)
	}
	return out
}

// wantEntries compares the account's postings, oldest first, with pairs of
// direction and amount.
func (e *env) wantEntries(account string, want ...any) {
	e.t.Helper()
	entries := e.entries(account)
	slices.Reverse(entries)
	var got []any
	for _, entry := range entries {
		got = append(got, entry.Direction, entry.Amount)
	}
	if !slices.Equal(got, want) {
		e.t.Errorf("entries of %s: %v, want %v", account, got, want)
	}
}

// posted is the rejection reason of a posting through Core.
func (e *env) posted(typeCode, account, amount string) string {
	e.t.Helper()
	return call(e.t, e.c.PostTransaction, e.post(typeCode, account, amount)).RejectionReason
}

func (e *env) limit(account, limit string) string {
	e.t.Helper()
	return call(e.t, e.c.SetOverdraftLimit, &corev1.SetOverdraftLimitRequest{Meta: e.meta(), AccountId: account, Limit: limit}).ApprovalId
}

func (e *env) adjust(account string, d corev1.Direction, amount string) string {
	e.t.Helper()
	resp := call(e.t, e.c.PostManualAdjustment, &corev1.PostManualAdjustmentRequest{
		Meta: e.meta(), AccountId: account, Direction: d, Amount: amount, ReasonCode: "ERR-7", DocumentRef: "ticket 4711",
	})
	if resp.RejectionReason != "" {
		e.t.Fatalf("adjustment request: %v", resp)
	}
	return resp.ApprovalId
}

func (e *env) block(account string, debits, credits bool) string {
	e.t.Helper()
	return call(e.t, e.c.BlockAccount, &corev1.BlockAccountRequest{Meta: e.meta(), AccountId: account, Debits: debits, Credits: credits}).RejectionReason
}

func (e *env) complete(account string) string {
	e.t.Helper()
	return call(e.t, e.c.CompleteClosure, &corev1.CompleteClosureRequest{Meta: e.meta(), AccountId: account}).RejectionReason
}

// The onboarding system opens an account at once: its own rules decided,
// so there is no approval, and the service is the actor. Staff still need a
// checker (TestMakerChecker).
func TestOnboardingOpensStraightThrough(t *testing.T) {
	e := newEnv(t)
	onboarding := e.service("onboarding")
	const actor = "service:onboarding"
	call(t, onboarding.SetPartyStatus, &corev1.SetPartyStatusRequest{Meta: e.meta(), PartyId: party, Kind: corev1.PartyKind_PARTY_KIND_NATURAL, Status: corev1.PartyStatus_PARTY_STATUS_VERIFIED})

	open := &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: coreapp.EntityMain, PartyId: party}
	first := call(t, onboarding.OpenAccount, open)
	if first.RejectionReason != "" || first.ApprovalId != "" || first.AccountId == "" || first.Iban == "" {
		t.Fatalf("open: %v", first)
	}
	if again := call(t, onboarding.OpenAccount, open); !proto.Equal(again, first) {
		t.Errorf("replay: %v, first %v", again, first)
	}
	if list := call(t, e.checker.ListApprovals, &corev1.ListApprovalsRequest{}).Approvals; len(list) != 0 {
		t.Errorf("approvals: %v", list)
	}
	account := first.AccountId
	if a := e.account(account); a.Status != "active" || len(a.Parties) != 1 || a.Parties[0].PartyId != party ||
		len(a.Identifiers) != 1 || a.Identifiers[0].Value != first.Iban || a.Identifiers[0].Status != "active" {
		t.Errorf("the opened account: %v", a)
	}
	type change struct{ Status, Actor, Key string }
	if got := query[change](e, "SELECT status, actor, idempotency_key FROM account_state_history ORDER BY seq"); !slices.Equal(got,
		[]change{{"opening", actor, open.Meta.IdempotencyKey}, {"active", actor, open.Meta.IdempotencyKey}}) {
		t.Errorf("state history: %v", got)
	}
	var types []string
	for _, ev := range e.events(account) {
		types = append(types, ev.Type)
	}
	if !slices.Contains(types, "account.opened") || !slices.Contains(types, "account.activated") {
		t.Errorf("events: %v", types)
	}

	// An owner who is not verified yet: the account waits, as after an approval.
	pending := call(t, onboarding.OpenAccount, &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: coreapp.EntityMain, PartyId: e.known("party-2")})
	if pending.ApprovalId != "" || pending.AccountId == "" {
		t.Fatalf("open for an unverified owner: %v", pending)
	}
	if a := e.account(pending.AccountId); a.Status != "pending" {
		t.Errorf("an account of an unverified owner is %s, want pending", a.Status)
	}
}

// A maker asks, another person decides, once. The maker of a request cannot
// decide on it, with whatever role.
func TestMakerChecker(t *testing.T) {
	e := newEnv(t)
	_, maker := signIn(t, devstack.Maker)
	_, checker := signIn(t, devstack.Checker)
	e.verify(party)

	open := &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: coreapp.EntityMain, PartyId: party}
	approval := call(t, e.c.OpenAccount, open).ApprovalId
	if again := call(t, e.c.OpenAccount, open).ApprovalId; approval == "" || again != approval {
		t.Fatalf("the request sent twice: approvals %q and %q", approval, again)
	}
	type count struct{ N int64 }
	accounts := func() int64 { return query[count](e, "SELECT count(*) FROM accounts")[0].N }
	if accounts() != 0 {
		t.Fatal("the request alone opened an account")
	}

	// A maker may not approve at all.
	if code := codeOf(e.c.Approve, &corev1.ApproveRequest{Meta: e.meta(), ApprovalId: approval}); code != connect.CodePermissionDenied {
		t.Errorf("the maker approving: %v", code)
	}
	// Made a checker, they still cannot decide on what they asked for. The
	// refusal is in the command log.
	e.setRole(devstack.Maker, e.tenant, "checker")
	own := &corev1.ApproveRequest{Meta: e.meta(), ApprovalId: approval}
	for range 2 {
		if resp := call(t, e.c.Approve, own); resp.RejectionReason != "own_request" || resp.AccountId != "" {
			t.Errorf("approving one's own request: %v", resp)
		}
	}
	if resp := call(t, e.c.Reject, &corev1.RejectRequest{Meta: e.meta(), ApprovalId: approval}); resp.RejectionReason != "own_request" {
		t.Errorf("rejecting one's own request: %v", resp)
	}
	e.setRole(devstack.Maker, e.tenant, "maker")
	type logged struct{ Type, Actor, Reason string }
	if got := query[logged](e, "SELECT command_type, actor, rejection_reason FROM command_log WHERE rejection_reason IS NOT NULL ORDER BY 1"); !slices.Equal(got,
		[]logged{{"Approve", maker, "own_request"}, {"Reject", maker, "own_request"}}) {
		t.Errorf("logged refusals: %v", got)
	}
	if accounts() != 0 {
		t.Fatal("the maker's own approval opened an account")
	}

	// The checker sees what is asked and by whom.
	list := call(t, e.checker.ListApprovals, &corev1.ListApprovalsRequest{}).Approvals
	if len(list) != 1 || list[0].ApprovalId != approval || list[0].CommandType != "OpenAccount" || list[0].Maker != maker ||
		list[0].Status != "pending" || list[0].Command.GetOpenAccount().GetPartyId() != party {
		t.Fatalf("pending approvals: %v", list)
	}
	approve := &corev1.ApproveRequest{Meta: e.meta(), ApprovalId: approval}
	first := call(t, e.checker.Approve, approve)
	if first.RejectionReason != "" || first.AccountId == "" {
		t.Fatalf("approve: %v", first)
	}
	if again := call(t, e.checker.Approve, approve); !proto.Equal(again, first) {
		t.Errorf("replay of the approval: %v, first %v", again, first)
	}
	account := first.AccountId
	if a := e.account(account); a.Status != "active" || len(a.Parties) != 1 || a.Parties[0].PartyId != party ||
		a.Parties[0].Role != corev1.PartyRole_PARTY_ROLE_OWNER || a.Parties[0].Status != corev1.PartyStatus_PARTY_STATUS_VERIFIED {
		t.Errorf("the opened account: %v", a)
	}
	if accounts() != 1 {
		t.Errorf("%d accounts, want 1", accounts())
	}
	// An approval is decided once.
	for name, got := range map[string]string{
		"approve again":   e.decide(approval).RejectionReason,
		"reject after":    call(t, e.checker.Reject, &corev1.RejectRequest{Meta: e.meta(), ApprovalId: approval}).RejectionReason,
		"approve unknown": e.decide(id.New(clock.System{}).String()).RejectionReason,
	} {
		if want := map[bool]string{true: "approval_not_found", false: "approval_not_pending"}[name == "approve unknown"]; got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	type decided struct{ Status, Maker, Checker string }
	if got := query[decided](e, "SELECT status, maker, checker FROM approvals"); !slices.Equal(got, []decided{{"approved", maker, checker}}) {
		t.Errorf("approvals: %v", got)
	}
	// The checker's approval is what acted: on the account and at the Ledger.
	type change struct{ Status, Actor, Key string }
	if got := query[change](e, "SELECT status, actor, idempotency_key FROM account_state_history ORDER BY seq"); !slices.Equal(got,
		[]change{{"opening", checker, approve.Meta.IdempotencyKey}, {"active", checker, approve.Meta.IdempotencyKey}}) {
		t.Errorf("state history: %v", got)
	}

	// A rejected request does nothing, and cannot be approved afterwards.
	rejected := e.limit(account, "500")
	if resp := call(t, e.checker.Reject, &corev1.RejectRequest{Meta: e.meta(), ApprovalId: rejected}); resp.RejectionReason != "" {
		t.Errorf("reject: %v", resp)
	}
	if got := e.decide(rejected).RejectionReason; got != "approval_not_pending" {
		t.Errorf("approving a rejected request: %q", got)
	}
	if got := e.balance(account).CreditLimit; got != "0" {
		t.Errorf("credit limit after a rejected request: %s", got)
	}
	if list := call(t, e.c.ListApprovals, &corev1.ListApprovalsRequest{Status: "rejected"}).Approvals; len(list) != 1 ||
		list[0].Checker != checker || list[0].Command.GetSetOverdraftLimit().GetLimit() != "500" {
		t.Errorf("rejected approvals: %v", list)
	}
	if code := codeOf(e.c.ListApprovals, &corev1.ListApprovalsRequest{Status: "nope"}); code != connect.CodeInvalidArgument {
		t.Errorf("unknown status: %v", code)
	}
}

// An approved account waits, pending, for its owner to be verified.
func TestActivation(t *testing.T) {
	e := newEnv(t)
	account := e.approve(e.requestOpen(e.known("new-customer"))).AccountId
	if a := e.account(account); a.Status != "pending" || a.Parties[0].Status != corev1.PartyStatus_PARTY_STATUS_UNVERIFIED {
		t.Fatalf("before verification: %v", a)
	}
	if got := e.posted(coreapp.TypeDeposit, account, "100"); got != "account_not_active" {
		t.Errorf("deposit on a pending account: %q", got)
	}
	if resp := call(t, e.c.PostManualAdjustment, &corev1.PostManualAdjustmentRequest{
		Meta: e.meta(), AccountId: account, Direction: credit, Amount: "1", ReasonCode: "r", DocumentRef: "d",
	}); resp.RejectionReason != "account_not_active" || resp.ApprovalId != "" {
		t.Errorf("adjustment of a pending account: %v", resp)
	}
	e.wantEntries(account)

	if got := e.verify("new-customer").ActivatedAccountIds; !slices.Equal(got, []string{account}) {
		t.Errorf("activated: %v, want %s", got, account)
	}
	if got := e.verify("new-customer").ActivatedAccountIds; len(got) != 0 {
		t.Errorf("verified again, activated: %v", got)
	}
	if got := e.posted(coreapp.TypeDeposit, account, "100"); got != "" {
		t.Errorf("deposit on the active account: %q", got)
	}
	e.wantEntries(account, credit, "100")
	// The next account of a verified party is active at once, and the status
	// taken back closes nothing.
	second := e.approve(e.requestOpen("new-customer")).AccountId
	call(t, e.c.SetPartyStatus, &corev1.SetPartyStatusRequest{Meta: e.meta(), PartyId: "new-customer", Kind: corev1.PartyKind_PARTY_KIND_NATURAL, Status: corev1.PartyStatus_PARTY_STATUS_UNVERIFIED})
	if a, b := e.account(account), e.account(second); a.Status != "active" || b.Status != "active" || b.Parties[0].Status != corev1.PartyStatus_PARTY_STATUS_UNVERIFIED {
		t.Errorf("accounts: %v, %v", a, b)
	}
	if got := e.history(account); !slices.Equal(got, []string{"opening", "pending", "active"}) {
		t.Errorf("history: %v", got)
	}
	if got := e.history(second); !slices.Equal(got, []string{"opening", "active"}) {
		t.Errorf("history of the second account: %v", got)
	}
	for name, req := range map[string]*corev1.SetPartyStatusRequest{
		"no party":  {Meta: e.meta(), Kind: corev1.PartyKind_PARTY_KIND_NATURAL, Status: corev1.PartyStatus_PARTY_STATUS_VERIFIED},
		"no status": {Meta: e.meta(), PartyId: "x", Kind: corev1.PartyKind_PARTY_KIND_NATURAL},
		"no kind":   {Meta: e.meta(), PartyId: "x", Status: corev1.PartyStatus_PARTY_STATUS_VERIFIED},
	} {
		if code := codeOf(e.c.SetPartyStatus, req); code != connect.CodeInvalidArgument {
			t.Errorf("%s: %v", name, code)
		}
	}
	if code := codeOf(e.c.OpenAccount, &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: coreapp.EntityMain}); code != connect.CodeInvalidArgument {
		t.Errorf("open without an owner: %v", code)
	}
}

// Blocks and the overdraft limit are one set of constraints at the Ledger:
// changing one keeps the others.
func TestBlocksAndLimit(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	if got := e.posted(coreapp.TypeDeposit, account, "1000"); got != "" {
		t.Fatal(got)
	}

	// A block needs no checker; lifting it does.
	if got := e.block(account, true, false); got != "" {
		t.Fatalf("block: %q", got)
	}
	if got := e.posted(coreapp.TypeWithdrawal, account, "300"); got != "debits_blocked" {
		t.Errorf("withdrawal from a blocked account: %q", got)
	}
	unblock := call(t, e.c.UnblockAccount, &corev1.UnblockAccountRequest{Meta: e.meta(), AccountId: account, Debits: true}).ApprovalId
	if a := e.account(account); !a.BlockDebits || a.BlockCredits {
		t.Errorf("after the request to unblock: %v", a)
	}
	if got := e.posted(coreapp.TypeWithdrawal, account, "300"); got != "debits_blocked" {
		t.Errorf("withdrawal before the unblock is approved: %q", got)
	}
	e.approve(unblock)
	if got := e.posted(coreapp.TypeWithdrawal, account, "300"); got != "" {
		t.Errorf("withdrawal after the unblock: %q", got)
	}

	// The limit, once approved, is the Ledger's credit limit.
	limit := e.limit(account, "500")
	if got := e.posted(coreapp.TypeWithdrawal, account, "701"); got != "insufficient_funds" {
		t.Errorf("overdraw before the limit is approved: %q", got)
	}
	e.approve(limit)
	if b := e.balance(account); b.CreditLimit != "500" || b.Available != "1200" {
		t.Errorf("balance with the limit: %v", b)
	}
	if got := e.posted(coreapp.TypeWithdrawal, account, "1000"); got != "" {
		t.Errorf("withdrawal into the overdraft: %q", got)
	}

	// A limit change keeps a block, and a block keeps the limit.
	if got := e.block(account, false, true); got != "" {
		t.Fatalf("block credits: %q", got)
	}
	e.approve(e.limit(account, "400"))
	if got := e.posted(coreapp.TypeDeposit, account, "1"); got != "credits_blocked" {
		t.Errorf("deposit after the limit change: %q, the block is gone", got)
	}
	if got := e.block(account, true, false); got != "" {
		t.Fatalf("block debits: %q", got)
	}
	if a, b := e.account(account), e.balance(account); !a.BlockDebits || !a.BlockCredits || b.CreditLimit != "400" || b.Booked != "-300" {
		t.Errorf("account %v, balance %v", a, b)
	}

	// A change the Ledger has not answered holds the next one back: sent
	// out of order, the older set of constraints would win.
	e.approve(call(t, e.c.UnblockAccount, &corev1.UnblockAccountRequest{Meta: e.meta(), AccountId: account, Debits: true, Credits: true}).ApprovalId)
	e.link.fault.Store(loseRequest)
	block := &corev1.BlockAccountRequest{Meta: e.meta(), AccountId: account, Debits: true}
	if code := codeOf(e.c.BlockAccount, block); code != connect.CodeUnavailable {
		t.Fatalf("block with the fault: %v", code)
	}
	e.link.fault.Store("")
	change := &corev1.ApproveRequest{Meta: e.meta(), ApprovalId: e.limit(account, "350")}
	if code := codeOf(e.checker.Approve, change); code != connect.CodeAborted {
		t.Fatalf("a limit change while the block is unanswered: %v", code)
	}
	e.recover(1)
	if resp := call(t, e.checker.Approve, change); resp.RejectionReason != "" {
		t.Errorf("the limit change after recovery: %v", resp)
	}
	if got := e.posted(coreapp.TypeWithdrawal, account, "1"); got != "debits_blocked" {
		t.Errorf("withdrawal: %q, the block is lost", got)
	}
	if a, b := e.account(account), e.balance(account); !a.BlockDebits || a.BlockCredits || b.CreditLimit != "350" {
		t.Errorf("account %v, balance %v", a, b)
	}
	e.wantEntries(account, credit, "1000", debit, "300", debit, "1000")

	unknown := id.New(clock.System{}).String()
	if got := e.block(unknown, true, false); got != "account_not_found" {
		t.Errorf("block an unknown account: %q", got)
	}
	if resp := call(t, e.c.SetOverdraftLimit, &corev1.SetOverdraftLimitRequest{Meta: e.meta(), AccountId: unknown, Limit: "1"}); resp.RejectionReason != "account_not_found" || resp.ApprovalId != "" {
		t.Errorf("limit of an unknown account: %v", resp)
	}
	if code := codeOf(e.c.BlockAccount, &corev1.BlockAccountRequest{Meta: e.meta(), AccountId: account}); code != connect.CodeInvalidArgument {
		t.Errorf("block of nothing: %v", code)
	}
	if code := codeOf(e.c.UnblockAccount, &corev1.UnblockAccountRequest{Meta: e.meta(), AccountId: account}); code != connect.CodeInvalidArgument {
		t.Errorf("unblock of nothing: %v", code)
	}
	for _, limit := range []string{"-1", "1.5", ""} {
		if code := codeOf(e.c.SetOverdraftLimit, &corev1.SetOverdraftLimitRequest{Meta: e.meta(), AccountId: account, Limit: limit}); code != connect.CodeInvalidArgument {
			t.Errorf("limit %q: %v", limit, code)
		}
	}
}

// A block and a limit change at once: whichever order they take, the Ledger
// ends with both.
func TestConstraintChangesRace(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	if got := e.posted(coreapp.TypeDeposit, account, "1000"); got != "" {
		t.Fatal(got)
	}
	for round, limit := range []string{"100", "200", "300", "400", "500", "600"} {
		block := &corev1.BlockAccountRequest{Meta: e.meta(), AccountId: account, Debits: true}
		change := &corev1.ApproveRequest{Meta: e.meta(), ApprovalId: e.limit(account, limit)}
		var racers sync.WaitGroup
		// A command refused as aborted left nothing behind and is repeated.
		racers.Go(func() {
			for codeOf(e.c.BlockAccount, block) == connect.CodeAborted {
			}
		})
		racers.Go(func() {
			for codeOf(e.checker.Approve, change) == connect.CodeAborted {
			}
		})
		racers.Wait()
		if got := e.posted(coreapp.TypeWithdrawal, account, "1"); got != "debits_blocked" {
			t.Errorf("round %d: withdrawal: %q, the block is lost", round, got)
		}
		if a, b := e.account(account), e.balance(account); !a.BlockDebits || b.CreditLimit != limit {
			t.Errorf("round %d: account %v, credit limit %s, want %s", round, a, b.CreditLimit, limit)
		}
		e.approve(call(t, e.c.UnblockAccount, &corev1.UnblockAccountRequest{Meta: e.meta(), AccountId: account, Debits: true}).ApprovalId)
	}
	e.wantEntries(account, credit, "1000")
}

func TestManualAdjustment(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	_, checker := signIn(t, devstack.Checker)

	// The type codes of an adjustment are not for a plain posting.
	if got := e.posted("ADJUSTMENT_CREDIT", account, "250"); got != "type_code_reserved" {
		t.Errorf("a maker posting an adjustment alone: %q", got)
	}
	request := e.adjust(account, credit, "250")
	e.wantEntries(account)
	approve := &corev1.ApproveRequest{Meta: e.meta(), ApprovalId: request}
	booked := call(t, e.checker.Approve, approve)
	if booked.RejectionReason != "" || booked.TransactionId == "" || booked.AccountId != account {
		t.Fatalf("approved adjustment: %v", booked)
	}
	// At the Ledger: the reserved type code, the checker as actor, and both
	// postings.
	txn := call(t, e.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: booked.TransactionId})
	if txn.TypeCode != "ADJUSTMENT_CREDIT" || txn.Actor != checker || txn.CausationId != approve.Meta.IdempotencyKey || len(txn.Postings) != 2 {
		t.Fatalf("ledger transaction: %v", txn)
	}
	for _, p := range txn.Postings {
		want := map[ledgerv1.Direction]string{ledgerv1.Direction_DIRECTION_CREDIT: "250", ledgerv1.Direction_DIRECTION_DEBIT: "-250"}[p.Direction]
		if p.Amount != "250" || p.BalanceAfter != want {
			t.Errorf("posting of the adjustment: %v", p)
		}
	}
	if txn.Postings[0].AccountId == txn.Postings[1].AccountId || txn.Postings[0].Direction == txn.Postings[1].Direction {
		t.Errorf("postings of the adjustment: %v", txn.Postings)
	}
	e.wantEntries(account, credit, "250")

	// A debit is subject to the funds check. The refusal uses the approval up.
	over := e.adjust(account, debit, "251")
	if resp := e.decide(over); resp.RejectionReason != "insufficient_funds" || resp.TransactionId != "" {
		t.Errorf("an adjustment beyond the balance: %v", resp)
	}
	if got := e.decide(over).RejectionReason; got != "approval_not_pending" {
		t.Errorf("approving it again: %q", got)
	}
	e.approve(e.adjust(account, debit, "250"))
	e.wantEntries(account, credit, "250", debit, "250")
	e.wantBooked(account, "0")

	// Reason and document stay with the approval.
	list := call(t, e.c.ListApprovals, &corev1.ListApprovalsRequest{Status: "approved"}).Approvals
	documented := 0
	for _, a := range list {
		if m := a.Command.GetPostManualAdjustment(); m.GetReasonCode() == "ERR-7" && m.GetDocumentRef() == "ticket 4711" && a.AccountId == account {
			documented++
		}
	}
	if len(list) != 4 || documented != 3 {
		t.Errorf("approved: %v", list)
	}

	ok := func() *corev1.PostManualAdjustmentRequest {
		return &corev1.PostManualAdjustmentRequest{Meta: e.meta(), AccountId: account, Direction: credit, Amount: "1", ReasonCode: "r", DocumentRef: "d"}
	}
	for name, change := range map[string]func(*corev1.PostManualAdjustmentRequest){
		"amount 0":     func(r *corev1.PostManualAdjustmentRequest) { r.Amount = "0" },
		"no direction": func(r *corev1.PostManualAdjustmentRequest) { r.Direction = 0 },
		"no reason":    func(r *corev1.PostManualAdjustmentRequest) { r.ReasonCode = "" },
		"no document":  func(r *corev1.PostManualAdjustmentRequest) { r.DocumentRef = "" },
		"bad account":  func(r *corev1.PostManualAdjustmentRequest) { r.AccountId = "x" },
	} {
		req := ok()
		change(req)
		if code := codeOf(e.c.PostManualAdjustment, req); code != connect.CodeInvalidArgument {
			t.Errorf("%s: %v", name, code)
		}
	}
	req := ok()
	req.AccountId = id.New(clock.System{}).String()
	if resp := call(t, e.c.PostManualAdjustment, req); resp.RejectionReason != "account_not_found" {
		t.Errorf("adjustment of an unknown account: %v", resp)
	}
}

// Closure is a process: approved, the account takes adjustments only, and
// it is closed when the Ledger reads zero with no hold.
func TestClosure(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	deposit := call(t, e.c.PostTransaction, e.post(coreapp.TypeDeposit, account, "1000"))
	// The deposit's postings name the ledger accounts, for calls straight to
	// the Ledger.
	txn := call(t, e.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: deposit.TransactionId})
	var ledgerAccount string
	var postings []*ledgerv1.PostingInput
	for _, p := range txn.Postings {
		if p.Direction == ledgerv1.Direction_DIRECTION_CREDIT {
			ledgerAccount = p.AccountId
		}
		postings = append(postings, &ledgerv1.PostingInput{AccountId: p.AccountId, EntityId: p.EntityId, AssetId: p.AssetId, Direction: p.Direction, Amount: "1"})
	}
	atLedger := func(typeCode string) string {
		e.keys++
		return call(t, e.ledger.PostTransaction, &ledgerv1.PostTransactionRequest{
			Meta: &ledgerv1.CommandMeta{IdempotencyKey: "direct-" + typeCode + "-" + e.meta().IdempotencyKey, Actor: "test", IssuedAt: timestamppb.New(e.clock.Now())}, TypeCode: typeCode, Postings: postings,
		}).RejectionReason
	}
	// A hold of 0 reserves nothing and still is an open hold.
	hold := call(t, e.ledger.CreateHold, &ledgerv1.CreateHoldRequest{
		Meta: &ledgerv1.CommandMeta{IdempotencyKey: "hold", Actor: "test", IssuedAt: timestamppb.New(e.clock.Now())}, AccountId: ledgerAccount, Kind: ledgerv1.HoldKind_HOLD_KIND_SEIZURE, Amount: "0",
	})
	if hold.RejectionReason != "" {
		t.Fatalf("hold: %v", hold)
	}

	if got := e.complete(account); got != "account_not_closing" {
		t.Errorf("completing a closure that was not asked for: %q", got)
	}
	closure := call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: account})
	if closure.RejectionReason != "" || e.account(account).Status != "active" {
		t.Fatalf("closure request: %v", closure)
	}
	e.approve(closure.ApprovalId)
	if got := e.account(account).Status; got != "closing" {
		t.Fatalf("status after the approval: %s", got)
	}
	// Closing: no deposits or withdrawals, through Core or past it.
	for _, typeCode := range []string{coreapp.TypeDeposit, coreapp.TypeWithdrawal} {
		if got := e.posted(typeCode, account, "1"); got != "account_not_active" {
			t.Errorf("%s on a closing account: %q", typeCode, got)
		}
	}
	if got := atLedger(coreapp.TypeDeposit); got != "type_code_not_allowed" {
		t.Errorf("a deposit sent to the Ledger: %q", got)
	}
	if resp := call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: account}); resp.RejectionReason != "account_not_active" {
		t.Errorf("closing twice: %v", resp)
	}

	// The balance has to reach zero, by an adjustment until there is a rail.
	if got := e.complete(account); got != "balance_not_zero" {
		t.Errorf("complete with a balance: %q", got)
	}
	e.approve(e.adjust(account, debit, "1000"))
	e.wantBooked(account, "0")
	// And no hold may be open.
	if got := e.complete(account); got != "holds_open" {
		t.Errorf("complete with an open hold: %q", got)
	}
	if got := e.account(account).Status; got != "closing" {
		t.Errorf("status after two refused completions: %s", got)
	}
	release := call(t, e.ledger.ReleaseHold, &ledgerv1.ReleaseHoldRequest{
		Meta: &ledgerv1.CommandMeta{IdempotencyKey: "release", Actor: "test", IssuedAt: timestamppb.New(e.clock.Now())}, AccountId: ledgerAccount, HoldId: hold.Hold.HoldId,
	})
	if release.RejectionReason != "" {
		t.Fatalf("release: %v", release)
	}
	complete := &corev1.CompleteClosureRequest{Meta: e.meta(), AccountId: account}
	for range 2 {
		if resp := call(t, e.c.CompleteClosure, complete); resp.RejectionReason != "" {
			t.Fatalf("complete: %v", resp)
		}
	}

	// Closed, in Core and at the Ledger, with the entries that led there.
	if got := e.history(account); !slices.Equal(got, []string{"opening", "active", "closing", "closed"}) {
		t.Errorf("history: %v", got)
	}
	if a := e.account(account); a.Status != "closed" {
		t.Errorf("account: %v", a)
	}
	e.wantEntries(account, credit, "1000", debit, "1000")
	if b := e.balance(account); b.Booked != "0" || b.Reserved != "0" || b.PendingDebit != "0" {
		t.Errorf("balance of the closed account: %v", b)
	}
	if got := atLedger("ADJUSTMENT_CREDIT"); got != "account_closed" {
		t.Errorf("an adjustment sent to the Ledger after closure: %q", got)
	}
	if resp := call(t, e.c.PostManualAdjustment, &corev1.PostManualAdjustmentRequest{
		Meta: e.meta(), AccountId: account, Direction: credit, Amount: "1", ReasonCode: "r", DocumentRef: "d",
	}); resp.RejectionReason != "account_not_active" {
		t.Errorf("adjusting a closed account: %v", resp)
	}
	for name, got := range map[string]string{
		"block":    e.block(account, true, false),
		"limit":    call(t, e.c.SetOverdraftLimit, &corev1.SetOverdraftLimitRequest{Meta: e.meta(), AccountId: account, Limit: "1"}).RejectionReason,
		"complete": e.complete(account),
		"deposit":  e.posted(coreapp.TypeDeposit, account, "1"),
	} {
		want := map[string]string{"block": "account_closed", "limit": "account_closed", "complete": "account_not_closing", "deposit": "account_not_active"}[name]
		if got != want {
			t.Errorf("%s on a closed account: %q, want %q", name, got, want)
		}
	}
	if got := e.complete(id.New(clock.System{}).String()); got != "account_not_found" {
		t.Errorf("completing an unknown account: %q", got)
	}
}

// An overdrawn account that closes is brought to zero by a credit: closing
// does not block the credit that collects the residual. An approval made
// before the closure is still decided on what the account is then.
func TestClosureOfAnOverdrawnAccount(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	e.approve(e.limit(account, "500"))
	if got := e.posted(coreapp.TypeWithdrawal, account, "300"); got != "" {
		t.Fatal(got)
	}
	stale := call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: account}).ApprovalId
	e.approve(call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: account}).ApprovalId)
	if got := e.decide(stale).RejectionReason; got != "account_not_active" {
		t.Errorf("a second closure approved: %q", got)
	}
	// The limit is still there while it closes.
	if b := e.balance(account); b.Booked != "-300" || b.CreditLimit != "500" {
		t.Errorf("balance while closing: %v", b)
	}
	if got := e.complete(account); got != "balance_not_zero" {
		t.Errorf("complete while overdrawn: %q", got)
	}
	e.approve(e.adjust(account, credit, "300"))
	if got := e.complete(account); got != "" {
		t.Errorf("complete: %q", got)
	}
	if got := e.account(account).Status; got != "closed" {
		t.Errorf("status: %s", got)
	}
	e.wantEntries(account, debit, "300", credit, "300")
}

// A party is a natural or a legal person for good, and a product is for
// some kinds only (book D18).
func TestPartyKind(t *testing.T) {
	e := newEnv(t)
	const natural, legal = corev1.PartyKind_PARTY_KIND_NATURAL, corev1.PartyKind_PARTY_KIND_LEGAL
	set := func(partyID string, kind corev1.PartyKind, status corev1.PartyStatus) *corev1.SetPartyStatusResponse {
		t.Helper()
		return call(t, e.c.SetPartyStatus, &corev1.SetPartyStatusRequest{Meta: e.meta(), PartyId: partyID, Kind: kind, Status: status})
	}
	open := func(product, partyID string) *corev1.OpenAccountResponse {
		t.Helper()
		return call(t, e.c.OpenAccount, &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: product, EntityCode: coreapp.EntityMain, PartyId: partyID})
	}
	set("acme", legal, corev1.PartyStatus_PARTY_STATUS_UNVERIFIED)
	e.verify(party)

	for name, resp := range map[string]*corev1.OpenAccountResponse{
		"party_not_found":                       open(coreapp.ProductCurrentAccount, "nobody"),
		"party_kind_not_eligible":               open(coreapp.ProductCurrentAccount, "acme"),
		"party_kind_not_eligible, the business": open(coreapp.ProductBusinessAccount, party),
	} {
		if want, _, _ := strings.Cut(name, ","); resp.RejectionReason != want || resp.ApprovalId != "" || resp.Iban != "" {
			t.Errorf("%s: %v", name, resp)
		}
	}
	type count struct{ N int64 }
	if got := query[count](e, "SELECT count(*) FROM identifiers")[0].N; got != 0 {
		t.Errorf("the refused openings reserved %d identifiers", got)
	}

	// The company's account, pending until the company is verified. Its
	// director signs (TestSigningRule).
	account := e.approve(call(t, e.c.OpenAccount, &corev1.OpenAccountRequest{
		Meta: e.meta(), ProductCode: coreapp.ProductBusinessAccount, EntityCode: coreapp.EntityMain, PartyId: "acme",
		Signers: []*corev1.AccountSigner{{PartyId: party, SigningClass: classA}}, SigningRule: []*corev1.SigningClause{clause(1, "", classA)},
	}).ApprovalId).AccountId
	if a := e.account(account); a.Status != "pending" || a.ProductCode != coreapp.ProductBusinessAccount || a.Parties[0].Kind != legal {
		t.Fatalf("the company's account: %v", a)
	}
	// The kind stays: the other one changes nothing, whatever the status.
	if resp := set("acme", natural, corev1.PartyStatus_PARTY_STATUS_VERIFIED); resp.RejectionReason != "party_kind_fixed" || len(resp.ActivatedAccountIds) != 0 {
		t.Errorf("a company made a natural person: %v", resp)
	}
	if a := e.account(account); a.Status != "pending" || a.Parties[0].PartyId != "acme" || a.Parties[0].Kind != legal || a.Parties[0].Status != corev1.PartyStatus_PARTY_STATUS_UNVERIFIED {
		t.Errorf("after the refused change: %v", a)
	}
	if resp := set("acme", legal, corev1.PartyStatus_PARTY_STATUS_VERIFIED); resp.RejectionReason != "" || !slices.Equal(resp.ActivatedAccountIds, []string{account}) {
		t.Errorf("the company verified: %v", resp)
	}
	if a := e.account(e.open()); a.Parties[0].Kind != natural {
		t.Errorf("a natural person's account: %v", a)
	}
}

func TestPartyRoles(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	// role asks for it; a signatory signs as B unless a class is given.
	role := func(partyID string, r corev1.PartyRole, remove bool, class ...corev1.SigningClass) *corev1.SetPartyRoleResponse {
		t.Helper()
		req := &corev1.SetPartyRoleRequest{Meta: e.meta(), AccountId: account, PartyId: partyID, Role: r, Remove: remove}
		if r == corev1.PartyRole_PARTY_ROLE_SIGNATORY {
			req.SigningClass = classB
		}
		if len(class) > 0 {
			req.SigningClass = class[0]
		}
		return call(t, e.c.SetPartyRole, req)
	}
	parties := func() (out []string) {
		t.Helper()
		for _, p := range e.account(account).Parties {
			out = append(out, strings.TrimSuffix(p.PartyId+" "+p.Role.String()+" "+p.Status.String()+" "+signingClassName[p.SigningClass], " "))
		}
		return out
	}

	// A party is known before it has a role, and only a natural person signs.
	if resp := role("p9", corev1.PartyRole_PARTY_ROLE_JOINT_HOLDER, false); resp.RejectionReason != "party_not_found" || resp.ApprovalId != "" {
		t.Errorf("a role for an unknown party: %v", resp)
	}
	e.known("p9")
	call(t, e.c.SetPartyStatus, &corev1.SetPartyStatusRequest{Meta: e.meta(), PartyId: "acme", Kind: corev1.PartyKind_PARTY_KIND_LEGAL, Status: corev1.PartyStatus_PARTY_STATUS_VERIFIED})
	if resp := role("acme", corev1.PartyRole_PARTY_ROLE_SIGNATORY, false); resp.RejectionReason != "signatory_not_natural" || resp.ApprovalId != "" {
		t.Errorf("a legal person as signatory: %v", resp)
	}
	e.approve(role("acme", corev1.PartyRole_PARTY_ROLE_BENEFICIARY, false).ApprovalId)
	e.approve(role("p9", corev1.PartyRole_PARTY_ROLE_SIGNATORY, false).ApprovalId)
	if got := parties(); !slices.Equal(got, []string{"acme PARTY_ROLE_BENEFICIARY PARTY_STATUS_VERIFIED", "p9 PARTY_ROLE_SIGNATORY PARTY_STATUS_UNVERIFIED B", party + " PARTY_ROLE_OWNER PARTY_STATUS_VERIFIED A"}) {
		t.Errorf("parties: %v", got)
	}
	e.approve(role("acme", 0, true).ApprovalId)

	joint := role("p9", corev1.PartyRole_PARTY_ROLE_JOINT_HOLDER, false)
	if got := parties(); len(got) != 2 || !strings.HasPrefix(got[0], "p9 PARTY_ROLE_SIGNATORY") {
		t.Fatalf("the request alone changed the parties: %v", got)
	}
	e.approve(joint.ApprovalId)
	if got := parties(); !slices.Equal(got, []string{"p9 PARTY_ROLE_JOINT_HOLDER PARTY_STATUS_UNVERIFIED", party + " PARTY_ROLE_OWNER PARTY_STATUS_VERIFIED A"}) {
		t.Errorf("parties: %v", got)
	}
	// An account keeps an owner.
	for name, resp := range map[string]*corev1.SetPartyRoleResponse{
		"remove the owner":           role(party, 0, true),
		"make the owner a signatory": role(party, corev1.PartyRole_PARTY_ROLE_SIGNATORY, false),
	} {
		if resp.RejectionReason != "last_owner" || resp.ApprovalId != "" {
			t.Errorf("%s: %v", name, resp)
		}
	}
	if resp := role("nobody", 0, true); resp.RejectionReason != "party_role_not_found" {
		t.Errorf("remove a party that has no role: %v", resp)
	}
	// With a second owner, who signs as the first did, the first can go.
	// Asked for twice, the second approval meets an account without that
	// party.
	e.approve(role("p9", corev1.PartyRole_PARTY_ROLE_OWNER, false).ApprovalId)
	if resp := role(party, 0, true); resp.RejectionReason != "signing_rule_unsatisfiable" {
		t.Errorf("removing the only party that signs: %v", resp)
	}
	e.approve(role("p9", corev1.PartyRole_PARTY_ROLE_OWNER, false, classA).ApprovalId)
	first, second := role(party, 0, true), role(party, 0, true)
	e.approve(first.ApprovalId)
	if got := e.decide(second.ApprovalId).RejectionReason; got != "party_role_not_found" {
		t.Errorf("removing the party again: %q", got)
	}
	if got := parties(); !slices.Equal(got, []string{"p9 PARTY_ROLE_OWNER PARTY_STATUS_UNVERIFIED A"}) {
		t.Errorf("parties: %v", got)
	}
	for name, req := range map[string]*corev1.SetPartyRoleRequest{
		"role and remove":             {Meta: e.meta(), AccountId: account, PartyId: "x", Role: corev1.PartyRole_PARTY_ROLE_OWNER, Remove: true},
		"neither":                     {Meta: e.meta(), AccountId: account, PartyId: "x"},
		"no party":                    {Meta: e.meta(), AccountId: account, Role: corev1.PartyRole_PARTY_ROLE_OWNER},
		"a signatory without a class": {Meta: e.meta(), AccountId: account, PartyId: "x", Role: corev1.PartyRole_PARTY_ROLE_SIGNATORY},
		"a beneficiary who signs":     {Meta: e.meta(), AccountId: account, PartyId: "x", Role: corev1.PartyRole_PARTY_ROLE_BENEFICIARY, SigningClass: classA},
		"a class with remove":         {Meta: e.meta(), AccountId: account, PartyId: "x", Remove: true, SigningClass: classA},
	} {
		if code := codeOf(e.c.SetPartyRole, req); code != connect.CodeInvalidArgument {
			t.Errorf("%s: %v", name, code)
		}
	}
}
