// Package accounts is what every command on an account shares (the balance
// lock, available, the rejection reasons) and the constraint and close
// commands. It runs inside the database transaction of the command.
package accounts

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

// Rejection reasons of more than one package.
const (
	NotFound          = "account_not_found"
	Closed            = "account_closed"
	DebitsBlocked     = "debits_blocked"
	InsufficientFunds = "insufficient_funds"
	HoldNotFound      = "hold_not_found" // not an open hold of the account
	BalanceNotZero    = "balance_not_zero"
	HoldsOpen         = "holds_open"
	CreditsBlocked    = "credits_blocked"
	SweepHoldIncoming = "sweep_hold_incoming" // an incoming hold reserves nothing, so it cannot take a sweep
)

const Open = "open"

// IncomingHold is the hold kind that counts in pending_credit.
const IncomingHold = "incoming"

// Available is what a checked account may still spend.
func Available(b store.Balance) money.Amount {
	return b.Booked.Sub(b.PendingDebit).Sub(b.Reserved).Add(b.CreditLimit)
}

// Short reports whether a change must be rejected for lack of funds: the
// account is checked, the change lowers available, and leaves it below the
// floor. A change that does not lower available is accepted even while the
// account is overdrawn.
func Short(a store.Account, before, after, floor money.Amount) bool {
	return a.Checked && after.Cmp(before) < 0 && after.Cmp(floor) < 0
}

// Over reports whether a change must be rejected on a checked debit-normal
// account: it raises booked and leaves it above zero, so the bank would owe
// on an account that only holds what it is owed. As Short, a change that
// does not raise booked is accepted whatever the balance.
func Over(a store.Account, before, after money.Amount) bool {
	return a.Checked && a.NormalSide == "D" && after.Cmp(before) > 0 && after.Sign() > 0
}

// Lock takes the balance lock of one account and then reads the account. It
// returns nil for both when the account does not exist.
func Lock(ctx context.Context, q *store.Queries, accountID id.ID) (*store.Balance, *store.Account, error) {
	balances, err := q.LockBalances(ctx, []id.ID{accountID})
	if err != nil || len(balances) == 0 {
		return nil, nil, err
	}
	rows, err := q.GetAccounts(ctx, []id.ID{accountID})
	if err != nil {
		return nil, nil, err
	}
	return &balances[0], &rows[0], nil // a balances row exists exactly when the accounts row does
}

type Constraints struct {
	AccountID    id.ID
	BlockDebits  bool
	BlockCredits bool
	Allowlist    []string // nil allows every type code
	CreditLimit  money.Amount
	SweepHoldID  *id.ID
}

type Result struct {
	Rejection string
	Balance   store.Balance
}

// SweepRejection says why a hold cannot take the account's sweep flag.
func SweepRejection(ctx context.Context, q *store.Queries, accountID, holdID id.ID) (string, error) {
	h, err := q.GetOpenHold(ctx, store.GetOpenHoldParams{HoldID: holdID, AccountID: accountID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return HoldNotFound, nil
	case err != nil:
		return "", err
	case h.HoldKind == IncomingHold:
		return SweepHoldIncoming, nil
	}
	return "", nil
}

// SetConstraints replaces the constraints of an open account.
func SetConstraints(ctx context.Context, q *store.Queries, in Constraints) (Result, error) {
	b, a, err := Lock(ctx, q, in.AccountID)
	switch {
	case err != nil:
		return Result{}, err
	case b == nil:
		return Result{Rejection: NotFound}, nil
	case a.Status != Open:
		return Result{Rejection: Closed}, nil
	}
	if in.SweepHoldID != nil {
		if rejection, err := SweepRejection(ctx, q, in.AccountID, *in.SweepHoldID); err != nil || rejection != "" {
			return Result{Rejection: rejection}, err
		}
	}
	err = q.SetAccountConstraints(ctx, store.SetAccountConstraintsParams{
		AccountID: in.AccountID, BlockDebits: in.BlockDebits, BlockCredits: in.BlockCredits,
		TypeCodeAllowlist: in.Allowlist, SweepHoldID: in.SweepHoldID,
	})
	if err != nil {
		return Result{}, err
	}
	b.CreditLimit = in.CreditLimit
	return Result{Balance: *b}, q.SetCreditLimit(ctx, store.SetCreditLimitParams{AccountID: in.AccountID, CreditLimit: in.CreditLimit})
}

// Close closes an account that has zero in all balances and no open hold.
func Close(ctx context.Context, q *store.Queries, accountID id.ID) (Result, error) {
	b, a, err := Lock(ctx, q, accountID)
	switch {
	case err != nil:
		return Result{}, err
	case b == nil:
		return Result{Rejection: NotFound}, nil
	case a.Status != Open:
		return Result{Rejection: Closed}, nil
	case !b.Booked.IsZero() || !b.PendingDebit.IsZero() || !b.Reserved.IsZero() || !b.PendingCredit.IsZero():
		return Result{Rejection: BalanceNotZero}, nil
	}
	open, err := q.CountOpenHolds(ctx, accountID)
	if err != nil {
		return Result{}, err
	}
	if open > 0 { // a hold of amount 0
		return Result{Rejection: HoldsOpen}, nil
	}
	return Result{Balance: *b}, q.CloseAccount(ctx, accountID)
}
