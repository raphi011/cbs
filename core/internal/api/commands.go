package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/core/internal/accounts"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/intents"
	"github.com/raphi011/cbs/core/internal/postingrules"
	"github.com/raphi011/cbs/core/internal/products"
	"github.com/raphi011/cbs/core/internal/readaudit"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

func (s *Service) OpenAccount(ctx context.Context, req *connect.Request[corev1.OpenAccountRequest]) (*connect.Response[corev1.OpenAccountResponse], error) {
	m := req.Msg
	if m.GetProductCode() == "" {
		return nil, invalid("product_code: must be set")
	}
	resp := &corev1.OpenAccountResponse{}
	err := s.run(ctx, req.Header(), m.GetMeta(), "OpenAccount", commandlog.Hash("OpenAccount", m.GetProductCode()), resp,
		func(tx pgx.Tx, tenantID id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			product, err := products.Latest(ctx, tx, m.GetProductCode())
			if errors.Is(err, products.ErrNotFound) {
				resp.RejectionReason = "product_not_found"
				return prepared{rejection: resp.RejectionReason}, nil
			}
			if err != nil {
				return prepared{}, err
			}
			accountID := id.New(s.clock)
			err = accounts.Begin(ctx, tx, tenantID, accountID, product.ProductID, product.Version,
				authz.From(ctx).Subject, m.GetMeta().GetIdempotencyKey(), s.clock.Now())
			return prepared{accountID: &accountID, ledgerRequest: &ledgerv1.OpenAccountRequest{
				Meta: ledgerMeta, EntityId: product.EntityID.String(), AssetId: product.AssetID.String(), Checked: true,
			}}, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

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
	err := accounts.Opened(ctx, tx, in.TenantID, *in.AccountID, ids[0], ids[1], ids[2], in.Actor, in.IdempotencyKey, s.clock.Now())
	return &corev1.OpenAccountResponse{AccountId: in.AccountID.String()}, "", err
}

func (s *Service) PostTransaction(ctx context.Context, req *connect.Request[corev1.PostTransactionRequest]) (*connect.Response[corev1.PostTransactionResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	if m.GetTypeCode() == "" {
		return nil, invalid("type_code: must be set")
	}
	if amount, err := money.Parse(m.GetAmount()); err != nil || amount.Sign() <= 0 {
		return nil, invalid("amount: must be an integer greater than 0 in canonical form")
	}
	if m.GetValueDate() != "" {
		if _, err := time.Parse(time.DateOnly, m.GetValueDate()); err != nil {
			return nil, invalid("value_date: not a date in the form YYYY-MM-DD")
		}
	}
	resp := &corev1.PostTransactionResponse{}
	hash := commandlog.Hash("PostTransaction", m.GetTypeCode(), accountID.String(), m.GetAmount(), m.GetValueDate())
	err = s.run(ctx, req.Header(), m.GetMeta(), "PostTransaction", hash, resp,
		func(tx pgx.Tx, _ id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			reject := func(reason string) (prepared, error) {
				resp.RejectionReason = reason
				return prepared{accountID: &accountID, rejection: reason}, nil
			}
			account, err := accounts.Get(ctx, tx, accountID)
			switch {
			case errors.Is(err, accounts.ErrNotFound):
				return reject("account_not_found")
			case err != nil:
				return prepared{}, err
			case account.Status != accounts.StatusActive:
				return reject("account_not_active")
			}
			rule, err := postingrules.Resolve(ctx, tx, m.GetTypeCode(), account.AssetID, account.EntityID)
			if errors.Is(err, postingrules.ErrNotFound) {
				return reject("type_code_unknown")
			}
			if err != nil {
				return prepared{}, err
			}
			customer, other := ledgerv1.Direction_DIRECTION_CREDIT, ledgerv1.Direction_DIRECTION_DEBIT
			if rule.CustomerDirection == postingrules.Debit {
				customer, other = other, customer
			}
			posting := func(ledgerAccountID id.ID, d ledgerv1.Direction) *ledgerv1.PostingInput {
				return &ledgerv1.PostingInput{
					AccountId: ledgerAccountID.String(), EntityId: account.EntityID.String(), AssetId: account.AssetID.String(),
					Direction: d, Amount: m.GetAmount(), ValueDate: m.GetValueDate(),
				}
			}
			return prepared{accountID: &accountID, ledgerRequest: &ledgerv1.PostTransactionRequest{
				Meta: ledgerMeta, TypeCode: m.GetTypeCode(),
				Postings: []*ledgerv1.PostingInput{posting(account.LedgerAccountID, customer), posting(rule.LedgerAccountID, other)},
			}}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func applyPostTransaction(ctx context.Context, _ *Service, tx pgx.Tx, in intents.Intent, answer proto.Message) (proto.Message, string, error) {
	a := answer.(*ledgerv1.PostTransactionResponse)
	resp := &corev1.PostTransactionResponse{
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

func toBalance(b *ledgerv1.Balance) *corev1.Balance {
	return &corev1.Balance{
		Booked: b.GetBooked(), PendingDebit: b.GetPendingDebit(), Reserved: b.GetReserved(),
		CreditLimit: b.GetCreditLimit(), Available: b.GetAvailable(),
	}
}

// account reads an account for a query, and records that the caller was
// shown it; an unknown one is not_found. The record commits before the
// answer, so a read that then fails at the Ledger is recorded too.
func (s *Service) account(ctx context.Context, operation, text string) (account accounts.Account, productCode string, err error) {
	accountID, err := parseID("account_id", text)
	if err != nil {
		return account, "", err
	}
	err = s.inTx(ctx, func(tx pgx.Tx, tenantID id.ID) error {
		if account, err = accounts.Get(ctx, tx, accountID); errors.Is(err, accounts.ErrNotFound) {
			return connect.NewError(connect.CodeNotFound, errors.New("account not found"))
		} else if err != nil {
			return err
		}
		if productCode, err = products.Code(ctx, tx, account.ProductID); err != nil {
			return err
		}
		return readaudit.Record(ctx, tx, tenantID, id.New(s.clock), s.clock.Now(), authz.From(ctx).Subject, operation, accountID)
	})
	return account, productCode, err
}

func (s *Service) GetAccount(ctx context.Context, req *connect.Request[corev1.GetAccountRequest]) (*connect.Response[corev1.GetAccountResponse], error) {
	a, productCode, err := s.account(ctx, "GetAccount", req.Msg.GetAccountId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetAccountResponse{Account: &corev1.Account{
		AccountId: a.AccountID.String(), ProductCode: productCode, ProductVersion: a.ProductVersion, Status: a.Status,
		AssetId: a.AssetID.String(), OpenedAt: timestamppb.New(a.OpenedAt.Time),
	}}), nil
}

// Core stores no balance: both queries below read the Ledger.

func (s *Service) GetBalance(ctx context.Context, req *connect.Request[corev1.GetBalanceRequest]) (*connect.Response[corev1.GetBalanceResponse], error) {
	a, _, err := s.account(ctx, "GetBalance", req.Msg.GetAccountId())
	if err != nil {
		return nil, err
	}
	resp, err := s.ledger.GetBalances(ctx, connect.NewRequest(&ledgerv1.GetBalancesRequest{AccountIds: []string{a.LedgerAccountID.String()}}))
	if err != nil || len(resp.Msg.GetBalances()) != 1 {
		return nil, ledgerUnavailable(ctx, err)
	}
	return connect.NewResponse(&corev1.GetBalanceResponse{Balance: toBalance(resp.Msg.GetBalances()[0])}), nil
}

func (s *Service) ListTransactions(ctx context.Context, req *connect.Request[corev1.ListTransactionsRequest]) (*connect.Response[corev1.ListTransactionsResponse], error) {
	m := req.Msg
	if m.GetBeforeSeq() < 0 || m.GetPageSize() < 0 || m.GetPageSize() > 1000 {
		return nil, invalid("before_seq must not be negative, page_size must be 0 to 1000")
	}
	a, _, err := s.account(ctx, "ListTransactions", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	resp, err := s.ledger.ListPostings(ctx, connect.NewRequest(&ledgerv1.ListPostingsRequest{
		AccountId: a.LedgerAccountID.String(), BeforeSeq: m.GetBeforeSeq(), PageSize: m.GetPageSize(),
	}))
	if err != nil {
		return nil, ledgerUnavailable(ctx, err)
	}
	out := &corev1.ListTransactionsResponse{}
	for _, p := range resp.Msg.GetPostings() {
		out.Entries = append(out.Entries, &corev1.Entry{
			Seq: p.GetSeq(), TransactionId: p.GetTransactionId(), Direction: corev1.Direction(p.GetDirection()),
			Amount: p.GetAmount(), BookedAt: p.GetBookedAt(), BusinessDate: p.GetBusinessDate(),
			ValueDate: p.GetValueDate(), BalanceAfter: p.GetBalanceAfter(),
		})
	}
	return connect.NewResponse(out), nil
}
