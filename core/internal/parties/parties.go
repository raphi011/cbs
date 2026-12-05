// Package parties holds the customers Core knows by the customer master's
// id: whether each is a natural or a legal person, the status its identity
// check gave it, and its roles on accounts. Names and addresses live
// elsewhere.
package parties

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/raphi011/cbs/core/internal/parties/store"
	"github.com/raphi011/cbs/platform/id"
)

var ErrNotFound = errors.New("parties: not found")

const (
	Natural = "natural"
	Legal   = "legal"

	Unverified = "unverified"
	Verified   = "verified"

	Owner       = "owner"
	JointHolder = "joint_holder"
	Signatory   = "signatory"
	Beneficiary = "beneficiary"
)

// Role is a party's role on an account, with the party's status.
type Role = store.RolesRow

// Put makes the party known with its kind, or sets the status of a known
// party of that kind, and keeps its row locked until the transaction ends.
// It reports false, and changes nothing, for a party known as the other
// kind.
func Put(ctx context.Context, db store.DBTX, tenantID id.ID, partyID, kind, status string) (bool, error) {
	_, err := store.New(db).Put(ctx, store.PutParams{TenantID: tenantID, PartyID: partyID, Kind: kind, Status: status})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Kind is the kind of a known party. It takes no lock: a kind is fixed.
func Kind(ctx context.Context, db store.DBTX, partyID string) (string, error) {
	kind, err := store.New(db).Kind(ctx, partyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return kind, err
}

// LockStatus returns the status of a known party and locks its row until
// the transaction ends, so that it cannot be verified in between.
func LockStatus(ctx context.Context, db store.DBTX, partyID string) (string, error) {
	return store.New(db).LockStatus(ctx, partyID)
}

// SetRole gives a known party its one role on the account.
func SetRole(ctx context.Context, db store.DBTX, tenantID, accountID id.ID, partyID, role string) error {
	return store.New(db).SetRole(ctx, store.SetRoleParams{TenantID: tenantID, AccountID: accountID, PartyID: partyID, Role: role})
}

func RemoveRole(ctx context.Context, db store.DBTX, accountID id.ID, partyID string) error {
	return store.New(db).RemoveRole(ctx, store.RemoveRoleParams{AccountID: accountID, PartyID: partyID})
}

// Roles lists the parties of an account, by party id.
func Roles(ctx context.Context, db store.DBTX, accountID id.ID) ([]Role, error) {
	return store.New(db).Roles(ctx, accountID)
}

// OwnedAccounts lists the accounts the party is the owner of.
func OwnedAccounts(ctx context.Context, db store.DBTX, partyID string) ([]id.ID, error) {
	return store.New(db).OwnedAccounts(ctx, partyID)
}
