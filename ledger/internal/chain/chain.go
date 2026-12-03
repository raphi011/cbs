// Package chain is the canonical form of the Ledger's hashes, version 1.
//
// Every hash is SHA-256 over a sequence of fields. Each field is written as
// its length in bytes (4 bytes, big-endian) followed by the bytes, so no two
// different field sequences share an encoding. The first field is a tag that
// names the kind of hash, so no two kinds share an input. Field forms:
//
//   - id: the 16 bytes of the UUID
//   - text: UTF-8
//   - absent optional field: zero length (a present value is never empty)
//   - integer (seq, hash version): 8 bytes, big-endian
//   - amount: decimal string of the integer in the asset's smallest unit
//   - booked_at: microseconds since the Unix epoch, UTC, as an integer
//   - date: YYYY-MM-DD
//   - hash: its 32 bytes
//
// A stored row records the version it was hashed with. A change to this
// file's output is a new version, never an edit of version 1.
package chain

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"slices"
	"time"

	"github.com/raphi011/cbs/platform/fieldcrypt"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

// Version is the canonical form this package writes.
const Version = 1

// SaltSize is the size of a metadata field's salt.
const SaltSize = fieldcrypt.SaltSize

type Hash = [sha256.Size]byte

// Encoder hashes length-prefixed fields. The request hash of the API is
// written with it as well.
type Encoder struct{ h hash.Hash }

// The kinds of hash. Each is the first field of its input.
const (
	TagField    = "cbs.ledger.field"
	TagMetadata = "cbs.ledger.metadata"
	TagHeader   = "cbs.ledger.header"
	TagPosting  = "cbs.ledger.posting"
	TagRoot     = "cbs.ledger.root"
	TagRequest  = "cbs.ledger.request"
)

func NewEncoder(tag string) *Encoder {
	return (&Encoder{sha256.New()}).Str(tag)
}

func (e *Encoder) Bytes(b []byte) *Encoder {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(b)))
	e.h.Write(n[:])
	e.h.Write(b)
	return e
}

func (e *Encoder) Str(s string) *Encoder { return e.Bytes([]byte(s)) }

func (e *Encoder) Int(v int64) *Encoder {
	return e.Bytes(binary.BigEndian.AppendUint64(nil, uint64(v)))
}

func (e *Encoder) ID(v id.ID) *Encoder { return e.Bytes(v[:]) }

// OptID writes an absent id as a zero-length field.
func (e *Encoder) OptID(v *id.ID) *Encoder {
	if v == nil {
		return e.Bytes(nil)
	}
	return e.ID(*v)
}

func (e *Encoder) Date(t time.Time) *Encoder { return e.Str(t.Format(time.DateOnly)) }

func (e *Encoder) Sum() Hash { return Hash(e.h.Sum(nil)) }

// FieldHash covers the salt and the canonical value of one metadata field.
func FieldHash(salt [SaltSize]byte, value string) Hash {
	return NewEncoder(TagField).Bytes(salt[:]).Str(value).Sum()
}

// MetadataHash covers the (field name, field hash) pairs, sorted by name.
func MetadataHash(fieldHashes map[string]Hash) Hash {
	names := make([]string, 0, len(fieldHashes))
	for name := range fieldHashes {
		names = append(names, name)
	}
	slices.Sort(names)
	e := NewEncoder(TagMetadata)
	for _, name := range names {
		h := fieldHashes[name]
		e.Str(name).Bytes(h[:])
	}
	return e.Sum()
}

// Header is what the header hash of a transaction covers. An empty
// CorrelationID or CausationID is an absent one.
type Header struct {
	TransactionID         id.ID
	IdempotencyKey        string
	TypeCode              string
	ReversesTransactionID *id.ID
	HoldID                *id.ID
	Actor                 string
	CorrelationID         string
	CausationID           string
	MetadataHash          Hash
}

func HeaderHash(h Header) Hash {
	return NewEncoder(TagHeader).
		ID(h.TransactionID).
		Str(h.IdempotencyKey).
		Str(h.TypeCode).
		OptID(h.ReversesTransactionID).
		OptID(h.HoldID).
		Str(h.Actor).
		Str(h.CorrelationID).
		Str(h.CausationID).
		Bytes(h.MetadataHash[:]).
		Sum()
}

// Posting is what the hash of a posting covers. Prev is the hash of the
// account's previous posting; the first one has 32 zero bytes.
type Posting struct {
	Prev         Hash
	TenantID     id.ID
	AccountID    id.ID
	Seq          int64
	EntityID     id.ID
	AssetID      id.ID
	Direction    string // D or C
	Amount       money.Amount
	BookedAt     time.Time
	BusinessDate time.Time
	ValueDate    time.Time
	HeaderHash   Hash
}

func PostingHash(p Posting) Hash {
	return NewEncoder(TagPosting).
		Int(Version).
		Bytes(p.Prev[:]).
		ID(p.TenantID).
		ID(p.AccountID).
		Int(p.Seq).
		ID(p.EntityID).
		ID(p.AssetID).
		Str(p.Direction).
		Str(p.Amount.String()).
		Int(p.BookedAt.UnixMicro()).
		Date(p.BusinessDate).
		Date(p.ValueDate).
		Bytes(p.HeaderHash[:]).
		Sum()
}
