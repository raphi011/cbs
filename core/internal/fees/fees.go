// Package fees holds the fees charged to accounts: one row per account and
// calendar month, with what it was computed from and how much of it is
// booked, waived and still open.
package fees

import (
	"context"

	"github.com/raphi011/cbs/core/internal/fees/store"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

type (
	Charge = store.FeeCharge
	Step   = store.BeginParams
)

// Open is what of the fee is neither charged nor waived.
func Open(c Charge) money.Amount { return c.Amount.Sub(c.Charged).Sub(c.Waived) }

// List returns the account's fees, oldest period first.
func List(ctx context.Context, db store.DBTX, accountID id.ID) ([]Charge, error) {
	return store.New(db).List(ctx, accountID)
}

// Begin writes a step of one fee: the row of a new period, or more waived
// of an old one; and with PendingKey the command whose posting is under way.
func Begin(ctx context.Context, db store.DBTX, step Step) (Charge, error) {
	return store.New(db).Begin(ctx, step)
}

// Settle records what the Ledger booked for the command of key: nothing, if
// it refused.
func Settle(ctx context.Context, db store.DBTX, accountID id.ID, key string, booked money.Amount) (Charge, error) {
	return store.New(db).Settle(ctx, store.SettleParams{AccountID: accountID, Key: key, Booked: booked})
}

// Due lists the accounts of the tenant that may owe a fee now.
func Due(ctx context.Context, db store.DBTX) ([]id.ID, error) { return store.New(db).Due(ctx) }
