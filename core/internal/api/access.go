package api

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/core/internal/accounts"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/entities"
	"github.com/raphi011/cbs/core/internal/suspense"
	"github.com/raphi011/cbs/platform/id"
)

// Access per legal entity (ch. 9). The database separates tenants only: the
// checks here are what keeps a member of staff of one entity from the
// accounts of another.

// tenantWide are the commands about no single entity: their caller must
// work for every entity. ResolveIntent is one when its intent names no
// account that exists.
var tenantWide = []string{"CreateEntity", "AddAsset", "SetAssetStatus", "SetCalendarDay", "SetHookPolicy", "RetryJob", "ResolveIntent"}

// entitled refuses a caller who does not work for one of the entities.
// Without any, it refuses one who does not work for every entity.
func entitled(ctx context.Context, entityIDs ...id.ID) error {
	if !authz.From(ctx).Has(entityIDs...) {
		return connect.NewError(connect.CodePermissionDenied, errors.New("the caller does not work for every legal entity this is about"))
	}
	return nil
}

// one is the entity of an approval for entitled: none if it is about the
// whole tenant.
func one(entityID *id.ID) []id.ID {
	if entityID == nil {
		return nil
	}
	return []id.ID{*entityID}
}

// commandEntitled refuses a command on an account of an entity the caller
// does not work for, and a tenant-wide command from a caller without every
// entity. An account that does not exist is of no entity: the command's
// rejection says so.
func commandEntitled(ctx context.Context, tx pgx.Tx, commandType string, accountID *id.ID) error {
	if accountID != nil {
		a, err := accounts.Get(ctx, tx, *accountID)
		if err == nil {
			return entitled(ctx, a.EntityID)
		}
		if !errors.Is(err, accounts.ErrNotFound) {
			return err
		}
	}
	if slices.Contains(tenantWide, commandType) {
		return entitled(ctx)
	}
	return nil
}

// entityOf is the entity a command that needs a checker is about: its
// account's, the one an opening names, the suspense item's for a return.
// Nil for a command about the whole tenant, and for one that names nothing
// that exists.
func entityOf(ctx context.Context, tx pgx.Tx, cmd *corev1.PendingCommand, a accounts.Account) (*id.ID, error) {
	switch {
	case !a.AccountID.IsZero():
		return &a.EntityID, nil
	case cmd.GetOpenAccount() != nil:
		e, _, err := entity(ctx, tx, cmd.GetOpenAccount().GetEntityCode())
		return e.EntityID, err
	case cmd.GetClearSuspenseItem() != nil:
		itemID, err := id.Parse(cmd.GetClearSuspenseItem().GetItemId())
		if err != nil {
			return nil, err
		}
		item, err := suspense.Get(ctx, tx, itemID)
		if errors.Is(err, suspense.ErrNotFound) {
			return nil, nil
		}
		return &item.EntityID, err
	}
	return nil, nil
}

// scope is the filter of a list: the caller's entities, or with a code the
// entity of that code, which the caller must work for. Nil: every entity.
func scope(ctx context.Context, tx pgx.Tx, entityCode string) ([]id.ID, error) {
	if entityCode != "" {
		e, rejection, err := entity(ctx, tx, entityCode)
		switch {
		case err != nil:
			return nil, err
		case rejection != "":
			return nil, connect.NewError(connect.CodeNotFound, errors.New("entity not found"))
		}
		return []id.ID{*e.EntityID}, entitled(ctx, *e.EntityID)
	}
	staff := authz.From(ctx)
	if staff.AllEntities {
		return nil, nil
	}
	// Never nil: that would be every entity.
	return append([]id.ID{}, staff.Entities...), nil
}

// entityCodes are the codes of the entities the Ledger has, by id.
func entityCodes(ctx context.Context, tx pgx.Tx) (map[id.ID]string, error) {
	all, err := entities.List(ctx, tx)
	codes := map[id.ID]string{}
	for _, e := range all {
		if e.EntityID != nil {
			codes[*e.EntityID] = e.Code
		}
	}
	return codes, err
}
