package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/scanner"
)

const day = "testdata/sessions/2026/11/20"

// totals is a model's usage summed over a session's points.
type totals struct {
	Input, Output, CacheRead, CacheWrite, RuntimeMs int64
}

func sum(rep scanner.SessionReport) map[string]totals {
	out := map[string]totals{}
	for _, p := range rep.Usage {
		s := out[p.Model]
		s.Input += p.Input
		s.Output += p.Output
		s.CacheRead += p.CacheRead
		s.CacheWrite += p.CacheWrite
		s.RuntimeMs += p.RuntimeMs
		out[p.Model] = s
		if p.CostUSD != nil || p.CacheWrite1h != 0 {
			panic("codex reports no cost and no 1h cache writes")
		}
	}
	return out
}

func checkTotals(t *testing.T, got, want map[string]totals) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("models = %+v, want %+v", got, want)
	}
	for m, w := range want {
		if got[m] != w {
			t.Errorf("%s = %+v, want %+v", m, got[m], w)
		}
	}
}

func parseFixture(t *testing.T, path string) scanner.SessionReport {
	t.Helper()
	rep, err := ParseSession(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestDualFormatRollout(t *testing.T) {
	path := filepath.Join(day, "rollout-2026-11-20T10-00-00-dual.jsonl")
	rep := parseFixture(t, path)
	abs, _ := filepath.Abs(path)
	if rep.Harness != "codex" || rep.Session != "dual" || rep.Cwd != "/work/app" || rep.Path != abs ||
		rep.Branch != "ske-6-codex" || rep.Repo != "github.com/acme/app" || rep.Worktree != "" ||
		!rep.StartedAt.Equal(at("2026-11-20T10:00:00Z")) {
		t.Errorf("report = %+v", rep)
	}
	// Each response counts once, from its token_usage_record: the
	// token_count ticks logging the same responses, a repeated record and
	// a null tick count nothing. input excludes cached input (clamped at
	// zero). /model splits usage and runtime: task_complete's duration_ms,
	// else the turn's span.
	checkTotals(t, sum(rep), map[string]totals{
		"gpt-5": {Input: 50, CacheRead: 100, Output: 15, RuntimeMs: 4000},
		"o3":    {Input: 30, CacheRead: 9, CacheWrite: 5, Output: 21, RuntimeMs: 3000},
	})
}

func TestLegacyTokenCountRollout(t *testing.T) {
	rep := parseFixture(t, filepath.Join(day, "rollout-2026-11-20T11-00-00-legacy.jsonl"))
	if rep.Session != "legacy" || rep.Branch != "" || rep.Repo != "" {
		t.Errorf("report = %+v", rep)
	}
	// Deltas of total_token_usage; a repeated total and info: null add
	// nothing, and after a reset the tick's last_token_usage counts.
	checkTotals(t, sum(rep), map[string]totals{
		"gpt-4.1": {Input: 22, CacheRead: 10, Output: 6, RuntimeMs: 2500},
	})
}

func TestSubagentsRollIntoParent(t *testing.T) {
	path := filepath.Join(day, "rollout-2026-11-20T23-00-00-parent.jsonl")
	rep := parseFixture(t, path)
	abs, _ := filepath.Abs(path)
	// The parent's facts, not the subagent's worktree or branch.
	if rep.Session != "parent" || rep.Cwd != "/work/app" || rep.Branch != "main" || rep.Path != abs ||
		rep.Repo != "github.com/acme/app" || !rep.StartedAt.Equal(at("2026-11-20T23:00:00Z")) {
		t.Errorf("report = %+v", rep)
	}
	// A child spawned the next day and its own child roll in by model,
	// adding no runtime; a record of another thread copied in is dropped.
	checkTotals(t, sum(rep), map[string]totals{
		"gpt-5":      {Input: 15, CacheRead: 10, Output: 5, RuntimeMs: 60000},
		"gpt-5-mini": {Input: 10, CacheRead: 2, Output: 3},
	})
}

func TestGhostRollout(t *testing.T) {
	_, err := ParseSession(context.Background(), filepath.Join(day, "rollout-2026-11-20T12-00-00-ghost.jsonl"))
	if !errors.Is(err, ErrNoSession) {
		t.Errorf("ghost = %v", err)
	}
}

func write(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	metaS  = `{"timestamp":"2026-11-24T10:00:00Z","type":"session_meta","payload":{"id":"s","timestamp":"2026-11-24T10:00:00Z","cwd":"/w"}}`
	usageS = `{"timestamp":"2026-11-24T10:00:01Z","type":"token_usage_record","payload":{"thread_id":"s","response_id":"r1","usage":{"input_tokens":4,"cached_input_tokens":1,"output_tokens":2}}}`
)

func TestUsageBeforeModel(t *testing.T) {
	dir := t.TempDir()
	// Usage logged before the first turn_context goes to the first model.
	write(t, filepath.Join(dir, "a", "rollout-s.jsonl"), metaS, usageS,
		`{"timestamp":"2026-11-24T10:00:02Z","type":"turn_context","payload":{"model":"gpt-5"}}`)
	// With no model at all, to "unknown".
	write(t, filepath.Join(dir, "b", "rollout-s.jsonl"), metaS, usageS)
	for sub, model := range map[string]string{"a": "gpt-5", "b": unknownModel} {
		rep, err := ParseSession(context.Background(), filepath.Join(dir, sub, "rollout-s.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		checkTotals(t, sum(rep), map[string]totals{model: {Input: 3, CacheRead: 1, Output: 2}})
	}
}

func TestLongLines(t *testing.T) {
	dir := t.TempDir()
	big := `{"timestamp":"2026-11-24T10:00:01Z","type":"response_item","payload":{"type":"message","content":[{"type":"output_text","text":"` +
		strings.Repeat("x", 3<<20) + `"}]}}`
	write(t, filepath.Join(dir, "rollout-s.jsonl"), metaS, big, usageS)
	rep, err := ParseSession(context.Background(), filepath.Join(dir, "rollout-s.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	checkTotals(t, sum(rep), map[string]totals{unknownModel: {Input: 3, CacheRead: 1, Output: 2}})
}

func TestGroupKeys(t *testing.T) {
	got := groupKeys(map[string]meta{
		"root":   {ID: "r", Session: "sess"},
		"child":  {ID: "c", Session: "c", Parent: "r"},
		"grand":  {ID: "g", Parent: "c"},
		"orphan": {ID: "o", Parent: "gone"},
		"loop1":  {ID: "l1", Parent: "l2"},
		"loop2":  {ID: "l2", Parent: "l1"},
	})
	for path, want := range map[string]string{"root": "sess", "child": "sess", "grand": "sess", "orphan": "gone"} {
		if got[path] != want {
			t.Errorf("key(%s) = %q, want %q", path, got[path], want)
		}
	}
	if got["loop1"] == "" || got["loop2"] == "" {
		t.Errorf("loop keys = %q, %q", got["loop1"], got["loop2"])
	}
}

func TestDefaultRoots(t *testing.T) {
	t.Setenv("CODEX_HOME", "/cx")
	if got := (Source{}).DefaultRoots(); len(got) != 2 || got[0] != filepath.Join("/cx", "sessions") ||
		got[1] != filepath.Join("/cx", "archived_sessions") {
		t.Errorf("roots = %v", got)
	}
	t.Setenv("CODEX_HOME", "")
	home, _ := os.UserHomeDir()
	if got := (Source{}).DefaultRoots(); len(got) != 2 || got[0] != filepath.Join(home, ".codex", "sessions") {
		t.Errorf("roots = %v", got)
	}
}

func TestRegistered(t *testing.T) {
	if got, err := scanner.Sources.Select([]string{"codex"}); err != nil || len(got) != 1 {
		t.Errorf("codex source = %v, %v", got, err)
	}
}

func TestSessionFiles(t *testing.T) {
	paths, err := SessionFiles(context.Background(), filepath.Join(day, "rollout-2026-11-20T23-00-00-parent.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			t.Errorf("%s is not absolute", p)
		}
		names = append(names, filepath.Base(p))
	}
	if got := strings.Join(names, " "); got != "rollout-2026-11-20T23-00-00-parent.jsonl rollout-2026-11-21T00-00-10-child.jsonl rollout-2026-11-21T00-00-20-grandchild.jsonl" {
		t.Errorf("files = %s", got)
	}
	bare := filepath.Join(t.TempDir(), "rollout-x.jsonl")
	if err := os.WriteFile(bare, []byte(`{"type":"event_msg","payload":{}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SessionFiles(context.Background(), bare); !errors.Is(err, ErrNoSession) {
		t.Errorf("without session_meta = %v", err)
	}
}

func TestFindRollout(t *testing.T) {
	roots := []string{"testdata/sessions", "testdata/archived_sessions"}
	for session, want := range map[string]string{
		"parent": "testdata/sessions/2026/11/20/rollout-2026-11-20T23-00-00-parent.jsonl",
		"child":  "testdata/sessions/2026/11/21/rollout-2026-11-21T00-00-10-child.jsonl",
		"arch":   "testdata/archived_sessions/rollout-2026-11-19T08-00-00-arch.jsonl",
	} {
		if got, err := FindRollout(session, roots); err != nil || got != want {
			t.Errorf("FindRollout(%s) = %s, %v", session, got, err)
		}
	}
	for _, session := range []string{"nope", "", "*", "../parent", "par[e]nt"} {
		if got, err := FindRollout(session, roots); !errors.Is(err, ErrNoRollout) {
			t.Errorf("FindRollout(%q) = %s, %v", session, got, err)
		}
	}
	t.Setenv("CODEX_HOME", "testdata")
	if got, err := FindRollout("arch", nil); err != nil || got != filepath.Join("testdata", "archived_sessions", "rollout-2026-11-19T08-00-00-arch.jsonl") {
		t.Errorf("FindRollout with default roots = %s, %v", got, err)
	}
}

func TestDigest(t *testing.T) {
	dir := t.TempDir()
	item := func(at, payload string) string {
		return `{"timestamp":"2026-11-24T10:00:` + at + `Z","type":"response_item","payload":` + payload + `}`
	}
	write(t, filepath.Join(dir, "rollout-s.jsonl"), metaS,
		item("01", `{"type":"message","role":"developer","content":[{"type":"input_text","text":"system rules"}]}`),
		item("02", `{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>\n<cwd>/w</cwd>"}]}`),
		item("03", `{"type":"message","role":"user","content":[{"type":"input_text","text":"Export invoices as CSV"}]}`),
		item("04", `{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Looking at the exporter."}]}`),
		item("05", `{"type":"custom_tool_call","name":"apply_patch","call_id":"c1","input":"*** Begin Patch\n*** Update File: internal/export.go\n@@\n*** Add File: internal/export_test.go\n*** End Patch"}`),
		item("06", `{"type":"function_call","name":"apply_patch","call_id":"c2","arguments":"{\"input\":\"*** Begin Patch\\n*** Delete File: old.go\\n*** End Patch\"}"}`),
		`{"timestamp":"2026-11-24T10:00:07Z","type":"event_msg","payload":{"type":"patch_apply_end","changes":{"/w/README.md":{"update":{}},"/w/internal/export.go":{"update":{}}}}}`,
		item("08", `{"type":"message","role":"user","content":[{"type":"input_text","text":"also the timezone"}]}`),
		item("09", `{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"CSV export done; timezone left."}]}`),
		usageS)
	rep, err := ParseSession(context.Background(), filepath.Join(dir, "rollout-s.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	d := rep.Digest
	if d == nil || d.FirstPrompt != "Export invoices as CSV" || d.Title != "" {
		t.Fatalf("digest = %+v", d)
	}
	if strings.Join(d.Texts, "|") != "Looking at the exporter.|CSV export done; timezone left." {
		t.Errorf("texts = %q", d.Texts)
	}
	if strings.Join(d.Files, ",") != "internal/export.go,internal/export_test.go,old.go,/w/README.md,/w/internal/export.go" {
		t.Errorf("files = %q", d.Files)
	}
	// Typed prompts count as turns; commands, context and tool results do not.
	if d.Turns != 2 {
		t.Errorf("turns = %d, want 2", d.Turns)
	}
	// Usage parsing is unchanged.
	checkTotals(t, sum(rep), map[string]totals{unknownModel: {Input: 3, CacheRead: 1, Output: 2}})
}
