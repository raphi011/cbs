package api

import (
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
	portsv1 "github.com/raphi011/cbs/api/gen/cbs/ports/v1"
	"github.com/raphi011/cbs/core/internal/accounts"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/intents"
	"github.com/raphi011/cbs/core/internal/postingrules"
	"github.com/raphi011/cbs/core/internal/suspense"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
	"github.com/raphi011/cbs/platform/tenant"
)

// suspenseReason is a reason as the tables and events have it.
func suspenseReason(r corev1.SuspenseReason) string { return enumText("SUSPENSE_REASON_", r) }

func (s *Service) OpenSuspenseItem(ctx context.Context, req *connect.Request[corev1.OpenSuspenseItemRequest]) (*connect.Response[corev1.OpenSuspenseItemResponse], error) {
	m := req.Msg
	reason := suspenseReason(m.GetReason())
	if !slices.Contains(suspense.Reasons, reason) {
		return nil, invalid("reason: must be set")
	}
	if reason == suspense.Screening {
		return nil, invalid("reason: a screening item is opened by the veto of a hook, not by a caller")
	}
	if err := text("asset_code", m.GetAssetCode()); err != nil {
		return nil, err
	}
	if err := text("entity_code", m.GetEntityCode()); err != nil {
		return nil, err
	}
	if err := positive("amount", m.GetAmount()); err != nil {
		return nil, err
	}
	if err := booking(ctx, m.GetTypeCode(), m.GetDetails()); err != nil {
		return nil, err
	}
	if m.GetDetails().GetEndToEndRef() == "" {
		return nil, invalid("details.end_to_end_ref: must be set")
	}
	amount, _ := money.Parse(m.GetAmount())
	resp := &corev1.OpenSuspenseItemResponse{}
	hash := hashWith(m.GetDetails(), "OpenSuspenseItem", reason, m.GetTypeCode(), m.GetAssetCode(), m.GetEntityCode(), m.GetAmount())
	err := s.run(ctx, req.Header(), m.GetMeta(), "OpenSuspenseItem", hash, resp,
		func(tx pgx.Tx, tenantID id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			p, err := func() (prepared, error) {
				if reserved(m.GetTypeCode()) {
					return prepared{rejection: "type_code_reserved"}, nil
				}
				assetID, entityID, rejection, err := place(ctx, tx, m.GetAssetCode(), m.GetEntityCode())
				if err != nil || rejection != "" {
					return prepared{rejection: rejection}, err
				}
				on := &suspenseLeg{suspense.AccountCode(reason), postingrules.Credit}
				postings, rejection, err := legs(ctx, tx, m.GetTypeCode(), assetID, entityID, nil, on, m.GetAmount(), "")
				if err != nil || rejection != "" {
					return prepared{rejection: rejection}, err
				}
				itemID, d := id.New(s.clock), m.GetDetails()
				err = suspense.Begin(ctx, tx, suspense.New{
					TenantID: tenantID, ItemID: itemID, Reason: reason, AssetID: assetID, EntityID: entityID, Amount: amount,
					TypeCode: m.GetTypeCode(), EndToEndRef: d.GetEndToEndRef(), AnswersRef: d.GetAnswersRef(),
					CounterpartyName: d.GetCounterpartyName(), ReferenceText: d.GetReferenceText(), Identifier: d.GetIdentifier(),
					OpenedBy: authz.From(ctx).Subject, OpenedAt: pgtype.Timestamptz{Time: s.clock.Now(), Valid: true},
				})
				meta := metadata(d)
				meta[MetaSuspenseItem] = itemID.String()
				return prepared{ledgerRequest: &ledgerv1.PostTransactionRequest{
					Meta: ledgerMeta, TypeCode: m.GetTypeCode(), Postings: postings, Metadata: meta,
				}}, err
			}()
			resp.RejectionReason = p.rejection
			return p, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// itemOf is the suspense item a stored Ledger request is about.
func itemOf(ctx context.Context, tx pgx.Tx, in intents.Intent) (suspense.Item, error) {
	var request ledgerv1.PostTransactionRequest
	if err := proto.Unmarshal(in.LedgerRequest, &request); err != nil {
		return suspense.Item{}, err
	}
	itemID, err := id.Parse(request.GetMetadata()[MetaSuspenseItem])
	if err != nil {
		return suspense.Item{}, fmt.Errorf("intent %s: suspense item: %w", in.IntentID, err)
	}
	return suspense.Lock(ctx, tx, itemID)
}

func applyOpenSuspenseItem(ctx context.Context, s *Service, tx pgx.Tx, in intents.Intent, answer proto.Message) (proto.Message, string, error) {
	a := answer.(*ledgerv1.PostTransactionResponse)
	item, err := itemOf(ctx, tx, in)
	if err != nil {
		return nil, "", err
	}
	if a.GetRejectionReason() != "" {
		return &corev1.OpenSuspenseItemResponse{RejectionReason: a.GetRejectionReason()}, a.GetRejectionReason(), suspense.Fail(ctx, tx, item.ItemID)
	}
	transactionID, err := id.Parse(a.GetTransactionId())
	if err != nil {
		return nil, "", err
	}
	if err := suspense.Opened(ctx, tx, item.ItemID, transactionID); err != nil {
		return nil, "", err
	}
	err = s.emit(ctx, tx, in.TenantID, item.ItemID, &item.EntityID, originOf(in), func(e *eventsv1.Event) {
		e.Payload = &eventsv1.Event_SuspenseItemOpened{SuspenseItemOpened: &eventsv1.SuspenseItemOpened{
			ItemId: item.ItemID.String(), Reason: item.Reason, AssetId: item.AssetID.String(), EntityId: item.EntityID.String(),
			Amount: item.Amount.String(), TransactionId: a.GetTransactionId(), EndToEndRef: item.EndToEndRef,
		}}
	})
	return &corev1.OpenSuspenseItemResponse{ItemId: item.ItemID.String(), TransactionId: a.GetTransactionId()}, "", err
}

func (s *Service) ClearSuspenseItem(ctx context.Context, req *connect.Request[corev1.ClearSuspenseItemRequest]) (*connect.Response[corev1.ClearSuspenseItemResponse], error) {
	m := req.Msg
	itemID, err := parseID("item_id", m.GetItemId())
	if err != nil {
		return nil, err
	}
	var accountID *id.ID
	switch r := m.GetResolution().(type) {
	case *corev1.ClearSuspenseItemRequest_ApplyToAccountId:
		a, err := parseID("apply_to_account_id", r.ApplyToAccountId)
		if err != nil {
			return nil, err
		}
		accountID = &a
	case *corev1.ClearSuspenseItemRequest_ReturnToSender:
		if !r.ReturnToSender {
			return nil, invalid("return_to_sender: must be true")
		}
	case *corev1.ClearSuspenseItemRequest_FreezeOnAccountId:
		a, err := parseID("freeze_on_account_id", r.FreezeOnAccountId)
		if err != nil {
			return nil, err
		}
		accountID = &a
	default:
		return nil, invalid("resolution: apply_to_account_id, return_to_sender or freeze_on_account_id must be set")
	}
	resp := &corev1.ClearSuspenseItemResponse{}
	applyTo := "" // a return
	if accountID != nil {
		applyTo = accountID.String()
	}
	hash := commandlog.Hash("ClearSuspenseItem", itemID.String(), applyTo, strconv.FormatBool(m.GetFreezeOnAccountId() != ""))
	err = s.request(ctx, req, m.GetMeta(), hash, resp, accountID,
		&corev1.PendingCommand{Command: &corev1.PendingCommand_ClearSuspenseItem{ClearSuspenseItem: m}},
		func(rejection, approvalID string) { resp.RejectionReason, resp.ApprovalId = rejection, approvalID })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// checkClearing says why a suspense item cannot be cleared as the command
// asks. a is the account to apply it to, read by the caller; nil for a
// return. With lock the item's row is locked, after the account's.
func checkClearing(ctx context.Context, tx pgx.Tx, c *corev1.ClearSuspenseItemRequest, a *accounts.Account, lock bool) (item suspense.Item, rejection string, err error) {
	itemID, err := id.Parse(c.GetItemId())
	if err != nil {
		return item, "", err
	}
	get := suspense.Get
	if lock {
		get = suspense.Lock
	}
	item, err = get(ctx, tx, itemID)
	switch {
	case errors.Is(err, suspense.ErrNotFound):
		return item, "suspense_item_not_found", nil
	case err != nil:
		return item, "", err
	case item.Status != suspense.Open:
		return item, "suspense_item_not_open", nil
	case a == nil:
		return item, "", nil
	case a.Status != accounts.StatusActive:
		return item, "account_not_active", nil
	case c.GetFreezeOnAccountId() != "" && item.Reason != suspense.Screening:
		return item, "suspense_item_not_screening", nil
	case c.GetFreezeOnAccountId() != "" && a.FreezeHoldID == nil:
		// The freeze is a decision of its own, with its own checker.
		return item, "account_not_frozen", nil
	case a.AssetID != item.AssetID:
		return item, "asset_mismatch", nil
	case a.EntityID != item.EntityID:
		// Across entities the transaction needs intercompany legs (M4).
		return item, "entity_mismatch", nil
	}
	return item, "", nil
}

// clearSuspenseItem is the approved clearing: the item is taken, and the
// Ledger is asked for the posting out of the suspense account. a is the
// account to apply it to, locked; nil for a return. frozen: the account is
// frozen and the clearing asked for that, so its sweep flag puts the amount
// into the freeze hold.
func clearSuspenseItem(ctx context.Context, tx pgx.Tx, item suspense.Item, a *accounts.Account, frozen bool, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
	typeCode, customer := suspense.ReturnTypeCode(item.TypeCode), (*id.ID)(nil)
	var accountID *id.ID
	if a != nil {
		typeCode, customer, accountID = suspense.ApplyTypeCode(item.Reason), &a.LedgerAccountID, &a.AccountID
	}
	on := &suspenseLeg{suspense.AccountCode(item.Reason), postingrules.Debit}
	postings, rejection, err := legs(ctx, tx, typeCode, item.AssetID, item.EntityID, customer, on, item.Amount.String(), "")
	if err != nil || rejection != "" {
		return prepared{accountID: accountID, rejection: rejection}, err
	}
	// The payment's details go with the money; a return answers the payment.
	d := &corev1.PaymentDetails{
		EndToEndRef: item.EndToEndRef, AnswersRef: item.AnswersRef, CounterpartyName: item.CounterpartyName,
		ReferenceText: item.ReferenceText, Identifier: item.Identifier,
	}
	if a == nil {
		d.AnswersRef = item.EndToEndRef
	}
	meta := metadata(d)
	meta[MetaSuspenseItem] = item.ItemID.String()
	return prepared{accountID: accountID, ledgerRequest: &ledgerv1.PostTransactionRequest{
		Meta: ledgerMeta, TypeCode: typeCode, Postings: postings, Metadata: meta,
	}}, suspense.StartClearing(ctx, tx, item.ItemID, accountID, frozen)
}

func applyClearSuspenseItem(ctx context.Context, s *Service, tx pgx.Tx, in intents.Intent, answer proto.Message) (proto.Message, string, error) {
	a := answer.(*ledgerv1.PostTransactionResponse)
	item, err := itemOf(ctx, tx, in)
	if err != nil {
		return nil, "", err
	}
	resp := &corev1.ApproveResponse{RejectionReason: a.GetRejectionReason(), TransactionId: a.GetTransactionId()}
	account := ""
	if item.AppliedAccountID != nil {
		account = item.AppliedAccountID.String()
		resp.AccountId = account
	}
	if a.GetRejectionReason() != "" {
		// Such as credits_blocked: the item is open again, for another clearing.
		return resp, a.GetRejectionReason(), suspense.Reopen(ctx, tx, item.ItemID)
	}
	transactionID, err := id.Parse(a.GetTransactionId())
	if err != nil {
		return nil, "", err
	}
	if err := suspense.Clear(ctx, tx, item.ItemID, transactionID, in.Actor, s.clock.Now()); err != nil {
		return nil, "", err
	}
	err = s.emit(ctx, tx, in.TenantID, item.ItemID, &item.EntityID, originOf(in), func(e *eventsv1.Event) {
		e.Payload = &eventsv1.Event_SuspenseItemCleared{SuspenseItemCleared: &eventsv1.SuspenseItemCleared{
			ItemId: item.ItemID.String(), Resolution: *item.Resolution, AccountId: account,
			TransactionId: a.GetTransactionId(), EndToEndRef: item.EndToEndRef,
		}}
	})
	return resp, "", err
}

func toSuspenseItem(i suspense.Item) *corev1.SuspenseItem {
	out := &corev1.SuspenseItem{
		ItemId: i.ItemID.String(), Reason: corev1.SuspenseReason(corev1.SuspenseReason_value["SUSPENSE_REASON_"+strings.ToUpper(i.Reason)]),
		Status: i.Status, AssetId: i.AssetID.String(), EntityId: i.EntityID.String(), Amount: i.Amount.String(), TypeCode: i.TypeCode,
		Details: &corev1.PaymentDetails{
			EndToEndRef: i.EndToEndRef, AnswersRef: i.AnswersRef, CounterpartyName: i.CounterpartyName,
			ReferenceText: i.ReferenceText, Identifier: i.Identifier,
		},
		OpenedAt: timestamppb.New(i.OpenedAt.Time),
	}
	if i.OpenedTx != nil {
		out.OpenedTransactionId = i.OpenedTx.String()
	}
	if i.Resolution != nil {
		out.Resolution = *i.Resolution
	}
	if i.AppliedAccountID != nil {
		out.AppliedAccountId = i.AppliedAccountID.String()
	}
	if i.ClearedTx != nil {
		out.ClearedTransactionId, out.ClearedBy, out.ClearedAt = i.ClearedTx.String(), *i.ClearedBy, timestamppb.New(i.ClearedAt.Time)
	}
	return out
}

func (s *Service) ListSuspenseItems(ctx context.Context, req *connect.Request[corev1.ListSuspenseItemsRequest]) (*connect.Response[corev1.ListSuspenseItemsResponse], error) {
	status := req.Msg.GetStatus()
	if status == "" {
		status = suspense.Open
	}
	if !slices.Contains(suspense.Statuses, status) {
		return nil, invalid("status: must be one of %v", suspense.Statuses)
	}
	out := &corev1.ListSuspenseItemsResponse{}
	err := s.inTx(ctx, func(tx pgx.Tx, _ id.ID) error {
		of, err := scope(ctx, tx, "")
		if err != nil {
			return err
		}
		items, err := suspense.List(ctx, tx, status, of)
		for _, i := range items {
			out.Items = append(out.Items, toSuspenseItem(i))
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

// SuspenseControl compares, for every tenant, what the items say each
// suspense account holds with its balance at the Ledger, and returns the
// differences as text. An item whose opening or clearing the Ledger has
// booked and Core has not recorded yet is a difference until it is.
func (s *Service) SuspenseControl(ctx context.Context, tenantID id.ID) (differences []string, err error) {
	ctx = tenant.With(ctx, tenantID)
	type account struct {
		reason          string
		assetID, entity id.ID
	}
	want := map[id.ID]money.Amount{}
	named := map[id.ID]account{}
	err = s.router.InTx(ctx, func(tx pgx.Tx) error {
		accountsOf, err := postingrules.InternalAccounts(ctx, tx, suspense.AccountCode(""))
		if err != nil {
			return err
		}
		byPlace := map[account]id.ID{}
		for _, a := range accountsOf {
			k := account{strings.TrimPrefix(a.Code, suspense.AccountCode("")), a.AssetID, a.EntityID}
			byPlace[k], named[a.LedgerAccountID], want[a.LedgerAccountID] = a.LedgerAccountID, k, money.Amount{}
		}
		totals, err := suspense.Totals(ctx, tx)
		for _, t := range totals {
			ledgerAccountID, ok := byPlace[account{t.Reason, t.AssetID, t.EntityID}]
			if !ok {
				differences = append(differences, fmt.Sprintf("items of %s in asset %s and entity %s have no suspense account", t.Reason, t.AssetID, t.EntityID))
				continue
			}
			want[ledgerAccountID] = t.Amount
		}
		return err
	})
	if err != nil || len(want) == 0 {
		return differences, err
	}
	ids := make([]string, 0, len(want))
	for ledgerAccountID := range want {
		ids = append(ids, ledgerAccountID.String())
	}
	resp, err := s.ledger.GetBalances(ctx, connect.NewRequest(&ledgerv1.GetBalancesRequest{AccountIds: ids}))
	if err != nil {
		return nil, err
	}
	for _, b := range resp.Msg.GetBalances() {
		ledgerAccountID, err := id.Parse(b.GetAccountId())
		if err != nil {
			return nil, err
		}
		if b.GetBooked() != want[ledgerAccountID].String() {
			a := named[ledgerAccountID]
			differences = append(differences, fmt.Sprintf("suspense account of %s in asset %s and entity %s: the Ledger has %s, the items %s",
				a.reason, a.assetID, a.entity, b.GetBooked(), want[ledgerAccountID]))
		}
	}
	slices.Sort(differences)
	return differences, nil
}

// diverted records a vetoed credit that the Ledger booked to screening
// suspense: the item, open from the start, and the command as rejected with
// the item's id. A diversion the Ledger refused leaves nothing.
func (s *Service) diverted(ctx context.Context, tx pgx.Tx, in intents.Intent, a *ledgerv1.PostTransactionResponse) (proto.Message, string, error) {
	if r := a.GetRejectionReason(); r != "" {
		return &corev1.PostTransactionResponse{RejectionReason: r}, r, nil
	}
	var divert ledgerv1.PostTransactionRequest
	var asked portsv1.PreCommitRequest
	if err := errors.Join(proto.Unmarshal(in.DivertRequest, &divert), proto.Unmarshal(in.HookRequest, &asked)); err != nil {
		return nil, "", err
	}
	itemID, err := id.Parse(divert.GetMetadata()[MetaSuspenseItem])
	if err != nil {
		return nil, "", fmt.Errorf("intent %s: suspense item: %w", in.IntentID, err)
	}
	transactionID, err := id.Parse(a.GetTransactionId())
	if err != nil {
		return nil, "", err
	}
	amount, err := money.Parse(asked.GetAmount())
	if err != nil {
		return nil, "", err
	}
	account, err := accounts.Get(ctx, tx, *in.AccountID)
	if err != nil {
		return nil, "", err
	}
	err = suspense.Begin(ctx, tx, suspense.New{
		TenantID: in.TenantID, ItemID: itemID, Reason: suspense.Screening, AssetID: account.AssetID, EntityID: account.EntityID, Amount: amount,
		TypeCode: divert.GetTypeCode(), EndToEndRef: asked.GetEndToEndRef(), AnswersRef: asked.GetAnswersRef(),
		CounterpartyName: asked.GetCounterpartyName(), ReferenceText: asked.GetReferenceText(), Identifier: asked.GetIdentifier(),
		OpenedBy: in.Actor, OpenedAt: pgtype.Timestamptz{Time: s.clock.Now(), Valid: true},
	})
	if err != nil {
		return nil, "", err
	}
	if err := suspense.Opened(ctx, tx, itemID, transactionID); err != nil {
		return nil, "", err
	}
	err = s.emit(ctx, tx, in.TenantID, itemID, &account.EntityID, originOf(in), func(e *eventsv1.Event) {
		e.Payload = &eventsv1.Event_SuspenseItemOpened{SuspenseItemOpened: &eventsv1.SuspenseItemOpened{
			ItemId: itemID.String(), Reason: suspense.Screening, AssetId: account.AssetID.String(), EntityId: account.EntityID.String(),
			Amount: asked.GetAmount(), TransactionId: a.GetTransactionId(), EndToEndRef: asked.GetEndToEndRef(),
		}}
	})
	return &corev1.PostTransactionResponse{
		RejectionReason: screeningDiverted, TransactionId: a.GetTransactionId(), BookedAt: a.GetBookedAt(), SuspenseItemId: itemID.String(),
	}, screeningDiverted, err
}
