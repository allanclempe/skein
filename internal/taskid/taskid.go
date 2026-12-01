// Package taskid makes and resolves task ids. A task's id is a ULID, 26
// characters of Crockford base32, written in full in events and JSON output.
// People see its short id: the last ShortLen characters, lowercased, like a
// git short SHA, widened one character at a time while it would collide with
// another task's (ADR 0007).
package taskid

import (
	"errors"
	"fmt"
	"strings"

	"github.com/oklog/ulid/v2"
)

const (
	// Len is the length of a full id.
	Len = ulid.EncodedSize
	// ShortLen is the length of a short id that collides with no other.
	ShortLen = 8
	// MinRefLen is the shortest suffix Resolve accepts.
	MinRefLen = 4
)

// New returns a new task id.
func New() string {
	return ulid.Make().String()
}

// Valid reports whether id is a full task id, in either case.
func Valid(id string) bool {
	_, err := ulid.ParseStrict(strings.ToUpper(id))
	return len(id) == Len && err == nil
}

// Shorten returns the short id of each of ids: the shortest lowercase suffix,
// ShortLen characters or more, that no other id ends with. Ids are compared
// case-insensitively; duplicates count once.
func Shorten(ids []string) map[string]string {
	lower := make(map[string]string, len(ids)) // lowercased -> as given
	for _, id := range ids {
		lower[strings.ToLower(id)] = id
	}
	out := make(map[string]string, len(lower))
	pending := make([]string, 0, len(lower))
	for l := range lower {
		pending = append(pending, l)
	}
	for n := ShortLen; len(pending) > 0; n++ {
		counts := make(map[string]int, len(lower))
		for l := range lower {
			counts[suffix(l, n)]++
		}
		var next []string
		for _, l := range pending {
			if s := suffix(l, n); counts[s] == 1 || n >= len(l) {
				out[lower[l]] = s
			} else {
				next = append(next, l)
			}
		}
		pending = next
	}
	return out
}

func suffix(s string, n int) string {
	if n >= len(s) {
		return s
	}
	return s[len(s)-n:]
}

// ErrNotFound is returned when no task matches a reference.
var ErrNotFound = errors.New("no task matches")

// AmbiguousError is returned when a suffix matches several tasks.
type AmbiguousError struct {
	Ref     string
	Matches []string // the full ids matched, in the order given to Resolve
}

func (e *AmbiguousError) Error() string {
	return fmt.Sprintf("task id %q is ambiguous: %d tasks match", e.Ref, len(e.Matches))
}

// Resolve returns the id among ids that ref names: a full id, or a suffix of
// MinRefLen characters or more that only one id ends with. Both match in
// either case. It returns an error wrapping ErrNotFound when none matches and
// an *AmbiguousError when several do.
func Resolve(ref string, ids []string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(ref))
	if len(r) < MinRefLen {
		return "", fmt.Errorf("task id %q is too short: give at least %d characters", ref, MinRefLen)
	}
	if len(r) > Len {
		return "", fmt.Errorf("%w %q", ErrNotFound, ref)
	}
	var matches []string
	seen := map[string]bool{}
	for _, id := range ids {
		l := strings.ToLower(id)
		if seen[l] || !strings.HasSuffix(l, r) {
			continue
		}
		seen[l] = true
		matches = append(matches, id)
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("%w %q", ErrNotFound, ref)
	case 1:
		return matches[0], nil
	}
	return "", &AmbiguousError{Ref: ref, Matches: matches}
}
