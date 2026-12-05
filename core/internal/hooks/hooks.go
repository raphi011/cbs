// Package hooks holds the pre-commit hook of each transaction type: the
// policy the tenant set for it, and what the hook decided about each
// command. Core asks the hook between the intent and the Ledger call; a
// hook that does not answer in the policy's time is a decision too, the one
// the policy names.
package hooks

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	portsv1 "github.com/raphi011/cbs/api/gen/cbs/ports/v1"
	"github.com/raphi011/cbs/api/gen/cbs/ports/v1/portsv1connect"
	"github.com/raphi011/cbs/core/internal/hooks/store"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/telemetry"
	"github.com/raphi011/cbs/platform/tenant"
)

type (
	Policy   = store.HookPolicy
	Decision = store.HookDecision
	// Listed is a decision with the command and account of its intent.
	Listed = store.DecisionsRow
)

// The modes of a policy.
const (
	FailClosed = "fail_closed"
	FailOpen   = "fail_open"
	Off        = "off"

	// What a veto does: the command is rejected, or its money is booked to
	// screening suspense.
	Reject = "reject"
	Divert = "divert"
)

// The outcomes of a decision. The first two are the hook's answer, the
// other two the policy's when there was none.
const (
	Allowed      = "allowed"
	Vetoed       = "vetoed"
	FailedOpen   = "failed_open"
	FailedClosed = "failed_closed"
)

// MaxTimeoutMs bounds how long a policy lets a command wait for the hook.
const MaxTimeoutMs = 10_000

// maxText is what Core keeps of the hook's reason and reference.
const maxText = 255

// NewClient is Core's client of the hook host. Every call carries the
// tenant of its context and has a span.
func NewClient(httpClient connect.HTTPClient, baseURL string) portsv1connect.HookServiceClient {
	withTenant := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			tenantID, ok := tenant.From(ctx)
			if !ok {
				return nil, connect.NewError(connect.CodeUnauthenticated, tenant.ErrNoTenant)
			}
			req.Header().Set(tenant.Header, tenantID.String())
			return next(ctx, req)
		}
	})
	return portsv1connect.NewHookServiceClient(httpClient, baseURL, connect.WithInterceptors(telemetry.Interceptor(), withTenant))
}

// Current returns the policy that applies to a type code now. found is
// false for a type code without a hook: never set, or set to off.
func Current(ctx context.Context, db store.DBTX, typeCode string) (p Policy, found bool, err error) {
	p, err = store.New(db).Current(ctx, typeCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, false, nil
	}
	return p, err == nil && p.Mode != Off, err
}

func Get(ctx context.Context, db store.DBTX, typeCode string, version int32) (Policy, error) {
	return store.New(db).Get(ctx, store.GetParams{TypeCode: typeCode, Version: version})
}

// Policies returns the policy of every type code that has one, off included.
func Policies(ctx context.Context, db store.DBTX) ([]Policy, error) {
	return store.New(db).Policies(ctx)
}

// Decisions returns the newest decisions, of one account if accountID is set.
func Decisions(ctx context.Context, db store.DBTX, accountID *id.ID, entities []id.ID) ([]Listed, error) {
	return store.New(db).Decisions(ctx, store.DecisionsParams{AccountID: accountID, Entities: entities})
}

// Set makes a new version the policy of the type code. approvalID is the
// approval of the change.
// divertTypeCode is empty unless the veto action is Divert.
func Set(ctx context.Context, db store.DBTX, tenantID id.ID, typeCode, mode string, timeoutMs int32, divertTypeCode string, approvalID id.ID, at time.Time) error {
	action, divert := Reject, (*string)(nil)
	if divertTypeCode != "" {
		action, divert = Divert, &divertTypeCode
	}
	return store.New(db).Set(ctx, store.SetParams{
		TenantID: tenantID, TypeCode: typeCode, Mode: mode, TimeoutMs: timeoutMs, VetoAction: action, DivertTypeCode: divert, ApprovalID: approvalID,
		SetAt: pgtype.Timestamptz{Time: at, Valid: true},
	})
}

// Decided returns the decision about an intent, if there is one.
func Decided(ctx context.Context, db store.DBTX, intentID id.ID) (d Decision, found bool, err error) {
	d, err = store.New(db).Decided(ctx, intentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, false, nil
	}
	return d, err == nil, err
}

func Record(ctx context.Context, db store.DBTX, d Decision) error {
	return store.New(db).Record(ctx, store.RecordParams(d))
}

// Ask asks the hook about a command and waits as long as the policy says.
// Anything but an answer within that time (no host, an error, a verdict
// that is none) has the outcome of the policy's mode, with the failure as
// its reason.
func Ask(ctx context.Context, client portsv1connect.HookServiceClient, p Policy, req *portsv1.PreCommitRequest) (outcome, reason, reference string) {
	failed := func(why string) (string, string, string) {
		if p.Mode == FailOpen {
			return FailedOpen, clip(why), ""
		}
		return FailedClosed, clip(why), ""
	}
	if client == nil {
		return failed("no hook host is configured")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(p.TimeoutMs)*time.Millisecond)
	defer cancel()
	resp, err := client.PreCommit(ctx, connect.NewRequest(req))
	if err != nil {
		return failed(err.Error())
	}
	switch resp.Msg.GetVerdict() {
	case portsv1.Verdict_VERDICT_ALLOW:
		return Allowed, clip(resp.Msg.GetReason()), clip(resp.Msg.GetReference())
	case portsv1.Verdict_VERDICT_VETO:
		return Vetoed, clip(resp.Msg.GetReason()), clip(resp.Msg.GetReference())
	}
	return failed("the hook answered without a verdict")
}

// clip keeps the start of a text of the hook: valid UTF-8 without NUL, as
// the database takes it.
func clip(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r != 0 {
			out = append(out, r)
		}
	}
	for len(string(out)) > maxText {
		out = out[:len(out)-1]
	}
	return string(out)
}
