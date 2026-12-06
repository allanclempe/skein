package index

import (
	"context"
	"testing"

	"github.com/allanclempe/skein/internal/event"
)

func TestBranchAttributionHardening(t *testing.T) {
	ctx := context.Background()
	gh := "github.com/acme/app"

	t.Run("direct segments only — never transitive via branch", func(t *testing.T) {
		ix := openTemp(t)
		c := &corpus{t: t}
		c.add(laptop, 10, event.TaskCreated, taskA, event.TaskCreatedData{Title: "Task A"})
		c.add(laptop, 20, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s-via-branch", Cwd: "/work/app", StartedAt: started,
			Branch: "feat-only-branch", Repo: gh, Worktree: "/work/app",
		})
		c.add(laptop, 30, event.SegmentStarted, taskA, event.SegmentStartedData{
			Harness: "claude", Session: "s-via-branch", Via: event.ViaBranch,
		})
		applyEvents(t, ix, c.events)

		if got, ok, err := ix.LatestOpenTaskByBranch(ctx, gh, "feat-only-branch"); err != nil || ok {
			t.Fatalf("via:branch segment bound branch: %+v, %v, %v", got, ok, err)
		}

		// Direct segment (explicit, triage, ticket, pr, or legacy "") binds the branch.
		for i, via := range []string{event.ViaExplicit, event.ViaTriage, event.ViaTicket, event.ViaPR, ""} {
			branch := "feat-direct-" + via
			sess := "s-direct-" + via
			c2 := &corpus{t: t}
			c2.add(laptop, int64(100+i*10), event.ThreadSeen, "", event.ThreadSeenData{
				Harness: "claude", Session: sess, Cwd: "/work/app", StartedAt: started,
				Branch: branch, Repo: gh, Worktree: "/work/app",
			})
			c2.add(laptop, int64(105+i*10), event.SegmentStarted, taskA, event.SegmentStartedData{
				Harness: "claude", Session: sess, Via: via,
			})
			applyEvents(t, ix, c2.events)
			if got, ok, err := ix.LatestOpenTaskByBranch(ctx, gh, branch); err != nil || !ok || got.ID != taskA {
				t.Errorf("via=%q: LatestOpenTaskByBranch = %+v, %v, %v; want %s", via, got, ok, err, taskA)
			}
		}
	})

	t.Run("auto-demote branch with 2+ distinct effective tasks and un-demote on reassignment", func(t *testing.T) {
		ix := openTemp(t)
		c := &corpus{t: t}
		c.add(laptop, 10, event.TaskCreated, taskA, event.TaskCreatedData{Title: "Task A"})
		c.add(laptop, 11, event.TaskCreated, taskB, event.TaskCreatedData{Title: "Task B"})
		c.add(laptop, 20, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s1", Cwd: "/work/app", StartedAt: started,
			Branch: "wip", Repo: gh, Worktree: "/work/app",
		})
		c.add(laptop, 21, event.SegmentStarted, taskA, event.SegmentStartedData{
			Harness: "claude", Session: "s1", Via: event.ViaExplicit,
		})
		c.add(laptop, 30, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s2", Cwd: "/work/app", StartedAt: started,
			Branch: "wip", Repo: gh, Worktree: "/work/app",
		})
		seg2 := c.add(laptop, 31, event.SegmentStarted, taskB, event.SegmentStartedData{
			Harness: "claude", Session: "s2", Via: event.ViaExplicit,
		})
		applyEvents(t, ix, c.events)

		if got, ok, err := ix.LatestOpenTaskByBranch(ctx, gh, "wip"); err != nil || ok {
			t.Fatalf("wip with 2 tasks should be demoted, got %+v, %v, %v", got, ok, err)
		}

		// Moving s2 to main must NOT un-demote wip (permanent auto-demotion).
		cMove := &corpus{t: t}
		cMove.add(laptop, 35, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s2", Cwd: "/work/app", StartedAt: started,
			Branch: "main", Repo: gh, Worktree: "/work/app",
		})
		applyEvents(t, ix, cMove.events)
		if got, ok, err := ix.LatestOpenTaskByBranch(ctx, gh, "wip"); err != nil || ok {
			t.Fatalf("wip should remain permanently demoted after s2 moved to main, got %+v, %v, %v", got, ok, err)
		}

		// Reassigning seg2 from taskB to taskA leaves only 1 distinct effective task -> branch binds again.
		c2 := &corpus{t: t}
		c2.add(laptop, 40, event.SegmentReassigned, "", event.SegmentReassignedData{Segment: seg2.ID, To: taskA})
		applyEvents(t, ix, c2.events)

		if got, ok, err := ix.LatestOpenTaskByBranch(ctx, gh, "wip"); err != nil || !ok || got.ID != taskA {
			t.Fatalf("after reassigning seg2 to taskA, got %+v, %v, %v; want %s", got, ok, err, taskA)
		}

		// A single session working on taskA on feat-one, then moving to feat-two
		// and switching to taskB, must NOT demote feat-one or feat-two.
		cMulti := &corpus{t: t}
		cMulti.add(laptop, 50, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s-multi", Cwd: "/work/app", StartedAt: started,
			Branch: "feat-one", Repo: gh, Worktree: "/work/app",
		})
		cMulti.add(laptop, 51, event.SegmentStarted, taskA, event.SegmentStartedData{
			Harness: "claude", Session: "s-multi", Via: event.ViaExplicit,
		})
		cMulti.add(laptop, 52, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s-multi", Cwd: "/work/app", StartedAt: started,
			Branch: "feat-two", Repo: gh, Worktree: "/work/app",
		})
		cMulti.add(laptop, 53, event.SegmentStarted, taskB, event.SegmentStartedData{
			Harness: "claude", Session: "s-multi", Via: event.ViaExplicit,
		})
		applyEvents(t, ix, cMulti.events)
		if got, ok, err := ix.LatestOpenTaskByBranch(ctx, gh, "feat-two"); err != nil || !ok || got.ID != taskB {
			t.Fatalf("feat-two should not be demoted by earlier segment on feat-one: %+v, %v, %v", got, ok, err)
		}
	})

	t.Run("done (PR-merged) task stops binding by branch", func(t *testing.T) {
		ix := openTemp(t)
		c := &corpus{t: t}
		c.add(laptop, 10, event.TaskCreated, taskA, event.TaskCreatedData{Title: "Merged PR task"})
		c.add(laptop, 20, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s1", Cwd: "/work/app", StartedAt: started,
			Branch: "feat-merged", Repo: gh, Worktree: "/work/app",
		})
		c.add(laptop, 21, event.SegmentStarted, taskA, event.SegmentStartedData{
			Harness: "claude", Session: "s1", Via: event.ViaExplicit,
		})
		c.add(laptop, 30, event.PRLinked, taskA, event.PRLinkedData{Provider: "github", Repo: gh, Number: 10})
		c.add(laptop, 31, event.PRRefreshed, taskA, event.PRRefreshedData{Provider: "github", Repo: gh, Number: 10, State: event.PRMerged})
		applyEvents(t, ix, c.events)

		if got, ok, err := ix.LatestOpenTaskByBranch(ctx, gh, "feat-merged"); err != nil || ok {
			t.Fatalf("done task should not bind by branch: %+v, %v, %v", got, ok, err)
		}
	})
}

func TestSegmentDetachedAndReassignedFold(t *testing.T) {
	ctx := context.Background()
	ix := openTemp(t)
	cost := 2.50
	c := &corpus{t: t}
	c.add(laptop, 10, event.TaskCreated, taskA, event.TaskCreatedData{Title: "Alpha"})
	c.add(laptop, 11, event.TaskCreated, taskB, event.TaskCreatedData{Title: "Beta"})
	c.add(laptop, 20, event.ThreadSeen, "", event.ThreadSeenData{
		Harness: "claude", Session: "s1", Cwd: "/work/app", StartedAt: started,
		Branch: "feat-a", Repo: "github.com/acme/app", Worktree: "/work/app",
	})
	seg1 := c.add(laptop, 30, event.SegmentStarted, taskA, event.SegmentStartedData{
		Harness: "claude", Session: "s1", Via: event.ViaBranch,
	})
	c.add(laptop, 40, event.UsageReported, "", event.UsageReportedData{
		Harness: "claude", Session: "s1", Segment: seg1.ID, Model: "claude-opus-5-5",
		Input: 1000, Output: 500, RuntimeMs: 5000, CostUSD: &cost,
	})
	c.add(laptop, 45, event.SummaryWritten, "", event.SummaryWrittenData{
		Harness: "claude", Session: "s1", Text: "investigated billing bug",
	})
	applyEvents(t, ix, c.events)

	// Reassign seg1 from taskA to taskB (out-of-order LWW check: later HLC wins).
	c2 := &corpus{t: t}
	c2.add(desktop, 60, event.SegmentReassigned, "", event.SegmentReassignedData{Segment: seg1.ID, To: taskB})
	c2.add(laptop, 50, event.SegmentReassigned, "", event.SegmentReassignedData{Segment: seg1.ID, To: ""})
	applyEvents(t, ix, c2.events)

	// Effective task is taskB (HLC 60 > 50), cost_usd preserved, FTS moved to taskB.
	st, err := ix.SessionState(ctx, "claude", "s1")
	if err != nil || !st.HasTask || st.Detached || st.Task.ID != taskB {
		t.Fatalf("SessionState after LWW reassign = %+v, %v", st, err)
	}
	rows, err := ix.UsageRows(ctx, UsageFilter{Task: taskB})
	if err != nil || len(rows) != 1 || rows[0].CostUSD == nil || *rows[0].CostUSD != cost || rows[0].AdHoc {
		t.Fatalf("UsageRows(taskB) = %+v, %v", rows, err)
	}
	if rowsA, err := ix.UsageRows(ctx, UsageFilter{Task: taskA}); err != nil || len(rowsA) != 0 {
		t.Fatalf("UsageRows(taskA) = %+v, %v", rowsA, err)
	}
	hits, err := ix.Search(ctx, "billing", 10)
	if err != nil || len(hits) != 1 || hits[0].Task != taskB {
		t.Fatalf("Search(billing) = %+v, %v; want taskB", hits, err)
	}

	// Reassign seg1 to "" (acknowledged ad-hoc).
	c3 := &corpus{t: t}
	c3.add(laptop, 70, event.SegmentReassigned, "", event.SegmentReassignedData{Segment: seg1.ID, To: ""})
	applyEvents(t, ix, c3.events)

	st, err = ix.SessionState(ctx, "claude", "s1")
	if err != nil || st.HasTask || !st.Detached {
		t.Fatalf("SessionState after reassign to untasked = %+v, %v", st, err)
	}
	rows, err = ix.UsageRows(ctx, UsageFilter{})
	if err != nil || len(rows) != 1 || rows[0].Task != "" || !rows[0].AdHoc || rows[0].CostUSD == nil || *rows[0].CostUSD != cost {
		t.Fatalf("UsageRows after reassign to untasked = %+v, %v", rows, err)
	}
	if unattached, err := ix.UnattachedThreads(ctx); err != nil || len(unattached) != 0 {
		t.Fatalf("reassigned-untasked thread should not appear in UnattachedThreads: %+v, %v", unattached, err)
	}

	// Detach a fresh thread with segment.detached and verify boundaries + state.
	c4 := &corpus{t: t}
	c4.add(laptop, 80, event.ThreadSeen, "", event.ThreadSeenData{
		Harness: "claude", Session: "s2", Cwd: "/work/app", StartedAt: started,
		Branch: "feat-b", Repo: "github.com/acme/app", Worktree: "/work/app",
	})
	seg2 := c4.add(laptop, 85, event.SegmentStarted, taskA, event.SegmentStartedData{
		Harness: "claude", Session: "s2", Retroactive: true, Via: event.ViaBranch,
	})
	det2 := c4.add(laptop, 90, event.SegmentDetached, "", event.SegmentDetachedData{Harness: "claude", Session: "s2"})
	// Pre-attach usage (segment: "") stays adopted by seg2 on taskA.
	c4.add(laptop, 92, event.UsageReported, "", event.UsageReportedData{
		Harness: "claude", Session: "s2", Segment: "", Model: "claude-opus-5-5", Input: 300,
	})
	// Post-detach usage (segment: det2.ID) lands in AdHoc, NOT adopted by seg2!
	c4.add(laptop, 95, event.UsageReported, "", event.UsageReportedData{
		Harness: "claude", Session: "s2", Segment: det2.ID, Model: "claude-opus-5-5", Input: 500,
	})
	applyEvents(t, ix, c4.events)

	st2, err := ix.SessionState(ctx, "claude", "s2")
	if err != nil || st2.HasTask || !st2.Detached {
		t.Fatalf("SessionState(s2) after detach = %+v, %v", st2, err)
	}
	bounds, err := ix.ThreadSegmentBoundaries(ctx, "claude", "s2")
	if err != nil || len(bounds) != 2 || bounds[0].ID != seg2.ID || bounds[1].ID != det2.ID {
		t.Fatalf("ThreadSegmentBoundaries(s2) = %+v, %v", bounds, err)
	}
	rows2, err := ix.UsageRows(ctx, UsageFilter{Harness: "claude", Session: "s2"})
	if err != nil || len(rows2) != 2 {
		t.Fatalf("UsageRows(s2) = %+v, %v; want 2 rows (ad-hoc + taskA)", rows2, err)
	}
	if rows2[0].Task != "" || !rows2[0].AdHoc || rows2[0].Input != 500 {
		t.Fatalf("post-detach row = %+v; want Task='', AdHoc=true, Input=500", rows2[0])
	}
	if rows2[1].Task != taskA || rows2[1].AdHoc || rows2[1].Input != 300 {
		t.Fatalf("pre-attach retroactive row = %+v; want Task=%s, AdHoc=false, Input=300", rows2[1], taskA)
	}

	// Re-attaching s2 to taskB with a later retroactive segment (hlc > det2.hlc)
	// adopts the detached-period usage (det2.ID) onto taskB!
	c4b := &corpus{t: t}
	c4b.add(laptop, 98, event.SegmentStarted, taskB, event.SegmentStartedData{
		Harness: "claude", Session: "s2", Retroactive: true, Via: event.ViaExplicit,
	})
	applyEvents(t, ix, c4b.events)
	rows2b, err := ix.UsageRows(ctx, UsageFilter{Harness: "claude", Session: "s2"})
	if err != nil || len(rows2b) != 1 || rows2b[0].Task != taskB || rows2b[0].AdHoc || rows2b[0].Input != 800 {
		t.Fatalf("UsageRows(s2) after later retroactive re-attach = %+v, %v; want Task=%s Input=800", rows2b, err, taskB)
	}

	// Reassigning a retroactive segment to "" (--segment --untasked without detach)
	// must classify its adopted "" usage as AdHoc (not untasked or older task).
	c5 := &corpus{t: t}
	c5.add(laptop, 100, event.ThreadSeen, "", event.ThreadSeenData{
		Harness: "claude", Session: "s3", Cwd: "/work/app", StartedAt: started,
		Branch: "feat-c", Repo: "github.com/acme/app", Worktree: "/work/app",
	})
	c5.add(laptop, 105, event.SegmentStarted, taskA, event.SegmentStartedData{
		Harness: "claude", Session: "s3", Retroactive: true, Via: event.ViaTriage,
	})
	seg3b := c5.add(laptop, 110, event.SegmentStarted, taskB, event.SegmentStartedData{
		Harness: "claude", Session: "s3", Retroactive: true, Via: event.ViaTriage,
	})
	c5.add(laptop, 115, event.UsageReported, "", event.UsageReportedData{
		Harness: "claude", Session: "s3", Segment: "", Model: "claude-opus-5-5", Input: 700,
	})
	c5.add(laptop, 120, event.SegmentReassigned, "", event.SegmentReassignedData{Segment: seg3b.ID, To: ""})
	applyEvents(t, ix, c5.events)

	rows3, err := ix.UsageRows(ctx, UsageFilter{Harness: "claude", Session: "s3"})
	if err != nil || len(rows3) != 1 || rows3[0].Task != "" || !rows3[0].AdHoc || rows3[0].Input != 700 {
		t.Fatalf("UsageRows(s3) after retroactive segment reassigned to '' = %+v, %v; want AdHoc=true", rows3, err)
	}
}
