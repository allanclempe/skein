package hooks

import (
	"regexp"
	"slices"
	"strings"
)

// TicketKey is a ticket key with a configured prefix, found in text.
type TicketKey struct {
	// Provider is the tracker its prefix is configured for.
	Provider string `json:"provider"`
	// Key is the key in upper case (BLA-733).
	Key string `json:"key"`
}

// TicketMatcher finds ticket keys with a configured prefix in free text,
// such as a prompt. It is compiled once from the [tickets] prefixes and
// works in memory, so a prompt without a key costs no index access.
type TicketMatcher struct {
	re        *regexp.Regexp // nil when no prefix is configured
	providers map[string]string
}

// NewTicketMatcher compiles a matcher for prefixes, which maps each ticket
// key prefix (any case) to its tracker. With no prefix it matches nothing.
func NewTicketMatcher(prefixes map[string]string) *TicketMatcher {
	m := &TicketMatcher{providers: map[string]string{}}
	var alts []string
	for prefix, provider := range prefixes {
		upper := strings.ToUpper(prefix)
		m.providers[upper] = provider
		alts = append(alts, regexp.QuoteMeta(upper))
	}
	if len(alts) == 0 {
		return m
	}
	// Longest first, so BLAH wins over BLA where both could match.
	slices.SortFunc(alts, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	// A key is a word of its own: "(BLA-12)" and "bla-12," match,
	// "XBLA-12" and "BLA-12a" do not.
	m.re = regexp.MustCompile(`(?i)\b(` + strings.Join(alts, "|") + `)-([0-9]+)\b`)
	return m
}

// maxTicketKeys caps how many keys ExtractTicketKeys returns, so a prompt
// pasting a long list costs a bounded number of lookups.
const maxTicketKeys = 5

// ExtractTicketKeys returns the distinct ticket keys in text with a
// configured prefix, in order of first mention, at most maxTicketKeys.
func (m *TicketMatcher) ExtractTicketKeys(text string) []TicketKey {
	if m == nil || m.re == nil {
		return nil
	}
	var out []TicketKey
	seen := map[string]bool{}
	for _, loc := range m.re.FindAllStringSubmatchIndex(text, -1) {
		prefix := strings.ToUpper(text[loc[2]:loc[3]])
		key := prefix + "-" + text[loc[4]:loc[5]]
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, TicketKey{Provider: m.providers[prefix], Key: key})
		if len(out) == maxTicketKeys {
			break
		}
	}
	return out
}
