// Package readaudit records which member of staff was shown which account.
package readaudit

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/core/internal/readaudit/store"
	"github.com/raphi011/cbs/platform/id"
)

// Record writes one row: subject read the account through operation.
func Record(ctx context.Context, db store.DBTX, tenantID, readID id.ID, at time.Time, subject, operation string, accountID id.ID) error {
	return store.New(db).Insert(ctx, store.InsertParams{
		TenantID: tenantID, ReadID: readID, OccurredAt: pgtype.Timestamptz{Time: at, Valid: true},
		Subject: subject, Operation: operation, AccountID: accountID,
	})
}
