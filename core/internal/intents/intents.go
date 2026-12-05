// Package intents holds what Core is about to ask of the Ledger. An intent
// is written before the call and completed with its outcome after it; one
// that stays pending is completed by Recover, with the same Ledger key.
package intents

import (
	"context"
	"errors"
	"log/slog"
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

const (
	StatusPending = "pending"
	StatusStuck   = "stuck"  // recovery gave up; waits for staff
	StatusFailed  = "failed" // resolved: the Ledger never executed it
)

// LedgerKey is the idempotency key of the intent's Ledger call.
func LedgerKey(intentID id.ID) string { return "core:" + intentID.String() }

func Insert(ctx context.Context, db store.DBTX, in New) error { return store.New(db).Insert(ctx, in) }

func Get(ctx context.Context, db store.DBTX, intentID id.ID) (in Intent, found bool, err error) {
	in, err = store.New(db).Get(ctx, intentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return in, false, nil
	}
	return in, err == nil, err
}

// PendingOn reports whether the account has a pending or stuck intent that
// executes one of the named commands.
func PendingOn(ctx context.Context, db store.DBTX, accountID id.ID, executes []string) (bool, error) {
	return store.New(db).PendingOn(ctx, store.PendingOnParams{AccountID: accountID, Executes: executes})
}

func Done(ctx context.Context, db store.DBTX, intentID id.ID, at time.Time) error {
	return store.New(db).Done(ctx, store.DoneParams{IntentID: intentID, CompletedAt: pgtype.Timestamptz{Time: at, Valid: true}})
}

// ListStuck returns the oldest 100 stuck intents.
func ListStuck(ctx context.Context, db store.DBTX) ([]Intent, error) {
	return store.New(db).ListStuck(ctx, 100)
}

// Lock returns the intent with its row locked until the transaction ends.
func Lock(ctx context.Context, db store.DBTX, intentID id.ID) (in Intent, found bool, err error) {
	in, err = store.New(db).Lock(ctx, intentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return in, false, nil
	}
	return in, err == nil, err
}

// Fail ends an intent the Ledger never executed.
func Fail(ctx context.Context, db store.DBTX, intentID id.ID, at time.Time) error {
	return store.New(db).Fail(ctx, store.FailParams{IntentID: intentID, CompletedAt: pgtype.Timestamptz{Time: at, Valid: true}})
}

// Recover completes the intents of every active tenant that have been
// pending for at least minAge. It goes on after a failure and returns the
// number completed and the failures joined. An intent that has failed in
// maxAttempts passes is stuck: Recover leaves it alone from then on, and
// stuck runs in the transaction that says so.
func Recover(ctx context.Context, router *tenant.Router, c clock.Clock, minAge time.Duration, maxAttempts int, complete func(context.Context, Intent) error, stuck func(context.Context, pgx.Tx, Intent) error) (completed int, err error) {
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
				failure := complete(ctx, in)
				if failure == nil {
					completed++
					continue
				}
				errs = append(errs, failure)
				text := failure.Error()
				var status string
				err := router.InTx(ctx, func(tx pgx.Tx) (err error) {
					status, err = store.New(tx).Failed(ctx, store.FailedParams{
						IntentID: in.IntentID, LastError: &text, Max: int32(maxAttempts),
					})
					if err == nil && status == StatusStuck {
						err = stuck(ctx, tx, in)
					}
					return err
				})
				switch {
				case errors.Is(err, pgx.ErrNoRows): // completed by someone else since
				case err != nil:
					errs = append(errs, err)
				case status == StatusStuck:
					slog.WarnContext(ctx, "core: intent stuck", "intent_id", in.IntentID, "tenant_id", tenantID, "attempts", maxAttempts)
				}
			}
		}
	}
	return completed, errors.Join(errs...)
}
