package api

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/core/internal/accounts"
	"github.com/raphi011/cbs/core/internal/approvals"
	"github.com/raphi011/cbs/core/internal/assets"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/hooks"
	"github.com/raphi011/cbs/core/internal/identifiers"
	"github.com/raphi011/cbs/core/internal/intents"
	"github.com/raphi011/cbs/core/internal/outbox"
	"github.com/raphi011/cbs/core/internal/parties"
	"github.com/raphi011/cbs/core/internal/postingrules"
	"github.com/raphi011/cbs/core/internal/products"
	"github.com/raphi011/cbs/core/internal/readaudit"
	"github.com/raphi011/cbs/core/internal/suspense"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

var (
	// constraintKinds are the commands whose Ledger call replaces the
	// account's constraints.
	constraintKinds = []string{"BlockAccount", "UnblockAccount", "FreezeAccount", "UnfreezeAccount", "SetOverdraftLimit", "CloseAccount"}
	// reservedCodes are the type codes that have a command of their own:
	// PostTransaction refuses them, and they are all the Ledger takes on an
	// account that is closing.
	reservedCodes = []string{postingrules.AdjustmentCredit, postingrules.AdjustmentDebit, postingrules.Fee}

	partyRoles = map[corev1.PartyRole]string{
		corev1.PartyRole_PARTY_ROLE_OWNER: parties.Owner, corev1.PartyRole_PARTY_ROLE_JOINT_HOLDER: parties.JointHolder,
		corev1.PartyRole_PARTY_ROLE_SIGNATORY: parties.Signatory, corev1.PartyRole_PARTY_ROLE_BENEFICIARY: parties.Beneficiary,
	}
	partyKinds = map[corev1.PartyKind]string{
		corev1.PartyKind_PARTY_KIND_NATURAL: parties.Natural, corev1.PartyKind_PARTY_KIND_LEGAL: parties.Legal,
	}
)

// text checks a free-text field: 1 to 255 bytes.
func text(field, s string) error {
	if s == "" || len(s) > maxKeyLen {
		return invalid("%s: must have 1 to %d bytes", field, maxKeyLen)
	}
	return nil
}

// describe names a pending command and the account it is on, if it is on one.
func describe(cmd *corev1.PendingCommand) (commandType, accountID string) {
	switch c := cmd.GetCommand().(type) {
	case *corev1.PendingCommand_OpenAccount:
		return "OpenAccount", ""
	case *corev1.PendingCommand_UnblockAccount:
		return "UnblockAccount", c.UnblockAccount.GetAccountId()
	case *corev1.PendingCommand_FreezeAccount:
		return "FreezeAccount", c.FreezeAccount.GetAccountId()
	case *corev1.PendingCommand_UnfreezeAccount:
		return "UnfreezeAccount", c.UnfreezeAccount.GetAccountId()
	case *corev1.PendingCommand_SetOverdraftLimit:
		return "SetOverdraftLimit", c.SetOverdraftLimit.GetAccountId()
	case *corev1.PendingCommand_PostManualAdjustment:
		return "PostManualAdjustment", c.PostManualAdjustment.GetAccountId()
	case *corev1.PendingCommand_SetPartyRole:
		return "SetPartyRole", c.SetPartyRole.GetAccountId()
	case *corev1.PendingCommand_SetSigningRule:
		return "SetSigningRule", c.SetSigningRule.GetAccountId()
	case *corev1.PendingCommand_CloseAccount:
		return "CloseAccount", c.CloseAccount.GetAccountId()
	case *corev1.PendingCommand_MoveIdentifier:
		return "MoveIdentifier", c.MoveIdentifier.GetToAccountId()
	case *corev1.PendingCommand_CreateEntity:
		return "CreateEntity", ""
	case *corev1.PendingCommand_ClearSuspenseItem:
		return "ClearSuspenseItem", cmp.Or(c.ClearSuspenseItem.GetApplyToAccountId(), c.ClearSuspenseItem.GetFreezeOnAccountId()) // empty for a return
	case *corev1.PendingCommand_SetHookPolicy:
		return "SetHookPolicy", ""
	}
	return "", ""
}

// check says why a command that needs a checker cannot run as things are,
// and returns the account it is on. It runs when the maker asks and again,
// with the account's row locked, when the checker approves.
func check(ctx context.Context, tx pgx.Tx, cmd *corev1.PendingCommand, lock bool) (a accounts.Account, rejection string, err error) {
	commandType, accountText := describe(cmd)
	if commandType == "CreateEntity" {
		rejection, err := checkEntity(ctx, tx, cmd.GetCreateEntity())
		return a, rejection, err
	}
	if commandType == "SetHookPolicy" {
		// The commands of these codes ask no hook.
		if reserved(cmd.GetSetHookPolicy().GetTypeCode()) {
			return a, "type_code_reserved", nil
		}
		return a, "", nil
	}
	if commandType == "OpenAccount" {
		product, rejection, err := productOf(ctx, tx, cmd.GetOpenAccount())
		if err != nil || rejection != "" {
			return a, rejection, err
		}
		// The product is for some kinds of party only (book D18).
		kind, err := parties.Kind(ctx, tx, cmd.GetOpenAccount().GetPartyId())
		switch {
		case errors.Is(err, parties.ErrNotFound):
			return a, "party_not_found", nil
		case err != nil:
			return a, "", err
		case !slices.Contains(product.OwnerKinds, kind):
			return a, "party_kind_not_eligible", nil
		}
		if _, _, rejection, err := openingSigners(ctx, tx, cmd.GetOpenAccount(), product); err != nil || rejection != "" {
			return a, rejection, err
		}
		// The Ledger opens no account in a delisted asset, and has no
		// rejection to say so.
		if delisted, err := assets.IsDelisted(ctx, tx, product.AssetID); err != nil {
			return a, "", err
		} else if delisted {
			return a, "asset_delisted", nil
		}
		return a, "", nil
	}
	if c := cmd.GetClearSuspenseItem(); c != nil && accountText == "" {
		_, rejection, err := checkClearing(ctx, tx, c, nil, lock)
		return a, rejection, err
	}
	accountID, err := id.Parse(accountText)
	if err != nil {
		return a, "", err
	}
	get := accounts.Get
	if lock {
		get = accounts.Lock
	}
	a, err = get(ctx, tx, accountID)
	switch {
	case errors.Is(err, accounts.ErrNotFound):
		return a, "account_not_found", nil
	case err != nil:
		return a, "", err
	}
	switch commandType {
	case "PostManualAdjustment":
		if a.Status != accounts.StatusActive && a.Status != accounts.StatusClosing {
			return a, "account_not_active", nil
		}
	case "CloseAccount":
		if a.Status != accounts.StatusActive && a.Status != accounts.StatusPending {
			return a, "account_not_active", nil
		}
	case "MoveIdentifier":
		if a.Status != accounts.StatusActive {
			return a, "account_not_active", nil
		}
	case "ClearSuspenseItem":
		_, rejection, err := checkClearing(ctx, tx, cmd.GetClearSuspenseItem(), &a, lock)
		return a, rejection, err
	default:
		frozen := a.FreezeHoldID != nil
		switch {
		case a.Status == accounts.StatusClosed:
			return a, "account_closed", nil
		// A freeze holds its debit block until it is lifted as a whole.
		case frozen && (commandType == "FreezeAccount" || cmd.GetUnblockAccount().GetDebits()):
			return a, "account_frozen", nil
		case !frozen && commandType == "UnfreezeAccount":
			return a, "account_not_frozen", nil
		}
	}
	if c := cmd.GetSetPartyRole(); c != nil {
		roles, err := parties.Roles(ctx, tx, a.AccountID)
		if err != nil {
			return a, "", err
		}
		owners, had := 0, ""
		for _, r := range roles {
			if r.Role == parties.Owner {
				owners++
			}
			if r.PartyID == c.GetPartyId() {
				had = r.Role
			}
		}
		class := signingClasses[c.GetSigningClass()]
		if !c.GetRemove() {
			rejection, err := signs(ctx, tx, c.GetPartyId())
			if err != nil || rejection == "party_not_found" || rejection != "" && class != "" {
				return a, rejection, err
			}
		}
		switch {
		case c.GetRemove() && had == "":
			return a, "party_role_not_found", nil
		case had == parties.Owner && owners == 1 && partyRoles[c.GetRole()] != parties.Owner:
			return a, "last_owner", nil
		}
		// The signers that are left can fulfil the rule (ch. 9).
		_, rule, err := parties.Rule(ctx, tx, a.AccountID)
		if err != nil {
			return a, "", err
		}
		if !fulfils(shownClauses(rule), signersOf(roles, c.GetPartyId(), class)) {
			return a, "signing_rule_unsatisfiable", nil
		}
	}
	if c := cmd.GetSetSigningRule(); c != nil {
		roles, err := parties.Roles(ctx, tx, a.AccountID)
		if err != nil {
			return a, "", err
		}
		if !fulfils(c.GetClauses(), signersOf(roles, "", "")) {
			return a, "signing_rule_unsatisfiable", nil
		}
	}
	if c := cmd.GetMoveIdentifier(); c != nil {
		getIdentifier := identifiers.Get
		if lock {
			getIdentifier = identifiers.Lock // after the account's row
		}
		i, err := getIdentifier(ctx, tx, c.GetType(), c.GetValue())
		switch {
		case errors.Is(err, identifiers.ErrNotFound):
			return a, "identifier_not_found", nil
		case err != nil:
			return a, "", err
		// Reserved: moved away, a pending account could become active
		// without the IBAN its opening answered with.
		case i.AccountID == nil || i.Status == identifiers.Reserved:
			return a, "identifier_not_assigned", nil
		case *i.AccountID == a.AccountID:
			return a, "same_account", nil
		}
		// An identifier is of the entity that issued or took it: an IBAN
		// carries its bank code.
		if from, err := accounts.Get(ctx, tx, *i.AccountID); err != nil {
			return a, "", err
		} else if from.EntityID != a.EntityID {
			return a, "entity_mismatch", nil
		}
	}
	return a, "", nil
}

// straightThrough are the commands that need a checker from staff but run at
// once when a service calls them: the onboarding system decides an opening
// under rules of its own, which are where the second pair of eyes is (ch. 6).
var straightThrough = []string{"OpenAccount"}

// request records a command that needs a checker as an approval, unless it
// cannot run as things are or runs straight through. accountID is the
// account it names, if any.
func (s *Service) request(
	ctx context.Context, req connect.AnyRequest, meta *corev1.CommandMeta, hash []byte, resp proto.Message,
	accountID *id.ID, cmd *corev1.PendingCommand, answer func(rejection, approvalID string),
) error {
	commandType, _ := describe(cmd)
	return s.run(ctx, req.Header(), meta, commandType, hash, resp,
		func(tx pgx.Tx, tenantID id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			a, rejection, err := check(ctx, tx, cmd, false)
			var entityID *id.ID
			if err == nil {
				entityID, err = entityOf(ctx, tx, cmd, a)
			}
			// A command that names nothing that exists is rejected for that.
			if err == nil && (entityID != nil || rejection == "") {
				err = entitled(ctx, one(entityID)...)
			}
			if err == nil && rejection == "" && cmd.GetOpenAccount() != nil {
				rejection, err = s.reserve(ctx, tx, tenantID, cmd, origin(ctx, req.Header(), meta))
			}
			if err != nil || rejection != "" {
				answer(rejection, "")
				return prepared{accountID: accountID, rejection: rejection}, err
			}
			if authz.From(ctx).Service && slices.Contains(straightThrough, commandType) {
				from := origin(ctx, req.Header(), meta)
				p, err := s.execute(ctx, tx, tenantID, id.ID{}, cmd, ledgerMeta, from)
				if err == nil && p.rejection != "" {
					answer(p.rejection, "")
					err = s.release(ctx, tx, tenantID, cmd, from)
				}
				return p, err
			}
			request, err := proto.Marshal(cmd)
			if err != nil {
				return prepared{}, err
			}
			approvalID := id.New(s.clock)
			answer("", approvalID.String())
			return prepared{accountID: accountID}, approvals.Insert(ctx, tx, approvals.New{
				TenantID: tenantID, ApprovalID: approvalID, CommandType: commandType, Request: request, AccountID: accountID,
				EntityID: entityID, Maker: authz.From(ctx).Subject, IdempotencyKey: meta.GetIdempotencyKey(),
				RequestedAt: pgtype.Timestamptz{Time: s.clock.Now(), Valid: true},
			})
		})
}

func (s *Service) OpenAccount(ctx context.Context, req *connect.Request[corev1.OpenAccountRequest]) (*connect.Response[corev1.OpenAccountResponse], error) {
	m := req.Msg
	if m.GetProductCode() == "" {
		return nil, invalid("product_code: must be set")
	}
	if err := text("entity_code", m.GetEntityCode()); err != nil {
		return nil, err
	}
	if err := text("party_id", m.GetPartyId()); err != nil {
		return nil, err
	}
	if err := validRule("signing_rule", m.GetSigningRule()); err != nil {
		return nil, err
	}
	if len(m.GetSigners()) > maxSigners {
		return nil, invalid("signers: at most %d", maxSigners)
	}
	var signers strings.Builder
	for i, signer := range m.GetSigners() {
		if err := text(fmt.Sprintf("signers[%d].party_id", i), signer.GetPartyId()); err != nil {
			return nil, err
		}
		if signingClasses[signer.GetSigningClass()] == "" {
			return nil, invalid("signers[%d].signing_class: must be A or B", i)
		}
		if slices.ContainsFunc(m.GetSigners()[:i], func(s *corev1.AccountSigner) bool { return s.GetPartyId() == signer.GetPartyId() }) {
			return nil, invalid("signers[%d].party_id: named twice", i)
		}
		signers.WriteString(signer.GetPartyId() + "=" + signingClasses[signer.GetSigningClass()] + ";")
	}
	resp := &corev1.OpenAccountResponse{}
	pending := &corev1.PendingCommand{Command: &corev1.PendingCommand_OpenAccount{OpenAccount: m}}
	hash := commandlog.Hash("OpenAccount", m.GetProductCode(), m.GetPartyId(), m.GetEntityCode(), signers.String(), ruleText(m.GetSigningRule()))
	err := s.request(ctx, req, m.GetMeta(), hash, resp, nil, pending,
		func(rejection, approvalID string) {
			resp.RejectionReason, resp.ApprovalId, resp.Iban = rejection, approvalID, pending.GetReservedIban()
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) UnblockAccount(ctx context.Context, req *connect.Request[corev1.UnblockAccountRequest]) (*connect.Response[corev1.UnblockAccountResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	if !m.GetDebits() && !m.GetCredits() {
		return nil, invalid("debits or credits must be true")
	}
	resp := &corev1.UnblockAccountResponse{}
	hash := commandlog.Hash("UnblockAccount", accountID.String(), strconv.FormatBool(m.GetDebits()), strconv.FormatBool(m.GetCredits()))
	err = s.request(ctx, req, m.GetMeta(), hash, resp, &accountID,
		&corev1.PendingCommand{Command: &corev1.PendingCommand_UnblockAccount{UnblockAccount: m}},
		func(rejection, approvalID string) { resp.RejectionReason, resp.ApprovalId = rejection, approvalID })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// freezeReason is the reason of the earmark hold that keeps frozen money.
const freezeReason = "freeze"

func (s *Service) FreezeAccount(ctx context.Context, req *connect.Request[corev1.FreezeAccountRequest]) (*connect.Response[corev1.FreezeAccountResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	if len(m.GetAuthorityRef()) > maxKeyLen {
		return nil, invalid("authority_ref: must have at most %d bytes", maxKeyLen)
	}
	resp := &corev1.FreezeAccountResponse{}
	err = s.request(ctx, req, m.GetMeta(), commandlog.Hash("FreezeAccount", accountID.String(), m.GetAuthorityRef()), resp, &accountID,
		&corev1.PendingCommand{Command: &corev1.PendingCommand_FreezeAccount{FreezeAccount: m}},
		func(rejection, approvalID string) { resp.RejectionReason, resp.ApprovalId = rejection, approvalID })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) UnfreezeAccount(ctx context.Context, req *connect.Request[corev1.UnfreezeAccountRequest]) (*connect.Response[corev1.UnfreezeAccountResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	resp := &corev1.UnfreezeAccountResponse{}
	err = s.request(ctx, req, m.GetMeta(), commandlog.Hash("UnfreezeAccount", accountID.String()), resp, &accountID,
		&corev1.PendingCommand{Command: &corev1.PendingCommand_UnfreezeAccount{UnfreezeAccount: m}},
		func(rejection, approvalID string) { resp.RejectionReason, resp.ApprovalId = rejection, approvalID })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) SetOverdraftLimit(ctx context.Context, req *connect.Request[corev1.SetOverdraftLimitRequest]) (*connect.Response[corev1.SetOverdraftLimitResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	if limit, err := money.Parse(m.GetLimit()); err != nil || limit.Sign() < 0 {
		return nil, invalid("limit: must be an integer in canonical form, not negative")
	}
	resp := &corev1.SetOverdraftLimitResponse{}
	err = s.request(ctx, req, m.GetMeta(), commandlog.Hash("SetOverdraftLimit", accountID.String(), m.GetLimit()), resp, &accountID,
		&corev1.PendingCommand{Command: &corev1.PendingCommand_SetOverdraftLimit{SetOverdraftLimit: m}},
		func(rejection, approvalID string) { resp.RejectionReason, resp.ApprovalId = rejection, approvalID })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) PostManualAdjustment(ctx context.Context, req *connect.Request[corev1.PostManualAdjustmentRequest]) (*connect.Response[corev1.PostManualAdjustmentResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	if d := m.GetDirection(); d != corev1.Direction_DIRECTION_DEBIT && d != corev1.Direction_DIRECTION_CREDIT {
		return nil, invalid("direction: must be debit or credit")
	}
	if amount, err := money.Parse(m.GetAmount()); err != nil || amount.Sign() <= 0 {
		return nil, invalid("amount: must be an integer greater than 0 in canonical form")
	}
	if err := text("reason_code", m.GetReasonCode()); err != nil {
		return nil, err
	}
	if err := text("document_ref", m.GetDocumentRef()); err != nil {
		return nil, err
	}
	resp := &corev1.PostManualAdjustmentResponse{}
	hash := commandlog.Hash("PostManualAdjustment", accountID.String(), m.GetDirection().String(), m.GetAmount(), m.GetReasonCode(), m.GetDocumentRef())
	err = s.request(ctx, req, m.GetMeta(), hash, resp, &accountID,
		&corev1.PendingCommand{Command: &corev1.PendingCommand_PostManualAdjustment{PostManualAdjustment: m}},
		func(rejection, approvalID string) { resp.RejectionReason, resp.ApprovalId = rejection, approvalID })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) SetPartyRole(ctx context.Context, req *connect.Request[corev1.SetPartyRoleRequest]) (*connect.Response[corev1.SetPartyRoleResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	if err := text("party_id", m.GetPartyId()); err != nil {
		return nil, err
	}
	if _, known := partyRoles[m.GetRole()]; known == m.GetRemove() {
		return nil, invalid("either role is set or remove is true")
	}
	switch class, role := signingClasses[m.GetSigningClass()], partyRoles[m.GetRole()]; {
	case m.GetSigningClass() != corev1.SigningClass_SIGNING_CLASS_UNSPECIFIED && class == "":
		return nil, invalid("signing_class: must be A or B")
	case role == parties.Signatory && class == "":
		return nil, invalid("signing_class: a signatory has one")
	case (role == parties.Beneficiary || m.GetRemove()) && class != "":
		return nil, invalid("signing_class: only an owner, a joint holder or a signatory signs")
	}
	resp := &corev1.SetPartyRoleResponse{}
	hash := commandlog.Hash("SetPartyRole", accountID.String(), m.GetPartyId(), m.GetRole().String(), strconv.FormatBool(m.GetRemove()), m.GetSigningClass().String())
	err = s.request(ctx, req, m.GetMeta(), hash, resp, &accountID,
		&corev1.PendingCommand{Command: &corev1.PendingCommand_SetPartyRole{SetPartyRole: m}},
		func(rejection, approvalID string) { resp.RejectionReason, resp.ApprovalId = rejection, approvalID })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) CloseAccount(ctx context.Context, req *connect.Request[corev1.CloseAccountRequest]) (*connect.Response[corev1.CloseAccountResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	resp := &corev1.CloseAccountResponse{}
	err = s.request(ctx, req, m.GetMeta(), commandlog.Hash("CloseAccount", accountID.String()), resp, &accountID,
		&corev1.PendingCommand{Command: &corev1.PendingCommand_CloseAccount{CloseAccount: m}},
		func(rejection, approvalID string) { resp.RejectionReason, resp.ApprovalId = rejection, approvalID })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// decide records the caller's decision on a pending approval. The caller
// must not be its maker, whatever role they have today, and must work for
// the approval's entity as the maker did.
func (s *Service) decide(ctx context.Context, tx pgx.Tx, approvalID id.ID, status, key string) (a approvals.Approval, rejection string, err error) {
	a, found, err := approvals.Lock(ctx, tx, approvalID)
	caller := authz.From(ctx).Subject
	switch {
	case err != nil:
		return a, "", err
	case !found:
		return a, "approval_not_found", nil
	}
	if err := entitled(ctx, one(a.EntityID)...); err != nil {
		return a, "", err
	}
	switch {
	case a.Status != approvals.Pending:
		return a, "approval_not_pending", nil
	case a.Maker == caller:
		return a, "own_request", nil
	}
	return a, "", approvals.Decide(ctx, tx, approvalID, status, caller, key, s.clock.Now())
}

func (s *Service) Approve(ctx context.Context, req *connect.Request[corev1.ApproveRequest]) (*connect.Response[corev1.ApproveResponse], error) {
	m := req.Msg
	approvalID, err := parseID("approval_id", m.GetApprovalId())
	if err != nil {
		return nil, err
	}
	resp := &corev1.ApproveResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "Approve", commandlog.Hash("Approve", approvalID.String()), resp,
		func(tx pgx.Tx, tenantID id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			a, rejection, err := s.decide(ctx, tx, approvalID, approvals.Approved, m.GetMeta().GetIdempotencyKey())
			if err != nil || rejection != "" {
				resp.RejectionReason = rejection
				return prepared{accountID: a.AccountID, rejection: rejection}, err
			}
			var cmd corev1.PendingCommand
			if err := proto.Unmarshal(a.Request, &cmd); err != nil {
				return prepared{}, err
			}
			from := origin(ctx, req.Header(), m.GetMeta())
			p, err := s.execute(ctx, tx, tenantID, approvalID, &cmd, ledgerMeta, from)
			if err == nil && p.rejection != "" {
				err = s.release(ctx, tx, tenantID, &cmd, from)
			}
			// For a command that ends here. Otherwise the answer of the
			// Ledger makes the response.
			resp.RejectionReason = p.rejection
			if p.accountID != nil {
				resp.AccountId = p.accountID.String()
			}
			return p, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) Reject(ctx context.Context, req *connect.Request[corev1.RejectRequest]) (*connect.Response[corev1.RejectResponse], error) {
	m := req.Msg
	approvalID, err := parseID("approval_id", m.GetApprovalId())
	if err != nil {
		return nil, err
	}
	resp := &corev1.RejectResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "Reject", commandlog.Hash("Reject", approvalID.String()), resp,
		func(tx pgx.Tx, tenantID id.ID, _ *ledgerv1.CommandMeta) (prepared, error) {
			a, rejection, err := s.decide(ctx, tx, approvalID, approvals.Rejected, m.GetMeta().GetIdempotencyKey())
			resp.RejectionReason = rejection
			if err == nil && rejection == "" {
				var cmd corev1.PendingCommand
				if err = proto.Unmarshal(a.Request, &cmd); err == nil {
					err = s.release(ctx, tx, tenantID, &cmd, origin(ctx, req.Header(), m.GetMeta()))
				}
			}
			return prepared{accountID: a.AccountID, rejection: rejection}, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// execute runs an approved command, or one that runs straight through: what
// its handler would have done if it needed no checker. from is the Approve
// command, or the command itself; approvalID is zero for the latter.
func (s *Service) execute(ctx context.Context, tx pgx.Tx, tenantID, approvalID id.ID, cmd *corev1.PendingCommand, ledgerMeta *ledgerv1.CommandMeta, from outbox.Origin) (prepared, error) {
	key := from.CausationID
	a, rejection, err := check(ctx, tx, cmd, true)
	p := prepared{rejection: rejection}
	if !a.AccountID.IsZero() {
		p.accountID = &a.AccountID
	}
	if err != nil || rejection != "" {
		return p, err
	}
	p.executes, _ = describe(cmd)
	actor := authz.From(ctx).Subject
	switch c := cmd.GetCommand().(type) {
	case *corev1.PendingCommand_SetHookPolicy:
		// Core's own data: no Ledger call, the command ends here.
		m := c.SetHookPolicy
		return p, hooks.Set(ctx, tx, tenantID, m.GetTypeCode(), hookModes[m.GetMode()], m.GetTimeoutMs(), m.GetDivertTypeCode(), approvalID, s.clock.Now())
	case *corev1.PendingCommand_CreateEntity:
		created, err := beginEntity(ctx, tx, tenantID, c.CreateEntity, ledgerMeta)
		created.executes = p.executes
		return created, err
	case *corev1.PendingCommand_ClearSuspenseItem:
		// check has locked the item, after the account, and found it open.
		itemID, err := id.Parse(c.ClearSuspenseItem.GetItemId())
		if err != nil {
			return p, err
		}
		item, err := suspense.Get(ctx, tx, itemID)
		if err != nil {
			return p, err
		}
		var account *accounts.Account
		if !a.AccountID.IsZero() {
			account = &a
		}
		cleared, err := clearSuspenseItem(ctx, tx, item, account, c.ClearSuspenseItem.GetFreezeOnAccountId() != "", ledgerMeta)
		cleared.executes = p.executes
		return cleared, err
	case *corev1.PendingCommand_OpenAccount:
		product, rejection, err := productOf(ctx, tx, c.OpenAccount)
		if err != nil || rejection != "" {
			p.rejection = rejection
			return p, err
		}
		iban := cmd.GetReservedIban() // request reserved it
		accountID := id.New(s.clock)
		if err := accounts.Begin(ctx, tx, tenantID, accountID, product.ProductID, product.Version, actor, key, s.clock.Now()); err != nil {
			return p, err
		}
		if err := identifiers.Set(ctx, tx, s.change(tenantID, from), identifiers.TypeIBAN, iban, &accountID, identifiers.Reserved); err != nil {
			return p, err
		}
		p.accountID = &accountID
		p.ledgerRequest = &ledgerv1.OpenAccountRequest{
			Meta: ledgerMeta, EntityId: product.EntityID.String(), AssetId: product.AssetID.String(), Checked: true,
			NormalSide: ledgerv1.Direction_DIRECTION_CREDIT, // a deposit: what the bank owes
		}
		// check found the signers and the rule good.
		signers, rule, _, err := openingSigners(ctx, tx, c.OpenAccount, product)
		if err != nil {
			return p, err
		}
		ownerClass := ""
		for _, signer := range signers {
			if signer.GetPartyId() == c.OpenAccount.GetPartyId() {
				ownerClass = signingClasses[signer.GetSigningClass()]
				continue
			}
			if err := parties.SetRole(ctx, tx, tenantID, accountID, signer.GetPartyId(), parties.Signatory, signingClasses[signer.GetSigningClass()]); err != nil {
				return p, err
			}
		}
		if err := parties.SetRole(ctx, tx, tenantID, accountID, c.OpenAccount.GetPartyId(), parties.Owner, ownerClass); err != nil {
			return p, err
		}
		return p, parties.AddRule(ctx, tx, tenantID, accountID, 1, storedClauses(rule), s.clock.Now())
	case *corev1.PendingCommand_UnblockAccount:
		a.BlockDebits = a.BlockDebits && !c.UnblockAccount.GetDebits()
		a.BlockCredits = a.BlockCredits && !c.UnblockAccount.GetCredits()
		return constrain(ctx, tx, a, p.executes, ledgerMeta)
	case *corev1.PendingCommand_FreezeAccount:
		// The block and the hold in one Ledger transaction: nothing leaves
		// between them, and no credit lands outside the hold.
		a.BlockDebits = true
		frozen, err := constrain(ctx, tx, a, p.executes, ledgerMeta)
		if err == nil {
			frozen.ledgerRequest.(*ledgerv1.SetAccountConstraintsRequest).OpenSweepHold = &ledgerv1.NewSweepHold{
				Kind: ledgerv1.HoldKind_HOLD_KIND_EARMARK, Reason: freezeReason, ExternalRef: c.FreezeAccount.GetAuthorityRef(),
			}
		}
		return frozen, err
	case *corev1.PendingCommand_UnfreezeAccount:
		a.BlockDebits, a.FreezeHoldID = false, nil
		lifted, err := constrain(ctx, tx, a, p.executes, ledgerMeta)
		if err == nil {
			lifted.ledgerRequest.(*ledgerv1.SetAccountConstraintsRequest).ReleaseSweepHold = true
		}
		return lifted, err
	case *corev1.PendingCommand_SetOverdraftLimit:
		if a.CreditLimit, err = money.Parse(c.SetOverdraftLimit.GetLimit()); err != nil {
			return p, err
		}
		return constrain(ctx, tx, a, p.executes, ledgerMeta)
	case *corev1.PendingCommand_CloseAccount:
		a.Status = accounts.StatusClosing
		return constrain(ctx, tx, a, p.executes, ledgerMeta)
	case *corev1.PendingCommand_PostManualAdjustment:
		typeCode := postingrules.AdjustmentCredit
		if c.PostManualAdjustment.GetDirection() == corev1.Direction_DIRECTION_DEBIT {
			typeCode = postingrules.AdjustmentDebit
		}
		posted, err := posting(ctx, tx, a, typeCode, c.PostManualAdjustment.GetAmount(), "", ledgerMeta)
		posted.accountID, posted.executes = p.accountID, p.executes
		return posted, err
	case *corev1.PendingCommand_SetPartyRole:
		// Core's own data: no Ledger call, the command ends here.
		role := partyRoles[c.SetPartyRole.GetRole()] // empty for a removal
		roles, err := parties.Roles(ctx, tx, a.AccountID)
		if err != nil {
			return p, err
		}
		class := signingClasses[c.SetPartyRole.GetSigningClass()]
		had, hadClass := "", ""
		for _, r := range roles {
			if r.PartyID == c.SetPartyRole.GetPartyId() {
				had, hadClass = r.Role, deref(r.SigningClass)
			}
		}
		if had == role && hadClass == class {
			return p, nil // the party has this role already: nothing changes, no event
		}
		if c.SetPartyRole.GetRemove() {
			err = parties.RemoveRole(ctx, tx, a.AccountID, c.SetPartyRole.GetPartyId())
		} else {
			err = parties.SetRole(ctx, tx, tenantID, a.AccountID, c.SetPartyRole.GetPartyId(), role, class)
		}
		if err != nil {
			return p, err
		}
		return p, s.emitAccount(ctx, tx, tenantID, a.AccountID, from, func(e *eventsv1.Event) {
			e.Payload = &eventsv1.Event_AccountPartyRoleChanged{AccountPartyRoleChanged: &eventsv1.AccountPartyRoleChanged{
				AccountId: a.AccountID.String(), PartyId: c.SetPartyRole.GetPartyId(), Role: role, SigningClass: class,
			}}
		})
	case *corev1.PendingCommand_SetSigningRule:
		// Core's own data: no Ledger call, the command ends here.
		version, was, err := parties.Rule(ctx, tx, a.AccountID)
		if err != nil || sameRule(shownClauses(was), c.SetSigningRule.GetClauses()) {
			return p, err // the rule the account has: nothing changes, no event
		}
		now := storedClauses(c.SetSigningRule.GetClauses())
		if err := parties.AddRule(ctx, tx, tenantID, a.AccountID, version+1, now, s.clock.Now()); err != nil {
			return p, err
		}
		return p, s.emitAccount(ctx, tx, tenantID, a.AccountID, from, func(e *eventsv1.Event) {
			e.Payload = &eventsv1.Event_AccountSigningRuleChanged{AccountSigningRuleChanged: &eventsv1.AccountSigningRuleChanged{
				AccountId: a.AccountID.String(), Version: version + 1, Clauses: eventClauses(now),
			}}
		})
	case *corev1.PendingCommand_MoveIdentifier:
		// Core's own data: no Ledger call, the command ends here.
		was, err := identifiers.Get(ctx, tx, c.MoveIdentifier.GetType(), c.MoveIdentifier.GetValue()) // check locked it
		if err != nil {
			return p, err
		}
		now := identifiers.Identifier{Type: was.Type, Value: was.Value, AccountID: &a.AccountID, Status: identifiers.Active}
		if err := identifiers.Set(ctx, tx, s.change(tenantID, from), now.Type, now.Value, now.AccountID, now.Status); err != nil {
			return p, err
		}
		streams := []id.ID{a.AccountID}
		if was.Status == identifiers.Active {
			// In the order of their ids: two moves that cross take the
			// sequences of the two streams in the same order.
			streams = append(streams, *was.AccountID)
			slices.SortFunc(streams, func(x, y id.ID) int { return bytes.Compare(x[:], y[:]) })
		}
		for _, stream := range streams {
			if err := s.assigned(ctx, tx, tenantID, stream, now, was.AccountID, from); err != nil {
				return p, err
			}
		}
		return p, nil
	}
	return p, fmt.Errorf("pending command %T cannot be executed", cmd.GetCommand())
}

// constrain builds the Ledger request that gives the account's main ledger
// account the constraints of a: all of them, because the Ledger replaces
// them at once. a is the locked row with one change made to it. While an
// earlier change of the account has not been answered, a second one could
// overtake it, so it is refused and can be repeated.
func constrain(ctx context.Context, tx pgx.Tx, a accounts.Account, executes string, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
	if busy, err := intents.PendingOn(ctx, tx, a.AccountID, constraintKinds); err != nil {
		return prepared{}, err
	} else if busy {
		return prepared{}, connect.NewError(connect.CodeAborted,
			errors.New("an earlier change of this account's constraints is not completed yet; repeat the command"))
	}
	req := &ledgerv1.SetAccountConstraintsRequest{
		Meta: ledgerMeta, AccountId: a.LedgerAccountID.String(),
		BlockDebits: a.BlockDebits, BlockCredits: a.BlockCredits, CreditLimit: a.CreditLimit.String(),
	}
	if a.Status == accounts.StatusClosing {
		req.TypeCodeAllowlist = &ledgerv1.TypeCodeAllowlist{TypeCodes: reservedCodes}
	}
	if a.FreezeHoldID != nil {
		req.SweepHoldId = a.FreezeHoldID.String()
	}
	return prepared{accountID: &a.AccountID, executes: executes, ledgerRequest: req}, nil
}

func (s *Service) BlockAccount(ctx context.Context, req *connect.Request[corev1.BlockAccountRequest]) (*connect.Response[corev1.BlockAccountResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	if !m.GetDebits() && !m.GetCredits() {
		return nil, invalid("debits or credits must be true")
	}
	resp := &corev1.BlockAccountResponse{}
	hash := commandlog.Hash("BlockAccount", accountID.String(), strconv.FormatBool(m.GetDebits()), strconv.FormatBool(m.GetCredits()))
	err = s.run(ctx, req.Header(), m.GetMeta(), "BlockAccount", hash, resp,
		func(tx pgx.Tx, _ id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			a, err := accounts.Lock(ctx, tx, accountID)
			switch {
			case errors.Is(err, accounts.ErrNotFound):
				resp.RejectionReason = "account_not_found"
			case err != nil:
				return prepared{}, err
			case a.Status == accounts.StatusClosed:
				resp.RejectionReason = "account_closed"
			}
			if resp.RejectionReason != "" {
				return prepared{accountID: &accountID, rejection: resp.RejectionReason}, nil
			}
			a.BlockDebits, a.BlockCredits = a.BlockDebits || m.GetDebits(), a.BlockCredits || m.GetCredits()
			return constrain(ctx, tx, a, "BlockAccount", ledgerMeta)
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// applyConstraints records the constraints the Ledger accepted, and for a
// closure the account's new status.
func applyConstraints(ctx context.Context, s *Service, tx pgx.Tx, in intents.Intent, answer proto.Message) (proto.Message, string, error) {
	rejection := answer.(*ledgerv1.SetAccountConstraintsResponse).GetRejectionReason()
	if rejection == "" {
		var sent ledgerv1.SetAccountConstraintsRequest
		if err := proto.Unmarshal(in.LedgerRequest, &sent); err != nil {
			return nil, "", err
		}
		limit, err := money.Parse(sent.GetCreditLimit())
		if err != nil {
			return nil, "", fmt.Errorf("intent %s: %w", in.IntentID, err)
		}
		was, err := accounts.Get(ctx, tx, *in.AccountID)
		if err != nil {
			return nil, "", err
		}
		// The freeze hold is the one the sweep flag points at: opened by
		// this command, or restated by it.
		holdText := cmp.Or(answer.(*ledgerv1.SetAccountConstraintsResponse).GetSweepHold().GetHoldId(), sent.GetSweepHoldId())
		var freezeHoldID *id.ID
		if holdText != "" {
			holdID, err := id.Parse(holdText)
			if err != nil {
				return nil, "", fmt.Errorf("intent %s: sweep hold: %w", in.IntentID, err)
			}
			freezeHoldID = &holdID
		}
		if err := accounts.SetConstraints(ctx, tx, *in.AccountID, sent.GetBlockDebits(), sent.GetBlockCredits(), limit, freezeHoldID); err != nil {
			return nil, "", err
		}
		if in.Executes == "CloseAccount" {
			err := accounts.SetStatus(ctx, tx, in.TenantID, *in.AccountID, accounts.StatusClosing, in.Actor, in.IdempotencyKey, s.clock.Now())
			if err != nil {
				return nil, "", err
			}
		}
		// A command that asks for what the account has already changes
		// nothing and has no event.
		if in.Executes != "CloseAccount" && was.BlockDebits == sent.GetBlockDebits() && was.BlockCredits == sent.GetBlockCredits() &&
			was.CreditLimit.Cmp(limit) == 0 && (was.FreezeHoldID == nil) == (freezeHoldID == nil) {
			return constraintsResponse(in, rejection)
		}
		account := in.AccountID.String()
		err = s.emitAccount(ctx, tx, in.TenantID, *in.AccountID, originOf(in), func(e *eventsv1.Event) {
			switch in.Executes {
			case "BlockAccount", "FreezeAccount":
				e.Payload = &eventsv1.Event_AccountBlocked{AccountBlocked: &eventsv1.AccountBlocked{
					AccountId: account, BlockDebits: sent.GetBlockDebits(), BlockCredits: sent.GetBlockCredits(),
					Frozen: holdText != "", FreezeHoldId: holdText, AuthorityRef: sent.GetOpenSweepHold().GetExternalRef(),
				}}
			case "UnblockAccount", "UnfreezeAccount":
				e.Payload = &eventsv1.Event_AccountUnblocked{AccountUnblocked: &eventsv1.AccountUnblocked{
					AccountId: account, BlockDebits: sent.GetBlockDebits(), BlockCredits: sent.GetBlockCredits(), Frozen: holdText != "",
				}}
			case "SetOverdraftLimit":
				e.Payload = &eventsv1.Event_LimitChanged{LimitChanged: &eventsv1.LimitChanged{
					AccountId: account, CreditLimit: sent.GetCreditLimit(), AssetId: was.AssetID.String(),
				}}
			case "CloseAccount":
				e.Payload = &eventsv1.Event_AccountClosureStarted{AccountClosureStarted: &eventsv1.AccountClosureStarted{AccountId: account}}
			}
		})
		if err != nil {
			return nil, "", err
		}
	}
	return constraintsResponse(in, rejection)
}

// constraintsResponse answers the command of a change of constraints: a
// block directly, anything else through its approval.
func constraintsResponse(in intents.Intent, rejection string) (proto.Message, string, error) {
	if in.CommandType == "BlockAccount" {
		return &corev1.BlockAccountResponse{RejectionReason: rejection}, rejection, nil
	}
	return &corev1.ApproveResponse{RejectionReason: rejection, AccountId: in.AccountID.String()}, rejection, nil
}

// applyOpenAccount records the ledger account of an opening, approved or
// straight through, and answers the command that asked for it. The
// account is active if its owner is verified, and pending until then. The
// owner's row is locked, so SetPartyStatus runs before this or finds the
// pending account.
func applyOpenAccount(ctx context.Context, s *Service, tx pgx.Tx, in intents.Intent, answer proto.Message) (proto.Message, string, error) {
	var sent ledgerv1.OpenAccountRequest
	if err := proto.Unmarshal(in.LedgerRequest, &sent); err != nil {
		return nil, "", err
	}
	var ids [3]id.ID
	for i, text := range []string{answer.(*ledgerv1.OpenAccountResponse).GetAccountId(), sent.GetAssetId(), sent.GetEntityId()} {
		var err error
		if ids[i], err = id.Parse(text); err != nil {
			return nil, "", fmt.Errorf("intent %s: %w", in.IntentID, err)
		}
	}
	roles, err := parties.Roles(ctx, tx, *in.AccountID)
	if err != nil {
		return nil, "", err
	}
	owner := ""
	var signers []*eventsv1.Signer
	for _, r := range roles {
		if r.Role == parties.Owner {
			owner = r.PartyID
		}
		if r.SigningClass != nil {
			signers = append(signers, &eventsv1.Signer{PartyId: r.PartyID, SigningClass: *r.SigningClass})
		}
	}
	if owner == "" {
		return nil, "", fmt.Errorf("intent %s: the account being opened has no owner", in.IntentID)
	}
	_, rule, err := parties.Rule(ctx, tx, *in.AccountID)
	if err != nil {
		return nil, "", err
	}
	partyStatus, err := parties.LockStatus(ctx, tx, owner)
	if err != nil {
		return nil, "", err
	}
	status := accounts.StatusPending
	if partyStatus == parties.Verified {
		status = accounts.StatusActive
	}
	err = accounts.Opened(ctx, tx, in.TenantID, *in.AccountID, ids[0], ids[1], ids[2], status, in.Actor, in.IdempotencyKey, s.clock.Now())
	if err != nil {
		return nil, "", err
	}
	a, err := accounts.Get(ctx, tx, *in.AccountID)
	if err != nil {
		return nil, "", err
	}
	productCode, err := products.Code(ctx, tx, a.ProductID)
	if err != nil {
		return nil, "", err
	}
	err = s.emitAccount(ctx, tx, in.TenantID, a.AccountID, originOf(in), func(e *eventsv1.Event) {
		e.Payload = &eventsv1.Event_AccountOpened{AccountOpened: &eventsv1.AccountOpened{
			AccountId: a.AccountID.String(), ProductCode: productCode, ProductVersion: a.ProductVersion,
			AssetId: sent.GetAssetId(), EntityId: sent.GetEntityId(), OwnerPartyId: owner, Status: status,
			LedgerAccountId: ids[0].String(), Signers: signers, SigningRule: eventClauses(rule),
		}}
	})
	if err == nil && status == accounts.StatusActive {
		err = s.activated(ctx, tx, in.TenantID, a.AccountID, originOf(in))
	}
	if err != nil || in.CommandType != "OpenAccount" {
		return &corev1.ApproveResponse{AccountId: in.AccountID.String()}, "", err
	}
	named, err := identifiers.List(ctx, tx, a.AccountID)
	resp := &corev1.OpenAccountResponse{AccountId: a.AccountID.String()}
	for _, i := range named {
		if i.Type == identifiers.TypeIBAN {
			resp.Iban = i.Value
		}
	}
	return resp, "", err
}

// activated makes the identifiers of an account that became active
// active, and writes the events of both.
func (s *Service) activated(ctx context.Context, tx pgx.Tx, tenantID, accountID id.ID, from outbox.Origin) error {
	named, err := identifiers.Activate(ctx, tx, s.change(tenantID, from), accountID)
	if err != nil {
		return err
	}
	err = s.emitAccount(ctx, tx, tenantID, accountID, from, func(e *eventsv1.Event) {
		e.Payload = &eventsv1.Event_AccountActivated{AccountActivated: &eventsv1.AccountActivated{AccountId: accountID.String()}}
	})
	for _, i := range named {
		if err == nil {
			err = s.assigned(ctx, tx, tenantID, accountID, i, nil, from)
		}
	}
	return err
}

func applyManualAdjustment(_ context.Context, _ *Service, _ pgx.Tx, in intents.Intent, answer proto.Message) (proto.Message, string, error) {
	a := answer.(*ledgerv1.PostTransactionResponse)
	return &corev1.ApproveResponse{
		RejectionReason: a.GetRejectionReason(), AccountId: in.AccountID.String(), TransactionId: a.GetTransactionId(),
	}, a.GetRejectionReason(), nil
}

func (s *Service) SetPartyStatus(ctx context.Context, req *connect.Request[corev1.SetPartyStatusRequest]) (*connect.Response[corev1.SetPartyStatusResponse], error) {
	m := req.Msg
	if err := text("party_id", m.GetPartyId()); err != nil {
		return nil, err
	}
	status, ok := map[corev1.PartyStatus]string{
		corev1.PartyStatus_PARTY_STATUS_UNVERIFIED: parties.Unverified, corev1.PartyStatus_PARTY_STATUS_VERIFIED: parties.Verified,
	}[m.GetStatus()]
	if !ok {
		return nil, invalid("status: must be unverified or verified")
	}
	kind, ok := partyKinds[m.GetKind()]
	if !ok {
		return nil, invalid("kind: must be natural or legal")
	}
	resp := &corev1.SetPartyStatusResponse{}
	err := s.run(ctx, req.Header(), m.GetMeta(), "SetPartyStatus", commandlog.Hash("SetPartyStatus", m.GetPartyId(), status, kind), resp,
		func(tx pgx.Tx, tenantID id.ID, _ *ledgerv1.CommandMeta) (prepared, error) {
			if same, err := parties.Put(ctx, tx, tenantID, m.GetPartyId(), kind, status); err != nil {
				return prepared{}, err
			} else if !same {
				resp.RejectionReason = "party_kind_fixed"
				return prepared{rejection: resp.RejectionReason}, nil
			}
			if status != parties.Verified {
				return prepared{}, nil
			}
			// The accounts that waited for this.
			owned, err := parties.OwnedAccounts(ctx, tx, m.GetPartyId())
			if err != nil {
				return prepared{}, err
			}
			for _, accountID := range owned {
				activated, err := accounts.Activate(ctx, tx, tenantID, accountID, authz.From(ctx).Subject, m.GetMeta().GetIdempotencyKey(), s.clock.Now())
				if err != nil {
					return prepared{}, err
				}
				if activated {
					resp.ActivatedAccountIds = append(resp.ActivatedAccountIds, accountID.String())
					if err := s.activated(ctx, tx, tenantID, accountID, origin(ctx, req.Header(), m.GetMeta())); err != nil {
						return prepared{}, err
					}
				}
			}
			return prepared{}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// CompleteClosure asks the Ledger to close the ledger account. The Ledger
// decides whether the closure has reached its end: a zero balance and no
// open hold.
func (s *Service) CompleteClosure(ctx context.Context, req *connect.Request[corev1.CompleteClosureRequest]) (*connect.Response[corev1.CompleteClosureResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	resp := &corev1.CompleteClosureResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "CompleteClosure", commandlog.Hash("CompleteClosure", accountID.String()), resp,
		func(tx pgx.Tx, tenantID id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			a, err := accounts.Get(ctx, tx, accountID)
			switch {
			case errors.Is(err, accounts.ErrNotFound):
				resp.RejectionReason = "account_not_found"
			case err != nil:
				return prepared{}, err
			case a.Status != accounts.StatusClosing:
				resp.RejectionReason = "account_not_closing"
			case a.FreezeHoldID != nil:
				// The Ledger would say holds_open; this says which hold (ch. 9).
				resp.RejectionReason = "account_frozen"
			default:
				// The last fee comes before the end: after it nothing is booked.
				if _, due, err := s.nextFee(ctx, tx, tenantID, a, nil); err != nil {
					return prepared{}, err
				} else if due {
					resp.RejectionReason = "fees_due"
				}
			}
			return prepared{accountID: &accountID, rejection: resp.RejectionReason, ledgerRequest: &ledgerv1.CloseAccountRequest{
				Meta: ledgerMeta, AccountId: a.LedgerAccountID.String(),
			}}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func applyCompleteClosure(ctx context.Context, s *Service, tx pgx.Tx, in intents.Intent, answer proto.Message) (proto.Message, string, error) {
	rejection := answer.(*ledgerv1.CloseAccountResponse).GetRejectionReason()
	if rejection != "" {
		return &corev1.CompleteClosureResponse{RejectionReason: rejection}, rejection, nil
	}
	err := accounts.SetStatus(ctx, tx, in.TenantID, *in.AccountID, accounts.StatusClosed, in.Actor, in.IdempotencyKey, s.clock.Now())
	if err != nil {
		return nil, "", err
	}
	// Its identifiers go with it, before the account's last event.
	named, err := identifiers.RetireAll(ctx, tx, s.change(in.TenantID, originOf(in)), *in.AccountID)
	for _, i := range named {
		if err == nil {
			err = s.retired(ctx, tx, in.TenantID, i, originOf(in))
		}
	}
	if err != nil {
		return nil, "", err
	}
	err = s.emitAccount(ctx, tx, in.TenantID, *in.AccountID, originOf(in), func(e *eventsv1.Event) {
		e.Payload = &eventsv1.Event_AccountClosed{AccountClosed: &eventsv1.AccountClosed{AccountId: in.AccountID.String()}}
	})
	return &corev1.CompleteClosureResponse{}, "", err
}

// ListApprovals shows the approvals of one status that are about the
// caller's entities. Each one that names an account is a read of that account.
func (s *Service) ListApprovals(ctx context.Context, req *connect.Request[corev1.ListApprovalsRequest]) (*connect.Response[corev1.ListApprovalsResponse], error) {
	status := req.Msg.GetStatus()
	switch status {
	case "":
		status = approvals.Pending
	case approvals.Pending, approvals.Approved, approvals.Rejected:
	default:
		return nil, invalid("status: must be pending, approved or rejected")
	}
	out := &corev1.ListApprovalsResponse{}
	err := s.inTx(ctx, func(tx pgx.Tx, tenantID id.ID) error {
		of, err := scope(ctx, tx, req.Msg.GetEntityCode())
		if err != nil {
			return err
		}
		list, err := approvals.List(ctx, tx, status, of, 100)
		if err != nil {
			return err
		}
		codes, err := entityCodes(ctx, tx)
		if err != nil {
			return err
		}
		for _, a := range list {
			item := &corev1.Approval{
				ApprovalId: a.ApprovalID.String(), CommandType: a.CommandType, Status: a.Status, Maker: a.Maker,
				RequestedAt: timestamppb.New(a.RequestedAt.Time), Command: &corev1.PendingCommand{},
			}
			if err := proto.Unmarshal(a.Request, item.Command); err != nil {
				return err
			}
			if a.Checker != nil {
				item.Checker, item.DecidedAt = *a.Checker, timestamppb.New(a.DecidedAt.Time)
			}
			if a.EntityID != nil {
				item.EntityCode = codes[*a.EntityID]
			}
			if a.AccountID != nil {
				item.AccountId = a.AccountID.String()
				err := readaudit.Record(ctx, tx, tenantID, id.New(s.clock), s.clock.Now(), authz.From(ctx).Subject, "ListApprovals", *a.AccountID)
				if err != nil {
					return err
				}
			}
			out.Approvals = append(out.Approvals, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}
