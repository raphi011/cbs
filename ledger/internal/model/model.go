// Package model is an in-memory ledger: the oracle the tests compare the
// real one with. It restates the rules on plain maps and shares no code with
// the service. Ids come from the real ledger: the model returns a new
// transaction or hold, and the caller registers it under the id the real
// ledger gave it.
package model

import (
	"bytes"
	"maps"
	"slices"
	"time"

	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

type Asset struct {
	CalendarID id.ID
	Active     bool
}

type Constraints struct {
	BlockDebits  bool
	BlockCredits bool
	Allowlist    []string // nil allows every type code
	CreditLimit  money.Amount
	SweepHoldID  *id.ID
}

type Account struct {
	EntityID   id.ID
	AssetID    id.ID
	NormalSide string // "D" or "C"
	Checked    bool
	Open       bool
	Constraints
	Booked   money.Amount
	Postings []Posting // Postings[i] has seq i+1
}

type Posting struct {
	AccountID    id.ID
	Seq          int64
	EntityID     id.ID
	AssetID      id.ID
	Direction    string // D or C
	Amount       money.Amount
	BalanceAfter money.Amount
	BusinessDate string
	ValueDate    string
}

type PostingInput struct {
	AccountID    id.ID
	EntityID     id.ID
	AssetID      id.ID
	Direction    string
	Amount       money.Amount
	ValueDate    string // empty: the business date
	MinAvailable money.Amount
}

type Transaction struct {
	TypeCode string
	Postings []Posting // in input order
	Reversed bool
}

type HoldEvent struct {
	Event       string
	AmountAfter money.Amount
	Transaction *Transaction // of a capture or a sweep
}

type Hold struct {
	ID        id.ID // set by Register
	AccountID id.ID
	Kind      string
	Amount    money.Amount
	ExpiresAt *time.Time
	Open      bool
	Events    []HoldEvent
}

// Capture takes Amount from a hold in the transaction that debits its
// account, or credits it if the hold is an incoming one.
type Capture struct {
	AccountID id.ID
	HoldID    id.ID
	Amount    money.Amount
	Release   bool // the remainder is released
}

type Ledger struct {
	Calendars    map[id.ID]string // current business date
	Assets       map[id.ID]*Asset
	Entities     map[id.ID]bool
	Accounts     map[id.ID]*Account
	Holds        map[id.ID]*Hold // open and closed
	Transactions map[id.ID]*Transaction
}

func New() *Ledger {
	return &Ledger{
		Calendars:    map[id.ID]string{},
		Assets:       map[id.ID]*Asset{},
		Entities:     map[id.ID]bool{},
		Accounts:     map[id.ID]*Account{},
		Holds:        map[id.ID]*Hold{},
		Transactions: map[id.ID]*Transaction{},
	}
}

// Held sums the open holds of an account: authorisations, and the rest.
// CloseDay moves a calendar from date, which must be its current business
// date, to next.
func (l *Ledger) CloseDay(calendarID id.ID, date, next string) (rejection string) {
	current, ok := l.Calendars[calendarID]
	switch {
	case !ok:
		return "calendar_not_found"
	case current != date:
		return "business_date_not_current"
	}
	l.Calendars[calendarID] = next
	return ""
}

func (l *Ledger) Held(accountID id.ID) (pendingDebit, reserved, pendingCredit money.Amount) {
	for _, h := range l.Holds {
		switch {
		case !h.Open || h.AccountID != accountID:
		case h.Kind == "authorisation":
			pendingDebit = pendingDebit.Add(h.Amount)
		case h.Kind == "incoming":
			pendingCredit = pendingCredit.Add(h.Amount)
		default:
			reserved = reserved.Add(h.Amount)
		}
	}
	return pendingDebit, reserved, pendingCredit
}

func (l *Ledger) Available(accountID id.ID) money.Amount {
	a := l.Accounts[accountID]
	pendingDebit, reserved, _ := l.Held(accountID)
	return a.Booked.Sub(pendingDebit).Sub(reserved).Add(a.CreditLimit)
}

// CanOpenAccount reports whether the real ledger must accept OpenAccount.
func (l *Ledger) CanOpenAccount(entityID, assetID id.ID) bool {
	asset, ok := l.Assets[assetID]
	return ok && asset.Active && l.Entities[entityID]
}

func (l *Ledger) OpenAccount(accountID, entityID, assetID id.ID, normalSide string, checked bool) {
	l.Accounts[accountID] = &Account{EntityID: entityID, AssetID: assetID, NormalSide: normalSide, Checked: checked, Open: true}
}

// openHold returns the hold if it is an open hold of the account.
func (l *Ledger) openHold(accountID, holdID id.ID) *Hold {
	if h := l.Holds[holdID]; h != nil && h.Open && h.AccountID == accountID {
		return h
	}
	return nil
}

// SetConstraints replaces the constraints. release first ends the hold the
// sweep flag points at; openKind, if set, opens a hold of that kind for the
// account's free money and points the flag at it. The caller registers the
// hold it returns and sets the flag with Swept.
func (l *Ledger) SetConstraints(accountID id.ID, c Constraints, openKind string, release bool) (rejection string, opened *Hold) {
	a := l.Accounts[accountID]
	switch {
	case a == nil:
		return "account_not_found", nil
	case !a.Open:
		return "account_closed", nil
	}
	// The real ledger releases and opens before it checks the flag, and a
	// rejection rolls both back.
	switch {
	case c.SweepHoldID != nil && (l.openHold(accountID, *c.SweepHoldID) == nil || (release && a.SweepHoldID != nil && *a.SweepHoldID == *c.SweepHoldID)):
		return "hold_not_found", nil
	case c.SweepHoldID != nil && l.Holds[*c.SweepHoldID].Kind == "incoming":
		return "sweep_hold_incoming", nil
	}
	if release && a.SweepHoldID != nil {
		h := l.Holds[*a.SweepHoldID]
		h.set(money.Amount{}, "released", nil)
		l.end(h)
	}
	if openKind != "" {
		pendingDebit, reserved, _ := l.Held(accountID)
		free := a.Booked.Sub(pendingDebit).Sub(reserved)
		if free.Sign() < 0 {
			free = money.Amount{}
		}
		opened = &Hold{AccountID: accountID, Kind: openKind, Open: true}
		opened.set(free, "created", nil)
	}
	a.Constraints = c
	return "", opened
}

// Swept points the account's sweep flag at a hold SetConstraints opened.
func (l *Ledger) Swept(accountID, holdID id.ID) { l.Accounts[accountID].SweepHoldID = &holdID }

func (l *Ledger) CloseAccount(accountID id.ID) (rejection string) {
	a := l.Accounts[accountID]
	if a == nil {
		return "account_not_found"
	}
	if !a.Open {
		return "account_closed"
	}
	if pendingDebit, reserved, pendingCredit := l.Held(accountID); !a.Booked.IsZero() || !pendingDebit.IsZero() || !reserved.IsZero() || !pendingCredit.IsZero() {
		return "balance_not_zero"
	}
	for _, h := range l.Holds {
		if h.Open && h.AccountID == accountID {
			return "holds_open"
		}
	}
	a.Open = false
	return ""
}

// short is the funds rule: a checked account rejects a change that lowers
// available and leaves it below the floor.
func (l *Ledger) short(accountID id.ID, change, floor money.Amount) bool {
	return l.Accounts[accountID].Checked && change.Sign() < 0 && l.Available(accountID).Add(change).Cmp(floor) < 0
}

// set records an event that leaves the hold at amount.
func (h *Hold) set(amount money.Amount, event string, t *Transaction) {
	h.Amount = amount
	h.Events = append(h.Events, HoldEvent{Event: event, AmountAfter: amount, Transaction: t})
}

// end closes a hold. A sweep flag that points at it ends too.
func (l *Ledger) end(h *Hold) {
	h.Open = false
	if a := l.Accounts[h.AccountID]; a.SweepHoldID != nil && *a.SweepHoldID == h.ID {
		a.SweepHoldID = nil
	}
}

// CreateHold returns the rejection reason or the new hold, which the caller
// registers.
func (l *Ledger) CreateHold(accountID id.ID, kind string, amount, floor money.Amount, expiresAt *time.Time) (string, *Hold) {
	a := l.Accounts[accountID]
	switch {
	case a == nil:
		return "account_not_found", nil
	case !a.Open:
		return "account_closed", nil
	case kind == "incoming" && a.BlockCredits:
		return "credits_blocked", nil
	case kind != "incoming" && a.BlockDebits:
		return "debits_blocked", nil
	case kind != "incoming" && l.short(accountID, amount.Neg(), floor):
		return "insufficient_funds", nil
	}
	h := &Hold{AccountID: accountID, Kind: kind, ExpiresAt: expiresAt, Open: true}
	h.set(amount, "created", nil)
	return "", h
}

func (l *Ledger) Register(holdID id.ID, h *Hold) {
	h.ID = holdID
	l.Holds[holdID] = h
}

func (l *Ledger) AdjustHold(accountID, holdID id.ID, amount, floor money.Amount) (rejection string) {
	if l.Accounts[accountID] == nil {
		return "account_not_found"
	}
	h := l.openHold(accountID, holdID)
	if h == nil {
		return "hold_not_found"
	}
	raise := amount.Sub(h.Amount)
	if h.Kind == "incoming" { // it reserves nothing: no funds rule
		if raise.Sign() > 0 && l.Accounts[accountID].BlockCredits {
			return "credits_blocked"
		}
		h.set(amount, "adjusted", nil)
		return ""
	}
	if raise.Sign() > 0 && l.Accounts[accountID].BlockDebits {
		return "debits_blocked"
	}
	if l.short(accountID, raise.Neg(), floor) {
		return "insufficient_funds"
	}
	h.set(amount, "adjusted", nil)
	return ""
}

func (l *Ledger) ReleaseHold(accountID, holdID id.ID) (rejection string) {
	if l.Accounts[accountID] == nil {
		return "account_not_found"
	}
	h := l.openHold(accountID, holdID)
	if h == nil {
		return "hold_not_found"
	}
	h.set(money.Amount{}, "released", nil)
	l.end(h)
	return ""
}

// Expire ends every open hold whose expiry is not after now.
func (l *Ledger) Expire(now time.Time) {
	for _, h := range l.Holds {
		if h.Open && h.ExpiresAt != nil && !h.ExpiresAt.After(now) {
			h.set(money.Amount{}, "expired", nil)
			l.end(h)
		}
	}
}

// Post returns the rejection reason, or books the transaction. force skips
// the funds check; capture, if not nil, takes from a hold.
func (l *Ledger) Post(typeCode string, in []PostingInput, force bool, capture *Capture) (rejection string, booked *Transaction) {
	for _, p := range in {
		if l.Accounts[p.AccountID] == nil {
			return "account_not_found", nil
		}
	}
	for _, p := range in {
		if !l.Accounts[p.AccountID].Open {
			return "account_closed", nil
		}
	}
	for _, p := range in {
		a := l.Accounts[p.AccountID]
		if a.EntityID != p.EntityID {
			return "entity_mismatch", nil
		}
		if a.AssetID != p.AssetID {
			return "asset_mismatch", nil
		}
	}
	// Debits equal credits per entity and asset.
	sums := map[[2]id.ID][2]money.Amount{}
	for _, p := range in {
		k := [2]id.ID{p.EntityID, p.AssetID}
		s := sums[k]
		if p.Direction == "D" {
			s[0] = s[0].Add(p.Amount)
		} else {
			s[1] = s[1].Add(p.Amount)
		}
		sums[k] = s
	}
	for _, s := range sums {
		if !s[0].Equal(s[1]) {
			return "unbalanced", nil
		}
	}
	for _, p := range in {
		a := l.Accounts[p.AccountID]
		if p.Direction == "D" && a.BlockDebits {
			return "debits_blocked", nil
		}
		if p.Direction == "C" && a.BlockCredits {
			return "credits_blocked", nil
		}
	}
	for _, p := range in {
		if a := l.Accounts[p.AccountID]; a.Allowlist != nil && !slices.Contains(a.Allowlist, typeCode) {
			return "type_code_not_allowed", nil
		}
	}
	var captured *Hold
	if capture != nil {
		if captured = l.openHold(capture.AccountID, capture.HoldID); captured == nil {
			return "hold_not_found", nil
		}
		if capture.Amount.Cmp(captured.Amount) > 0 {
			return "capture_exceeds_hold", nil
		}
	}

	// Net change of booked and highest floor per account.
	change := map[id.ID]money.Amount{}
	floor := map[id.ID]money.Amount{}
	for _, p := range in {
		if p.Direction == "D" {
			change[p.AccountID] = change[p.AccountID].Sub(p.Amount)
			if p.MinAvailable.Cmp(floor[p.AccountID]) > 0 {
				floor[p.AccountID] = p.MinAvailable
			}
		} else {
			change[p.AccountID] = change[p.AccountID].Add(p.Amount)
		}
	}
	// What the transaction does to available: the postings; plus what the
	// capture takes off the hold; minus a net credit that is swept into the
	// account's sweep hold, unless the capture ends that hold.
	sweep := map[id.ID]*Hold{}
	for accountID, delta := range change {
		a := l.Accounts[accountID]
		if captured != nil && accountID == capture.AccountID && captured.Kind != "incoming" { // an incoming hold held nothing back
			if capture.Release {
				delta = delta.Add(captured.Amount)
			} else {
				delta = delta.Add(capture.Amount)
			}
		}
		if a.SweepHoldID != nil && change[accountID].Sign() > 0 && (capture == nil || !capture.Release || *a.SweepHoldID != capture.HoldID) {
			sweep[accountID] = l.Holds[*a.SweepHoldID]
			delta = delta.Sub(change[accountID])
		}
		if !force && l.short(accountID, delta, floor[accountID]) {
			return "insufficient_funds", nil
		}
	}
	// A checked debit-normal account takes no credit that leaves booked
	// above zero. After the funds of every account, and not skipped by force.
	for accountID, delta := range change {
		a := l.Accounts[accountID]
		if a.Checked && a.NormalSide == "D" && delta.Sign() > 0 && a.Booked.Add(delta).Sign() > 0 {
			return "credit_exceeds_balance", nil
		}
	}

	booked = &Transaction{TypeCode: typeCode}
	for _, p := range in {
		a := l.Accounts[p.AccountID]
		if p.Direction == "D" {
			a.Booked = a.Booked.Sub(p.Amount)
		} else {
			a.Booked = a.Booked.Add(p.Amount)
		}
		businessDate := l.Calendars[l.Assets[a.AssetID].CalendarID]
		valueDate := p.ValueDate
		if valueDate == "" {
			valueDate = businessDate
		}
		posting := Posting{
			AccountID: p.AccountID, Seq: int64(len(a.Postings) + 1), EntityID: p.EntityID, AssetID: p.AssetID,
			Direction: p.Direction, Amount: p.Amount, BalanceAfter: a.Booked,
			BusinessDate: businessDate, ValueDate: valueDate,
		}
		a.Postings = append(a.Postings, posting)
		booked.Postings = append(booked.Postings, posting)
	}
	if captured != nil {
		rest := captured.Amount.Sub(capture.Amount)
		captured.set(rest, "captured", booked)
		if capture.Release {
			if !rest.IsZero() {
				captured.set(money.Amount{}, "released", booked)
			}
			l.end(captured)
		}
	}
	// By account id, the order the real ledger writes the events of one hold in.
	for _, accountID := range slices.SortedFunc(maps.Keys(sweep), func(a, b id.ID) int { return bytes.Compare(a[:], b[:]) }) {
		h := sweep[accountID]
		h.set(h.Amount.Add(change[accountID]), "adjusted", booked)
	}
	return "", booked
}

// Reverse mirrors the postings of a transaction, ordered by account id and
// seq. A transaction is reversed once.
func (l *Ledger) Reverse(transactionID id.ID, force bool) (rejection string, booked *Transaction) {
	original := l.Transactions[transactionID]
	if original == nil {
		return "transaction_not_found", nil
	}
	if original.Reversed {
		return "already_reversed", nil
	}
	postings := slices.Clone(original.Postings)
	slices.SortFunc(postings, func(a, b Posting) int {
		if c := bytes.Compare(a.AccountID[:], b.AccountID[:]); c != 0 {
			return c
		}
		return int(a.Seq - b.Seq)
	})
	var mirror []PostingInput
	for _, p := range postings {
		direction := "D"
		if p.Direction == "D" {
			direction = "C"
		}
		mirror = append(mirror, PostingInput{
			AccountID: p.AccountID, EntityID: p.EntityID, AssetID: p.AssetID, Direction: direction, Amount: p.Amount,
			ValueDate: p.ValueDate,
		})
	}
	if rejection, booked = l.Post(original.TypeCode, mirror, force, nil); rejection == "" {
		original.Reversed = true
	}
	return rejection, booked
}
