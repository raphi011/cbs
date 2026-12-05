// Package accounts is the customer account: one contract with its ledger
// accounts and the history of its status.
package accounts

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/core/internal/accounts/store"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

const (
	StatusOpening = "opening" // the Ledger has not answered yet
	StatusPending = "pending" // open at the Ledger, waiting for its owner to be verified
	StatusActive  = "active"
	StatusClosing = "closing" // closure approved; the balance has to reach zero
	StatusClosed  = "closed"
	roleMain      = "main"
)

var ErrNotFound = errors.New("accounts: not found")

// Account is an account with its main ledger account.
type Account = store.GetAccountRow

func Get(ctx context.Context, db store.DBTX, accountID id.ID) (Account, error) {
	a, err := store.New(db).GetAccount(ctx, accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

// ProductOf is the product of an account, also of one that is still being
// opened.
func ProductOf(ctx context.Context, db store.DBTX, accountID id.ID) (id.ID, error) {
	return store.New(db).ProductOf(ctx, accountID)
}

// ListNewest returns up to limit accounts of the entities, the newest
// first; of every entity if entities is nil.
func ListNewest(ctx context.Context, db store.DBTX, entities []id.ID, limit int32) ([]Account, error) {
	rows, err := store.New(db).ListNewest(ctx, store.ListNewestParams{Entities: entities, Max: limit})
	out := make([]Account, len(rows))
	for i, r := range rows {
		out[i] = Account(r)
	}
	return out, err
}

// Lock is Get with the account's row locked until the transaction ends.
func Lock(ctx context.Context, db store.DBTX, accountID id.ID) (Account, error) {
	a, err := store.New(db).LockAccount(ctx, accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	return Account(a), err
}

// Begin records an account that is being opened: its ledger account does
// not exist yet. Get does not find it until Opened.
func Begin(ctx context.Context, db store.DBTX, tenantID, accountID, productID id.ID, productVersion int32, actor, key string, at time.Time) error {
	q, ts := store.New(db), pgtype.Timestamptz{Time: at, Valid: true}
	err := q.InsertAccount(ctx, store.InsertAccountParams{
		TenantID: tenantID, AccountID: accountID, ProductID: productID, ProductVersion: productVersion,
		Status: StatusOpening, OpenedAt: ts,
	})
	if err != nil {
		return err
	}
	return q.InsertState(ctx, store.InsertStateParams{
		TenantID: tenantID, AccountID: accountID, Status: StatusOpening, Actor: actor, IdempotencyKey: key, ChangedAt: ts,
	})
}

// Opened records the main ledger account of an account that Begin created,
// and gives the account its first status: pending or active.
func Opened(ctx context.Context, db store.DBTX, tenantID, accountID, ledgerAccountID, assetID, entityID id.ID, status, actor, key string, at time.Time) error {
	err := store.New(db).InsertLedgerAccount(ctx, store.InsertLedgerAccountParams{
		TenantID: tenantID, AccountID: accountID, Role: roleMain,
		LedgerAccountID: ledgerAccountID, AssetID: assetID, EntityID: entityID,
	})
	if err != nil {
		return err
	}
	return SetStatus(ctx, db, tenantID, accountID, status, actor, key, at)
}

// SetStatus changes the status and adds it to the account's history.
func SetStatus(ctx context.Context, db store.DBTX, tenantID, accountID id.ID, status, actor, key string, at time.Time) error {
	q := store.New(db)
	if err := q.SetStatus(ctx, store.SetStatusParams{AccountID: accountID, Status: status}); err != nil {
		return err
	}
	return q.InsertState(ctx, store.InsertStateParams{
		TenantID: tenantID, AccountID: accountID, Status: status, Actor: actor, IdempotencyKey: key,
		ChangedAt: pgtype.Timestamptz{Time: at, Valid: true},
	})
}

// Activate makes a pending account active, and reports whether it was
// pending.
func Activate(ctx context.Context, db store.DBTX, tenantID, accountID id.ID, actor, key string, at time.Time) (bool, error) {
	q := store.New(db)
	if n, err := q.Activate(ctx, accountID); err != nil || n == 0 {
		return false, err
	}
	return true, q.InsertState(ctx, store.InsertStateParams{
		TenantID: tenantID, AccountID: accountID, Status: StatusActive, Actor: actor, IdempotencyKey: key,
		ChangedAt: pgtype.Timestamptz{Time: at, Valid: true},
	})
}

// SetConstraints records the constraints the Ledger accepted for the
// account's main ledger account.
func SetConstraints(ctx context.Context, db store.DBTX, accountID id.ID, blockDebits, blockCredits bool, creditLimit money.Amount, freezeHoldID *id.ID) error {
	return store.New(db).SetConstraints(ctx, store.SetConstraintsParams{
		AccountID: accountID, BlockDebits: blockDebits, BlockCredits: blockCredits, CreditLimit: creditLimit, FreezeHoldID: freezeHoldID,
	})
}

// StatusDates are the days, in the zone, on which the account first became
// active and on which its closure was approved; zero if it never was.
func StatusDates(ctx context.Context, db store.DBTX, accountID id.ID, zone string) (activeFrom, closingOn time.Time, err error) {
	d, err := store.New(db).StatusDates(ctx, store.StatusDatesParams{AccountID: accountID, Zone: zone})
	return d.ActiveFrom.Time, d.ClosingOn.Time, err
}

// ListClosing returns the accounts whose closure is approved and not completed.
func ListClosing(ctx context.Context, db store.DBTX) ([]id.ID, error) {
	return store.New(db).ListClosing(ctx)
}
