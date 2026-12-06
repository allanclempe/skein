package index

import (
	"context"
	"fmt"
	"testing"

	"github.com/allanclempe/skein/internal/event"
)

const taskE = "01JDW8H2C5E9QK7M3T1V6R4XNE"

// resolveCorpus: threads on branches and worktrees of one repo, on two
// devices, with segments on open and closed tasks.
func resolveCorpus(t *testing.T) []event.Event {
	c := &corpus{t: t}
	gh := "github.com/acme/app"
	seen := func(device string, ms int64, session, branch, worktree string) {
		c.add(device, ms, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: session, Cwd: worktree, StartedAt: started,
			Branch: branch, Repo: gh, Worktree: worktree,
		})
	}
	segment := func(ms int64, task, session string) event.Event {
		return c.add(laptop, ms, event.SegmentStarted, task, event.SegmentStartedData{Harness: "claude", Session: session})
	}
	for i, id := range []string{taskA, taskB, taskC, taskD} {
		c.add(laptop, int64(10+i), event.TaskCreated, id, event.TaskCreatedData{Title: "task " + id[25:]})
	}

	// feature-x: s1 on A (older), s2 on B (newer), s3 on C (newest, closed).
	seen(laptop, 100, "s1", "feature-x", "/work/app")
	segment(110, taskA, "s1")
	seen(desktop, 120, "s2", "feature-x", "/home/me/app")
	segment(130, taskB, "s2")
	seen(laptop, 140, "s3", "feature-x", "/work/app")
	segment(150, taskC, "s3")
	c.add(laptop, 160, event.TaskClosed, taskC, nil)

	// A gets newer activity through usage of its segment, so it overtakes B.
	seg := segment(170, taskA, "s4")
	seen(laptop, 165, "s4", "feature-y", "/work/app-y")
	c.add(laptop, 300, event.UsageReported, "", event.UsageReportedData{
		Harness: "claude", Session: "s4", Segment: seg.ID, Model: "opus", Input: 1, RuntimeMs: 1,
	})

	// s5 moved from D to E: only its latest segment (E) maps its branch.
	seen(laptop, 180, "s5", "feature-z", "/work/app-z")
	segment(190, taskD, "s5")
	segment(200, taskE, "s5")

	// Tickets: BLA-7 bare on D, linear on A; OPS-1 jira on B.
	c.add(laptop, 210, event.TicketLinked, taskD, event.TicketLinkedData{Key: "BLA-7"})
	c.add(laptop, 220, event.TicketLinked, taskA, event.TicketLinkedData{Provider: "linear", Key: "BLA-7"})
	c.add(laptop, 230, event.TicketLinked, taskB, event.TicketLinkedData{Provider: "jira", Key: "OPS-1"})
	c.add(laptop, 240, event.SummaryWritten, "", event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "older"})
	c.add(laptop, 250, event.SummaryWritten, "", event.SummaryWrittenData{Harness: "claude", Session: "s4", Text: "newer"})
	return c.events
}

func TestResolutionLookups(t *testing.T) {
	ix := openTemp(t)
	applyEvents(t, ix, resolveCorpus(t))
	ctx := context.Background()
	gh := "github.com/acme/app"

	if task, ok, err := ix.SessionCurrentTask(ctx, "claude", "s3"); err != nil || !ok || task.ID != taskC || !task.Closed {
		t.Errorf("SessionCurrentTask(s3) = %+v, %v, %v", task, ok, err)
	}
	if task, ok, err := ix.SessionCurrentTask(ctx, "claude", "s5"); err != nil || !ok || task.ID != taskE || task.Closed {
		t.Errorf("SessionCurrentTask(s5) = %+v, %v, %v", task, ok, err)
	}
	if _, ok, err := ix.SessionCurrentTask(ctx, "claude", "nope"); err != nil || ok {
		t.Errorf("SessionCurrentTask(nope) = %v, %v", ok, err)
	}

	for _, tc := range []struct {
		repo, branch, want string
	}{
		// feature-x has 3 distinct effective tasks (A, B, C) -> auto-demoted to shared.
		{gh, "feature-x", ""},
		// feature-y has only task A -> binds to A.
		{gh, "feature-y", taskA},
		// feature-z has 2 distinct effective tasks (D, E) -> auto-demoted to shared.
		{gh, "feature-z", ""},
		{gh, "feature-q", ""},
		{"github.com/acme/other", "feature-y", ""},
		{gh, "", ""},
	} {
		got, ok, err := ix.LatestOpenTaskByBranch(ctx, tc.repo, tc.branch)
		if err != nil || ok != (tc.want != "") || got.ID != tc.want {
			t.Errorf("LatestOpenTaskByBranch(%q, %q) = %+v, %v, %v; want %q", tc.repo, tc.branch, got, ok, err, tc.want)
		}
	}
	if got, _, _ := ix.LatestOpenTaskByBranch(ctx, gh, "feature-y"); got.Activity == "" || got.Title != "task A" {
		t.Errorf("candidate = %+v", got)
	}

	for _, tc := range []struct {
		device, worktree, want string
	}{
		{laptop, "/work/app", taskA},     // s1 (A) and s3 (C, closed)
		{laptop, "/home/me/app", ""},     // B's worktree is on the desktop
		{desktop, "/home/me/app", taskB}, // there it is
		{laptop, "", ""},
	} {
		got, ok, err := ix.LatestOpenTaskByWorktree(ctx, tc.device, tc.worktree)
		if err != nil || ok != (tc.want != "") || got.ID != tc.want {
			t.Errorf("LatestOpenTaskByWorktree(%q, %q) = %+v, %v, %v; want %q", tc.device, tc.worktree, got, ok, err, tc.want)
		}
	}

	for _, tc := range []struct {
		provider, key string
		want          []string
	}{
		{"linear", "BLA-7", []string{taskA, taskD}}, // A's activity is newer; D's bare link matches
		{"linear", "bla-7", []string{taskA, taskD}},
		{"jira", "BLA-7", []string{taskD}},
		{"jira", "OPS-1", []string{taskB}},
		{"linear", "OPS-1", nil},
		{"", "OPS-1", []string{taskB}},
	} {
		found, err := ix.TasksByTicketKey(ctx, tc.provider, tc.key)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range found {
			got = append(got, c.ID)
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("TasksByTicketKey(%q, %q) = %v, want %v", tc.provider, tc.key, got, tc.want)
		}
	}
}

func TestTaskContextSummary(t *testing.T) {
	ix := openTemp(t)
	applyEvents(t, ix, resolveCorpus(t))
	ctx := context.Background()

	c, ok, err := ix.TaskContextSummary(ctx, taskA)
	if err != nil || !ok {
		t.Fatalf("TaskContextSummary(A) = %v, %v", ok, err)
	}
	if c.Title != "task A" || c.Threads != 2 || len(c.Tickets) != 1 || c.Tickets[0].Key != "BLA-7" ||
		c.Summary == nil || c.Summary.Text != "newer" || c.Activity == "" {
		t.Errorf("TaskContextSummary(A) = %+v", c)
	}
	if c, ok, err := ix.TaskContextSummary(ctx, taskE); err != nil || !ok || c.Title != "" || c.Summary != nil || c.Threads != 1 {
		t.Errorf("TaskContextSummary(E) = %+v, %v, %v", c, ok, err)
	}
	if _, ok, err := ix.TaskContextSummary(ctx, "01JDW8H2C5E9QK7M3T1V6R4XNZ"); err != nil || ok {
		t.Errorf("TaskContextSummary(unknown) = %v, %v", ok, err)
	}
}
