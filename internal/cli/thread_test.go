package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/store"
)

func TestThreadDetachAndMoveAndThreeBucketCost(t *testing.T) {
	home := initHome(t)
	const (
		taskA = "01JDW8H2C5E9QK7M3T1V6R4XNA"
		taskB = "01JDW8H2C5E9QK7M3T1V6R4XNB"
	)
	costA := 2.00
	costUntasked := 1.00
	costDismissed := 0.50

	appendEvents(t, home,
		newEvent(t, taskA, event.TaskCreatedData{Title: "Task Alpha"}),
		newEvent(t, taskB, event.TaskCreatedData{Title: "Task Beta"}),
		newEvent(t, "", event.ThreadSeenData{
			Harness: "claude", Session: "s1", Cwd: "/work/app",
			StartedAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
			Repo:      "github.com/acme/app", Branch: "feat-a", Worktree: "/work/app",
		}),
		newEvent(t, taskA, event.SegmentStartedData{Harness: "claude", Session: "s1", Via: event.ViaBranch}),
	)
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	read, err := s.ReadAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var segAID string
	for _, e := range read.Events {
		if e.Type == event.SegmentStarted {
			segAID = e.ID
		}
	}
	if segAID == "" {
		t.Fatal("segment.started event not found")
	}
	appendEvents(t, home,
		newEvent(t, "", event.UsageReportedData{
			Harness: "claude", Session: "s1", Segment: segAID, Model: "claude-opus-5-5",
			Input: 1000, Output: 500, RuntimeMs: 10_000, CostUSD: &costA,
		}),
		// Untasked thread on repo/branch.
		newEvent(t, "", event.ThreadSeenData{
			Harness: "codex", Session: "s-untasked", Cwd: "/work/app",
			StartedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
			Repo:      "github.com/acme/app", Branch: "wip", Worktree: "/work/app",
		}),
		newEvent(t, "", event.UsageReportedData{
			Harness: "codex", Session: "s-untasked", Segment: "", Model: "gpt-5",
			Input: 800, Output: 100, RuntimeMs: 5_000, CostUSD: &costUntasked,
		}),
		// Dismissed thread (acknowledged ad-hoc).
		newEvent(t, "", event.ThreadSeenData{
			Harness: "claude", Session: "s-dismissed", Cwd: "/work/app",
			StartedAt: time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC),
			Repo:      "github.com/acme/app", Branch: "scratch", Worktree: "/work/app",
		}),
		newEvent(t, "", event.ThreadDismissedData{Harness: "claude", Session: "s-dismissed"}),
		newEvent(t, "", event.UsageReportedData{
			Harness: "claude", Session: "s-dismissed", Segment: "", Model: "claude-opus-5-5",
			Input: 400, Output: 100, RuntimeMs: 2_000, CostUSD: &costDismissed,
		}),
	)

	// 1. Initial 3-bucket cost reconciliation: tasks $2.00 + untasked $1.00 + ad-hoc $0.50 = $3.50.
	rep := decodeJSON[costReportJSON](t, mustRun(t, home, "cost", "--json"))
	if *rep.Total.CostUSD != 3.50 || *rep.Buckets.Tasks.CostUSD != 2.00 ||
		*rep.Buckets.Untasked.CostUSD != 1.00 || *rep.Buckets.AdHoc.CostUSD != 0.50 {
		t.Fatalf("initial buckets = %+v, total = %+v", rep.Buckets, rep.Total)
	}
	if len(rep.Untasked) != 1 || rep.Untasked[0].Repo != "github.com/acme/app" || rep.Untasked[0].Branch != "wip" {
		t.Fatalf("untasked = %+v", rep.Untasked)
	}
	if rep.AdHoc.Threads != 1 || *rep.AdHoc.CostUSD != 0.50 {
		t.Fatalf("ad_hoc = %+v", rep.AdHoc)
	}

	// 2. `skein thread move s1 <taskB> --json` moves segment & preserves harness cost_usd.
	moveOut := mustRun(t, home, "thread", "move", "s1", taskB, "--json")
	moved := decodeJSON[struct {
		Changed    bool     `json:"changed"`
		Reassigned []string `json:"reassigned"`
		Task       *struct {
			ID string `json:"id"`
		} `json:"task"`
	}](t, moveOut)
	if !moved.Changed || len(moved.Reassigned) != 1 || moved.Reassigned[0] != segAID || moved.Task == nil || moved.Task.ID != taskB {
		t.Fatalf("thread move = %+v", moved)
	}
	rep = decodeJSON[costReportJSON](t, mustRun(t, home, "cost", "--json"))
	if len(rep.Tasks) != 1 || rep.Tasks[0].ID != taskB || *rep.Tasks[0].CostUSD != 2.00 {
		t.Fatalf("after move to taskB, tasks = %+v", rep.Tasks)
	}

	// 3. `skein thread detach s1 --json` detaches s1 (idempotent on second call).
	detOut := mustRun(t, home, "thread", "detach", "s1", "--json")
	det := decodeJSON[struct {
		Detached bool `json:"detached"`
		Previous *struct {
			ID string `json:"id"`
		} `json:"previous"`
	}](t, detOut)
	if !det.Detached || det.Previous == nil || det.Previous.ID != taskB {
		t.Fatalf("thread detach = %+v", det)
	}
	detAgain := decodeJSON[struct {
		Detached bool `json:"detached"`
	}](t, mustRun(t, home, "thread", "detach", "s1", "--json"))
	if detAgain.Detached {
		t.Fatalf("second thread detach should be idempotent")
	}

	// 4. `skein thread move s1 --untasked --json` reassigns segA to ad-hoc, preserving cost_usd.
	unOut := mustRun(t, home, "thread", "move", "s1", "--untasked", "--json")
	un := decodeJSON[struct {
		Changed    bool     `json:"changed"`
		Reassigned []string `json:"reassigned"`
	}](t, unOut)
	if !un.Changed || len(un.Reassigned) != 1 || un.Reassigned[0] != segAID {
		t.Fatalf("thread move --untasked = %+v", un)
	}

	// Now: tasks $0, untasked $1.00, ad-hoc $2.50 ($2.00 + $0.50), total $3.50 (100% reconciled!).
	rep = decodeJSON[costReportJSON](t, mustRun(t, home, "cost", "--json"))
	if rep.Buckets.Tasks.CostUSD != nil || *rep.Buckets.Untasked.CostUSD != 1.00 ||
		*rep.Buckets.AdHoc.CostUSD != 2.50 || *rep.Total.CostUSD != 3.50 || rep.AdHoc.Threads != 2 {
		t.Fatalf("after move --untasked, buckets = %+v, ad_hoc = %+v, total = %+v", rep.Buckets, rep.AdHoc, rep.Total)
	}
	out := mustRun(t, home, "cost")
	for _, want := range []string{"github.com/acme/app · wip", "(ad-hoc)", "2 threads", "tasks", "untasked", "ad-hoc", "total", "$3.50", "100%"} {
		if !strings.Contains(out, want) {
			t.Errorf("cost output lacks %q:\n%s", want, out)
		}
	}

	// 5. Re-attaching a detached thread via `skein inbox attach` to a task whose
	//    previous segment was retroactive must write a new segment (not no-op).
	mustRun(t, home, "inbox", "attach", "s-untasked", taskA)
	mustRun(t, home, "thread", "detach", "s-untasked")
	reattach := decodeJSON[struct {
		Changed bool `json:"changed"`
	}](t, mustRun(t, home, "inbox", "attach", "s-untasked", taskA, "--json"))
	if !reattach.Changed {
		t.Fatalf("inbox attach after detach no-oped; want Changed=true")
	}
}
