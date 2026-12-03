// Package dayclose moves a calendar to its next business date. It runs
// inside the database transaction of the command.
package dayclose

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
)

// Rejection reasons.
const (
	CalendarNotFound = "calendar_not_found"
	NotCurrent       = "business_date_not_current" // the date to close is not the calendar's current one
)

// Close closes date on the calendar and makes next its business date. The
// exclusive calendar lock waits for every posting and hold command that read
// the old date under the shared one, so none commits with a closed date.
func Close(ctx context.Context, q *store.Queries, c clock.Clock, tenantID, calendarID id.ID, date, next time.Time) (rejection string, err error) {
	if err := q.LockCalendarForClose(ctx, store.LockCalendarForCloseParams{TenantID: tenantID, CalendarID: calendarID}); err != nil {
		return "", err
	}
	current, err := q.GetBusinessDate(ctx, calendarID)
	if errors.Is(err, pgx.ErrNoRows) {
		return CalendarNotFound, nil
	}
	if err != nil {
		return "", err
	}
	if !current.Time.Equal(date) {
		return NotCurrent, nil
	}
	err = q.InsertDayClose(ctx, store.InsertDayCloseParams{
		TenantID: tenantID, CalendarID: calendarID,
		BusinessDate:     pgtype.Date{Time: date, Valid: true},
		NextBusinessDate: pgtype.Date{Time: next, Valid: true},
		ClosedAt:         pgtype.Timestamptz{Time: c.Now(), Valid: true},
	})
	if err != nil {
		return "", err
	}
	return "", q.SetBusinessDate(ctx, store.SetBusinessDateParams{CalendarID: calendarID, CurrentBusinessDate: pgtype.Date{Time: next, Valid: true}})
}
