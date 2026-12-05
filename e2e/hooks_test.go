package e2e

import (
	"bytes"
	"context"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	portsv1 "github.com/raphi011/cbs/api/gen/cbs/ports/v1"
	"github.com/raphi011/cbs/api/gen/cbs/ports/v1/portsv1connect"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/tenant"
)

// hook is a pre-commit hook the test answers for.
type hook struct {
	sync.Mutex
	asked   []*portsv1.PreCommitRequest
	tenants []string
	answer  func(context.Context) (*portsv1.PreCommitResponse, error)
}

func (h *hook) PreCommit(ctx context.Context, req *connect.Request[portsv1.PreCommitRequest]) (*connect.Response[portsv1.PreCommitResponse], error) {
	h.Lock()
	h.asked, h.tenants = append(h.asked, req.Msg), append(h.tenants, req.Header().Get(tenant.Header))
	answer := h.answer
	h.Unlock()
	resp, err := answer(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (h *hook) set(answer func(context.Context) (*portsv1.PreCommitResponse, error)) {
	h.Lock()
	defer h.Unlock()
	h.answer = answer
}

func (h *hook) count() int {
	h.Lock()
	defer h.Unlock()
	return len(h.asked)
}

func allow(context.Context) (*portsv1.PreCommitResponse, error) {
	return &portsv1.PreCommitResponse{Verdict: portsv1.Verdict_VERDICT_ALLOW}, nil
}

func veto(context.Context) (*portsv1.PreCommitResponse, error) {
	return &portsv1.PreCommitResponse{Verdict: portsv1.Verdict_VERDICT_VETO, Reason: "sanctions_match", Reference: "CASE-1"}, nil
}

// stall answers when Core has stopped waiting.
func stall(ctx context.Context) (*portsv1.PreCommitResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// withHook serves h to the env's Core.
func withHook(t *testing.T, h *hook) func(*coreapp.Config) {
	mux := http.NewServeMux()
	mux.Handle(portsv1connect.NewHookServiceHandler(h))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return func(cfg *coreapp.Config) { cfg.HookURL = server.URL }
}

// hookPolicy sets the policy of a type code: the maker asks, the checker
// approves.
func (e *env) hookPolicy(typeCode string, mode corev1.HookMode, timeoutMs int32) {
	e.t.Helper()
	resp := call(e.t, e.c.SetHookPolicy, &corev1.SetHookPolicyRequest{Meta: e.meta(), TypeCode: typeCode, Mode: mode, TimeoutMs: timeoutMs})
	if resp.RejectionReason != "" || resp.ApprovalId == "" {
		e.t.Fatalf("set hook policy: %v", resp)
	}
	if d := e.decide(resp.ApprovalId); d.RejectionReason != "" {
		e.t.Fatalf("approve the hook policy: %v", d)
	}
}

type decision struct {
	Outcome, Reason, Reference string
	Version                    int32
}

// wantDecision checks the stored decision about the command of key, and
// the event that tells of it.
func (e *env) wantDecision(what, key, account, commandType, typeCode, actor string, want decision) {
	e.t.Helper()
	got := query[decision](e, "SELECT outcome, reason, reference, policy_version FROM hook_decisions WHERE idempotency_key = $1", key)
	if len(got) != 1 || got[0] != want {
		e.t.Errorf("%s: decisions %v, want %v", what, got, want)
	}
	event := &eventsv1.Event{Type: "screening.decision_recorded", CorrelationId: "corr", CausationId: key, Actor: actor, EntityId: e.entityID()}
	event.Payload = &eventsv1.Event_ScreeningDecisionRecorded{ScreeningDecisionRecorded: &eventsv1.ScreeningDecisionRecorded{
		AccountId: account, CommandType: commandType, TypeCode: typeCode, Outcome: want.Outcome, Reason: want.Reason, Reference: want.Reference,
	}}
	n := 0
	for _, ev := range e.events(account) {
		if ev.CausationId != key || ev.Type != event.Type {
			continue
		}
		if n++; !proto.Equal(ev, event) {
			e.t.Errorf("%s: event %v, want %v", what, ev, event)
		}
	}
	if n != 1 {
		e.t.Errorf("%s: %d screening events, want 1", what, n)
	}
}

// A transaction type with a hook policy asks the hook between the intent and
// the Ledger. A veto and a hook that stalls under fail-closed reach no
// Ledger call; a hook that stalls under fail-open lets the command on. The
// decision is stored once, with the command.
func TestPreCommitHook(t *testing.T) {
	h := &hook{answer: allow}
	e := newEnv(t, withHook(t, h))
	account := e.open()
	_, maker := signIn(t, devstack.Maker)
	details := &corev1.PaymentDetails{EndToEndRef: "E2E-1", CounterpartyName: "Alice Payer", ReferenceText: "invoice 7", Identifier: "L-1"}
	deposit := func(amount string) *corev1.PostTransactionRequest {
		req := e.post(coreapp.TypeDeposit, account, amount)
		req.Details = details
		return req
	}
	// noLedger runs fn with the Ledger out of reach: a command that is
	// answered then never called it.
	noLedger := func(fn func()) {
		e.link.fault.Store(loseRequest)
		defer e.link.fault.Store("")
		fn()
	}

	// Without a policy nobody is asked.
	if resp := call(t, e.c.PostTransaction, deposit("10")); resp.RejectionReason != "" {
		t.Fatalf("deposit without a policy: %v", resp)
	}
	// A policy needs a checker: the request alone changes nothing.
	for name, req := range map[string]*corev1.SetHookPolicyRequest{
		"no mode":                 {Meta: e.meta(), TypeCode: coreapp.TypeDeposit, TimeoutMs: 100},
		"no timeout":              {Meta: e.meta(), TypeCode: coreapp.TypeDeposit, Mode: corev1.HookMode_HOOK_MODE_FAIL_CLOSED},
		"a timeout beyond 10 s":   {Meta: e.meta(), TypeCode: coreapp.TypeDeposit, Mode: corev1.HookMode_HOOK_MODE_FAIL_OPEN, TimeoutMs: 10001},
		"off with a timeout":      {Meta: e.meta(), TypeCode: coreapp.TypeDeposit, Mode: corev1.HookMode_HOOK_MODE_OFF, TimeoutMs: 1},
		"no type code":            {Meta: e.meta(), Mode: corev1.HookMode_HOOK_MODE_FAIL_CLOSED, TimeoutMs: 100},
		"an unknown mode's value": {Meta: e.meta(), TypeCode: coreapp.TypeDeposit, Mode: 9, TimeoutMs: 100},
	} {
		if code := codeOf(e.c.SetHookPolicy, req); code != connect.CodeInvalidArgument {
			t.Errorf("a policy with %s: %v", name, code)
		}
	}
	if resp := call(t, e.c.SetHookPolicy, &corev1.SetHookPolicyRequest{Meta: e.meta(), TypeCode: "FEE", Mode: corev1.HookMode_HOOK_MODE_FAIL_CLOSED, TimeoutMs: 100}); resp.RejectionReason != "type_code_reserved" {
		t.Errorf("a policy for a reserved type code: %v", resp)
	}
	asked := call(t, e.c.SetHookPolicy, &corev1.SetHookPolicyRequest{Meta: e.meta(), TypeCode: coreapp.TypeDeposit, Mode: corev1.HookMode_HOOK_MODE_FAIL_CLOSED, TimeoutMs: 2000})
	if resp := call(t, e.c.PostTransaction, deposit("10")); resp.RejectionReason != "" || h.count() != 0 {
		t.Fatalf("deposit with a policy that waits for its checker: %v, hook asked %d times", resp, h.count())
	}
	if d := e.decide(asked.ApprovalId); d.RejectionReason != "" {
		t.Fatalf("approve the policy: %v", d)
	}
	type policy struct {
		Version       int32
		Mode          string
		TimeoutMs     int32
		Maker, Status string
	}
	policies := func() []policy {
		return query[policy](e, `SELECT p.version, p.mode, p.timeout_ms, a.maker, a.status FROM hook_policies p JOIN approvals a USING (approval_id)
			WHERE p.type_code = $1 ORDER BY p.version`, coreapp.TypeDeposit)
	}
	if got := policies(); len(got) != 1 || got[0] != (policy{1, "fail_closed", 2000, maker, "approved"}) {
		t.Fatalf("policies: %v", got)
	}

	// The hook allows: it was asked once, with the command, and the Ledger
	// booked.
	in := deposit("100")
	posted := call(t, e.c.PostTransaction, in)
	if posted.RejectionReason != "" || posted.Balance.GetBooked() != "120" {
		t.Fatalf("an allowed deposit: %v", posted)
	}
	e.wantPostings("an allowed deposit", posted.TransactionId, "DEPOSIT: cash_clearing D 100, customer C 100")
	intent := query[struct{ ID string }](e, "SELECT intent_id::text FROM intents WHERE idempotency_key = $1", in.Meta.IdempotencyKey)[0].ID
	want := &portsv1.PreCommitRequest{
		DecisionKey: intent, CommandType: "PostTransaction", TypeCode: coreapp.TypeDeposit, AccountId: account, AssetCode: "EUR", Amount: "100",
		EndToEndRef: "E2E-1", CounterpartyName: "Alice Payer", ReferenceText: "invoice 7", Identifier: "L-1",
	}
	if h.count() != 1 || !proto.Equal(h.asked[0], want) || h.tenants[0] != e.tenant.String() {
		t.Fatalf("the hook was asked %v for tenants %v, want %v", h.asked, h.tenants, want)
	}
	e.wantDecision("allowed", in.Meta.IdempotencyKey, account, "PostTransaction", coreapp.TypeDeposit, maker, decision{"allowed", "", "", 1})
	// A replay is answered from the log.
	if again := call(t, e.c.PostTransaction, in); !proto.Equal(again, posted) || h.count() != 1 {
		t.Errorf("replay: %v, first %v; hook asked %d times", again, posted, h.count())
	}

	// A veto: rejected, recorded, and the Ledger is not called.
	h.set(veto)
	in = deposit("7")
	noLedger(func() {
		resp := call(t, e.c.PostTransaction, in)
		if resp.RejectionReason != "screening_vetoed" || resp.TransactionId != "" {
			t.Errorf("a vetoed deposit: %v", resp)
		}
		if again := call(t, e.c.PostTransaction, in); !proto.Equal(again, resp) || h.count() != 2 {
			t.Errorf("replay of a veto: %v, first %v; hook asked %d times", again, resp, h.count())
		}
	})
	e.wantDecision("vetoed", in.Meta.IdempotencyKey, account, "PostTransaction", coreapp.TypeDeposit, maker, decision{"vetoed", "sanctions_match", "CASE-1", 1})
	type logged struct {
		Outcome string
		Reason  *string
		Intent  string
	}
	if got := query[logged](e, `SELECT c.outcome, c.rejection_reason, i.status FROM command_log c JOIN intents i USING (intent_id)
		WHERE c.idempotency_key = $1`, in.Meta.IdempotencyKey); len(got) != 1 || got[0].Outcome != "rejected" || *got[0].Reason != "screening_vetoed" || got[0].Intent != "done" {
		t.Errorf("the vetoed command in the log: %v", got)
	}

	// The hook stalls under fail-closed: rejected after the policy's time.
	e.hookPolicy(coreapp.TypeDeposit, corev1.HookMode_HOOK_MODE_FAIL_CLOSED, 100)
	h.set(stall)
	in = deposit("8")
	noLedger(func() {
		start := time.Now()
		resp := call(t, e.c.PostTransaction, in)
		if resp.RejectionReason != "screening_unavailable" || time.Since(start) > 2*time.Second {
			t.Errorf("a deposit with a stalled hook, fail-closed: %v after %v", resp, time.Since(start))
		}
	})
	if got := query[decision](e, "SELECT outcome, '', reference, policy_version FROM hook_decisions WHERE idempotency_key = $1", in.Meta.IdempotencyKey); len(got) != 1 || got[0] != (decision{"failed_closed", "", "", 2}) {
		t.Errorf("the decision of a stalled hook, fail-closed: %v", got)
	}

	// Under fail-open the command goes on, and the decision says why.
	e.hookPolicy(coreapp.TypeDeposit, corev1.HookMode_HOOK_MODE_FAIL_OPEN, 100)
	if got := policies(); len(got) != 3 || got[2] != (policy{3, "fail_open", 100, maker, "approved"}) {
		t.Fatalf("policies: %v", got)
	}
	in = deposit("30")
	open := call(t, e.c.PostTransaction, in)
	if open.RejectionReason != "" || open.Balance.GetBooked() != "150" {
		t.Fatalf("a deposit with a stalled hook, fail-open: %v", open)
	}
	e.wantPostings("fail-open", open.TransactionId, "DEPOSIT: cash_clearing D 30, customer C 30")
	if got := query[decision](e, "SELECT outcome, '', reference, policy_version FROM hook_decisions WHERE idempotency_key = $1", in.Meta.IdempotencyKey); len(got) != 1 || got[0] != (decision{"failed_open", "", "", 3}) {
		t.Errorf("the decision of a stalled hook, fail-open: %v", got)
	}

	// Core loses the Ledger after the hook allowed. The recovery acts on the
	// stored decision: the hook, which would veto now, is not asked again.
	h.set(allow)
	before := h.count()
	in = deposit("5")
	e.link.fault.Store(loseRequest)
	if code := codeOf(e.c.PostTransaction, in); code != connect.CodeUnavailable {
		t.Fatalf("a deposit without the Ledger: %v", code)
	}
	e.link.fault.Store("")
	h.set(veto)
	e.recover(1)
	if resp := call(t, e.c.PostTransaction, in); resp.RejectionReason != "" || resp.Balance.GetBooked() != "155" || h.count() != before+1 {
		t.Errorf("the recovered deposit: %v; hook asked %d times, want %d", resp, h.count(), before+1)
	}

	// Off: nobody is asked.
	e.hookPolicy(coreapp.TypeDeposit, corev1.HookMode_HOOK_MODE_OFF, 0)
	before = h.count()
	if resp := call(t, e.c.PostTransaction, deposit("1")); resp.RejectionReason != "" || h.count() != before {
		t.Errorf("a deposit with the policy off: %v; hook asked %d times, want %d", resp, h.count(), before)
	}

	// A payment out is asked about when its hold is made.
	rail := e.service("gateway")
	e.hookPolicy(coreapp.TypeRailDebit, corev1.HookMode_HOOK_MODE_FAIL_CLOSED, 2000)
	hold := &corev1.CreateHoldRequest{
		Meta: e.meta(), AccountId: account, Amount: "40", TypeCode: coreapp.TypeRailDebit, Details: &corev1.PaymentDetails{CounterpartyName: "Bob Payee"},
	}
	noLedger(func() {
		if resp := call(t, rail.CreateHold, hold); resp.RejectionReason != "screening_vetoed" || resp.HoldId != "" {
			t.Errorf("a vetoed hold: %v", resp)
		}
	})
	e.wantDecision("vetoed hold", hold.Meta.IdempotencyKey, account, "CreateHold", coreapp.TypeRailDebit, "service:gateway", decision{"vetoed", "sanctions_match", "CASE-1", 1})
	if last := h.asked[h.count()-1]; last.CommandType != "CreateHold" || last.CounterpartyName != "Bob Payee" || last.Amount != "40" {
		t.Errorf("the hook was asked about the hold with %v", last)
	}
	h.set(allow)
	hold.Meta = e.meta()
	if resp := call(t, rail.CreateHold, hold); resp.RejectionReason != "" || resp.Balance.GetAvailable() != "116" {
		t.Errorf("an allowed hold: %v", resp)
	}
	// A hold of a type that could not capture it is refused.
	if resp := call(t, rail.CreateHold, &corev1.CreateHoldRequest{Meta: e.meta(), AccountId: account, Amount: "1", TypeCode: coreapp.TypeRailCredit}); resp.RejectionReason != "type_code_not_for_capture" {
		t.Errorf("a hold of a type that credits the customer: %v", resp)
	}
	// The vetoed and the stalled deposits booked nothing; the one hold is open.
	if b := e.balance(account); b.Booked != "156" || b.PendingDebit != "40" {
		t.Errorf("balance in the end: %v", b)
	}

	// The staff see each type code's policy as it is now, and the decisions.
	type shown struct {
		TypeCode  string
		Version   int32
		Mode      corev1.HookMode
		TimeoutMs int32
	}
	var policiesShown []shown
	for _, p := range call(t, e.c.ListHookPolicies, &corev1.ListHookPoliciesRequest{}).Policies {
		if p.ApprovalId == "" || p.SetAt == nil {
			t.Errorf("a policy without its approval: %v", p)
		}
		policiesShown = append(policiesShown, shown{p.TypeCode, p.Version, p.Mode, p.TimeoutMs})
	}
	if want := []shown{{coreapp.TypeDeposit, 4, corev1.HookMode_HOOK_MODE_OFF, 0}, {coreapp.TypeRailDebit, 1, corev1.HookMode_HOOK_MODE_FAIL_CLOSED, 2000}}; !slices.Equal(policiesShown, want) {
		t.Errorf("policies shown: %v, want %v", policiesShown, want)
	}
	outcomes := map[string]int{}
	for _, d := range call(t, e.c.ListHookDecisions, &corev1.ListHookDecisionsRequest{}).Decisions {
		if d.AccountId != account || d.IntentId == "" || d.DecidedAt == nil {
			t.Errorf("a decision shown: %v", d)
		}
		outcomes[d.CommandType+" "+d.TypeCode+" "+d.Outcome]++
	}
	if want := map[string]int{
		"PostTransaction DEPOSIT allowed": 2, "PostTransaction DEPOSIT vetoed": 1, "PostTransaction DEPOSIT failed_closed": 1,
		"PostTransaction DEPOSIT failed_open": 1, "CreateHold SIMRAIL_DEBIT vetoed": 1, "CreateHold SIMRAIL_DEBIT allowed": 1,
	}; !maps.Equal(outcomes, want) {
		t.Errorf("decisions shown: %v, want %v", outcomes, want)
	}
	if got := query[struct{ N int }](e, "SELECT count(*) FROM read_audit WHERE operation = 'ListHookDecisions' AND account_id = $1", account); got[0].N != 1 {
		t.Errorf("the decisions' account read %d times, want 1", got[0].N)
	}
	other := e.open()
	if got := call(t, e.c.ListHookDecisions, &corev1.ListHookDecisionsRequest{AccountId: other}).Decisions; len(got) != 0 {
		t.Errorf("decisions of an account the hook was never asked about: %v", got)
	}
	if code := codeOf(e.c.ListHookDecisions, &corev1.ListHookDecisionsRequest{AccountId: "x"}); code != connect.CodeInvalidArgument {
		t.Errorf("decisions of an account that is no id: %v", code)
	}
}

// Without a hook host a hooked command fails by its policy.
func TestPreCommitHookWithoutHost(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	e.hookPolicy(coreapp.TypeDeposit, corev1.HookMode_HOOK_MODE_FAIL_CLOSED, 100)
	if resp := call(t, e.c.PostTransaction, e.post(coreapp.TypeDeposit, account, "5")); resp.RejectionReason != "screening_unavailable" {
		t.Errorf("fail-closed without a host: %v", resp)
	}
	e.hookPolicy(coreapp.TypeDeposit, corev1.HookMode_HOOK_MODE_FAIL_OPEN, 100)
	if resp := call(t, e.c.PostTransaction, e.post(coreapp.TypeDeposit, account, "5")); resp.RejectionReason != "" {
		t.Errorf("fail-open without a host: %v", resp)
	}
	e.wantBooked(account, "5")
}

// Core asks the Gateway's hook host over mutual TLS, and the simulated
// screening vetoes a counterparty on its list.
func TestHookHost(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	e := newEnv(t, func(cfg *coreapp.Config) {
		// Core's certificate of the env's CA, as for the Ledger.
		core := mtls.DevFiles(filepath.Dir(cfg.ServiceTLS.CA), "core")
		cfg.HookURL, cfg.HookTLS = "https://"+addr, &core
	})
	files := mtls.DevFiles(e.certs, "gateway")
	var stderr bytes.Buffer
	cmd := exec.Command(gatewayBinary(t), "hooks", "-addr", addr, "-tls-ca", files.CA, "-tls-cert", files.Cert, "-tls-key", files.Key, "-deny", "Evil Corp, Other")
	cmd.Env = append(os.Environ(), "OTEL_EXPORTER_OTLP_ENDPOINT=")
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("the hook host's log:\n%s", stderr.String())
		}
	})
	eventually(t, "the hook host listening", func() bool {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})

	account := e.open()
	e.hookPolicy(coreapp.TypeRailCredit, corev1.HookMode_HOOK_MODE_FAIL_CLOSED, 5000)
	rail := e.service("gateway")
	credit := func(counterparty string) *corev1.PostTransactionRequest {
		req := e.post(coreapp.TypeRailCredit, account, "50")
		req.Details = &corev1.PaymentDetails{EndToEndRef: "E2E-1", CounterpartyName: counterparty}
		return req
	}
	in := credit(" evil corp ")
	if resp := call(t, rail.PostTransaction, in); resp.RejectionReason != "screening_vetoed" {
		t.Errorf("a payment from a denied name: %v", resp)
	}
	intent := query[struct{ ID string }](e, "SELECT intent_id::text FROM intents WHERE idempotency_key = $1", in.Meta.IdempotencyKey)[0].ID
	e.wantDecision("denied name", in.Meta.IdempotencyKey, account, "PostTransaction", coreapp.TypeRailCredit, "service:gateway",
		decision{"vetoed", "sanctions_match", "SIM-" + intent, 1})
	in = credit("Alice Payer")
	paid := call(t, rail.PostTransaction, in)
	if paid.RejectionReason != "" {
		t.Fatalf("a payment from another name: %v", paid)
	}
	e.wantPostings("payment in", paid.TransactionId, "SIMRAIL_CREDIT: customer C 50, simrail_settlement D 50")
	e.wantDecision("another name", in.Meta.IdempotencyKey, account, "PostTransaction", coreapp.TypeRailCredit, "service:gateway", decision{"allowed", "", "", 1})
	e.wantBooked(account, "50")

	// Only Core may ask.
	stranger := portsv1connect.NewHookServiceClient(tlsClient(t, e.certs, "stranger"), "https://"+addr, withTenant(&e.tenant))
	if code := codeOf(stranger.PreCommit, &portsv1.PreCommitRequest{DecisionKey: "k"}); code != connect.CodePermissionDenied {
		t.Errorf("a stranger asking the hook host: %v", code)
	}
}

// A veto under a policy that diverts (ch. 4): the money is at the bank, so
// it is booked to screening suspense and waits there as an item, which
// staff apply to the account or return.
func TestVetoDiverts(t *testing.T) {
	h := &hook{answer: veto}
	e := newEnv(t, withHook(t, h))
	account := e.open()
	rail := e.service("gateway")
	divert := coreapp.TypeRailSuspense + "SCREENING"
	policy := func(typeCode string, mode corev1.HookMode, timeoutMs int32, action corev1.VetoAction, divertTypeCode string) *corev1.SetHookPolicyRequest {
		return &corev1.SetHookPolicyRequest{Meta: e.meta(), TypeCode: typeCode, Mode: mode, TimeoutMs: timeoutMs, VetoAction: action, DivertTypeCode: divertTypeCode}
	}
	for name, req := range map[string]*corev1.SetHookPolicyRequest{
		"divert without a type code":    policy(coreapp.TypeRailCredit, corev1.HookMode_HOOK_MODE_FAIL_CLOSED, 100, corev1.VetoAction_VETO_ACTION_DIVERT, ""),
		"a type code without divert":    policy(coreapp.TypeRailCredit, corev1.HookMode_HOOK_MODE_FAIL_CLOSED, 100, corev1.VetoAction_VETO_ACTION_REJECT, divert),
		"divert for a hook that is off": policy(coreapp.TypeRailCredit, corev1.HookMode_HOOK_MODE_OFF, 0, corev1.VetoAction_VETO_ACTION_DIVERT, divert),
	} {
		if code := codeOf(e.c.SetHookPolicy, req); code != connect.CodeInvalidArgument {
			t.Errorf("a policy with %s: %v", name, code)
		}
	}
	set := func(divertTypeCode string) {
		t.Helper()
		resp := call(t, e.c.SetHookPolicy, policy(coreapp.TypeRailCredit, corev1.HookMode_HOOK_MODE_FAIL_CLOSED, 2000, corev1.VetoAction_VETO_ACTION_DIVERT, divertTypeCode))
		if d := e.decide(resp.ApprovalId); resp.RejectionReason != "" || d.RejectionReason != "" {
			t.Fatalf("set the policy: %v, %v", resp, d)
		}
	}
	credit := func(amount, ref string) *corev1.PostTransactionRequest {
		req := e.post(coreapp.TypeRailCredit, account, amount)
		req.Details = &corev1.PaymentDetails{EndToEndRef: ref, CounterpartyName: "Evil Corp", ReferenceText: "invoice", Identifier: "L-1"}
		return req
	}

	// A policy that diverts with a type code that has no rule takes no
	// payment at all: a veto would have nowhere to put the money.
	set("NO_SUCH_RULE")
	if resp := call(t, rail.PostTransaction, credit("50", "E2E-0")); resp.RejectionReason != "divert_type_code_unknown" || h.count() != 0 {
		t.Fatalf("a credit under a policy that cannot divert: %v, hook asked %d times", resp, h.count())
	}
	set(divert)
	if got := call(t, e.c.ListHookPolicies, &corev1.ListHookPoliciesRequest{}).Policies; len(got) != 1 ||
		got[0].VetoAction != corev1.VetoAction_VETO_ACTION_DIVERT || got[0].DivertTypeCode != divert {
		t.Errorf("the policy: %v", got)
	}

	// Vetoed: nothing on the account, the money in screening suspense, the
	// item open with the payment's details, and the answer names it. The
	// same key again is the same answer and books nothing more.
	in := credit("50", "E2E-1")
	resp := call(t, rail.PostTransaction, in)
	if resp.RejectionReason != "screening_diverted" || resp.SuspenseItemId == "" || resp.TransactionId == "" {
		t.Fatalf("a vetoed credit: %v", resp)
	}
	if again := call(t, rail.PostTransaction, in); again.SuspenseItemId != resp.SuspenseItemId || again.TransactionId != resp.TransactionId || h.count() != 1 {
		t.Errorf("the vetoed credit again: %v, want %v; hook asked %d times", again, resp, h.count())
	}
	e.wantPostings("the diversion", resp.TransactionId, "SIMRAIL_SUSPENSE_SCREENING: simrail_settlement D 50, suspense_screening C 50")
	e.wantBooked(account, "0")
	items := e.items("open")
	if len(items) != 1 || items[0].ItemId != resp.SuspenseItemId || items[0].Reason != corev1.SuspenseReason_SUSPENSE_REASON_SCREENING ||
		items[0].Amount != "50" || items[0].OpenedTransactionId != resp.TransactionId || items[0].Details.GetEndToEndRef() != "E2E-1" ||
		items[0].Details.GetCounterpartyName() != "Evil Corp" {
		t.Fatalf("open items: %v", items)
	}
	opened := &eventsv1.Event{Type: "suspense.item_opened", CorrelationId: "corr", CausationId: in.Meta.IdempotencyKey, Actor: "service:gateway", EntityId: items[0].EntityId}
	opened.Payload = &eventsv1.Event_SuspenseItemOpened{SuspenseItemOpened: &eventsv1.SuspenseItemOpened{
		ItemId: resp.SuspenseItemId, Reason: "screening", AssetId: items[0].AssetId, EntityId: items[0].EntityId, Amount: "50",
		TransactionId: resp.TransactionId, EndToEndRef: "E2E-1",
	}}
	e.wantEvents("the item", resp.SuspenseItemId, opened)
	e.control(0)
	type logged struct{ Outcome, RejectionReason string }
	if got := query[logged](e, "SELECT outcome, rejection_reason FROM command_log WHERE idempotency_key = $1", in.Meta.IdempotencyKey); len(got) != 1 ||
		got[0] != (logged{"rejected", "screening_diverted"}) {
		t.Errorf("the command's log: %v", got)
	}
	// No caller opens a screening item.
	if code := codeOf(rail.OpenSuspenseItem, &corev1.OpenSuspenseItemRequest{
		Meta: e.meta(), Reason: corev1.SuspenseReason_SUSPENSE_REASON_SCREENING, TypeCode: divert, AssetCode: "EUR", EntityCode: coreapp.EntityMain, Amount: "1",
		Details: &corev1.PaymentDetails{EndToEndRef: "E2E-9"},
	}); code != connect.CodeInvalidArgument {
		t.Errorf("OpenSuspenseItem with the reason screening: %v", code)
	}

	// The case decides: one item is applied to the account, the next goes
	// back where it came from.
	if d := e.decide(e.clear(resp.SuspenseItemId, account).ApprovalId); d.RejectionReason != "" {
		t.Fatalf("apply the item: %v", d)
	}
	e.wantBooked(account, "50")
	second := call(t, rail.PostTransaction, credit("20", "E2E-2"))
	if d := e.decide(e.clear(second.SuspenseItemId, "").ApprovalId); second.SuspenseItemId == "" || d.RejectionReason != "" {
		t.Fatalf("return the second item: %v, %v", second, d)
	}
	e.wantBooked(account, "50")
	e.wantInternal(map[string]string{"simrail_settlement": "-50", "suspense_screening": "0"})
	e.control(0)

	// A hook that allows books on the account as before.
	h.set(allow)
	if paid := call(t, rail.PostTransaction, credit("5", "E2E-3")); paid.RejectionReason != "" || paid.SuspenseItemId != "" {
		t.Errorf("an allowed credit under the policy: %v", paid)
	}
	e.wantBooked(account, "55")
}
