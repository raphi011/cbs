// Package clock is the only source of time in the services.
package clock

import (
	"sync"
	"time"
)

// Clock returns the current time in UTC, truncated to microseconds, which is
// what PostgreSQL stores. A value read back from the database equals the one written.
type Clock interface {
	Now() time.Time
}

func norm(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// System reads the wall clock.
type System struct{}

func (System) Now() time.Time { return norm(time.Now()) }

// Test is a clock that moves only when told to. Safe for concurrent use.
type Test struct {
	mu  sync.Mutex
	now time.Time
}

func NewTest(start time.Time) *Test { return &Test{now: norm(start)} }

func (c *Test) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *Test) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = norm(t)
}

func (c *Test) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = norm(c.now.Add(d))
}
