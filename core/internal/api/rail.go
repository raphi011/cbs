package api

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/core/internal/accounts"
	"github.com/raphi011/cbs/core/internal/assets"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/entities"
	"github.com/raphi011/cbs/core/internal/intents"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

// What a rail drives Core with besides PostTransaction: holds, and
// transactions between the tenant's own accounts. Core knows no rail; the
// type codes and their rules are the tenant's data.

// The metadata fields of a transaction at the Ledger. The bootstrap defines
// them; a field the Ledger does not have would fail the command for good.
const (
	MetaEndToEndRef      = "end_to_end_ref"
	MetaAnswersRef       = "answers_ref"
	MetaCounterpartyName = "counterparty_name" // personal
	MetaReferenceText    = "reference_text"    // personal
	MetaIdentifier       = "identifier"        // personal
	MetaSuspenseItem     = "suspense_item_id"
)

// detailFields are the details in a fixed order, for a request hash.
func detailFields(d *corev1.PaymentDetails) []string {
	return []string{d.GetEndToEndRef(), d.GetAnswersRef(), d.GetCounterpartyName(), d.GetReferenceText(), d.GetIdentifier()}
}

// hashWith is the request hash of a command with details.
func hashWith(d *corev1.PaymentDetails, commandType string, fields ...string) []byte {
	return commandlog.Hash(commandType, append(fields, detailFields(d)...)...)
}

// metadata is the details as the Ledger stores them: the fields that are set.
func metadata(d *corev1.PaymentDetails) map[string]string {
	out := map[string]string{}
	for i, field := range []string{MetaEndToEndRef, MetaAnswersRef, MetaCounterpartyName, MetaReferenceText, MetaIdentifier} {
		if v := detailFields(d)[i]; v != "" {
			out[field] = v
		}
	}
	return out
}

// booking checks what every command that books a type code with details
// checks first: that the caller may book the code, and that the details are
// text the Ledger takes.
func booking(ctx context.Context, typeCode string, d *corev1.PaymentDetails) error {
	if typeCode == "" {
		return invalid("type_code: must be set")
	}
	if !authz.From(ctx).MayBook(typeCode) {
		return connect.NewError(connect.CodePermissionDenied, errors.New("the caller may not book this type code"))
	}
	for _, v := range detailFields(d) {
		if len(v) > maxKeyLen || strings.ContainsRune(v, 0) {
			return invalid("details: a field has at most %d bytes and no NUL", maxKeyLen)
		}
	}
	return nil
}

func positive(field, amount string) error {
	if a, err := money.Parse(amount); err != nil || a.Sign() <= 0 {
		return invalid("%s: must be an integer greater than 0 in canonical form", field)
	}
	return nil
}

func date(field, s string) error {
	if s == "" {
		return nil
	}
	if _, err := time.Parse(time.DateOnly, s); err != nil {
		return invalid("%s: not a date in the form YYYY-MM-DD", field)
	}
	return nil
}

// held reads the account of a hold command. rejection is set for an account
// Core does not have or that is not in one of the statuses.
func held(ctx context.Context, tx pgx.Tx, accountID id.ID, statuses ...string) (a accounts.Account, rejection string, err error) {
	a, err = accounts.Get(ctx, tx, accountID)
	switch {
	case errors.Is(err, accounts.ErrNotFound):
		return a, "account_not_found", nil
	case err != nil:
		return a, "", err
	}
	if slices.Contains(statuses, a.Status) {
		return a, "", nil
	}
	if a.Status == accounts.StatusClosed {
		return a, "account_closed", nil
	}
	return a, "account_not_active", nil
}

// captures builds the postings of a capture on the account: those of the
// type code, whose rule must debit the customer. A hold checks its type
// with it.
func captures(ctx context.Context, tx pgx.Tx, a accounts.Account, typeCode, amount string) (postings []*ledgerv1.PostingInput, rejection string, err error) {
	if reserved(typeCode) {
		return nil, "type_code_reserved", nil
	}
	postings, rejection, err = legs(ctx, tx, typeCode, a.AssetID, a.EntityID, &a.LedgerAccountID, nil, amount, "")
	if err != nil || rejection != "" {
		return nil, rejection, err
	}
	// The Ledger takes nothing else as a capture, and says so with an
	// error, which would leave the command stuck.
	for _, p := range postings {
		if p.GetAccountId() == a.LedgerAccountID.String() && p.GetDirection() != ledgerv1.Direction_DIRECTION_DEBIT {
			return nil, "type_code_not_for_capture", nil
		}
	}
	return postings, "", nil
}

func (s *Service) CreateHold(ctx context.Context, req *connect.Request[corev1.CreateHoldRequest]) (*connect.Response[corev1.CreateHoldResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	if err := positive("amount", m.GetAmount()); err != nil {
		return nil, err
	}
	if len(m.GetExternalRef()) > maxKeyLen {
		return nil, invalid("external_ref: at most %d bytes", maxKeyLen)
	}
	if err := booking(ctx, m.GetTypeCode(), m.GetDetails()); err != nil {
		return nil, err
	}
	expires := ""
	if m.GetExpiresAt() != nil {
		if err := m.GetExpiresAt().CheckValid(); err != nil {
			return nil, invalid("expires_at: %v", err)
		}
		expires = m.GetExpiresAt().AsTime().Format(time.RFC3339Nano)
	}
	resp := &corev1.CreateHoldResponse{}
	hash := hashWith(m.GetDetails(), "CreateHold", accountID.String(), m.GetAmount(), expires, m.GetExternalRef(), m.GetTypeCode())
	err = s.run(ctx, req.Header(), m.GetMeta(), "CreateHold", hash, resp,
		func(tx pgx.Tx, _ id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			p, err := func() (prepared, error) {
				a, rejection, err := held(ctx, tx, accountID, accounts.StatusActive)
				if err != nil || rejection != "" {
					return prepared{rejection: rejection}, err
				}
				// A hold of a type that cannot capture it could only be released.
				if _, rejection, err := captures(ctx, tx, a, m.GetTypeCode(), m.GetAmount()); err != nil || rejection != "" {
					return prepared{rejection: rejection}, err
				}
				p := prepared{ledgerRequest: &ledgerv1.CreateHoldRequest{
					Meta: ledgerMeta, AccountId: a.LedgerAccountID.String(), Kind: ledgerv1.HoldKind_HOLD_KIND_AUTHORISATION,
					Amount: m.GetAmount(), ExpiresAt: m.GetExpiresAt(), ExternalRef: m.GetExternalRef(),
				}}
				return p, s.hooked(ctx, tx, &p, "CreateHold", m.GetTypeCode(), a, m.GetAmount(), m.GetDetails())
			}()
			p.accountID, resp.RejectionReason = &accountID, p.rejection
			return p, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func applyCreateHold(_ context.Context, _ *Service, _ pgx.Tx, _ intents.Intent, answer proto.Message) (proto.Message, string, error) {
	a := answer.(*ledgerv1.CreateHoldResponse)
	resp := &corev1.CreateHoldResponse{RejectionReason: a.GetRejectionReason(), HoldId: a.GetHold().GetHoldId()}
	if a.GetBalance() != nil {
		resp.Balance = toBalance(a.GetBalance())
	}
	return resp, a.GetRejectionReason(), nil
}

func (s *Service) CaptureHold(ctx context.Context, req *connect.Request[corev1.CaptureHoldRequest]) (*connect.Response[corev1.CaptureHoldResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	holdID, err := parseID("hold_id", m.GetHoldId())
	if err != nil {
		return nil, err
	}
	if err := positive("amount", m.GetAmount()); err != nil {
		return nil, err
	}
	if err := booking(ctx, m.GetTypeCode(), m.GetDetails()); err != nil {
		return nil, err
	}
	resp := &corev1.CaptureHoldResponse{}
	hash := hashWith(m.GetDetails(), "CaptureHold", accountID.String(), holdID.String(), m.GetAmount(), m.GetTypeCode())
	err = s.run(ctx, req.Header(), m.GetMeta(), "CaptureHold", hash, resp,
		func(tx pgx.Tx, _ id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			p, err := func() (prepared, error) {
				// A closing account too: what is under way has to end.
				a, rejection, err := held(ctx, tx, accountID, accounts.StatusActive, accounts.StatusClosing)
				if err != nil || rejection != "" {
					return prepared{rejection: rejection}, err
				}
				postings, rejection, err := captures(ctx, tx, a, m.GetTypeCode(), m.GetAmount())
				if err != nil || rejection != "" {
					return prepared{rejection: rejection}, err
				}
				return prepared{ledgerRequest: &ledgerv1.CaptureHoldRequest{
					Meta: ledgerMeta, AccountId: a.LedgerAccountID.String(), HoldId: holdID.String(), Amount: m.GetAmount(),
					Remainder: ledgerv1.Remainder_REMAINDER_RELEASE, TypeCode: m.GetTypeCode(), Postings: postings,
					Metadata: metadata(m.GetDetails()),
				}}, nil
			}()
			p.accountID, resp.RejectionReason = &accountID, p.rejection
			return p, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func applyCaptureHold(ctx context.Context, _ *Service, tx pgx.Tx, in intents.Intent, answer proto.Message) (proto.Message, string, error) {
	a := answer.(*ledgerv1.CaptureHoldResponse)
	resp := &corev1.CaptureHoldResponse{
		RejectionReason: a.GetRejectionReason(), TransactionId: a.GetTransactionId(), BookedAt: a.GetBookedAt(),
	}
	account, err := accounts.Get(ctx, tx, *in.AccountID)
	if err != nil {
		return nil, "", err
	}
	for _, b := range a.GetBalances() {
		if b.GetAccountId() == account.LedgerAccountID.String() {
			resp.Balance = toBalance(b)
		}
	}
	return resp, a.GetRejectionReason(), nil
}

func (s *Service) ReleaseHold(ctx context.Context, req *connect.Request[corev1.ReleaseHoldRequest]) (*connect.Response[corev1.ReleaseHoldResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	holdID, err := parseID("hold_id", m.GetHoldId())
	if err != nil {
		return nil, err
	}
	resp := &corev1.ReleaseHoldResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "ReleaseHold", commandlog.Hash("ReleaseHold", accountID.String(), holdID.String()), resp,
		func(tx pgx.Tx, _ id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			// Whatever the account's status: the Ledger says whether the
			// hold is open, and a release only gives back.
			a, err := accounts.Get(ctx, tx, accountID)
			switch {
			case errors.Is(err, accounts.ErrNotFound):
				resp.RejectionReason, err = "account_not_found", nil
			case err == nil && a.FreezeHoldID != nil && *a.FreezeHoldID == holdID:
				// Not a rail's hold: UnfreezeAccount releases it.
				resp.RejectionReason = "hold_not_found"
			}
			return prepared{accountID: &accountID, rejection: resp.RejectionReason, ledgerRequest: &ledgerv1.ReleaseHoldRequest{
				Meta: ledgerMeta, AccountId: a.LedgerAccountID.String(), HoldId: holdID.String(),
			}}, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func applyReleaseHold(_ context.Context, _ *Service, _ pgx.Tx, _ intents.Intent, answer proto.Message) (proto.Message, string, error) {
	a := answer.(*ledgerv1.ReleaseHoldResponse)
	resp := &corev1.ReleaseHoldResponse{RejectionReason: a.GetRejectionReason()}
	if a.GetBalance() != nil {
		resp.Balance = toBalance(a.GetBalance())
	}
	return resp, a.GetRejectionReason(), nil
}

// place finds the asset and the entity a command names by their codes.
func place(ctx context.Context, tx pgx.Tx, assetCode, entityCode string) (assetID, entityID id.ID, rejection string, err error) {
	assetID, found, err := assets.ByCode(ctx, tx, assetCode)
	if err != nil {
		return assetID, entityID, "", err
	}
	if !found {
		return assetID, entityID, "asset_not_found", nil
	}
	entity, err := entities.ByCode(ctx, tx, entityCode)
	switch {
	case errors.Is(err, entities.ErrNotFound) || (err == nil && entity.EntityID == nil):
		return assetID, entityID, "entity_not_found", nil
	case err != nil:
		return assetID, entityID, "", err
	}
	return assetID, *entity.EntityID, "", nil
}

func (s *Service) PostInternalTransaction(ctx context.Context, req *connect.Request[corev1.PostInternalTransactionRequest]) (*connect.Response[corev1.PostInternalTransactionResponse], error) {
	m := req.Msg
	if err := text("asset_code", m.GetAssetCode()); err != nil {
		return nil, err
	}
	if err := text("entity_code", m.GetEntityCode()); err != nil {
		return nil, err
	}
	if err := positive("amount", m.GetAmount()); err != nil {
		return nil, err
	}
	if err := date("value_date", m.GetValueDate()); err != nil {
		return nil, err
	}
	if err := booking(ctx, m.GetTypeCode(), m.GetDetails()); err != nil {
		return nil, err
	}
	resp := &corev1.PostInternalTransactionResponse{}
	hash := hashWith(m.GetDetails(), "PostInternalTransaction", m.GetTypeCode(), m.GetAssetCode(), m.GetEntityCode(), m.GetAmount(), m.GetValueDate())
	err := s.run(ctx, req.Header(), m.GetMeta(), "PostInternalTransaction", hash, resp,
		func(tx pgx.Tx, _ id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			p, err := func() (prepared, error) {
				if reserved(m.GetTypeCode()) {
					return prepared{rejection: "type_code_reserved"}, nil
				}
				assetID, entityID, rejection, err := place(ctx, tx, m.GetAssetCode(), m.GetEntityCode())
				if err != nil || rejection != "" {
					return prepared{rejection: rejection}, err
				}
				postings, rejection, err := legs(ctx, tx, m.GetTypeCode(), assetID, entityID, nil, nil, m.GetAmount(), m.GetValueDate())
				if err != nil || rejection != "" {
					return prepared{rejection: rejection}, err
				}
				return prepared{ledgerRequest: &ledgerv1.PostTransactionRequest{
					Meta: ledgerMeta, TypeCode: m.GetTypeCode(), Postings: postings, Metadata: metadata(m.GetDetails()),
				}}, nil
			}()
			resp.RejectionReason = p.rejection
			return p, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func applyPostInternalTransaction(_ context.Context, _ *Service, _ pgx.Tx, _ intents.Intent, answer proto.Message) (proto.Message, string, error) {
	a := answer.(*ledgerv1.PostTransactionResponse)
	return &corev1.PostInternalTransactionResponse{
		RejectionReason: a.GetRejectionReason(), TransactionId: a.GetTransactionId(), BookedAt: a.GetBookedAt(),
	}, a.GetRejectionReason(), nil
}
