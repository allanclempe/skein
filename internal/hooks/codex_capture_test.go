package hooks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
)

const codexSession = "01a23119-d585-7e00-8531-66ebc83e69f4"

// codexRollout writes the rollout of codexSession in cwd under the Codex
// home, one response per input, and returns its path.
func codexRollout(t *testing.T, home, cwd string, at time.Time, inputs ...int) string {
	t.Helper()
	day := filepath.Join(home, "sessions", at.UTC().Format("2006/01/02"))
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	ts := at.UTC().Format("2006-01-02T15:04:05.000Z")
	var b strings.Builder
	fmt.Fprintf(&b, `{"timestamp":%q,"type":"session_meta","payload":{"session_id":%q,"id":%q,"timestamp":%q,"cwd":%q,"source":"exec"}}`+"\n", ts, codexSession, codexSession, ts, cwd)
	fmt.Fprintf(&b, `{"timestamp":%q,"type":"turn_context","payload":{"turn_id":"t1","cwd":%q,"model":"gpt-5.5"}}`+"\n", ts, cwd)
	for i, n := range inputs {
		fmt.Fprintf(&b, `{"timestamp":%q,"type":"token_usage_record","payload":{"thread_id":%q,"turn_id":"t1","session_id":%q,"response_id":"resp_%d","usage":{"input_tokens":%d,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":2,"reasoning_output_tokens":0,"total_tokens":%d}}}`+"\n", ts, codexSession, codexSession, i, n, n+2)
	}
	path := filepath.Join(day, "rollout-"+at.UTC().Format("2006-01-02T15-04-05")+"-"+codexSession+".jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func (f *captureFixture) codexInput(ev, transcript string) HookInput {
	return HookInput{Harness: "codex", Event: ev, SessionID: codexSession, Cwd: f.repo, TranscriptPath: transcript}
}

func TestCodexSessionStartRecordsAndInjects(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	t.Setenv("CODEX_HOME", t.TempDir())
	// No transcript_path and no rollout yet: resolution from the cwd alone.
	out, err := f.capture.SessionStart(ctx, f.codexInput(EventSessionStart, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.Context, `[skein] Task "BLA-1: export csv" (`) || !strings.HasSuffix(out.Context, "session:"+codexSession) {
		t.Errorf("context = %q", out.Context)
	}
	th, ok, err := f.index.Thread(ctx, "codex", codexSession)
	if err != nil || !ok || th.Branch != "feat/bla-1-export-csv" || th.Path != "" {
		t.Errorf("thread = %+v, %v, %v", th, ok, err)
	}
	segs, err := f.index.ThreadSegments(ctx, "codex", codexSession)
	if err != nil || len(segs) != 1 {
		t.Errorf("segments = %+v, %v", segs, err)
	}
}

func TestCodexDetachWithoutTranscript(t *testing.T) {
	f := newCaptureFixture(t)
	d := f.capture.Dispatcher()
	// Codex may pass a null transcript_path: the worker finds the rollout.
	if _, err := d.Dispatch(context.Background(), f.codexInput(EventStop, "")); err != nil || len(f.spawned) != 1 {
		t.Fatalf("spawned %d, %v", len(f.spawned), err)
	}
	// Claude Code always names it; without one there is nothing to do.
	if _, err := d.Dispatch(context.Background(), f.input(EventStop, "")); err != nil || len(f.spawned) != 1 {
		t.Errorf("claude without transcript spawned: %v", err)
	}
	in := f.codexInput(EventSessionEnd, "")
	in.SessionID = ""
	if _, err := d.Dispatch(context.Background(), in); err != nil || len(f.spawned) != 1 {
		t.Errorf("codex without a session spawned: %v", err)
	}
}

func TestCodexWorkerRecordsUsage(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if _, err := f.capture.SessionStart(ctx, f.codexInput(EventSessionStart, "")); err != nil {
		t.Fatal(err)
	}
	path := codexRollout(t, home, f.repo, time.Now().Add(time.Second), 10, 20)

	// The transcript is looked up by session id.
	in := f.codexInput(EventStop, "")
	res, err := f.capture.Work(ctx, in)
	if err != nil || res.Unchanged || res.UsageReported != 1 {
		t.Fatalf("Work = %+v, %v", res, err)
	}
	usage, err := f.index.ThreadUsage(ctx, "codex", codexSession)
	if err != nil || len(usage) != 1 || usage[0].Input != 30 || usage[0].Model != "gpt-5.5" || usage[0].Segment == "" {
		t.Errorf("usage = %+v, %v", usage, err)
	}
	th, _, _ := f.index.Thread(ctx, "codex", codexSession)
	if th.Path != path {
		t.Errorf("thread path = %q, want %q", th.Path, path)
	}

	// Named or found, unchanged rollouts are not read again.
	for _, transcript := range []string{"", path} {
		if res, err := f.capture.Work(ctx, f.codexInput(EventSessionEnd, transcript)); err != nil || !res.Unchanged {
			t.Errorf("Work(%q) again = %+v, %v", transcript, res, err)
		}
	}
	if got := f.counts(); got[event.UsageReported] != 1 {
		t.Errorf("events = %v", got)
	}

	// A session without a rollout is an error for the log, not a panic.
	in.SessionID = "0000"
	if _, err := f.capture.Work(ctx, in); err == nil || !strings.Contains(err.Error(), "no Codex rollout") {
		t.Errorf("missing rollout = %v", err)
	}
}
