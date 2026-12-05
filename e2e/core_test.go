package e2e

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/idempotency"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestOpenAndPost(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	if got := call(t, e.c.GetAccount, &corev1.GetAccountRequest{AccountId: account}).Account; got.Status != "active" ||
		got.ProductCode != coreapp.ProductCurrentAccount || got.ProductVersion != 1 {
		t.Errorf("account: %v", got)
	}
	e.wantBooked(account, "0")

	deposit := e.post(coreapp.TypeDeposit, account, "1000")
	first := call(t, e.c.PostTransaction, deposit)
	if first.RejectionReason != "" || first.TransactionId == "" || first.Balance.GetBooked() != "1000" {
		t.Fatalf("deposit: %v", first)
	}
	withdrawal := call(t, e.c.PostTransaction, e.post(coreapp.TypeWithdrawal, account, "300"))
	if withdrawal.RejectionReason != "" || withdrawal.Balance.GetAvailable() != "700" {
		t.Fatalf("withdrawal: %v", withdrawal)
	}

	// What Core booked at the Ledger: the full posting set of the deposit.
	txn := call(t, e.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: first.TransactionId})
	// The actor is the caller: the subject of the maker's token.
	_, maker := signIn(t, devstack.Maker)
	if txn.TypeCode != coreapp.TypeDeposit || txn.Actor != maker || txn.CorrelationId != "corr" ||
		txn.CausationId != deposit.Meta.IdempotencyKey || len(txn.Postings) != 2 {
		t.Fatalf("ledger transaction: %v", txn)
	}
	var debit, credit *ledgerv1.Posting
	for _, p := range txn.Postings {
		if p.Direction == ledgerv1.Direction_DIRECTION_DEBIT {
			debit = p
		} else {
			credit = p
		}
	}
	// The customer is credited; cash clearing, debit-normal, reads negative.
	if debit == nil || credit == nil || debit.Amount != "1000" || credit.Amount != "1000" ||
		credit.BalanceAfter != "1000" || debit.BalanceAfter != "-1000" || debit.AccountId == credit.AccountId {
		t.Errorf("postings of the deposit: %v", txn.Postings)
	}

	entries := e.entries(account)
	if len(entries) != 2 || entries[0].Seq != 2 || entries[0].Direction != corev1.Direction_DIRECTION_DEBIT ||
		entries[0].Amount != "300" || entries[0].BalanceAfter != "700" || entries[1].TransactionId != first.TransactionId ||
		entries[1].Direction != corev1.Direction_DIRECTION_CREDIT || entries[1].BusinessDate != "2026-01-15" {
		t.Errorf("entries: %v", entries)
	}

	// A rejection of the Ledger is the command's stored outcome.
	overdraw := e.post(coreapp.TypeWithdrawal, account, "701")
	for range 2 {
		if resp := call(t, e.c.PostTransaction, overdraw); resp.RejectionReason != "insufficient_funds" || resp.TransactionId != "" {
			t.Errorf("overdraw: %v", resp)
		}
	}
	// A replay returns the first response and books nothing.
	if again := call(t, e.c.PostTransaction, deposit); !proto.Equal(again, first) {
		t.Errorf("replay: %v, first: %v", again, first)
	}
	e.wantBooked(account, "700")
	if n := len(e.entries(account)); n != 2 {
		t.Errorf("%d entries after replays, want 2", n)
	}
	// The same key with another payload or another command is refused.
	other := proto.Clone(deposit).(*corev1.PostTransactionRequest)
	other.Amount = "1001"
	if code := codeOf(e.c.PostTransaction, other); code != connect.CodeAlreadyExists {
		t.Errorf("same key, other amount: %v", code)
	}
	if code := codeOf(e.c.OpenAccount, &corev1.OpenAccountRequest{Meta: deposit.Meta, ProductCode: coreapp.ProductCurrentAccount, EntityCode: coreapp.EntityMain, PartyId: party}); code != connect.CodeAlreadyExists {
		t.Errorf("same key, other command: %v", code)
	}
}

func TestRejectionsAndErrors(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	unknown := id.New(clock.System{}).String()

	for want, req := range map[string]*corev1.PostTransactionRequest{
		"account_not_found": e.post(coreapp.TypeDeposit, unknown, "1"),
		"type_code_unknown": e.post("NOPE", account, "1"),
	} {
		// Twice: a rejection made before any Ledger call is stored as well.
		for range 2 {
			if resp := call(t, e.c.PostTransaction, req); resp.RejectionReason != want {
				t.Errorf("want %s, got %v", want, resp)
			}
		}
	}
	if resp := call(t, e.c.OpenAccount, &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: "nope", EntityCode: coreapp.EntityMain, PartyId: party}); resp.RejectionReason != "product_not_found" {
		t.Errorf("unknown product: %v", resp)
	}

	for name, req := range map[string]*corev1.PostTransactionRequest{
		"amount 0":        e.post(coreapp.TypeDeposit, account, "0"),
		"negative amount": e.post(coreapp.TypeDeposit, account, "-1"),
		"decimal amount":  e.post(coreapp.TypeDeposit, account, "1.00"),
		"no type code":    e.post("", account, "1"),
		"bad account id":  e.post(coreapp.TypeDeposit, "x", "1"),
		"no key":          {Meta: &corev1.CommandMeta{IssuedAt: timestamppb.New(e.clock.Now())}, TypeCode: coreapp.TypeDeposit, AccountId: account, Amount: "1"},
		"no issue time":   {Meta: &corev1.CommandMeta{IdempotencyKey: "no-issue-time"}, TypeCode: coreapp.TypeDeposit, AccountId: account, Amount: "1"},
		"bad value date":  {Meta: e.meta(), TypeCode: coreapp.TypeDeposit, AccountId: account, Amount: "1", ValueDate: "15.01.2026"},
	} {
		if code := codeOf(e.c.PostTransaction, req); code != connect.CodeInvalidArgument {
			t.Errorf("%s: %v", name, code)
		}
	}
	if code := codeOf(e.c.GetAccount, &corev1.GetAccountRequest{AccountId: unknown}); code != connect.CodeNotFound {
		t.Errorf("unknown account: %v", code)
	}
	e.wantBooked(account, "0")

	// The tenant is the caller's: staff of another tenant see nothing of
	// this one, and their command finds no such account.
	e.setRole(devstack.Checker, e.newTenant(), "maker")
	other := e.as(devstack.Checker)
	if code := codeOf(other.GetAccount, &corev1.GetAccountRequest{AccountId: account}); code != connect.CodeNotFound {
		t.Errorf("another tenant reading the account: %v", code)
	}
	if resp := call(t, other.PostTransaction, e.post(coreapp.TypeDeposit, account, "1")); resp.RejectionReason != "account_not_found" {
		t.Errorf("another tenant posting to the account: %v", resp)
	}
	e.wantBooked(account, "0")
}

// Core stops between intent and outcome. Whether or not the Ledger got the
// request, the recovery job or a replay ends in one booking under one key.
func TestCrashBetweenIntentAndOutcome(t *testing.T) {
	for _, fault := range []string{loseRequest, loseResponse} {
		for _, by := range []string{"recovery", "replay"} {
			t.Run(fault+", completed by "+by, func(t *testing.T) {
				e := newEnv(t)

				// Opening an account: the approval is what calls the Ledger.
				open := &corev1.ApproveRequest{Meta: e.meta(), ApprovalId: e.requestOpen(e.known(party))}
				e.link.fault.Store(fault)
				if code := codeOf(e.checker.Approve, open); code != connect.CodeUnavailable {
					t.Fatalf("open with the fault: %v", code)
				}
				e.link.fault.Store("")
				if by == "recovery" {
					e.recover(1)
				}
				account := call(t, e.checker.Approve, open).AccountId
				e.recover(0)
				e.verify(party)
				e.wantBooked(account, "0")

				// Posting.
				deposit := e.post(coreapp.TypeDeposit, account, "1000")
				e.link.fault.Store(fault)
				if code := codeOf(e.c.PostTransaction, deposit); code != connect.CodeUnavailable {
					t.Fatalf("deposit with the fault: %v", code)
				}
				e.link.fault.Store("")
				// The Ledger decided; Core has not converged yet.
				if fault == loseResponse {
					e.wantBooked(account, "1000")
				} else {
					e.wantBooked(account, "0")
				}
				if by == "recovery" {
					e.recover(1)
				}
				first := call(t, e.c.PostTransaction, deposit)
				if first.RejectionReason != "" || first.Balance.GetBooked() != "1000" {
					t.Errorf("deposit after the fault: %v", first)
				}
				if again := call(t, e.c.PostTransaction, deposit); !proto.Equal(again, first) {
					t.Errorf("replay: %v, first: %v", again, first)
				}
				e.recover(0)
				e.wantBooked(account, "1000")
				entries := e.entries(account)
				if len(entries) != 1 || entries[0].TransactionId != first.TransactionId {
					t.Errorf("entries: %v", entries)
				}
			})
		}
	}
}

// Many clients send one command at once: the Ledger books it once, and every
// client gets the same response, whoever completed the intent.
func TestConcurrentSameKey(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	deposit := e.post(coreapp.TypeDeposit, account, "1000")
	const clients = 20
	responses := make(chan *corev1.PostTransactionResponse, clients)
	for range clients {
		go func() {
			resp, err := e.c.PostTransaction(ctx, connect.NewRequest(proto.Clone(deposit).(*corev1.PostTransactionRequest)))
			if err != nil {
				t.Errorf("concurrent deposit: %v", err)
				responses <- nil
				return
			}
			responses <- resp.Msg
		}()
	}
	first := <-responses
	for range clients - 1 {
		if resp := <-responses; !proto.Equal(resp, first) {
			t.Errorf("responses differ: %v, %v", resp, first)
		}
	}
	e.recover(0)
	e.wantBooked(account, "1000")
	if n := len(e.entries(account)); n != 1 {
		t.Errorf("%d entries, want 1", n)
	}
}

// A command is taken only inside the idempotency window, and its key
// answers for as long as it is kept (ch. 10).
func TestIdempotencyWindow(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	window := idempotency.Default
	at := func(d time.Duration) *corev1.PostTransactionRequest {
		req := e.post(coreapp.TypeDeposit, account, "10")
		req.Meta.IssuedAt = timestamppb.New(e.clock.Now().Add(d))
		return req
	}
	for name, d := range map[string]time.Duration{
		"longer ago than the window": -window.Window - time.Second, "further ahead than the skew": window.Skew + time.Second,
	} {
		if code := codeOf(e.c.PostTransaction, at(d)); code != connect.CodeOutOfRange {
			t.Errorf("issued %s: %v, want out_of_range", name, code)
		}
	}
	e.wantBooked(account, "0")

	// Issued at the edge of the window: taken, and replayed from the store.
	deposit := at(-window.Window)
	first := call(t, e.c.PostTransaction, deposit)
	if again := call(t, e.c.PostTransaction, deposit); first.TransactionId == "" || again.TransactionId != first.TransactionId {
		t.Fatalf("replay: %v, first %v", again, first)
	}
	// Later, the same request is too old; stamped anew it still finds its
	// key, which is kept for the margin too.
	e.clock.Advance(window.Window)
	if code := codeOf(e.c.PostTransaction, deposit); code != connect.CodeOutOfRange {
		t.Errorf("replay past the window: %v, want out_of_range", code)
	}
	deposit.Meta.IssuedAt = timestamppb.New(e.clock.Now())
	if again := call(t, e.c.PostTransaction, deposit); again.TransactionId != first.TransactionId {
		t.Errorf("replay stamped anew inside the margin: %v, want the stored %v", again, first)
	}
	e.wantBooked(account, "10")

	// Past window and margin the key is gone, with or without its
	// partition: the same key is a new command. The log keeps both.
	e.clock.Advance(window.Margin + time.Second)
	deposit.Meta.IssuedAt = timestamppb.New(e.clock.Now())
	if second := call(t, e.c.PostTransaction, deposit); second.TransactionId == "" || second.TransactionId == first.TransactionId {
		t.Errorf("the key after window and margin: %v, want a new transaction", second)
	}
	e.wantBooked(account, "20")
	type n struct{ N int }
	if got := query[n](e, "SELECT count(*) FROM command_log WHERE idempotency_key = '"+deposit.Meta.IdempotencyKey+"'")[0].N; got != 2 {
		t.Errorf("%d log rows of the key, want 2", got)
	}
}
