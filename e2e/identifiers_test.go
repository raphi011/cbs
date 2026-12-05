package e2e

import (
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/core/coretest"
	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/ledger/ledgertest"
	"github.com/raphi011/cbs/platform/tenant"
	"github.com/raphi011/cbs/platform/testdb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var devIBAN = regexp.MustCompile(`^AT[0-9]{2}99999[0-9]{11}$`)

// validIBAN checks the IBAN as a receiver of a payment would: ISO 7064
// mod 97-10 over the rearranged number, computed here with big integers.
func validIBAN(s string) bool {
	if !devIBAN.MatchString(s) {
		return false
	}
	var digits strings.Builder
	for _, c := range s[4:] + s[:4] {
		if c >= 'A' {
			fmt.Fprint(&digits, int(c-'A')+10)
		} else {
			digits.WriteRune(c)
		}
	}
	n, _ := new(big.Int).SetString(digits.String(), 10)
	return n.Mod(n, big.NewInt(97)).Int64() == 1
}

// requestIBAN is the maker's half of an opening: the approval and the IBAN
// the request reserved.
func (e *env) requestIBAN(partyID string) (approvalID, iban string) {
	e.t.Helper()
	resp := call(e.t, e.c.OpenAccount, &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: coreapp.EntityMain, PartyId: partyID})
	if resp.RejectionReason != "" || resp.ApprovalId == "" || !validIBAN(resp.Iban) {
		e.t.Fatalf("open account: %v", resp)
	}
	return resp.ApprovalId, resp.Iban
}

func (e *env) resolveIBAN(typ, value string) *corev1.ResolveIdentifierResponse {
	e.t.Helper()
	return call(e.t, e.c.ResolveIdentifier, &corev1.ResolveIdentifierRequest{Type: typ, Value: value})
}

// wantIdentifier compares what an identifier resolves to: its status, its
// account, and the account's status.
func (e *env) wantIdentifier(what, typ, value, status, account, accountStatus string) {
	e.t.Helper()
	got := e.resolveIBAN(typ, value)
	if i := got.Identifier; i.Type != typ || i.Value != value || i.Status != status || i.AccountId != account || got.AccountStatus != accountStatus {
		e.t.Errorf("%s: %s %s resolves to %v, want %s at account %q (%s)", what, typ, value, got, status, account, accountStatus)
	}
}

// identifierHistory is every state the identifier had: status, account and
// who caused it.
func (e *env) identifierHistory(typ, value string) []string {
	e.t.Helper()
	var out []string
	for i, c := range call(e.t, e.c.ListIdentifierHistory, &corev1.ListIdentifierHistoryRequest{Type: typ, Value: value}).Changes {
		if c.Seq != int32(i+1) || c.ChangedAt.AsTime().After(e.clock.Now()) {
			e.t.Fatalf("history of %s: change %d is %v", value, i+1, c)
		}
		out = append(out, strings.TrimSpace(c.Status+" "+c.AccountId)+" by "+c.Actor)
	}
	return out
}

func (e *env) assign(account, typ, value string) *corev1.AssignIdentifierResponse {
	e.t.Helper()
	return call(e.t, e.c.AssignIdentifier, &corev1.AssignIdentifierRequest{Meta: e.meta(), AccountId: account, Type: typ, Value: value})
}

func (e *env) retire(typ, value string) *corev1.RetireIdentifierResponse {
	e.t.Helper()
	return call(e.t, e.c.RetireIdentifier, &corev1.RetireIdentifierRequest{Meta: e.meta(), Type: typ, Value: value})
}

func (e *env) move(typ, value, to string) *corev1.MoveIdentifierResponse {
	e.t.Helper()
	return call(e.t, e.c.MoveIdentifier, &corev1.MoveIdentifierRequest{Meta: e.meta(), Type: typ, Value: value, ToAccountId: to})
}

// closeAccount takes an account with a zero balance from active to closed.
func (e *env) closeAccount(account string) {
	e.t.Helper()
	e.approve(call(e.t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: account}).ApprovalId)
	if got := e.complete(account); got != "" {
		e.t.Fatalf("closure of %s: %s", account, got)
	}
}

// An account's IBAN from the request of its opening to its closure: it is
// reserved by the request, belongs to the account from the approval, names
// it once it is active, and is retired with it. A rejected opening retires
// its IBAN, and no number is given out twice.
func TestIdentifierLifecycle(t *testing.T) {
	e := newEnv(t)
	_, maker := signIn(t, devstack.Maker)
	_, checker := signIn(t, devstack.Checker)

	// The first number of the range, with check digits a payer's bank accepts.
	rejected, first := e.requestIBAN(e.known("party-9"))
	if first != "AT049999900000000001" {
		t.Errorf("the first IBAN of the range is %s", first)
	}
	e.wantIdentifier("after the request", "iban", first, "reserved", "", "")
	approvals := call(t, e.c.ListApprovals, &corev1.ListApprovalsRequest{}).Approvals
	if len(approvals) != 1 || approvals[0].Command.ReservedIban != first {
		t.Errorf("the approval does not show the IBAN %s: %v", first, approvals)
	}
	// It is nobody's yet: staff cannot retire it, and the request sent
	// again answers with the same number.
	if got := e.retire("iban", first); got.RejectionReason != "identifier_not_assigned" {
		t.Errorf("retiring a reserved IBAN: %v", got)
	}
	e.keys -= 2
	if _, again := e.requestIBAN("party-9"); again != first {
		t.Errorf("the request sent again reserved %s, not %s", again, first)
	}
	e.keys++

	// Rejected: retired, and the next opening gets the next number.
	if resp := call(t, e.checker.Reject, &corev1.RejectRequest{Meta: e.meta(), ApprovalId: rejected}); resp.RejectionReason != "" {
		t.Fatal(resp)
	}
	e.wantIdentifier("after the rejection", "iban", first, "retired", "", "")
	if got, want := e.identifierHistory("iban", first), []string{"reserved by " + maker, "retired by " + checker}; !slices.Equal(got, want) {
		t.Errorf("history of a rejected opening: %q, want %q", got, want)
	}
	if got := e.retire("iban", first); got.RejectionReason != "" || got.Identifier.Status != "retired" {
		t.Errorf("retiring a retired IBAN: %v", got)
	}

	// Approved for a party that is not verified: the account's, and still
	// reserved, so it does not receive.
	approval, iban := e.requestIBAN("party-9")
	if iban != "AT749999900000000002" {
		t.Errorf("the second IBAN of the range is %s", iban)
	}
	account := e.approve(approval).AccountId
	e.wantIdentifier("of a pending account", "iban", iban, "reserved", account, "pending")
	if got := e.events(account); len(got) != 1 {
		t.Errorf("a pending account has the events %v", got)
	}
	e.verify("party-9")
	e.wantIdentifier("of an active account", "iban", iban, "active", account, "active")
	a := e.account(account)
	if len(a.Identifiers) != 1 || a.Identifiers[0].Value != iban || a.Identifiers[0].Status != "active" || a.Identifiers[0].AccountId != account {
		t.Errorf("the account shows the identifiers %v", a.Identifiers)
	}
	// What a rail needs besides: the asset, and whether credits are blocked.
	if got := e.resolveIBAN("iban", iban); got.AssetId != a.AssetId || got.BlockCredits {
		t.Errorf("resolved: %v", got)
	}
	if got := e.block(account, false, true); got != "" {
		t.Fatal(got)
	}
	if got := e.resolveIBAN("iban", iban); !got.BlockCredits {
		t.Errorf("resolved with credits blocked: %v", got)
	}

	// Closed: retired with the account, and still resolved to it, so that a
	// late return finds where the payment went.
	e.closeAccount(account)
	e.wantIdentifier("of a closed account", "iban", iban, "retired", account, "closed")
	want := []string{"reserved by " + maker, "reserved " + account + " by " + checker, "active " + account + " by " + maker, "retired " + account + " by " + maker}
	if got := e.identifierHistory("iban", iban); !slices.Equal(got, want) {
		t.Errorf("history of the IBAN:\n got %q\nwant %q", got, want)
	}

	// A pending account that is closed never had an active identifier: no
	// event says it was assigned or retired.
	approval, never := e.requestIBAN(e.known("party-8"))
	pending := e.approve(approval).AccountId
	e.closeAccount(pending)
	e.wantIdentifier("of an account closed while pending", "iban", never, "retired", pending, "closed")
	for _, ev := range e.events(pending) {
		if strings.HasPrefix(ev.Type, "account.identifier") {
			t.Errorf("an identifier that was never active has the event %v", ev)
		}
	}

	// Nothing that was issued, to an opening that was rejected or an account
	// that is closed, comes back: every later number is new.
	issued := []string{first, iban, never}
	e.known(party)
	for range 5 {
		_, next := e.requestIBAN(party)
		if slices.Contains(issued, next) {
			t.Fatalf("%s was issued twice", next)
		}
		issued = append(issued, next)
	}
	// The registry cannot forget one either.
	app := tenant.Router{Default: testdb.Pool(t, coretest.DSN(e.coreDB, "core_app"))}
	err := app.InTx(tenant.With(ctx, e.tenant), func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "DELETE FROM identifiers")
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("core_app deleting identifiers: %v", err)
	}

	// An identifier nobody has is not found; one that is malformed is refused.
	if code := codeOf(e.c.ResolveIdentifier, &corev1.ResolveIdentifierRequest{Type: "iban", Value: "AT000000000000000000"}); code != connect.CodeNotFound {
		t.Errorf("an unknown IBAN: %v", code)
	}
	if code := codeOf(e.c.ListIdentifierHistory, &corev1.ListIdentifierHistoryRequest{Type: "iban", Value: "AT000000000000000000"}); code != connect.CodeNotFound {
		t.Errorf("the history of an unknown IBAN: %v", code)
	}
	for _, bad := range []*corev1.ResolveIdentifierRequest{{Type: "card", Value: "x"}, {Type: "iban"}, {Type: "legacy", Value: strings.Repeat("x", 65)}} {
		if code := codeOf(e.c.ResolveIdentifier, bad); code != connect.CodeInvalidArgument {
			t.Errorf("resolving %v: %v", bad, code)
		}
	}

	// Another tenant has a range of its own and sees none of this.
	e.setRole(devstack.Outsider, e.newTenant(), "maker")
	other := e.as(devstack.Outsider)
	if code := codeOf(other.ResolveIdentifier, &corev1.ResolveIdentifierRequest{Type: "iban", Value: iban}); code != connect.CodeNotFound {
		t.Errorf("another tenant resolving %s: %v", iban, code)
	}
	if code := codeOf(other.ListIdentifierHistory, &corev1.ListIdentifierHistoryRequest{Type: "iban", Value: iban}); code != connect.CodeNotFound {
		t.Errorf("another tenant reading the history of %s: %v", iban, code)
	}
}

// Openings that are requested at the same time get different numbers, and
// a range that is used up refuses the next one.
func TestNumberRange(t *testing.T) {
	e := newEnv(t)
	e.known(party)
	const n = 12
	ibans := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			resp, err := e.c.OpenAccount(ctx, connect.NewRequest(&corev1.OpenAccountRequest{
				Meta: &corev1.CommandMeta{IdempotencyKey: fmt.Sprint("race-", i), IssuedAt: timestamppb.New(e.clock.Now())}, ProductCode: coreapp.ProductCurrentAccount, EntityCode: coreapp.EntityMain, PartyId: party,
			}))
			if err == nil {
				ibans[i] = resp.Msg.Iban
			}
		})
	}
	wg.Wait()
	slices.SortFunc(ibans, func(a, b string) int { return strings.Compare(a[min(4, len(a)):], b[min(4, len(b)):]) }) // by number
	for i, iban := range ibans {
		// Without a gap: a number is taken in the transaction that records it.
		if !validIBAN(iban) || !strings.HasSuffix(iban, fmt.Sprintf("99999%011d", i+1)) {
			t.Fatalf("%d openings at once reserved %q", n, ibans)
		}
	}

	// The last number of the range is issued, the one after it is not.
	type next struct{ N int64 }
	if got := query[next](e, "UPDATE number_ranges SET next_number = 99999999999 RETURNING next_number"); len(got) != 1 {
		t.Fatalf("number ranges: %v", got)
	}
	if _, last := e.requestIBAN(party); !strings.HasSuffix(last, "9999999999999999") {
		t.Errorf("the last IBAN of the range is %s", last)
	}
	resp := call(t, e.c.OpenAccount, &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: coreapp.EntityMain, PartyId: party})
	if resp.RejectionReason != "number_range_unavailable" || resp.ApprovalId != "" || resp.Iban != "" {
		t.Errorf("an opening beyond the range: %v", resp)
	}
	if got := call(t, e.c.ListApprovals, &corev1.ListApprovalsRequest{}).Approvals; len(got) != n+1 {
		t.Errorf("%d approvals wait, want %d", len(got), n+1)
	}
	account := e.approve(call(t, e.c.ListApprovals, &corev1.ListApprovalsRequest{}).Approvals[0].ApprovalId).AccountId
	if got := e.assign(account, "iban", ""); got.RejectionReason != "number_range_unavailable" || got.Identifier != nil {
		t.Errorf("a further IBAN beyond the range: %v", got)
	}
}

// Staff give an account further identifiers, retire one, and move one to
// another account with a checker's approval. Each change is in the history,
// and in the stream of the accounts it concerns.
func TestAssignRetireMove(t *testing.T) {
	e := newEnv(t)
	_, maker := signIn(t, devstack.Maker)
	_, checker := signIn(t, devstack.Checker)
	account, successor := e.open(), e.open()
	main := e.account(account).Identifiers[0].Value
	tail := func(account string, n int) []*eventsv1.Event {
		t.Helper()
		all := e.events(account)
		if len(all) < n {
			t.Fatalf("events of %s: %v", account, all)
		}
		return all[len(all)-n:]
	}
	assigned := func(actor, account, typ, value, previous string) *eventsv1.Event {
		return &eventsv1.Event{Type: "account.identifier_assigned", Actor: actor, CorrelationId: "corr", CausationId: e.last(), EntityId: e.entityID(),
			Payload: &eventsv1.Event_AccountIdentifierAssigned{AccountIdentifierAssigned: &eventsv1.AccountIdentifierAssigned{
				AccountId: account, IdentifierType: typ, Value: value, PreviousAccountId: previous,
			}}}
	}
	wantLast := func(what, account string, want *eventsv1.Event) {
		t.Helper()
		if got := tail(account, 1)[0]; got.String() != want.String() {
			t.Errorf("%s: the last event of %s is\n got %v\nwant %v", what, account, got, want)
		}
	}

	// A second IBAN, to tell payers apart: the next of the range, active at once.
	virtual := e.assign(account, "iban", "")
	if virtual.RejectionReason != "" || !validIBAN(virtual.Identifier.Value) || virtual.Identifier.Value == main || virtual.Identifier.Status != "active" {
		t.Fatalf("a second IBAN: %v", virtual)
	}
	wantLast("a second IBAN", account, assigned(maker, account, "iban", virtual.Identifier.Value, ""))
	e.keys--
	if again := e.assign(account, "iban", ""); again.Identifier.Value != virtual.Identifier.Value {
		t.Errorf("the command sent again issued %v", again)
	}
	// A number from the system before, as it is.
	if got := e.assign(account, "legacy", "0012-345/6"); got.RejectionReason != "" || got.Identifier.Status != "active" {
		t.Fatalf("a legacy number: %v", got)
	}
	wantLast("a legacy number", account, assigned(maker, account, "legacy", "0012-345/6", ""))
	e.wantIdentifier("a legacy number", "legacy", "0012-345/6", "active", account, "active")
	if got := e.account(account).Identifiers; len(got) != 3 {
		t.Errorf("identifiers of the account: %v", got)
	}
	events := len(e.events(account)) + len(e.events(successor))
	for what, c := range map[string]struct {
		got  *corev1.AssignIdentifierResponse
		want string
	}{
		"a legacy number that is taken":     {e.assign(successor, "legacy", "0012-345/6"), "identifier_exists"},
		"an account that does not exist":    {e.assign(e.tenant.String(), "iban", ""), "account_not_found"},
		"an account that does not exist II": {e.assign(e.tenant.String(), "legacy", "7"), "account_not_found"},
	} {
		if c.got.RejectionReason != c.want || c.got.Identifier != nil {
			t.Errorf("%s: %v, want %s", what, c.got, c.want)
		}
	}
	for _, bad := range []*corev1.AssignIdentifierRequest{
		{AccountId: account, Type: "iban", Value: main}, {AccountId: account, Type: "legacy"}, {AccountId: account, Type: "card", Value: "1"},
		{AccountId: account, Type: "legacy", Value: strings.Repeat("7", 65)}, {AccountId: "x", Type: "iban"},
	} {
		bad.Meta = e.meta()
		if code := codeOf(e.c.AssignIdentifier, bad); code != connect.CodeInvalidArgument {
			t.Errorf("assigning %v: %v", bad, code)
		}
	}

	// Retired by staff: the account stays open and keeps its other identifiers.
	if got := e.retire("iban", virtual.Identifier.Value); got.RejectionReason != "" || got.Identifier.Status != "retired" || got.Identifier.AccountId != account {
		t.Fatalf("retiring: %v", got)
	}
	wantLast("retired by staff", account, &eventsv1.Event{Type: "account.identifier_retired", Actor: maker, CorrelationId: "corr", CausationId: e.last(), EntityId: e.entityID(),
		Payload: &eventsv1.Event_AccountIdentifierRetired{AccountIdentifierRetired: &eventsv1.AccountIdentifierRetired{
			AccountId: account, IdentifierType: "iban", Value: virtual.Identifier.Value,
		}}})
	events++
	e.wantIdentifier("retired by staff", "iban", virtual.Identifier.Value, "retired", account, "active")
	e.wantIdentifier("the account's first IBAN", "iban", main, "active", account, "active")
	// Again, and for one that does not exist: nothing changes.
	if got := e.retire("iban", virtual.Identifier.Value); got.RejectionReason != "" || got.Identifier.Status != "retired" {
		t.Errorf("retiring twice: %v", got)
	}
	if got := e.retire("legacy", "nobody's"); got.RejectionReason != "identifier_not_found" {
		t.Errorf("retiring an unknown identifier: %v", got)
	}

	// A move needs a checker. What cannot be moved is refused to the maker.
	pending := e.approve(e.requestOpen(e.known("party-7"))).AccountId
	// What a pending account is given is reserved with it, without an event.
	if got := e.assign(pending, "legacy", "P-1"); got.RejectionReason != "" || got.Identifier.Status != "reserved" {
		t.Errorf("a legacy number for a pending account: %v", got)
	}
	// It stays with the account until that is active: retired or moved
	// away, the account could become active without its IBAN.
	reserved := e.account(pending).Identifiers[0].Value
	for _, i := range [][2]string{{"legacy", "P-1"}, {"iban", reserved}} {
		if got := e.retire(i[0], i[1]); got.RejectionReason != "identifier_not_assigned" {
			t.Errorf("retiring the reserved %s: %v", i[0], got)
		}
		e.wantIdentifier("after the refused retirement", i[0], i[1], "reserved", pending, "pending")
	}
	if got := e.events(pending); len(got) != 1 {
		t.Errorf("events of the pending account: %v", got)
	}
	_, waiting := e.requestIBAN(e.known("party-6"))
	for what, c := range map[string]struct {
		got  *corev1.MoveIdentifierResponse
		want string
	}{
		"to the account it names":            {e.move("iban", main, account), "same_account"},
		"an IBAN that waits for its checker": {e.move("iban", waiting, successor), "identifier_not_assigned"},
		"the IBAN of a pending account":      {e.move("iban", reserved, successor), "identifier_not_assigned"},
		"an identifier that does not exist":  {e.move("legacy", "nobody's", successor), "identifier_not_found"},
		"to an account that does not exist":  {e.move("iban", main, e.tenant.String()), "account_not_found"},
		"to an account that is not active":   {e.move("iban", main, pending), "account_not_active"},
	} {
		if c.got.RejectionReason != c.want || c.got.ApprovalId != "" {
			t.Errorf("a move %s: %v, want %s", what, c.got, c.want)
		}
	}
	if got := len(e.events(account)) + len(e.events(successor)); got != events {
		t.Errorf("refused commands left %d events", got-events)
	}
	request := e.move("legacy", "0012-345/6", successor)
	if request.RejectionReason != "" || request.ApprovalId == "" {
		t.Fatalf("a move: %v", request)
	}
	e.wantIdentifier("a move that waits for its checker", "legacy", "0012-345/6", "active", account, "active")
	if got := e.approve(request.ApprovalId); got.AccountId != successor {
		t.Errorf("the approval of the move: %v", got)
	}
	e.wantIdentifier("moved", "legacy", "0012-345/6", "active", successor, "active")
	// Both accounts hear of it, with the same payload.
	moved := assigned(checker, successor, "legacy", "0012-345/6", account)
	wantLast("moved, at the new account", successor, moved)
	wantLast("moved, at the old account", account, moved)
	want := []string{"active " + account + " by " + maker, "active " + successor + " by " + checker}
	if got := e.identifierHistory("legacy", "0012-345/6"); !slices.Equal(got, want) {
		t.Errorf("history of the moved number:\n got %q\nwant %q", got, want)
	}

	// The identifier of a closed account goes to its successor: it was
	// retired, and names an account again. The closed account's stream has
	// ended and stays as it is.
	e.closeAccount(account)
	e.wantIdentifier("of the closed account", "iban", main, "retired", account, "closed")
	closed := len(e.events(account))
	if got := e.assign(account, "legacy", "late"); got.RejectionReason != "account_closed" {
		t.Errorf("an identifier for a closed account: %v", got)
	}
	e.approve(e.move("iban", main, successor).ApprovalId)
	e.wantIdentifier("moved to the successor", "iban", main, "active", successor, "active")
	wantLast("a retired identifier moved", successor, assigned(checker, successor, "iban", main, account))
	if got := e.events(account); len(got) != closed || got[closed-1].Type != "account.closed" {
		t.Errorf("the closed account's stream: %v", got)
	}
	// An approval that comes too late is used up without a change.
	late := e.move("legacy", "0012-345/6", pending)
	if late.RejectionReason != "account_not_active" {
		t.Fatalf("a move to a pending account: %v", late)
	}
	e.verify("party-7")
	e.wantIdentifier("of the account once it is active", "legacy", "P-1", "active", pending, "active")
	if got := e.events(pending); len(got) != 4 || got[2].Type != "account.identifier_assigned" || got[3].Type != "account.identifier_assigned" {
		t.Errorf("events of the account once it is active: %v", got)
	}
	late = e.move("legacy", "0012-345/6", pending)
	e.closeAccount(pending)
	if got := e.decide(late.ApprovalId); got.RejectionReason != "account_not_active" {
		t.Errorf("a move approved after its account closed: %v", got)
	}
	e.wantIdentifier("after the late approval", "legacy", "0012-345/6", "active", successor, "active")
	// Closing the successor retires everything it has, each with an event.
	e.closeAccount(successor)
	got := tail(successor, 4)
	types := []string{got[0].Type, got[1].Type, got[2].Type, got[3].Type}
	if !slices.Equal(types, []string{"account.identifier_retired", "account.identifier_retired", "account.identifier_retired", "account.closed"}) {
		t.Errorf("the end of the successor's stream: %v", types)
	}
	for _, i := range e.account(successor).Identifiers {
		if i.Status != "retired" {
			t.Errorf("after the closure: %v", i)
		}
	}
	// Each read of an account through an identifier is recorded.
	type read struct {
		Operation string
		N         int64
	}
	reads := query[read](e, "SELECT operation, count(*) FROM read_audit WHERE operation IN ('ResolveIdentifier', 'ListIdentifierHistory') GROUP BY 1 ORDER BY 1")
	if len(reads) != 2 || reads[0].N != 2 || reads[1].N < 8 {
		t.Errorf("reads through identifiers: %v", reads)
	}
}

// Core's asset commands: an asset is added to the Ledger's registry and
// delisted there, each with an event of the asset.
func TestAssets(t *testing.T) {
	e := newEnv(t)
	_, maker := signIn(t, devstack.Maker)
	account := e.open()
	cal := e.calendar().CalendarId
	add := func(code, calendar string) *corev1.AddAssetResponse {
		t.Helper()
		return call(t, e.c.AddAsset, &corev1.AddAssetRequest{
			Meta: e.meta(), Code: code, Class: corev1.AssetClass_ASSET_CLASS_CRYPTO, Scale: 8, CalendarId: calendar,
		})
	}
	set := func(asset string, status corev1.AssetStatus) string {
		t.Helper()
		return call(t, e.c.SetAssetStatus, &corev1.SetAssetStatusRequest{Meta: e.meta(), AssetId: asset, Status: status}).RejectionReason
	}
	const active, delisted = corev1.AssetStatus_ASSET_STATUS_ACTIVE, corev1.AssetStatus_ASSET_STATUS_DELISTED
	ev := func(typ string, set func(*eventsv1.Event)) *eventsv1.Event {
		out := &eventsv1.Event{Type: typ, Actor: maker, CorrelationId: "corr", CausationId: e.last()}
		set(out)
		return out
	}

	btc := add("BTC", cal)
	if btc.RejectionReason != "" || btc.AssetId == "" {
		t.Fatalf("adding an asset: %v", btc)
	}
	want := []*eventsv1.Event{ev("asset.added", func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_AssetAdded{AssetAdded: &eventsv1.AssetAdded{
			AssetId: btc.AssetId, Code: "BTC", Class: "crypto", Scale: 8, CalendarId: cal,
		}}
	})}
	e.wantEvents("an asset added", btc.AssetId, want...)
	// The Ledger has it, as Core sent it.
	type asset struct {
		Code, Class, Status string
		Scale               int32
	}
	atLedger := func(assetID string) asset {
		t.Helper()
		return queryDB[asset](e, ledgertest.DSN(e.ledgerDB, "ledger_app"), "SELECT code, class, status, scale FROM assets WHERE asset_id = $1", assetID)[0]
	}
	if got := atLedger(btc.AssetId); got != (asset{"BTC", "crypto", "active", 8}) {
		t.Errorf("the asset at the Ledger: %+v", got)
	}
	// Core serves the scale, so a client can show the integers it gets as
	// decimals, and neither service's role can change it (C159).
	listed := map[string]int32{}
	for _, a := range call(t, e.c.ListAssets, &corev1.ListAssetsRequest{}).Assets {
		if a.AssetId == "" || a.Status != "active" {
			t.Errorf("a listed asset: %v", a)
		}
		listed[a.Code] = a.Scale
	}
	if !maps.Equal(listed, map[string]int32{"BTC": 8, "EUR": 2}) {
		t.Errorf("the assets Core lists: %v", listed)
	}
	for role, dsn := range map[string]string{
		"core_app": coretest.DSN(e.coreDB, "core_app"), "ledger_app": ledgertest.DSN(e.ledgerDB, "ledger_app"),
	} {
		app := tenant.Router{Default: testdb.Pool(t, dsn)}
		err := app.InTx(tenant.With(ctx, e.tenant), func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "UPDATE assets SET scale = 2 WHERE code = 'BTC'")
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s changing a scale: %v", role, err)
		}
	}
	e.keys--
	if again := add("BTC", cal); again.AssetId != btc.AssetId {
		t.Errorf("the command sent again: %v", again)
	}
	if got := add("BTC", cal); got.RejectionReason != "asset_code_exists" || got.AssetId != "" {
		t.Errorf("a code that is taken: %v", got)
	}
	if got := add("EUR", cal); got.RejectionReason != "asset_code_exists" {
		t.Errorf("the code of the tenant's first asset: %v", got)
	}
	if got := add("ETH", account); got.RejectionReason != "calendar_not_found" {
		t.Errorf("a calendar that does not exist: %v", got)
	}
	// A code whose calendar was not found is still free.
	if got := add("ETH", cal); got.RejectionReason != "" {
		t.Errorf("the code after a refusal: %v", got)
	}
	for what, bad := range map[string]*corev1.AddAssetRequest{
		"no code":          {Class: 1, CalendarId: cal},
		"no class":         {Code: "X", CalendarId: cal},
		"an unknown class": {Code: "X", Class: 9, CalendarId: cal},
		"a scale of 39":    {Code: "X", Class: 1, Scale: 39, CalendarId: cal},
		"no calendar":      {Code: "X", Class: 1},
	} {
		bad.Meta = e.meta()
		if code := codeOf(e.c.AddAsset, bad); code != connect.CodeInvalidArgument {
			t.Errorf("adding an asset with %s: %v", what, code)
		}
	}

	// Delisted and active again: an event for each change, none for a
	// status the asset has.
	changed := func(code, asset, status string) func(*eventsv1.Event) {
		return func(out *eventsv1.Event) {
			out.Payload = &eventsv1.Event_AssetStatusChanged{AssetStatusChanged: &eventsv1.AssetStatusChanged{AssetId: asset, Code: code, Status: status}}
		}
	}
	if got := set(btc.AssetId, active); got != "" {
		t.Error(got)
	}
	e.wantEvents("the status it has", btc.AssetId, want...)
	if got := set(btc.AssetId, delisted); got != "" {
		t.Fatal(got)
	}
	want = append(want, ev("asset.status_changed", changed("BTC", btc.AssetId, "delisted")))
	if got := set(btc.AssetId, delisted); got != "" {
		t.Error(got)
	}
	e.wantEvents("delisted", btc.AssetId, want...)
	if got := atLedger(btc.AssetId).Status; got != "delisted" {
		t.Errorf("the status at the Ledger: %s", got)
	}
	if got := set(account, delisted); got != "asset_not_found" {
		t.Errorf("an asset that does not exist: %q", got)
	}
	if code := codeOf(e.c.SetAssetStatus, &corev1.SetAssetStatusRequest{Meta: e.meta(), AssetId: btc.AssetId}); code != connect.CodeInvalidArgument {
		t.Errorf("no status: %v", code)
	}

	// The asset the tenant started with: delisted, no account is opened in
	// it, at the request or at an approval that was asked for before, whose
	// IBAN is then retired. The accounts it has are booked to as before.
	// Active again, accounts are opened.
	eur := e.account(account).AssetId
	early, iban := e.requestIBAN(party)
	if got := set(eur, delisted); got != "" {
		t.Fatal(got)
	}
	e.wantEvents("the first asset delisted", eur, ev("asset.status_changed", changed("EUR", eur, "delisted")))
	open := &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: coreapp.EntityMain, PartyId: party}
	if got := call(t, e.c.OpenAccount, open); got.RejectionReason != "asset_delisted" || got.ApprovalId != "" || got.Iban != "" {
		t.Errorf("an opening in a delisted asset: %v", got)
	}
	if got := e.decide(early); got.RejectionReason != "asset_delisted" || got.AccountId != "" {
		t.Errorf("an opening approved after the asset was delisted: %v", got)
	}
	e.wantIdentifier("of an opening that was refused at its approval", "iban", iban, "retired", "", "")
	e.deposit(account, "5")
	e.wantBooked(account, "5")
	if got := set(eur, active); got != "" {
		t.Fatal(got)
	}
	e.open()

	// A command whose answer is lost is completed by the recovery, once.
	e.link.fault.Store(loseResponse)
	if code := codeOf(e.c.AddAsset, &corev1.AddAssetRequest{
		Meta: e.meta(), Code: "USD", Class: corev1.AssetClass_ASSET_CLASS_FIAT, Scale: 2, CalendarId: cal,
	}); code != connect.CodeUnavailable {
		t.Fatalf("with the fault: %v", code)
	}
	e.link.fault.Store("")
	e.recover(1)
	type row struct{ ID, Status string }
	usd := query[row](e, "SELECT asset_id::text, status FROM assets WHERE code = 'USD'")
	if len(usd) != 1 || usd[0].Status != "active" || len(e.events(usd[0].ID)) != 1 {
		t.Errorf("the asset after the recovery: %v", usd)
	}
}
