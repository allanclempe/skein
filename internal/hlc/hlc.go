// Package hlc implements a hybrid logical clock.
//
// Timestamps order events across devices whose wall clocks drift: a device
// never issues a timestamp lower than one it has already issued or observed.
// The device id is part of every timestamp, so two timestamps are never equal.
package hlc

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxCounter keeps the counter within the five digits of the string form.
const maxCounter = 99999

// Timestamp is a point in hybrid logical time.
type Timestamp struct {
	WallMs  int64
	Counter uint32
	Device  string
}

// String formats t as "<wall ms, 13 digits>.<counter, 5 digits>.<device>",
// which sorts lexicographically in the same order as Compare.
func (t Timestamp) String() string {
	return fmt.Sprintf("%013d.%05d.%s", t.WallMs, t.Counter, t.Device)
}

// Parse reads a timestamp produced by String.
func Parse(s string) (Timestamp, error) {
	parts := strings.SplitN(s, ".", 3)
	if len(parts) != 3 || parts[2] == "" {
		return Timestamp{}, fmt.Errorf("hlc: malformed timestamp %q", s)
	}
	wall, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return Timestamp{}, fmt.Errorf("hlc: malformed wall time in %q: %w", s, err)
	}
	counter, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil || counter > maxCounter {
		return Timestamp{}, fmt.Errorf("hlc: malformed counter in %q", s)
	}
	return Timestamp{WallMs: wall, Counter: uint32(counter), Device: parts[2]}, nil
}

// Compare returns -1, 0 or 1 as t is before, equal to or after o.
func (t Timestamp) Compare(o Timestamp) int {
	if c := cmp.Compare(t.WallMs, o.WallMs); c != 0 {
		return c
	}
	if c := cmp.Compare(t.Counter, o.Counter); c != 0 {
		return c
	}
	return strings.Compare(t.Device, o.Device)
}

// Clock issues timestamps for one device. It is safe for concurrent use.
type Clock struct {
	mu     sync.Mutex
	device string
	last   Timestamp
	now    func() time.Time
}

// New returns a clock for device using the system wall clock.
func New(device string) *Clock {
	return &Clock{device: device, now: time.Now}
}

// Now returns a timestamp for a local event, later than any timestamp this
// clock has issued or observed.
func (c *Clock) Now() Timestamp {
	c.mu.Lock()
	defer c.mu.Unlock()
	wall := c.now().UnixMilli()
	if wall > c.last.WallMs {
		c.last = Timestamp{WallMs: wall, Device: c.device}
	} else {
		c.advance()
	}
	return c.last
}

// Observe merges a timestamp received from another device, so that later
// local timestamps sort after it.
func (c *Clock) Observe(remote Timestamp) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if remote.WallMs > c.last.WallMs ||
		(remote.WallMs == c.last.WallMs && remote.Counter > c.last.Counter) {
		c.last.WallMs, c.last.Counter = remote.WallMs, remote.Counter
	}
}

// Last returns the latest timestamp this clock has issued or observed, the
// watermark every later timestamp sorts after. Its device is this clock's.
func (c *Clock) Last() Timestamp {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Timestamp{WallMs: c.last.WallMs, Counter: c.last.Counter, Device: c.device}
}

// advance moves past c.last without relying on the wall clock. When the
// counter is exhausted it borrows the next millisecond.
func (c *Clock) advance() {
	if c.last.Counter >= maxCounter {
		c.last.WallMs++
		c.last.Counter = 0
	} else {
		c.last.Counter++
	}
	c.last.Device = c.device
}
