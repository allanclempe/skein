package task

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/live"
)

func TestPSStatusLineAndLog(t *testing.T) {
	s, _ := newService(t)
	st := s.store
	ctx := context.Background()
	liveDir := filepath.Join(t.TempDir(), "live")

	t1, err := s.CreateLinked(ctx, "Live engine", Refs{Tickets: []TicketRef{{Provider: "linear", Key: "SKE-38"}}})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	cost1 := 1.20
	cost2 := 0.42
	if _, err := st.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		var evs []event.Event
		add := func(typ event.Type, taskID string, data any) string {
			e, err := event.New(clock, typ, taskID, data)
			if err != nil {
				t.Fatal(err)
			}
			evs = append(evs, e)
			return e.ID
		}
		// Session 1: live working on t1 in primary checkout.
		add(event.ThreadSeen, "", event.ThreadSeenData{
			Harness: event.HarnessClaude, Session: "s-live-1", Cwd: "/work/skein",
			Worktree: "/work/skein", Branch: "ske-38-live", Repo: "github.com/acme/skein",
			StartedAt: now.Add(-10 * time.Minute),
		})
		seg1 := add(event.SegmentStarted, t1.ID, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "s-live-1"})
		add(event.UsageReported, "", event.UsageReportedData{
			Harness: event.HarnessClaude, Session: "s-live-1", Segment: seg1, Model: "claude-opus-5-5",
			Input: 1000, Output: 500, RuntimeMs: 5000, CostUSD: &cost1,
		})

		// Session 2: live needs_you untasked in SAME checkout (collision!).
		add(event.ThreadSeen, "", event.ThreadSeenData{
			Harness: event.HarnessClaude, Session: "s-live-2", Cwd: "/work/skein",
			Worktree: "/work/skein", Branch: "main", Repo: "github.com/acme/skein",
			StartedAt: now.Add(-5 * time.Minute),
		})
		add(event.UsageReported, "", event.UsageReportedData{
			Harness: event.HarnessClaude, Session: "s-live-2", Segment: "", Model: "claude-opus-5-5",
			Input: 500, Output: 200, RuntimeMs: 2000, CostUSD: &cost2,
		})

		// Session 3: ended 2h ago on t1 (should get ResumeCommand).
		add(event.ThreadSeen, "", event.ThreadSeenData{
			Harness: event.HarnessCodex, Session: "s-ended", Cwd: "/work/wt-38",
			Worktree: "/work/wt-38", Branch: "ske-38-live", Repo: "github.com/acme/skein",
			StartedAt: now.Add(-2 * time.Hour),
		})
		add(event.SegmentStarted, t1.ID, event.SegmentStartedData{Harness: event.HarnessCodex, Session: "s-ended"})
		add(event.SummaryWritten, "", event.SummaryWrittenData{
			Harness: event.HarnessCodex, Session: "s-ended", Text: "Added live package tests", Source: "heuristic",
		})
		return evs, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	// Write live runtime files for s-live-1 (working) and s-live-2 (needs_you).
	if err := live.Write(liveDir, live.State{
		Harness: event.HarnessClaude, Session: "s-live-1", State: live.StateWorking,
		PID: 101, TmuxPane: "%4", Cwd: "/work/skein", Worktree: "/work/skein",
		Repo: "github.com/acme/skein", Branch: "ske-38-live",
		TaskID: t1.ID, TaskShortID: t1.ShortID, TaskTitle: t1.Title, ResolveSource: "branch",
		LastPrompt: "wire statusline", UpdatedAt: now.Add(-5 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := live.Write(liveDir, live.State{
		Harness: event.HarnessClaude, Session: "s-live-2", State: live.StateNeedsYou,
		PID: 102, TmuxPane: "%7", Cwd: "/work/skein", Worktree: "/work/skein",
		Repo: "github.com/acme/skein", Branch: "main",
		LastPrompt: "fix flaky test", Notification: "permission_prompt", UpdatedAt: now.Add(-2 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	alive := func(pid int, _ uint64) bool { return pid == 101 || pid == 102 }
	rep, err := s.PS(ctx, PSOptions{LiveDir: liveDir, Now: func() time.Time { return now }, IsAlive: alive})
	if err != nil {
		t.Fatal(err)
	}
	if rep.LiveCount != 2 || rep.Collisions != 1 || len(rep.Sessions) != 3 {
		t.Fatalf("PS = live:%d collisions:%d sessions:%d", rep.LiveCount, rep.Collisions, len(rep.Sessions))
	}
	// Order: needs_you first, then working, then ended.
	if rep.Sessions[0].Session != "s-live-2" || rep.Sessions[0].State != live.StateNeedsYou ||
		!rep.Sessions[0].SharedCheckout || rep.Sessions[0].ResumeCommand != "" || rep.Sessions[0].FocusHint != "tmux %7" {
		t.Errorf("session[0] = %+v", rep.Sessions[0])
	}
	if rep.Sessions[1].Session != "s-live-1" || rep.Sessions[1].State != live.StateWorking ||
		!rep.Sessions[1].SharedCheckout || rep.Sessions[1].ResumeCommand != "" || rep.Sessions[1].Task == nil {
		t.Errorf("session[1] = %+v", rep.Sessions[1])
	}
	if rep.Sessions[2].Session != "s-ended" || rep.Sessions[2].State != live.StateEnded ||
		rep.Sessions[2].SharedCheckout || rep.Sessions[2].ResumeCommand != "codex resume -C '/work/wt-38' s-ended" {
		t.Errorf("session[2] = %+v", rep.Sessions[2])
	}

	// StatusLine for s-live-1 shows ticket, branch source, cost, and shared collision.
	sl1, err := s.StatusLine(ctx, StatusLineOptions{
		LiveDir: liveDir, Session: "s-live-1", Now: func() time.Time { return now }, IsAlive: alive,
	})
	if err != nil || !sl1.Found || !strings.Contains(sl1.Text, "SKE-38") ||
		!strings.Contains(sl1.Text, "via branch ske-38-live") ||
		!strings.Contains(sl1.Text, "$1.20") || !strings.Contains(sl1.Text, "shared") {
		t.Fatalf("StatusLine(s-live-1) = %+v, %v", sl1, err)
	}

	// StatusLine for s-live-2 (by tmux pane) shows untasked + cost.
	sl2, err := s.StatusLine(ctx, StatusLineOptions{
		LiveDir: liveDir, TmuxPane: "%7", Now: func() time.Time { return now }, IsAlive: alive,
	})
	if err != nil || !sl2.Found || !strings.Contains(sl2.Text, "untasked") || !strings.Contains(sl2.Text, "$0.42") {
		t.Fatalf("StatusLine(pane %%7) = %+v, %v", sl2, err)
	}

	// StatusLine summary mode aggregates live states.
	sum, err := s.StatusLine(ctx, StatusLineOptions{
		LiveDir: liveDir, SummaryMode: true, Now: func() time.Time { return now }, IsAlive: alive,
	})
	if err != nil || sum.NeedsYou != 1 || sum.Working != 1 || sum.Text != "1 needs you · 1 working" {
		t.Fatalf("StatusLine(summary) = %+v, %v", sum, err)
	}

	// Log groups active tasks and untasked threads with total spend.
	lg, err := s.Log(ctx, LogOptions{Since: now.Add(-24 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if len(lg.Tasks) != 1 || lg.Tasks[0].ID != t1.ID || len(lg.Tasks[0].Threads) != 2 ||
		len(lg.Untasked) != 1 || lg.Untasked[0].Session != "s-live-2" ||
		lg.Total.CostUSD == nil || *lg.Total.CostUSD < 1.61 {
		t.Fatalf("Log = %+v", lg)
	}
}

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 12, 6, 15, 30, 0, 0, time.UTC)
	for _, in := range []string{"", "today", "yesterday", "7d", "12h", "2026-12-01", "2026-12-01T00:00:00Z"} {
		got, err := ParseSince(in, now)
		if err != nil || !got.Before(now) {
			t.Errorf("ParseSince(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := ParseSince("bogus", now); err == nil {
		t.Error("ParseSince(bogus) succeeded")
	}
}
