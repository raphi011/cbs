// Package intents holds what Core is about to ask of the Ledger. An intent
// is written before the call and completed with its outcome after it; one
// that stays pending is completed by Recover, with the same Ledger key.
package intents

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/core/internal/intents/store"
	"github.com/raphi011/cbs/core/internal/tenants"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
)

type (
	Intent = store.Intent
	New    = store.InsertParams
)

const StatusPending = "pending"

// LedgerKey is the idempotency key of the intent's Ledger call.
func LedgerKey(intentID id.ID) string { return "core:" + intentID.String() }

func Insert(ctx context.Context, db store.DBTX, in New) error { return store.New(db).Insert(ctx, in) }

func ByKey(ctx context.Context, db store.DBTX, key string) (in Intent, found bool, err error) {
	in, err = store.New(db).ByKey(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return in, false, nil
	}
	return in, err == nil, err
}

// PendingOn reports whether the account has a pending intent that executes
// one of the named commands.
func PendingOn(ctx context.Context, db store.DBTX, accountID id.ID, executes []string) (bool, error) {
	return store.New(db).PendingOn(ctx, store.PendingOnParams{AccountID: accountID, Executes: executes})
}

func Done(ctx context.Context, db store.DBTX, intentID id.ID, at time.Time) error {
	return store.New(db).Done(ctx, store.DoneParams{IntentID: intentID, CompletedAt: pgtype.Timestamptz{Time: at, Valid: true}})
}

// Recover completes the intents of every active tenant that have been
// pending for at least minAge. It goes on after a failure and returns the
// number completed and the failures joined.
func Recover(ctx context.Context, router *tenant.Router, c clock.Clock, minAge time.Duration, complete func(context.Context, Intent) error) (completed int, err error) {
	before := pgtype.Timestamptz{Time: c.Now().Add(-minAge), Valid: true}
	var errs []error
	for _, pool := range router.Pools() {
		tenantIDs, err := tenants.ListActive(ctx, pool)
		if err != nil {
			return completed, err
		}
		for _, tenantID := range tenantIDs {
			if router.Pool(tenantID) != pool {
				continue
			}
			ctx := tenant.With(ctx, tenantID)
			var pending []Intent
			err := router.InTx(ctx, func(tx pgx.Tx) (err error) {
				pending, err = store.New(tx).ListPending(ctx, before)
				return err
			})
			if err != nil {
				return completed, err
			}
			for _, in := range pending {
				if err := complete(ctx, in); err != nil {
					errs = append(errs, err)
					continue
				}
				completed++
			}
		}
	}
	return completed, errors.Join(errs...)
}
