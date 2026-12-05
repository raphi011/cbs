// Package products is the product catalogue. Step 2 has one hand-written
// product, the current account. A product belongs to one entity; a version
// names the asset of the accounts opened with it.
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

// Latest finds the entity's product of the code.
func Latest(ctx context.Context, db store.DBTX, entityID id.ID, code string) (Version, error) {
	v, err := store.New(db).LatestVersion(ctx, store.LatestVersionParams{EntityID: entityID, Code: code})
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

func Code(ctx context.Context, db store.DBTX, productID id.ID) (string, error) {
	return store.New(db).Code(ctx, productID)
}

// Entity is the entity a product belongs to.
func Entity(ctx context.Context, db store.DBTX, productID id.ID) (id.ID, error) {
	return store.New(db).Entity(ctx, productID)
}

// Terms are what a version says about the monthly fee: the amount, what
// happens when the account cannot pay it, and the calendar whose business
// dates end a month.
type Terms = store.TermsRow

func TermsOf(ctx context.Context, db store.DBTX, productID id.ID, version int32) (Terms, error) {
	return store.New(db).Terms(ctx, store.TermsParams{ProductID: productID, Version: version})
}

// SigningClause is a clause of the signing rule a version gives a new
// account.
type SigningClause = store.SigningClausesRow

// SigningRule is the rule a version gives a new account; none: the opening
// brings it.
func SigningRule(ctx context.Context, db store.DBTX, productID id.ID, version int32) ([]SigningClause, error) {
	return store.New(db).SigningClauses(ctx, store.SigningClausesParams{ProductID: productID, Version: version})
}

// Create adds a product with its version 1. ownerKinds are the kinds of
// party that may own its accounts, signing the rule it gives them.
func Create(ctx context.Context, db store.DBTX, tenantID, productID id.ID, code, kind string, ownerKinds []string, signing []SigningClause, assetID, entityID id.ID, terms Terms, now time.Time) error {
	q := store.New(db)
	err := q.InsertProduct(ctx, store.InsertProductParams{TenantID: tenantID, ProductID: productID, EntityID: entityID, Code: code, Kind: kind})
	if err != nil {
		return err
	}
	err = q.InsertVersion(ctx, store.InsertVersionParams{
		TenantID: tenantID, ProductID: productID, Version: 1, AssetID: assetID,
		CreatedAt:  pgtype.Timestamptz{Time: now, Valid: true},
		CalendarID: terms.CalendarID, MonthlyFee: terms.MonthlyFee, FeeInsufficientFunds: terms.FeeInsufficientFunds,
		OwnerKinds: ownerKinds,
	})
	for i, c := range signing {
		if err != nil {
			break
		}
		err = q.InsertSigningClause(ctx, store.InsertSigningClauseParams{
			TenantID: tenantID, ProductID: productID, Version: 1, Clause: int32(i),
			Classes: c.Classes, Signers: c.Signers, AmountLimit: c.AmountLimit,
		})
	}
	return err
}
