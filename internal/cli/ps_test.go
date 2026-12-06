package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/live"
	"github.com/allanclempe/skein/internal/task"
)

func TestPSStatusLineAndLogCLI(t *testing.T) {
	home := initHome(t)
	rtDir := t.TempDir()
	t.Setenv(live.EnvRuntimeDir, rtDir)
	t.Setenv("TMUX_PANE", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("SKEIN_SESSION", "")

	created := decodeJSON[jsonTask](t, mustRun(t, home, "new", "Live dashboard", "--ticket", "SKE-38", "--json"))
	now := time.Now().UTC().Truncate(time.Second)
	usd := 0.75
	appendEvents(t, home,
		newEvent(t, "", event.ThreadSeenData{
			Harness: "claude", Session: "s-live", Cwd: "/work/skein",
			Worktree: "/work/skein", Branch: "ske-38-live", Repo: "github.com/acme/skein",
			StartedAt: now.Add(-5 * time.Minute),
		}),
		newEvent(t, created.ID, event.SegmentStartedData{Harness: "claude", Session: "s-live"}),
		newEvent(t, "", event.UsageReportedData{
			Harness: "claude", Session: "s-live", Model: "claude-opus-5-5",
			Input: 100, Output: 50, RuntimeMs: 1000, CostUSD: &usd,
		}),
		newEvent(t, "", event.ThreadSeenData{
			Harness: "codex", Session: "s-unattached", Cwd: "/work/skein",
			Branch: "main", Repo: "github.com/acme/skein", StartedAt: now.Add(-10 * time.Minute),
		}),
		newEvent(t, "", event.SummaryWrittenData{
			Harness: "codex", Session: "s-unattached", Text: "Quick fix in cli",
		}),
	)

	// Write a live runtime file using our own live PID so DeriveState sees it as alive.
	if err := live.Write(live.Dir(home), live.State{
		Harness: "claude", Session: "s-live", State: live.StateWorking,
		PID: os.Getpid(), TmuxPane: "%9", Cwd: "/work/skein", Worktree: "/work/skein",
		Repo: "github.com/acme/skein", Branch: "ske-38-live",
		TaskID: created.ID, TaskShortID: created.ShortID, TaskTitle: created.Title,
		LastPrompt: "wire ps command", UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// `skein ps` shows live session with tmux pane (no resume) and ended session with resume.
	out := mustRun(t, home, "ps")
	for _, want := range []string{"● working", "claude s-live", "tmux %9", "codex s-unattached", "resume (codex s-unattached): codex resume -C '/work/skein' s-unattached"} {
		if !strings.Contains(out, want) {
			t.Errorf("ps lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "resume (claude s-live)") {
		t.Errorf("ps offered resume for a live session:\n%s", out)
	}
	rep := decodeJSON[task.PSReport](t, mustRun(t, home, "ps", "--json"))
	if rep.LiveCount != 1 || len(rep.Sessions) != 2 {
		t.Fatalf("ps --json = %+v", rep)
	}

	// `skein statusline` accepts Claude Code's piped JSON stdin.
	r := runStdin(t, home, `{"session_id":"s-live","cwd":"/work/skein"}`, "statusline")
	if r.code != 0 || !strings.Contains(r.stdout, "SKE-38") {
		t.Fatalf("statusline stdin = %+v", r)
	}
	sumOut := mustRun(t, home, "statusline", "--summary")
	if !strings.Contains(sumOut, "1 working") {
		t.Errorf("statusline --summary = %q", sumOut)
	}

	// `skein statusline` before init exits 0 silently.
	uninit := filepath.Join(t.TempDir(), "uninit")
	if r := run(t, uninit, "statusline"); r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Errorf("statusline before init = %+v", r)
	}

	// `skein log --since today` groups tasks and untasked sessions.
	logOut := mustRun(t, home, "log", "--since", "today")
	for _, want := range []string{created.ShortID, "Live dashboard", "Untasked", "Quick fix in cli"} {
		if !strings.Contains(logOut, want) {
			t.Errorf("log lacks %q:\n%s", want, logOut)
		}
	}
	lg := decodeJSON[task.LogReport](t, mustRun(t, home, "log", "--since", "24h", "--json"))
	if len(lg.Tasks) != 1 || len(lg.Untasked) != 1 {
		t.Fatalf("log --json = %+v", lg)
	}
}
