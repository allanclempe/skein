package resolve

import (
	"regexp"
	"slices"
	"strings"
)

// Ticket is a ticket key found in a branch name.
type Ticket struct {
	// Provider is the tracker its prefix is configured for.
	Provider string `json:"provider"`
	// Key is the key in upper case (BLA-733).
	Key string `json:"key"`
	// Slug is the part of the branch after the key, humanized ("export
	// csv" in feat/bla-733-export-csv); empty when nothing follows it.
	Slug string `json:"slug,omitempty"`
}

// Title is the title of a task created for the ticket: the key and the
// slug ("BLA-733: export csv"), or the bare key without a slug.
func (t Ticket) Title() string {
	if t.Slug == "" {
		return t.Key
	}
	return t.Key + ": " + t.Slug
}

// Matcher finds ticket keys with a configured prefix in branch names.
type Matcher struct {
	re        *regexp.Regexp // nil when no prefix is configured
	providers map[string]string
}

// NewMatcher returns a matcher for prefixes, which maps each ticket key
// prefix (any case) to its tracker. With no prefix it matches nothing:
// keys are recognised only by configured prefixes, so a word like "macos-15"
// is never taken for a key.
func NewMatcher(prefixes map[string]string) *Matcher {
	m := &Matcher{providers: map[string]string{}}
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
	slices.SortFunc(alts, func(a, b string) int { return len(b) - len(a) })
	// A key stands between separators: the start or one of / _ - and
	// whitespace before it, the end or one of those and '.' after it.
	m.re = regexp.MustCompile(`(?i)(?:^|[/_\-\s])(` + strings.Join(alts, "|") + `)-([0-9]+)(?:$|[/_\-\s.])`)
	return m
}

var slugSeparators = regexp.MustCompile(`[/_\-\s.]+`)

// Find returns the first ticket key in branch whose prefix is configured.
func (m *Matcher) Find(branch string) (Ticket, bool) {
	if m.re == nil {
		return Ticket{}, false
	}
	loc := m.re.FindStringSubmatchIndex(branch)
	if loc == nil {
		return Ticket{}, false
	}
	prefix := strings.ToUpper(branch[loc[2]:loc[3]])
	return Ticket{
		Provider: m.providers[prefix],
		Key:      prefix + "-" + branch[loc[4]:loc[5]],
		Slug:     strings.TrimSpace(slugSeparators.ReplaceAllString(branch[loc[5]:], " ")),
	}, true
}
