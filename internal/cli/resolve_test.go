package cli

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
)

type resolved struct {
	Source string `json:"source"`
	Task   *struct {
		ID             string   `json:"id"`
		ShortID        string   `json:"short_id"`
		Title          string   `json:"title"`
		EarlierThreads int      `json:"earlier_threads"`
		CostUSD        *float64 `json:"cost_usd"`
		Tickets        []struct {
			Key string `json:"key"`
		} `json:"tickets"`
		PullRequests []any `json:"pull_requests"`
	} `json:"task"`
	Ticket *struct {
		Provider string `json:"provider"`
		Key      string `json:"key"`
	} `json:"ticket"`
	Create   string `json:"create"`
	Repo     string `json:"repo"`
	Branch   string `json:"branch"`
	Recorded struct {
		TaskCreated    bool `json:"task_created"`
		ThreadSeen     bool `json:"thread_seen"`
		SegmentStarted bool `json:"segment_started"`
	} `json:"recorded"`
	Context *string `json:"context"`
}

func TestResolveCommand(t *testing.T) {
	home := initHome(t)
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Tickets.Prefixes = map[string]string{"BLA": "linear"}
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	work, _ := workRepo(t, "https://github.com/acme/app.git")
	if out, err := exec.Command("git", "-C", work, "checkout", "-q", "-b", "feat/bla-733-export-csv").CombinedOutput(); err != nil {
		t.Fatalf("git checkout: %v: %s", err, out)
	}

	// The first session on a ticket-key branch creates the task; --cwd
	// defaults to the working directory.
	r := decodeJSON[resolved](t, mustRun(t, home, "resolve", "--harness", "claude", "--session", "s1"))
	if r.Source != "ticket" || r.Task == nil || r.Task.Title != "BLA-733: export csv" || r.Ticket == nil ||
		r.Ticket.Provider != "linear" || r.Repo != "github.com/acme/app" || r.Branch != "feat/bla-733-export-csv" ||
		!r.Recorded.TaskCreated || !r.Recorded.ThreadSeen || !r.Recorded.SegmentStarted ||
		len(r.Task.Tickets) != 1 || r.Task.PullRequests == nil || r.Task.CostUSD != nil {
		t.Fatalf("first resolve = %+v", r)
	}
	want := `[skein] Task "BLA-733: export csv" (` + r.Task.ShortID + `) · BLA-733`
	if r.Context == nil || *r.Context != want {
		t.Errorf("context = %v, want %q", r.Context, want)
	}

	// Again: nothing recorded, and the context alone without a second
	// line while nothing else is known.
	again := decodeJSON[resolved](t, mustRun(t, home, "resolve", "--cwd", work, "--harness", "claude", "--session", "s1"))
	if again.Source != "session" || again.Task.ID != r.Task.ID || again.Recorded.ThreadSeen || again.Recorded.SegmentStarted || again.Recorded.TaskCreated {
		t.Errorf("repeated resolve = %+v", again)
	}
	if out := mustRun(t, home, "resolve", "--cwd", work, "--harness", "claude", "--session", "s1", "--format", "context"); out != want+"\n" {
		t.Errorf("--format context = %q, want %q", out, want+"\n")
	}
	if n := strings.Count(mustRun(t, home, "list", "--json"), `"id"`); n != 1 {
		t.Errorf("%d tasks after repeated resolves, want 1", n)
	}

	// A second session joins the task and hears of the first.
	out := mustRun(t, home, "resolve", "--cwd", work, "--harness", "codex", "--session", "s2", "--format", "context")
	if out != want+"\n        1 earlier thread\n" {
		t.Errorf("second session context = %q", out)
	}

	// Pull requests and the latest summary show once known.
	appendEvents(t, home,
		newEvent(t, r.Task.ID, event.PRLinkedData{Provider: "github", Repo: "github.com/acme/app", Number: 88}),
		newEvent(t, r.Task.ID, event.PRRefreshedData{Provider: "github", Repo: "github.com/acme/app", Number: 88, State: "open"}),
		newEvent(t, "", event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "pagination done"}),
	)
	out = mustRun(t, home, "resolve", "--harness", "claude", "--session", "s1", "--format", "context")
	if want := want + " · PR #88 (open)\n        1 earlier thread · last: \"pagination done\"\n"; out != want {
		t.Errorf("context with a PR and a summary = %q, want %q", out, want)
	}

	// Unattached: exit 0, no context.
	plain := t.TempDir()
	if out := mustRun(t, home, "resolve", "--cwd", plain, "--harness", "claude", "--session", "s3", "--format", "context"); out != "" {
		t.Errorf("unattached context = %q, want nothing", out)
	}
	u := decodeJSON[resolved](t, mustRun(t, home, "resolve", "--cwd", plain, "--harness", "claude", "--session", "s3"))
	if u.Source != "unattached" || u.Task != nil || u.Context == nil || *u.Context != "" || u.Recorded.ThreadSeen {
		t.Errorf("unattached resolve = %+v", u)
	}

	// --read-only reports the task it would create and writes nothing.
	before := mustRun(t, home, "list", "--json")
	ro := decodeJSON[resolved](t, mustRun(t, home, "resolve", "--cwd", plain, "--branch", "bla-800", "--harness", "claude", "--session", "s4", "--read-only"))
	if ro.Source != "ticket" || ro.Task != nil || ro.Create != "BLA-800" || ro.Recorded.ThreadSeen {
		t.Errorf("--read-only resolve = %+v", ro)
	}
	if after := mustRun(t, home, "list", "--json"); after != before {
		t.Errorf("--read-only created a task: %s", after)
	}

	for _, args := range [][]string{
		{"resolve", "--harness", "gpt", "--session", "s1"},
		{"resolve", "--session", "s1"},
		{"resolve", "--format", "yaml"},
	} {
		if r := run(t, home, args...); r.code == 0 {
			t.Errorf("%v succeeded: %q", args, r.stdout)
		}
	}
}

func TestResolveNeedsInit(t *testing.T) {
	home := filepath.Join(t.TempDir(), "skein")
	if r := run(t, home, "resolve"); r.code == 0 || !strings.Contains(r.stderr, "skein init") {
		t.Errorf("resolve before init = %d, stderr %q", r.code, r.stderr)
	}
}
