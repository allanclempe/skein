package summary

import (
	"path"
	"strings"

	"github.com/allanclempe/skein/internal/scanner"
)

// lastTexts is how many substantive assistant texts a digest keeps.
const lastTexts = 3

// Digest is the compact digest of a session a summary is built from,
// extracted from what the harness's parser read (scanner.Digest, filled
// by claude.ParseSession and codex.ParseSession in the same pass as
// usage). Nothing in it is redacted yet.
type Digest struct {
	// Title is the session's title, else its first prompt, cleaned.
	Title string
	// Last are the latest substantive assistant texts, cleaned, newest
	// first, at most 3.
	Last []string
	// LastTrivial is true when the session's very last assistant text is
	// trivial ("Done.", a short question) or there is none.
	LastTrivial bool
	// Files are the base names of the files the session edited, distinct,
	// in the order first edited.
	Files []string
}

// Extract builds the digest of d; a nil d gives an empty digest.
func Extract(d *scanner.Digest) Digest {
	var out Digest
	if d == nil {
		return out
	}
	out.Title = clean(d.Title)
	if out.Title == "" {
		out.Title = clean(d.FirstPrompt)
	}
	out.LastTrivial = true
	for i := len(d.Texts) - 1; i >= 0 && len(out.Last) < lastTexts; i-- {
		text := clean(d.Texts[i])
		if i == len(d.Texts)-1 {
			out.LastTrivial = trivial(text)
		}
		if !trivial(text) {
			out.Last = append(out.Last, text)
		}
	}
	seen := map[string]bool{}
	for _, f := range d.Files {
		base := path.Base(strings.ReplaceAll(strings.TrimRight(f, `/\`), `\`, "/"))
		if base == "" || base == "." || base == "/" || seen[base] {
			continue
		}
		seen[base] = true
		out.Files = append(out.Files, base)
	}
	return out
}
