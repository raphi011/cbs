// Package entities is what Core knows of the tenant's legal entities: the
// codes that are taken, what the entity is to the general ledger, and
// whether it is ready for products. The registry itself is the Ledger's.
package entities

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/raphi011/cbs/core/internal/entities/store"
	"github.com/raphi011/cbs/platform/id"
)

const (
	// Main is the code of the entity a tenant starts with, and of the one
	// entity of a tenant from before the registry.
	Main = "MAIN"
	// Creating: the Ledger does not have it yet, or its internal accounts
	// are not all open.
	Creating = "creating"
	Active   = "active"
)

var ErrNotFound = errors.New("entities: not found")

// Entity has no id until the Ledger answered. One from before the
// registry has no name and no functional currency.
type Entity = store.ListRow

// New is an entity as its command describes it.
type New = store.BeginParams

// Begin takes the code for an entity that is being created, and reports
// whether it was free.
func Begin(ctx context.Context, db store.DBTX, e New) (bool, error) {
	n, err := store.New(db).Begin(ctx, e)
	return n == 1, err
}

// SetID records the Ledger's id of an entity that Begin took the code for.
func SetID(ctx context.Context, db store.DBTX, code string, entityID id.ID) error {
	return store.New(db).Created(ctx, store.CreatedParams{Code: code, EntityID: &entityID})
}

// Created is an entity the Ledger has already, with its internal accounts
// open.
type Created = store.CreateParams

func Create(ctx context.Context, db store.DBTX, e Created) error { return store.New(db).Create(ctx, e) }

// BankCodeTaken reports whether an entity of the tenant has the bank code
// in the country: a second one would issue the same IBANs.
func BankCodeTaken(ctx context.Context, db store.DBTX, country, bankCode string) (bool, error) {
	return store.New(db).BankCodeTaken(ctx, store.BankCodeTakenParams{Country: &country, BankCode: &bankCode})
}

func ByCode(ctx context.Context, db store.DBTX, code string) (Entity, error) {
	e, err := store.New(db).ByCode(ctx, code)
	if errors.Is(err, pgx.ErrNoRows) {
		return Entity{}, ErrNotFound
	}
	return Entity(e), err
}

func List(ctx context.Context, db store.DBTX) ([]Entity, error) { return store.New(db).List(ctx) }

// Unfinished lists the entities the Ledger has that are not active.
func Unfinished(ctx context.Context, db store.DBTX) ([]id.ID, error) {
	return store.New(db).Unfinished(ctx)
}

// Activate makes an entity that is being created active.
func Activate(ctx context.Context, db store.DBTX, entityID id.ID) error {
	return store.New(db).Activate(ctx, &entityID)
}
