package hlc

import (
	"sort"
	"testing"
	"time"
)

func fixedClock(device string, wall *int64) *Clock {
	c := New(device)
	c.now = func() time.Time { return time.UnixMilli(*wall) }
	return c
}

func TestNowIsMonotonicWhenWallClockStallsOrGoesBack(t *testing.T) {
	wall := int64(1_000)
	c := fixedClock("a", &wall)

	first := c.Now()
	second := c.Now() // same wall time
	wall = 500        // wall clock jumps back
	third := c.Now()

	if second.Compare(first) <= 0 || third.Compare(second) <= 0 {
		t.Fatalf("timestamps not increasing: %v %v %v", first, second, third)
	}
	if third.WallMs != 1_000 || third.Counter != 2 {
		t.Fatalf("got %v, want wall 1000 counter 2", third)
	}
}

func TestNowResetsCounterWhenWallClockAdvances(t *testing.T) {
	wall := int64(1_000)
	c := fixedClock("a", &wall)
	c.Now()
	c.Now()
	wall = 2_000
	if got := c.Now(); got.WallMs != 2_000 || got.Counter != 0 {
		t.Fatalf("got %v, want wall 2000 counter 0", got)
	}
}

func TestCounterOverflowBorrowsNextMillisecond(t *testing.T) {
	wall := int64(1_000)
	c := fixedClock("a", &wall)
	c.last = Timestamp{WallMs: 1_000, Counter: maxCounter, Device: "a"}
	if got := c.Now(); got.WallMs != 1_001 || got.Counter != 0 {
		t.Fatalf("got %v, want wall 1001 counter 0", got)
	}
}

func TestObserveOrdersLocalEventsAfterRemoteOnes(t *testing.T) {
	wall := int64(1_000)
	c := fixedClock("a", &wall)
	remote := Timestamp{WallMs: 5_000, Counter: 7, Device: "b"}

	c.Observe(remote)
	got := c.Now()

	if got.Compare(remote) <= 0 {
		t.Fatalf("local %v not after observed %v", got, remote)
	}
	if got.Device != "a" {
		t.Fatalf("device = %q, want a", got.Device)
	}
}

func TestStringRoundTripsAndSortsLikeCompare(t *testing.T) {
	stamps := []Timestamp{
		{WallMs: 2_000, Counter: 0, Device: "a"},
		{WallMs: 1_000, Counter: 12, Device: "b"},
		{WallMs: 1_000, Counter: 12, Device: "a"},
		{WallMs: 1_000, Counter: 3, Device: "laptop.home"},
	}
	strs := make([]string, len(stamps))
	for i, ts := range stamps {
		strs[i] = ts.String()
		parsed, err := Parse(strs[i])
		if err != nil || parsed != ts {
			t.Fatalf("Parse(%q) = %v, %v; want %v", strs[i], parsed, err, ts)
		}
	}

	sort.Strings(strs)
	sort.Slice(stamps, func(i, j int) bool { return stamps[i].Compare(stamps[j]) < 0 })
	for i := range stamps {
		if strs[i] != stamps[i].String() {
			t.Fatalf("string order %v differs from Compare order at %d", strs, i)
		}
	}
}

func TestParseRejectsMalformed(t *testing.T) {
	for _, s := range []string{"", "123", "123.00001", "abc.00001.a", "123.x.a", "123.100000.a", "123.00001."} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) succeeded, want error", s)
		}
	}
}

func TestLastIsTheWatermark(t *testing.T) {
	wall := int64(1_000)
	c := fixedClock("a", &wall)
	if got := c.Last(); got.WallMs != 0 || got.Counter != 0 || got.Device != "a" {
		t.Fatalf("Last of a new clock = %v", got)
	}
	issued := c.Now()
	if got := c.Last(); got != issued {
		t.Fatalf("Last = %v, want %v", got, issued)
	}
	c.Observe(Timestamp{WallMs: 9_000, Counter: 3, Device: "b"})
	if got := c.Last(); got != (Timestamp{WallMs: 9_000, Counter: 3, Device: "a"}) {
		t.Fatalf("Last after Observe = %v", got)
	}
}
