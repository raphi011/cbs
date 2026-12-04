package api

import (
	"context"
	"errors"
	"slices"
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
	"github.com/raphi011/cbs/core/internal/fees"
	"github.com/raphi011/cbs/core/internal/identifiers"
	"github.com/raphi011/cbs/core/internal/intents"
	"github.com/raphi011/cbs/core/internal/parties"
	"github.com/raphi011/cbs/core/internal/postingrules"
	"github.com/raphi011/cbs/core/internal/products"
	"github.com/raphi011/cbs/core/internal/readaudit"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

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
			p, err := func() (prepared, error) {
				// A manual adjustment and a fee have commands of their own.
				if slices.Contains(reservedCodes, m.GetTypeCode()) {
					return prepared{rejection: "type_code_reserved"}, nil
				}
				account, err := accounts.Get(ctx, tx, accountID)
				switch {
				case errors.Is(err, accounts.ErrNotFound):
					return prepared{rejection: "account_not_found"}, nil
				case err != nil:
					return prepared{}, err
				case account.Status != accounts.StatusActive:
					return prepared{rejection: "account_not_active"}, nil
				}
				return posting(ctx, tx, account, m.GetTypeCode(), m.GetAmount(), m.GetValueDate(), ledgerMeta)
			}()
			p.accountID, resp.RejectionReason = &accountID, p.rejection
			return p, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// posting builds the Ledger transaction of a type code on an account: the
// customer's posting and the one on the rule's internal account.
func posting(ctx context.Context, tx pgx.Tx, account accounts.Account, typeCode, amount, valueDate string, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
	rule, err := postingrules.Resolve(ctx, tx, typeCode, account.AssetID, account.EntityID)
	if errors.Is(err, postingrules.ErrNotFound) {
		return prepared{rejection: "type_code_unknown"}, nil
	}
	if err != nil {
		return prepared{}, err
	}
	customer, other := ledgerv1.Direction_DIRECTION_CREDIT, ledgerv1.Direction_DIRECTION_DEBIT
	if rule.CustomerDirection == postingrules.Debit {
		customer, other = other, customer
	}
	input := func(ledgerAccountID id.ID, d ledgerv1.Direction) *ledgerv1.PostingInput {
		return &ledgerv1.PostingInput{
			AccountId: ledgerAccountID.String(), EntityId: account.EntityID.String(), AssetId: account.AssetID.String(),
			Direction: d, Amount: amount, ValueDate: valueDate,
		}
	}
	return prepared{ledgerRequest: &ledgerv1.PostTransactionRequest{
		Meta: ledgerMeta, TypeCode: typeCode,
		Postings: []*ledgerv1.PostingInput{input(account.LedgerAccountID, customer), input(rule.LedgerAccountID, other)},
	}}, nil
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
func (s *Service) account(ctx context.Context, operation, text string, also ...func(pgx.Tx, accounts.Account, string) error) (account accounts.Account, productCode string, err error) {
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
		for _, read := range also {
			if err := read(tx, account, productCode); err != nil {
				return err
			}
		}
		return readaudit.Record(ctx, tx, tenantID, id.New(s.clock), s.clock.Now(), authz.From(ctx).Subject, operation, accountID)
	})
	return account, productCode, err
}

func (s *Service) GetAccount(ctx context.Context, req *connect.Request[corev1.GetAccountRequest]) (*connect.Response[corev1.GetAccountResponse], error) {
	var account *corev1.Account
	_, _, err := s.account(ctx, "GetAccount", req.Msg.GetAccountId(), func(tx pgx.Tx, a accounts.Account, productCode string) (err error) {
		account, err = describeAccount(ctx, tx, a, productCode)
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetAccountResponse{Account: account}), nil
}

// ListAccounts shows the newest accounts; each one is a read of that account.
func (s *Service) ListAccounts(ctx context.Context, _ *connect.Request[corev1.ListAccountsRequest]) (*connect.Response[corev1.ListAccountsResponse], error) {
	out := &corev1.ListAccountsResponse{}
	err := s.inTx(ctx, func(tx pgx.Tx, tenantID id.ID) error {
		// shortcut: a few queries per account and no pages; join and page
		// when staff need more than the newest 100.
		list, err := accounts.ListNewest(ctx, tx, 100)
		if err != nil {
			return err
		}
		for _, a := range list {
			productCode, err := products.Code(ctx, tx, a.ProductID)
			if err != nil {
				return err
			}
			account, err := describeAccount(ctx, tx, a, productCode)
			if err != nil {
				return err
			}
			if err := s.read(ctx, tx, tenantID, "ListAccounts", a.AccountID); err != nil {
				return err
			}
			out.Accounts = append(out.Accounts, account)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

// describeAccount is an account as the queries show it: with its parties,
// fees and identifiers.
func describeAccount(ctx context.Context, tx pgx.Tx, a accounts.Account, productCode string) (*corev1.Account, error) {
	roles, err := parties.Roles(ctx, tx, a.AccountID)
	if err != nil {
		return nil, err
	}
	charges, err := fees.List(ctx, tx, a.AccountID)
	if err != nil {
		return nil, err
	}
	named, err := identifiers.List(ctx, tx, a.AccountID)
	if err != nil {
		return nil, err
	}
	account := &corev1.Account{
		AccountId: a.AccountID.String(), ProductCode: productCode, ProductVersion: a.ProductVersion, Status: a.Status,
		AssetId: a.AssetID.String(), OpenedAt: timestamppb.New(a.OpenedAt.Time),
		BlockDebits: a.BlockDebits, BlockCredits: a.BlockCredits,
	}
	for _, r := range roles {
		p := &corev1.AccountParty{PartyId: r.PartyID, Status: corev1.PartyStatus_PARTY_STATUS_UNVERIFIED}
		if r.Status == parties.Verified {
			p.Status = corev1.PartyStatus_PARTY_STATUS_VERIFIED
		}
		for role, name := range partyRoles {
			if name == r.Role {
				p.Role = role
			}
		}
		account.Parties = append(account.Parties, p)
	}
	for _, c := range charges {
		account.Fees = append(account.Fees, toFee(c))
	}
	for _, i := range named {
		account.Identifiers = append(account.Identifiers, toIdentifier(i))
	}
	return account, nil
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
