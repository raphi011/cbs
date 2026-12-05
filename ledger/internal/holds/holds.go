// Package holds reserves amounts on accounts. A hold is a stream of
// hold_events plus one open_holds row while it is open. Everything here runs
// under the account's balance lock, inside the caller's database transaction.
package holds

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/ledger/internal/accounts"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

// Authorisation is the kind that counts in pending_debit and may expire.
// Earmark, seizure and collateral count in reserved. Incoming counts in
// pending_credit, which is not part of available: the hold reserves nothing,
// so the funds rule never rejects it, and its capture is a credit.
const (
	Authorisation = "authorisation"
	Incoming      = accounts.IncomingHold
)

// Events.
const (
	Created  = "created"
	Adjusted = "adjusted"
	Captured = "captured"
	Released = "released"
	Expired  = "expired"
)

// Meta is who and when, written to every hold event.
type Meta struct {
	TenantID      id.ID
	Actor         string
	CorrelationID *string
	CausationID   *string
	Traceparent   *string
	At            time.Time
}

type Result struct {
	Rejection string
	Hold      store.OpenHold // after the command
	Open      bool
	Balance   store.Balance
}

// Shift sets the hold's amount, in memory, in the hold and in the component
// of the balance its kind counts in. Record and UpdateBalance store it.
func Shift(b *store.Balance, h *store.OpenHold, amount money.Amount) {
	delta := amount.Sub(h.Amount)
	switch h.HoldKind {
	case Authorisation:
		b.PendingDebit = b.PendingDebit.Add(delta)
	case Incoming:
		b.PendingCredit = b.PendingCredit.Add(delta)
	default:
		b.Reserved = b.Reserved.Add(delta)
	}
	h.Amount = amount
}

// Record appends the event that led to the hold's current amount and stores
// the open_holds row, or deletes it when the event closes the hold. A sweep
// flag that points at a closed hold ends with it. b is the account's balance
// as the event leaves it; the event row carries it for the publication.
func Record(ctx context.Context, q *store.Queries, m Meta, a *store.Account, b *store.Balance, h *store.OpenHold, event string, closes bool, transactionID *id.ID) error {
	h.LastEventSeq++
	err := q.InsertHoldEvent(ctx, store.InsertHoldEventParams{
		TenantID: m.TenantID, HoldID: h.HoldID, EventSeq: h.LastEventSeq, Event: event, AccountID: h.AccountID,
		EntityID: a.EntityID, AssetID: a.AssetID, HoldKind: h.HoldKind, AmountAfter: h.Amount, ExpiresAt: h.ExpiresAt,
		Rank: h.Rank, Reason: h.Reason, ExternalRef: h.ExternalRef, TransactionID: transactionID, Actor: m.Actor,
		CorrelationID: m.CorrelationID, CausationID: m.CausationID, Traceparent: m.Traceparent,
		OccurredAt: pgtype.Timestamptz{Time: m.At, Valid: true},
		AccountSeq: b.LastSeq, BookedAfter: b.Booked, PendingDebitAfter: b.PendingDebit, ReservedAfter: b.Reserved,
		PendingCreditAfter: b.PendingCredit, CreditLimitAfter: b.CreditLimit,
	})
	switch {
	case err != nil:
		return err
	case event == Created:
		return q.InsertOpenHold(ctx, store.InsertOpenHoldParams(*h))
	case !closes:
		return q.UpdateOpenHold(ctx, store.UpdateOpenHoldParams{HoldID: h.HoldID, Amount: h.Amount, LastEventSeq: h.LastEventSeq})
	}
	if a.SweepHoldID != nil && *a.SweepHoldID == h.HoldID {
		a.SweepHoldID = nil
		if err := q.ClearSweepHold(ctx, a.AccountID); err != nil {
			return err
		}
	}
	return q.DeleteOpenHold(ctx, h.HoldID)
}

// blocked is the rejection of a new hold or a raise by the block on the side
// the hold's capture posts to.
func blocked(a *store.Account, kind string) string {
	switch {
	case kind == Incoming && a.BlockCredits:
		return accounts.CreditsBlocked
	case kind != Incoming && a.BlockDebits:
		return accounts.DebitsBlocked
	}
	return ""
}

// lock takes the locks of a hold command: the calendar of the account's
// asset, then the balance. It returns nil for both when the account does not
// exist.
func lock(ctx context.Context, q *store.Queries, accountID id.ID) (*store.Balance, *store.Account, error) {
	if err := q.LockCalendarOfAccount(ctx, accountID); err != nil {
		return nil, nil, err
	}
	return accounts.Lock(ctx, q, accountID)
}

func save(ctx context.Context, q *store.Queries, b *store.Balance) error {
	return q.UpdateBalance(ctx, store.UpdateBalanceParams{
		AccountID: b.AccountID, Booked: b.Booked, PendingDebit: b.PendingDebit, Reserved: b.Reserved,
		PendingCredit: b.PendingCredit, LastSeq: b.LastSeq, LastHash: b.LastHash,
	})
}

type CreateInput struct {
	AccountID    id.ID
	Kind         string
	Amount       money.Amount // not negative
	MinAvailable money.Amount // floor for available on a checked account
	ExpiresAt    *time.Time   // authorisation only
	Rank         *int32
	Reason       *string
	ExternalRef  *string
}

// Create opens a hold. It is checked against available like a debit, unless
// it is an incoming one.
func Create(ctx context.Context, q *store.Queries, m Meta, in CreateInput) (Result, error) {
	b, a, err := lock(ctx, q, in.AccountID)
	switch {
	case err != nil:
		return Result{}, err
	case b == nil:
		return Result{Rejection: accounts.NotFound}, nil
	case a.Status != accounts.Open:
		return Result{Rejection: accounts.Closed}, nil
	case blocked(a, in.Kind) != "":
		return Result{Rejection: blocked(a, in.Kind)}, nil
	}
	h := store.OpenHold{
		TenantID: m.TenantID, HoldID: id.NewAt(m.At), AccountID: in.AccountID, HoldKind: in.Kind,
		Rank: in.Rank, Reason: in.Reason, ExternalRef: in.ExternalRef,
	}
	if in.ExpiresAt != nil {
		h.ExpiresAt = pgtype.Timestamptz{Time: *in.ExpiresAt, Valid: true}
	}
	before := accounts.Available(*b)
	Shift(b, &h, in.Amount)
	if accounts.Short(*a, before, accounts.Available(*b), in.MinAvailable) {
		return Result{Rejection: accounts.InsufficientFunds}, nil
	}
	if err := Record(ctx, q, m, a, b, &h, Created, false, nil); err != nil {
		return Result{}, err
	}
	return Result{Hold: h, Open: true, Balance: *b}, save(ctx, q, b)
}

// open locks the account and reads one of its open holds.
func open(ctx context.Context, q *store.Queries, accountID, holdID id.ID) (b *store.Balance, a *store.Account, h store.OpenHold, rejection string, err error) {
	if b, a, err = lock(ctx, q, accountID); err != nil {
		return nil, nil, h, "", err
	}
	if b == nil {
		return nil, nil, h, accounts.NotFound, nil
	}
	h, err = q.GetOpenHold(ctx, store.GetOpenHoldParams{HoldID: holdID, AccountID: accountID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, h, accounts.HoldNotFound, nil
	}
	return b, a, h, "", err
}

// Adjust sets the amount of an open hold. A raise is checked like a new
// hold; lowering is always allowed.
func Adjust(ctx context.Context, q *store.Queries, m Meta, accountID, holdID id.ID, amount, minAvailable money.Amount) (Result, error) {
	b, a, h, rejection, err := open(ctx, q, accountID, holdID)
	if err != nil || rejection != "" {
		return Result{Rejection: rejection}, err
	}
	if reason := blocked(a, h.HoldKind); amount.Cmp(h.Amount) > 0 && reason != "" {
		return Result{Rejection: reason}, nil
	}
	before := accounts.Available(*b)
	Shift(b, &h, amount)
	if accounts.Short(*a, before, accounts.Available(*b), minAvailable) {
		return Result{Rejection: accounts.InsufficientFunds}, nil
	}
	if err := Record(ctx, q, m, a, b, &h, Adjusted, false, nil); err != nil {
		return Result{}, err
	}
	return Result{Hold: h, Open: true, Balance: *b}, save(ctx, q, b)
}

// Constrain replaces the constraints of an open account, as
// accounts.SetConstraints does, and can change the sweep hold with them in
// the same transaction. release ends the hold the sweep flag points at, if
// there is one. sweep opens a hold for the account's own free money, booked
// less the open holds and not below 0, and points the flag at it: no credit
// lands between the hold and the flag, and no block stops the hold, which
// is the constraint's own. It returns the hold it opened.
func Constrain(ctx context.Context, q *store.Queries, m Meta, in accounts.Constraints, sweep *CreateInput, release bool) (accounts.Result, *store.OpenHold, error) {
	b, a, err := lock(ctx, q, in.AccountID)
	switch {
	case err != nil:
		return accounts.Result{}, nil, err
	case b == nil:
		return accounts.Result{Rejection: accounts.NotFound}, nil, nil
	case a.Status != accounts.Open:
		return accounts.Result{Rejection: accounts.Closed}, nil, nil
	}
	// A rejection is recorded in this transaction, so it comes before any
	// change: the named hold is checked here, and as released if it is the
	// one to release.
	if in.SweepHoldID != nil {
		if release && a.SweepHoldID != nil && *a.SweepHoldID == *in.SweepHoldID {
			return accounts.Result{Rejection: accounts.HoldNotFound}, nil, nil
		}
		if rejection, err := accounts.SweepRejection(ctx, q, in.AccountID, *in.SweepHoldID); err != nil || rejection != "" {
			return accounts.Result{Rejection: rejection}, nil, err
		}
	}
	if release && a.SweepHoldID != nil {
		h, err := q.GetOpenHold(ctx, store.GetOpenHoldParams{HoldID: *a.SweepHoldID, AccountID: in.AccountID})
		if err != nil {
			return accounts.Result{}, nil, fmt.Errorf("sweep hold %s of account %s: %w", *a.SweepHoldID, in.AccountID, err)
		}
		Shift(b, &h, money.Amount{})
		if err := Record(ctx, q, m, a, b, &h, Released, true, nil); err != nil {
			return accounts.Result{}, nil, err
		}
	}
	var opened *store.OpenHold
	if sweep != nil {
		opened = &store.OpenHold{
			TenantID: m.TenantID, HoldID: id.NewAt(m.At), AccountID: in.AccountID, HoldKind: sweep.Kind,
			Reason: sweep.Reason, ExternalRef: sweep.ExternalRef,
		}
		free := b.Booked.Sub(b.PendingDebit).Sub(b.Reserved)
		if free.Sign() < 0 {
			free = money.Amount{}
		}
		Shift(b, opened, free)
		if err := Record(ctx, q, m, a, b, opened, Created, false, nil); err != nil {
			return accounts.Result{}, nil, err
		}
		in.SweepHoldID = &opened.HoldID
	}
	if release || sweep != nil {
		if err := save(ctx, q, b); err != nil {
			return accounts.Result{}, nil, err
		}
	}
	res, err := accounts.SetConstraints(ctx, q, in)
	return res, opened, err
}

// Release ends an open hold. No restriction stops it.
func Release(ctx context.Context, q *store.Queries, m Meta, accountID, holdID id.ID) (Result, error) {
	b, a, h, rejection, err := open(ctx, q, accountID, holdID)
	if err != nil || rejection != "" {
		return Result{Rejection: rejection}, err
	}
	Shift(b, &h, money.Amount{})
	if err := Record(ctx, q, m, a, b, &h, Released, true, nil); err != nil {
		return Result{}, err
	}
	return Result{Hold: h, Balance: *b}, save(ctx, q, b)
}
