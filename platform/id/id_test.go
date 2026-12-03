package id

import (
	"testing"
	"time"

	"github.com/raphi011/cbs/platform/clock"
)

func TestNew(t *testing.T) {
	c := clock.NewTest(time.Date(2026, 1, 15, 12, 0, 0, 123_000_000, time.UTC))
	a, b := New(c), New(c)
	if a == b {
		t.Fatal("two ids are equal")
	}
	// Many ids: the bits around version and variant are random, so one id
	// has them right by chance one time in 64.
	for range 100 {
		if x := New(c); x[6]>>4 != 7 || x[8]>>6 != 0b10 {
			t.Fatalf("version or variant wrong: %s", x)
		}
	}
	if !a.Time().Equal(c.Now()) {
		t.Fatalf("time %v, want %v", a.Time(), c.Now())
	}
	c.Advance(time.Millisecond)
	if later := New(c); later.String() <= a.String() || later.String() <= b.String() {
		t.Fatalf("id of a later millisecond does not sort after: %s, %s", a, later)
	}
}

func TestStringParse(t *testing.T) {
	const s = "018f3a1c-7b2e-7c4d-9a5f-0123456789ab"
	got, err := Parse(s)
	if err != nil || got.String() != s {
		t.Fatalf("Parse(%q) = %s, %v", s, got, err)
	}
	var viaText ID
	if err := viaText.UnmarshalText([]byte(s)); err != nil || viaText != got {
		t.Fatalf("UnmarshalText = %s, %v", viaText, err)
	}
	for _, bad := range []string{
		"", "018f3a1c7b2e7c4d9a5f0123456789ab", "018f3a1c-7b2e-7c4d-9a5f-0123456789a",
		"018f3a1c-7b2e-7c4d-9a5f-0123456789abc", "018f3a1c-7b2e-7c4d-9a5f-0123456789ag",
		"018f3a1c_7b2e-7c4d-9a5f-0123456789ab", "{018f3a1c-7b2e-7c4d-9a5f-0123456789ab}",
		"018f3a1-c7b2e-7c4d-9a5f-0123456789ab",
	} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("Parse(%q) succeeded", bad)
		}
	}
	if !(ID{}).IsZero() || got.IsZero() {
		t.Fatal("IsZero wrong")
	}
}
