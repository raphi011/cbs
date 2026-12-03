package currentaccount

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/raphi011/cbs/platform/money"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func day(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse(time.DateOnly, s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	if *update {
		if err := os.WriteFile(name, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(name)
	if err != nil || string(want) != got {
		t.Errorf("%s differs (%v); -update rewrites it. Got:\n%s", name, err, got)
	}
}

// The fee of every month of an account's life, for accounts that open and
// close on the days where the count goes wrong first: the ends of months of
// 28, 29, 30 and 31 days, and a life within one month. The file is the
// reviewed result; its columns are computed here and nowhere else.
func TestFeeGolden(t *testing.T) {
	var out strings.Builder
	out.WriteString("# monthly fee | active from | through | period: days/of fee ...\n")
	for _, c := range []struct{ fee, from, through string }{
		{"500", "2026-01-01", "2026-04-30"}, // whole months
		{"500", "2026-01-31", "2026-03-01"}, // one day at each end
		{"500", "2026-01-15", "2026-01-15"}, // opened and closed on a day
		{"500", "2026-02-28", "2026-03-31"}, // the last day of a February of 28
		{"500", "2028-02-29", "2028-03-01"}, // and of 29
		{"500", "2027-12-31", "2028-01-01"}, // over a year's end
		{"999", "2026-04-10", "2026-06-20"}, // a fee that does not divide
		{"1", "2026-01-16", "2026-03-15"},   // half of the smallest unit, both ways
		{"3", "2026-04-06", "2026-04-20"},   // exactly half, 1.5: to the even amount, up
		{"5", "2026-04-06", "2026-04-20"},   // and 2.5: down
		{"0", "2026-01-01", "2026-02-28"},
	} {
		monthly, err := money.Parse(c.fee)
		if err != nil {
			t.Fatal(err)
		}
		from, through := day(t, c.from), day(t, c.through)
		fmt.Fprintf(&out, "%s | %s | %s |", c.fee, c.from, c.through)
		total := money.Amount{}
		for p := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC); !p.After(through); p = p.AddDate(0, 1, 0) {
			days, of := Days(p, from, through)
			fee := Fee(monthly, days, of)
			total = total.Add(fee)
			fmt.Fprintf(&out, " %s: %d/%d %s", p.Format("2006-01"), days, of, fee)
		}
		fmt.Fprintf(&out, " | total %s\n", total)
	}
	golden(t, "testdata/fees.golden", out.String())

	// Outside the account's life a month has no days.
	if days, of := Days(day(t, "2026-02-01"), day(t, "2026-03-05"), day(t, "2026-03-31")); days != 0 || of != 28 {
		t.Errorf("a month before the account: %d/%d", days, of)
	}
	if days, _ := Days(day(t, "2026-04-01"), day(t, "2026-03-05"), day(t, "2026-03-31")); days != 0 {
		t.Errorf("a month after the account: %d", days)
	}
}

// The four insufficient-funds options, for an account that can pay, one
// that can pay a part, one with nothing and one that is overdrawn; each
// also while the account is closing.
func TestCollectGolden(t *testing.T) {
	var out strings.Builder
	out.WriteString("# option | due | available | closing -> charge waive open\n")
	for _, option := range Options {
		for _, available := range []string{"500", "100", "99", "40", "0", "-25"} {
			for _, closing := range []bool{false, true} {
				due, _ := money.Parse("100")
				have, _ := money.Parse(available)
				charge, waive := Collect(option, due, have, closing)
				open := due.Sub(charge).Sub(waive)
				if charge.Sign() < 0 || waive.Sign() < 0 || open.Sign() < 0 {
					t.Errorf("%s with %s: charge %s, waive %s", option, available, charge, waive)
				}
				fmt.Fprintf(&out, "%s | 100 | %s | %t -> %s %s %s\n", option, available, closing, charge, waive, open)
			}
		}
	}
	golden(t, "testdata/collect.golden", out.String())
}
