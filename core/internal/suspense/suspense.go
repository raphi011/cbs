// Package suspense tracks funds that arrived and could not be applied: one
// item each, on the suspense account of its reason, asset and entity, until
// staff apply it to an account or return it to the sender.
package suspense

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/core/internal/suspense/store"
	"github.com/raphi011/cbs/platform/id"
)

const (
	UnknownAccount = "unknown_account"
	ClosedAccount  = "closed_account"
	// Screening: a pre-commit hook vetoed the credit under a policy that
	// diverts. Core opens these; no caller does.
	Screening = "screening"

	Opening  = "opening"
	Open     = "open"
	Clearing = "clearing"
	Cleared  = "cleared"
	Failed   = "failed"

	Applied  = "applied"
	Returned = "returned"
	Frozen   = "frozen" // applied to a frozen account: the amount is in its freeze hold
)

// Reasons are why an item is in suspense. Each has an internal account.
var Reasons = []string{UnknownAccount, ClosedAccount, Screening}

var Statuses = []string{Opening, Open, Clearing, Cleared, Failed}

// AccountCode is the code of the internal account of a reason.
func AccountCode(reason string) string { return "suspense_" + reason }

// ApplyTypeCode is the type code that moves an item of the reason to a
// customer's account.
func ApplyTypeCode(reason string) string { return "SUSPENSE_APPLY_" + strings.ToUpper(reason) }

// ReturnTypeCode is the type code that sends an item back where the
// transaction of openTypeCode took it from.
func ReturnTypeCode(openTypeCode string) string { return openTypeCode + "_RETURN" }

var ErrNotFound = errors.New("suspense: item not found")

type (
	Item  = store.SuspenseItem
	New   = store.BeginParams
	Total = store.TotalsRow
)

// Begin records an item whose posting the Ledger has not answered yet.
func Begin(ctx context.Context, db store.DBTX, item New) error {
	return store.New(db).Begin(ctx, item)
}

// Opened makes an item open: the Ledger booked it with the transaction.
func Opened(ctx context.Context, db store.DBTX, itemID, transactionID id.ID) error {
	return one(store.New(db).Opened(ctx, store.OpenedParams{ItemID: itemID, OpenedTx: &transactionID}))
}

// Fail ends an item the Ledger refused to book.
func Fail(ctx context.Context, db store.DBTX, itemID id.ID) error {
	return one(store.New(db).Failed(ctx, itemID))
}

func Get(ctx context.Context, db store.DBTX, itemID id.ID) (Item, error) {
	return found(store.New(db).Get(ctx, itemID))
}

// Lock returns the item and locks its row until the transaction ends. Its
// place in the lock order: after the account and an identifier, before the
// sequence of an event stream.
func Lock(ctx context.Context, db store.DBTX, itemID id.ID) (Item, error) {
	return found(store.New(db).Lock(ctx, itemID))
}

// StartClearing takes an open item for a clearing the Ledger is asked for.
// accountID is the account it is applied to, which frozen says is frozen;
// nil for a return.
func StartClearing(ctx context.Context, db store.DBTX, itemID id.ID, accountID *id.ID, frozen bool) error {
	resolution := Returned
	switch {
	case frozen:
		resolution = Frozen
	case accountID != nil:
		resolution = Applied
	}
	return one(store.New(db).Clearing(ctx, store.ClearingParams{ItemID: itemID, Resolution: &resolution, AppliedAccountID: accountID}))
}

// Reopen undoes StartClearing: the Ledger refused the clearing.
func Reopen(ctx context.Context, db store.DBTX, itemID id.ID) error {
	return one(store.New(db).Reopen(ctx, itemID))
}

// Clear ends an item: the Ledger booked its clearing.
func Clear(ctx context.Context, db store.DBTX, itemID, transactionID id.ID, by string, at time.Time) error {
	return one(store.New(db).Cleared(ctx, store.ClearedParams{
		ItemID: itemID, ClearedTx: &transactionID, ClearedBy: &by, ClearedAt: pgtype.Timestamptz{Time: at, Valid: true},
	}))
}

// List returns the oldest 100 items of a status.
func List(ctx context.Context, db store.DBTX, status string, entities []id.ID) ([]Item, error) {
	return store.New(db).List(ctx, store.ListParams{Status: status, Entities: entities})
}

// Totals is what the items say each suspense account holds.
func Totals(ctx context.Context, db store.DBTX) ([]Total, error) {
	return store.New(db).Totals(ctx)
}

func found(item Item, err error) (Item, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return item, ErrNotFound
	}
	return item, err
}

// one fails a change of status that found the item in another one.
func one(rows int64, err error) error {
	if err == nil && rows != 1 {
		return errors.New("suspense: the item is not in the status the change starts from")
	}
	return err
}
