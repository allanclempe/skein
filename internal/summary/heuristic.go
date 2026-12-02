package summary

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	// fence is a fenced code block, or its start when it is not closed.
	fence = regexp.MustCompile("(?s)```.*?(?:```|\\z)|(?s)~~~.*?(?:~~~|\\z)")
	// link is a Markdown link or image; its text is kept.
	link = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	// listItem is the marker of a list item.
	listItem = regexp.MustCompile(`^(?:[-*+]|\d+[.)])\s+`)
	// tableRule is a Markdown table's separator row.
	tableRule = regexp.MustCompile(`^\|?[\s:|-]+\|?$`)
)

// boilerplate starts lines that say nothing about the work.
var boilerplate = []string{
	"🤖 Generated with", "Generated with [Claude Code]", "Generated with Claude Code", "Co-Authored-By:",
}

// clean turns Markdown text into one line of prose: code blocks, tables
// and boilerplate lines are dropped, headings, list markers, emphasis and
// link targets stripped, list items separated by ";".
func clean(text string) string {
	text = fence.ReplaceAllString(text, " ")
	text = link.ReplaceAllString(text, "$1")
	var parts []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "|") || tableRule.MatchString(line) || isBoilerplate(line) {
			continue
		}
		line = strings.TrimSpace(strings.TrimLeft(line, "#>"))
		item := listItem.MatchString(line)
		line = listItem.ReplaceAllString(line, "")
		line = strings.NewReplacer("**", "", "__", "", "`", "").Replace(line)
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		if n := len(parts); item && n > 0 && !strings.ContainsAny(parts[n-1][len(parts[n-1])-1:], ".!?:;,") {
			parts[n-1] += ";"
		}
		parts = append(parts, line)
	}
	return strings.Join(strings.Fields(strings.Join(parts, " ")), " ")
}

func isBoilerplate(line string) bool {
	for _, b := range boilerplate {
		if strings.HasPrefix(line, b) {
			return true
		}
	}
	return false
}

// acks are replies that carry no handoff.
var acks = map[string]bool{
	"ok": true, "okay": true, "done": true, "all done": true, "thanks": true, "thank you": true, "sure": true,
	"yes": true, "no": true, "got it": true, "hello": true, "hi": true, "noted": true, "on it": true,
}

// minWords is the fewest words of a substantive text.
const minWords = 4

// trivial reports whether cleaned text says nothing worth handing off: it
// is empty, an acknowledgement, under 4 words, or a short question.
func trivial(text string) bool {
	words := strings.Fields(text)
	if len(words) < minWords {
		return true
	}
	if acks[strings.ToLower(strings.Trim(text, " .!"))] {
		return true
	}
	return strings.HasSuffix(text, "?") && len(words) < 12
}

// heuristic composes a summary of at most max characters from d: the
// latest substantive assistant texts, newest first, while they fit; or,
// when the last text is trivial, the title or first prompt. The files the
// session edited follow when there is room.
func heuristic(d Digest, max int) string {
	files := filesPart(d.Files, max/2)
	var body string
	if !d.LastTrivial && len(d.Last) > 0 {
		body = d.Last[0]
		for _, t := range d.Last[1:] {
			next := body + " … " + t
			if runes(next) > max {
				break
			}
			body = next
		}
	} else if d.Title != "" {
		room := max
		if files != "" {
			room = max - runes(files) - runes(sep)
		}
		body = clip(d.Title, room)
	}
	switch {
	case body == "":
		return clip(files, max)
	case files != "" && runes(body)+runes(sep)+runes(files) <= max:
		return body + sep + files
	}
	return clip(body, max)
}

const sep = " · "

// filesPart lists files as "files: a.go, b.go (+3)" in at most max
// characters; "" when there are none or none fits.
func filesPart(files []string, max int) string {
	if len(files) == 0 {
		return ""
	}
	out := "files:"
	for i, f := range files {
		next := out
		if i > 0 {
			next += ","
		}
		next += " " + f
		more := ""
		if rest := len(files) - i - 1; rest > 0 {
			more = " (+" + strconv.Itoa(rest) + ")"
		}
		if runes(next+more) > max {
			if i == 0 {
				return ""
			}
			return out + " (+" + strconv.Itoa(len(files)-i) + ")"
		}
		out = next
	}
	return out
}

func runes(s string) int { return utf8.RuneCountInString(s) }

// clip shortens text to at most n characters, ending in "…" when cut,
// at a word boundary when one is near.
func clip(text string, n int) string {
	if n <= 0 {
		return ""
	}
	if runes(text) <= n {
		return text
	}
	r := []rune(text)[:n-1]
	cut := string(r)
	if i := strings.LastIndexByte(cut, ' '); i > 0 && runes(cut[:i]) >= n*3/4 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,;:·…") + "…"
}
