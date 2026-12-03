package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
)

// EachTenant calls fn for every active tenant, with the tenant in the
// context, on the database that serves it. A failure for one tenant does not
// keep the others from running; the errors are joined. Not generated.
func EachTenant(ctx context.Context, router *tenant.Router, fn func(ctx context.Context, tenantID id.ID) error) error {
	var errs []error
	for _, pool := range router.Pools() {
		tenants, err := New(pool).ListActiveTenants(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, tenantID := range tenants {
			if router.Pool(tenantID) != pool {
				continue // listed here, served from another database
			}
			if err := fn(tenant.With(ctx, tenantID), tenantID); err != nil {
				errs = append(errs, fmt.Errorf("tenant %s: %w", tenantID, err))
			}
		}
	}
	return errors.Join(errs...)
}
