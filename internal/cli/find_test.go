package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/task"
)

func TestFindEndToEndWithScanAndPruning(t *testing.T) {
	home := initHome(t)
	projects := t.TempDir()
	workDir := filepath.Join(t.TempDir(), "skein")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Write a minimal Claude Code JSONL transcript with two typed prompts (one with a secret)
	// and a custom title.
	transcript := filepath.Join(projects, "sess-alpha.jsonl")
	lines := []string{
		`{"type":"custom-title","customTitle":"Sync race investigation","sessionId":"sess-alpha","timestamp":"2026-12-05T10:00:00Z"}`,
		`{"type":"user","sessionId":"sess-alpha","uuid":"u1","timestamp":"2026-12-05T10:00:01Z","cwd":"` + filepath.ToSlash(workDir) + `","gitBranch":"main","message":{"role":"user","content":"debug flaky race condition in sync_test.go with ghp_1234567890abcdef1234567890abcdef1234"}}`,
		`{"type":"assistant","sessionId":"sess-alpha","uuid":"a1","requestId":"r1","timestamp":"2026-12-05T10:00:05Z","cwd":"` + filepath.ToSlash(workDir) + `","gitBranch":"main","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"Found the lock ordering bug in sync_test.go and fixed it."}],"usage":{"input_tokens":100,"output_tokens":50}}}`,
	}
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	age(t, projects)

	// Scan indexes the transcript and its redacted prompts into thread_local.
	mustRun(t, home, "scan", "--source", "claude", "--path", projects)

	// Create an unrelated task so we verify unified search returns both kinds cleanly.
	created := decodeJSON[jsonTask](t, mustRun(t, home, "new", "Invoice CSV export", "--ticket", "BLA-733", "--json"))

	// `skein find` finds the unattached thread by a word that only appeared in the prompt,
	// redacts the secret, shows the computed title, and includes the resume command.
	out := mustRun(t, home, "find", "flaky", "race")
	for _, want := range []string{
		"THREAD  claude sess-alpha  (no task)",
		"Sync race investigation",
		`prompt: "debug flaky race condition in sync_test.go with [REDACTED]"`,
		"resume: cd '", "&& claude -r sess-alpha",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("find output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ghp_") {
		t.Errorf("find leaked unredacted secret:\n%s", out)
	}

	// `skein find --json` produces the structured TUI-ready contract.
	j := decodeJSON[task.SearchResult](t, mustRun(t, home, "find", "flaky", "--json"))
	if j.Query != "flaky" || j.Scope != "all" || len(j.Results) != 1 || j.Results[0].Kind != "thread" ||
		j.Results[0].Thread == nil || j.Results[0].Thread.Title != "Sync race investigation" ||
		!j.Results[0].Thread.Local || j.Results[0].Thread.ResumeCommand == "" {
		t.Fatalf("find --json = %+v", j)
	}

	// Browse mode (no query) returns both the task and the unattached thread.
	browse := decodeJSON[task.SearchResult](t, mustRun(t, home, "find", "--json"))
	if len(browse.Results) != 2 {
		t.Fatalf("browse = %+v", browse)
	}

	// `skein find --tasks BLA-733` finds the task only.
	tasksOnly := decodeJSON[task.SearchResult](t, mustRun(t, home, "find", "--tasks", "BLA-733", "--json"))
	if tasksOnly.Scope != "tasks" || len(tasksOnly.Results) != 1 || tasksOnly.Results[0].Task.ID != created.ID {
		t.Fatalf("find --tasks = %+v", tasksOnly)
	}

	// `skein find --threads` returns flat threads; attaching sess-alpha to the task updates its badge.
	mustRun(t, home, "inbox", "attach", "sess-alpha", created.ShortID)
	flat := decodeJSON[task.SearchResult](t, mustRun(t, home, "find", "--threads", "flaky", "--json"))
	if flat.Scope != "threads" || len(flat.Results) != 1 || flat.Results[0].Thread.Task == nil ||
		flat.Results[0].Thread.Task.ID != created.ID {
		t.Fatalf("find --threads after attach = %+v", flat)
	}
	// `skein list -q` now also finds the task via its attached thread's local prompt.
	listed := decodeJSON[[]jsonTask](t, mustRun(t, home, "list", "-q", "flaky", "--json"))
	if len(listed) != 1 || listed[0].ID != created.ID {
		t.Fatalf("list -q flaky = %+v", listed)
	}

	// Deleting the transcript file and running `skein scan` prunes its indexed prompts.
	if err := os.Remove(transcript); err != nil {
		t.Fatal(err)
	}
	mustRun(t, home, "scan", "--source", "claude", "--path", projects)
	pruned := decodeJSON[task.SearchResult](t, mustRun(t, home, "find", "flaky", "--json"))
	if len(pruned.Results) != 0 {
		t.Fatalf("prompt survived transcript deletion: %+v", pruned.Results)
	}
	// Title & summary remain searchable after prompt pruning.
	byTitle := decodeJSON[task.SearchResult](t, mustRun(t, home, "find", "Sync", "race", "--json"))
	if len(byTitle.Results) != 1 {
		t.Fatalf("title search after prompt pruning = %+v", byTitle.Results)
	}

	// Empty query match prints friendly message to stderr.
	r := run(t, home, "find", "zzznomatch")
	if r.code != 0 || r.stdout != "" || !strings.Contains(r.stderr, "No matches.") {
		t.Errorf("find no match = %+v", r)
	}

	// Mutually exclusive flags and bad branch globs fail cleanly.
	if r := run(t, home, "find", "--threads", "--tasks"); r.code == 0 {
		t.Error("find --threads --tasks succeeded")
	}
	if r := run(t, home, "find", "--unattached", "--closed"); r.code == 0 {
		t.Error("find --unattached --closed succeeded")
	}
	if r := run(t, home, "find", "--branch", "feat/[bad"); r.code == 0 {
		t.Error("find --branch feat/[bad succeeded")
	}

	// Config opt-out ([index] index_prompts = false) clears prompts on scan.
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	off := false
	cfg.Index.IndexPrompts = &off
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	// Attach another thread with a summary to verify non-prompt search still works.
	appendEvents(t, home,
		newEvent(t, "", event.ThreadSeenData{Harness: "codex", Session: "s-codex", Cwd: workDir, StartedAt: time.Now().UTC()}),
		newEvent(t, "", event.SummaryWrittenData{Harness: "codex", Session: "s-codex", Text: "Refactored pricing loader"}),
	)
	mustRun(t, home, "scan", "--source", "claude", "--path", projects)
	got := decodeJSON[task.SearchResult](t, mustRun(t, home, "find", "--unattached", "pricing", "--json"))
	if len(got.Results) != 1 || got.Results[0].Thread.Session != "s-codex" {
		t.Fatalf("unattached summary search with index_prompts=false = %+v", got)
	}
}
