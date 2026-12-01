package summary

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/scanner"
)

func TestClean(t *testing.T) {
	in := "## Done\n\nI fixed the **timezone** bug in `invoice.go`:\n\n```go\nfunc x() {}\n```\n" +
		"- added a test\n- updated [the docs](https://example.com/docs)\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n" +
		"🤖 Generated with [Claude Code](https://claude.com/claude-code)\nCo-Authored-By: Someone <a@b.c>"
	want := "Done I fixed the timezone bug in invoice.go: added a test; updated the docs"
	if got := clean(in); got != want {
		t.Errorf("clean =\n %q\nwant\n %q", got, want)
	}
	if got := clean("before\n```sh\nunterminated fence"); got != "before" {
		t.Errorf("unterminated fence = %q", got)
	}
}

func TestTrivial(t *testing.T) {
	for _, s := range []string{"", "Done.", "ok", "All done!", "Thank you.", "Fixed it now.", "What would you like to work on?"} {
		if !trivial(s) {
			t.Errorf("%q is not trivial", s)
		}
	}
	for _, s := range []string{"Pagination is done; the timezone bug is left for tomorrow.",
		"Should I also migrate the remaining twelve handlers to the new router before we open the pull request?"} {
		if trivial(s) {
			t.Errorf("%q is trivial", s)
		}
	}
}

func TestExtract(t *testing.T) {
	d := Extract(&scanner.Digest{
		FirstPrompt: "Fix the **export**",
		Texts:       []string{"Looked at the exporter and found the bug.", "ok", "Pagination done, timezone bug left for later.", "Done."},
		Files:       []string{"/w/app/internal/export.go", "/w/app/internal/export.go", "docs/x.md", `C:\w\app\y.go`, "/w/app/dir/"},
	})
	if d.Title != "Fix the export" || !d.LastTrivial {
		t.Errorf("digest = %+v", d)
	}
	if len(d.Last) != 2 || d.Last[0] != "Pagination done, timezone bug left for later." {
		t.Errorf("last = %q", d.Last)
	}
	if strings.Join(d.Files, ",") != "export.go,x.md,y.go,dir" {
		t.Errorf("files = %q", d.Files)
	}
	if d := Extract(&scanner.Digest{Title: "Export CSV", FirstPrompt: "secret prompt"}); d.Title != "Export CSV" || !d.LastTrivial {
		t.Errorf("title = %+v", d)
	}
	if d := Extract(nil); d.Title != "" || d.Last != nil {
		t.Errorf("nil = %+v", d)
	}
}

func TestText(t *testing.T) {
	// The last text is substantive: the latest texts, newest first, then
	// the files.
	got := Text(&scanner.Digest{
		FirstPrompt: "export invoices",
		Texts:       []string{"Wrote the CSV exporter for invoices.", "Pagination done, timezone bug left for later."},
		Files:       []string{"/w/export.go", "/w/export_test.go"},
	}, 320)
	want := "Pagination done, timezone bug left for later. … Wrote the CSV exporter for invoices. · files: export.go, export_test.go"
	if got != want {
		t.Errorf("Text =\n %q\nwant\n %q", got, want)
	}

	// The last text is trivial: the title or prompt, then the files.
	got = Text(&scanner.Digest{FirstPrompt: "Export invoices as CSV", Texts: []string{"Looked into the exporter in depth.", "Done."},
		Files: []string{"a.go", "b.go"}}, 320)
	if got != "Export invoices as CSV · files: a.go, b.go" {
		t.Errorf("fallback = %q", got)
	}
	if got := Text(&scanner.Digest{Files: []string{"a.go"}}, 320); got != "files: a.go" {
		t.Errorf("files only = %q", got)
	}
	if got := Text(&scanner.Digest{Texts: []string{"ok"}}, 320); got != "" {
		t.Errorf("nothing to say = %q", got)
	}
}

func TestTextIsCapped(t *testing.T) {
	long := strings.Repeat("The exporter now streams rows in batches of five hundred. ", 20)
	files := make([]string, 40)
	for i := range files {
		files[i] = "file" + string(rune('a'+i%26)) + ".go"
	}
	for _, max := range []int{40, 100, 320} {
		for _, d := range []*scanner.Digest{
			{Texts: []string{long}},
			{FirstPrompt: long, Files: files},
			{Texts: []string{"Short note about the exporter.", long, "Final words on the exporter change."}, Files: files},
		} {
			got := Text(d, max)
			if n := utf8.RuneCountInString(got); n == 0 || n > max {
				t.Errorf("max %d: %d characters: %q", max, n, got)
			}
		}
	}
	got := Text(&scanner.Digest{FirstPrompt: "Export invoices", Files: files}, 100)
	if !strings.HasPrefix(got, "Export invoices · files: filea.go, fileb.go") || !strings.Contains(got, "(+") {
		t.Errorf("files cut = %q", got)
	}
}

func TestTextIsRedacted(t *testing.T) {
	// Fake secrets only.
	d := &scanner.Digest{
		FirstPrompt: "deploy with ANTHROPIC_API_KEY=sk-ant-FAKEabcdefghijklmnop please",
		Texts:       []string{"Pushed using ghp_FAKEabcdefghijklmnopqrstuvwxyz0123 then done.", "ok"},
	}
	got := Text(d, 320)
	if strings.Contains(got, "FAKE") || !strings.Contains(got, "[REDACTED]") {
		t.Errorf("Text = %q", got)
	}
	// A secret the cap would cut in half is redacted before the cut.
	d = &scanner.Digest{Texts: []string{"The deployment uses the key sk-ant-FAKEabcdefghijklmnopqrstuvwxyz0123456789 for the release job."}}
	for max := 40; max < 100; max++ {
		if got := Text(d, max); strings.Contains(got, "FAKE") || strings.Contains(got, "sk-ant") {
			t.Errorf("max %d leaks: %q", max, got)
		}
	}
}

func stamp(t *testing.T, at time.Time) string {
	t.Helper()
	return hlc.Timestamp{WallMs: at.UnixMilli(), Device: "laptop-7f3a"}.String()
}

func TestPolicy(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	p := Policy{Now: func() time.Time { return now }}
	rep := scanner.SessionReport{
		Harness: event.HarnessClaude, Session: "s1", ModTime: now.Add(-10 * time.Minute),
		Digest: &scanner.Digest{Texts: []string{"Pagination done, timezone bug left for later."}},
	}
	text := "Pagination done, timezone bug left for later."
	written := func(d scanner.SummaryDecision) string {
		if d.Write == nil {
			return ""
		}
		w := d.Write
		if w.Harness != "claude" || w.Session != "s1" || w.Source != SourceHeuristic {
			t.Errorf("written = %+v", w)
		}
		return w.Text
	}

	for _, tr := range []Trigger{Stop, End, Scan} {
		if d := p.Func(tr)(rep, nil); written(d) != text || d.Defer {
			t.Errorf("trigger %d, no summary yet = %+v", tr, d)
		}
		// The same text again writes nothing.
		same := &index.Summary{Text: text, Source: SourceHeuristic, HLC: stamp(t, now.Add(-time.Hour))}
		if d := p.Func(tr)(rep, same); d.Write != nil || d.Defer {
			t.Errorf("trigger %d, same text = %+v", tr, d)
		}
		// An LLM's summary is never overwritten, nor one of unknown source.
		for _, src := range []string{"llm", ""} {
			other := &index.Summary{Text: "an LLM wrote this", Source: src, HLC: stamp(t, now.Add(-time.Hour))}
			if d := p.Func(tr)(rep, other); d.Write != nil || d.Defer {
				t.Errorf("trigger %d over %q = %+v", tr, src, d)
			}
		}
	}

	// Stop is debounced: a summary written less than a minute ago defers
	// a new one; SessionEnd writes it anyway.
	recent := &index.Summary{Text: "older", Source: SourceHeuristic, HLC: stamp(t, now.Add(-30*time.Second))}
	if d := p.Func(Stop)(rep, recent); d.Write != nil || !d.Defer {
		t.Errorf("debounced stop = %+v", d)
	}
	if d := p.Func(End)(rep, recent); written(d) != text {
		t.Errorf("end after a recent summary = %+v", d)
	}
	old := &index.Summary{Text: "older", Source: SourceHeuristic, HLC: stamp(t, now.Add(-time.Minute))}
	if d := p.Func(Stop)(rep, old); written(d) != text {
		t.Errorf("stop a minute later = %+v", d)
	}

	// A scan defers sessions active within idle_minutes.
	active := rep
	active.ModTime = now.Add(-4 * time.Minute)
	if d := p.Func(Scan)(active, nil); d.Write != nil || !d.Defer {
		t.Errorf("active session = %+v", d)
	}
	p.Config.IdleMinutes = 3
	if d := p.Func(Scan)(active, nil); written(d) != text {
		t.Errorf("idle_minutes = 3 = %+v", d)
	}

	// No digest, nothing to say, or summaries off: nothing.
	if d := p.Func(End)(scanner.SessionReport{Harness: "claude", Session: "s1"}, nil); d.Write != nil || d.Defer {
		t.Errorf("no digest = %+v", d)
	}
	if f := (Policy{Config: config.Summary{Mode: config.SummaryOff}}).Func(End); f != nil {
		t.Error("mode off gives a func")
	}
	p.Config.MaxChars = 40
	if d := p.Func(End)(rep, nil); d.Write == nil || utf8.RuneCountInString(d.Write.Text) > 40 {
		t.Errorf("max_chars 40 = %+v", d.Write)
	}
}
