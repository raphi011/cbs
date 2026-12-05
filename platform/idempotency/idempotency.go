// Package idempotency holds the idempotency window of a service (ch. 10):
// how long ago a command may have been issued, and how long its key is kept.
package idempotency

import (
	"errors"
	"fmt"
	"os"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Window is how long a command may be replayed. A command issued longer ago
// than Window is refused; its key is kept for Window plus Margin, so every
// command that passes the check still finds its key.
type Window struct {
	Window time.Duration
	Margin time.Duration // more than Skew
	// Skew is how far ahead of the service's clock a command may be issued.
	// A command issued in the future outlives its key by that much, so the
	// margin must be longer.
	Skew time.Duration
}

// Default is the window of a service that is given none.
var Default = Window{Window: 24 * time.Hour, Margin: 24 * time.Hour, Skew: time.Minute}

// FromEnv reads <prefix>_IDEMPOTENCY_WINDOW and <prefix>_IDEMPOTENCY_MARGIN,
// each a duration such as 24h, over Default. A service and its maintain
// command must agree on them, so they come from the environment and not
// from a flag of either.
func FromEnv(prefix string) (Window, error) {
	w := Default
	for name, to := range map[string]*time.Duration{prefix + "_IDEMPOTENCY_WINDOW": &w.Window, prefix + "_IDEMPOTENCY_MARGIN": &w.Margin} {
		if v := os.Getenv(name); v != "" {
			var err error
			if *to, err = time.ParseDuration(v); err != nil || *to <= 0 {
				return Window{}, fmt.Errorf("%s: want a duration greater than 0, such as 24h", name)
			}
		}
	}
	return w, w.Valid()
}

// Valid reports a window that would lose the key of a command it accepts.
func (w Window) Valid() error {
	if w.Window <= 0 || w.Skew < 0 || w.Margin <= w.Skew {
		return fmt.Errorf("the idempotency window must be greater than 0 and its margin longer than %s, which a command may be issued ahead", w.Skew)
	}
	return nil
}

// Check refuses a command by its issue time: unset is invalid; longer ago
// than the window, or further ahead than the skew, is out of range. A
// command that passes was first received no longer ago than the window plus
// the skew, so its key is among those received since Since.
func (w Window) Check(now time.Time, issued *timestamppb.Timestamp) error {
	if issued == nil || issued.CheckValid() != nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("meta.issued_at: must be set"))
	}
	switch age := now.Sub(issued.AsTime()); {
	case age > w.Window:
		return connect.NewError(connect.CodeOutOfRange,
			fmt.Errorf("meta.issued_at: the command was issued longer ago than the idempotency window of %s; it is not executed", w.Window))
	case age < -w.Skew:
		return connect.NewError(connect.CodeOutOfRange, errors.New("meta.issued_at: the command is issued in the future"))
	}
	return nil
}

// Kept is how long a key is kept after it was received.
func (w Window) Kept() time.Duration { return w.Window + w.Margin }

// Since is the receipt time from which keys count at now.
func (w Window) Since(now time.Time) time.Time { return now.Add(-w.Kept()) }
