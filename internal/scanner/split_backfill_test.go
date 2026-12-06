package scanner_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/scanner"
	"github.com/allanclempe/skein/internal/scanner/claude"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

func writeClaudeTranscript(t *testing.T, dir, sessionID string, lines []map[string]any) string {
	t.Helper()
	projDir := filepath.Join(dir, "-work-app")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(projDir, sessionID+".jsonl")
	var data []byte
	for _, l := range lines {
		raw, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, raw...)
		data = append(data, '\n')
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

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

func TestSegmentsHashTriggersRepartitionOfUnchangedTranscript(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	s := initTestStore(t, ctx, home, "laptop")
	ix, err := index.Open(ctx, index.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 1, 10, 10, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 1, 10, 20, 0, 0, time.UTC)
	t4 := time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)

	root := t.TempDir()
	writeClaudeTranscript(t, root, "sess-split", []map[string]any{
		{
			"type": "user", "sessionId": "sess-split", "uuid": "u1",
			"timestamp": t1.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "main",
			"message": map[string]any{"content": "first task work"},
		},
		{
			"type": "assistant", "sessionId": "sess-split", "uuid": "a1", "requestId": "r1",
			"timestamp": t2.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "main",
			"message": map[string]any{
				"id": "m1", "model": "claude-opus-5-5",
				"usage":   map[string]any{"input_tokens": 100, "output_tokens": 50},
				"content": []map[string]any{{"type": "text", "text": "done first"}},
			},
		},
		{
			"type": "user", "sessionId": "sess-split", "uuid": "u2",
			"timestamp": t3.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "main",
			"message": map[string]any{"content": "second task work"},
		},
		{
			"type": "assistant", "sessionId": "sess-split", "uuid": "a2", "requestId": "r2",
			"timestamp": t4.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "main",
			"message": map[string]any{
				"id": "m2", "model": "claude-opus-5-5",
				"usage":   map[string]any{"input_tokens": 300, "output_tokens": 150},
				"content": []map[string]any{{"type": "text", "text": "done second"}},
			},
		},
	})

	taskA := taskid.New()
	taskB := taskid.New()
	_, err = s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e1, _ := event.New(clock, event.TaskCreated, taskA, event.TaskCreatedData{Title: "Task A"})
		e2, _ := event.New(clock, event.TaskCreated, taskB, event.TaskCreatedData{Title: "Task B"})
		e3, _ := event.New(clock, event.SegmentStarted, taskA, event.SegmentStartedData{
			Harness: event.HarnessClaude, Session: "sess-split", Via: event.ViaExplicit, At: &t1,
		})
		return []event.Event{e1, e2, e3}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	runner := scanner.NewRunner(s, ix, home)
	sources := []scanner.Source{claude.Source{}}

	// 1. First scan parses the file and puts all 400 input tokens on taskA.
	res1, err := runner.Run(ctx, sources, scanner.Options{Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	if res1.Sources[0].FilesParsed != 1 {
		t.Fatalf("scan 1 FilesParsed = %d; want 1", res1.Sources[0].FilesParsed)
	}
	usageA, _ := ix.TaskUsage(ctx, taskA)
	if len(usageA) != 1 || usageA[0].Input != 400 {
		t.Fatalf("after scan 1 taskA usage = %+v; want Input=400", usageA)
	}

	// 2. Second scan skips the unchanged file.
	res2, err := runner.Run(ctx, sources, scanner.Options{Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Sources[0].FilesParsed != 0 || res2.Sources[0].FilesUnchanged != 1 {
		t.Fatalf("scan 2 = %+v; want FilesParsed=0, FilesUnchanged=1", res2.Sources[0])
	}

	// 3. A backdated split arrives at t3 for taskB WITHOUT touching the transcript file.
	_, err = s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e, err := event.New(clock, event.SegmentStarted, taskB, event.SegmentStartedData{
			Harness: event.HarnessClaude, Session: "sess-split", Via: event.ViaExplicit, At: &t3,
		})
		return []event.Event{e}, err
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4. Third scan detects segments_hash mismatch, re-parses the unchanged file,
	//    shrinks taskA to 100 input tokens, and puts 300 input tokens on taskB!
	res3, err := runner.Run(ctx, sources, scanner.Options{Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	if res3.Sources[0].FilesParsed != 1 {
		t.Fatalf("scan 3 FilesParsed = %d; want 1 (triggered by segments_hash)", res3.Sources[0].FilesParsed)
	}
	usageA, _ = ix.TaskUsage(ctx, taskA)
	usageB, _ := ix.TaskUsage(ctx, taskB)
	if len(usageA) != 1 || usageA[0].Input != 100 || usageA[0].Output != 50 {
		t.Fatalf("after split taskA usage = %+v; want Input=100, Output=50", usageA)
	}
	if len(usageB) != 1 || usageB[0].Input != 300 || usageB[0].Output != 150 {
		t.Fatalf("after split taskB usage = %+v; want Input=300, Output=150", usageB)
	}

	// 5. Fourth scan skips the file again because segments_hash is now cached.
	res4, err := runner.Run(ctx, sources, scanner.Options{Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	if res4.Sources[0].FilesParsed != 0 || res4.Sources[0].FilesUnchanged != 1 {
		t.Fatalf("scan 4 = %+v; want FilesParsed=0, FilesUnchanged=1", res4.Sources[0])
	}
}

func TestClaudeGitBranchTimelineBackfill(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	s := initTestStore(t, ctx, home, "laptop")
	ix, err := index.Open(ctx, index.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	t1 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 1, 9, 5, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 1, 9, 15, 0, 0, time.UTC)
	t4 := time.Date(2026, 12, 1, 9, 20, 0, 0, time.UTC)
	t5 := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	t6 := time.Date(2026, 12, 1, 9, 35, 0, 0, time.UTC)

	root := t.TempDir()
	writeClaudeTranscript(t, root, "sess-branches", []map[string]any{
		{
			"type": "user", "sessionId": "sess-branches", "uuid": "u1",
			"timestamp": t1.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "main",
			"message": map[string]any{"content": "explore on main"},
		},
		{
			"type": "assistant", "sessionId": "sess-branches", "uuid": "a1", "requestId": "r1",
			"timestamp": t2.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "main",
			"message": map[string]any{
				"id": "m1", "model": "claude-opus-5-5",
				"usage": map[string]any{"input_tokens": 50, "output_tokens": 10},
			},
		},
		{
			"type": "user", "sessionId": "sess-branches", "uuid": "u2",
			"timestamp": t3.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "feat/bla-101-export",
			"message": map[string]any{"content": "implement BLA-101"},
		},
		{
			"type": "assistant", "sessionId": "sess-branches", "uuid": "a2", "requestId": "r2",
			"timestamp": t4.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "feat/bla-101-export",
			"message": map[string]any{
				"id": "m2", "model": "claude-opus-5-5",
				"usage": map[string]any{"input_tokens": 200, "output_tokens": 80},
			},
		},
		{
			"type": "user", "sessionId": "sess-branches", "uuid": "u3",
			"timestamp": t5.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "feat/bla-202-fix",
			"message": map[string]any{"content": "now fix BLA-202"},
		},
		{
			"type": "assistant", "sessionId": "sess-branches", "uuid": "a3", "requestId": "r3",
			"timestamp": t6.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "feat/bla-202-fix",
			"message": map[string]any{
				"id": "m3", "model": "claude-opus-5-5",
				"usage": map[string]any{"input_tokens": 500, "output_tokens": 200},
			},
		},
	})

	runner := scanner.NewRunner(s, ix, home)
	runner.Config = &config.Config{
		Tickets: config.Tickets{Prefixes: map[string]string{"BLA": "linear"}},
	}
	runner.BackfillBranches = true
	res, err := runner.Run(ctx, []scanner.Source{claude.Source{}}, scanner.Options{Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Sources[0].SegmentsStarted != 2 {
		t.Fatalf("SegmentsStarted = %d; want 2", res.Sources[0].SegmentsStarted)
	}

	// Verify both ticket tasks were created and usage was partitioned accurately.
	t101, err := ix.TasksWithTicket(ctx, "linear", "BLA-101")
	if err != nil || len(t101) != 1 {
		t.Fatalf("TasksWithTicket(BLA-101) = %+v, %v", t101, err)
	}
	t202, err := ix.TasksWithTicket(ctx, "linear", "BLA-202")
	if err != nil || len(t202) != 1 {
		t.Fatalf("TasksWithTicket(BLA-202) = %+v, %v", t202, err)
	}
	u101, _ := ix.TaskUsage(ctx, t101[0].ID)
	u202, _ := ix.TaskUsage(ctx, t202[0].ID)
	if len(u101) != 1 || u101[0].Input != 200 {
		t.Fatalf("BLA-101 usage = %+v; want Input=200", u101)
	}
	if len(u202) != 1 || u202[0].Input != 500 {
		t.Fatalf("BLA-202 usage = %+v; want Input=500", u202)
	}

	// Re-running full scan must be completely idempotent (0 new events).
	resFull, err := runner.Run(ctx, []scanner.Source{claude.Source{}}, scanner.Options{Roots: []string{root}, Full: true})
	if err != nil {
		t.Fatal(err)
	}
	if resFull.Events != 0 {
		t.Fatalf("idempotent full rescan wrote %d events; want 0", resFull.Events)
	}
}

func TestZeroDeltaSplitClearsSplitPending(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	s := initTestStore(t, ctx, home, "laptop")
	ix, err := index.Open(ctx, index.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC) // after last assistant usage

	root := t.TempDir()
	writeClaudeTranscript(t, root, "sess-zero", []map[string]any{
		{
			"type": "user", "sessionId": "sess-zero", "uuid": "u1",
			"timestamp": t1.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "main",
			"message": map[string]any{"content": "work"},
		},
		{
			"type": "assistant", "sessionId": "sess-zero", "uuid": "a1", "requestId": "r1",
			"timestamp": t2.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "main",
			"message": map[string]any{
				"id": "m1", "model": "claude-opus-5-5",
				"usage": map[string]any{"input_tokens": 100, "output_tokens": 50},
			},
		},
	})

	taskA, taskB := taskid.New(), taskid.New()
	_, err = s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e1, _ := event.New(clock, event.TaskCreated, taskA, event.TaskCreatedData{Title: "A"})
		e2, _ := event.New(clock, event.TaskCreated, taskB, event.TaskCreatedData{Title: "B"})
		e3, _ := event.New(clock, event.SegmentStarted, taskA, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "sess-zero", Via: event.ViaExplicit, At: &t1})
		return []event.Event{e1, e2, e3}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	runner := scanner.NewRunner(s, ix, home)
	if _, err := runner.Run(ctx, []scanner.Source{claude.Source{}}, scanner.Options{Roots: []string{root}}); err != nil {
		t.Fatal(err)
	}

	// Split at t3 (after all usage points -> zero usage moves).
	var splitHLC string
	_, err = s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e, err := event.New(clock, event.SegmentStarted, taskB, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "sess-zero", Via: event.ViaExplicit, At: &t3})
		splitHLC = e.HLC
		return []event.Event{e}, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Sync(ctx, s); err != nil {
		t.Fatal(err)
	}
	if pending, _ := ix.ThreadSplitPending(ctx, event.HarnessClaude, "sess-zero"); !pending {
		t.Fatalf("expected split_pending=true before rescan")
	}

	// Next scan detects segments_hash mismatch, emits refresh usage.reported, and clears split_pending!
	if _, err := runner.Run(ctx, []scanner.Source{claude.Source{}}, scanner.Options{Roots: []string{root}}); err != nil {
		t.Fatal(err)
	}
	if pending, _ := ix.ThreadSplitPending(ctx, event.HarnessClaude, "sess-zero"); pending {
		t.Fatalf("split_pending stayed true after zero-delta rescan")
	}
	// The unchanged usage row must keep its original HLC so --since / log queries are never skewed.
	recentRows, err := ix.UsageRows(ctx, index.UsageFilter{Harness: event.HarnessClaude, Session: "sess-zero", SinceHLC: splitHLC})
	if err != nil || len(recentRows) != 0 {
		t.Fatalf("UsageRows(SinceHLC=splitHLC) = %+v, %v; want empty (refresh must not bump usage.hlc)", recentRows, err)
	}
	// Subsequent full scan writes 0 events (idempotent).
	resAgain, err := runner.Run(ctx, []scanner.Source{claude.Source{}}, scanner.Options{Roots: []string{root}, Full: true})
	if err != nil {
		t.Fatal(err)
	}
	if resAgain.Events != 0 {
		t.Fatalf("subsequent scan wrote %d events; want 0", resAgain.Events)
	}
}

func TestBackfillSkipsClosedTicketsAndRespectsBackfillFlag(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	s := initTestStore(t, ctx, home, "laptop")
	ix, err := index.Open(ctx, index.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()

	// Pre-create a CLOSED task linked to BLA-999.
	closedID := taskid.New()
	_, err = s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e1, _ := event.New(clock, event.TaskCreated, closedID, event.TaskCreatedData{Title: "Old closed ticket"})
		e2, _ := event.New(clock, event.TicketLinked, closedID, event.TicketLinkedData{Provider: "linear", Key: "BLA-999"})
		e3, _ := event.New(clock, event.TaskClosed, closedID, nil)
		return []event.Event{e1, e2, e3}, nil
	})
	if err != nil {
		t.Fatal(err)
	}

	t1 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 1, 9, 5, 0, 0, time.UTC)
	root := t.TempDir()
	writeClaudeTranscript(t, root, "sess-closed", []map[string]any{
		{"type": "user", "sessionId": "sess-closed", "uuid": "u1", "timestamp": t1.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "main", "message": map[string]any{"content": "a"}},
		{"type": "user", "sessionId": "sess-closed", "uuid": "u2", "timestamp": t2.Format(time.RFC3339), "cwd": "/work/app", "gitBranch": "feat/bla-999-old", "message": map[string]any{"content": "b"}},
	})

	runner := scanner.NewRunner(s, ix, home)
	runner.Config = &config.Config{Tickets: config.Tickets{Prefixes: map[string]string{"BLA": "linear"}}}
	runner.BackfillBranches = true
	res, err := runner.Run(ctx, []scanner.Source{claude.Source{}}, scanner.Options{Roots: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Sources[0].SegmentsStarted != 0 {
		t.Fatalf("SegmentsStarted = %d; want 0 (must not auto-create duplicate for closed ticket)", res.Sources[0].SegmentsStarted)
	}
	tasks, _ := ix.TasksWithTicket(ctx, "linear", "BLA-999")
	if len(tasks) != 1 || tasks[0].ID != closedID {
		t.Fatalf("TasksWithTicket(BLA-999) = %+v; want only closed task %s", tasks, closedID)
	}
}
