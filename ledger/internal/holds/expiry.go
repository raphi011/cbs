package holds

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
	"github.com/raphi011/cbs/platform/tenant"
)

// ExpiryActor is the actor of an expired event.
const ExpiryActor = "ledger:hold-expiry"

// RunExpiry expires holds every interval until ctx is done.
func RunExpiry(ctx context.Context, router *tenant.Router, c clock.Clock, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if _, err := ExpireDue(ctx, router, c); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "hold expiry", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ExpireDue is one pass of the expiry worker: it ends every open hold of
// every active tenant whose expires_at is not after the clock, and returns
// how many it ended. One transaction per account, so a failure on one
// account does not keep the others from expiring.
func ExpireDue(ctx context.Context, router *tenant.Router, c clock.Clock) (expired int, err error) {
	now := c.Now()
	due := pgtype.Timestamptz{Time: now, Valid: true}
	var errs []error
	for _, pool := range router.Pools() {
		tenants, err := store.New(pool).ListActiveTenants(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, tenantID := range tenants {
			if router.Pool(tenantID) != pool {
				continue // listed here, served from another database
			}
			tctx := tenant.With(ctx, tenantID)
			var accountIDs []id.ID
			err := router.InTx(tctx, func(tx pgx.Tx) (err error) {
				accountIDs, err = store.New(tx).ListAccountsWithExpiredHolds(ctx, due)
				return err
			})
			if err != nil {
				errs = append(errs, err)
				continue
			}
			m := Meta{TenantID: tenantID, Actor: ExpiryActor, At: now}
			for _, accountID := range accountIDs {
				err := router.InTx(tctx, func(tx pgx.Tx) error {
					n, err := expireAccount(ctx, store.New(tx), m, accountID, due)
					expired += n
					return err
				})
				if err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	return expired, errors.Join(errs...)
}

// expireAccount takes the account's locks first and claims the expired rows
// after, as every hold command does. SKIP LOCKED: a row another worker holds
// is that worker's.
func expireAccount(ctx context.Context, q *store.Queries, m Meta, accountID id.ID, due pgtype.Timestamptz) (int, error) {
	b, a, err := lock(ctx, q, accountID)
	if err != nil || b == nil {
		return 0, err
	}
	claimed, err := q.ClaimExpiredHolds(ctx, store.ClaimExpiredHoldsParams{AccountID: accountID, Now: due})
	if err != nil || len(claimed) == 0 {
		return 0, err
	}
	for i := range claimed {
		Shift(b, &claimed[i], money.Amount{})
		if err := Record(ctx, q, m, a, b, &claimed[i], Expired, true, nil); err != nil {
			return 0, err
		}
	}
	return len(claimed), save(ctx, q, b)
}
