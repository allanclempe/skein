package taskid

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const (
	a = "01JDW8H2C5E9QK7M3T1V6R4XNA"
	b = "01JDW8H2C5E9QK7M3T1V6R4XNB"
	// c and d share their last 8 and 9 characters.
	c = "01JDW8H2C5E9QK7M3A2V6R4XNC"
	d = "01JDW8H2C5E9QK7M3B2V6R4XNC"
)

func TestNewIsValid(t *testing.T) {
	id := New()
	if !Valid(id) || !Valid(strings.ToLower(id)) {
		t.Errorf("Valid(%q) = false", id)
	}
	for _, bad := range []string{"", "1v6r4xna", a[:25], a + "0", "01JDW8H2C5E9QK7M3T1V6R4XNU"} {
		if Valid(bad) {
			t.Errorf("Valid(%q) = true", bad)
		}
	}
}

func TestShorten(t *testing.T) {
	got := Shorten([]string{a, b, c, d, a})
	want := map[string]string{
		a: "1v6r4xna",
		b: "1v6r4xnb",
		c: "a2v6r4xnc",
		d: "b2v6r4xnc",
	}
	if len(got) != len(want) {
		t.Fatalf("Shorten = %v, want %v", got, want)
	}
	for id, s := range want {
		if got[id] != s {
			t.Errorf("Shorten[%s] = %q, want %q", id, got[id], s)
		}
	}
	if got := Shorten(nil); len(got) != 0 {
		t.Errorf("Shorten(nil) = %v", got)
	}
}

func TestResolve(t *testing.T) {
	ids := []string{a, b, c, d}
	for ref, want := range map[string]string{
		a:                            a,
		strings.ToLower(b):           b,
		"1v6r4xna":                   a,
		"1V6R4XNB":                   b,
		"4xna":                       a,
		" 4xnb ":                     b,
		"a2v6r4xnc":                  c,
		"3B2V6R4XNC":                 d,
		"m3a2v6r4xnc":                c,
		"01jdw8h2c5e9qk7m3b2v6r4xnc": d,
	} {
		got, err := Resolve(ref, ids)
		if err != nil || got != want {
			t.Errorf("Resolve(%q) = %q, %v; want %q", ref, got, err, want)
		}
	}
}

func TestResolveErrors(t *testing.T) {
	ids := []string{a, b, c, d}
	if _, err := Resolve("xna", ids); err == nil || !strings.Contains(err.Error(), "too short") {
		t.Errorf("Resolve of 3 characters = %v", err)
	}
	for _, ref := range []string{"zzzz", "x" + a, "1v6r4xnz"} {
		if _, err := Resolve(ref, ids); !errors.Is(err, ErrNotFound) {
			t.Errorf("Resolve(%q) = %v, want ErrNotFound", ref, err)
		}
	}
	_, err := Resolve("r4xnc", ids)
	var amb *AmbiguousError
	if !errors.As(err, &amb) || !slices.Equal(amb.Matches, []string{c, d}) {
		t.Fatalf("Resolve(r4xnc) = %v, want ambiguity between c and d", err)
	}
	if _, err := Resolve("xnc", append(ids, a)); err == nil {
		t.Error("short ref with duplicates resolved")
	}
	if got, err := Resolve("4xna", []string{a, a}); err != nil || got != a {
		t.Errorf("Resolve with a duplicated id = %q, %v", got, err)
	}
}
