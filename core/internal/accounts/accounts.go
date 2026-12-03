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
)

const (
	StatusOpening = "opening"
	StatusActive  = "active"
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
// and makes the account active.
func Opened(ctx context.Context, db store.DBTX, tenantID, accountID, ledgerAccountID, assetID, entityID id.ID, actor, key string, at time.Time) error {
	q := store.New(db)
	err := q.InsertLedgerAccount(ctx, store.InsertLedgerAccountParams{
		TenantID: tenantID, AccountID: accountID, Role: roleMain,
		LedgerAccountID: ledgerAccountID, AssetID: assetID, EntityID: entityID,
	})
	if err != nil {
		return err
	}
	if err := q.SetStatus(ctx, store.SetStatusParams{AccountID: accountID, Status: StatusActive}); err != nil {
		return err
	}
	return q.InsertState(ctx, store.InsertStateParams{
		TenantID: tenantID, AccountID: accountID, Status: StatusActive, Actor: actor, IdempotencyKey: key,
		ChangedAt: pgtype.Timestamptz{Time: at, Valid: true},
	})
}
