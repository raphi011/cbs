// Package postingrules maps a transaction type code to the legs of its
// transaction: the customer's posting, the internal accounts on the other
// side, and the GL code of each.
package postingrules

import (
	"context"
	"errors"
	"fmt"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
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

// Leg is one posting of a type code, resolved for an asset and entity.
type Leg struct {
	Customer        bool   // on the customer's account; the next two are then empty
	Code            string // of the internal account
	LedgerAccountID id.ID  // of the internal account
	Direction       string // Debit or Credit
}

// Resolve returns the legs of a type code in order. A type code without
// legs, and one that names an internal account the entity lacks in the
// asset, is ErrNotFound.
func Resolve(ctx context.Context, db store.DBTX, typeCode string, assetID, entityID id.ID) ([]Leg, error) {
	rows, err := store.New(db).Legs(ctx, store.LegsParams{TypeCode: typeCode, AssetID: assetID, EntityID: entityID})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	legs := make([]Leg, len(rows))
	for i, r := range rows {
		legs[i] = Leg{Customer: r.InternalAccountCode == nil, Direction: r.Direction}
		switch {
		case legs[i].Customer:
		case r.LedgerAccountID == nil:
			return nil, ErrNotFound
		default:
			legs[i].Code, legs[i].LedgerAccountID = *r.InternalAccountCode, *r.LedgerAccountID
		}
	}
	return legs, nil
}

// InternalAccounts lists the internal accounts whose code starts with the
// prefix.
func InternalAccounts(ctx context.Context, db store.DBTX, prefix string) ([]store.InternalAccountsRow, error) {
	return store.New(db).InternalAccounts(ctx, prefix)
}

// NewLeg is a leg of a rule to create. InternalAccountCode is empty for the
// customer's account. GL is the general-ledger code of the leg.
type NewLeg struct{ Direction, InternalAccountCode, GL string }

// Customer and Internal build the legs of a rule.
func Customer(direction, gl string) NewLeg       { return NewLeg{Direction: direction, GL: gl} }
func Internal(direction, code, gl string) NewLeg { return NewLeg{direction, code, gl} }

// CreateCode names an internal account code and the side its balance is
// expected on, before a rule or an account uses it.
func CreateCode(ctx context.Context, db store.DBTX, tenantID id.ID, code, normalSide string) error {
	return store.New(db).InsertCode(ctx, store.InsertCodeParams{TenantID: tenantID, Code: code, NormalSide: normalSide})
}

// LedgerSide is a side in the Ledger's contract.
func LedgerSide(side string) ledgerv1.Direction {
	if side == Debit {
		return ledgerv1.Direction_DIRECTION_DEBIT
	}
	return ledgerv1.Direction_DIRECTION_CREDIT
}

type InternalAccountRow = store.InsertInternalAccountParams

func CreateInternalAccount(ctx context.Context, db store.DBTX, a InternalAccountRow) error {
	return store.New(db).InsertInternalAccount(ctx, a)
}

// CreateRule stores the legs of a type code. Every leg takes the command's
// amount, so the rule must have as many debits as credits, and at most one
// leg on the customer's account.
func CreateRule(ctx context.Context, db store.DBTX, tenantID id.ID, typeCode string, legs ...NewLeg) error {
	balance, customers := 0, 0
	for _, l := range legs {
		switch l.Direction {
		case Debit:
			balance++
		case Credit:
			balance--
		default:
			return fmt.Errorf("postingrules: %s: direction %q", typeCode, l.Direction)
		}
		if l.InternalAccountCode == "" {
			customers++
		}
	}
	if len(legs) == 0 || balance != 0 || customers > 1 {
		return fmt.Errorf("postingrules: %s: want as many debit as credit legs and at most one on the customer", typeCode)
	}
	for i, l := range legs {
		var code *string
		if l.InternalAccountCode != "" {
			code = &l.InternalAccountCode
		}
		err := store.New(db).InsertLeg(ctx, store.InsertLegParams{
			TenantID: tenantID, TypeCode: typeCode, Leg: int32(i + 1), Direction: l.Direction, InternalAccountCode: code, GlCode: l.GL,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Missing lists the internal accounts the rules name that an entity the
// Ledger has lacks in an active asset.
func Missing(ctx context.Context, db store.DBTX) ([]store.MissingRow, error) {
	return store.New(db).Missing(ctx)
}
