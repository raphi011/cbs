// Package approvals holds the commands of a maker that wait for a checker.
// An approval is decided once, by someone other than its maker.
package approvals

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/core/internal/approvals/store"
	"github.com/raphi011/cbs/platform/id"
)

const (
	Pending  = "pending"
	Approved = "approved"
	Rejected = "rejected"
)

type (
	Approval = store.Approval
	New      = store.InsertParams
)

func Insert(ctx context.Context, db store.DBTX, a New) error { return store.New(db).Insert(ctx, a) }

// Lock returns the approval with its row locked until the transaction ends.
func Lock(ctx context.Context, db store.DBTX, approvalID id.ID) (a Approval, found bool, err error) {
	a, err = store.New(db).Lock(ctx, approvalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}

// Decide records the decision on a pending approval: Approved or Rejected,
// by checker, with the idempotency key of their command.
func Decide(ctx context.Context, db store.DBTX, approvalID id.ID, status, checker, key string, at time.Time) error {
	return store.New(db).Decide(ctx, store.DecideParams{
		ApprovalID: approvalID, Status: status, Checker: &checker, DecisionKey: &key,
		DecidedAt: pgtype.Timestamptz{Time: at, Valid: true},
	})
}

// List returns the newest approvals of a status that are about one of the
// entities; every one, those about the whole tenant too, if entities is nil.
func List(ctx context.Context, db store.DBTX, status string, entities []id.ID, limit int32) ([]Approval, error) {
	return store.New(db).List(ctx, store.ListParams{Status: status, Entities: entities, Max: limit})
}
