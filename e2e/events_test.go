package e2e

import (
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/platform/id"
)

// last is the idempotency key of the command sent last.
func (e *env) last() string { return "key-" + strconv.Itoa(e.keys) }

// events are the events of an aggregate in Core's outbox, in the order of
// their numbers. What every event must have is checked here, and what
// differs from run to run is left out of the result: the event id, the time,
// and the key of a command the scheduler made up.
func (e *env) events(aggregate string) []*eventsv1.Event {
	e.t.Helper()
	type row struct {
		Seq       int64
		EventType string
		EventID   string
		Event     []byte
	}
	var out []*eventsv1.Event
	seen := map[string]bool{}
	for i, r := range query[row](e, "SELECT seq, event_type, event_id::text, event FROM outbox WHERE aggregate_id = $1 ORDER BY seq", aggregate) {
		ev := &eventsv1.Event{}
		if err := proto.Unmarshal(r.Event, ev); err != nil {
			e.t.Fatal(err)
		}
		eventID, err := id.Parse(ev.EventId)
		at := ev.OccurredAt.AsTime()
		if err != nil || seen[ev.EventId] || r.EventID != ev.EventId || r.Seq != int64(i+1) || ev.Sequence != r.Seq || r.EventType != ev.Type ||
			ev.TenantId != e.tenant.String() || ev.AggregateId != aggregate || ev.SchemaVersion != 1 ||
			at.After(e.clock.Now()) || !eventID.Time().Equal(at.Truncate(1e6)) {
			e.t.Fatalf("event %d of %s: row (%d, %s, %s), envelope %v", i+1, aggregate, r.Seq, r.EventType, r.EventID, ev)
		}
		seen[ev.EventId] = true
		ev.EventId, ev.OccurredAt, ev.TenantId, ev.AggregateId, ev.Sequence, ev.SchemaVersion = "", nil, "", "", 0, 0
		if strings.HasPrefix(ev.CausationId, "dispatch:") {
			ev.CausationId = "dispatch:"
		}
		out = append(out, ev)
	}
	return out
}

// entityID is the tenant's first entity: the only one, unless the test made
// another.
func (e *env) entityID() string {
	e.t.Helper()
	return call(e.t, e.c.ListEntities, &corev1.ListEntitiesRequest{}).Entities[0].EntityId
}

func (e *env) wantEvents(what, aggregate string, want ...*eventsv1.Event) {
	e.t.Helper()
	got := e.events(aggregate)
	for i := range max(len(got), len(want)) {
		if i >= len(got) || i >= len(want) || !proto.Equal(got[i], want[i]) {
			e.t.Fatalf("%s: event %d of %d differs or is missing (want %d):\n got %v\nwant %v", what, i+1, len(got), len(want), got[min(i, len(got)-1):], want[min(i, len(want)-1):])
		}
	}
}

// Every change of an account's state leaves one event in the outbox, in the
// transaction of the change: numbered per account without a gap, with the
// command it came from and who sent it. A command that changes nothing
// leaves none.
func TestEvents(t *testing.T) {
	e := newEnv(t)
	_, maker := signIn(t, devstack.Maker)
	_, checker := signIn(t, devstack.Checker)
	ev := func(typ, actor string, set func(*eventsv1.Event)) *eventsv1.Event {
		out := &eventsv1.Event{Type: typ, Actor: actor, CorrelationId: "corr", CausationId: e.last(), EntityId: e.entityID()}
		set(out)
		return out
	}

	// An account of a party that is not verified yet: opened by the
	// checker's approval, active by the maker's verification.
	pending := e.approve(e.requestOpen(e.known("party-9"))).AccountId
	a := e.account(pending)
	type entity struct{ ID string }
	entityID := query[entity](e, "SELECT entity_id::text FROM account_ledger_accounts WHERE account_id = $1", pending)[0].ID
	ledgerAccount := func(account string) string {
		return query[entity](e, "SELECT ledger_account_id::text FROM account_ledger_accounts WHERE account_id = $1", account)[0].ID
	}
	opened := func(account, partyID, status string) func(*eventsv1.Event) {
		return func(out *eventsv1.Event) {
			out.Payload = &eventsv1.Event_AccountOpened{AccountOpened: &eventsv1.AccountOpened{
				AccountId: account, ProductCode: coreapp.ProductCurrentAccount, ProductVersion: 1,
				AssetId: a.AssetId, EntityId: entityID, OwnerPartyId: partyID, Status: status,
				LedgerAccountId: ledgerAccount(account),
				Signers:         []*eventsv1.Signer{{PartyId: partyID, SigningClass: "A"}},
				SigningRule:     []*eventsv1.SigningClause{{Classes: []string{"A"}, Signers: 1}},
			}}
		}
	}
	activated := func(account string) func(*eventsv1.Event) {
		return func(out *eventsv1.Event) {
			out.Payload = &eventsv1.Event_AccountActivated{AccountActivated: &eventsv1.AccountActivated{AccountId: account}}
		}
	}
	// The account's IBAN names it from the moment it is active.
	assigned := func(account string) func(*eventsv1.Event) {
		return func(out *eventsv1.Event) {
			out.Payload = &eventsv1.Event_AccountIdentifierAssigned{AccountIdentifierAssigned: &eventsv1.AccountIdentifierAssigned{
				AccountId: account, IdentifierType: "iban", Value: e.account(account).Identifiers[0].Value,
			}}
		}
	}
	wantPending := []*eventsv1.Event{ev("account.opened", checker, opened(pending, "party-9", "pending"))}
	e.wantEvents("a pending account", pending, wantPending...)
	e.verify("party-9")
	wantPending = append(wantPending, ev("account.activated", maker, activated(pending)), ev("account.identifier_assigned", maker, assigned(pending)))
	e.verify("party-9") // nothing waits for it any more
	e.wantEvents("after the verification", pending, wantPending...)

	// An account that is active at once has both events from its approval.
	account := e.open()
	want := []*eventsv1.Event{
		ev("account.opened", checker, opened(account, party, "active")), ev("account.activated", checker, activated(account)),
		ev("account.identifier_assigned", checker, assigned(account)),
	}
	e.wantEvents("an account of a verified party", account, want...)
	add := func(what, typ, actor string, set func(*eventsv1.Event)) {
		t.Helper()
		want = append(want, ev(typ, actor, set))
		e.wantEvents(what, account, want...)
	}

	// A block, with the trace of its request; sent again it is one event.
	block := connect.NewRequest(&corev1.BlockAccountRequest{Meta: e.meta(), AccountId: account, Credits: true})
	block.Header().Set("Traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
	for range 2 {
		if resp, err := e.c.BlockAccount(ctx, block); err != nil || resp.Msg.RejectionReason != "" {
			t.Fatalf("block: %v, %v", resp, err)
		}
	}
	add("a block", "account.blocked", maker, func(out *eventsv1.Event) {
		out.Traceparent = block.Header().Get("Traceparent")
		out.Payload = &eventsv1.Event_AccountBlocked{AccountBlocked: &eventsv1.AccountBlocked{AccountId: account, BlockCredits: true}}
	})
	if got := e.block(account, true, false); got != "" {
		t.Fatal(got)
	}
	add("a second block", "account.blocked", maker, func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_AccountBlocked{AccountBlocked: &eventsv1.AccountBlocked{AccountId: account, BlockDebits: true, BlockCredits: true}}
	})
	if got := e.block(account, true, false); got != "" {
		t.Fatal(got)
	}
	e.wantEvents("a block the account has", account, want...)

	// A request for approval changes nothing yet; the approval does, as the checker.
	unblock := call(t, e.c.UnblockAccount, &corev1.UnblockAccountRequest{Meta: e.meta(), AccountId: account, Debits: true, Credits: true}).ApprovalId
	e.wantEvents("a request to unblock", account, want...)
	e.approve(unblock)
	add("the unblocking", "account.unblocked", checker, func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_AccountUnblocked{AccountUnblocked: &eventsv1.AccountUnblocked{AccountId: account}}
	})
	e.approve(e.limit(account, "500"))
	add("a limit", "limit.changed", checker, func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_LimitChanged{LimitChanged: &eventsv1.LimitChanged{AccountId: account, CreditLimit: "500", AssetId: a.AssetId}}
	})
	// What the account has already is no change and leaves no event.
	e.approve(e.limit(account, "500"))
	e.wantEvents("a limit the account has", account, want...)
	e.known("party-2") // no event: C111
	role := func(r corev1.PartyRole, remove bool) string {
		req := &corev1.SetPartyRoleRequest{Meta: e.meta(), AccountId: account, PartyId: "party-2", Role: r, Remove: remove}
		if !remove {
			req.SigningClass = corev1.SigningClass_SIGNING_CLASS_B
		}
		return call(t, e.c.SetPartyRole, req).ApprovalId
	}
	e.approve(role(corev1.PartyRole_PARTY_ROLE_SIGNATORY, false))
	add("a party role", "account.party_role_changed", checker, func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_AccountPartyRoleChanged{AccountPartyRoleChanged: &eventsv1.AccountPartyRoleChanged{
			AccountId: account, PartyId: "party-2", Role: "signatory", SigningClass: "B",
		}}
	})
	e.approve(role(corev1.PartyRole_PARTY_ROLE_SIGNATORY, false))
	e.wantEvents("a role the party has", account, want...)
	rule := func(clauses ...*corev1.SigningClause) string {
		return call(t, e.c.SetSigningRule, &corev1.SetSigningRuleRequest{Meta: e.meta(), AccountId: account, Clauses: clauses}).ApprovalId
	}
	e.approve(rule(clause(1, "50000", classA), clause(2, "", classA, classB)))
	add("a signing rule", "account.signing_rule_changed", checker, func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_AccountSigningRuleChanged{AccountSigningRuleChanged: &eventsv1.AccountSigningRuleChanged{
			AccountId: account, Version: 2,
			Clauses: []*eventsv1.SigningClause{{Classes: []string{"A"}, Signers: 1, AmountLimit: "50000"}, {Classes: []string{"A", "B"}, Signers: 2}},
		}}
	})
	e.approve(rule(clause(1, "50000", classA), clause(2, "", classA, classB)))
	e.wantEvents("the rule the account has", account, want...)
	e.approve(rule(clause(1, "", classA)))
	add("the first rule again", "account.signing_rule_changed", checker, func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_AccountSigningRuleChanged{AccountSigningRuleChanged: &eventsv1.AccountSigningRuleChanged{
			AccountId: account, Version: 3, Clauses: []*eventsv1.SigningClause{{Classes: []string{"A"}, Signers: 1}},
		}}
	})
	e.approve(role(corev1.PartyRole_PARTY_ROLE_UNSPECIFIED, true))
	add("a party role removed", "account.party_role_changed", checker, func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_AccountPartyRoleChanged{AccountPartyRoleChanged: &eventsv1.AccountPartyRoleChanged{
			AccountId: account, PartyId: "party-2",
		}}
	})
	// An approval that is rejected.
	if resp := call(t, e.checker.Reject, &corev1.RejectRequest{Meta: e.meta(), ApprovalId: e.limit(account, "900")}); resp.RejectionReason != "" {
		t.Fatal(resp)
	}
	// Postings are the Ledger's events, not Core's.
	e.deposit(account, "100")
	e.wantEvents("a rejected approval and a deposit", account, want...)

	// A command whose outcome is not known: stuck is an event of the
	// account, once; that staff then resolve it as failed is none.
	e.link.fault.Store(loseRequest)
	if code := codeOf(e.c.BlockAccount, &corev1.BlockAccountRequest{Meta: e.meta(), AccountId: account, Debits: true}); code != connect.CodeUnavailable {
		t.Fatalf("block with the fault: %v", code)
	}
	blockKey := e.last()
	in := e.stick()
	e.link.fault.Store("")
	stuck := ev("command.intent_stuck", maker, func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_CommandIntentStuck{CommandIntentStuck: &eventsv1.CommandIntentStuck{
			IntentId: in.IntentId, CommandType: "BlockAccount", AccountId: account, Attempts: coreapp.DefaultRecoveryAttempts,
		}}
	})
	stuck.CausationId = blockKey
	want = append(want, stuck)
	if resp := e.resolve(in.IntentId); resp.Resolution != "failed" {
		t.Fatal(resp)
	}
	e.wantEvents("a stuck command", account, want...)

	// Closure: started by the approval, not completed while there is a
	// balance, closed when the Ledger has closed the account.
	e.approve(call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: account}).ApprovalId)
	add("a closure", "account.closure_started", checker, func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_AccountClosureStarted{AccountClosureStarted: &eventsv1.AccountClosureStarted{AccountId: account}}
	})
	if got := e.complete(account); got != "balance_not_zero" {
		t.Fatal(got)
	}
	e.approve(e.adjust(account, debit, "100"))
	e.wantEvents("a refused completion and the payout", account, want...)
	if got := e.complete(account); got != "" {
		t.Fatal(got)
	}
	// The identifier goes with the account, before the account's last event.
	want = append(want, ev("account.identifier_retired", maker, func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_AccountIdentifierRetired{AccountIdentifierRetired: &eventsv1.AccountIdentifierRetired{
			AccountId: account, IdentifierType: "iban", Value: e.account(account).Identifiers[0].Value,
		}}
	}))
	add("the end of the closure", "account.closed", maker, func(out *eventsv1.Event) {
		out.Payload = &eventsv1.Event_AccountClosed{AccountClosed: &eventsv1.AccountClosed{AccountId: account}}
	})
	e.wantEvents("the other account, untouched since", pending, wantPending...)

	// A day close is an event of its calendar, by the scheduler.
	cal := e.calendar().CalendarId
	e.at("2026-01-16T00:00:00Z")
	e.dispatch(1)
	e.dispatch(0)
	e.wantEvents("a day close", cal, &eventsv1.Event{
		Type: "business_day.closed", Actor: "core:scheduler", CausationId: "core:close-day:" + cal + ":2026-01-15",
		Payload: &eventsv1.Event_BusinessDayClosed{BusinessDayClosed: &eventsv1.BusinessDayClosed{
			CalendarId: cal, BusinessDate: "2026-01-15", NextBusinessDate: "2026-01-16",
		}},
	})
	// Another tenant has none of this.
	e.tenant = e.newTenant()
	type count struct{ N int64 }
	if n := query[count](e, "SELECT count(*) FROM outbox")[0].N; n != 0 {
		t.Errorf("a new tenant reads %d events", n)
	}
}

// The events of fees: what a step booked and what it waived, with the fee
// as it stands then.
func TestFeeEvents(t *testing.T) {
	e := newEnv(t)
	e.feeTenant("500", "partial")
	rich, poor, empty := e.open(), e.open(), e.open()
	e.deposit(rich, "1000")
	e.deposit(poor, "100")
	e.run("2026-02-02")
	asset := e.account(rich).AssetId
	fees := func(account string) []*eventsv1.Event {
		t.Helper()
		all := e.events(account)
		if len(all) < 3 || all[2].Type != "account.identifier_assigned" {
			t.Fatalf("events of %s: %v", account, all)
		}
		return all[3:]
	}
	state := func(charged, waived string) *eventsv1.FeeState {
		return &eventsv1.FeeState{Amount: "274", Charged: charged, Waived: waived, Open: "0", InsufficientFunds: "partial"}
	}
	charged := func(account, amount string, fee *eventsv1.FeeState) *eventsv1.Event {
		entries := e.entries(account)
		return &eventsv1.Event{Type: "fee.charged", Actor: "core:scheduler", CausationId: "dispatch:", EntityId: e.entityID(), Payload: &eventsv1.Event_FeeCharged{
			FeeCharged: &eventsv1.FeeCharged{AccountId: account, Period: "2026-01", Amount: amount, TransactionId: entries[0].TransactionId, Fee: fee, AssetId: asset},
		}}
	}
	waived := func(account, amount string, fee *eventsv1.FeeState) *eventsv1.Event {
		return &eventsv1.Event{Type: "fee.waived", Actor: "core:scheduler", CausationId: "dispatch:", EntityId: e.entityID(), Payload: &eventsv1.Event_FeeWaived{
			FeeWaived: &eventsv1.FeeWaived{AccountId: account, Period: "2026-01", Amount: amount, Fee: fee, AssetId: asset},
		}}
	}
	for _, c := range []struct {
		what, account string
		want          []*eventsv1.Event
	}{
		{"an account that can pay", rich, []*eventsv1.Event{charged(rich, "274", state("274", "0"))}},
		{"one that can pay a part", poor, []*eventsv1.Event{charged(poor, "100", state("100", "174")), waived(poor, "174", state("100", "174"))}},
		{"one with nothing", empty, []*eventsv1.Event{waived(empty, "274", state("0", "274"))}},
	} {
		got := fees(c.account)
		if len(got) != len(c.want) {
			t.Fatalf("%s: fee events %v, want %v", c.what, got, c.want)
		}
		for i := range got {
			if !proto.Equal(got[i], c.want[i]) {
				t.Errorf("%s, fee event %d:\n got %v\nwant %v", c.what, i+1, got[i], c.want[i])
			}
		}
	}
	// A fee that the Ledger refuses to book has no event.
	if got := e.block(rich, true, false); got != "" {
		t.Fatal(got)
	}
	e.at("2026-03-02T12:00:00Z")
	if err := e.pass(); err == nil {
		t.Fatal("the fee of a blocked account did not fail the scheduler's pass")
	}
	if got := fees(rich); len(e.fees(rich)) != 2 || len(got) != 2 || got[1].Type != "account.blocked" {
		t.Errorf("after a refused fee: fees %q, events %v", e.fees(rich), got)
	}
}

// A fee that is deferred is neither booked nor waived and has no event
// until it is collected.
func TestDeferredFeeEvents(t *testing.T) {
	e := newEnv(t)
	e.feeTenant("500", "defer")
	account := e.open()
	e.run("2026-02-02")
	if got := e.events(account); len(e.fees(account)) != 1 || len(got) != 3 {
		t.Fatalf("a deferred fee: fees %q, events %v", e.fees(account), got)
	}
	// Collected when the next month is decided, which is deferred in turn.
	e.deposit(account, "300")
	e.run("2026-03-02")
	got := e.events(account)
	if len(got) != 4 || got[3].Type != "fee.charged" || got[3].GetFeeCharged().GetPeriod() != "2026-01" || got[3].GetFeeCharged().GetAmount() != "274" || got[3].GetFeeCharged().GetFee().GetOpen() != "0" {
		t.Errorf("the deferred fee collected: %v", got)
	}
}
