package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/devstack"
)

// stick makes the one pending intent stuck: the recovery fails on it, with
// the fault that is set, as often as it tries before it gives up.
func (e *env) stick() *corev1.StuckIntent {
	e.t.Helper()
	for pass := range coreapp.DefaultRecoveryAttempts {
		if stuck := e.stuck(); len(stuck) != 0 {
			e.t.Fatalf("stuck after %d passes: %v", pass, stuck)
		}
		if n, err := e.core.Recover(ctx, 0); n != 0 || err == nil {
			e.t.Fatalf("recovery pass %d under the fault completed %d (%v)", pass, n, err)
		}
	}
	stuck := e.stuck()
	if len(stuck) != 1 || stuck[0].Attempts != coreapp.DefaultRecoveryAttempts || stuck[0].LastError == "" {
		e.t.Fatalf("stuck intents: %v", stuck)
	}
	// Recovery has given up on it.
	e.recover(0)
	return stuck[0]
}

func (e *env) stuck() []*corev1.StuckIntent {
	e.t.Helper()
	return call(e.t, e.c.ListStuckIntents, &corev1.ListStuckIntentsRequest{}).Intents
}

func (e *env) resolve(intentID string) *corev1.ResolveIntentResponse {
	e.t.Helper()
	return call(e.t, e.c.ResolveIntent, &corev1.ResolveIntentRequest{Meta: e.meta(), IntentId: intentID})
}

// The chunk's test: a stuck intent appears in its queue and is resolved
// there, whether or not the Ledger had executed it. Nothing is booked twice
// and nothing is booked late.
func TestStuckIntent(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	_, maker := signIn(t, devstack.Maker)

	// The Ledger never got the command: it has failed.
	lost := e.post(coreapp.TypeDeposit, account, "700")
	e.link.fault.Store(loseRequest)
	if code := codeOf(e.c.PostTransaction, lost); code != connect.CodeUnavailable {
		t.Fatalf("deposit with the fault: %v", code)
	}
	in := e.stick()
	if in.CommandType != "PostTransaction" || in.Executes != "PostTransaction" || in.AccountId != account || in.Actor != maker {
		t.Errorf("stuck intent: %v", in)
	}
	// The Ledger has to be asked: while it does not answer, nothing is resolved.
	if code := codeOf(e.c.ResolveIntent, &corev1.ResolveIntentRequest{Meta: e.meta(), IntentId: in.IntentId}); code != connect.CodeUnavailable {
		t.Errorf("resolving without the Ledger: %v", code)
	}
	e.link.fault.Store("")
	// Sending the command again does not send it to the Ledger.
	if code := codeOf(e.c.PostTransaction, lost); code != connect.CodeUnavailable {
		t.Errorf("replay of a stuck command: %v", code)
	}
	e.wantBooked(account, "0")
	if len(e.stuck()) != 1 {
		t.Fatal("the intent left the queue unresolved")
	}
	first := &corev1.ResolveIntentRequest{Meta: e.meta(), IntentId: in.IntentId}
	for range 2 {
		if resp := call(t, e.c.ResolveIntent, first); resp.RejectionReason != "" || resp.Resolution != "failed" {
			t.Fatalf("resolve: %v", resp)
		}
	}
	if stuck := e.stuck(); len(stuck) != 0 {
		t.Errorf("queue after the repair: %v", stuck)
	}
	if code := codeOf(e.c.PostTransaction, lost); code != connect.CodeAborted {
		t.Errorf("replay of a failed command: %v", code)
	}
	e.recover(0)
	e.wantEntries(account)
	if resp := e.resolve(in.IntentId); resp.RejectionReason != "intent_not_stuck" {
		t.Errorf("resolving twice: %v", resp)
	}
	if resp := e.resolve(account); resp.RejectionReason != "intent_not_found" {
		t.Errorf("resolving an unknown intent: %v", resp)
	}

	// The Ledger executed the command and Core never heard: it is confirmed.
	booked := e.post(coreapp.TypeDeposit, account, "1000")
	e.link.fault.Store(loseResponse)
	if code := codeOf(e.c.PostTransaction, booked); code != connect.CodeUnavailable {
		t.Fatalf("deposit with the fault: %v", code)
	}
	in = e.stick()
	e.link.fault.Store("")
	// Staff of another tenant neither see nor resolve it.
	e.setRole(devstack.Outsider, e.newTenant(), "maker")
	other := e.as(devstack.Outsider)
	if list := call(t, other.ListStuckIntents, &corev1.ListStuckIntentsRequest{}); len(list.Intents) != 0 {
		t.Errorf("another tenant sees %v", list.Intents)
	}
	if resp := call(t, other.ResolveIntent, &corev1.ResolveIntentRequest{Meta: e.meta(), IntentId: in.IntentId}); resp.RejectionReason != "intent_not_found" {
		t.Errorf("another tenant resolving: %v", resp)
	}
	if resp := e.resolve(in.IntentId); resp.RejectionReason != "" || resp.Resolution != "confirmed" {
		t.Fatalf("resolve: %v", resp)
	}
	// The command has the outcome it would have had in time.
	outcome := call(t, e.c.PostTransaction, booked)
	if outcome.RejectionReason != "" || outcome.TransactionId == "" || outcome.Balance.GetBooked() != "1000" {
		t.Errorf("the confirmed deposit: %v", outcome)
	}
	e.wantEntries(account, credit, "1000")
	e.wantBooked(account, "1000")
	if entries := e.entries(account); len(entries) != 1 || entries[0].TransactionId != outcome.TransactionId {
		t.Errorf("entries: %v", entries)
	}

	// G69: a stuck constraint change holds back the next one, until it is
	// resolved.
	e.link.fault.Store(loseRequest)
	if code := codeOf(e.c.BlockAccount, &corev1.BlockAccountRequest{Meta: e.meta(), AccountId: account, Debits: true}); code != connect.CodeUnavailable {
		t.Fatalf("block with the fault: %v", code)
	}
	in = e.stick()
	e.link.fault.Store("")
	if code := codeOf(e.c.BlockAccount, &corev1.BlockAccountRequest{Meta: e.meta(), AccountId: account, Credits: true}); code != connect.CodeAborted {
		t.Errorf("a constraint change behind a stuck one: %v", code)
	}
	if resp := e.resolve(in.IntentId); resp.Resolution != "failed" {
		t.Fatalf("resolve: %v", resp)
	}
	if got := e.block(account, false, true); got != "" {
		t.Errorf("block after the repair: %q", got)
	}
	if a := e.account(account); a.BlockDebits || !a.BlockCredits {
		t.Errorf("blocks: %v", a)
	}

	// An approved opening that the Ledger executed: confirming it opens the
	// account, under the checker who approved.
	open := &corev1.ApproveRequest{Meta: e.meta(), ApprovalId: e.requestOpen(party)}
	e.link.fault.Store(loseResponse)
	if code := codeOf(e.checker.Approve, open); code != connect.CodeUnavailable {
		t.Fatalf("open with the fault: %v", code)
	}
	in = e.stick()
	e.link.fault.Store("")
	if in.CommandType != "Approve" || in.Executes != "OpenAccount" {
		t.Errorf("stuck opening: %v", in)
	}
	// The account has no ledger account yet: its event has the entity of its product.
	if evs := e.events(in.AccountId); len(evs) != 1 || evs[0].Type != "command.intent_stuck" || evs[0].EntityId != e.entityID() {
		t.Errorf("the events of a stuck opening: %v", evs)
	}
	if resp := e.resolve(in.IntentId); resp.Resolution != "confirmed" {
		t.Fatalf("resolve: %v", resp)
	}
	opened := call(t, e.checker.Approve, open).AccountId
	if got := e.history(opened); !slices.Equal(got, []string{"opening", "active"}) {
		t.Errorf("history of the confirmed opening: %v", got)
	}

	// What the log says: each command once, under its own actor, and the
	// repairs under the one who made them.
	_, checker := signIn(t, devstack.Checker)
	type command struct {
		Type, Actor, Outcome string
		N                    int64
	}
	got := query[command](e, `SELECT command_type, actor, outcome, count(*) FROM command_log
		WHERE command_type IN ('PostTransaction', 'ResolveIntent', 'BlockAccount', 'Approve') GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`)
	want := []command{
		{"Approve", checker, "accepted", 2}, {"BlockAccount", maker, "accepted", 1}, {"PostTransaction", maker, "accepted", 1},
		{"ResolveIntent", maker, "accepted", 4}, {"ResolveIntent", maker, "rejected", 2},
	}
	if !slices.Equal(got, want) {
		t.Errorf("command log: %v, want %v", got, want)
	}
	type row struct{ Status string }
	statuses := query[row](e, "SELECT status FROM intents ORDER BY created_at, intent_id")
	if got := len(statuses); got < 4 {
		t.Fatalf("%d intents", got)
	}
	failed := 0
	for _, s := range statuses {
		if s.Status == "failed" {
			failed++
		} else if s.Status != "done" {
			t.Errorf("an intent is %s", s.Status)
		}
	}
	if failed != 2 {
		t.Errorf("%d failed intents, want 2", failed)
	}
	// Each look at the queue was a read of the accounts in it.
	type read struct{ N int64 }
	if got := query[read](e, "SELECT count(*) FROM read_audit WHERE operation = 'ListStuckIntents' AND account_id = $1", account); got[0].N == 0 {
		t.Error("the queue showed an account and left no read record")
	}
}

func (e *env) calendar() *corev1.Calendar {
	e.t.Helper()
	calendars := call(e.t, e.c.ListCalendars, &corev1.ListCalendarsRequest{}).Calendars
	if len(calendars) != 1 {
		e.t.Fatalf("calendars: %v", calendars)
	}
	return calendars[0]
}

// dispatch is one pass of the scheduler's work, at the test's clock.
func (e *env) dispatch(wantClosed int) {
	e.t.Helper()
	if closed, _, _, err := e.core.Dispatch(ctx); err != nil || closed != wantClosed {
		e.t.Fatalf("dispatch closed %d days (%v), want %d", closed, err, wantClosed)
	}
}

func (e *env) at(day string) {
	e.t.Helper()
	at, err := time.Parse(time.RFC3339, day)
	if err != nil {
		e.t.Fatal(err)
	}
	e.clock.Set(at)
}

func (e *env) setDay(calendarID, day string, business bool) string {
	e.t.Helper()
	return call(e.t, e.c.SetCalendarDay, &corev1.SetCalendarDayRequest{Meta: e.meta(), CalendarId: calendarID, Day: day, Business: business}).RejectionReason
}

// The close-day driver: a business date ends at the calendar's cut-off, the
// next one skips weekends and holidays, and the Ledger books by it.
func TestDayClose(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	// The test clock starts on Thursday 2026-01-15; the template's calendar
	// closes at 24:00 UTC.
	c := e.calendar()
	if c.CurrentBusinessDate != "2026-01-15" || c.CutOff != "24:00" || c.Zone != "UTC" || c.Overdue || c.ClosedAt != nil ||
		c.ClosesAt.AsTime().Format(time.RFC3339) != "2026-01-16T00:00:00Z" || !slices.Equal(c.Weekdays, []int32{1, 2, 3, 4, 5}) {
		t.Fatalf("calendar: %v", c)
	}
	businessDates := func() (dates []string) {
		for _, entry := range e.entries(account) {
			dates = append(dates, entry.BusinessDate)
		}
		slices.Reverse(dates)
		return dates
	}
	deposit := func() {
		t.Helper()
		if got := e.posted(coreapp.TypeDeposit, account, "10"); got != "" {
			t.Fatalf("deposit: %s", got)
		}
	}
	deposit()
	e.at("2026-01-15T23:59:59Z")
	e.dispatch(0)
	if c := e.calendar(); c.CurrentBusinessDate != "2026-01-15" || c.Overdue {
		t.Errorf("before the cut-off: %v", c)
	}

	// The cut-off: the day is due, then closed, once.
	e.at("2026-01-16T00:00:00Z")
	if c := e.calendar(); !c.Overdue {
		t.Errorf("at the cut-off: %v", c)
	}
	e.dispatch(1)
	c = e.calendar()
	if c.CurrentBusinessDate != "2026-01-16" || c.Overdue || c.ClosedAt.AsTime().Format(time.RFC3339) != "2026-01-16T00:00:00Z" {
		t.Errorf("after the close: %v", c)
	}
	e.dispatch(0)
	deposit()

	// Friday's successor: not the weekend, and not a Monday that is a holiday.
	for name, got := range map[string]string{
		"a holiday":                 e.setDay(c.CalendarId, "2026-01-19", false),
		"the current business date": e.setDay(c.CalendarId, "2026-01-16", false),
		"a closed date":             e.setDay(c.CalendarId, "2026-01-15", true),
		"an unknown calendar":       e.setDay(account, "2026-01-19", false),
	} {
		want := map[string]string{"the current business date": "day_not_after_business_date", "a closed date": "day_not_after_business_date", "an unknown calendar": "calendar_not_found"}[name]
		if got != want {
			t.Errorf("setting %s: %q, want %q", name, got, want)
		}
	}
	if code := codeOf(e.c.SetCalendarDay, &corev1.SetCalendarDayRequest{Meta: e.meta(), CalendarId: c.CalendarId, Day: "19.01.2026"}); code != connect.CodeInvalidArgument {
		t.Errorf("a malformed day: %v", code)
	}
	e.at("2026-01-17T00:00:00Z")
	// The Ledger closes and its answer is lost: Core's calendar stays, and
	// the next pass converges on the same close.
	e.link.fault.Store(loseResponse)
	if _, _, _, err := e.core.Dispatch(ctx); err == nil {
		t.Fatal("a day closed without the Ledger's answer")
	}
	e.link.fault.Store("")
	if c := e.calendar(); c.CurrentBusinessDate != "2026-01-16" {
		t.Errorf("after the lost answer: %v", c)
	}
	e.dispatch(1)
	if c := e.calendar(); c.CurrentBusinessDate != "2026-01-20" {
		t.Errorf("after Friday: %v", c)
	}
	// Saturday: the books are on Tuesday.
	deposit()

	// A weekend day that is worked, and catching up one day per pass.
	if got := e.setDay(c.CalendarId, "2026-01-24", true); got != "" {
		t.Fatalf("a worked Saturday: %s", got)
	}
	e.at("2026-01-26T12:00:00Z") // Monday noon
	for _, want := range []string{"2026-01-21", "2026-01-22", "2026-01-23", "2026-01-24", "2026-01-26"} {
		e.dispatch(1)
		if c := e.calendar(); c.CurrentBusinessDate != want {
			t.Fatalf("catching up: at %s, want %s", c.CurrentBusinessDate, want)
		}
	}
	e.dispatch(0)
	deposit()
	if got, want := businessDates(), []string{"2026-01-15", "2026-01-16", "2026-01-20", "2026-01-26"}; !slices.Equal(got, want) {
		t.Errorf("business dates of the deposits: %v, want %v", got, want)
	}
	e.wantEntries(account, credit, "10", credit, "10", credit, "10", credit, "10")

	// Another tenant has its own calendar, at its own date.
	e.setRole(devstack.Outsider, e.newTenant(), "maker")
	theirs := call(t, e.as(devstack.Outsider).ListCalendars, &corev1.ListCalendarsRequest{}).Calendars
	if len(theirs) != 1 || theirs[0].CalendarId == c.CalendarId || theirs[0].CurrentBusinessDate != "2026-01-26" {
		t.Errorf("the other tenant's calendars: %v", theirs)
	}
}

// G62: a closure completes by itself once the balance is zero and no hold
// is open, as the scheduler's command.
func TestClosureCompletesByItself(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	deposit := call(t, e.c.PostTransaction, e.post(coreapp.TypeDeposit, account, "300"))
	txn := call(t, e.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: deposit.TransactionId})
	var ledgerAccount string
	for _, p := range txn.Postings {
		if p.Direction == ledgerv1.Direction_DIRECTION_CREDIT {
			ledgerAccount = p.AccountId
		}
	}
	closures := func() int64 {
		type n struct{ N int64 }
		return query[n](e, "SELECT count(*) FROM command_log WHERE command_type = 'CompleteClosure'")[0].N
	}
	pass := func(what, wantStatus string, wantCommands int64) {
		t.Helper()
		if _, _, _, err := e.core.Dispatch(ctx); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := e.account(account).Status; got != wantStatus || closures() != wantCommands {
			t.Fatalf("%s: status %s with %d completion commands, want %s with %d", what, got, closures(), wantStatus, wantCommands)
		}
	}
	pass("an active account", "active", 0)
	e.approve(call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: account}).ApprovalId)
	// Not while there is a balance or a hold, and without a refused command
	// per pass.
	pass("closing with a balance", "closing", 0)
	// The hold comes after that pass, so that each of the two holds it back alone.
	hold := call(t, e.ledger.CreateHold, &ledgerv1.CreateHoldRequest{
		Meta: &ledgerv1.CommandMeta{IdempotencyKey: "hold", Actor: "test", IssuedAt: timestamppb.New(e.clock.Now())}, AccountId: ledgerAccount, Kind: ledgerv1.HoldKind_HOLD_KIND_SEIZURE, Amount: "0",
	})
	if hold.RejectionReason != "" {
		t.Fatalf("hold: %v", hold)
	}
	e.approve(e.adjust(account, debit, "300"))
	pass("closing with a hold", "closing", 0)
	if release := call(t, e.ledger.ReleaseHold, &ledgerv1.ReleaseHoldRequest{
		Meta: &ledgerv1.CommandMeta{IdempotencyKey: "release", Actor: "test", IssuedAt: timestamppb.New(e.clock.Now())}, AccountId: ledgerAccount, HoldId: hold.Hold.HoldId,
	}); release.RejectionReason != "" {
		t.Fatalf("release: %v", release)
	}
	// The command is sent and its answer lost: an intent, which the next
	// pass leaves to the recovery.
	e.link.only.Store("CloseAccount")
	e.link.fault.Store(loseResponse)
	if _, _, _, err := e.core.Dispatch(ctx); err != nil {
		t.Fatalf("dispatch with the fault: %v", err)
	}
	e.link.fault.Store("")
	pass("with the completion pending", "closing", 0)
	e.recover(1)
	pass("after the recovery", "closed", 1)

	if got := e.history(account); !slices.Equal(got, []string{"opening", "active", "closing", "closed"}) {
		t.Errorf("history: %v", got)
	}
	type change struct{ Actor string }
	if got := query[change](e, "SELECT actor FROM account_state_history WHERE account_id = $1 AND status = 'closed'", account); len(got) != 1 || got[0].Actor != "core:scheduler" {
		t.Errorf("who closed it: %v", got)
	}
	e.wantEntries(account, credit, "300", debit, "300")
	if got := e.posted(coreapp.TypeDeposit, account, "1"); got != "account_not_active" {
		t.Errorf("a deposit on the closed account: %q", got)
	}
}

// eventually waits for something the scheduler does in its own time.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatalf("after 30 seconds: not %s", what)
}

// fast makes River wake often and give a job one try.
func fast(cfg *coreapp.Config) {
	cfg.RecoveryInterval, cfg.DispatchInterval = 200*time.Millisecond, 200*time.Millisecond
	cfg.RecoveryAge, cfg.JobAttempts = time.Second, 1
}

// River runs the work by itself: the recovery, the day close, a closure;
// and a job that fails ends in the failed-job queue, where it is run again.
func TestSchedulerRuns(t *testing.T) {
	e := newEnv(t, fast)
	account := e.open()
	other := e.open()
	if got := e.posted(coreapp.TypeDeposit, other, "40"); got != "" {
		t.Fatal(got)
	}
	failedJobs := func() []*corev1.FailedJob {
		t.Helper()
		return call(t, e.c.ListFailedJobs, &corev1.ListFailedJobsRequest{}).Jobs
	}

	// Recovery: an intent old enough is completed without anyone asking.
	deposit := e.post(coreapp.TypeDeposit, account, "500")
	e.link.fault.Store(loseRequest)
	if code := codeOf(e.c.PostTransaction, deposit); code != connect.CodeUnavailable {
		t.Fatalf("deposit with the fault: %v", code)
	}
	e.link.fault.Store("")
	e.clock.Advance(2 * time.Second)
	eventually(t, "recovered", func() bool { return e.balance(account).Booked == "500" })
	first := call(t, e.c.PostTransaction, deposit)
	if again := call(t, e.c.PostTransaction, deposit); first.TransactionId == "" || !proto.Equal(again, first) {
		t.Errorf("the recovered deposit: %v, then %v", first, again)
	}
	e.wantEntries(account, credit, "500")

	// Day close at the cut-off.
	e.at("2026-01-16T00:00:00Z")
	eventually(t, "closed 2026-01-15", func() bool { return e.calendar().CurrentBusinessDate == "2026-01-16" })

	// A closure, once the balance is zero. The Ledger does not say whether
	// a hold is open: that job fails, and is run again from the queue.
	e.link.only.Store("ListHolds")
	e.link.fault.Store(loseRequest)
	e.approve(call(t, e.c.CloseAccount, &corev1.CloseAccountRequest{Meta: e.meta(), AccountId: other}).ApprovalId)
	e.approve(e.adjust(other, debit, "40"))
	eventually(t, "a failed closure", func() bool { return len(failedJobs()) == 1 })
	closure := failedJobs()[0]
	if closure.Kind != "complete_closure" || closure.AccountId != other || closure.CalendarId != "" || e.account(other).Status != "closing" {
		t.Errorf("failed job %v", closure)
	}
	type read struct{ N int64 }
	if got := query[read](e, "SELECT count(*) FROM read_audit WHERE operation = 'ListFailedJobs' AND account_id = $1", other); got[0].N == 0 {
		t.Error("the queue showed an account and left no read record")
	}
	e.link.fault.Store("")
	e.link.only.Store("")
	if resp := call(t, e.c.RetryJob, &corev1.RetryJobRequest{Meta: e.meta(), JobId: closure.JobId}); resp.RejectionReason != "" {
		t.Fatalf("retry: %v", resp)
	}
	eventually(t, "closed the account", func() bool { return e.account(other).Status == "closed" })
	e.wantEntries(other, credit, "40", debit, "40")
	if jobs := failedJobs(); len(jobs) != 0 {
		t.Errorf("failed jobs after the closure: %v", jobs)
	}

	// The Ledger is out of reach at the next cut-off: the job fails, on its
	// one attempt here, and waits in the queue.
	e.link.fault.Store(loseRequest)
	e.at("2026-01-17T00:00:00Z")
	eventually(t, "a failed job", func() bool { return len(failedJobs()) == 1 })
	c := e.calendar()
	job := failedJobs()[0]
	if job.Kind != "close_day" || job.CalendarId != c.CalendarId || job.BusinessDate != "2026-01-16" || job.Attempts != 1 ||
		!strings.Contains(job.Error, "ledger") || job.FailedAt == nil || c.CurrentBusinessDate != "2026-01-16" || !c.Overdue {
		t.Errorf("failed job %v, calendar %v", job, c)
	}
	// While it waits the dispatch does not start another.
	time.Sleep(time.Second)
	if jobs := failedJobs(); len(jobs) != 1 || jobs[0].JobId != job.JobId {
		t.Errorf("failed jobs a second later: %v", jobs)
	}
	e.link.fault.Store("")
	// Not another tenant's to retry, and not any job.
	e.setRole(devstack.Outsider, e.newTenant(), "maker")
	theirs := e.as(devstack.Outsider)
	if list := call(t, theirs.ListFailedJobs, &corev1.ListFailedJobsRequest{}); len(list.Jobs) != 0 {
		t.Errorf("another tenant sees %v", list.Jobs)
	}
	if resp := call(t, theirs.RetryJob, &corev1.RetryJobRequest{Meta: e.meta(), JobId: job.JobId}); resp.RejectionReason != "job_not_found" {
		t.Errorf("another tenant retrying: %v", resp)
	}
	if resp := call(t, e.c.RetryJob, &corev1.RetryJobRequest{Meta: e.meta(), JobId: job.JobId + 1000}); resp.RejectionReason != "job_not_found" {
		t.Errorf("retrying an unknown job: %v", resp)
	}
	if c := e.calendar(); c.CurrentBusinessDate != "2026-01-16" {
		t.Fatalf("closed without the retry: %v", c)
	}
	retry := &corev1.RetryJobRequest{Meta: e.meta(), JobId: job.JobId}
	if resp := call(t, e.c.RetryJob, retry); resp.RejectionReason != "" {
		t.Fatalf("retry: %v", resp)
	}
	// Friday is closed; the books are on Monday.
	eventually(t, "closed 2026-01-16", func() bool { return e.calendar().CurrentBusinessDate == "2026-01-19" })
	if jobs := failedJobs(); len(jobs) != 0 {
		t.Errorf("failed jobs after the retry: %v", jobs)
	}
	if resp := call(t, e.c.RetryJob, retry); resp.RejectionReason != "" {
		t.Errorf("the retry sent again: %v", resp)
	}
	if resp := call(t, e.c.RetryJob, &corev1.RetryJobRequest{Meta: e.meta(), JobId: job.JobId}); resp.RejectionReason != "job_not_found" {
		t.Errorf("retrying a job that is done: %v", resp)
	}
}
