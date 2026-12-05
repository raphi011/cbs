// Package posting is the posting transaction script: locks, validation,
// sequence numbers, balances, the hash chain, the capture of a hold and the
// sweep flag; and reversal. It runs inside the database transaction of the
// command; the caller owns idempotency and the command row.
package posting

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/ledger/internal/accounts"
	"github.com/raphi011/cbs/ledger/internal/chain"
	"github.com/raphi011/cbs/ledger/internal/holds"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

const (
	Debit  = "D"
	Credit = "C"
)

// Rejection reasons, besides those in package accounts. A rejected
// transaction books nothing and is recorded under its idempotency key.
const (
	EntityMismatch       = "entity_mismatch"
	AssetMismatch        = "asset_mismatch"
	Unbalanced           = "unbalanced"
	CreditsBlocked       = accounts.CreditsBlocked
	CreditExceedsBalance = "credit_exceeds_balance" // on a checked debit-normal account
	TypeCodeNotAllowed   = "type_code_not_allowed"
	CaptureExceedsHold   = "capture_exceeds_hold"
	TransactionNotFound  = "transaction_not_found"
	AlreadyReversed      = "already_reversed"
)

var (
	// ErrInvalid marks a request that is malformed against the metadata registry.
	ErrInvalid = errors.New("invalid request")
)

type Posting struct {
	AccountID    id.ID
	EntityID     id.ID
	AssetID      id.ID
	Direction    string       // Debit or Credit
	Amount       money.Amount // greater than 0
	ValueDate    *time.Time   // nil: the business date
	MinAvailable money.Amount // debits only: floor for available on a checked account
}

type Input struct {
	TenantID       id.ID
	IdempotencyKey string
	TypeCode       string
	Actor          string
	CorrelationID  *string
	CausationID    *string
	Traceparent    *string
	Postings       []Posting
	Metadata       map[string]string
	Reverses       *id.ID   // the transaction this one reverses
	Force          bool     // book without the funds check (a forced reversal)
	Capture        *Capture // the hold this transaction captures from
}

// Capture lowers an open hold of Account by Amount in the transaction that
// debits the account by it, or credits it if the hold is an incoming one.
type Capture struct {
	HoldID    id.ID
	AccountID id.ID
	Amount    money.Amount // greater than 0; the sum of the postings on Account on the hold's side
	Release   bool         // the remainder is released; otherwise the hold stays open
}

type Result struct {
	Rejection     string // empty when the transaction was booked
	RejectedBy    *id.ID // the account the rejection is about, if it is about one
	TransactionID id.ID
	BookedAt      time.Time
	Postings      []store.Posting // in input order
	Balances      []store.Balance // of every account posted to, by account id
	Hold          store.OpenHold  // of a capture, after it
	HoldOpen      bool
}

// holdChange is one event on a hold, applied in memory and written once the
// transaction is known to be accepted.
type holdChange struct {
	hold   *store.OpenHold
	amount money.Amount // after the event
	event  string
	closes bool
	// The account's balance after the event, but for what the postings
	// change: those are written first, so the event has their result.
	after store.Balance
}

// Post books one transaction, or returns the reason it is rejected.
func Post(ctx context.Context, q *store.Queries, c clock.Clock, in Input) (Result, error) {
	// metadata_fields rows never change, so they are read without a lock.
	metadata, fieldHashes, metadataHash, personal, err := hashMetadata(ctx, q, in.Metadata)
	if err != nil {
		return Result{}, err
	}

	var assetIDs, accountIDs []id.ID
	for _, p := range in.Postings {
		assetIDs = append(assetIDs, p.AssetID)
		accountIDs = append(accountIDs, p.AccountID)
	}

	// Lock order: calendars (shared; CloseDay takes one exclusively and
	// nothing after it, so their order cannot deadlock), then balances by
	// id. The calendars come from the assets the request names; validation
	// below proves these are the accounts' assets. accounts is read only
	// under the balance lock.
	if err := q.LockCalendarsOfAssets(ctx, assetIDs); err != nil {
		return Result{}, err
	}
	calendars, err := q.GetBusinessDatesOfAssets(ctx, assetIDs)
	if err != nil {
		return Result{}, err
	}
	businessDate := map[id.ID]pgtype.Date{}
	for _, cal := range calendars {
		businessDate[cal.AssetID] = cal.CurrentBusinessDate
	}
	locked, err := q.LockBalances(ctx, accountIDs)
	if err != nil {
		return Result{}, err
	}
	balances := map[id.ID]*store.Balance{}
	booked, available := map[id.ID]money.Amount{}, map[id.ID]money.Amount{} // before the transaction
	held := map[id.ID]store.Balance{}                                       // the rows before the transaction
	for i := range locked {
		held[locked[i].AccountID] = locked[i]
		balances[locked[i].AccountID] = &locked[i]
		booked[locked[i].AccountID] = locked[i].Booked
		available[locked[i].AccountID] = accounts.Available(locked[i])
	}
	rows, err := q.GetAccounts(ctx, accountIDs)
	if err != nil {
		return Result{}, err
	}
	accts := map[id.ID]*store.Account{}
	for i := range rows {
		accts[rows[i].AccountID] = &rows[i]
	}

	if reason, by := validate(in, accts); reason != "" {
		return Result{Rejection: reason, RejectedBy: by}, nil
	}

	// Hold changes, in memory first: nothing is written before the last check.
	var changes []holdChange
	var captured *store.OpenHold
	captureCloses := false
	if c := in.Capture; c != nil {
		if balances[c.AccountID] == nil {
			return Result{}, fmt.Errorf("%w: a capture must post to the held account", ErrInvalid)
		}
		h, err := q.GetOpenHold(ctx, store.GetOpenHoldParams{HoldID: c.HoldID, AccountID: c.AccountID})
		if errors.Is(err, pgx.ErrNoRows) {
			return Result{Rejection: accounts.HoldNotFound, RejectedBy: &c.AccountID}, nil
		}
		if err != nil {
			return Result{}, err
		}
		side, moved := Debit, money.Amount{}
		if h.HoldKind == holds.Incoming {
			side = Credit
		}
		for _, p := range in.Postings {
			if p.AccountID == c.AccountID && p.Direction == side {
				moved = moved.Add(p.Amount)
			}
		}
		if !moved.Equal(c.Amount) {
			return Result{}, fmt.Errorf("%w: the postings on the held account on the hold's side (%s) must add up to the captured amount", ErrInvalid, side)
		}
		if c.Amount.Cmp(h.Amount) > 0 {
			return Result{Rejection: CaptureExceedsHold, RejectedBy: &c.AccountID}, nil
		}
		captured = &h
		rest := h.Amount.Sub(c.Amount)
		switch {
		case !c.Release:
			changes = append(changes, holdChange{hold: captured, amount: rest, event: holds.Captured})
		case rest.IsZero():
			changes = append(changes, holdChange{hold: captured, amount: rest, event: holds.Captured, closes: true})
		default:
			changes = append(changes, holdChange{hold: captured, amount: rest, event: holds.Captured},
				holdChange{hold: captured, event: holds.Released, closes: true})
		}
		for i := range changes {
			holds.Shift(balances[c.AccountID], captured, changes[i].amount)
			changes[i].after = *balances[c.AccountID]
			captureCloses = changes[i].closes
		}
	}

	bookedAt := c.Now()
	res := Result{TransactionID: id.NewAt(bookedAt), BookedAt: bookedAt}
	header := chain.Header{
		TransactionID:  res.TransactionID,
		IdempotencyKey: in.IdempotencyKey,
		TypeCode:       in.TypeCode,
		Actor:          in.Actor,
		MetadataHash:   metadataHash,
	}
	header.ReversesTransactionID = in.Reverses
	if in.Capture != nil {
		header.HoldID = &in.Capture.HoldID
	}
	if in.CorrelationID != nil {
		header.CorrelationID = *in.CorrelationID
	}
	if in.CausationID != nil {
		header.CausationID = *in.CausationID
	}
	headerHash := chain.HeaderHash(header)

	floor := map[id.ID]money.Amount{}
	for _, p := range in.Postings {
		b := balances[p.AccountID]
		b.LastSeq++
		if p.Direction == Debit {
			b.Booked = b.Booked.Sub(p.Amount)
			if p.MinAvailable.Cmp(floor[p.AccountID]) > 0 {
				floor[p.AccountID] = p.MinAvailable
			}
		} else {
			b.Booked = b.Booked.Add(p.Amount)
		}
		valueDate := businessDate[p.AssetID]
		if p.ValueDate != nil {
			valueDate = pgtype.Date{Time: *p.ValueDate, Valid: true}
		}
		hash := chain.PostingHash(chain.Posting{
			Prev:         chain.Hash(b.LastHash),
			TenantID:     in.TenantID,
			AccountID:    p.AccountID,
			Seq:          b.LastSeq,
			EntityID:     p.EntityID,
			AssetID:      p.AssetID,
			Direction:    p.Direction,
			Amount:       p.Amount,
			BookedAt:     bookedAt,
			BusinessDate: businessDate[p.AssetID].Time,
			ValueDate:    valueDate.Time,
			HeaderHash:   headerHash,
		})
		b.LastHash = hash[:]
		res.Postings = append(res.Postings, store.Posting{
			TenantID:      in.TenantID,
			AccountID:     p.AccountID,
			Seq:           b.LastSeq,
			TransactionID: res.TransactionID,
			EntityID:      p.EntityID,
			AssetID:       p.AssetID,
			Direction:     p.Direction,
			Amount:        p.Amount,
			BookedAt:      pgtype.Timestamptz{Time: bookedAt, Valid: true},
			BusinessDate:  businessDate[p.AssetID],
			ValueDate:     valueDate,
			BalanceAfter:  b.Booked,
			// A posting changes booked only; the hold events of this
			// transaction follow it with what they change.
			PendingDebitAfter: held[p.AccountID].PendingDebit, ReservedAfter: held[p.AccountID].Reserved,
			PendingCreditAfter: held[p.AccountID].PendingCredit, CreditLimitAfter: held[p.AccountID].CreditLimit,
			HashVersion: chain.Version,
			Hash:        hash[:],
		})
	}

	// The sweep flag: a net credit raises the account's sweep hold by the
	// credit, so the money is never available between this commit and the
	// caller's own reserve. The raise leaves available where it was, which is
	// why it needs no funds check. A sweep hold this capture closes is gone.
	for i := range locked {
		b := &locked[i]
		a := accts[b.AccountID]
		credit := b.Booked.Sub(booked[b.AccountID])
		if a.SweepHoldID == nil || credit.Sign() <= 0 || (captureCloses && *a.SweepHoldID == captured.HoldID) {
			continue
		}
		h := captured
		if h == nil || h.HoldID != *a.SweepHoldID {
			row, err := q.GetOpenHold(ctx, store.GetOpenHoldParams{HoldID: *a.SweepHoldID, AccountID: b.AccountID})
			if err != nil {
				return Result{}, fmt.Errorf("sweep hold %s of account %s: %w", *a.SweepHoldID, b.AccountID, err)
			}
			h = &row
		}
		raised := h.Amount.Add(credit)
		holds.Shift(b, h, raised)
		changes = append(changes, holdChange{hold: h, amount: raised, event: holds.Adjusted, after: *b})
	}

	// A checked account must not end below its floor if the transaction
	// lowers its available. A net credit is accepted even while overdrawn,
	// and so is a capture, which takes what the hold had reserved.
	if !in.Force {
		for _, b := range locked {
			if accounts.Short(*accts[b.AccountID], available[b.AccountID], accounts.Available(b), floor[b.AccountID]) {
				return Result{Rejection: accounts.InsufficientFunds, RejectedBy: &b.AccountID}, nil
			}
		}
	}
	// The other side, after the funds of every account: Force does not skip
	// it, since it is no funds check.
	for _, b := range locked {
		if accounts.Over(*accts[b.AccountID], booked[b.AccountID], b.Booked) {
			return Result{Rejection: CreditExceedsBalance, RejectedBy: &b.AccountID}, nil
		}
	}

	err = q.InsertTransaction(ctx, store.InsertTransactionParams{
		TenantID:              in.TenantID,
		TransactionID:         res.TransactionID,
		IdempotencyKey:        in.IdempotencyKey,
		TypeCode:              in.TypeCode,
		ReversesTransactionID: in.Reverses,
		HoldID:                header.HoldID,
		BookedAt:              pgtype.Timestamptz{Time: bookedAt, Valid: true},
		HashVersion:           chain.Version,
		Metadata:              metadata,
		MetadataFieldHashes:   fieldHashes,
		MetadataHash:          metadataHash[:],
		HeaderHash:            headerHash[:],
		CorrelationID:         in.CorrelationID,
		CausationID:           in.CausationID,
		Traceparent:           in.Traceparent,
		Actor:                 in.Actor,
	})
	if err != nil {
		return Result{}, err
	}
	for _, f := range personal {
		err = q.InsertTransactionPII(ctx, store.InsertTransactionPIIParams{
			TenantID: in.TenantID, TransactionID: res.TransactionID, Field: f.field, Value: f.value, Salt: f.salt[:],
		})
		if err != nil {
			return Result{}, err
		}
	}
	for _, p := range res.Postings {
		if err := q.InsertPosting(ctx, store.InsertPostingParams(p)); err != nil {
			return Result{}, err
		}
	}
	// Each change was applied to the hold in memory already; replay the
	// amounts so every event records the amount after it.
	meta := holds.Meta{
		TenantID: in.TenantID, Actor: in.Actor, CorrelationID: in.CorrelationID, CausationID: in.CausationID,
		Traceparent: in.Traceparent, At: bookedAt,
	}
	for _, ch := range changes {
		ch.hold.Amount = ch.amount
		final := balances[ch.hold.AccountID]
		ch.after.Booked, ch.after.LastSeq = final.Booked, final.LastSeq
		if err := holds.Record(ctx, q, meta, accts[ch.hold.AccountID], &ch.after, ch.hold, ch.event, ch.closes, &res.TransactionID); err != nil {
			return Result{}, err
		}
	}
	if captured != nil {
		res.Hold, res.HoldOpen = *captured, !captureCloses
	}
	for _, b := range locked {
		err := q.UpdateBalance(ctx, store.UpdateBalanceParams{
			AccountID: b.AccountID, Booked: b.Booked, PendingDebit: b.PendingDebit, Reserved: b.Reserved,
			PendingCredit: b.PendingCredit, LastSeq: b.LastSeq, LastHash: b.LastHash,
		})
		if err != nil {
			return Result{}, err
		}
	}
	res.Balances = locked
	return res, nil
}

type ReverseInput struct {
	TenantID       id.ID
	IdempotencyKey string
	Actor          string
	CorrelationID  *string
	CausationID    *string
	Traceparent    *string
	TransactionID  id.ID // the original
	Force          bool  // book even if it overdraws a checked account
}

// Reverse books a transaction that mirrors the original's postings: same
// accounts, amounts and value dates, opposite directions, the original's
// type code. A transaction is reversed at most once.
func Reverse(ctx context.Context, q *store.Queries, c clock.Clock, in ReverseInput) (Result, error) {
	if err := q.LockReversal(ctx, store.LockReversalParams{TenantID: in.TenantID, TransactionID: in.TransactionID}); err != nil {
		return Result{}, err
	}
	// The id carries the millisecond of booked_at, which selects the partition.
	bookedFrom := pgtype.Timestamptz{Time: in.TransactionID.Time(), Valid: true}
	original, err := q.GetTransaction(ctx, store.GetTransactionParams{TransactionID: in.TransactionID, BookedFrom: bookedFrom})
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{Rejection: TransactionNotFound}, nil
	}
	if err != nil {
		return Result{}, err
	}
	if _, err := q.GetReversalOf(ctx, in.TransactionID); err == nil {
		return Result{Rejection: AlreadyReversed}, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Result{}, err
	}
	postings, err := q.ListTransactionPostings(ctx, store.ListTransactionPostingsParams{TransactionID: in.TransactionID, BookedFrom: bookedFrom})
	if err != nil {
		return Result{}, err
	}
	mirror := Input{
		TenantID: in.TenantID, IdempotencyKey: in.IdempotencyKey, TypeCode: original.TypeCode, Actor: in.Actor,
		CorrelationID: in.CorrelationID, CausationID: in.CausationID, Traceparent: in.Traceparent,
		Reverses: &in.TransactionID, Force: in.Force,
	}
	for _, p := range postings {
		direction := Debit
		if p.Direction == Debit {
			direction = Credit
		}
		mirror.Postings = append(mirror.Postings, Posting{
			AccountID: p.AccountID, EntityID: p.EntityID, AssetID: p.AssetID, Direction: direction, Amount: p.Amount,
			ValueDate: &p.ValueDate.Time,
		})
	}
	return Post(ctx, q, c, mirror) // a reversal has no metadata
}

// validate runs every check that needs no arithmetic on balances, one check
// at a time over all postings, and returns the first rejection reason with
// the account it is about.
// A balances row exists exactly when the accounts row does.
func validate(in Input, accts map[id.ID]*store.Account) (reason string, by *id.ID) {
	for _, p := range in.Postings {
		if _, ok := accts[p.AccountID]; !ok {
			return accounts.NotFound, &p.AccountID
		}
	}
	for _, p := range in.Postings {
		if accts[p.AccountID].Status != accounts.Open {
			return accounts.Closed, &p.AccountID
		}
	}
	type group struct{ entity, asset id.ID }
	net := map[group]money.Amount{}
	for _, p := range in.Postings {
		a := accts[p.AccountID]
		if p.EntityID != a.EntityID {
			return EntityMismatch, &p.AccountID
		}
		if p.AssetID != a.AssetID {
			return AssetMismatch, &p.AccountID
		}
		g := group{p.EntityID, p.AssetID}
		if p.Direction == Debit {
			net[g] = net[g].Sub(p.Amount)
		} else {
			net[g] = net[g].Add(p.Amount)
		}
	}
	for _, sum := range net {
		if !sum.IsZero() {
			return Unbalanced, nil
		}
	}
	for _, p := range in.Postings {
		a := accts[p.AccountID]
		if p.Direction == Debit && a.BlockDebits {
			return accounts.DebitsBlocked, &p.AccountID
		}
		if p.Direction == Credit && a.BlockCredits {
			return CreditsBlocked, &p.AccountID
		}
	}
	for _, p := range in.Postings {
		// NULL allows every type code.
		if list := accts[p.AccountID].TypeCodeAllowlist; list != nil && !slices.Contains(list, in.TypeCode) {
			return TypeCodeNotAllowed, &p.AccountID
		}
	}
	return "", nil
}

// StoredField is one entry of transactions.metadata.
type StoredField = chain.StoredField

// personalField is a value that goes to transaction_pii with its salt
// instead of transactions.metadata, so a redaction can delete it.
type personalField struct {
	field, value string
	salt         [chain.SaltSize]byte
}

// hashMetadata checks the values against the registry and returns the stored
// forms (transactions.metadata for the non-personal fields,
// transactions.metadata_field_hashes for all), the metadata hash, and the
// personal fields.
func hashMetadata(ctx context.Context, q *store.Queries, values map[string]string) (metadata, fieldHashes []byte, hash chain.Hash, personal []personalField, err error) {
	stored := map[string]StoredField{}
	hexHashes := map[string]string{}
	hashes := map[string]chain.Hash{}
	if len(values) > 0 {
		names := make([]string, 0, len(values))
		for name := range values {
			names = append(names, name)
		}
		fields, err := q.GetMetadataFields(ctx, names)
		if err != nil {
			return nil, nil, hash, nil, err
		}
		if len(fields) != len(names) {
			return nil, nil, hash, nil, fmt.Errorf("%w: metadata has a field that is not defined", ErrInvalid)
		}
		for _, f := range fields {
			isPersonal := f.Classification != "non_personal"
			value := values[f.Field]
			if !ValidMetadataValue(f.Type, value) {
				return nil, nil, hash, nil, fmt.Errorf("%w: metadata field %s is not a %s in canonical form", ErrInvalid, f.Field, f.Type)
			}
			var salt [chain.SaltSize]byte
			rand.Read(salt[:]) // never fails (Go 1.24+)
			h := chain.FieldHash(salt, value)
			if isPersonal {
				personal = append(personal, personalField{field: f.Field, value: value, salt: salt})
			} else {
				stored[f.Field] = StoredField{Value: value, Salt: hex.EncodeToString(salt[:])}
			}
			hexHashes[f.Field] = hex.EncodeToString(h[:])
			hashes[f.Field] = h
		}
	}
	if metadata, err = json.Marshal(stored); err != nil {
		return nil, nil, hash, nil, err
	}
	if fieldHashes, err = json.Marshal(hexHashes); err != nil {
		return nil, nil, hash, nil, err
	}
	return metadata, fieldHashes, chain.MetadataHash(hashes), personal, nil
}

var (
	integerForm = regexp.MustCompile(`^(0|-?[1-9][0-9]*)$`)
	decimalForm = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)
)

// ValidMetadataValue reports whether value is the form of a metadata type
// that is stored and hashed. The value is hashed exactly as given.
func ValidMetadataValue(fieldType, value string) bool {
	switch fieldType {
	case "string":
		return !strings.Contains(value, "\x00") // PostgreSQL text and jsonb cannot hold it
	case "integer":
		return integerForm.MatchString(value)
	case "decimal":
		return decimalForm.MatchString(value)
	case "boolean":
		return value == "true" || value == "false"
	case "date":
		t, err := time.Parse(time.DateOnly, value)
		return err == nil && t.Format(time.DateOnly) == value
	case "timestamp":
		t, err := time.Parse(time.RFC3339Nano, value)
		return err == nil && t.Format(time.RFC3339Nano) == value && t.Location() == time.UTC
	}
	return false
}
