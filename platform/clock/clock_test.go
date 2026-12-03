package clock

import (
	"testing"
	"time"
)

func TestSystemIsUTCMicroseconds(t *testing.T) {
	now := System{}.Now()
	if now.Location() != time.UTC || now.Nanosecond()%1000 != 0 {
		t.Fatalf("got %v", now)
	}
	if d := time.Since(now); d < 0 || d > time.Minute {
		t.Fatalf("system clock off by %v", d)
	}
}

func TestTestClock(t *testing.T) {
	start := time.Date(2026, 1, 31, 23, 59, 59, 123456789, time.FixedZone("x", 3600))
	c := NewTest(start)
	want := time.Date(2026, 1, 31, 22, 59, 59, 123456000, time.UTC)
	if got := c.Now(); !got.Equal(want) || got.Location() != time.UTC || got.Nanosecond() != 123456000 {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !c.Now().Equal(c.Now()) {
		t.Fatal("clock moved on its own")
	}
	c.Advance(time.Hour)
	if got := c.Now(); !got.Equal(want.Add(time.Hour)) {
		t.Fatalf("after Advance: %v", got)
	}
	c.Set(start.Add(1500 * time.Nanosecond))
	if got := c.Now(); got.Nanosecond() != 123458000 {
		t.Fatalf("after Set: %v", got)
	}
}
