package api_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/ledger/internal/holds"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/id"
)

const (
	authorisation = ledgerv1.HoldKind_HOLD_KIND_AUTHORISATION
	earmark       = ledgerv1.HoldKind_HOLD_KIND_EARMARK
	seizure       = ledgerv1.HoldKind_HOLD_KIND_SEIZURE
	keep          = ledgerv1.Remainder_REMAINDER_KEEP
	release       = ledgerv1.Remainder_REMAINDER_RELEASE
)

// captureRequest takes amount from a hold of account and pays it to another account.
func (f *fixture) captureRequest(account, hold, amount string, remainder ledgerv1.Remainder, to string) *ledgerv1.CaptureHoldRequest {
	return &ledgerv1.CaptureHoldRequest{
		Meta: f.meta(), AccountId: account, HoldId: hold, Amount: amount, Remainder: remainder, TypeCode: "TRANSFER",
		Postings: []*ledgerv1.PostingInput{f.debit(account, amount), f.credit(to, amount)},
	}
}

func (f *fixture) capture(account, hold, amount string, remainder ledgerv1.Remainder, to string) *ledgerv1.CaptureHoldResponse {
	f.t.Helper()
	return call(f.t, f.c.CaptureHold, f.captureRequest(account, hold, amount, remainder, to))
}

func (f *fixture) adjust(account, hold, amount, floor string) *ledgerv1.AdjustHoldResponse {
	f.t.Helper()
	return call(f.t, f.c.AdjustHold, &ledgerv1.AdjustHoldRequest{Meta: f.meta(), AccountId: account, HoldId: hold, Amount: amount, MinAvailable: floor})
}

func (f *fixture) release(account, hold string) *ledgerv1.ReleaseHoldResponse {
	f.t.Helper()
	return call(f.t, f.c.ReleaseHold, &ledgerv1.ReleaseHoldRequest{Meta: f.meta(), AccountId: account, HoldId: hold})
}

// wantReason asserts the rejection reason of a response; "" is accepted.
func wantReason(t testing.TB, what string, resp interface{ GetRejectionReason() string }, want string) {
	t.Helper()
	if got := resp.GetRejectionReason(); got != want {
		t.Errorf("%s: rejection reason %q, want %q", what, got, want)
	}
}

func TestHoldLifecycle(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(true)
	f.post(f.debit(world, "100"), f.credit(a, "100"))

	// Created holds lower available: an authorisation through pending_debit,
	// the other kinds through reserved.
	rank := int32(2)
	create := &ledgerv1.CreateHoldRequest{
		Meta: f.meta(), AccountId: a, Kind: authorisation, Amount: "60", Rank: &rank, Reason: "card", ExternalRef: "auth-1",
	}
	created := call(t, f.c.CreateHold, create)
	auth := created.Hold.HoldId
	want := &ledgerv1.Hold{HoldId: auth, AccountId: a, Kind: authorisation, Amount: "60", Rank: &rank, Reason: "card", ExternalRef: "auth-1", Open: true}
	if !proto.Equal(created.Hold, want) || created.Balance.PendingDebit != "60" || created.Balance.Available != "40" {
		t.Errorf("CreateHold: %v", created)
	}
	if again := call(t, f.c.CreateHold, create); !proto.Equal(again, created) {
		t.Errorf("replay of CreateHold: %v, want %v", again, created)
	}
	if cmd := call(t, f.c.GetCommand, &ledgerv1.GetCommandRequest{IdempotencyKey: create.Meta.IdempotencyKey}); cmd.HoldId != auth || cmd.CommandType != "CreateHold" {
		t.Errorf("GetCommand: %v", cmd)
	}
	f.wantBalance(a, "100", "60", "0", "40")

	hold := func(kind ledgerv1.HoldKind, amount, floor string) *ledgerv1.CreateHoldResponse {
		return call(t, f.c.CreateHold, &ledgerv1.CreateHoldRequest{Meta: f.meta(), AccountId: a, Kind: kind, Amount: amount, MinAvailable: floor})
	}
	wantReason(t, "hold above available", hold(earmark, "50", ""), "insufficient_funds")
	wantReason(t, "hold below the floor", hold(earmark, "30", "20"), "insufficient_funds")
	reserved := hold(earmark, "20", "20")
	wantReason(t, "hold down to the floor", reserved, "")
	f.wantBalance(a, "100", "60", "20", "20")
	if got := call(t, f.c.ListHolds, &ledgerv1.ListHoldsRequest{AccountId: a}).Holds; len(got) != 2 ||
		!slices.ContainsFunc(got, func(h *ledgerv1.Hold) bool { return proto.Equal(h, want) }) {
		t.Errorf("ListHolds: %v", got)
	}

	// A raise is checked like a new hold; lowering is not.
	wantReason(t, "raise within available", f.adjust(a, auth, "70", ""), "")
	wantReason(t, "raise above available", f.adjust(a, auth, "90", ""), "insufficient_funds")
	wantReason(t, "raise below the floor", f.adjust(a, auth, "75", "6"), "insufficient_funds")
	if resp := f.adjust(a, auth, "50", ""); resp.Hold.Amount != "50" || resp.Balance.Available != "30" {
		t.Errorf("lowered hold: %v", resp)
	}
	wantReason(t, "debit above available", f.post(f.debit(a, "31"), f.credit(world, "31")), "insufficient_funds")

	// Capture lowers the hold and books in one transaction.
	part := f.capture(a, auth, "30", keep, world)
	if part.RejectionReason != "" || part.Hold.Amount != "20" || !part.Hold.Open || len(part.Postings) != 2 ||
		line(part.Postings[0]) != "2 D 30 70" || line(part.Postings[1]) != "2 C 30 -70" {
		t.Errorf("partial capture: %v", part)
	}
	if txn := call(t, f.c.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: part.TransactionId}); txn.HoldId != auth {
		t.Errorf("transaction of the capture names hold %q, want %s", txn.HoldId, auth)
	}
	f.wantBalance(a, "70", "20", "20", "30")
	wantReason(t, "capture above the hold", f.capture(a, auth, "21", keep, world), "capture_exceeds_hold")
	if rest := f.capture(a, auth, "20", release, world); rest.RejectionReason != "" || rest.Hold.Amount != "0" || rest.Hold.Open {
		t.Errorf("capture of the rest: %v", rest)
	}
	f.wantBalance(a, "50", "0", "20", "30")
	wantReason(t, "capture from an ended hold", f.capture(a, auth, "1", keep, world), "hold_not_found")
	wantReason(t, "adjust an ended hold", f.adjust(a, auth, "1", ""), "hold_not_found")
	wantReason(t, "hold named with another account", f.adjust(world, reserved.Hold.HoldId, "1", ""), "hold_not_found")

	// A capture that releases the remainder ends the hold.
	second := f.hold(a, authorisation, "10")
	if resp := f.capture(a, second, "4", release, world); resp.RejectionReason != "" || resp.Hold.Open || resp.Hold.Amount != "0" {
		t.Errorf("capture releasing the remainder: %v", resp)
	}
	f.wantBalance(a, "46", "0", "20", "26")

	if resp := f.release(a, reserved.Hold.HoldId); resp.RejectionReason != "" || resp.Hold.Open || resp.Balance.Available != "46" {
		t.Errorf("ReleaseHold: %v", resp)
	}
	wantReason(t, "release twice", f.release(a, reserved.Hold.HoldId), "hold_not_found")
	wantReason(t, "hold on an unknown account", call(t, f.c.CreateHold, &ledgerv1.CreateHoldRequest{Meta: f.meta(), AccountId: f.entity, Kind: earmark, Amount: "1"}), "account_not_found")
	if got := call(t, f.c.ListHolds, &ledgerv1.ListHoldsRequest{AccountId: a}).Holds; len(got) != 0 {
		t.Errorf("open holds at the end: %v", got)
	}

	f.wantEvents(auth, "created 60", "adjusted 70", "adjusted 50", "captured 20", "captured 0")
	f.wantEvents(second, "created 10", "captured 6", "released 0")
	f.wantEvents(reserved.Hold.HoldId, "created 20", "released 0")
	f.wantPostings(a, "1 C 100 100", "2 D 30 70", "3 D 20 50", "4 D 4 46")
	f.wantPostings(world, "1 D 100 -100", "2 C 30 -70", "3 C 20 -50", "4 C 4 -46")
	f.wantBalance(a, "46", "0", "0", "46")
	f.wantCounts(4, 8)

	// Malformed requests leave nothing.
	for name, code := range map[string]connect.Code{
		"expiry on an earmark": codeOf(f.c.CreateHold, &ledgerv1.CreateHoldRequest{
			Meta: f.meta(), AccountId: a, Kind: earmark, Amount: "1", ExpiresAt: timestamppb.New(f.db.Clock.Now()),
		}),
		"no kind":         codeOf(f.c.CreateHold, &ledgerv1.CreateHoldRequest{Meta: f.meta(), AccountId: a, Amount: "1"}),
		"negative amount": codeOf(f.c.CreateHold, &ledgerv1.CreateHoldRequest{Meta: f.meta(), AccountId: a, Kind: earmark, Amount: "-1"}),
		"negative floor":  codeOf(f.c.AdjustHold, &ledgerv1.AdjustHoldRequest{Meta: f.meta(), AccountId: a, HoldId: auth, Amount: "1", MinAvailable: "-1"}),
		"no remainder":    codeOf(f.c.CaptureHold, f.captureRequest(a, auth, "1", 0, world)),
		"capture of 0":    codeOf(f.c.CaptureHold, f.captureRequest(a, auth, "0", keep, world)),
		"debits on the held account differ from the amount": codeOf(f.c.CaptureHold, &ledgerv1.CaptureHoldRequest{
			Meta: f.meta(), AccountId: a, HoldId: auth, Amount: "5", Remainder: keep, TypeCode: "TRANSFER",
			Postings: []*ledgerv1.PostingInput{f.debit(a, "4"), f.credit(world, "4")},
		}),
	} {
		if code != connect.CodeInvalidArgument {
			t.Errorf("%s: code %v, want invalid_argument", name, code)
		}
	}
	f.wantCounts(4, 8)
}

// block_debits rejects new holds, raises and captures; lowering and release
// stay possible.
func TestHoldsOnABlockedAccount(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(true)
	f.post(f.debit(world, "50"), f.credit(a, "50"))
	h := f.hold(a, earmark, "20")
	f.constrain(a, func(r *ledgerv1.SetAccountConstraintsRequest) { r.BlockDebits = true })

	wantReason(t, "new hold", call(t, f.c.CreateHold, &ledgerv1.CreateHoldRequest{Meta: f.meta(), AccountId: a, Kind: earmark, Amount: "1"}), "debits_blocked")
	wantReason(t, "raise", f.adjust(a, h, "30", ""), "debits_blocked")
	wantReason(t, "capture", f.capture(a, h, "5", keep, world), "debits_blocked")
	wantReason(t, "lower", f.adjust(a, h, "10", ""), "")
	wantReason(t, "release", f.release(a, h), "")

	f.wantEvents(h, "created 20", "adjusted 10", "released 0")
	f.wantPostings(a, "1 C 50 50")
	f.wantPostings(world, "1 D 50 -50")
	f.wantBalance(a, "50", "0", "0", "50")
	f.wantCounts(1, 2)
}

func TestHoldExpiry(t *testing.T) {
	e := newEnv(t)
	f, g := e.seed(t), e.seed(t)
	expiring := func(f *fixture, account, amount string, in time.Duration) string {
		req := &ledgerv1.CreateHoldRequest{Meta: f.meta(), AccountId: account, Kind: authorisation, Amount: amount}
		if in > 0 {
			req.ExpiresAt = timestamppb.New(e.db.Clock.Now().Add(in))
		}
		return call(t, f.c.CreateHold, req).Hold.HoldId
	}
	a, b := f.account(false), g.account(false)
	soon, later, never := expiring(f, a, "10", time.Minute), expiring(f, a, "20", 10*time.Minute), expiring(f, a, "5", 0)
	kept := f.hold(a, earmark, "7")
	other := expiring(g, b, "3", time.Minute)
	f.wantBalance(a, "0", "35", "7", "-42")

	pass := func(want int) {
		t.Helper()
		if n, err := holds.ExpireDue(ctx, e.router, e.db.Clock); err != nil || n != want {
			t.Fatalf("expiry pass ended %d holds (%v), want %d", n, err, want)
		}
	}
	pass(0)
	e.db.Clock.Advance(time.Minute) // a hold expires at its expiry time, not after it
	pass(2)                         // one in each tenant
	pass(0)
	f.wantEvents(soon, "created 10", "expired 0")
	g.wantEvents(other, "created 3", "expired 0")
	f.wantBalance(a, "0", "25", "7", "-32")
	g.wantBalance(b, "0", "0", "0", "0")
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		ev := query[store.HoldEvent](t, tx, "SELECT * FROM hold_events WHERE hold_id = $1 AND event = 'expired'", soon)
		if len(ev) != 1 || ev[0].Actor != holds.ExpiryActor || !ev[0].OccurredAt.Time.Equal(e.db.Clock.Now()) || ev[0].ExpiresAt.Time.After(e.db.Clock.Now()) {
			t.Errorf("expired event: %+v", ev)
		}
	})
	wantReason(t, "release an expired hold", f.release(a, soon), "hold_not_found")

	// The worker's loop does the same until it is stopped.
	e.db.Clock.Advance(9 * time.Minute)
	loop, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		holds.RunExpiry(loop, e.router, e.db.Clock, 5*time.Millisecond)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for len(call(t, f.c.ListHolds, &ledgerv1.ListHoldsRequest{AccountId: a}).Holds) != 2 {
		if time.Now().After(deadline) {
			t.Fatal("the worker did not expire the hold")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	<-done
	f.wantEvents(later, "created 20", "expired 0")
	f.wantEvents(never, "created 5")
	f.wantEvents(kept, "created 7")
	f.wantBalance(a, "0", "5", "7", "-12")
	f.wantCounts(0, 0)
	g.wantCounts(0, 0)
}

func TestConstraintsAndClose(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(true)
	stored := func(account string) store.Account {
		var out store.Account
		f.inTx(t, f.tenantID, func(tx pgx.Tx) {
			out = query[store.Account](t, tx, "SELECT * FROM accounts WHERE account_id = $1", account)[0]
		})
		return out
	}

	h := f.hold(a, seizure, "0")
	resp := f.constrain(a, func(r *ledgerv1.SetAccountConstraintsRequest) {
		r.BlockCredits, r.CreditLimit, r.SweepHoldId = true, "50", h
		r.TypeCodeAllowlist = &ledgerv1.TypeCodeAllowlist{TypeCodes: []string{"FEE", "TAX"}}
	})
	if resp.Balance.CreditLimit != "50" || resp.Balance.Available != "50" {
		t.Errorf("SetAccountConstraints: %v", resp)
	}
	if got := stored(a); got.BlockDebits || !got.BlockCredits || !slices.Equal(got.TypeCodeAllowlist, []string{"FEE", "TAX"}) ||
		got.SweepHoldID == nil || got.SweepHoldID.String() != h {
		t.Errorf("stored constraints: %+v", got)
	}
	// The command replaces all constraints: an empty one lifts them.
	f.constrain(a, func(r *ledgerv1.SetAccountConstraintsRequest) { r.BlockDebits = true })
	if got := stored(a); !got.BlockDebits || got.BlockCredits || got.TypeCodeAllowlist != nil || got.SweepHoldID != nil {
		t.Errorf("stored constraints after replacing them: %+v", got)
	}
	f.wantBalance(a, "0", "0", "0", "0")

	constrain := func(account string, change func(*ledgerv1.SetAccountConstraintsRequest)) *ledgerv1.SetAccountConstraintsResponse {
		req := &ledgerv1.SetAccountConstraintsRequest{Meta: f.meta(), AccountId: account}
		change(req)
		return call(t, f.c.SetAccountConstraints, req)
	}
	nothing := func(*ledgerv1.SetAccountConstraintsRequest) {}
	wantReason(t, "sweep hold of another account", constrain(world, func(r *ledgerv1.SetAccountConstraintsRequest) { r.SweepHoldId = h }), "hold_not_found")
	wantReason(t, "unknown account", constrain(f.entity, nothing), "account_not_found")
	for name, change := range map[string]func(*ledgerv1.SetAccountConstraintsRequest){
		"negative limit": func(r *ledgerv1.SetAccountConstraintsRequest) { r.CreditLimit = "-1" },
		"empty type code": func(r *ledgerv1.SetAccountConstraintsRequest) {
			r.TypeCodeAllowlist = &ledgerv1.TypeCodeAllowlist{TypeCodes: []string{""}}
		},
		"sweep hold not an id": func(r *ledgerv1.SetAccountConstraintsRequest) { r.SweepHoldId = "x" },
	} {
		req := &ledgerv1.SetAccountConstraintsRequest{Meta: f.meta(), AccountId: a}
		change(req)
		if code := codeOf(f.c.SetAccountConstraints, req); code != connect.CodeInvalidArgument {
			t.Errorf("%s: code %v, want invalid_argument", name, code)
		}
	}

	// Close needs zero in all balances and no open hold, not even an empty one.
	closeAccount := func(account string) *ledgerv1.CloseAccountResponse {
		return call(t, f.c.CloseAccount, &ledgerv1.CloseAccountRequest{Meta: f.meta(), AccountId: account})
	}
	f.constrain(a, nothing)
	wantReason(t, "close with an empty hold", closeAccount(a), "holds_open")
	wantReason(t, "raise the hold", f.adjust(a, h, "0", ""), "")
	f.post(f.debit(world, "10"), f.credit(a, "10"))
	wantReason(t, "close with a balance", closeAccount(a), "balance_not_zero")
	f.post(f.debit(a, "10"), f.credit(world, "10"))
	held := f.hold(a, authorisation, "0")
	wantReason(t, "release", f.release(a, h), "")
	wantReason(t, "release", f.release(a, held), "")
	wantReason(t, "close an unknown account", closeAccount(f.entity), "account_not_found")
	closing := &ledgerv1.CloseAccountRequest{Meta: f.meta(), AccountId: a}
	closed := call(t, f.c.CloseAccount, closing)
	wantReason(t, "close", closed, "")
	if again := call(t, f.c.CloseAccount, closing); !proto.Equal(again, closed) {
		t.Errorf("replay of CloseAccount: %v, want %v", again, closed)
	}

	// A closed account is read-only and stays closed.
	wantReason(t, "close twice", closeAccount(a), "account_closed")
	wantReason(t, "constrain a closed account", constrain(a, nothing), "account_closed")
	wantReason(t, "hold on a closed account", call(t, f.c.CreateHold, &ledgerv1.CreateHoldRequest{Meta: f.meta(), AccountId: a, Kind: earmark, Amount: "0"}), "account_closed")
	wantReason(t, "post to a closed account", f.post(f.debit(world, "1"), f.credit(a, "1")), "account_closed")
	if got := stored(a); got.Status != "closed" {
		t.Errorf("stored status: %s", got.Status)
	}
	f.wantBalance(a, "0", "0", "0", "0")
	f.wantPostings(a, "1 C 10 10", "2 D 10 0")
	f.wantPostings(world, "1 D 10 -10", "2 C 10 0")
	f.wantCounts(2, 4)
}

func TestReversal(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a, b := f.account(false), f.account(true), f.account(true)
	reverse := func(transaction string, overdraw ledgerv1.Overdraw) *ledgerv1.ReverseTransactionResponse {
		return call(t, f.c.ReverseTransaction, &ledgerv1.ReverseTransactionRequest{Meta: f.meta(), TransactionId: transaction, Overdraw: overdraw})
	}
	const reject, force = ledgerv1.Overdraw_OVERDRAW_REJECT, ledgerv1.Overdraw_OVERDRAW_FORCE

	funding := f.post(f.debit(world, "100"), f.credit(a, "100"))
	dated := f.debit(a, "30")
	dated.ValueDate = "2026-01-20"
	transfer := call(t, f.c.PostTransaction, &ledgerv1.PostTransactionRequest{
		Meta: f.meta(), TypeCode: "FEE", Postings: []*ledgerv1.PostingInput{dated, f.credit(b, "30")},
	})

	// Mirrored postings with the original's value dates and type code.
	undone := reverse(transfer.TransactionId, reject)
	if undone.RejectionReason != "" || len(undone.Postings) != 2 || len(undone.Balances) != 2 {
		t.Fatalf("reversal: %v", undone)
	}
	for _, p := range undone.Postings {
		wantLine, wantValueDate := "3 C 30 100", "2026-01-20"
		if p.AccountId == b {
			wantLine, wantValueDate = "2 D 30 0", businessDate
		}
		if line(p) != wantLine || p.ValueDate != wantValueDate || p.BusinessDate != businessDate || p.TransactionId != undone.TransactionId {
			t.Errorf("posting of the reversal: %v", p)
		}
	}
	if txn := call(t, f.c.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: undone.TransactionId}); txn.ReversesTransactionId != transfer.TransactionId || txn.TypeCode != "FEE" {
		t.Errorf("transaction of the reversal: %v", txn)
	}
	wantReason(t, "second reversal", reverse(transfer.TransactionId, force), "already_reversed")
	wantReason(t, "unknown transaction", reverse(id.New(f.db.Clock).String(), force), "transaction_not_found")
	if code := codeOf(f.c.ReverseTransaction, &ledgerv1.ReverseTransactionRequest{Meta: f.meta(), TransactionId: funding.TransactionId}); code != connect.CodeInvalidArgument {
		t.Errorf("no overdraw policy: code %v, want invalid_argument", code)
	}

	// The money of the funding is spent: its reversal overdraws a.
	f.post(f.debit(a, "100"), f.credit(world, "100"))
	wantReason(t, "reversal that overdraws", reverse(funding.TransactionId, reject), "insufficient_funds")
	wantReason(t, "forced reversal", reverse(funding.TransactionId, force), "")
	f.wantBalance(a, "-100", "0", "0", "-100")

	// P4: concurrent reversals of one original, each under its own key, book one.
	racing := f.post(f.debit(world, "10"), f.credit(b, "10"))
	const clients = 20
	requests := make([]*ledgerv1.ReverseTransactionRequest, clients)
	for i := range requests {
		requests[i] = &ledgerv1.ReverseTransactionRequest{Meta: f.meta(), TransactionId: racing.TransactionId, Overdraw: reject}
	}
	reasons := make([]string, clients)
	var wg sync.WaitGroup
	// The test holds b's balance lock until the racers queue up, so their
	// lookups of an earlier reversal overlap: only the reversal lock, not the
	// balance lock, can then keep them to one. Without the hold the first
	// racer commits before the pool has connected the others.
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, "SELECT 1 FROM balances WHERE account_id = $1 FOR UPDATE", b); err != nil {
			t.Fatalf("lock balance: %v", err)
		}
		for i, req := range requests {
			wg.Go(func() {
				resp, err := f.c.ReverseTransaction(ctx, connect.NewRequest(req))
				if err != nil {
					reasons[i] = err.Error()
					return
				}
				reasons[i] = resp.Msg.RejectionReason
			})
		}
		// The pool has 4 connections and this transaction holds one.
		for deadline := time.Now().Add(5 * time.Second); count(t, tx, "pg_locks WHERE NOT granted") < 3 && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
	})
	wg.Wait()
	tally := map[string]int{}
	for _, reason := range reasons {
		tally[reason]++
	}
	if len(tally) != 2 || tally[""] != 1 || tally["already_reversed"] != clients-1 {
		t.Errorf("outcomes %v, want 1 accepted and %d already_reversed", tally, clients-1)
	}

	f.wantPostings(a, "1 C 100 100", "2 D 30 70", "3 C 30 100", "4 D 100 0", "5 D 100 -100")
	f.wantPostings(b, "1 C 30 30", "2 D 30 0", "3 C 10 10", "4 D 10 0")
	f.wantPostings(world, "1 D 100 -100", "2 C 100 0", "3 C 100 100", "4 D 10 90", "5 C 10 100")
	f.wantCounts(7, 14)
}

// The sweep hold opened and released with the constraints: what a freeze is
// built from.
func TestConstraintsOpenTheSweepHold(t *testing.T) {
	f := newEnv(t).seed(t)
	world, s := f.account(false), f.account(true)
	f.post(f.debit(world, "100"), f.credit(s, "100"))
	f.limit(s, "50")
	f.hold(s, ledgerv1.HoldKind_HOLD_KIND_AUTHORISATION, "30")
	block := func(r *ledgerv1.SetAccountConstraintsRequest) { r.BlockDebits, r.CreditLimit = true, "50" }
	f.constrain(s, block) // blocked before: the constraint's own hold is opened all the same

	resp := f.constrain(s, func(r *ledgerv1.SetAccountConstraintsRequest) {
		block(r)
		r.OpenSweepHold = &ledgerv1.NewSweepHold{Kind: earmark, Reason: "freeze", ExternalRef: "order 7"}
	})
	h := resp.SweepHold
	// The free money of the account's own: 100 booked less 30 held, not the limit.
	if h.GetAmount() != "70" || h.GetKind() != earmark || h.GetReason() != "freeze" || h.GetExternalRef() != "order 7" || h.GetExpiresAt() != nil || !h.GetOpen() {
		t.Fatalf("sweep hold: %v", h)
	}
	if resp.Balance.Reserved != "70" || resp.Balance.Available != "50" {
		t.Errorf("balance in the response: %v", resp.Balance)
	}
	// A credit goes into the hold in its own transaction.
	f.post(f.debit(world, "5"), f.credit(s, "5"))
	f.wantBalance(s, "105", "30", "75", "50")

	// Released with the constraints that lift the block; no hold: nothing to release.
	lift := func(r *ledgerv1.SetAccountConstraintsRequest) { r.ReleaseSweepHold = true }
	if got := f.constrain(s, lift); got.SweepHold != nil {
		t.Errorf("a release answered with a hold: %v", got.SweepHold)
	}
	f.constrain(s, lift)
	f.post(f.debit(world, "1"), f.credit(s, "1"))
	f.wantBalance(s, "106", "30", "0", "76")
	f.wantEvents(h.HoldId, "created 70", "adjusted 75", "released 0")

	// An overdrawn account has no money of its own: the hold is opened with 0.
	o := f.account(true)
	f.limit(o, "50")
	f.post(f.debit(o, "20"), f.credit(world, "20"))
	if got := f.constrain(o, func(r *ledgerv1.SetAccountConstraintsRequest) {
		r.OpenSweepHold = &ledgerv1.NewSweepHold{Kind: seizure}
	}).SweepHold; got.GetAmount() != "0" {
		t.Errorf("sweep hold of an overdrawn account: %v", got)
	}

	for name, change := range map[string]func(*ledgerv1.SetAccountConstraintsRequest){
		"an authorisation": func(r *ledgerv1.SetAccountConstraintsRequest) {
			r.OpenSweepHold = &ledgerv1.NewSweepHold{Kind: ledgerv1.HoldKind_HOLD_KIND_AUTHORISATION}
		},
		"an incoming hold": func(r *ledgerv1.SetAccountConstraintsRequest) {
			r.OpenSweepHold = &ledgerv1.NewSweepHold{Kind: ledgerv1.HoldKind_HOLD_KIND_INCOMING}
		},
		"opened and released": func(r *ledgerv1.SetAccountConstraintsRequest) {
			r.OpenSweepHold, r.ReleaseSweepHold = &ledgerv1.NewSweepHold{Kind: earmark}, true
		},
		"opened and named": func(r *ledgerv1.SetAccountConstraintsRequest) {
			r.OpenSweepHold, r.SweepHoldId = &ledgerv1.NewSweepHold{Kind: earmark}, h.HoldId
		},
	} {
		req := &ledgerv1.SetAccountConstraintsRequest{Meta: f.meta(), AccountId: s}
		change(req)
		if code := codeOf(f.c.SetAccountConstraints, req); code != connect.CodeInvalidArgument {
			t.Errorf("%s as the sweep hold: code %v, want invalid_argument", name, code)
		}
	}
}

// P7.
func TestSweep(t *testing.T) {
	f := newEnv(t).seed(t)
	world, s := f.account(false), f.account(true)
	h := f.hold(s, seizure, "0")
	sweep := func(r *ledgerv1.SetAccountConstraintsRequest) { r.SweepHoldId = h }
	f.constrain(s, sweep)

	// A credit is reserved in the transaction that books it.
	credited := f.post(f.debit(world, "100"), f.credit(s, "100"))
	if b := credited.Balances[slices.IndexFunc(credited.Balances, func(b *ledgerv1.Balance) bool { return b.AccountId == s })]; b.Reserved != "100" || b.Available != "0" {
		t.Errorf("balance in the response of the credit: %v", b)
	}
	f.wantBalance(s, "100", "0", "100", "0")
	wantReason(t, "spend a swept credit", f.post(f.debit(s, "1"), f.credit(world, "1")), "insufficient_funds")
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		ev := query[store.HoldEvent](t, tx, "SELECT * FROM hold_events WHERE hold_id = $1 AND event_seq = 2", h)
		if len(ev) != 1 || ev[0].TransactionID == nil || ev[0].TransactionID.String() != credited.TransactionId {
			t.Errorf("event of the sweep: %+v", ev)
		}
	})

	// The caller releases what the customer is entitled to.
	wantReason(t, "lower the hold", f.adjust(s, h, "40", ""), "")
	f.wantBalance(s, "100", "0", "40", "60")
	// Only the net credit of a transaction is swept.
	wantReason(t, "debit and credit in one transaction", f.post(f.debit(s, "10"), f.credit(s, "30"), f.debit(world, "20")), "")
	f.wantBalance(s, "120", "0", "60", "60")
	// A payout from the hold leaves it open, and the flag with it.
	wantReason(t, "payout", f.capture(s, h, "60", keep, world), "")
	f.post(f.debit(world, "5"), f.credit(s, "5"))
	f.wantBalance(s, "65", "0", "5", "60")
	// The flag ends with the hold.
	wantReason(t, "release", f.release(s, h), "")
	f.post(f.debit(world, "7"), f.credit(s, "7"))
	f.wantBalance(s, "72", "0", "0", "72")
	f.wantEvents(h, "created 0", "adjusted 100", "adjusted 40", "adjusted 60", "captured 0", "adjusted 5", "released 0")

	// A credit to an overdrawn swept account is accepted, though it leaves
	// available below zero.
	o := f.account(true)
	f.limit(o, "100")
	f.post(f.debit(o, "80"), f.credit(world, "80"))
	ho := f.hold(o, earmark, "0")
	f.constrain(o, func(r *ledgerv1.SetAccountConstraintsRequest) { r.SweepHoldId = ho })
	f.wantBalance(o, "-80", "0", "0", "-80")
	wantReason(t, "credit to an overdrawn swept account", f.post(f.debit(world, "30"), f.credit(o, "30")), "")
	f.wantBalance(o, "-50", "0", "30", "-80")
	// A net change of 0 is not swept: the hold gets no event.
	wantReason(t, "debit equal to credit on a swept account", f.post(f.debit(o, "5"), f.credit(o, "5")), "")
	f.wantBalance(o, "-50", "0", "30", "-80")
	f.wantEvents(ho, "created 0", "adjusted 30")

	f.wantPostings(s, "1 C 100 100", "2 D 10 90", "3 C 30 120", "4 D 60 60", "5 C 5 65", "6 C 7 72")
	f.wantPostings(o, "1 D 80 -80", "2 C 30 -50", "3 D 5 -55", "4 C 5 -50")
	f.wantPostings(world, "1 D 100 -100", "2 D 20 -120", "3 C 60 -60", "4 D 5 -65", "5 D 7 -72", "6 C 80 8", "7 D 30 -22")
	f.wantCounts(8, 17)
}

// C22: the funds rule is on available, not on booked. An account overdrawn
// by a limit cut still pays out what a hold reserved, and takes a hold of 0.
func TestOverdrawnAccountWithHold(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(true)
	f.limit(a, "100")
	h := f.hold(a, earmark, "50")
	f.post(f.debit(a, "50"), f.credit(world, "50"))
	f.limit(a, "0")
	f.wantBalance(a, "-50", "0", "50", "-100")

	wantReason(t, "capture on an overdrawn account", f.capture(a, h, "50", release, world), "")
	f.wantBalance(a, "-100", "0", "0", "-100")
	f.hold(a, earmark, "0")
	wantReason(t, "hold above 0 on an overdrawn account",
		call(t, f.c.CreateHold, &ledgerv1.CreateHoldRequest{Meta: f.meta(), AccountId: a, Kind: earmark, Amount: "1"}), "insufficient_funds")
	wantReason(t, "debit on an overdrawn account", f.post(f.debit(a, "1"), f.credit(world, "1")), "insufficient_funds")
	f.wantBalance(a, "-100", "0", "0", "-100")
	f.wantCounts(2, 4)
}

// P7: with credits and debits racing on a swept account that starts empty,
// no debit ever finds a credit spendable.
func TestSweepRace(t *testing.T) {
	f := newEnv(t).seed(t)
	world, s := f.account(false), f.account(true)
	h := f.hold(s, seizure, "0")
	f.constrain(s, func(r *ledgerv1.SetAccountConstraintsRequest) { r.SweepHoldId = h })

	const pairs = 20
	var requests []*ledgerv1.PostTransactionRequest
	for range pairs {
		requests = append(requests, f.request(f.debit(world, "5"), f.credit(s, "5")), f.request(f.debit(s, "5"), f.credit(world, "5")))
	}
	reasons := make([]string, len(requests))
	var wg sync.WaitGroup
	for i, req := range requests {
		wg.Go(func() {
			resp, err := f.c.PostTransaction(ctx, connect.NewRequest(req))
			if err != nil {
				reasons[i] = err.Error()
				return
			}
			reasons[i] = resp.Msg.RejectionReason
		})
	}
	wg.Wait()
	for i, reason := range reasons {
		if want := []string{"", "insufficient_funds"}[i%2]; reason != want {
			t.Errorf("request %d: rejection reason %q, want %q", i, reason, want)
		}
	}
	var wantS, wantWorld []string
	for i := 1; i <= pairs; i++ {
		wantS = append(wantS, fmt.Sprintf("%d C 5 %d", i, 5*i))
		wantWorld = append(wantWorld, fmt.Sprintf("%d D 5 %d", i, -5*i))
	}
	f.wantPostings(s, wantS...)
	f.wantPostings(world, wantWorld...)
	f.wantBalance(s, "100", "0", "100", "0")
	f.wantCounts(pairs, 2*pairs)
}

// P5, invariant 4: while clients post, hold, adjust, capture and release on
// two checked accounts at once, no reader ever sees one with negative
// available, and the ledger ends with exactly the postings the accepted
// responses returned.
func TestConcurrentClientsKeepAvailable(t *testing.T) {
	f := newEnv(t).seed(t)
	world := f.account(false)
	checked := []string{f.account(true), f.account(true)}
	booked := map[string][]string{} // account to the lines of its postings
	var mu sync.Mutex
	record := func(postings []*ledgerv1.Posting) {
		mu.Lock()
		defer mu.Unlock()
		for _, p := range postings {
			booked[p.AccountId] = append(booked[p.AccountId], line(p))
		}
	}
	for _, account := range checked {
		record(f.post(f.debit(world, "50"), f.credit(account, "50")).Postings)
	}

	stop := make(chan struct{})
	var readers, clients sync.WaitGroup
	readers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			resp, err := f.c.GetBalances(ctx, connect.NewRequest(&ledgerv1.GetBalancesRequest{AccountIds: checked}))
			if err != nil {
				t.Errorf("GetBalances: %v", err)
				return
			}
			for _, b := range resp.Msg.Balances {
				if b.Available[0] == '-' || b.PendingDebit[0] == '-' || b.Reserved[0] == '-' {
					t.Errorf("a reader saw %v", b)
					return
				}
			}
		}
	})

	const workers, steps = 8, 30
	accepted := make([]int, workers)
	for w := range workers {
		clients.Go(func() {
			rnd := rand.New(rand.NewPCG(uint64(w), 1))
			meta := func(i int, what string) *ledgerv1.CommandMeta {
				return &ledgerv1.CommandMeta{IdempotencyKey: fmt.Sprintf("w%d-%d-%s", w, i, what), Actor: "test", IssuedAt: timestamppb.New(f.db.Clock.Now())}
			}
			hold := "" // the worker's own open hold, on account
			for i := range steps {
				account, other := checked[rnd.IntN(2)], world
				if rnd.IntN(2) == 0 {
					other = checked[rnd.IntN(2)]
				}
				amount := fmt.Sprint(1 + rnd.IntN(30))
				var reason string
				var err error
				switch op := rnd.IntN(5); {
				case hold == "" && op < 3:
					var resp *connect.Response[ledgerv1.CreateHoldResponse]
					resp, err = f.c.CreateHold(ctx, connect.NewRequest(&ledgerv1.CreateHoldRequest{
						Meta: meta(i, "hold"), AccountId: account, Kind: []ledgerv1.HoldKind{authorisation, earmark}[rnd.IntN(2)], Amount: amount,
					}))
					if err == nil {
						if reason = resp.Msg.RejectionReason; reason == "" {
							hold = resp.Msg.Hold.HoldId + "@" + account
						}
					}
				case hold != "" && op < 3:
					holdID, held := hold[:36], hold[37:]
					switch op {
					case 0:
						var resp *connect.Response[ledgerv1.AdjustHoldResponse]
						resp, err = f.c.AdjustHold(ctx, connect.NewRequest(&ledgerv1.AdjustHoldRequest{Meta: meta(i, "adjust"), AccountId: held, HoldId: holdID, Amount: amount}))
						if err == nil {
							reason = resp.Msg.RejectionReason
						}
					case 1:
						var resp *connect.Response[ledgerv1.CaptureHoldResponse]
						req := f.captureRequest(held, holdID, amount, []ledgerv1.Remainder{keep, release}[rnd.IntN(2)], world)
						req.Meta = meta(i, "capture")
						resp, err = f.c.CaptureHold(ctx, connect.NewRequest(req))
						if err == nil {
							if reason = resp.Msg.RejectionReason; reason == "" {
								record(resp.Msg.Postings)
								if !resp.Msg.Hold.Open {
									hold = ""
								}
							}
						}
					default:
						var resp *connect.Response[ledgerv1.ReleaseHoldResponse]
						resp, err = f.c.ReleaseHold(ctx, connect.NewRequest(&ledgerv1.ReleaseHoldRequest{Meta: meta(i, "release"), AccountId: held, HoldId: holdID}))
						if err == nil {
							reason, hold = resp.Msg.RejectionReason, ""
						}
					}
				default:
					var resp *connect.Response[ledgerv1.PostTransactionResponse]
					resp, err = f.c.PostTransaction(ctx, connect.NewRequest(&ledgerv1.PostTransactionRequest{
						Meta: meta(i, "post"), TypeCode: "TRANSFER", Postings: []*ledgerv1.PostingInput{f.debit(account, amount), f.credit(other, amount)},
					}))
					if err == nil {
						reason = resp.Msg.RejectionReason
						record(resp.Msg.Postings)
					}
				}
				switch {
				case err != nil:
					t.Errorf("worker %d, step %d: %v", w, i, err)
					return
				case reason == "":
					accepted[w]++
				case reason != "insufficient_funds" && reason != "capture_exceeds_hold":
					t.Errorf("worker %d, step %d: rejected with %s", w, i, reason)
				}
			}
		})
	}
	clients.Wait()
	close(stop)
	readers.Wait()

	total := 0
	for _, n := range accepted {
		total += n
	}
	// Measured over 30 runs: 48 to 100 of 240. A quarter failed one run in ten.
	if total < workers*steps/8 {
		t.Errorf("only %d of %d commands were accepted: the race proves little", total, workers*steps)
	}
	// The full posting set: per account, the lines the responses returned, by seq.
	transactions, postings := 0, 0
	for account, lines := range booked {
		slices.SortFunc(lines, func(a, b string) int {
			var x, y int
			_, _ = fmt.Sscan(a, &x)
			_, _ = fmt.Sscan(b, &y)
			return x - y
		})
		f.wantPostings(account, lines...)
		postings += len(lines)
	}
	f.inTx(t, f.tenantID, func(tx pgx.Tx) { transactions = count(t, tx, "transactions") })
	f.wantCounts(transactions, postings)
	if postings != 2*transactions {
		t.Errorf("%d postings in %d transactions of two postings each", postings, transactions)
	}
}

// P5: a limit cut or a block racing a debit never lets the debit through
// against the old value. Each command answers with the balance it saw under
// the account's lock, which tells who came first: if the constraint saw the
// balance untouched, the debit came second and must be rejected.
func TestConstraintRacesDebit(t *testing.T) {
	f := newEnv(t).seed(t)
	world := f.account(false)
	const rounds = 40
	type round struct {
		account    string
		before     string // booked before the race
		constraint *ledgerv1.SetAccountConstraintsRequest
		debit      *ledgerv1.PostTransactionRequest
		rejection  string // of a debit that comes second
	}
	var races []round
	var wantWorld []string
	worldBooked := 0
	for i := range rounds {
		r := round{account: f.account(true)}
		if i%2 == 0 { // spend the limit while it is cut
			f.limit(r.account, "100")
			r.before, r.rejection = "0", "insufficient_funds"
			r.constraint = &ledgerv1.SetAccountConstraintsRequest{Meta: f.meta(), AccountId: r.account, CreditLimit: "0"}
		} else { // spend the balance while debits are blocked
			f.post(f.debit(world, "100"), f.credit(r.account, "100"))
			worldBooked -= 100
			wantWorld = append(wantWorld, fmt.Sprintf("%d D 100 %d", len(wantWorld)+1, worldBooked))
			r.before, r.rejection = "100", "debits_blocked"
			r.constraint = &ledgerv1.SetAccountConstraintsRequest{Meta: f.meta(), AccountId: r.account, BlockDebits: true}
		}
		r.debit = f.request(f.debit(r.account, "100"), f.credit(world, "100"))
		races = append(races, r)
	}

	debitFirst := 0
	for i, r := range races {
		var constraint *connect.Response[ledgerv1.SetAccountConstraintsResponse]
		var debit *connect.Response[ledgerv1.PostTransactionResponse]
		var errConstraint, errDebit error
		var wg sync.WaitGroup
		// The constraint is the shorter command and would always win. It
		// starts a little late, by a varying delay, so both orders happen.
		wg.Go(func() {
			time.Sleep(time.Duration(i%8) * 100 * time.Microsecond)
			constraint, errConstraint = f.c.SetAccountConstraints(ctx, connect.NewRequest(r.constraint))
		})
		wg.Go(func() { debit, errDebit = f.c.PostTransaction(ctx, connect.NewRequest(r.debit)) })
		wg.Wait()
		if errConstraint != nil || errDebit != nil || constraint.Msg.RejectionReason != "" {
			t.Fatalf("round %d: %v, %v, %v", i, errConstraint, errDebit, constraint)
		}
		want := r.rejection
		wantPostings := []string{"1 C 100 100"}
		if i%2 == 0 {
			wantPostings = nil
		}
		if constraint.Msg.Balance.Booked != r.before { // the debit was first
			want = ""
			debitFirst++
			worldBooked += 100
			wantWorld = append(wantWorld, fmt.Sprintf("%d C 100 %d", len(wantWorld)+1, worldBooked))
			wantPostings = append(wantPostings, fmt.Sprintf("%d D 100 %d", len(wantPostings)+1, map[bool]int{true: -100, false: 0}[i%2 == 0]))
		}
		if got := debit.Msg.RejectionReason; got != want {
			t.Errorf("round %d: the constraint saw booked %s, the debit was answered %q, want %q",
				i, constraint.Msg.Balance.Booked, got, want)
		}
		f.wantPostings(r.account, wantPostings...)
	}
	t.Logf("the debit came first in %d of %d rounds", debitFirst, rounds)
	f.wantPostings(world, wantWorld...)
	f.wantCounts(rounds/2+debitFirst, rounds+2*debitFirst)
}

// An incoming hold is money detected and not booked (ch. 2): it reserves
// nothing, is never spendable, and its capture is the credit.
func TestIncomingHold(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(true)
	const incoming = ledgerv1.HoldKind_HOLD_KIND_INCOMING
	create := func(amount string) *ledgerv1.CreateHoldResponse {
		t.Helper()
		return call(t, f.c.CreateHold, &ledgerv1.CreateHoldRequest{Meta: f.meta(), AccountId: a, Kind: incoming, Amount: amount})
	}
	// Accepted on an empty checked account: no funds rule.
	created := create("80")
	if created.RejectionReason != "" || created.Balance.PendingCredit != "80" || created.Balance.Available != "0" {
		t.Fatalf("create: %v", created)
	}
	h := created.Hold.HoldId
	wantReason(t, "spending what is only detected", f.post(f.debit(a, "1"), f.credit(world, "1")), "insufficient_funds")
	if code := codeOf(f.c.CreateHold, &ledgerv1.CreateHoldRequest{
		Meta: f.meta(), AccountId: a, Kind: incoming, Amount: "1", ExpiresAt: timestamppb.New(f.db.Clock.Now().Add(time.Hour)),
	}); code != connect.CodeInvalidArgument {
		t.Errorf("an incoming hold with an expiry: %v", code)
	}
	// The capture credits the held account; one that debits it is malformed.
	if code := codeOf(f.c.CaptureHold, f.captureRequest(a, h, "50", ledgerv1.Remainder_REMAINDER_KEEP, world)); code != connect.CodeInvalidArgument {
		t.Errorf("a capture that debits the account of an incoming hold: %v", code)
	}
	credit := func(amount string) *ledgerv1.CaptureHoldRequest {
		return &ledgerv1.CaptureHoldRequest{
			Meta: f.meta(), AccountId: a, HoldId: h, Amount: amount, Remainder: ledgerv1.Remainder_REMAINDER_KEEP, TypeCode: "TRANSFER",
			Postings: []*ledgerv1.PostingInput{f.credit(a, amount), f.debit(world, amount)},
		}
	}
	captured := call(t, f.c.CaptureHold, credit("50"))
	if captured.RejectionReason != "" || !captured.Hold.Open || captured.Hold.Amount != "30" {
		t.Fatalf("capture: %v", captured)
	}
	f.wantBalance(a, "50", "0", "0", "50")
	wantReason(t, "capture beyond the hold", call(t, f.c.CaptureHold, credit("31")), "capture_exceeds_hold")
	wantReason(t, "raise", f.adjust(a, h, "40", ""), "")

	// A credit block stops what a debit block stops for the other kinds.
	f.constrain(a, func(r *ledgerv1.SetAccountConstraintsRequest) { r.BlockCredits = true })
	wantReason(t, "create under a credit block", create("1"), "credits_blocked")
	wantReason(t, "raise under a credit block", f.adjust(a, h, "41", ""), "credits_blocked")
	wantReason(t, "lower under a credit block", f.adjust(a, h, "40", ""), "")
	wantReason(t, "capture under a credit block", call(t, f.c.CaptureHold, credit("1")), "credits_blocked")
	f.constrain(a, func(*ledgerv1.SetAccountConstraintsRequest) {})
	// A debit block does not stop it.
	f.constrain(a, func(r *ledgerv1.SetAccountConstraintsRequest) { r.BlockDebits = true })
	other := create("5")
	wantReason(t, "create under a debit block", other, "")
	wantReason(t, "release", f.release(a, other.Hold.HoldId), "")

	wantReason(t, "a sweep into an incoming hold", call(t, f.c.SetAccountConstraints, &ledgerv1.SetAccountConstraintsRequest{
		Meta: f.meta(), AccountId: a, SweepHoldId: h,
	}), "sweep_hold_incoming")
	if b := call(t, f.c.GetBalances, &ledgerv1.GetBalancesRequest{AccountIds: []string{a}}).Balances[0]; b.PendingCredit != "40" || b.Available != "50" {
		t.Errorf("balance with the hold open: %v", b)
	}
	wantReason(t, "release", f.release(a, h), "")
	if b := call(t, f.c.GetBalances, &ledgerv1.GetBalancesRequest{AccountIds: []string{a}}).Balances[0]; b.PendingCredit != "0" {
		t.Errorf("pending credit after the release: %v", b)
	}
	f.wantEvents(h, "created 80", "captured 30", "adjusted 40", "adjusted 40", "released 0")
	f.wantPostings(a, "1 C 50 50")
	f.wantPostings(world, "1 D 50 -50")
}

// Every posting and hold event carries the account's stored balance as it
// left it, so the publication needs no row of the mutable balances table
// (ch. 5). Two events of one transaction each have their own.
func TestRowsCarryBalances(t *testing.T) {
	f := newEnv(t).seed(t)
	world, a := f.account(false), f.account(true)
	f.post(f.debit(world, "100"), f.credit(a, "100"))
	f.limit(a, "7")
	h := f.hold(a, ledgerv1.HoldKind_HOLD_KIND_AUTHORISATION, "50")
	wantReason(t, "capture", f.capture(a, h, "30", ledgerv1.Remainder_REMAINDER_RELEASE, world), "")
	var got []string
	f.inTx(t, f.tenantID, func(tx pgx.Tx) {
		for _, p := range query[store.Posting](t, tx, "SELECT * FROM postings WHERE account_id = '"+a+"' ORDER BY seq") {
			got = append(got, fmt.Sprint("posting ", p.Seq, p.BalanceAfter, p.PendingDebitAfter, p.ReservedAfter, p.PendingCreditAfter, p.CreditLimitAfter))
		}
		for _, e := range query[store.HoldEvent](t, tx, "SELECT * FROM hold_events ORDER BY event_seq") {
			got = append(got, fmt.Sprint(e.Event, " ", e.AccountSeq, e.BookedAfter, e.PendingDebitAfter, e.ReservedAfter, e.PendingCreditAfter, e.CreditLimitAfter))
		}
	})
	// seq, booked, pending debit, reserved, pending credit, limit.
	want := []string{
		"posting 1 100 0 0 0 0",
		"posting 2 70 50 0 0 7", // the capture's debit; its hold events follow
		"created 1 100 50 0 0 7",
		"captured 2 70 20 0 0 7",
		"released 2 70 0 0 0 7",
	}
	if !slices.Equal(got, want) {
		t.Errorf("balances on the rows:\n got %q\nwant %q", got, want)
	}
}
