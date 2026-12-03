package chain

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

func mustID(s string) id.ID {
	v, err := id.Parse(s)
	if err != nil {
		panic(err)
	}
	return v
}

func sampleHeader() Header {
	return Header{
		TransactionID:  mustID("019bc186-de00-7000-8000-000000000071"),
		IdempotencyKey: "key-1",
		TypeCode:       "TRANSFER",
		Actor:          "core",
		CorrelationID:  "corr-1",
		CausationID:    "cause-1",
		MetadataHash: MetadataHash(map[string]Hash{
			"purpose": FieldHash([SaltSize]byte{1, 2, 3}, "rent"),
			"channel": FieldHash([SaltSize]byte{4, 5, 6}, "app"),
		}),
	}
}

func samplePosting() Posting {
	return Posting{
		TenantID:     mustID("019bc186-de00-7000-8000-0000000000aa"),
		AccountID:    mustID("019bc186-de00-7000-8000-0000000000ac"),
		Seq:          1,
		EntityID:     mustID("019bc186-de00-7000-8000-00000000000e"),
		AssetID:      mustID("019bc186-de00-7000-8000-00000000000a"),
		Direction:    "C",
		Amount:       money.FromInt64(12345),
		BookedAt:     time.Date(2026, 1, 15, 12, 0, 0, 123456000, time.UTC),
		BusinessDate: time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
		ValueDate:    time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC),
		HeaderHash:   HeaderHash(sampleHeader()),
	}
}

// Version 1 is frozen. If this test fails, the canonical form changed:
// that needs a new version, not new expected values.
func TestGolden(t *testing.T) {
	for name, c := range map[string]struct {
		got  Hash
		want string
	}{
		"field":          {FieldHash([SaltSize]byte{1, 2, 3}, "rent"), "edfb166d768b1a069d8ec8554dc9c3c12bd25532df6b248618daec4e7b47f654"},
		"metadata empty": {MetadataHash(nil), "78a601141e0f5cd9367b469f173e25b661f1fd209a4a57e4118bca19b4227d25"},
		"header":         {HeaderHash(sampleHeader()), "8efda6d5ecab76838a56908ae1103aa97863bba5e621c9a69fea6426d7226a44"},
		"posting":        {PostingHash(samplePosting()), "d47651d1d1835c4cfb6de20bbc4b370402e44695c035c2a043d79c2e8a0428d0"},
		"root":           {RootHash(samplePosting().TenantID, samplePosting().BookedAt, []Head{{AccountID: samplePosting().AccountID, LastSeq: 1, LastHash: make([]byte, 32)}}), "4ff663850dbffce2d9392d53a1200c1b4ccdad1df75c3f26d908d0bff63f387a"},
	} {
		if got := hex.EncodeToString(c.got[:]); got != c.want {
			t.Errorf("%s: got %s, want %s", name, got, c.want)
		}
	}
}

func TestEveryFieldIsCovered(t *testing.T) {
	other := mustID("019bc186-de00-7000-8000-0000000000ff")

	header := HeaderHash(sampleHeader())
	for name, change := range map[string]func(*Header){
		"transaction id":  func(h *Header) { h.TransactionID = other },
		"idempotency key": func(h *Header) { h.IdempotencyKey = "key-2" },
		"type code":       func(h *Header) { h.TypeCode = "FEE" },
		"reverses":        func(h *Header) { h.ReversesTransactionID = &other },
		"hold":            func(h *Header) { h.HoldID = &other },
		"actor":           func(h *Header) { h.Actor = "ops" },
		"correlation id":  func(h *Header) { h.CorrelationID = "" },
		"causation id":    func(h *Header) { h.CausationID = "" },
		"metadata":        func(h *Header) { h.MetadataHash = MetadataHash(nil) },
		// The same bytes split differently between two neighbouring fields.
		"field boundary": func(h *Header) { h.IdempotencyKey, h.TypeCode = "key-1T", "RANSFER" },
	} {
		h := sampleHeader()
		change(&h)
		if HeaderHash(h) == header {
			t.Errorf("header hash does not cover: %s", name)
		}
	}
	// The same id in the other optional slot.
	reverses, hold := sampleHeader(), sampleHeader()
	reverses.ReversesTransactionID, hold.HoldID = &other, &other
	if HeaderHash(reverses) == HeaderHash(hold) {
		t.Error("header hash does not tell reverses_transaction_id from hold_id")
	}

	posting := PostingHash(samplePosting())
	for name, change := range map[string]func(*Posting){
		"prev":          func(p *Posting) { p.Prev[31] = 1 },
		"tenant":        func(p *Posting) { p.TenantID = other },
		"account":       func(p *Posting) { p.AccountID = other },
		"seq":           func(p *Posting) { p.Seq = 2 },
		"entity":        func(p *Posting) { p.EntityID = other },
		"asset":         func(p *Posting) { p.AssetID = other },
		"direction":     func(p *Posting) { p.Direction = "D" },
		"amount":        func(p *Posting) { p.Amount = money.FromInt64(12346) },
		"booked at":     func(p *Posting) { p.BookedAt = p.BookedAt.Add(time.Microsecond) },
		"business date": func(p *Posting) { p.BusinessDate = p.BusinessDate.AddDate(0, 0, 1) },
		"value date":    func(p *Posting) { p.ValueDate = p.ValueDate.AddDate(0, 0, 1) },
		"header":        func(p *Posting) { p.HeaderHash[0] ^= 1 },
	} {
		p := samplePosting()
		change(&p)
		if PostingHash(p) == posting {
			t.Errorf("posting hash does not cover: %s", name)
		}
	}

	// booked_at is hashed as an instant, whatever the zone of the value.
	p := samplePosting()
	p.BookedAt = p.BookedAt.In(time.FixedZone("CET", 3600))
	if PostingHash(p) != posting {
		t.Error("posting hash depends on the time zone of booked_at")
	}
}

func TestMetadataHash(t *testing.T) {
	a, b := FieldHash([SaltSize]byte{1}, "x"), FieldHash([SaltSize]byte{2}, "x")
	if a == b {
		t.Error("field hash ignores the salt")
	}
	if MetadataHash(map[string]Hash{"f": a, "g": b}) == MetadataHash(map[string]Hash{"f": b, "g": a}) {
		t.Error("metadata hash ignores which field a hash belongs to")
	}
}
