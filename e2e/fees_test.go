package e2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	coreapp "github.com/raphi011/cbs/core/app"
)

// pass runs the scheduler's work until a pass finds nothing to do: every day
// up to the clock's is closed, and every fee that is owed has had its steps.
func (e *env) pass() error {
	for range 500 {
		closed, fees, _, err := e.core.Dispatch(ctx)
		if err != nil || closed == 0 && fees == 0 {
			return err
		}
	}
	return fmt.Errorf("the scheduler's work does not end")
}

// run moves the clock to noon of a day and lets the scheduler catch up.
func (e *env) run(day string) {
	e.t.Helper()
	e.at(day + "T12:00:00Z")
	if err := e.pass(); err != nil {
		e.t.Fatalf("scheduler at %s: %v", day, err)
	}
}

// fees are the account's fees, each as "month days/of fee charged waived open".
func (e *env) fees(account string) []string {
	e.t.Helper()
	var out []string
	for _, f := range e.account(account).Fees {
		out = append(out, fmt.Sprintf("%s %d/%d %s %s %s %s", f.Period, f.Days, f.DaysInPeriod, f.Amount, f.Charged, f.Waived, f.Open))
	}
	return out
}

// moves are the account's entries, oldest first, as "C100 D274".
func (e *env) moves(account string) string {
	e.t.Helper()
	entries := e.entries(account)
	slices.Reverse(entries)
	var out []string
	for _, entry := range entries {
		out = append(out, map[corev1.Direction]string{debit: "D", credit: "C"}[entry.Direction]+entry.Amount)
	}
	return strings.Join(out, " ")
}

func (e *env) chargeFee(account string) *corev1.ChargeFeeResponse {
	e.t.Helper()
	return call(e.t, e.c.ChargeFee, &corev1.ChargeFeeRequest{Meta: e.meta(), AccountId: account})
}

func (e *env) deposit(account, amount string) {
	e.t.Helper()
	if got := e.posted(coreapp.TypeDeposit, account, amount); got != "" {
		e.t.Fatalf("deposit of %s: %s", amount, got)
	}
}

// The monthly fee of 500 across two month ends and a closure, under each of
// the four terms for an account that cannot pay: for one that can pay, one
// that can pay a part and one with nothing. The accounts become active on
// 2026-01-15, so January is 17 days of 31: 274.
func TestFees(t *testing.T) {
	const jan, feb = "2026-01 17/31 274 ", "2026-02 28/28 500 "
	for option, want := range map[string]struct {
		poor, empty         string   // the entries after the fees of January and February
		poorFees, emptyFees []string // charged, waived, open
		closing             string   // what the closure on 2026-03-10 adds to poor's entries
		closingFees         []string // and poor's fees then
		poorBalance         string
	}{
		"overdraw": {
			"C100 D274 C500 D500", "D274 D500", []string{"274 0 0", "500 0 0"}, []string{"274 0 0", "500 0 0"},
			" D161", []string{"274 0 0", "500 0 0", "161 0 0"}, "-335",
		},
		// What is there is charged and the rest waived, once.
		"partial": {
			"C100 D100 C500 D500", "", []string{"100 174 0", "500 0 0"}, []string{"0 274 0", "0 500 0"},
			"", []string{"100 174 0", "500 0 0", "0 161 0"}, "0",
		},
		// January waits until the deposit covers it and is collected before
		// February is decided, which then waits. The closure waits for nothing.
		"defer": {
			"C100 C500 D274", "", []string{"274 0 0", "0 0 500"}, []string{"0 0 274", "0 0 500"},
			" D500 D161", []string{"274 0 0", "500 0 0", "161 0 0"}, "-335",
		},
		"waive": {
			"C100 C500 D500", "", []string{"0 274 0", "500 0 0"}, []string{"0 274 0", "0 500 0"},
			"", []string{"0 274 0", "500 0 0", "0 161 0"}, "100",
		},
	} {
		t.Run(option, func(t *testing.T) {
			e := newEnv(t)
			e.feeTenant("500", option)
			rich, poor, empty := e.open(), e.open(), e.open()
			e.deposit(rich, "1000")
			e.deposit(poor, "100")
			wantFees := func(when, account string, months []string, want []string) {
				t.Helper()
				for i := range want {
					want[i] = months[i] + want[i]
				}
				if got := e.fees(account); !slices.Equal(got, want) {
					t.Errorf("%s, fees of %s:\n got %q\nwant %q", when, account, got, want)
				}
			}
			months := []string{jan, feb, "2026-03 10/31 161 "}

			// No fee while the business date is in the month.
			e.run("2026-01-30")
			if got := e.fees(rich); len(got) != 0 {
				t.Fatalf("fees before the month has ended: %q", got)
			}
			e.run("2026-02-02")
			e.deposit(poor, "500")
			e.run("2026-03-02")
			if got := e.moves(rich); got != "C1000 D274 D500" {
				t.Errorf("entries of the account that can pay: %s", got)
			}
			wantFees("after two months", rich, months, []string{"274 0 0", "500 0 0"})
			if got := e.moves(poor); got != want.poor {
				t.Errorf("entries of the account that can pay a part: %s, want %s", got, want.poor)
			}
			wantFees("after two months", poor, months, want.poorFees)
			if got := e.moves(empty); got != want.empty {
				t.Errorf("entries of the account with nothing: %q, want %q", got, want.empty)
			}
			wantFees("after two months", empty, months, want.emptyFees)

			// A closure: the fee up to the day it was approved, at once, and
			// before it nothing completes the closure.
			e.run("2026-03-10")
			e.approve(call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: poor}).ApprovalId)
			if got := e.complete(poor); got != "fees_due" {
				t.Errorf("completing the closure before its fee: %q", got)
			}
			if err := e.pass(); err != nil {
				t.Fatal(err)
			}
			if got := e.moves(poor); got != want.poor+want.closing {
				t.Errorf("entries after the closing fee: %s, want %s", got, want.poor+want.closing)
			}
			wantFees("closing", poor, months, want.closingFees)
			e.wantBooked(poor, want.poorBalance)
			// The scheduler closes the account once staff have brought the
			// balance to zero.
			switch {
			case strings.HasPrefix(want.poorBalance, "-"):
				e.approve(e.adjust(poor, credit, want.poorBalance[1:]))
			case want.poorBalance != "0":
				e.approve(e.adjust(poor, debit, want.poorBalance))
			}
			if err := e.pass(); err != nil {
				t.Fatal(err)
			}
			if got := e.account(poor).Status; got != "closed" {
				t.Fatalf("after the closing fee and a zero balance the account is %s", got)
			}
			// A closed account owes nothing more; the others go on.
			e.run("2026-04-01")
			if got := e.fees(poor); len(got) != 3 {
				t.Errorf("fees of the closed account a month later: %q", got)
			}
			if got := e.chargeFee(poor).RejectionReason; got != "account_not_active" {
				t.Errorf("a fee on the closed account: %q", got)
			}
			if got := e.fees(rich); len(got) != 3 || !strings.HasPrefix(got[2], "2026-03 31/31 500 ") {
				t.Errorf("fees of the account that stays: %q", got)
			}
		})
	}
}

// One fee from end to end: not before its month has ended, booked at the
// Ledger as the scheduler's command, once although the Ledger's answer is
// lost, and by staff after the Ledger refused it; and months that the
// scheduler missed, in order.
func TestFeeRun(t *testing.T) {
	e := newEnv(t)
	e.feeTenant("500", "overdraw")
	account := e.open()
	e.deposit(account, "1000")
	if resp := e.chargeFee(account); resp.RejectionReason != "nothing_due" || resp.Fee != nil {
		t.Errorf("a fee in the account's first month: %v", resp)
	}
	if got := e.posted("FEE", account, "5"); got != "type_code_reserved" {
		t.Errorf("a maker posting a fee: %q", got)
	}

	// The Ledger books the fee and its answer is lost: the fee waits for
	// the recovery, and nothing charges it again meanwhile.
	e.link.only.Store("PostTransaction")
	e.link.fault.Store(loseResponse)
	e.run("2026-02-02")
	e.link.fault.Store("")
	e.link.only.Store("")
	if got := e.fees(account); !slices.Equal(got, []string{"2026-01 17/31 274 0 0 274"}) {
		t.Errorf("fees with the answer lost: %q", got)
	}
	if code := codeOf(e.c.ChargeFee, &corev1.ChargeFeeRequest{Meta: e.meta(), AccountId: account}); code != connect.CodeAborted {
		t.Errorf("a second fee command behind the first: %v", code)
	}
	if err := e.pass(); err != nil {
		t.Fatal(err)
	}
	e.recover(1)
	if got := e.fees(account); !slices.Equal(got, []string{"2026-01 17/31 274 274 0 0"}) {
		t.Errorf("fees after the recovery: %q", got)
	}
	if got := e.moves(account); got != "C1000 D274" {
		t.Fatalf("entries: %s", got)
	}
	if resp := e.chargeFee(account); resp.RejectionReason != "nothing_due" {
		t.Errorf("the fee again: %v", resp)
	}
	// At the Ledger: the fee's type code, the scheduler as actor, the
	// customer's debit and the credit on another account.
	txn := call(t, e.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: e.entries(account)[0].TransactionId})
	if txn.TypeCode != "FEE" || txn.Actor != "core:scheduler" || len(txn.Postings) != 2 ||
		txn.Postings[0].AccountId == txn.Postings[1].AccountId || txn.Postings[0].Direction == txn.Postings[1].Direction ||
		txn.Postings[0].Amount != "274" || txn.Postings[1].Amount != "274" {
		t.Errorf("ledger transaction of the fee: %v", txn)
	}

	// The Ledger refuses the posting: the scheduler's job fails, the fee
	// stays open, and staff charge it when the cause is gone.
	if got := e.block(account, true, false); got != "" {
		t.Fatal(got)
	}
	e.at("2026-03-02T12:00:00Z")
	if err := e.pass(); err == nil || !strings.Contains(err.Error(), "debits_blocked") {
		t.Fatalf("the fee of a blocked account: %v", err)
	}
	if got := e.fees(account); !slices.Equal(got, []string{"2026-01 17/31 274 274 0 0", "2026-02 28/28 500 0 0 500"}) {
		t.Errorf("fees after the refusal: %q", got)
	}
	e.approve(call(t, e.c.UnblockAccount, &corev1.UnblockAccountRequest{Meta: e.meta(), AccountId: account, Debits: true}).ApprovalId)
	first := &corev1.ChargeFeeRequest{Meta: e.meta(), AccountId: account}
	for range 2 {
		resp := call(t, e.c.ChargeFee, first)
		if resp.RejectionReason != "" || resp.TransactionId == "" || resp.Fee.GetPeriod() != "2026-02" || resp.Fee.GetCharged() != "500" || resp.Fee.GetOpen() != "0" {
			t.Fatalf("the fee charged by staff: %v", resp)
		}
	}
	if got := e.moves(account); got != "C1000 D274 D500" {
		t.Errorf("entries: %s", got)
	}

	// Three months without a scheduler: each month's fee, oldest first, and
	// the account overdrawn by them.
	e.run("2026-06-01")
	want := []string{"2026-01 17/31 274 274 0 0", "2026-02 28/28 500 500 0 0", "2026-03 31/31 500 500 0 0", "2026-04 30/30 500 500 0 0", "2026-05 31/31 500 500 0 0"}
	if got := e.fees(account); !slices.Equal(got, want) {
		t.Errorf("fees after catching up:\n got %q\nwant %q", got, want)
	}
	if got := e.moves(account); got != "C1000 D274 D500 D500 D500 D500" {
		t.Errorf("entries: %s", got)
	}
	e.wantBooked(account, "-1274")

	// The fee of a closing account that the Ledger refused is the
	// scheduler's to try again: the closure waits for it.
	if got := e.block(account, true, false); got != "" {
		t.Fatal(got)
	}
	e.approve(call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: account}).ApprovalId)
	if err := e.pass(); err == nil || !strings.Contains(err.Error(), "debits_blocked") {
		t.Fatalf("the last fee of a blocked account: %v", err)
	}
	e.approve(call(t, e.c.UnblockAccount, &corev1.UnblockAccountRequest{Meta: e.meta(), AccountId: account, Debits: true}).ApprovalId)
	if err := e.pass(); err != nil {
		t.Fatal(err)
	}
	if got := e.fees(account); len(got) != 6 || got[5] != "2026-06 1/30 17 17 0 0" {
		t.Errorf("fees of the closing account: %q", got)
	}
	e.wantBooked(account, "-1291")

	// An account that never became active owes nothing, and closes.
	never := e.approve(e.requestOpen(e.known("party-unverified"))).AccountId
	e.approve(call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: never}).ApprovalId)
	if err := e.pass(); err != nil {
		t.Fatal(err)
	}
	if a := e.account(never); a.Status != "closed" || len(a.Fees) != 0 {
		t.Errorf("the account that was never active: %v", a)
	}

	// Who charged what: the scheduler's commands under its name, the
	// maker's under theirs.
	type command struct {
		Actor, Outcome string
		N              int64
	}
	got := query[command](e, `SELECT CASE WHEN actor = 'core:scheduler' THEN actor ELSE 'staff' END, outcome, count(*)
		FROM command_log WHERE command_type = 'ChargeFee' GROUP BY 1, 2 ORDER BY 1, 2`)
	if want := []command{{"core:scheduler", "accepted", 5}, {"core:scheduler", "rejected", 2}, {"staff", "accepted", 1}, {"staff", "rejected", 2}}; !slices.Equal(got, want) {
		t.Errorf("fee commands: %v, want %v", got, want)
	}
	// An account of a product without a fee, in the tenant the test
	// started in, was never a candidate.
	type row struct{ N int64 }
	if n := query[row](e, "SELECT count(*) FROM fee_charges WHERE monthly_fee = 0")[0].N; n != 0 {
		t.Errorf("%d fees of nothing", n)
	}
}

// River charges the fees by itself, and a fee the Ledger refuses is a
// failed job that staff run again.
func TestFeesRunByThemselves(t *testing.T) {
	e := newEnv(t, fast)
	e.feeTenant("500", "overdraw")
	account, blocked := e.open(), e.open()
	e.deposit(account, "1000")
	if got := e.block(blocked, true, false); got != "" {
		t.Fatal(got)
	}
	e.at("2026-02-02T12:00:00Z")
	eventually(t, "charged January", func() bool { return slices.Equal(e.fees(account), []string{"2026-01 17/31 274 274 0 0"}) })
	var jobs []*corev1.FailedJob
	eventually(t, "a failed fee", func() bool {
		jobs = call(t, e.c.ListFailedJobs, &corev1.ListFailedJobsRequest{}).Jobs
		return len(jobs) == 1
	})
	if job := jobs[0]; job.Kind != "charge_fee" || job.AccountId != blocked || !strings.Contains(job.Error, "debits_blocked") {
		t.Errorf("failed job %v", job)
	}
	e.approve(call(t, e.c.UnblockAccount, &corev1.UnblockAccountRequest{Meta: e.meta(), AccountId: blocked, Debits: true}).ApprovalId)
	if resp := call(t, e.c.RetryJob, &corev1.RetryJobRequest{Meta: e.meta(), JobId: jobs[0].JobId}); resp.RejectionReason != "" {
		t.Fatalf("retry: %v", resp)
	}
	eventually(t, "charged the fee that had failed", func() bool {
		return slices.Equal(e.fees(blocked), []string{"2026-01 17/31 274 274 0 0"})
	})
	if got := e.moves(account) + " / " + e.moves(blocked); got != "C1000 D274 / D274" {
		t.Errorf("entries: %s", got)
	}
}
