package task

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/allanclempe/skein/internal/config"
)

const (
	maxThreadTitleRunes   = 80
	maxPromptSnippetRunes = 140
)

// ThreadTitle computes a short, scannable single-line title for a thread at
// read time (ADR 0033):
//  1. its harness title when this device read one (localTitle);
//  2. else the first sentence or clause of its handoff summary (without a
//     trailing " · files: ..." suffix);
//  3. else its first redacted typed prompt;
//  4. else its branch name when not ignored;
//  5. else "Work in <dir>" from cwd;
//  6. else "".
func ThreadTitle(localTitle, summaryText, firstPrompt, branch, cwd string, ignoredBranches []string) string {
	if s := oneLine(localTitle); s != "" {
		return clipTitle(s, maxThreadTitleRunes)
	}
	if s := summaryHeadline(summaryText); s != "" {
		return clipTitle(s, maxThreadTitleRunes)
	}
	if s := oneLine(firstPrompt); s != "" {
		return clipTitle(s, maxThreadTitleRunes)
	}
	if branch != "" && !config.BranchIgnored(branch, ignoredBranches) {
		return clipTitle(branch, maxThreadTitleRunes)
	}
	if dir := baseDir(cwd); dir != "" {
		return clipTitle("Work in "+dir, maxThreadTitleRunes)
	}
	return ""
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// summaryHeadline extracts the leading sentence or clause from a handoff
// summary, stripping any trailing " · files: ..." suffix when prose precedes it.
func summaryHeadline(summaryText string) string {
	s := oneLine(summaryText)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, " · files:"); i > 0 {
		s = strings.TrimSpace(s[:i])
	}
	// Take the first sentence when there is a real sentence boundary after a
	// short lead-in, avoiding splits on dots inside filenames (foo.go).
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c == '.' || c == '!' || c == '?') && i >= 8 && (i+1 == len(s) || s[i+1] == ' ') {
			if c == '.' {
				return strings.TrimSpace(s[:i])
			}
			return strings.TrimSpace(s[:i+1])
		}
	}
	if i := strings.Index(s, " … "); i >= 8 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

func baseDir(cwd string) string {
	cwd = strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(cwd), `\`, "/"), "/")
	if cwd == "" {
		return ""
	}
	base := path.Base(cwd)
	if base == "" || base == "." || base == "/" {
		return ""
	}
	return base
}

func clipTitle(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)[:n-1]
	cut := string(r)
	if i := strings.LastIndexByte(cut, ' '); i > 0 && utf8.RuneCountInString(cut[:i]) >= n*2/3 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,;:·…-") + "…"
}

// queryTerms splits a free-text search query into lowercase terms matching
// index.matchExpr's tokenization, noting whether each term allows prefix match.
type queryTerm struct {
	text   string
	prefix bool
}

func parseQueryTerms(q string) []queryTerm {
	var out []queryTerm
	for _, word := range strings.Fields(q) {
		pref := strings.HasSuffix(word, "*")
		parts := strings.FieldsFunc(word, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
		})
		if len(parts) == 0 {
			continue
		}
		out = append(out, queryTerm{text: strings.ToLower(strings.Join(parts, " ")), prefix: pref})
	}
	return out
}

// bestMatchedPrompt returns a concise snippet of the prompt in prompts that
// best matches query, preferring the prompt with the most distinct matching
// terms (ties to the latest prompt). Returns "" when nothing matches.
func bestMatchedPrompt(prompts []string, query string) string {
	terms := parseQueryTerms(query)
	if len(terms) == 0 || len(prompts) == 0 {
		return ""
	}
	bestIdx := -1
	bestHits := 0
	bestRunePos := -1
	for i, p := range prompts {
		clean := oneLine(p)
		norm, runeMap := normalizeForMatch(clean)
		hits := 0
		firstPos := -1
		for _, t := range terms {
			pos := matchTermPos(norm, t)
			if pos >= 0 {
				hits++
				if firstPos < 0 || pos < firstPos {
					firstPos = pos
				}
			}
		}
		if hits > 0 && (hits > bestHits || (hits == bestHits && i > bestIdx)) {
			bestIdx, bestHits = i, hits
			if firstPos >= 0 && firstPos < len(runeMap) {
				bestRunePos = runeMap[firstPos]
			} else {
				bestRunePos = 0
			}
		}
	}
	if bestIdx < 0 {
		return ""
	}
	return snippetAround(prompts[bestIdx], bestRunePos, maxPromptSnippetRunes)
}

// normalizeForMatch lowercases s, replacing runs of non-letter/digit/mark
// runes with a single space, and returns runeMap mapping each byte offset in
// the normalized string back to its rune index in s.
func normalizeForMatch(s string) (string, []int) {
	var b strings.Builder
	b.Grow(len(s))
	runeMap := make([]int, 0, len(s))
	space := true // suppress leading space
	runeIdx := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			lr := unicode.ToLower(r)
			n := utf8.RuneLen(lr)
			b.WriteRune(lr)
			for range n {
				runeMap = append(runeMap, runeIdx)
			}
			space = false
		} else if !space {
			b.WriteByte(' ')
			runeMap = append(runeMap, runeIdx)
			space = true
		}
		runeIdx++
	}
	norm := b.String()
	if strings.HasSuffix(norm, " ") {
		norm = norm[:len(norm)-1]
		runeMap = runeMap[:len(runeMap)-1]
	}
	return norm, runeMap
}

func matchTermPos(norm string, t queryTerm) int {
	if norm == "" || t.text == "" {
		return -1
	}
	start := 0
	for {
		i := strings.Index(norm[start:], t.text)
		if i < 0 {
			return -1
		}
		pos := start + i
		atStart := pos == 0 || norm[pos-1] == ' '
		end := pos + len(t.text)
		atEnd := end == len(norm) || norm[end] == ' '
		if atStart && (t.prefix || atEnd) {
			return pos
		}
		start = pos + 1
	}
}

func snippetAround(s string, runePos, maxRunes int) string {
	s = oneLine(s)
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if runePos <= maxRunes/2 {
		return clipTitle(s, maxRunes)
	}
	start := runePos - maxRunes/3
	if start+maxRunes > len(runes) {
		start = len(runes) - maxRunes
	}
	if start < 0 {
		start = 0
	}
	// Advance to a word boundary when near, without crossing runePos.
	if start > 0 {
		for k := start; k < runePos && k < start+16; k++ {
			if runes[k] == ' ' {
				start = k + 1
				break
			}
		}
	}
	end := start + maxRunes - 2
	if end > len(runes) {
		end = len(runes)
	}
	chunk := strings.TrimSpace(string(runes[start:end]))
	if start > 0 {
		chunk = "…" + chunk
	}
	if end < len(runes) {
		chunk = strings.TrimRight(chunk, " ,;:·-") + "…"
	}
	return chunk
}
