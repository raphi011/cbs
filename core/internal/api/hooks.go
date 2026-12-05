package api

import (
	"context"
	"strconv"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	portsv1 "github.com/raphi011/cbs/api/gen/cbs/ports/v1"
	"github.com/raphi011/cbs/core/internal/accounts"
	"github.com/raphi011/cbs/core/internal/assets"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/hooks"
	"github.com/raphi011/cbs/core/internal/intents"
	"github.com/raphi011/cbs/core/internal/postingrules"
	"github.com/raphi011/cbs/core/internal/suspense"
	"github.com/raphi011/cbs/platform/id"
)

// Pre-commit hooks (ch. 4). A command whose type code has a policy carries
// the hook's request on its intent. complete asks the hook before the
// Ledger and stores the decision first, so a veto reaches no Ledger call
// and a command that is completed twice is decided once.

var hookModes = map[corev1.HookMode]string{
	corev1.HookMode_HOOK_MODE_FAIL_CLOSED: hooks.FailClosed,
	corev1.HookMode_HOOK_MODE_FAIL_OPEN:   hooks.FailOpen,
	corev1.HookMode_HOOK_MODE_OFF:         hooks.Off,
}

// The rejections of a command the hook stopped.
const (
	screeningVetoed      = "screening_vetoed"
	screeningUnavailable = "screening_unavailable"
	// Vetoed under a policy that diverts: the money is in suspense.
	screeningDiverted = "screening_diverted"
)

// refused is the Ledger's answer to a hooked command as it would refuse
// one, by what the intent executes. A command the hook stopped is recorded
// with it, as a refusal of the Ledger is: the Ledger itself is never asked.
var refused = map[string]func(rejection string) proto.Message{
	"PostTransaction": func(r string) proto.Message { return &ledgerv1.PostTransactionResponse{RejectionReason: r} },
	"CreateHold":      func(r string) proto.Message { return &ledgerv1.CreateHoldResponse{RejectionReason: r} },
}

func (s *Service) SetHookPolicy(ctx context.Context, req *connect.Request[corev1.SetHookPolicyRequest]) (*connect.Response[corev1.SetHookPolicyResponse], error) {
	m := req.Msg
	if err := text("type_code", m.GetTypeCode()); err != nil {
		return nil, err
	}
	mode, ok := hookModes[m.GetMode()]
	switch {
	case !ok:
		return nil, invalid("mode: must be set")
	case mode == hooks.Off && m.GetTimeoutMs() != 0:
		return nil, invalid("timeout_ms: must be 0 with HOOK_MODE_OFF")
	case mode != hooks.Off && (m.GetTimeoutMs() < 1 || m.GetTimeoutMs() > hooks.MaxTimeoutMs):
		return nil, invalid("timeout_ms: must be 1 to %d", hooks.MaxTimeoutMs)
	}
	switch divert := m.GetVetoAction() == corev1.VetoAction_VETO_ACTION_DIVERT; {
	case divert && mode == hooks.Off:
		return nil, invalid("veto_action: a hook that is off diverts nothing")
	case divert:
		if err := text("divert_type_code", m.GetDivertTypeCode()); err != nil {
			return nil, err
		}
	case m.GetDivertTypeCode() != "":
		return nil, invalid("divert_type_code: only with VETO_ACTION_DIVERT")
	}
	resp := &corev1.SetHookPolicyResponse{}
	hash := commandlog.Hash("SetHookPolicy", m.GetTypeCode(), mode, strconv.Itoa(int(m.GetTimeoutMs())), m.GetDivertTypeCode())
	err := s.request(ctx, req, m.GetMeta(), hash, resp, nil,
		&corev1.PendingCommand{Command: &corev1.PendingCommand_SetHookPolicy{SetHookPolicy: m}},
		func(rejection, approvalID string) { resp.RejectionReason, resp.ApprovalId = rejection, approvalID })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) ListHookPolicies(ctx context.Context, _ *connect.Request[corev1.ListHookPoliciesRequest]) (*connect.Response[corev1.ListHookPoliciesResponse], error) {
	out := &corev1.ListHookPoliciesResponse{}
	err := s.inTx(ctx, func(tx pgx.Tx, _ id.ID) error {
		policies, err := hooks.Policies(ctx, tx)
		for _, p := range policies {
			policy := &corev1.HookPolicy{
				TypeCode: p.TypeCode, Version: p.Version, Mode: hookModeOf(p.Mode), TimeoutMs: p.TimeoutMs,
				ApprovalId: p.ApprovalID.String(), SetAt: timestamppb.New(p.SetAt.Time), VetoAction: corev1.VetoAction_VETO_ACTION_REJECT,
			}
			if p.DivertTypeCode != nil {
				policy.VetoAction, policy.DivertTypeCode = corev1.VetoAction_VETO_ACTION_DIVERT, *p.DivertTypeCode
			}
			out.Policies = append(out.Policies, policy)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

func hookModeOf(mode string) corev1.HookMode {
	for m, name := range hookModes {
		if name == mode {
			return m
		}
	}
	return corev1.HookMode_HOOK_MODE_UNSPECIFIED
}

// ListHookDecisions shows the accounts of the decisions, and records that
// the caller saw them.
func (s *Service) ListHookDecisions(ctx context.Context, req *connect.Request[corev1.ListHookDecisionsRequest]) (*connect.Response[corev1.ListHookDecisionsResponse], error) {
	var accountID *id.ID
	if a := req.Msg.GetAccountId(); a != "" {
		parsed, err := parseID("account_id", a)
		if err != nil {
			return nil, err
		}
		accountID = &parsed
	}
	out := &corev1.ListHookDecisionsResponse{}
	err := s.inTx(ctx, func(tx pgx.Tx, tenantID id.ID) error {
		of, err := scope(ctx, tx, "")
		if err != nil {
			return err
		}
		decisions, err := hooks.Decisions(ctx, tx, accountID, of)
		if err != nil {
			return err
		}
		read := map[id.ID]bool{}
		for _, d := range decisions {
			item := &corev1.HookDecision{
				IntentId: d.IntentID.String(), IdempotencyKey: d.IdempotencyKey, CommandType: d.CommandType, TypeCode: d.TypeCode,
				PolicyVersion: d.PolicyVersion, Outcome: d.Outcome, Reason: d.Reason, Reference: d.Reference,
				DecidedAt: timestamppb.New(d.DecidedAt.Time),
			}
			// A hooked command is on an account.
			if d.AccountID != nil {
				item.AccountId = d.AccountID.String()
				if !read[*d.AccountID] {
					read[*d.AccountID] = true
					if err := s.read(ctx, tx, tenantID, "ListHookDecisions", *d.AccountID); err != nil {
						return err
					}
				}
			}
			out.Decisions = append(out.Decisions, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

// hooked gives a prepared command the hook of its type code, if the type
// has one: what the hook will be asked, and the policy as it is now. Under
// a policy that diverts, also the Ledger request that books the money to
// screening suspense, with the id of the item it will open: decided here,
// so that a retry after the veto sends the same request.
func (s *Service) hooked(ctx context.Context, tx pgx.Tx, p *prepared, commandType, typeCode string, a accounts.Account, amount string, d *corev1.PaymentDetails) error {
	if p.rejection != "" || p.ledgerRequest == nil {
		return nil
	}
	policy, found, err := hooks.Current(ctx, tx, typeCode)
	if err != nil || !found {
		return err
	}
	assetCode, err := assets.Code(ctx, tx, a.AssetID)
	if err != nil {
		return err
	}
	if original, ok := p.ledgerRequest.(*ledgerv1.PostTransactionRequest); ok && policy.DivertTypeCode != nil {
		on := &suspenseLeg{suspense.AccountCode(suspense.Screening), postingrules.Credit}
		postings, rejection, err := legs(ctx, tx, *policy.DivertTypeCode, a.AssetID, a.EntityID, nil, on, amount, "")
		if err != nil {
			return err
		}
		if rejection != "" {
			// Not taken at all: a veto would have nowhere to put the money.
			p.rejection, p.ledgerRequest = "divert_"+rejection, nil
			return nil
		}
		meta := metadata(d)
		meta[MetaSuspenseItem] = id.New(s.clock).String()
		p.divertRequest = &ledgerv1.PostTransactionRequest{Meta: original.GetMeta(), TypeCode: *policy.DivertTypeCode, Postings: postings, Metadata: meta}
	}
	p.hookPolicy = &policy.Version
	p.hookRequest = &portsv1.PreCommitRequest{
		CommandType: commandType, TypeCode: typeCode, AccountId: a.AccountID.String(), AssetCode: assetCode, Amount: amount,
		EndToEndRef: d.GetEndToEndRef(), AnswersRef: d.GetAnswersRef(), CounterpartyName: d.GetCounterpartyName(),
		ReferenceText: d.GetReferenceText(), Identifier: d.GetIdentifier(),
	}
	return nil
}

// screen asks the hook of an intent that has one, and returns the rejection
// of a command the hook stops. The decision is stored before anyone acts on
// it, and the first one stored stands: a replay or the recovery that
// completes the same intent reads it and asks no more.
//
// The policy's time runs inside ctx. A caller that gives up sooner fails
// here, with nothing stored: the intent stays pending and is asked again.
func (s *Service) screen(ctx context.Context, in intents.Intent) (rejection string, err error) {
	var req portsv1.PreCommitRequest
	if err := proto.Unmarshal(in.HookRequest, &req); err != nil {
		return "", err
	}
	req.DecisionKey = in.IntentID.String()
	var decision hooks.Decision
	var policy hooks.Policy
	var found bool
	err = s.router.InTx(ctx, func(tx pgx.Tx) (err error) {
		if decision, found, err = hooks.Decided(ctx, tx, in.IntentID); err != nil || found {
			return err
		}
		policy, err = hooks.Get(ctx, tx, req.GetTypeCode(), *in.HookPolicyVersion)
		return err
	})
	if err != nil {
		return "", err
	}
	if !found {
		outcome, reason, reference := hooks.Ask(ctx, s.hooks, policy, &req)
		err = s.router.InTx(ctx, func(tx pgx.Tx) (err error) {
			if err := commandlog.Lock(ctx, tx, in.TenantID, in.IdempotencyKey); err != nil {
				return err
			}
			if decision, found, err = hooks.Decided(ctx, tx, in.IntentID); err != nil || found {
				return err
			}
			decision = hooks.Decision{
				TenantID: in.TenantID, IntentID: in.IntentID, IdempotencyKey: in.IdempotencyKey, TypeCode: policy.TypeCode,
				PolicyVersion: policy.Version, Outcome: outcome, Reason: reason, Reference: reference,
				DecidedAt: pgtype.Timestamptz{Time: s.clock.Now(), Valid: true},
			}
			if err := hooks.Record(ctx, tx, decision); err != nil {
				return err
			}
			// A hooked command is on an account.
			return s.emitAccount(ctx, tx, in.TenantID, *in.AccountID, originOf(in), func(e *eventsv1.Event) {
				e.Payload = &eventsv1.Event_ScreeningDecisionRecorded{ScreeningDecisionRecorded: &eventsv1.ScreeningDecisionRecorded{
					AccountId: in.AccountID.String(), CommandType: req.GetCommandType(), TypeCode: req.GetTypeCode(),
					Outcome: outcome, Reason: reason, Reference: reference,
				}}
			})
		})
		if err != nil {
			return "", err
		}
	}
	switch decision.Outcome {
	case hooks.Vetoed:
		return screeningVetoed, nil
	case hooks.FailedClosed:
		return screeningUnavailable, nil
	}
	return "", nil
}
