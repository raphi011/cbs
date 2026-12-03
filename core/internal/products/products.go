// Package products is the product catalogue. Step 2 has one hand-written
// product, the current account; a version names the asset and the entity of
// the accounts opened with it.
package products

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/core/internal/products/store"
	"github.com/raphi011/cbs/platform/id"
)

const KindCurrentAccount = "current_account"

var ErrNotFound = errors.New("products: not found")

// Version is the newest version of a product.
type Version = store.LatestVersionRow

func Latest(ctx context.Context, db store.DBTX, code string) (Version, error) {
	v, err := store.New(db).LatestVersion(ctx, code)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

func Code(ctx context.Context, db store.DBTX, productID id.ID) (string, error) {
	return store.New(db).Code(ctx, productID)
}

// Create adds a product with its version 1.
func Create(ctx context.Context, db store.DBTX, tenantID, productID id.ID, code, kind string, assetID, entityID id.ID, now time.Time) error {
	q := store.New(db)
	if err := q.InsertProduct(ctx, store.InsertProductParams{TenantID: tenantID, ProductID: productID, Code: code, Kind: kind}); err != nil {
		return err
	}
	return q.InsertVersion(ctx, store.InsertVersionParams{
		TenantID: tenantID, ProductID: productID, Version: 1, AssetID: assetID, EntityID: entityID,
		CreatedAt: pgtype.Timestamptz{Time: now, Valid: true},
	})
}
