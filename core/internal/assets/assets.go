// Package assets is what Core knows of the tenant's assets from its own
// commands: which codes are taken and the status the Ledger last accepted.
// The registry itself is the Ledger's.
package assets

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/raphi011/cbs/core/internal/assets/store"
	"github.com/raphi011/cbs/platform/id"
)

const (
	Active   = "active"
	Delisted = "delisted"
)

// Asset is an asset the Ledger has.
type Asset = store.LockRow

// Begin takes the code for an asset that is being added, and reports
// whether it was free.
func Begin(ctx context.Context, db store.DBTX, tenantID id.ID, code string, scale int32) (bool, error) {
	n, err := store.New(db).Begin(ctx, store.BeginParams{TenantID: tenantID, Code: code, Scale: scale})
	return n == 1, err
}

// Added records the Ledger's id of an asset that Begin took the code for.
func Added(ctx context.Context, db store.DBTX, code string, assetID id.ID) error {
	return store.New(db).Added(ctx, store.AddedParams{Code: code, AssetID: &assetID})
}

// Create records an asset the Ledger has already.
func Create(ctx context.Context, db store.DBTX, tenantID id.ID, code string, assetID id.ID, scale int32) error {
	return store.New(db).Create(ctx, store.CreateParams{TenantID: tenantID, Code: code, AssetID: &assetID, Scale: scale})
}

// List returns the assets the Ledger has, by code.
func List(ctx context.Context, db store.DBTX) ([]store.ListRow, error) {
	return store.New(db).List(ctx)
}

// Lock returns the asset and locks its row until the transaction ends.
func Lock(ctx context.Context, db store.DBTX, assetID id.ID) (a Asset, found bool, err error) {
	a, err = store.New(db).Lock(ctx, &assetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}

// IsDelisted reports whether Core knows the asset as delisted.
func IsDelisted(ctx context.Context, db store.DBTX, assetID id.ID) (bool, error) {
	status, err := store.New(db).Status(ctx, &assetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return status == Delisted, err
}

func SetStatus(ctx context.Context, db store.DBTX, assetID id.ID, status string) error {
	return store.New(db).SetStatus(ctx, store.SetStatusParams{AssetID: &assetID, Status: status})
}

// IsActive reports whether the tenant has an active asset of the code.
func IsActive(ctx context.Context, db store.DBTX, code string) (bool, error) {
	return store.New(db).Active(ctx, code)
}

// ByCode returns the Ledger's id of the tenant's asset of the code.
func ByCode(ctx context.Context, db store.DBTX, code string) (assetID id.ID, found bool, err error) {
	assetID, err = store.New(db).ByCode(ctx, code)
	if errors.Is(err, pgx.ErrNoRows) {
		return assetID, false, nil
	}
	return assetID, err == nil, err
}

// Code returns the code of an asset Core knows.
func Code(ctx context.Context, db store.DBTX, assetID id.ID) (string, error) {
	return store.New(db).Code(ctx, &assetID)
}
