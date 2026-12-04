// Package postingrules maps a transaction type code to the internal account
// on the other side of the customer's posting, and to GL codes.
package postingrules

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/raphi011/cbs/core/internal/postingrules/store"
	"github.com/raphi011/cbs/platform/id"
)

const (
	Debit  = "D"
	Credit = "C"

	// The type codes of a manual adjustment. Only a command with a checker
	// books them.
	AdjustmentCredit = "ADJUSTMENT_CREDIT"
	AdjustmentDebit  = "ADJUSTMENT_DEBIT"
	// Fee is the type code of a fee. Only the fee command books it.
	Fee = "FEE"
)

var ErrNotFound = errors.New("postingrules: no rule for the type code")

// Rule is a type code resolved for one asset and entity: the direction of
// the customer's posting and the ledger account that takes the other side.
type Rule = store.ResolveRow

func Resolve(ctx context.Context, db store.DBTX, typeCode string, assetID, entityID id.ID) (Rule, error) {
	r, err := store.New(db).Resolve(ctx, store.ResolveParams{TypeCode: typeCode, AssetID: assetID, EntityID: entityID})
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

type (
	InternalAccount = store.InsertInternalAccountParams
	NewRule         = store.InsertRuleParams
)

func CreateInternalAccount(ctx context.Context, db store.DBTX, a InternalAccount) error {
	return store.New(db).InsertInternalAccount(ctx, a)
}

func CreateRule(ctx context.Context, db store.DBTX, r NewRule) error {
	return store.New(db).InsertRule(ctx, r)
}

// Missing lists the internal accounts the rules name that an entity the
// Ledger has lacks in an active asset.
func Missing(ctx context.Context, db store.DBTX) ([]store.MissingRow, error) {
	return store.New(db).Missing(ctx)
}
