// Package parties holds the customers Core knows by the customer master's
// id: the status their identity check gave them, and their roles on
// accounts. Names and addresses live elsewhere.
package parties

import (
	"context"

	"github.com/raphi011/cbs/core/internal/parties/store"
	"github.com/raphi011/cbs/platform/id"
)

const (
	Unverified = "unverified"
	Verified   = "verified"

	Owner       = "owner"
	JointHolder = "joint_holder"
	Signatory   = "signatory"
	Beneficiary = "beneficiary"
)

// Role is a party's role on an account, with the party's status.
type Role = store.RolesRow

// Ensure makes the party known, unverified if it is new.
func Ensure(ctx context.Context, db store.DBTX, tenantID id.ID, partyID string) error {
	return store.New(db).Ensure(ctx, store.EnsureParams{TenantID: tenantID, PartyID: partyID})
}

// SetStatus sets the status of a party, which need not be known yet, and
// keeps its row locked until the transaction ends.
func SetStatus(ctx context.Context, db store.DBTX, tenantID id.ID, partyID, status string) error {
	return store.New(db).SetStatus(ctx, store.SetStatusParams{TenantID: tenantID, PartyID: partyID, Status: status})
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
