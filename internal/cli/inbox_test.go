package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/inbox"
	"github.com/allanclempe/skein/internal/inbox/tui"
	"github.com/allanclempe/skein/internal/store"
)

type inboxJSON struct {
	Threads   int `json:"threads"`
	Proposals []struct {
		ID      string   `json:"id"`
		Title   string   `json:"title"`
		Reasons []string `json:"reasons"`
		Match   *struct {
			ShortID string `json:"short_id"`
		} `json:"match"`
		Threads []struct {
			Session string `json:"session"`
		} `json:"threads"`
		Cost costJSON `json:"cost"`
	} `json:"proposals"`
}

func TestInboxAcceptAdoptsUnattachedUsage(t *testing.T) {
	home := initHome(t)
	at := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	seen := func(session, branch string, start time.Time) event.Event {
		return newEvent(t, "", event.ThreadSeenData{Harness: "claude", Session: session, Cwd: "/w/app", StartedAt: start,
			Branch: branch, Repo: "github.com/acme/app", Worktree: "/w/app"})
	}
	usd := func(v float64) *float64 { return &v }
	appendEvents(t, home,
		seen("s1", "feat/invoice-export", at),
		seen("s2", "feat/invoice-export", at.Add(time.Hour)),
		newEvent(t, "", event.ThreadSeenData{Harness: "codex", Session: "x1", Cwd: "/tmp/scratch", StartedAt: at.Add(40 * 24 * time.Hour)}),
		newEvent(t, "", event.UsageReportedData{Harness: "claude", Session: "s1", Model: "claude-opus-4-5", Input: 10, CostUSD: usd(1.25)}),
		newEvent(t, "", event.UsageReportedData{Harness: "claude", Session: "s2", Model: "claude-opus-4-5", Input: 10, CostUSD: usd(0.75)}),
		newEvent(t, "", event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "Invoice CSV export started"}),
	)

	before := eventCount(t, home)
	out := mustRun(t, home, "inbox", "--json")
	if again := mustRun(t, home, "inbox", "--json"); again != out {
		t.Errorf("inbox --json is not deterministic:\n%s\n%s", out, again)
	}
	if n := eventCount(t, home); n != before {
		t.Fatalf("listing wrote events: %d -> %d", before, n)
	}
	var in inboxJSON
	if err := json.Unmarshal([]byte(out), &in); err != nil {
		t.Fatal(err)
	}
	if in.Threads != 3 || len(in.Proposals) != 2 {
		t.Fatalf("inbox = %s", out)
	}
	export := in.Proposals[1]
	if len(export.Threads) != 2 || export.Title != "Invoice export" || export.Match != nil ||
		export.Cost.CostUSD == nil || *export.Cost.CostUSD != 2 {
		t.Fatalf("export proposal = %+v", export)
	}
	text := mustRun(t, home, "inbox")
	// A piped output, like --no-tui, prints the list rather than opening
	// the TUI.
	if plain := mustRun(t, home, "inbox", "--no-tui"); plain != text {
		t.Errorf("inbox --no-tui differs from piped inbox:\n%s\n%s", plain, text)
	}
	if !strings.Contains(text, export.ID) || !strings.Contains(text, "same branch feat/invoice-export") ||
		!strings.Contains(text, `new task "Invoice export"`) {
		t.Errorf("inbox text:\n%s", text)
	}

	if r := run(t, home, "inbox", "accept", "pdeadbeef"); r.code == 0 || !strings.Contains(r.stderr, "run skein inbox again") {
		t.Errorf("accept of an unknown id = %d, %q", r.code, r.stderr)
	}
	acc := mustRun(t, home, "inbox", "accept", export.ID, "--title", "Invoice export")
	if !strings.Contains(acc, "Created") || !strings.Contains(acc, "attached 2 threads of "+export.ID) {
		t.Fatalf("accept: %s", acc)
	}
	// Each thread got one retroactive segment.
	var segs int
	for _, line := range readLog(t, home) {
		if line.Type == event.SegmentStarted {
			p, err := event.DecodeData[event.SegmentStartedData](line)
			if err != nil || !p.Retroactive {
				t.Errorf("segment %+v, %v", p, err)
			}
			segs++
		}
	}
	if segs != 2 {
		t.Errorf("segments = %d, want 2", segs)
	}

	checkCost := func(what string) {
		t.Helper()
		var rep costReportJSON
		if err := json.Unmarshal([]byte(mustRun(t, home, "cost", "--json")), &rep); err != nil {
			t.Fatal(err)
		}
		var claimed *float64
		for _, tk := range rep.Tasks {
			if tk.ID != "" {
				claimed = tk.CostUSD
			}
		}
		if claimed == nil || *claimed != 2 {
			t.Fatalf("task cost %s = %v, report %+v", what, claimed, rep.Tasks)
		}
	}
	checkCost("after accept")
	mustRun(t, home, "reindex")
	checkCost("after reindex")

	// The scratch thread is left; dismiss it, and it stays dismissed.
	var left inboxJSON
	json.Unmarshal([]byte(mustRun(t, home, "inbox", "--json")), &left)
	if len(left.Proposals) != 1 || left.Proposals[0].Threads[0].Session != "x1" {
		t.Fatalf("inbox after accept = %+v", left)
	}
	if d := mustRun(t, home, "inbox", "dismiss", "all"); !strings.Contains(d, "Dismissed 1 thread") {
		t.Fatalf("dismiss: %s", d)
	}
	mustRun(t, home, "reindex")
	if r := run(t, home, "inbox"); r.code != 0 || !strings.Contains(r.stderr, "Inbox empty") {
		t.Fatalf("inbox after dismiss and reindex = %+v", r)
	}
	if r := mustRun(t, home, "inbox", "restore", "x1"); !strings.Contains(r, "Restored codex x1") {
		t.Fatalf("restore: %s", r)
	}
	if r := mustRun(t, home, "inbox", "attach", "x1", strings.Fields(acc)[1]); !strings.Contains(r, "Attached codex x1") {
		t.Fatalf("attach: %s", r)
	}
}

// TestTUIWritesThroughApply drives the TUI over the real inbox with keys
// on its input: quitting writes no event, a write attaches through Apply,
// and a proposal that changed since the listing refuses the write.
func TestTUIWritesThroughApply(t *testing.T) {
	home := initHome(t)
	at := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	seen := func(session string, start time.Time) event.Event {
		return newEvent(t, "", event.ThreadSeenData{Harness: "claude", Session: session, Cwd: "/w/app", StartedAt: start,
			Branch: "feat/invoice-export", Repo: "github.com/acme/app", Worktree: "/w/app"})
	}
	appendEvents(t, home, seen("s1", at), seen("s2", at.Add(time.Hour)))
	// tuiRun lists the inbox, calls between, then runs the TUI on keys.
	tuiRun := func(keys string, between func()) (*inbox.Applied, string, error) {
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		cmd.SetErr(&bytes.Buffer{})
		var (
			res    *inbox.Applied
			screen string
		)
		err := withInbox(cmd, &options{home: home}, func(ctx context.Context, s *inbox.Service) error {
			in, err := s.List(ctx)
			if err != nil {
				return err
			}
			if between == nil {
				res, err = tui.Run(ctx, s, in, nil, strings.NewReader(keys), &bytes.Buffer{})
				return err
			}
			between()
			// Drive the model itself, so the keys after w wait for the
			// write's result.
			var m tea.Model = tui.New(ctx, s, in, nil)
			for _, k := range keys {
				var cmd tea.Cmd
				m, cmd = m.Update(tea.KeyPressMsg{Code: unicode.ToLower(k), Text: string(k)})
				for cmd != nil {
					msg := cmd()
					if _, ok := msg.(tea.QuitMsg); ok {
						break
					}
					m, cmd = m.Update(msg)
				}
			}
			res, screen = m.(tui.Model).Applied(), m.View().Content
			return nil
		})
		return res, screen, err
	}

	before := eventCount(t, home)
	if res, _, err := tuiRun("Aq", nil); err != nil || res != nil {
		t.Fatalf("quit = %+v, %v", res, err)
	}
	if n := eventCount(t, home); n != before {
		t.Fatalf("quitting wrote events: %d -> %d", before, n)
	}

	// A thread joins the group after the listing: the write is refused,
	// and the TUI asks to reload.
	res, screen, err := tuiRun("Aw", func() { appendEvents(t, home, seen("s3", at.Add(2*time.Hour))) })
	if err != nil || res != nil || !strings.Contains(screen, "nothing was written") {
		t.Fatalf("stale write = %+v, %v\n%s", res, err, screen)
	}
	if n := eventCount(t, home); n != before+1 {
		t.Fatalf("a refused write wrote events: %d -> %d", before+1, n)
	}

	res, _, err = tuiRun("Aw", nil)
	if err != nil || res == nil || len(res.Accepted) != 1 || !res.Accepted[0].Created || len(res.Accepted[0].Threads) != 3 {
		t.Fatalf("write = %+v, %v", res, err)
	}
	// One task.created and three retroactive segments.
	if n := eventCount(t, home); n != before+1+4 {
		t.Fatalf("events %d -> %d", before+1, n)
	}
}

func TestInteractiveNeedsATerminal(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := &cobra.Command{}
	cmd.SetOut(f)
	cmd.SetIn(f)
	if interactive(cmd) {
		t.Error("a regular file is a terminal")
	}
	cmd.SetOut(&bytes.Buffer{})
	if interactive(cmd) {
		t.Error("a buffer is a terminal")
	}
}

// readLog returns every event in home's log.
func readLog(t *testing.T, home string) []event.Event {
	t.Helper()
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	read, err := s.ReadAll(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return read.Events
}
