// Package tenants is Core's list of tenants. The ids are the Ledger's.
package tenants

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/raphi011/cbs/core/internal/tenants/store"
	"github.com/raphi011/cbs/platform/id"
)

// Active reports whether the tenant exists and is active.
func Active(ctx context.Context, db store.DBTX, tenantID id.ID) (bool, error) {
	status, err := store.New(db).Status(ctx, tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return status == "active", err
}

// ListActive returns the active tenants, for jobs that span tenants.
func ListActive(ctx context.Context, db store.DBTX) ([]id.ID, error) {
	return store.New(db).ListActive(ctx)
}

// Create registers a tenant as active. It needs the owner role, and it
// keeps a tenant that exists.
func Create(ctx context.Context, db store.DBTX, tenantID id.ID) error {
	return store.New(db).Create(ctx, tenantID)
}
