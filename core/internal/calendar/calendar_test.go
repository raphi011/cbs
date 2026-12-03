package calendar

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestCutOff(t *testing.T) {
	for _, bad := range []string{"", "00:00", "24:01", "25:00", "12:60", "1:00", "12:00:00", "ab:cd"} {
		if _, err := ParseCutOff(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	day := pgtype.Date{Time: time.Date(2026, 3, 28, 0, 0, 0, 0, time.UTC), Valid: true}
	for _, c := range []struct{ cutOff, zone, want string }{
		{"18:00", "Europe/Vienna", "2026-03-28T17:00:00Z"},
		{"24:00", "UTC", "2026-03-29T00:00:00Z"}, // the end of the day
		{"24:00", "Europe/Vienna", "2026-03-28T23:00:00Z"},
		{"00:01", "America/New_York", "2026-03-28T04:01:00Z"},
	} {
		at, err := ParseCutOff(c.cutOff)
		if err != nil {
			t.Fatal(err)
		}
		cal := Calendar{CutOff: at, Zone: c.zone, CurrentBusinessDate: day}
		if got := CutOff(cal); got != c.cutOff {
			t.Errorf("%s formats as %s", c.cutOff, got)
		}
		got, err := ClosesAt(cal)
		if err != nil || got.UTC().Format(time.RFC3339) != c.want {
			t.Errorf("%s %s closes at %v (%v), want %s", c.cutOff, c.zone, got.UTC(), err, c.want)
		}
	}
	// The night the clocks go forward in Vienna: 18:00 is an hour earlier in UTC.
	at, _ := ParseCutOff("18:00")
	summer := Calendar{CutOff: at, Zone: "Europe/Vienna", CurrentBusinessDate: pgtype.Date{Time: day.Time.AddDate(0, 0, 1), Valid: true}}
	if got, _ := ClosesAt(summer); got.UTC().Format(time.RFC3339) != "2026-03-29T16:00:00Z" {
		t.Errorf("after the clock change: %v", got.UTC())
	}
	if _, err := ClosesAt(Calendar{CutOff: at, Zone: "Nowhere/None", CurrentBusinessDate: day}); err == nil {
		t.Error("an unknown zone was accepted")
	}
	if today, err := Today("Pacific/Auckland", time.Date(2026, 3, 28, 12, 0, 0, 0, time.UTC)); err != nil || today.Format(time.DateOnly) != "2026-03-29" {
		t.Errorf("today in Auckland: %v (%v)", today, err)
	}
}
