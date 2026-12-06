package hooks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/live"
	"github.com/allanclempe/skein/internal/pr"
	"github.com/allanclempe/skein/internal/task"
)

func TestPromptFastPathZeroSQLiteAfterSessionStart(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.LiveDir = filepath.Join(t.TempDir(), "live")
	ctx := context.Background()

	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, "")); err != nil {
		t.Fatal(err)
	}
	openedBefore := f.opened

	in := f.input(EventPrompt, "")
	in.Prompt = "add unit tests for csv quoting"
	start := time.Now()
	out, err := f.capture.Prompt(ctx, in)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if f.opened != openedBefore {
		t.Fatalf("steady-state Prompt opened SQLite %d times, want 0", f.opened-openedBefore)
	}
	if out.Context != "" {
		t.Errorf("steady-state Prompt context = %q, want empty", out.Context)
	}
	if elapsed > 20*time.Millisecond {
		t.Errorf("steady-state Prompt took %s, want fast path", elapsed)
	}
}

func TestUntaskedMoveToTicketBranchAndWorktreeAdoptsPrefixRetroactively(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.LiveDir = filepath.Join(t.TempDir(), "live")
	ctx := context.Background()

	// Start session on main (untasked).
	git(t, f.repo, "checkout", "-q", "main")
	transcript := filepath.Join(t.TempDir(), "s1.jsonl")
	inStart := f.input(EventSessionStart, transcript)
	out, err := f.capture.SessionStart(ctx, inStart)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Context, "No task for this session yet") {
		t.Fatalf("SessionStart on main = %q, want unattached", out.Context)
	}

	// Simulate exploratory turn 1 on main (usage recorded as unattached segment "").
	writeMinimalTranscript(t, transcript, "s1", f.repo, time.Now().UTC().Add(-5*time.Second))
	if _, err := f.capture.Work(ctx, f.input(EventStop, transcript)); err != nil {
		t.Fatal(err)
	}
	unattachedRows, err := f.index.UsageRows(ctx, index.UsageFilter{Harness: "claude", Session: "s1"})
	if err != nil || len(unattachedRows) == 0 || unattachedRows[0].Task != "" {
		t.Fatalf("expected unattached usage before move, got %+v, %v", unattachedRows, err)
	}

	// Mid-session: enter a linked worktree on a new ticket branch feat/bla-42-cache.
	wt := filepath.Join(t.TempDir(), "wt-bla-42")
	git(t, f.repo, "worktree", "add", "-q", "-b", "feat/bla-42-cache", wt)

	inPrompt := HookInput{
		Harness: "claude", Event: EventPrompt, NativeEvent: "UserPromptSubmit",
		SessionID: "s1", Cwd: wt, TranscriptPath: transcript, Prompt: "implement the cache",
	}
	outPrompt, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outPrompt.Context, `BLA-42`) || !strings.Contains(outPrompt.Context, "via ticket BLA-42") {
		t.Errorf("Prompt after move context = %q, want BLA-42 with via ticket provenance", outPrompt.Context)
	}

	segs, err := f.index.ThreadSegments(ctx, "claude", "s1")
	if err != nil || len(segs) != 1 || !segs[0].Retroactive || segs[0].Via != event.ViaTicket {
		t.Fatalf("segments after untasked move = %+v, %v; want 1 retroactive via=ticket segment", segs, err)
	}
	// Earlier unattached exploratory usage is now attributed to the new task!
	taskRows, err := f.index.UsageRows(ctx, index.UsageFilter{Task: segs[0].Task})
	if err != nil || len(taskRows) == 0 {
		t.Fatalf("exploratory prefix usage not adopted by retroactive segment: %+v, %v", taskRows, err)
	}
	// Thread cwd/branch updated in thread.seen.
	th, ok, err := f.index.Thread(ctx, "claude", "s1")
	if err != nil || !ok || th.Branch != "feat/bla-42-cache" || th.Cwd != wt {
		t.Errorf("thread = %+v, %v, %v; want branch=feat/bla-42-cache cwd=%s", th, ok, err, wt)
	}

	// Next prompt in same worktree without moving opens SQLite 0 times.
	openedBefore := f.opened
	outNext, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if f.opened != openedBefore || outNext.Context != "" {
		t.Errorf("steady-state prompt after move: opened +%d, context %q; want 0 and empty", f.opened-openedBefore, outNext.Context)
	}
}

func TestTaskAToTaskBDirectAnchorStartsNonRetroactiveSegment(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.LiveDir = filepath.Join(t.TempDir(), "live")
	ctx := context.Background()

	// Start on feat/bla-1-export-csv -> Task A.
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, "")); err != nil {
		t.Fatal(err)
	}
	taskA, on, err := f.index.SessionCurrentTask(ctx, "claude", "s1")
	if err != nil || !on {
		t.Fatalf("initial task = %+v, %v, %v", taskA, on, err)
	}

	// Move to an unlinked branch (no direct anchor): keeps Task A, updates thread.seen.
	git(t, f.repo, "checkout", "-q", "-b", "scratch-experiment")
	inPrompt := f.input(EventPrompt, "")
	inPrompt.Prompt = "try something"
	outScratch, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if outScratch.Context != "" {
		t.Errorf("move to unlinked branch emitted unexpected context: %q", outScratch.Context)
	}
	cur, on, err := f.index.SessionCurrentTask(ctx, "claude", "s1")
	if err != nil || !on || cur.ID != taskA.ID {
		t.Fatalf("after unlinked branch move, task = %+v, %v, %v; want Task A %s", cur, on, err, taskA.ID)
	}

	// Move to a new direct anchor: ticket branch feat/bla-2-import-csv -> Task B (non-retroactive!).
	git(t, f.repo, "checkout", "-q", "-b", "feat/bla-2-import-csv")
	outSwitch, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outSwitch.Context, "Switched to") ||
		!strings.Contains(outSwitch.Context, "BLA-2") ||
		!strings.Contains(outSwitch.Context, "via ticket BLA-2") {
		t.Errorf("Task A -> Task B context = %q, want Switched to BLA-2 via ticket", outSwitch.Context)
	}
	segs, err := f.index.ThreadSegments(ctx, "claude", "s1")
	if err != nil || len(segs) != 2 {
		t.Fatalf("segments = %+v, %v; want 2", segs, err)
	}
	if segs[1].Task == taskA.ID || segs[1].Retroactive || segs[1].Via != event.ViaTicket {
		t.Errorf("second segment = %+v; want new task, retroactive=false, via=ticket", segs[1])
	}

	// Also verify Task B -> Task C via direct branch binding (non-ticket branch bound directly to Task C).
	git(t, f.repo, "checkout", "-q", "-b", "feat-direct-c")
	info, err := gitrepo.Inspect(ctx, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	taskC, err := task.New(f.store, f.index).Start(ctx, task.StartOptions{Title: "Direct C"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e1, _ := event.New(clock, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s-seed-c", Cwd: f.repo, StartedAt: time.Now().UTC(),
			Branch: "feat-direct-c", Repo: info.Repo, Worktree: info.Worktree,
		})
		e2, _ := event.New(clock, event.SegmentStarted, taskC.ID, event.SegmentStartedData{
			Harness: "claude", Session: "s-seed-c", Via: event.ViaExplicit,
		})
		return []event.Event{e1, e2}, nil
	}); err != nil {
		t.Fatal(err)
	}

	outC, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outC.Context, "Direct C") || !strings.Contains(outC.Context, "via branch feat-direct-c") {
		t.Errorf("Task B -> Task C context = %q, want Direct C via branch feat-direct-c", outC.Context)
	}
	cur, on, err = f.index.SessionCurrentTask(ctx, "claude", "s1")
	if err != nil || !on || cur.ID != taskC.ID {
		t.Fatalf("current task = %+v, %v, %v; want Task C %s", cur, on, err, taskC.ID)
	}
}

func TestAutoDetachOnMainForInReviewAndDoneKeepsActiveAndDetachedHead(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.LiveDir = filepath.Join(t.TempDir(), "live")
	ctx := context.Background()

	// Start on feat/bla-1-export-csv -> Task A (currently active).
	transcript := filepath.Join(t.TempDir(), "s1.jsonl")
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, transcript)); err != nil {
		t.Fatal(err)
	}
	taskA, on, err := f.index.SessionCurrentTask(ctx, "claude", "s1")
	if err != nil || !on {
		t.Fatalf("initial task = %+v, %v, %v", taskA, on, err)
	}

	// 1. Active task moving to main -> stays attached!
	git(t, f.repo, "checkout", "-q", "main")
	inPrompt := f.input(EventPrompt, transcript)
	inPrompt.Prompt = "pull latest main"
	outActive, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if outActive.Context != "" {
		t.Errorf("active task on main emitted context = %q, want empty", outActive.Context)
	}
	if cur, on, err := f.index.SessionCurrentTask(ctx, "claude", "s1"); err != nil || !on || cur.ID != taskA.ID {
		t.Fatalf("active task on main detached unexpectedly: %+v, %v, %v", cur, on, err)
	}

	// Switch back to feature branch, link an open (non-draft) PR -> Task A is now "in review".
	git(t, f.repo, "checkout", "-q", "feat/bla-1-export-csv")
	if _, err := f.capture.Prompt(ctx, inPrompt); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e1, _ := event.New(clock, event.PRLinked, taskA.ID, event.PRLinkedData{
			Provider: "github", Repo: "github.com/acme/app", Number: 88,
		})
		e2, _ := event.New(clock, event.PRRefreshed, taskA.ID, event.PRRefreshedData{
			Provider: "github", Repo: "github.com/acme/app", Number: 88, State: event.PROpen, Draft: false,
		})
		return []event.Event{e1, e2}, nil
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Detached HEAD while in review -> keeps Task A!
	git(t, f.repo, "checkout", "-q", "--detach")
	outDetachedHead, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if outDetachedHead.Context != "" {
		t.Errorf("detached HEAD emitted context = %q, want empty", outDetachedHead.Context)
	}
	if cur, on, err := f.index.SessionCurrentTask(ctx, "claude", "s1"); err != nil || !on || cur.ID != taskA.ID {
		t.Fatalf("detached HEAD detached task unexpectedly: %+v, %v, %v", cur, on, err)
	}

	// 3. Switch back to main during a turn (Stop runs first, then next Prompt):
	//    Stop keeps Task A for the finishing turn, and next Prompt auto-detaches with 1-line notice!
	git(t, f.repo, "checkout", "-q", "main")
	if _, err := f.capture.Stop(ctx, f.input(EventStop, transcript)); err != nil {
		t.Fatal(err)
	}
	writeMinimalTranscript(t, transcript, "s1", f.repo, time.Now().UTC())
	if _, err := f.capture.Work(ctx, f.input(EventStop, transcript)); err != nil {
		t.Fatal(err)
	}
	// Still attached after Stop (turn that finished PR stays on Task A).
	if cur, on, err := f.index.SessionCurrentTask(ctx, "claude", "s1"); err != nil || !on || cur.ID != taskA.ID {
		t.Fatalf("Stop detached task too early: %+v, %v, %v", cur, on, err)
	}

	// Next user prompt on main auto-detaches with concise 1-line [skein] notice!
	outDetach, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outDetach.Context, "[skein] Detached from") ||
		!strings.Contains(outDetach.Context, "in review") ||
		!strings.Contains(outDetach.Context, "on main") ||
		!strings.Contains(outDetach.Context, "(session:s1)") ||
		strings.Contains(outDetach.Context, "\n") {
		t.Errorf("auto-detach notice = %q, want concise 1-line notice", outDetach.Context)
	}
	st, err := f.index.SessionState(ctx, "claude", "s1")
	if err != nil || st.HasTask || !st.Detached {
		t.Fatalf("after auto-detach, state = %+v, %v; want Detached=true", st, err)
	}
	lv, ok := live.Read(f.capture.LiveDir, "claude", "s1")
	if !ok || lv.TaskID != "" || lv.ResolvedBranch != "main" {
		t.Errorf("live state after auto-detach = %+v, %v; want empty TaskID and ResolvedBranch=main", lv, ok)
	}

	// Subsequent prompt on main opens SQLite 0 times!
	openedBefore := f.opened
	if outAgain, err := f.capture.Prompt(ctx, inPrompt); err != nil || outAgain.Context != "" || f.opened != openedBefore {
		t.Errorf("prompt after auto-detach: out=%q err=%v opened +%d", outAgain.Context, err, f.opened-openedBefore)
	}

	// 4. After auto-detach, cutting a brand new ticket branch feat/bla-99 attaches non-retroactively!
	git(t, f.repo, "checkout", "-q", "-b", "feat/bla-99-next")
	outNew, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outNew.Context, "BLA-99") {
		t.Errorf("after auto-detach -> new ticket branch, context = %q, want BLA-99", outNew.Context)
	}
	segs, err := f.index.ThreadSegments(ctx, "claude", "s1")
	if err != nil || len(segs) != 2 || segs[1].Retroactive {
		t.Fatalf("segments after re-attach from detached = %+v, %v; want 2nd non-retroactive segment", segs, err)
	}
}

func TestDetachedSessionStaysDetachedOnBranchMoveAndSameTicket(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.LiveDir = filepath.Join(t.TempDir(), "live")
	ctx := context.Background()

	// Start on feat/bla-1-export-csv -> Task A, then explicitly detach.
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, "")); err != nil {
		t.Fatal(err)
	}
	if _, err := task.New(f.store, f.index).DetachThread(ctx, task.ThreadRef{Harness: "claude", Session: "s1"}); err != nil {
		t.Fatal(err)
	}

	// Seed a bound branch feat-bound -> Task B.
	git(t, f.repo, "checkout", "-q", "-b", "feat-bound")
	info, err := gitrepo.Inspect(ctx, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	taskB, err := task.New(f.store, f.index).Start(ctx, task.StartOptions{Title: "Bound B"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e1, _ := event.New(clock, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s-seed-b", Cwd: f.repo, StartedAt: time.Now().UTC(),
			Branch: "feat-bound", Repo: info.Repo, Worktree: info.Worktree,
		})
		e2, _ := event.New(clock, event.SegmentStarted, taskB.ID, event.SegmentStartedData{
			Harness: "claude", Session: "s-seed-b", Via: event.ViaExplicit,
		})
		return []event.Event{e1, e2}, nil
	}); err != nil {
		t.Fatal(err)
	}

	// Moving a detached session onto a non-ticket bound branch keeps it detached.
	inPrompt := f.input(EventPrompt, "")
	inPrompt.Prompt = "just checking"
	out, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if out.Context != "" {
		t.Errorf("detached session on bound branch emitted context = %q", out.Context)
	}
	st, err := f.index.SessionState(ctx, "claude", "s1")
	if err != nil || st.HasTask || !st.Detached {
		t.Fatalf("detached session re-attached on non-ticket branch: %+v, %v", st, err)
	}

	// Returning to feat/bla-1-export-csv (the exact task we detached from) ALSO keeps it detached!
	git(t, f.repo, "checkout", "-q", "feat/bla-1-export-csv")
	out, err = f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if out.Context != "" {
		t.Errorf("detached session returning to same ticket emitted context = %q", out.Context)
	}
	st, err = f.index.SessionState(ctx, "claude", "s1")
	if err != nil || st.HasTask || !st.Detached {
		t.Fatalf("detached session re-attached to task it detached from: %+v, %v", st, err)
	}
}

func TestStopFollowsMidSessionMoveDuringTurn(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.LiveDir = filepath.Join(t.TempDir(), "live")
	ctx := context.Background()

	// Start untasked on main.
	git(t, f.repo, "checkout", "-q", "main")
	transcript := filepath.Join(t.TempDir(), "s1.jsonl")
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, transcript)); err != nil {
		t.Fatal(err)
	}

	// During the turn, agent cuts branch feat/bla-7-mid-turn and finishes.
	git(t, f.repo, "checkout", "-q", "-b", "feat/bla-7-mid-turn")
	writeMinimalTranscript(t, transcript, "s1", f.repo, time.Now().UTC().Add(-time.Second))
	if _, err := f.capture.Work(ctx, f.input(EventStop, transcript)); err != nil {
		t.Fatal(err)
	}

	segs, err := f.index.ThreadSegments(ctx, "claude", "s1")
	if err != nil || len(segs) != 1 || !segs[0].Retroactive || segs[0].Via != event.ViaTicket {
		t.Fatalf("after Stop mid-turn branch creation, segments = %+v, %v", segs, err)
	}
	rows, err := f.index.UsageRows(ctx, index.UsageFilter{Task: segs[0].Task})
	if err != nil || len(rows) == 0 {
		t.Fatalf("turn usage not attributed to new task: %+v, %v", rows, err)
	}
}

func TestSessionStartProvenanceAndWeakBindingGuidance(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()

	// Seed a linked worktree on a non-ticket branch "wip" bound to an explicit task.
	wt := filepath.Join(t.TempDir(), "wt-wip")
	git(t, f.repo, "worktree", "add", "-q", "-b", "wip", wt)
	info, err := gitrepo.Inspect(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	t0, err := task.New(f.store, f.index).Start(ctx, task.StartOptions{Title: "WIP task"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e1, _ := event.New(clock, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s-seed-wip", Cwd: f.repo, StartedAt: time.Now().UTC(),
			Branch: "wip", Repo: info.Repo, Worktree: f.repo,
		})
		e2, _ := event.New(clock, event.SegmentStarted, t0.ID, event.SegmentStartedData{
			Harness: "claude", Session: "s-seed-wip", Via: event.ViaExplicit,
		})
		return []event.Event{e1, e2}, nil
	}); err != nil {
		t.Fatal(err)
	}

	out, err := f.capture.SessionStart(ctx, HookInput{
		Harness: "claude", Event: EventSessionStart, NativeEvent: "SessionStart",
		SessionID: "s-wip", Cwd: wt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Context, "via branch wip") ||
		!strings.Contains(out.Context, "call skein detach") ||
		!strings.HasSuffix(out.Context, "\n        session:s-wip") {
		t.Errorf("weak branch binding context = %q, want provenance + detach guidance", out.Context)
	}
}

func TestSubdirCdStaysFastPathAndPreservesExplicitSwitch(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.LiveDir = filepath.Join(t.TempDir(), "live")
	ctx := context.Background()

	// Session starts on feat/bla-1-export-csv (ticket BLA-1).
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, "")); err != nil {
		t.Fatal(err)
	}
	// User explicitly switches to another task.
	other, err := task.New(f.store, f.index).Start(ctx, task.StartOptions{
		Title:  "Explicit override",
		Thread: &task.ThreadRef{Harness: "claude", Session: "s1"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Agent cd's into a subdirectory within the SAME worktree.
	sub := filepath.Join(f.repo, "internal", "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	openedBefore := f.opened
	inPrompt := HookInput{
		Harness: "claude", Event: EventPrompt, NativeEvent: "UserPromptSubmit",
		SessionID: "s1", Cwd: sub, Prompt: "keep working here",
	}
	out, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if f.opened != openedBefore {
		t.Fatalf("subdir cd opened SQLite %d times, want 0", f.opened-openedBefore)
	}
	if out.Context != "" {
		t.Errorf("subdir cd emitted unexpected context: %q", out.Context)
	}
	cur, on, err := f.index.SessionCurrentTask(ctx, "claude", "s1")
	if err != nil || !on || cur.ID != other.ID {
		t.Fatalf("explicit switch was overridden by subdir cd: got %+v, want %s", cur, other.ID)
	}
}

func TestPendingAutoDetachFiresAfterLaterPRRefresh(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.LiveDir = filepath.Join(t.TempDir(), "live")
	f.capture.PRStatePath = pr.StatePath(f.home)
	ctx := context.Background()

	// Start on feat/bla-1-export-csv -> Task A (active).
	transcript := filepath.Join(t.TempDir(), "s1.jsonl")
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, transcript)); err != nil {
		t.Fatal(err)
	}
	taskA, _, err := f.index.SessionCurrentTask(ctx, "claude", "s1")
	if err != nil {
		t.Fatal(err)
	}

	// Move to main while Task A is still active (before PR refresh).
	git(t, f.repo, "checkout", "-q", "main")
	inPrompt := f.input(EventPrompt, transcript)
	inPrompt.Prompt = "check status"
	out1, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if out1.Context != "" {
		t.Fatalf("active task on main emitted context = %q", out1.Context)
	}
	lv, ok := live.Read(f.capture.LiveDir, "claude", "s1")
	if !ok || !lv.PendingDetach {
		t.Fatalf("expected PendingDetach=true while active on main, got %+v", lv)
	}

	// Unrelated index write (e.g. Stop worker recording usage) does NOT write
	// pr.state, so the next prompt still stays on the zero-SQLite fast path!
	writeMinimalTranscript(t, transcript, "s1", f.repo, time.Now().UTC())
	if _, err := f.capture.Work(ctx, f.input(EventStop, transcript)); err != nil {
		t.Fatal(err)
	}
	openedBefore := f.opened
	if _, err := f.capture.Prompt(ctx, inPrompt); err != nil {
		t.Fatal(err)
	}
	if f.opened != openedBefore {
		t.Fatalf("prompt after unrelated Stop usage write opened SQLite %d times, want 0", f.opened-openedBefore)
	}

	// Now PR refresh marks Task A as in review and writes pr.state.
	if _, err := f.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e1, _ := event.New(clock, event.PRLinked, taskA.ID, event.PRLinkedData{
			Provider: "github", Repo: "github.com/acme/app", Number: 99,
		})
		e2, _ := event.New(clock, event.PRRefreshed, taskA.ID, event.PRRefreshedData{
			Provider: "github", Repo: "github.com/acme/app", Number: 99, State: event.PROpen,
		})
		return []event.Event{e1, e2}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := pr.SaveState(f.home, pr.State{LastAttemptAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	// Next prompt detects pr.state mtime change and auto-detaches!
	out2, err := f.capture.Prompt(ctx, inPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2.Context, "[skein] Detached from") || !strings.Contains(out2.Context, "in review") {
		t.Fatalf("pending auto-detach after PR refresh = %q, want Detached notice", out2.Context)
	}
	st, err := f.index.SessionState(ctx, "claude", "s1")
	if err != nil || st.HasTask || !st.Detached {
		t.Fatalf("after pending auto-detach, state = %+v, %v; want Detached=true", st, err)
	}
}
