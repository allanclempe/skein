package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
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

func TestThreadTurnsAndSplitLocalAndRemote(t *testing.T) {
	home := initHome(t)
	const (
		taskA = "01JDW8H2C5E9QK7M3T1V6R4XNA"
		taskB = "01JDW8H2C5E9QK7M3T1V6R4XNB"
	)

	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
	t4 := time.Date(2026, 12, 1, 10, 20, 0, 0, time.UTC)
	t5 := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)
	t6 := time.Date(2026, 12, 1, 10, 35, 0, 0, time.UTC)

	transcriptDir := filepath.Join(t.TempDir(), "projects", "-work-app")
	if err := os.MkdirAll(transcriptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(transcriptDir, "sess-local.jsonl")
	records := []map[string]any{
		{
			"type": "user", "sessionId": "sess-local", "uuid": "u1",
			"timestamp": t1.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "feat-a",
			"message": map[string]any{"content": "start task alpha"},
		},
		{
			"type": "assistant", "sessionId": "sess-local", "uuid": "a1", "requestId": "r1",
			"timestamp": t2.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "feat-a",
			"message": map[string]any{
				"id": "m1", "model": "claude-opus-5-5",
				"usage": map[string]any{"input_tokens": 100, "output_tokens": 50},
			},
		},
		{
			"type": "user", "sessionId": "sess-local", "uuid": "u2",
			"timestamp": t3.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "feat-b",
			"message": map[string]any{"content": "switch to task beta"},
		},
		{
			"type": "assistant", "sessionId": "sess-local", "uuid": "a2", "requestId": "r2",
			"timestamp": t4.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "feat-b",
			"message": map[string]any{
				"id": "m2", "model": "claude-opus-5-5",
				"usage": map[string]any{"input_tokens": 250, "output_tokens": 120},
			},
		},
		{
			"type": "user", "sessionId": "sess-local", "uuid": "u3",
			"timestamp": t5.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "main",
			"message": map[string]any{"content": "quick ad-hoc question"},
		},
		{
			"type": "assistant", "sessionId": "sess-local", "uuid": "a3", "requestId": "r3",
			"timestamp": t6.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "main",
			"message": map[string]any{
				"id": "m3", "model": "claude-opus-5-5",
				"usage": map[string]any{"input_tokens": 40, "output_tokens": 20},
			},
		},
	}
	var raw []byte
	for _, rec := range records {
		b, _ := json.Marshal(rec)
		raw = append(raw, b...)
		raw = append(raw, '\n')
	}
	if err := os.WriteFile(transcriptPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	segA := newEvent(t, taskA, event.SegmentStartedData{
		Harness: event.HarnessClaude, Session: "sess-local", Via: event.ViaExplicit, At: &t1,
	})
	appendEvents(t, home,
		newEvent(t, taskA, event.TaskCreatedData{Title: "Task Alpha"}),
		newEvent(t, taskB, event.TaskCreatedData{Title: "Task Beta"}),
		newEvent(t, "", event.ThreadSeenData{
			Harness: event.HarnessClaude, Session: "sess-local", Cwd: "/work/app",
			StartedAt: t1, Branch: "feat-a", Path: transcriptPath, Repo: "github.com/acme/app",
		}),
		segA,
		newEvent(t, "", event.UsageReportedData{
			Harness: event.HarnessClaude, Session: "sess-local", Segment: segA.ID,
			Model: "claude-opus-5-5", Input: 390, Output: 190,
		}),
	)

	// 1. `skein thread turns sess-local --json` lists all 3 turns with timestamps.
	turnsOut := decodeJSON[struct {
		SplitPending bool `json:"split_pending"`
		Turns        []struct {
			Number int       `json:"number"`
			At     time.Time `json:"at"`
			TaskID string    `json:"task_id"`
			Branch string    `json:"branch"`
			Prompt string    `json:"prompt"`
		} `json:"turns"`
	}](t, mustRun(t, home, "thread", "turns", "sess-local", "--json"))
	if turnsOut.SplitPending || len(turnsOut.Turns) != 3 {
		t.Fatalf("turns = %+v; want 3 turns, split_pending=false", turnsOut)
	}
	if turnsOut.Turns[0].Prompt != "start task alpha" || turnsOut.Turns[1].Branch != "feat-b" || turnsOut.Turns[0].TaskID != taskA {
		t.Fatalf("unexpected turns content: %+v", turnsOut.Turns)
	}

	// 2. Local turn-based split at turn 2 -> taskB immediately re-partitions usage.
	splitLocal := decodeJSON[struct {
		Repartitioned bool `json:"repartitioned"`
		SplitPending  bool `json:"split_pending"`
		Task          *struct {
			ID string `json:"id"`
		} `json:"task"`
	}](t, mustRun(t, home, "thread", "split", "sess-local", "--at", "2", taskB, "--json"))
	if !splitLocal.Repartitioned || splitLocal.SplitPending || splitLocal.Task == nil || splitLocal.Task.ID != taskB {
		t.Fatalf("local split = %+v", splitLocal)
	}

	// 3. Local timestamp-based split at t5 -> --untasked moves turn 3 to ad-hoc.
	splitDetach := decodeJSON[struct {
		Untasked      bool `json:"untasked"`
		Repartitioned bool `json:"repartitioned"`
		SplitPending  bool `json:"split_pending"`
	}](t, mustRun(t, home, "thread", "split", "sess-local", "--at", t5.Format(time.RFC3339), "--untasked", "--json"))
	if !splitDetach.Untasked || !splitDetach.Repartitioned || splitDetach.SplitPending {
		t.Fatalf("local detach split = %+v", splitDetach)
	}

	// Verify Task Alpha now has 100 input tokens, Task Beta has 250 input tokens.
	showA := decodeJSON[struct {
		Usage []struct {
			Input int64 `json:"input"`
		} `json:"usage"`
	}](t, mustRun(t, home, "show", taskA, "--json"))
	showB := decodeJSON[struct {
		Usage []struct {
			Input int64 `json:"input"`
		} `json:"usage"`
	}](t, mustRun(t, home, "show", taskB, "--json"))
	if len(showA.Usage) != 1 || showA.Usage[0].Input != 100 {
		t.Fatalf("Task Alpha usage after split = %+v; want Input=100", showA.Usage)
	}
	if len(showB.Usage) != 1 || showB.Usage[0].Input != 250 {
		t.Fatalf("Task Beta usage after split = %+v; want Input=250", showB.Usage)
	}

	// 4. Remote thread (transcript owned by another device, not on disk here):
	//    timestamp split marks split_pending=true and shows in `skein show`.
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	remoteClock := hlc.New("desktop-remote")
	segR, _ := event.New(remoteClock, event.SegmentStarted, taskA, event.SegmentStartedData{
		Harness: event.HarnessClaude, Session: "sess-remote", Via: event.ViaExplicit, At: &t1,
	})
	seenR, _ := event.New(remoteClock, event.ThreadSeen, "", event.ThreadSeenData{
		Harness: event.HarnessClaude, Session: "sess-remote", Cwd: "/remote/app",
		StartedAt: t1, Path: "/nonexistent/remote/sess-remote.jsonl",
	})
	usageR, _ := event.New(remoteClock, event.UsageReported, "", event.UsageReportedData{
		Harness: event.HarnessClaude, Session: "sess-remote", Segment: segR.ID,
		Model: "claude-opus-5-5", Input: 500, Output: 200,
	})
	if _, err := s.AppendEvents(context.Background(), []event.Event{seenR, segR, usageR}); err != nil {
		t.Fatal(err)
	}

	splitRemote := decodeJSON[struct {
		Repartitioned bool   `json:"repartitioned"`
		SplitPending  bool   `json:"split_pending"`
		Device        string `json:"device"`
	}](t, mustRun(t, home, "thread", "split", "sess-remote", "--at", t3.Format(time.RFC3339), taskB, "--json"))
	if splitRemote.Repartitioned || !splitRemote.SplitPending {
		t.Fatalf("remote split = %+v; want repartitioned=false, split_pending=true", splitRemote)
	}
	showRemoteText := mustRun(t, home, "show", taskB)
	if !strings.Contains(showRemoteText, "split pending") {
		t.Errorf("skein show output lacks 'split pending':\n%s", showRemoteText)
	}
}
