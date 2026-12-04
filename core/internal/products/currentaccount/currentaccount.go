// Package currentaccount is the one hand-written product: what a current
// account owes as its monthly fee, and what is booked of it when the
// account cannot pay. It computes and decides; it reads and writes nothing.
package currentaccount

import (
	"math/big"
	"time"

	"github.com/raphi011/cbs/platform/money"
)

// What happens to a fee the account's available funds do not cover.
const (
	Overdraw = "overdraw" // charged in full, whatever the balance
	Partial  = "partial"  // charged as far as the funds go, the rest waived
	Defer    = "defer"    // nothing charged: it stays open until the funds cover it
	Waive    = "waive"    // waived in full
)

// Options are the values of the product's term.
var Options = []string{Overdraw, Partial, Defer, Waive}

// Days counts the days of the month of period on which the account was
// active: from the day it became active to the day through, both included.
// of is the length of the month.
func Days(period, activeFrom, through time.Time) (days, of int) {
	first := time.Date(period.Year(), period.Month(), 1, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 1, -1)
	of = last.Day()
	if activeFrom.After(first) {
		first = activeFrom
	}
	if through.Before(last) {
		last = through
	}
	if last.Before(first) {
		return 0, of
	}
	return int(last.Sub(first).Hours()/24) + 1, of
}

// Fee is the monthly fee for days of a month of of days: pro rata by days,
// rounded half even to the asset's smallest unit.
// shortcut: the mode is fixed here; it becomes a parameter of the fee block
// with step 6 (C160).
func Fee(monthly money.Amount, days, of int) money.Amount {
	n, d := new(big.Int).Mul(monthly.BigInt(), big.NewInt(int64(days))), big.NewInt(int64(of))
	q, r := new(big.Int).QuoRem(n, d, new(big.Int))
	if twice := r.Lsh(r, 1).Cmp(d); twice > 0 || twice == 0 && q.Bit(0) == 1 {
		q.Add(q, big.NewInt(1))
	}
	amount, _ := money.Parse(q.String())
	return amount
}

// Collect decides what to book and what to waive of a fee, or of what is
// still open of one, given what the account has available. What is neither
// stays open. An account that is closing defers nothing: its closure brings
// the balance to zero either way.
func Collect(option string, due, available money.Amount, closing bool) (charge, waive money.Amount) {
	var zero money.Amount
	switch {
	case available.Cmp(due) >= 0, option == Overdraw, option == Defer && closing:
		return due, zero
	case option == Partial:
		if available.Sign() > 0 {
			charge = available
		}
		return charge, due.Sub(charge)
	case option == Waive:
		return zero, due
	}
	return zero, zero
}
