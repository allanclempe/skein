package index

import (
	"context"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

func initTestStore(t *testing.T, ctx context.Context, home, device string) *store.Store {
	t.Helper()
	if err := config.Save(home, &config.Config{Device: config.Device{ID: device}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InitRepo(ctx, home); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBackdatedSegmentOrderingAndSplitPending(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	s := initTestStore(t, ctx, home, "laptop")
	ix, err := Open(ctx, Path(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	taskA := taskid.New()
	taskB := taskid.New()
	taskC := taskid.New()
	t10 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1015 := time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
	t1030 := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	t1045 := time.Date(2026, 12, 1, 10, 45, 0, 0, time.UTC)

	appendEv := func(task string, p event.Payload) event.Event {
		t.Helper()
		var out event.Event
		_, err := s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
			e, err := event.New(clock, p.EventType(), task, p)
			out = e
			return []event.Event{e}, err
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ix.Sync(ctx, s); err != nil {
			t.Fatal(err)
		}
		return out
	}

	appendEv(taskA, event.TaskCreatedData{Title: "Task A"})
	appendEv(taskB, event.TaskCreatedData{Title: "Task B"})
	appendEv(taskC, event.TaskCreatedData{Title: "Task C"})
	appendEv("", event.ThreadSeenData{
		Harness: event.HarnessClaude, Session: "sess-1", Cwd: "/work/app",
		StartedAt: t10, Repo: "github.com/acme/app", Branch: "feat-a",
	})

	// Segment A starts at 10:00 (backdated), Segment B starts at 10:30 (backdated).
	segA := appendEv(taskA, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "sess-1", Via: event.ViaExplicit, At: &t10})
	appendEv("", event.UsageReportedData{
		Harness: event.HarnessClaude, Session: "sess-1", Segment: segA.ID, Model: "claude-opus-5-5",
		Input: 1000, Output: 500, RuntimeMs: 5000,
	})
	hashBefore, err := ix.ThreadSegmentsHash(ctx, event.HarnessClaude, "sess-1")
	if err != nil || hashBefore == "" {
		t.Fatalf("ThreadSegmentsHash = %q, %v", hashBefore, err)
	}
	// Usage was reported after segA, so split_pending is false.
	if pending, err := ix.ThreadSplitPending(ctx, event.HarnessClaude, "sess-1"); err != nil || pending {
		t.Fatalf("ThreadSplitPending before split = %v, %v; want false", pending, err)
	}

	segB := appendEv(taskB, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "sess-1", Via: event.ViaExplicit, At: &t1030})
	// Now segB (at=10:30) has HLC > latest usage HLC -> split_pending is true!
	if pending, err := ix.ThreadSplitPending(ctx, event.HarnessClaude, "sess-1"); err != nil || !pending {
		t.Fatalf("ThreadSplitPending after backdated split = %v, %v; want true", pending, err)
	}
	hashAfter, err := ix.ThreadSegmentsHash(ctx, event.HarnessClaude, "sess-1")
	if err != nil || hashAfter == hashBefore {
		t.Fatalf("ThreadSegmentsHash did not change: %q -> %q", hashBefore, hashAfter)
	}

	// Current segment is B (10:30 > 10:00).
	st, err := ix.SessionState(ctx, event.HarnessClaude, "sess-1")
	if err != nil || !st.HasTask || st.Task.ID != taskB {
		t.Fatalf("SessionState = %+v, %v; want taskB", st, err)
	}

	// Inserting a backdated segment C at 10:15 (between A and B) must NOT hijack current segment B.
	segC := appendEv(taskC, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "sess-1", Via: event.ViaExplicit, At: &t1015})
	st, err = ix.SessionState(ctx, event.HarnessClaude, "sess-1")
	if err != nil || !st.HasTask || st.Task.ID != taskB {
		t.Fatalf("SessionState after middle backdate = %+v, %v; want taskB", st, err)
	}
	bounds, err := ix.ThreadSegmentBoundaries(ctx, event.HarnessClaude, "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(bounds) != 3 || bounds[0].ID != segA.ID || bounds[1].ID != segC.ID || bounds[2].ID != segB.ID {
		t.Fatalf("boundaries order = %+v; want [A, C, B]", bounds)
	}

	// Backdating a detach at 10:45 (after B) makes the thread detached.
	appendEv("", event.SegmentDetachedData{Harness: event.HarnessClaude, Session: "sess-1", At: &t1045})
	st, err = ix.SessionState(ctx, event.HarnessClaude, "sess-1")
	if err != nil || !st.Detached || st.HasTask || st.LastTaskID != taskB {
		t.Fatalf("SessionState after detach at 10:45 = %+v, %v; want Detached with LastTaskID=taskB", st, err)
	}

	// Reporting updated usage clears split_pending.
	appendEv("", event.UsageReportedData{
		Harness: event.HarnessClaude, Session: "sess-1", Segment: segB.ID, Model: "claude-opus-5-5",
		Input: 400, Output: 200, RuntimeMs: 2000,
	})
	if pending, err := ix.ThreadSplitPending(ctx, event.HarnessClaude, "sess-1"); err != nil || pending {
		t.Fatalf("ThreadSplitPending after usage report = %v, %v; want false", pending, err)
	}
}

func TestPRHeadAnchorLookupAndLWW(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	s := initTestStore(t, ctx, home, "laptop")
	ix, err := Open(ctx, Path(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	taskOpen := taskid.New()
	taskMerged := taskid.New()
	repo := "github.com/acme/app"

	appendEv := func(task string, p event.Payload) {
		t.Helper()
		_, err := s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
			e, err := event.New(clock, p.EventType(), task, p)
			return []event.Event{e}, err
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ix.Sync(ctx, s); err != nil {
			t.Fatal(err)
		}
	}

	appendEv(taskOpen, event.TaskCreatedData{Title: "Open PR task"})
	appendEv(taskOpen, event.PRLinkedData{Provider: "github", Repo: repo, Number: 10})
	appendEv(taskOpen, event.PRRefreshedData{Provider: "github", Repo: repo, Number: 10, State: event.PROpen, Title: "WIP", Head: "feat/custom-branch"})

	// Refresh omitting Head must preserve Head (per-field LWW).
	appendEv(taskOpen, event.PRRefreshedData{Provider: "github", Repo: repo, Number: 10, State: event.PROpen, Draft: true, Title: "WIP draft"})
	pr, ok, err := ix.PullRequest(ctx, "github", repo, 10)
	if err != nil || !ok || pr.Head != "feat/custom-branch" || !pr.Draft {
		t.Fatalf("PullRequest = %+v, %v, %v", pr, ok, err)
	}

	// Open/draft PR head resolves directly to taskOpen.
	cand, ok, err := ix.LatestOpenTaskByPRHead(ctx, repo, "feat/custom-branch")
	if err != nil || !ok || cand.ID != taskOpen {
		t.Fatalf("LatestOpenTaskByPRHead = %+v, %v, %v; want %s", cand, ok, err, taskOpen)
	}

	// Merged PR head does NOT resolve.
	appendEv(taskMerged, event.TaskCreatedData{Title: "Merged PR task"})
	appendEv(taskMerged, event.PRLinkedData{Provider: "github", Repo: repo, Number: 11})
	appendEv(taskMerged, event.PRRefreshedData{Provider: "github", Repo: repo, Number: 11, State: event.PRMerged, Head: "feat/old"})
	if _, ok, err := ix.LatestOpenTaskByPRHead(ctx, repo, "feat/old"); err != nil || ok {
		t.Fatalf("LatestOpenTaskByPRHead(merged) = %v, %v; want false", ok, err)
	}
}

func TestBackdatedDetachNotAdoptedByEarlierRetroactiveSegment(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	s := initTestStore(t, ctx, home, "laptop")
	ix, err := Open(ctx, Path(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	taskX := taskid.New()
	t10 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1030 := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)

	appendEv := func(task string, p event.Payload) event.Event {
		t.Helper()
		var out event.Event
		_, err := s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
			e, err := event.New(clock, p.EventType(), task, p)
			out = e
			return []event.Event{e}, err
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ix.Sync(ctx, s); err != nil {
			t.Fatal(err)
		}
		return out
	}

	appendEv(taskX, event.TaskCreatedData{Title: "Task X"})
	appendEv("", event.ThreadSeenData{Harness: event.HarnessClaude, Session: "s-retro", Cwd: "/work/app", StartedAt: t10})
	// Retroactive segment written at wall time (now, > t1030).
	appendEv(taskX, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "s-retro", Retroactive: true, Via: event.ViaExplicit})
	// Later, user backdates a detach at 10:30 (written AFTER the retroactive segment).
	det := appendEv("", event.SegmentDetachedData{Harness: event.HarnessClaude, Session: "s-retro", At: &t1030})
	appendEv("", event.UsageReportedData{
		Harness: event.HarnessClaude, Session: "s-retro", Segment: det.ID, Model: "claude-opus-5-5",
		Input: 300, Output: 100,
	})

	// Usage keyed to the backdated detach must stay ad-hoc (NOT adopted back into taskX).
	rows, err := ix.UsageRows(ctx, UsageFilter{Harness: event.HarnessClaude, Session: "s-retro"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Task != "" || !rows[0].AdHoc || rows[0].Input != 300 {
		t.Fatalf("UsageRows = %+v; want 1 ad-hoc row with Task==\"\", Input=300", rows)
	}
}

func TestBackdatedSplitDoesNotDemoteLaterBranch(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	s := initTestStore(t, ctx, home, "laptop")
	ix, err := Open(ctx, Path(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	repo := "github.com/acme/app"
	taskA := taskid.New()
	taskB := taskid.New()
	taskC := taskid.New()
	t10 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1005 := time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)

	appendEv := func(task string, p event.Payload) {
		t.Helper()
		_, err := s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
			e, err := event.New(clock, p.EventType(), task, p)
			return []event.Event{e}, err
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ix.Sync(ctx, s); err != nil {
			t.Fatal(err)
		}
	}

	appendEv(taskA, event.TaskCreatedData{Title: "Task A"})
	appendEv(taskB, event.TaskCreatedData{Title: "Task B"})
	appendEv(taskC, event.TaskCreatedData{Title: "Task C"})
	appendEv("", event.ThreadSeenData{Harness: event.HarnessClaude, Session: "s-move", Cwd: "/work/app", StartedAt: t10, Repo: repo, Branch: "branch-a"})
	appendEv(taskA, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "s-move", Via: event.ViaExplicit})
	appendEv("", event.ThreadSeenData{Harness: event.HarnessClaude, Session: "s-move", Cwd: "/work/app", StartedAt: t10, Repo: repo, Branch: "branch-b"})
	appendEv(taskB, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "s-move", Via: event.ViaExplicit})

	// Backdate a split to t1005 (before branch-b was ever checked out) for taskC.
	appendEv(taskC, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "s-move", Via: event.ViaExplicit, At: &t1005})

	// branch-b must still resolve to taskB (NOT demoted to shared).
	cand, ok, err := ix.LatestOpenTaskByBranch(ctx, repo, "branch-b")
	if err != nil || !ok || cand.ID != taskB {
		t.Fatalf("LatestOpenTaskByBranch(branch-b) = %+v, %v, %v; want %s", cand, ok, err, taskB)
	}
}

func TestUsageRefreshFoldIsCommutative(t *testing.T) {
	ctx := context.Background()
	c := &corpus{t: t}
	c.add(laptop, 100, event.UsageReported, "", event.UsageReportedData{
		Harness: event.HarnessClaude, Session: "s-comm", Segment: "", Model: "claude-opus-5-5",
		Input: 1000, Output: 500, RuntimeMs: 2000,
	})
	c.add(desktop, 200, event.UsageReported, "", event.UsageReportedData{
		Harness: event.HarnessClaude, Session: "s-comm", Segment: "", Model: "claude-opus-5-5",
		Input: 1000, Output: 500, RuntimeMs: 2000,
	})

	ixInOrder := openTemp(t)
	applyEvents(t, ixInOrder, c.events)

	ixReversed := openTemp(t)
	applyEvents(t, ixReversed, []event.Event{c.events[1], c.events[0]})

	var hlc1, rep1, hlc2, rep2 string
	if err := ixInOrder.db.QueryRowContext(ctx, `SELECT hlc, reported_hlc FROM usage WHERE session = 's-comm'`).Scan(&hlc1, &rep1); err != nil {
		t.Fatal(err)
	}
	if err := ixReversed.db.QueryRowContext(ctx, `SELECT hlc, reported_hlc FROM usage WHERE session = 's-comm'`).Scan(&hlc2, &rep2); err != nil {
		t.Fatal(err)
	}
	if hlc1 != hlc2 || rep1 != rep2 || hlc1 != c.events[0].HLC || rep1 != c.events[1].HLC {
		t.Fatalf("in-order=(%s, %s), reversed=(%s, %s); want (%s, %s)", hlc1, rep1, hlc2, rep2, c.events[0].HLC, c.events[1].HLC)
	}
}
