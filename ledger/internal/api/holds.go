package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/ledger/internal/accounts"
	"github.com/raphi011/cbs/ledger/internal/holds"
	"github.com/raphi011/cbs/ledger/internal/posting"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

// The commands on accounts and holds. Each answers a refusal that depends on
// the state of the account or hold with rejection_reason, recorded under the
// idempotency key like PostTransaction's.

func toHold(h store.OpenHold, open bool) *ledgerv1.Hold {
	out := &ledgerv1.Hold{
		HoldId:      h.HoldID.String(),
		AccountId:   h.AccountID.String(),
		Kind:        ledgerv1.HoldKind(ledgerv1.HoldKind_value["HOLD_KIND_"+strings.ToUpper(h.HoldKind)]),
		Amount:      h.Amount.String(),
		Rank:        h.Rank,
		Reason:      deref(h.Reason),
		ExternalRef: deref(h.ExternalRef),
		Open:        open,
	}
	if h.ExpiresAt.Valid {
		out.ExpiresAt = timestamppb.New(h.ExpiresAt.Time)
	}
	return out
}

func (s *service) holdMeta(tenantID id.ID, header http.Header, meta *ledgerv1.CommandMeta) holds.Meta {
	return holds.Meta{
		TenantID:      tenantID,
		Actor:         meta.GetActor(),
		CorrelationID: optional(meta.GetCorrelationId()),
		CausationID:   optional(meta.GetCausationId()),
		Traceparent:   optional(header.Get("Traceparent")),
		At:            s.clock.Now(),
	}
}

func (s *service) SetAccountConstraints(ctx context.Context, req *connect.Request[ledgerv1.SetAccountConstraintsRequest]) (*connect.Response[ledgerv1.SetAccountConstraintsResponse], error) {
	m := req.Msg
	in := accounts.Constraints{BlockDebits: m.GetBlockDebits(), BlockCredits: m.GetBlockCredits()}
	var err error
	if in.AccountID, err = parseID("account_id", m.GetAccountId()); err != nil {
		return nil, err
	}
	if in.CreditLimit, err = parseFloor("credit_limit", m.GetCreditLimit()); err != nil {
		return nil, err
	}
	flag := func(b bool) int64 {
		if b {
			return 1
		}
		return 0
	}
	hash := requestHash("SetAccountConstraints").ID(in.AccountID).Int(flag(in.BlockDebits)).Int(flag(in.BlockCredits)).
		Int(flag(m.GetTypeCodeAllowlist() != nil))
	if list := m.GetTypeCodeAllowlist(); list != nil {
		in.Allowlist = []string{} // present and empty allows no type code
		hash.Int(int64(len(list.GetTypeCodes())))
		for _, code := range list.GetTypeCodes() {
			if code == "" {
				return nil, invalid("type_code_allowlist: a type code must not be empty")
			}
			in.Allowlist = append(in.Allowlist, code)
			hash.Str(code)
		}
	}
	hash.Str(m.GetCreditLimit())
	if m.GetSweepHoldId() != "" {
		holdID, err := parseID("sweep_hold_id", m.GetSweepHoldId())
		if err != nil {
			return nil, err
		}
		in.SweepHoldID = &holdID
	}
	hash.OptID(in.SweepHoldID)
	var sweep *holds.CreateInput
	if o := m.GetOpenSweepHold(); o != nil {
		kind := strings.ToLower(strings.TrimPrefix(o.GetKind().String(), "HOLD_KIND_"))
		switch {
		case in.SweepHoldID != nil || m.GetReleaseSweepHold():
			return nil, invalid("open_sweep_hold: not together with sweep_hold_id or release_sweep_hold")
		case kind != "earmark" && kind != "seizure" && kind != "collateral":
			return nil, invalid("open_sweep_hold.kind: must be earmark, seizure or collateral")
		}
		sweep = &holds.CreateInput{AccountID: in.AccountID, Kind: kind, Reason: optional(o.GetReason()), ExternalRef: optional(o.GetExternalRef())}
		hash.Str("open").Str(kind).Str(o.GetReason()).Str(o.GetExternalRef())
	}
	hash.Int(flag(m.GetReleaseSweepHold()))

	resp := &ledgerv1.SetAccountConstraintsResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "SetAccountConstraints", hash, resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			res, opened, err := holds.Constrain(ctx, q, s.holdMeta(tenantID, req.Header(), m.GetMeta()), in, sweep, m.GetReleaseSweepHold())
			if err != nil || res.Rejection != "" {
				resp.RejectionReason = res.Rejection
				return outcome{rejection: res.Rejection}, err
			}
			resp.Balance = toBalance(res.Balance)
			if opened != nil {
				resp.SweepHold = toHold(*opened, true)
			}
			return outcome{}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) CloseAccount(ctx context.Context, req *connect.Request[ledgerv1.CloseAccountRequest]) (*connect.Response[ledgerv1.CloseAccountResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.CloseAccountResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "CloseAccount", requestHash("CloseAccount").ID(accountID), resp,
		func(q *store.Queries, _ id.ID) (outcome, error) {
			res, err := accounts.Close(ctx, q, accountID)
			if err != nil || res.Rejection != "" {
				resp.RejectionReason = res.Rejection
				return outcome{rejection: res.Rejection}, err
			}
			resp.Balance = toBalance(res.Balance)
			return outcome{}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// holdOutcome fills the three response fields the hold commands share.
func holdOutcome(accountID id.ID, res holds.Result, rejection *string, hold **ledgerv1.Hold, balance **ledgerv1.Balance) outcome {
	if res.Rejection != "" {
		*rejection = res.Rejection
		return outcome{rejection: res.Rejection, rejectedBy: &accountID}
	}
	*hold, *balance = toHold(res.Hold, res.Open), toBalance(res.Balance)
	return outcome{holdID: &res.Hold.HoldID}
}

func (s *service) CreateHold(ctx context.Context, req *connect.Request[ledgerv1.CreateHoldRequest]) (*connect.Response[ledgerv1.CreateHoldResponse], error) {
	m := req.Msg
	in := holds.CreateInput{Rank: m.Rank, Reason: optional(m.GetReason()), ExternalRef: optional(m.GetExternalRef())}
	var err error
	if in.AccountID, err = parseID("account_id", m.GetAccountId()); err != nil {
		return nil, err
	}
	if in.Kind, err = enumText("kind", "HOLD_KIND_", m.GetKind()); err != nil {
		return nil, err
	}
	if in.Amount, err = parseAmount("amount", m.GetAmount()); err != nil {
		return nil, err
	}
	if in.Amount.Sign() < 0 {
		return nil, invalid("amount: must not be negative")
	}
	if in.MinAvailable, err = parseFloor("min_available", m.GetMinAvailable()); err != nil {
		return nil, err
	}
	expires := ""
	if m.GetExpiresAt() != nil {
		if m.GetExpiresAt().CheckValid() != nil || in.Kind != holds.Authorisation {
			return nil, invalid("expires_at: a valid time, and only on an authorisation")
		}
		t := m.GetExpiresAt().AsTime().Truncate(time.Microsecond) // what the database stores
		in.ExpiresAt = &t
		expires = t.Format(time.RFC3339Nano)
	}
	hash := requestHash("CreateHold").ID(in.AccountID).Str(in.Kind).Str(m.GetAmount()).Str(m.GetMinAvailable()).Str(expires)
	if m.Rank != nil {
		hash.Int(1).Int(int64(*m.Rank))
	} else {
		hash.Int(0)
	}
	hash.Str(m.GetReason()).Str(m.GetExternalRef())

	resp := &ledgerv1.CreateHoldResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "CreateHold", hash, resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			res, err := holds.Create(ctx, q, s.holdMeta(tenantID, req.Header(), m.GetMeta()), in)
			return holdOutcome(in.AccountID, res, &resp.RejectionReason, &resp.Hold, &resp.Balance), err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) AdjustHold(ctx context.Context, req *connect.Request[ledgerv1.AdjustHoldRequest]) (*connect.Response[ledgerv1.AdjustHoldResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	holdID, err := parseID("hold_id", m.GetHoldId())
	if err != nil {
		return nil, err
	}
	amount, err := parseAmount("amount", m.GetAmount())
	if err != nil {
		return nil, err
	}
	if amount.Sign() < 0 {
		return nil, invalid("amount: must not be negative")
	}
	minAvailable, err := parseFloor("min_available", m.GetMinAvailable())
	if err != nil {
		return nil, err
	}
	hash := requestHash("AdjustHold").ID(accountID).ID(holdID).Str(m.GetAmount()).Str(m.GetMinAvailable())
	resp := &ledgerv1.AdjustHoldResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "AdjustHold", hash, resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			res, err := holds.Adjust(ctx, q, s.holdMeta(tenantID, req.Header(), m.GetMeta()), accountID, holdID, amount, minAvailable)
			return holdOutcome(accountID, res, &resp.RejectionReason, &resp.Hold, &resp.Balance), err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) ReleaseHold(ctx context.Context, req *connect.Request[ledgerv1.ReleaseHoldRequest]) (*connect.Response[ledgerv1.ReleaseHoldResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	holdID, err := parseID("hold_id", m.GetHoldId())
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.ReleaseHoldResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "ReleaseHold", requestHash("ReleaseHold").ID(accountID).ID(holdID), resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			res, err := holds.Release(ctx, q, s.holdMeta(tenantID, req.Header(), m.GetMeta()), accountID, holdID)
			return holdOutcome(accountID, res, &resp.RejectionReason, &resp.Hold, &resp.Balance), err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) CaptureHold(ctx context.Context, req *connect.Request[ledgerv1.CaptureHoldRequest]) (*connect.Response[ledgerv1.CaptureHoldResponse], error) {
	m := req.Msg
	capture := &posting.Capture{Release: m.GetRemainder() == ledgerv1.Remainder_REMAINDER_RELEASE}
	var err error
	if capture.AccountID, err = parseID("account_id", m.GetAccountId()); err != nil {
		return nil, err
	}
	if capture.HoldID, err = parseID("hold_id", m.GetHoldId()); err != nil {
		return nil, err
	}
	if capture.Amount, err = parseAmount("amount", m.GetAmount()); err != nil {
		return nil, err
	}
	if capture.Amount.Sign() <= 0 {
		return nil, invalid("amount: must be greater than 0")
	}
	remainder, err := enumText("remainder", "REMAINDER_", m.GetRemainder())
	if err != nil {
		return nil, err
	}
	if m.GetTypeCode() == "" {
		return nil, invalid("type_code: must be set")
	}
	in := postingInput(req.Header(), m.GetMeta(), m.GetTypeCode())
	in.Metadata, in.Capture = m.GetMetadata(), capture
	hash := requestHash("CaptureHold").ID(capture.AccountID).ID(capture.HoldID).Str(m.GetAmount()).Str(remainder).Str(m.GetTypeCode())
	if in.Postings, err = parsePostings(m.GetPostings(), hash); err != nil {
		return nil, err
	}
	hashMetadata(hash, m.GetMetadata())
	// Which side the hold's kind captures on is known under the balance
	// lock only (posting.Post); a request that fits neither is refused here.
	var debited, credited money.Amount
	for _, p := range in.Postings {
		switch {
		case p.AccountID != capture.AccountID:
		case p.Direction == posting.Debit:
			debited = debited.Add(p.Amount)
		default:
			credited = credited.Add(p.Amount)
		}
	}
	if !debited.Equal(capture.Amount) && !credited.Equal(capture.Amount) {
		return nil, invalid("postings: the debits on the held account, or the credits for an incoming hold, must add up to amount")
	}

	resp := &ledgerv1.CaptureHoldResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "CaptureHold", hash, resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			in.TenantID = tenantID
			res, err := posting.Post(ctx, q, s.clock, in)
			if err != nil {
				return outcome{}, err
			}
			if res.Rejection != "" {
				resp.RejectionReason = res.Rejection
				return outcome{rejection: res.Rejection, rejectedBy: res.RejectedBy}, nil
			}
			resp.TransactionId = res.TransactionID.String()
			resp.BookedAt = timestamppb.New(res.BookedAt)
			resp.Postings = toPostings(res.Postings)
			resp.Balances = toBalances(res.Balances)
			resp.Hold = toHold(res.Hold, res.HoldOpen)
			return outcome{transactionID: &res.TransactionID, holdID: &capture.HoldID}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}
