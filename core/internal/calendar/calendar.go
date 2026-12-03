// Package calendar is the business calendar: when a business date ends, and
// which date follows it. The current date itself is the Ledger's; Core keeps
// what the Ledger last confirmed.
package calendar

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
	_ "time/tzdata" // the zones, where the host has none

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/core/internal/calendar/store"
	"github.com/raphi011/cbs/platform/id"
)

type Calendar = store.Calendar

func date(t time.Time) pgtype.Date {
	return pgtype.Date{Time: time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), Valid: true}
}

// ParseCutOff reads a time of day as HH:MM, from 00:01 to 24:00.
func ParseCutOff(s string) (pgtype.Time, error) {
	var h, m int64
	if _, err := fmt.Sscanf(s, "%2d:%2d", &h, &m); err != nil || len(s) != 5 || m > 59 || h*60+m < 1 || h*60+m > 24*60 {
		return pgtype.Time{}, fmt.Errorf("cut-off %q: want HH:MM from 00:01 to 24:00", s)
	}
	return pgtype.Time{Microseconds: (h*60 + m) * 60_000_000, Valid: true}, nil
}

// CutOff is the calendar's cut-off as HH:MM.
func CutOff(c Calendar) string {
	minutes := c.CutOff.Microseconds / 60_000_000
	return fmt.Sprintf("%02d:%02d", minutes/60, minutes%60)
}

// Today is the calendar date of now in the zone.
func Today(zone string, now time.Time) (time.Time, error) {
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return time.Time{}, fmt.Errorf("zone %q: %w", zone, err)
	}
	return date(now.In(loc)).Time, nil
}

// Create records a calendar of the Ledger at its first business date, with
// Monday to Friday as business days.
func Create(ctx context.Context, db store.DBTX, tenantID, calendarID id.ID, cutOff, zone string, businessDate time.Time) error {
	at, err := ParseCutOff(cutOff)
	if err != nil {
		return err
	}
	if _, err := Today(zone, businessDate); err != nil {
		return err
	}
	return store.New(db).Insert(ctx, store.InsertParams{
		TenantID: tenantID, CalendarID: calendarID, CutOff: at, Zone: zone,
		Weekdays: []int16{1, 2, 3, 4, 5}, CurrentBusinessDate: date(businessDate),
	})
}

func List(ctx context.Context, db store.DBTX) ([]Calendar, error) { return store.New(db).List(ctx) }

func Get(ctx context.Context, db store.DBTX, calendarID id.ID) (Calendar, error) {
	return store.New(db).Get(ctx, calendarID)
}

// Lock returns the calendar with its row locked until the transaction ends.
func Lock(ctx context.Context, db store.DBTX, calendarID id.ID) (c Calendar, found bool, err error) {
	c, err = store.New(db).Lock(ctx, calendarID)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

// ClosesAt is the instant the calendar's current business date ends: its
// cut-off on that date, in the calendar's zone.
func ClosesAt(c Calendar) (time.Time, error) {
	loc, err := time.LoadLocation(c.Zone)
	if err != nil {
		return time.Time{}, fmt.Errorf("calendar %s: %w", c.CalendarID, err)
	}
	d, minutes := c.CurrentBusinessDate.Time, int(c.CutOff.Microseconds/60_000_000)
	// Hour 24 is the next day's midnight; a time a clock change skips moves on.
	return time.Date(d.Year(), d.Month(), d.Day(), minutes/60, minutes%60, 0, 0, loc), nil
}

// Next is the business date after the calendar's current one: the first
// later day that is one of its weekdays, unless calendar_days says otherwise.
func Next(ctx context.Context, db store.DBTX, c Calendar) (time.Time, error) {
	days, err := store.New(db).DaysAfter(ctx, store.DaysAfterParams{CalendarID: c.CalendarID, Day: c.CurrentBusinessDate})
	if err != nil {
		return time.Time{}, err
	}
	special := map[time.Time]bool{}
	for _, d := range days {
		special[d.Day.Time] = d.Business
	}
	for d, n := c.CurrentBusinessDate.Time.AddDate(0, 0, 1), 0; n < 366; d, n = d.AddDate(0, 0, 1), n+1 {
		business, set := special[d]
		if !set {
			business = slices.Contains(c.Weekdays, int16((d.Weekday()+6)%7+1)) // Monday is 1
		}
		if business {
			return d, nil
		}
	}
	return time.Time{}, fmt.Errorf("calendar %s: no business day within a year of %s", c.CalendarID, c.CurrentBusinessDate.Time.Format(time.DateOnly))
}

// Advance records that the Ledger closed a business date. It reports false
// if the calendar was not at that date.
func Advance(ctx context.Context, db store.DBTX, calendarID id.ID, closed, next, at time.Time) (bool, error) {
	n, err := store.New(db).Advance(ctx, store.AdvanceParams{
		CalendarID: calendarID, Closed: date(closed), Next: date(next), ClosedAt: pgtype.Timestamptz{Time: at, Valid: true},
	})
	return n == 1, err
}

// SetDay says whether one day is a business day, whatever its weekday.
func SetDay(ctx context.Context, db store.DBTX, tenantID, calendarID id.ID, day time.Time, business bool) error {
	return store.New(db).SetDay(ctx, store.SetDayParams{TenantID: tenantID, CalendarID: calendarID, Day: date(day), Business: business})
}
