package hooks

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/task"
)

func TestPrimaryCheckoutBranchBindingDeferredUntilStop(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()

	// Switch repo to a non-ticket feature branch and seed an explicit task on it.
	gitCmd := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	gitCmd(f.repo, "checkout", "-q", "-b", "feat-alpha")

	info, err := gitrepo.Inspect(ctx, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	tasks := task.New(f.store, f.index)
	// Seed an explicit session on feat-alpha bound to a task.
	s0, err := tasks.Start(ctx, task.StartOptions{Title: "Alpha feature"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e1, err := event.New(clock, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s-seed", Cwd: f.repo, StartedAt: time.Now().UTC(),
			Branch: "feat-alpha", Repo: info.Repo, Worktree: info.Worktree,
		})
		if err != nil {
			return nil, err
		}
		e2, err := event.New(clock, event.SegmentStarted, s0.ID, event.SegmentStartedData{
			Harness: "claude", Session: "s-seed", Via: event.ViaExplicit,
		})
		if err != nil {
			return nil, err
		}
		return []event.Event{e1, e2}, nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. New session starts in the primary checkout on feat-alpha: SessionStart
	//    defers via:branch binding (no segment written yet).
	transcript := filepath.Join(t.TempDir(), "s-primary.jsonl")
	inStart := HookInput{
		Harness: "claude", Event: EventSessionStart, NativeEvent: "SessionStart",
		SessionID: "s-primary", Cwd: f.repo, TranscriptPath: transcript,
	}
	out, err := f.capture.SessionStart(ctx, inStart)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Context, "No task for this session yet") {
		t.Errorf("SessionStart context = %q; want unattached (deferred)", out.Context)
	}
	if _, on, err := f.index.SessionCurrentTask(ctx, "claude", "s-primary"); err != nil || on {
		t.Fatalf("SessionStart on primary checkout bound eagerly: on=%v, err=%v", on, err)
	}

	// 2. Write turn-1 transcript and run Stop worker: binds retroactively via:branch
	//    and adopts turn-1 usage!
	writeMinimalTranscript(t, transcript, "s-primary", f.repo, time.Now().UTC().Add(-2*time.Second))
	inStop := HookInput{
		Harness: "claude", Event: EventStop, NativeEvent: "Stop",
		SessionID: "s-primary", Cwd: f.repo, TranscriptPath: transcript,
	}
	if _, err := f.capture.Work(ctx, inStop); err != nil {
		t.Fatal(err)
	}
	segs, err := f.index.ThreadSegments(ctx, "claude", "s-primary")
	if err != nil || len(segs) != 1 || segs[0].Task != s0.ID || segs[0].Via != event.ViaBranch || !segs[0].Retroactive {
		t.Fatalf("after Stop Work, segments = %+v, %v; want task=%s via=branch retroactive=true", segs, err, s0.ID)
	}
	rows, err := f.index.UsageRows(ctx, index.UsageFilter{Task: s0.ID})
	if err != nil || len(rows) == 0 {
		t.Fatalf("turn-1 usage not adopted by deferred segment: rows=%+v, err=%v", rows, err)
	}

	// 3. Linked worktree on the same branch binds eagerly on SessionStart!
	linked := filepath.Join(t.TempDir(), "wt-linked")
	gitCmd(f.repo, "worktree", "add", "-q", "-b", "feat-linked", linked)
	// Seed explicit task on feat-linked so linked worktree matches by branch.
	s1, err := tasks.Start(ctx, task.StartOptions{Title: "Linked feature"})
	if err != nil {
		t.Fatal(err)
	}
	linkedInfo, err := gitrepo.Inspect(ctx, linked)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e1, _ := event.New(clock, event.ThreadSeen, "", event.ThreadSeenData{
			Harness: "claude", Session: "s-seed-wt", Cwd: linked, StartedAt: time.Now().UTC(),
			Branch: "feat-linked", Repo: linkedInfo.Repo, Worktree: linkedInfo.Worktree,
		})
		e2, _ := event.New(clock, event.SegmentStarted, s1.ID, event.SegmentStartedData{
			Harness: "claude", Session: "s-seed-wt", Via: event.ViaExplicit,
		})
		return []event.Event{e1, e2}, nil
	}); err != nil {
		t.Fatal(err)
	}
	inLinked := HookInput{
		Harness: "claude", Event: EventSessionStart, NativeEvent: "SessionStart",
		SessionID: "s-linked", Cwd: linked,
	}
	outLinked, err := f.capture.SessionStart(ctx, inLinked)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outLinked.Context, "Linked feature") {
		t.Errorf("linked worktree SessionStart = %q; want eager binding", outLinked.Context)
	}
	if cur, on, err := f.index.SessionCurrentTask(ctx, "claude", "s-linked"); err != nil || !on || cur.ID != s1.ID {
		t.Fatalf("linked worktree task = %+v, %v, %v; want %s", cur, on, err, s1.ID)
	}

	// 4. Detach s-primary and verify resume (SessionStart) and Stop keep it detached.
	if _, err := tasks.DetachThread(ctx, task.ThreadRef{Harness: "claude", Session: "s-primary"}); err != nil {
		t.Fatal(err)
	}
	inStart.Source = "resume"
	outResume, err := f.capture.SessionStart(ctx, inStart)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outResume.Context, "No task for this session yet") {
		t.Errorf("detached resume context = %q; want unattached", outResume.Context)
	}
	if _, err := f.capture.Work(ctx, inStop); err != nil {
		t.Fatal(err)
	}
	st, err := f.index.SessionState(ctx, "claude", "s-primary")
	if err != nil || st.HasTask || !st.Detached {
		t.Fatalf("after resume+Stop, detached session state = %+v, %v; want Detached=true", st, err)
	}

	// 5. SessionEnd alone (zero-turn abandoned session) must NOT bind deferred branch.
	abandonedPath := filepath.Join(t.TempDir(), "s-abandoned.jsonl")
	writeMinimalTranscript(t, abandonedPath, "s-abandoned", f.repo, time.Now().UTC())
	if _, err := f.capture.SessionStart(ctx, HookInput{
		Harness: "claude", Event: EventSessionStart, NativeEvent: "SessionStart",
		SessionID: "s-abandoned", Cwd: f.repo, TranscriptPath: abandonedPath,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.capture.Work(ctx, HookInput{
		Harness: "claude", Event: EventSessionEnd, NativeEvent: "SessionEnd",
		SessionID: "s-abandoned", Cwd: f.repo, TranscriptPath: abandonedPath,
	}); err != nil {
		t.Fatal(err)
	}
	if _, on, err := f.index.SessionCurrentTask(ctx, "claude", "s-abandoned"); err != nil || on {
		t.Fatalf("SessionEnd bound abandoned session: on=%v, err=%v", on, err)
	}

	// 6. Dismissed thread in primary checkout must NOT be bound at Stop.
	dismissedPath := filepath.Join(t.TempDir(), "s-dismissed.jsonl")
	writeMinimalTranscript(t, dismissedPath, "s-dismissed", f.repo, time.Now().UTC())
	if _, err := f.capture.SessionStart(ctx, HookInput{
		Harness: "claude", Event: EventSessionStart, NativeEvent: "SessionStart",
		SessionID: "s-dismissed", Cwd: f.repo, TranscriptPath: dismissedPath,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e, err := event.New(clock, event.ThreadDismissed, "", event.ThreadDismissedData{
			Harness: "claude", Session: "s-dismissed",
		})
		return []event.Event{e}, err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.capture.Work(ctx, HookInput{
		Harness: "claude", Event: EventStop, NativeEvent: "Stop",
		SessionID: "s-dismissed", Cwd: f.repo, TranscriptPath: dismissedPath,
	}); err != nil {
		t.Fatal(err)
	}
	if _, on, err := f.index.SessionCurrentTask(ctx, "claude", "s-dismissed"); err != nil || on {
		t.Fatalf("Stop bound dismissed session: on=%v, err=%v", on, err)
	}
}

func writeMinimalTranscript(t *testing.T, path, session, cwd string, at time.Time) {
	t.Helper()
	ts := at.UTC().Format(time.RFC3339Nano)
	lines := []map[string]any{
		{
			"type": "user", "sessionId": session, "cwd": cwd, "timestamp": ts,
			"message": map[string]any{"role": "user", "content": "hello"},
		},
		{
			"type": "assistant", "sessionId": session, "cwd": cwd, "timestamp": ts,
			"message": map[string]any{
				"id": "msg-1", "role": "assistant", "model": "claude-opus-5-5",
				"usage":   map[string]any{"input_tokens": 1000, "output_tokens": 200},
				"content": []map[string]any{{"type": "text", "text": "done"}},
			},
		},
	}
	var raw []byte
	for _, l := range lines {
		b, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, b...)
		raw = append(raw, '\n')
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
