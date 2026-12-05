// Package traffic plays the bank's customers: a population of personas whose
// payments come in and go out as they would over months, and the scheme
// that answers and settles them. It is the workload of `make run`.
//
// Three parts, apart on purpose. A Persona says what a customer does on a
// day, and nothing of how it reaches the bank. Actions turns a day of the
// population into the ordered actions on the bank's outside surfaces, from
// a seed alone: no clock, no I/O, the same seed the same actions. The
// Runner sends them.
//
// A new thing a customer can do (a card payment, a savings deposit, a
// conversion) is a new Kind, its case in the Runner, and the moves of the
// personas who would do it. AGENTS.md makes that part of the change.
package traffic

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/raphi011/cbs/platform/money"
)

// Day is a simulated day. A persona's moves lie in its first 22 hours, so
// the scheme's answers and the settlement fit in the same day.
const (
	Day       = 24 * time.Hour
	lastMove  = 22 * time.Hour
	answerIn  = 2 * time.Minute
	returnIn  = time.Hour
	settleAt  = Day - time.Minute
	rejectPct = 4 // of payments out, by the scheme
	returnPct = 2 // of payments out, by the receiver after the scheme took it
)

type Kind string

const (
	PayIn  Kind = "pay_in"  // the scheme delivers a payment for the customer
	PayOut Kind = "pay_out" // the customer sends a payment
	Accept Kind = "accept"  // the scheme's answers to a payment out
	Reject Kind = "reject"
	Return Kind = "return"
	Settle Kind = "settle" // the scheme settles the day's cycle
)

// Action is one thing that happens to the bank from outside.
type Action struct {
	At   time.Duration // simulated, since the start of day 0
	Kind Kind
	Ref  string // the payment's end-to-end reference; of Settle, the cycle

	// Of PayIn and PayOut.
	Identifier   string // the customer's account
	Amount       money.Amount
	Counterparty string
	Text         string
}

// Move is a payment of a customer, as the persona sees it.
type Move struct {
	At           time.Duration // within the day, at most lastMove
	Out          bool
	Amount       int64 // in the asset's smallest unit, greater than 0
	Counterparty string
	Text         string
}

// Persona is a kind of customer.
type Persona struct {
	Name  string
	About string
	Count int // accounts of it in the population of `make run`
	// Legal says the customer is a legal person: a company, on the business
	// account.
	Legal bool
	// OverdraftLimit is what staff grant the account when it opens, in the
	// asset's smallest unit.
	OverdraftLimit int64
	// Moves are the customer's payments on a day, counted from 0. A month
	// has 30 days. It draws from r alone.
	Moves func(r *rand.Rand, day int) []Move
}

// Customer is an account of the bank and who uses it.
type Customer struct {
	Persona    *Persona
	Identifier string // the account's IBAN
}

// Actions are the actions of a day, in order. They depend on the seed, the
// day and each customer's place in the list, and on nothing else: a
// customer added at the end changes no other customer's day.
func Actions(seed uint64, customers []Customer, day int) []Action {
	start := time.Duration(day) * Day
	var actions []Action
	for i, c := range customers {
		r := rand.New(rand.NewPCG(seed, uint64(day)<<32|uint64(i)))
		for n, m := range c.Persona.Moves(r, day) {
			a := Action{
				At: start + m.At, Kind: PayIn, Ref: fmt.Sprintf("trf-%x-%d-%d-%d", seed, day, i, n),
				Identifier: c.Identifier, Amount: money.FromInt64(m.Amount), Counterparty: m.Counterparty, Text: m.Text,
			}
			if !m.Out {
				actions = append(actions, a)
				continue
			}
			a.Kind = PayOut
			answer := Action{At: a.At + answerIn, Kind: Accept, Ref: a.Ref}
			actions = append(actions, a)
			switch p := r.IntN(100); {
			case p < rejectPct:
				answer.Kind = Reject
			case p < rejectPct+returnPct:
				actions = append(actions, Action{At: a.At + returnIn, Kind: Return, Ref: a.Ref})
			}
			actions = append(actions, answer)
		}
	}
	actions = append(actions, Action{At: start + settleAt, Kind: Settle, Ref: fmt.Sprintf("trf-%x-%d", seed, day)})
	slices.SortStableFunc(actions, func(a, b Action) int { return cmp.Compare(a.At, b.At) })
	return actions
}
