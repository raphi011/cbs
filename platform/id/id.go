// Package id generates and parses the UUIDs used as ids.
package id

import (
	"crypto/rand"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/platform/clock"
)

// ID is a UUID. The zero value is the nil UUID and is never generated.
type ID uuid.UUID

// New returns a UUIDv7 (RFC 9562): 48 bits of the clock's Unix milliseconds,
// then random bits. Ids of different milliseconds sort by time.
func New(c clock.Clock) ID { return NewAt(c.Now()) }

// NewAt returns a UUIDv7 for the given time. Not uuid.NewV7, which reads the
// wall clock: the id's time must equal the injected time (S2). Time returns t truncated to
// milliseconds.
func NewAt(t time.Time) ID {
	var id ID
	rand.Read(id[6:]) // never fails (Go 1.24+)
	ms := uint64(t.UnixMilli())
	id[0], id[1], id[2] = byte(ms>>40), byte(ms>>32), byte(ms>>24)
	id[3], id[4], id[5] = byte(ms>>16), byte(ms>>8), byte(ms)
	id[6] = 0x70 | id[6]&0x0f
	id[8] = 0x80 | id[8]&0x3f
	return id
}

// Time returns the timestamp of a UUIDv7.
func (id ID) Time() time.Time {
	ms := int64(id[0])<<40 | int64(id[1])<<32 | int64(id[2])<<24 | int64(id[3])<<16 | int64(id[4])<<8 | int64(id[5])
	return time.UnixMilli(ms).UTC()
}

func (id ID) IsZero() bool { return id == ID{} }

func (id ID) String() string { return uuid.UUID(id).String() }

var errFormat = errors.New("id: not a UUID in the form xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx")

// Parse accepts only the 36-character hyphenated form, not the braced, URN or
// unhyphenated forms uuid.Parse also takes. Any UUID version parses.
func Parse(s string) (ID, error) {
	u, err := uuid.Parse(s)
	if err != nil || len(s) != 36 {
		return ID{}, errFormat
	}
	return ID(u), nil
}

func (id ID) MarshalText() ([]byte, error) { return uuid.UUID(id).MarshalText() }

func (id *ID) UnmarshalText(b []byte) (err error) {
	*id, err = Parse(string(b))
	return err
}

// UUIDValue and ScanUUID make pgx read and write an ID as a uuid column.
// A nullable column is scanned into *ID.
func (id ID) UUIDValue() (pgtype.UUID, error) { return pgtype.UUID{Bytes: id, Valid: true}, nil }

func (id *ID) ScanUUID(v pgtype.UUID) error {
	if !v.Valid {
		return errors.New("id: cannot scan NULL into ID")
	}
	*id = v.Bytes
	return nil
}
