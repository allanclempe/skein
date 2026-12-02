package claude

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

const fixtures = "testdata/projects/-work-app"

// totals is a model's usage summed over a session's points.
type totals struct {
	Calls, Input, Output, CacheRead, CacheWrite, CacheWrite1h, RuntimeMs int64
	Cost                                                                 float64
	HasCost                                                              bool
}

func sum(t *testing.T, rep scanner.SessionReport) map[string]totals {
	t.Helper()
	out := map[string]totals{}
	for _, p := range rep.Usage {
		s := out[p.Model]
		s.Calls++
		s.Input += p.Input
		s.Output += p.Output
		s.CacheRead += p.CacheRead
		s.CacheWrite += p.CacheWrite
		s.CacheWrite1h += p.CacheWrite1h
		s.RuntimeMs += p.RuntimeMs
		if p.CostUSD != nil {
			if s.HasCost {
				t.Errorf("%s: cost on two points", p.Model)
			}
			s.Cost, s.HasCost = *p.CostUSD, true
		}
		out[p.Model] = s
	}
	return out
}

func parseFixture(t *testing.T, name string) scanner.SessionReport {
	t.Helper()
	rep, err := ParseSession(context.Background(), filepath.Join(fixtures, name+".jsonl"))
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

func checkTotals(t *testing.T, got, want map[string]totals) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("models = %v, want %v", got, want)
	}
	for m, w := range want {
		if got[m] != w {
			t.Errorf("%s = %+v, want %+v", m, got[m], w)
		}
	}
}

func TestMultiBlockCompactedSession(t *testing.T) {
	rep := parseFixture(t, "multi")
	abs, _ := filepath.Abs(filepath.Join(fixtures, "multi.jsonl"))
	if rep.Harness != "claude" || rep.Session != "multi" || rep.Cwd != "/work/app" || rep.Path != abs ||
		!rep.StartedAt.Equal(at("2026-11-20T10:00:00Z")) {
		t.Errorf("report = %+v", rep)
	}
	// The latest branch that is not a detached HEAD.
	if rep.Branch != "feature/x" {
		t.Errorf("branch = %q", rep.Branch)
	}
	// Blocks of one call count once, with the last block's usage; a call
	// copied after compaction counts once; <synthetic> and the truncated
	// last line count nothing. Runtime is turn_duration when the turn has
	// one, else prompt to last call.
	checkTotals(t, sum(t, rep), map[string]totals{
		"claude-opus-4-5":   {Calls: 3, Input: 18, Output: 84, CacheRead: 600, CacheWrite: 20, CacheWrite1h: 5, RuntimeMs: 11000},
		"claude-sonnet-4-5": {Calls: 1, Input: 7, Output: 9, CacheWrite: 40, RuntimeMs: 10000},
	})
}

func TestForkedSession(t *testing.T) {
	rep := parseFixture(t, "forked")
	// The prefix copied from "multi", its cost-state included, is not this
	// session's.
	if !rep.StartedAt.Equal(at("2026-11-21T09:00:00Z")) || rep.Branch != "main" {
		t.Errorf("report = %+v", rep)
	}
	checkTotals(t, sum(t, rep), map[string]totals{
		"claude-opus-4-5": {Calls: 1, Input: 1, Output: 4, CacheRead: 3, CacheWrite: 2, RuntimeMs: 5000},
	})
}

func TestSubagentsAndFreshCost(t *testing.T) {
	rep := parseFixture(t, "parent")
	// cwd and branch are the main transcript's, not the subagent's worktree.
	if rep.Cwd != "/work/app" || rep.Branch != "ske-1-fix" || !rep.StartedAt.Equal(at("2026-11-22T12:00:00Z")) {
		t.Errorf("report = %+v", rep)
	}
	// Subagents (current and legacy layouts) roll into the parent by model,
	// adding no runtime; the cost-state is newer than every call it covers.
	checkTotals(t, sum(t, rep), map[string]totals{
		"claude-opus-4-5":   {Calls: 2, Input: 10, Output: 20, CacheRead: 10, CacheWrite: 10, RuntimeMs: 30000, Cost: 1.25, HasCost: true},
		"claude-sonnet-4-5": {Calls: 2, Input: 3, Output: 5, CacheRead: 2, CacheWrite: 2, Cost: 0.5, HasCost: true},
		"claude-haiku-4-5":  {Calls: 1, Input: 20, Output: 7},
	})
	// The cost sits on the model's last call.
	for _, p := range rep.Usage {
		if p.CostUSD != nil && p.Model == "claude-opus-4-5" && !p.At.Equal(at("2026-11-22T12:00:30Z")) {
			t.Errorf("opus cost on the call at %s", p.At)
		}
	}
}

func TestStaleCost(t *testing.T) {
	rep := parseFixture(t, "stale")
	if rep.Branch != "" {
		t.Errorf("branch = %q, want none for a detached HEAD", rep.Branch)
	}
	// Opus was called after the snapshot: its cost is stale. Haiku's is not.
	checkTotals(t, sum(t, rep), map[string]totals{
		"claude-opus-4-5":  {Calls: 2, Input: 4, Output: 4, RuntimeMs: 2000},
		"claude-haiku-4-5": {Calls: 1, Input: 2, Output: 2, RuntimeMs: 2000, Cost: 0.1, HasCost: true},
	})
}

func TestGhostSession(t *testing.T) {
	_, err := ParseSession(context.Background(), filepath.Join(fixtures, "ghost.jsonl"))
	if !errors.Is(err, ErrNoSession) {
		t.Errorf("ghost = %v", err)
	}
}

func write(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	prompt = `{"type":"user","message":{"role":"user","content":"go"},"timestamp":"2026-11-24T10:00:00Z","cwd":"/w","sessionId":"s"}`
	opus1  = `{"type":"assistant","message":{"model":"opus","id":"m1","content":[],"usage":{"input_tokens":1,"output_tokens":1}},"timestamp":"2026-11-24T10:00:01Z","cwd":"/w","sessionId":"s"}`
)

func TestLongLinesAndTruncatedEnd(t *testing.T) {
	dir := t.TempDir()
	big := `{"type":"assistant","message":{"model":"opus","id":"m2","content":[{"type":"text","text":"` +
		strings.Repeat("x", 3<<20) + `"}],"usage":{"input_tokens":2,"output_tokens":5}},"timestamp":"2026-11-24T10:00:02Z","cwd":"/w","sessionId":"s"}`
	bigUser := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"` +
		strings.Repeat("y", 2<<20) + `"}]},"timestamp":"2026-11-24T10:00:03Z","cwd":"/w","sessionId":"s"}`
	// No newline after the truncated last record.
	write(t, filepath.Join(dir, "s.jsonl"), prompt, opus1, big, bigUser, `{"type":"assistant","message":{"model":"opus","id":"m3","usa`)
	rep, err := ParseSession(context.Background(), filepath.Join(dir, "s.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	checkTotals(t, sum(t, rep), map[string]totals{"opus": {Calls: 2, Input: 3, Output: 6, RuntimeMs: 2000}})
}

func TestCostNotKept(t *testing.T) {
	dir := t.TempDir()
	cost := func(unknown string) string {
		return `{"type":"cost-state","sessionId":"s","modelUsage":{"opus":{"costUSD":0.4}},"hasUnknownModelCost":` + unknown + `}`
	}
	cases := map[string][]string{
		// Some model's cost was unknown to the harness.
		"unknown": {prompt, opus1, cost("true")},
		// A subagent called the model after the snapshot.
		"subagent": {prompt, opus1, cost("false")},
	}
	for name, lines := range cases {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(dir, name)
			write(t, filepath.Join(root, "s.jsonl"), lines...)
			if name == "subagent" {
				write(t, filepath.Join(root, "s", "subagents", "agent-x.jsonl"),
					`{"type":"assistant","message":{"model":"opus","id":"m9","usage":{"input_tokens":1}},"timestamp":"2026-11-24T10:05:00Z","cwd":"/w","sessionId":"s"}`)
			}
			rep, err := ParseSession(context.Background(), filepath.Join(root, "s.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if got := sum(t, rep)["opus"]; got.HasCost {
				t.Errorf("cost kept: %+v", got)
			}
		})
	}
	// Without either, the same snapshot is kept.
	root := filepath.Join(dir, "fresh")
	write(t, filepath.Join(root, "s.jsonl"), prompt, opus1, cost("false"))
	rep, err := ParseSession(context.Background(), filepath.Join(root, "s.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if got := sum(t, rep)["opus"]; !got.HasCost || got.Cost != 0.4 {
		t.Errorf("fresh cost = %+v", got)
	}
}

func TestSessionKey(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "agent-old.jsonl"), `{"type":"summary"}`, `{"type":"user","sessionId":"abc"}`)
	write(t, filepath.Join(dir, "agent-none.jsonl"), `{"type":"summary"}`)
	for path, want := range map[string]string{
		filepath.Join(dir, "abc.jsonl"):                             filepath.Join(dir, "abc"),
		filepath.Join(dir, "abc", "subagents", "agent-1.jsonl"):     filepath.Join(dir, "abc"),
		filepath.Join(dir, "abc", "subagents", "agent-1.meta.json"): "",
		filepath.Join(dir, "agent-old.jsonl"):                       filepath.Join(dir, "abc"),
		filepath.Join(dir, "agent-none.jsonl"):                      "",
	} {
		if got, err := sessionKey(path); err != nil || got != want {
			t.Errorf("sessionKey(%s) = %q, %v; want %q", path, got, err, want)
		}
	}
}

func TestDefaultRoots(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "/cfg")
	if got := (Source{}).DefaultRoots(); len(got) != 1 || got[0] != filepath.Join("/cfg", "projects") {
		t.Errorf("roots = %v", got)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home, _ := os.UserHomeDir()
	if got := (Source{}).DefaultRoots(); len(got) != 1 || got[0] != filepath.Join(home, ".claude", "projects") {
		t.Errorf("roots = %v", got)
	}
}

func TestRegistered(t *testing.T) {
	if got, err := scanner.Sources.Select([]string{"claude"}); err != nil || len(got) != 1 {
		t.Errorf("claude source = %v, %v", got, err)
	}
}

func TestDigest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "d1.jsonl")
	rec := func(typ, uuid, content string) string {
		model := ""
		if typ == "assistant" {
			model = `"model":"claude-opus-4-5","id":"msg_` + uuid + `","usage":{"input_tokens":1,"output_tokens":1},`
		}
		return `{"type":"` + typ + `","uuid":"` + uuid + `","sessionId":"d1","cwd":"/w","timestamp":"2026-11-30T10:00:00Z","message":{` +
			model + `"role":"` + typ + `","content":` + content + `}}`
	}
	lines := []string{
		rec("user", "u0", `"<command-name>/clear</command-name>"`),
		rec("user", "u1", `"Export invoices as CSV"`),
		rec("assistant", "a1", `[{"type":"text","text":"Looking at the exporter."}]`),
		rec("assistant", "a2", `[{"type":"tool_use","name":"Edit","input":{"file_path":"/w/internal/export.go","old_string":"a","new_string":"b"}}]`),
		rec("user", "u2", `[{"type":"tool_result","tool_use_id":"t","content":"ok"}]`),
		rec("assistant", "a3", `[{"type":"tool_use","name":"Read","input":{"file_path":"/w/README.md"}},{"type":"tool_use","name":"Write","input":{"file_path":"/w/internal/export_test.go","content":"x"}}]`),
		rec("assistant", "a4", `[{"type":"tool_use","name":"NotebookEdit","input":{"notebook_path":"/w/n.ipynb"}}]`),
		rec("user", "u3", `[{"type":"text","text":"and the timezone"}]`),
		rec("assistant", "a5", `[{"type":"text","text":"CSV export done; timezone left."}]`),
		rec("assistant", "a6", `[{"type":"text","text":"CSV export done; timezone left."}]`),
		`{"type":"ai-title","sessionId":"d1","aiTitle":"Generated title"}`,
		`{"type":"assistant","uuid":"x","sessionId":"d1","cwd":"/w","timestamp":"2026-11-30T10:00:01Z","message":{"model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"API Error"}]}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := ParseSession(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	d := rep.Digest
	if d == nil || d.FirstPrompt != "Export invoices as CSV" || d.Title != "Generated title" {
		t.Fatalf("digest = %+v", d)
	}
	// Texts repeated by a copy count once; <synthetic> texts are not the
	// model's.
	if strings.Join(d.Texts, "|") != "Looking at the exporter.|CSV export done; timezone left." {
		t.Errorf("texts = %q", d.Texts)
	}
	// Typed prompts count as turns; commands, context and tool results do not.
	if d.Turns != 2 {
		t.Errorf("turns = %d, want 2", d.Turns)
	}
	// Only edits, not reads.
	if strings.Join(d.Files, ",") != "/w/internal/export.go,/w/internal/export_test.go,/w/n.ipynb" {
		t.Errorf("files = %q", d.Files)
	}

	// A custom title wins over the generated one.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"type":"custom-title","sessionId":"d1","customTitle":"Invoices CSV"}` + "\n")
	f.Close()
	if rep, err := ParseSession(context.Background(), path); err != nil || rep.Digest.Title != "Invoices CSV" {
		t.Errorf("custom title = %+v, %v", rep.Digest, err)
	}
	// Subagents' texts are not the session's.
	if rep := parseFixture(t, "parent"); strings.Join(rep.Digest.Texts, "|") != "fixed" {
		t.Errorf("parent texts = %q", rep.Digest.Texts)
	}
}
