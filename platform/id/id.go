// Package id generates and parses the UUIDs used as ids.
package id

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/raphi011/cbs/platform/clock"
)

// ID is a UUID. The zero value is the nil UUID and is never generated.
type ID [16]byte

// New returns a UUIDv7 (RFC 9562): 48 bits of the clock's Unix milliseconds,
// then random bits. Ids of different milliseconds sort by time.
func New(c clock.Clock) ID { return NewAt(c.Now()) }

// NewAt returns a UUIDv7 for the given time. Time returns t truncated to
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

// String returns the canonical lower-case form, 8-4-4-4-12.
func (id ID) String() string {
	var b [36]byte
	hex.Encode(b[0:8], id[0:4])
	hex.Encode(b[9:13], id[4:6])
	hex.Encode(b[14:18], id[6:8])
	hex.Encode(b[19:23], id[8:10])
	hex.Encode(b[24:36], id[10:16])
	b[8], b[13], b[18], b[23] = '-', '-', '-', '-'
	return string(b[:])
}

var errFormat = errors.New("id: not a UUID in the form xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx")

// Parse accepts only the 36-character hyphenated form. Any UUID version parses.
func Parse(s string) (ID, error) {
	var id ID
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return ID{}, errFormat
	}
	for _, p := range [...]struct{ from, to, at int }{{0, 8, 0}, {9, 13, 4}, {14, 18, 6}, {19, 23, 8}, {24, 36, 10}} {
		if _, err := hex.Decode(id[p.at:], []byte(s[p.from:p.to])); err != nil {
			return ID{}, errFormat
		}
	}
	return id, nil
}

func (id ID) MarshalText() ([]byte, error) { return []byte(id.String()), nil }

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
