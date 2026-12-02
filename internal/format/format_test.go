package format

import "testing"

func TestUSD(t *testing.T) {
	v := func(f float64) *float64 { return &f }
	for _, c := range []struct {
		usd                *float64
		estimated, unknown bool
		want               string
	}{
		{v(3.1), false, false, "$3.10"},
		{v(3.1), true, false, "~$3.10"},
		{v(0.004), false, false, "$0.004"},
		{v(0.0041), true, false, "~$0.004"},
		{v(0.0145), false, false, "$0.01"},
		{v(0.000012), false, false, "$0.00001"},
		{v(0), false, false, "$0.00"},
		{v(1234.5), false, false, "$1234.50"},
		{nil, false, true, "?"},
		{nil, true, true, "?"},
		{v(3.1), false, true, "$3.10 + ?"},
		{v(3.1), true, true, "~$3.10 + ?"},
	} {
		if got := USD(c.usd, c.estimated, c.unknown); got != c.want {
			t.Errorf("USD(%v, %v, %v) = %q, want %q", c.usd, c.estimated, c.unknown, got, c.want)
		}
	}
}

func TestTokens(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0", 842: "842", 999: "999", 1000: "1k", 1234: "1.2k", 9949: "9.9k", 9950: "10k",
		84_321: "84k", 999_499: "999k", 999_500: "1M", 1_234_567: "1.2M", 12_345_678: "12M",
		3_400_000_000: "3.4B", -1500: "-1.5k",
	} {
		if got := Tokens(n); got != want {
			t.Errorf("Tokens(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestRuntime(t *testing.T) {
	for ms, want := range map[int64]string{
		0: "0s", 999: "0s", 34_000: "34s", 754_000: "12m 34s", 60_000: "1m 00s",
		7_500_000: "2h 05m", -5: "0s",
	} {
		if got := Runtime(ms); got != want {
			t.Errorf("Runtime(%d) = %q, want %q", ms, got, want)
		}
	}
}
