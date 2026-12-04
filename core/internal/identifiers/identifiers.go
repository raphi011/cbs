// Package identifiers is the registry of what the outside world names an
// account by: an IBAN from the entity's number range, or a number from a
// system before this one. A type and value point to one account, and the
// history says which one at any time. A value is given out once.
//
// An identifier follows its account. The IBAN of an opening is reserved,
// without an account, when the maker asks, so the answer and the checker
// have it; the approval points it to the account. It is active when the
// account is, and retired when the account is closed or the opening does
// not happen. One given to a pending account is reserved, to an active or
// closing one active. A retired identifier still names its last account.
package identifiers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/core/internal/identifiers/store"
	"github.com/raphi011/cbs/platform/id"
)

const (
	TypeIBAN   = "iban"   // issued from the number range
	TypeLegacy = "legacy" // an alias with a given value

	Reserved = "reserved" // of an account that is not active yet: does not receive
	Active   = "active"
	Retired  = "retired" // for good, unless it is moved to another account
)

var (
	ErrNotFound = errors.New("identifiers: not found")
	// ErrNoNumber: the entity has no number range, or it is used up.
	ErrNoNumber = errors.New("identifiers: no number to issue")
	ErrExists   = errors.New("identifiers: the value is taken")
)

type Identifier = store.Identifier

// Entry is the identifier after one change.
type Entry = store.HistoryRow

// Change is the command that changes an identifier, for its history.
type Change struct {
	TenantID   id.ID
	Actor, Key string
	At         time.Time
}

// iban builds the IBAN of a basic account number: ISO 13616, with the
// check digits of ISO 7064 mod 97-10.
func iban(country, bban string) string {
	return fmt.Sprintf("%s%02d%s", country, 98-mod97(bban+country+"00"), bban)
}

// mod97 is the remainder of a string of digits and capital letters, a
// letter counting as 10 to 35.
func mod97(s string) int {
	r := 0
	for _, c := range s {
		if c >= 'A' {
			r = (r*100 + int(c-'A') + 10) % 97
		} else {
			r = (r*10 + int(c-'0')) % 97
		}
	}
	return r
}

// CreateRange gives an entity its number range: IBANs of the country with
// the bank code and an account part of so many digits, from 1.
func CreateRange(ctx context.Context, db store.DBTX, tenantID, entityID id.ID, country, bankCode string, accountDigits int32) error {
	return store.New(db).CreateRange(ctx, store.CreateRangeParams{
		TenantID: tenantID, EntityID: entityID, Country: country, BankCode: bankCode, AccountDigits: accountDigits,
	})
}

func record(ctx context.Context, q *store.Queries, c Change, typ, value string, accountID *id.ID, status string) error {
	return q.InsertHistory(ctx, store.InsertHistoryParams{
		TenantID: c.TenantID, Type: typ, Value: value, AccountID: accountID, Status: status,
		Actor: c.Actor, IdempotencyKey: c.Key, ChangedAt: pgtype.Timestamptz{Time: c.At, Valid: true},
	})
}

// Add records a new identifier with a given value. ErrExists if the type
// has the value already, in whatever status.
func Add(ctx context.Context, db store.DBTX, c Change, typ, value string, accountID *id.ID, status string) error {
	q := store.New(db)
	n, err := q.Insert(ctx, store.InsertParams{TenantID: c.TenantID, Type: typ, Value: value, AccountID: accountID, Status: status})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrExists
	}
	return record(ctx, q, c, typ, value, accountID, status)
}

// Issue records the next IBAN of the entity's range and returns it. The
// range's row stays locked until the transaction ends; a transaction that
// is rolled back has issued nothing.
func Issue(ctx context.Context, db store.DBTX, c Change, entityID id.ID, accountID *id.ID, status string) (string, error) {
	next, err := store.New(db).NextNumber(ctx, entityID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNoNumber
	}
	if err != nil {
		return "", err
	}
	value := iban(next.Country, fmt.Sprintf("%s%0*d", next.BankCode, int(next.AccountDigits), next.Number))
	return value, Add(ctx, db, c, TypeIBAN, value, accountID, status)
}

func Get(ctx context.Context, db store.DBTX, typ, value string) (Identifier, error) {
	i, err := store.New(db).Get(ctx, store.GetParams{Type: typ, Value: value})
	if errors.Is(err, pgx.ErrNoRows) {
		return i, ErrNotFound
	}
	return i, err
}

// Lock is Get with the identifier's row locked until the transaction ends.
// Whoever also locks an account locks the account first.
func Lock(ctx context.Context, db store.DBTX, typ, value string) (Identifier, error) {
	i, err := store.New(db).Lock(ctx, store.LockParams{Type: typ, Value: value})
	if errors.Is(err, pgx.ErrNoRows) {
		return i, ErrNotFound
	}
	return i, err
}

// Set points the identifier to the account, in the status.
func Set(ctx context.Context, db store.DBTX, c Change, typ, value string, accountID *id.ID, status string) error {
	q := store.New(db)
	if err := q.Set(ctx, store.SetParams{Type: typ, Value: value, AccountID: accountID, Status: status}); err != nil {
		return err
	}
	return record(ctx, q, c, typ, value, accountID, status)
}

// Activate makes the reserved identifiers of an account active and returns
// them.
func Activate(ctx context.Context, db store.DBTX, c Change, accountID id.ID) ([]Identifier, error) {
	q := store.New(db)
	changed, err := q.Activate(ctx, &accountID)
	for _, i := range changed {
		if err == nil {
			err = record(ctx, q, c, i.Type, i.Value, i.AccountID, Active)
		}
	}
	return changed, err
}

// RetireAll retires the identifiers of an account and returns those that
// were active.
func RetireAll(ctx context.Context, db store.DBTX, c Change, accountID id.ID) (wereActive []Identifier, err error) {
	q := store.New(db)
	changed, err := q.RetireAll(ctx, &accountID)
	for _, i := range changed {
		if err == nil {
			err = record(ctx, q, c, i.Type, i.Value, i.AccountID, Retired)
		}
		if i.Status == Active {
			wereActive = append(wereActive, Identifier{TenantID: c.TenantID, Type: i.Type, Value: i.Value, AccountID: i.AccountID, Status: Retired})
		}
	}
	return wereActive, err
}

// List returns the identifiers of an account, by type and value.
func List(ctx context.Context, db store.DBTX, accountID id.ID) ([]Identifier, error) {
	return store.New(db).List(ctx, &accountID)
}

// History returns every state the identifier had, oldest first.
func History(ctx context.Context, db store.DBTX, typ, value string) ([]Entry, error) {
	return store.New(db).History(ctx, store.HistoryParams{Type: typ, Value: value})
}
