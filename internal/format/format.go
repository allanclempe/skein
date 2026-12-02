// Package format renders costs, token counts and runtimes the same way in
// every surface: the CLI, the context line hooks inject and the MCP server
// (ADR 0015).
package format

import (
	"math"
	"strconv"
	"strings"
)

// Unknown stands for a cost skein cannot price.
const Unknown = "?"

// USD renders a cost: "$3.10", or "$0.004" below a cent, with "~" in front
// when part of it is a read-time estimate and " + ?" after it when part of
// the usage has no cost, so the real cost is higher. A nil usd is "?":
// unknown is never shown as $0.00.
func USD(usd *float64, estimated, unknown bool) string {
	if usd == nil {
		return Unknown
	}
	s := "$" + amount(*usd)
	if estimated {
		s = "~" + s
	}
	if unknown {
		s += " + " + Unknown
	}
	return s
}

// amount prints v with two decimals, or below a cent with as many as its
// first significant digit needs, up to six.
func amount(v float64) string {
	prec := 2
	for v > 0 && prec < 6 && math.Round(v*math.Pow10(prec)) == 0 {
		prec++
	}
	return strconv.FormatFloat(v, 'f', prec, 64)
}

// Tokens renders a token count compactly: 842, 1.2k, 84k, 1.2M, 3.4B. Below
// 10 of a unit it keeps one decimal, dropping ".0".
func Tokens(n int64) string {
	if n < 0 {
		return "-" + Tokens(-n)
	}
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}
	units := []string{"k", "M", "B", "T"}
	v := float64(n)
	for i, unit := range units {
		v /= 1000
		if math.Round(v) >= 1000 && i < len(units)-1 {
			continue
		}
		var s string
		if v < 9.95 {
			s = strconv.FormatFloat(math.Round(v*10)/10, 'f', 1, 64)
			s = strings.TrimSuffix(s, ".0")
		} else {
			s = strconv.FormatFloat(math.Round(v), 'f', 0, 64)
		}
		return s + unit
	}
	return strconv.FormatInt(n, 10)
}

// Runtime renders milliseconds of agent runtime: "34s", "12m 34s",
// "2h 05m", rounded down to the second.
func Runtime(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	s := ms / 1000
	h, m, sec := s/3600, s/60%60, s%60
	switch {
	case h > 0:
		return strconv.FormatInt(h, 10) + "h " + pad(m) + "m"
	case m > 0:
		return strconv.FormatInt(m, 10) + "m " + pad(sec) + "s"
	default:
		return strconv.FormatInt(sec, 10) + "s"
	}
}

func pad(n int64) string {
	if n < 10 {
		return "0" + strconv.FormatInt(n, 10)
	}
	return strconv.FormatInt(n, 10)
}
