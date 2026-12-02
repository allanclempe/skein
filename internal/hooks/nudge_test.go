package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/inbox"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/task"
)

// turns writes the Claude Code transcript of session at path: n typed
// prompts, each answered after editing internal/export.go, and with cost a
// cost-state reporting it.
func turns(t *testing.T, path, cwd, session string, n int, cost float64) {
	t.Helper()
	ts := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `{"type":"user","message":{"role":"user","content":"step %d of the invoice export"},"uuid":"u%d","timestamp":%q,"cwd":%q,"sessionId":%q}`+"\n", i, i, ts, cwd, session)
		fmt.Fprintf(&b, `{"type":"assistant","message":{"model":"claude-opus-4-5","id":"msg_%d","role":"assistant","content":[{"type":"tool_use","name":"Edit","input":{"file_path":%q}}],"usage":{"input_tokens":1,"output_tokens":1}},"uuid":"a%d","timestamp":%q,"cwd":%q,"sessionId":%q}`+"\n",
			i, filepath.Join(cwd, "internal", "export.go"), i, ts, cwd, session)
	}
	if cost > 0 {
		fmt.Fprintf(&b, `{"type":"cost-state","sessionId":%q,"hasUnknownModelCost":false,"modelUsage":{"claude-opus-4-5":{"costUSD":%g}}}`+"\n", session, cost)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// unattached starts session on the repository's main branch, which maps
// to no task, and returns its Stop input and transcript path.
func (f *captureFixture) unattached(session string) (HookInput, string) {
	f.t.Helper()
	git(f.t, f.repo, "checkout", "-q", "main")
	path := filepath.Join(f.t.TempDir(), session+".jsonl")
	in := HookInput{Harness: "claude", Event: EventSessionStart, NativeEvent: "SessionStart", SessionID: session, Cwd: f.repo, TranscriptPath: path}
	if _, err := f.capture.SessionStart(context.Background(), in); err != nil {
		f.t.Fatal(err)
	}
	if _, ok, err := f.index.UnattachedThread(context.Background(), "claude", session); err != nil || !ok {
		f.t.Fatalf("%s is not unattached: %v", session, err)
	}
	in.Event, in.NativeEvent = EventStop, "Stop"
	return in, path
}

// stop runs the Stop hook as Claude Code would and returns its stdout.
func (f *captureFixture) stop(in HookInput) string {
	f.t.Helper()
	out, err := f.capture.Dispatcher().Dispatch(context.Background(), in)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(Claude{}.Encode(in, out))
}

// work runs the detached worker of Stop.
func (f *captureFixture) work(in HookInput) {
	f.t.Helper()
	if _, err := f.capture.Work(context.Background(), in); err != nil {
		f.t.Fatal(err)
	}
}

func (f *captureFixture) prompted(session string) bool {
	f.t.Helper()
	l, _, err := f.index.ThreadLocalOf(context.Background(), "claude", session)
	if err != nil {
		f.t.Fatal(err)
	}
	return !l.AttachPromptedAt.IsZero()
}

func TestNudgeOnceByTurns(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.NudgeBudget = 10 * time.Second // generous under the race detector
	in, path := f.unattached("s1")

	// The first Stop comes before any worker ran: nothing is known yet.
	if got := f.stop(in); got != "" {
		t.Fatalf("first stop = %q", got)
	}
	// Below both thresholds: no output, nothing recorded.
	turns(t, path, f.repo, "s1", 3, 0)
	f.work(in)
	if got := f.stop(in); got != "" || f.prompted("s1") {
		t.Fatalf("3 turns, no cost: %q", got)
	}
	// The worker recorded the turns; the 4th turn crosses the threshold.
	turns(t, path, f.repo, "s1", 4, 0)
	f.work(in)
	got := f.stop(in)
	var out struct {
		SystemMessage string `json:"systemMessage"`
	}
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("stop output %q: %v", got, err)
	}
	if want := "[skein] This session is on no task (4 turns). Attach it: skein inbox"; out.SystemMessage != want {
		t.Errorf("message = %q, want %q", out.SystemMessage, want)
	}
	if !f.prompted("s1") {
		t.Error("attach_prompted_at not recorded")
	}
	if n := len(f.spawned); n != 3 {
		t.Errorf("spawned %d workers, want one per stop", n)
	}

	// At most once per session.
	turns(t, path, f.repo, "s1", 9, 3)
	f.work(in)
	if got := f.stop(in); got != "" {
		t.Errorf("second nudge: %q", got)
	}
	// What the worker records keeps attach_prompted_at.
	if !f.prompted("s1") {
		t.Error("the worker cleared attach_prompted_at")
	}
}

func TestNudgeByCostAndConfig(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.NudgeBudget = 10 * time.Second
	in, path := f.unattached("s1")
	turns(t, path, f.repo, "s1", 1, 1.5)
	f.work(in)

	high := 2.0
	f.capture.Config.Inbox.PromptMinCostUSD = &high
	if got := f.stop(in); got != "" {
		t.Fatalf("below a configured threshold: %q", got)
	}
	f.capture.Config.Inbox.PromptMinCostUSD = nil
	got, err := f.capture.Nudge(context.Background(), in)
	if err != nil || got != "[skein] This session is on no task ($1.50, 1 turn). Attach it: skein inbox" {
		t.Fatalf("nudge = %q, %v", got, err)
	}
}

func TestNudgeProposesMatchedTask(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.NudgeBudget = 10 * time.Second
	ctx := context.Background()
	// s0 works on BLA-1 in the same repository and edited the same file.
	s0 := f.input(EventSessionStart, filepath.Join(t.TempDir(), "s0.jsonl"))
	s0.SessionID = "s0"
	if _, err := f.capture.SessionStart(ctx, s0); err != nil {
		t.Fatal(err)
	}
	cur, ok, err := f.index.SessionCurrentTask(ctx, "claude", "s0")
	if err != nil || !ok {
		t.Fatalf("s0 task: %v %v", ok, err)
	}
	if err := f.index.PutThreadLocal(ctx, index.ThreadLocal{Harness: "claude", Session: "s0",
		Files: []string{filepath.Join(f.repo, "internal", "export.go")}}); err != nil {
		t.Fatal(err)
	}

	in, path := f.unattached("s1")
	turns(t, path, f.repo, "s1", 5, 0)
	f.work(in)
	got, err := f.capture.Nudge(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	short, err := task.New(f.store, f.index).Resolve(ctx, cur.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`[skein] This session is on no task (5 turns). Likely %q: skein inbox attach s1 %s`, cur.Title, short.ShortID)
	if got != want {
		t.Errorf("nudge = %q, want %q", got, want)
	}
}

func TestNudgeSkips(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.NudgeBudget = 10 * time.Second
	ctx := context.Background()

	// An attached thread (its branch names BLA-1) is never nudged.
	attached := f.input(EventStop, filepath.Join(t.TempDir(), "s1.jsonl"))
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, attached.TranscriptPath)); err != nil {
		t.Fatal(err)
	}
	turns(t, attached.TranscriptPath, f.repo, "s1", 6, 2)
	f.work(attached)
	if got := f.stop(attached); got != "" || f.prompted("s1") {
		t.Errorf("attached: %q", got)
	}

	// Neither is a dismissed one.
	in, path := f.unattached("s2")
	turns(t, path, f.repo, "s2", 6, 2)
	f.work(in)
	raw, _ := json.Marshal(event.ThreadDismissedData{Harness: "claude", Session: "s2"})
	if _, err := f.store.AppendEvents(ctx, []event.Event{{Type: event.ThreadDismissed, Data: raw}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.index.Sync(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	if got := f.stop(in); got != "" || f.prompted("s2") {
		t.Errorf("dismissed: %q", got)
	}

	// Codex is not known to show Stop messages: no nudge, nothing marked.
	in, path = f.unattached("s3")
	turns(t, path, f.repo, "s3", 6, 2)
	f.work(in)
	codex := in
	codex.Harness = "codex"
	if got, err := f.capture.Nudge(ctx, codex); err != nil || got != "" {
		t.Errorf("codex: %q, %v", got, err)
	}
	if got := (Codex{}).Encode(codex, HookOutput{SystemMessage: "x"}); got != nil {
		t.Errorf("codex encodes a system message: %q", got)
	}

	// Past its budget the nudge gives up without marking the thread, so a
	// later Stop asks.
	f.capture.NudgeBudget = time.Nanosecond
	if got, _ := f.capture.Nudge(ctx, in); got != "" || f.prompted("s3") {
		t.Errorf("past the budget: %q", got)
	}
	f.capture.NudgeBudget = 10 * time.Second
	if got, err := f.capture.Nudge(ctx, in); err != nil || got == "" || !f.prompted("s3") {
		t.Errorf("within the budget: %q, %v", got, err)
	}
}

func TestNudgeMessage(t *testing.T) {
	usd := 0.4249
	sp := task.Spend{CostUSD: &usd, Estimated: true}
	n := 7
	m := inbox.TaskMatch{ShortID: "4xna", Title: "Invoice export"}
	want := `[skein] This session is on no task (~$0.42, 7 turns). Likely "Invoice export": skein inbox attach 'a b' 4xna`
	if got := NudgeMessage("a b", sp, &n, &m); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	want = "[skein] This session is on no task. Attach it: skein inbox"
	if got := NudgeMessage("s", task.Spend{}, nil, nil); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
