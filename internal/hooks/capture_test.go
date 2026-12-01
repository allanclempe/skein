package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/task"
)

const testDevice = "laptop-7f3a"

// captureFixture is an initialized data directory, a git repository on a
// ticket-key branch and live capture over both.
type captureFixture struct {
	t       *testing.T
	home    string
	repo    string
	store   *store.Store
	index   *index.Index
	capture *Capture
	log     *Logger
	opened  int
	spawned []HookInput
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func newCaptureFixture(t *testing.T) *captureFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	gitconfig := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(gitconfig, []byte("[user]\n\tname = t\n\temail = t@example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", gitconfig)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	ctx := context.Background()
	home := t.TempDir()
	if _, err := store.InitRepo(ctx, home); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Device:  config.Device{ID: testDevice},
		Tickets: config.Tickets{Prefixes: map[string]string{"BLA": "linear"}},
	}
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	ix, err := index.Open(ctx, index.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })

	repo := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, repo, "checkout", "-q", "-b", "feat/bla-1-export-csv")

	f := &captureFixture{t: t, home: home, repo: repo, store: s, index: ix, log: NewLogger(home)}
	f.capture = &Capture{
		Config: cfg,
		Log:    f.log,
		Open: func(context.Context) (*Data, func() error, error) {
			f.opened++
			return &Data{Home: home, Store: s, Index: ix, Tasks: task.New(s, ix)}, func() error { return nil }, nil
		},
		Spawn: func(in HookInput) error {
			f.spawned = append(f.spawned, in)
			return nil
		},
	}
	return f
}

// input is the hook input of event for session s1 in the repository.
func (f *captureFixture) input(event, transcript string) HookInput {
	return HookInput{Harness: "claude", Event: event, SessionID: "s1", Cwd: f.repo, TranscriptPath: transcript}
}

func (f *captureFixture) counts() map[event.Type]int {
	f.t.Helper()
	read, err := f.store.ReadAll(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	n := map[event.Type]int{}
	for _, e := range read.Events {
		n[e.Type]++
	}
	return n
}

func (f *captureFixture) segments() []index.Segment {
	f.t.Helper()
	segs, err := f.index.ThreadSegments(context.Background(), "claude", "s1")
	if err != nil {
		f.t.Fatal(err)
	}
	return segs
}

func TestSessionStartRecordsAndInjects(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	in := f.input(EventSessionStart, filepath.Join(t.TempDir(), "s1.jsonl"))
	in.Source = "startup"
	out, err := f.capture.SessionStart(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.Context, `[skein] Task "BLA-1: export csv" (`) || !strings.Contains(out.Context, "BLA-1") ||
		!strings.HasSuffix(out.Context, "\n        session:s1") {
		t.Errorf("context = %q", out.Context)
	}
	want := map[event.Type]int{event.TaskCreated: 1, event.TicketLinked: 1, event.ThreadSeen: 1, event.SegmentStarted: 1}
	if got := f.counts(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	th, ok, err := f.index.Thread(ctx, "claude", "s1")
	if err != nil || !ok || th.Path != in.TranscriptPath || th.Branch != "feat/bla-1-export-csv" {
		t.Errorf("thread = %+v, %v, %v", th, ok, err)
	}

	// Resume, clear and compact fire SessionStart again: nothing new.
	for _, source := range []string{"resume", "compact", "clear"} {
		in.Source = source
		again, err := f.capture.SessionStart(ctx, in)
		if err != nil || again.Context != out.Context {
			t.Errorf("%s: context %q, %v", source, again.Context, err)
		}
	}
	if got := f.counts(); fmt.Sprint(got) != fmt.Sprint(want) || len(f.segments()) != 1 {
		t.Errorf("after resume: events = %v, segments %d", got, len(f.segments()))
	}
}

func TestSessionStartUnattached(t *testing.T) {
	f := newCaptureFixture(t)
	in := f.input(EventSessionStart, "")
	in.Cwd = t.TempDir() // not a repository
	out, err := f.capture.SessionStart(context.Background(), in)
	if err != nil || out.Context != "[skein] No task for this session yet (session:s1)" {
		t.Errorf("context = %q, %v", out.Context, err)
	}
	if got := f.counts(); got[event.ThreadSeen] != 1 || len(got) != 1 {
		t.Errorf("events = %v", got)
	}
}

func TestSessionStartKeepsSessionIDOnError(t *testing.T) {
	f := newCaptureFixture(t)
	f.capture.Open = func(context.Context) (*Data, func() error, error) { return nil, nil, errors.New("index locked") }
	out, err := f.capture.SessionStart(context.Background(), f.input(EventSessionStart, ""))
	if err != nil || out.Context != "[skein] No task for this session yet (session:s1)" {
		t.Errorf("context = %q, %v", out.Context, err)
	}
	if !strings.Contains(logged(t, f.log), "index locked") {
		t.Errorf("log = %q", logged(t, f.log))
	}
}

func TestPromptWithoutKeyOpensNothing(t *testing.T) {
	f := newCaptureFixture(t)
	in := f.input(EventPrompt, "")
	in.Prompt = "refactor the exporter, see bla-ish notes and XBLA-1"
	start := time.Now()
	out, err := f.capture.Prompt(context.Background(), in)
	if d := time.Since(start); d > 15*time.Millisecond {
		t.Errorf("prompt without a key took %s", d)
	}
	if err != nil || out.Context != "" || f.opened != 0 {
		t.Errorf("out %+v, err %v, opened %d", out, err, f.opened)
	}
}

func TestPromptSuggestsTasks(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, "")); err != nil {
		t.Fatal(err)
	}
	other, err := task.New(f.store, f.index).CreateLinked(ctx, "Fix the importer",
		task.Refs{Tickets: []task.TicketRef{{Provider: "linear", Key: "BLA-2"}}})
	if err != nil {
		t.Fatal(err)
	}
	before := f.counts()

	in := f.input(EventPrompt, "")
	in.Prompt = "secret plan: also look at BLA-2 and BLA-1, and bla-3"
	out, err := f.capture.Prompt(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	want := `[skein] BLA-2 is task "Fix the importer" (` + other.ShortID + `)` + "\n" +
		`[skein] BLA-3 has no open task yet` + "\n" +
		`        this session is on "BLA-1: export csv"; if the work moves there, switch this session (session:s1)`
	if out.Context != want {
		t.Errorf("context =\n%s\nwant\n%s", out.Context, want)
	}
	// Suggest only: nothing recorded, and the prompt is nowhere.
	if got := f.counts(); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Errorf("prompt wrote events: %v -> %v", before, got)
	}
	if strings.Contains(logged(t, f.log), "secret plan") {
		t.Error("prompt logged")
	}

	// The session's own task alone suggests nothing.
	in.Prompt = "continue BLA-1"
	if out, err := f.capture.Prompt(ctx, in); err != nil || out.Context != "" {
		t.Errorf("own task: %q, %v", out.Context, err)
	}
}

func TestDetachSpawnsWorkerWithoutPrompt(t *testing.T) {
	f := newCaptureFixture(t)
	d := f.capture.Dispatcher()
	for _, ev := range []string{EventStop, EventSessionEnd} {
		in := f.input(ev, "/t/s1.jsonl")
		if out, err := d.Dispatch(context.Background(), in); err != nil || out.Context != "" {
			t.Errorf("%s: %+v, %v", ev, out, err)
		}
	}
	// Only Stop's nudge opens the index.
	if len(f.spawned) != 2 || f.opened != 1 {
		t.Fatalf("spawned %d, opened %d", len(f.spawned), f.opened)
	}
	// No transcript, no worker.
	if _, err := d.Dispatch(context.Background(), f.input(EventStop, "")); err != nil || len(f.spawned) != 2 {
		t.Errorf("spawned without a transcript: %v", err)
	}

	in := f.input(EventStop, "/t/s1.jsonl")
	in.NativeEvent, in.Prompt, in.Raw = "Stop", "secret", []byte(`{"prompt":"secret"}`)
	payload := EncodePayload(in)
	got, err := DecodePayload(payload)
	in.Prompt, in.Raw = "", nil
	if err != nil || fmt.Sprint(got) != fmt.Sprint(in) {
		t.Errorf("payload round trip = %+v, %v", got, err)
	}
	if raw, _ := json.Marshal(got); bytes.Contains(raw, []byte("secret")) {
		t.Error("payload carries the prompt")
	}
	if _, err := DecodePayload("!!"); err == nil {
		t.Error("bad payload decoded")
	}
}

// transcript writes a Claude Code transcript for session s1 in dir with
// one prompt per call, each call at its time with its input tokens.
func transcript(t *testing.T, dir, cwd string, calls []time.Time, inputs []int) string {
	t.Helper()
	var b strings.Builder
	for i, at := range calls {
		ts := at.UTC().Format("2006-01-02T15:04:05.000Z")
		fmt.Fprintf(&b, `{"type":"user","message":{"role":"user","content":"go"},"uuid":"u%d","timestamp":%q,"cwd":%q,"sessionId":"s1","gitBranch":"feat/bla-1-export-csv"}`+"\n", i, ts, cwd)
		fmt.Fprintf(&b, `{"type":"assistant","message":{"model":"claude-opus-4-5","id":"msg_%d","role":"assistant","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":%d,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}},"requestId":"req_%d","uuid":"a%d","timestamp":%q,"cwd":%q,"sessionId":"s1","gitBranch":"feat/bla-1-export-csv"}`+"\n", i, inputs[i], i, i, ts, cwd)
	}
	// A cost-state covering the whole session, as Claude Code writes.
	b.WriteString(`{"type":"cost-state","sessionId":"s1","hasUnknownModelCost":false,"modelUsage":{"claude-opus-4-5":{"costUSD":1.5}}}` + "\n")
	path := filepath.Join(dir, "s1.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWorkerRecordsUsagePerSegment(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "s1.jsonl")
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, path)); err != nil {
		t.Fatal(err)
	}
	segA := f.segments()[0]

	// The agent switches to another task mid-session.
	time.Sleep(3 * time.Millisecond)
	other, err := task.New(f.store, f.index).Create(ctx, "Other")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(event.SegmentStartedData{Harness: "claude", Session: "s1"})
	if _, err := f.store.AppendEvents(ctx, []event.Event{{Type: event.SegmentStarted, Task: other.ID, Data: raw}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.index.Sync(ctx, f.store); err != nil {
		t.Fatal(err)
	}
	segs := f.segments()
	if len(segs) != 2 {
		t.Fatalf("segments = %+v", segs)
	}
	wall := func(s index.Segment) time.Time {
		ts, err := hlc.Parse(s.HLC)
		if err != nil {
			t.Fatal(err)
		}
		return time.UnixMilli(ts.WallMs)
	}
	atA, atB := wall(segA), wall(segs[1])
	transcript(t, dir, f.repo, []time.Time{atA, atA, atB.Add(time.Second)}, []int{10, 20, 300})

	in := f.input(EventStop, path)
	res, err := f.capture.Work(ctx, in)
	if err != nil || res.Unchanged || res.UsageReported != 2 {
		t.Fatalf("Work = %+v, %v", res, err)
	}
	usage, err := f.index.ThreadUsage(ctx, "claude", "s1")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, u := range usage {
		got[u.Segment] = u.Input
		if u.CostUSD != nil {
			t.Errorf("segment %s kept the session-wide cost %v", u.Segment, *u.CostUSD)
		}
	}
	if len(got) != 2 || got[segA.ID] != 30 || got[segs[1].ID] != 300 {
		t.Errorf("usage by segment = %v", got)
	}

	// Unchanged files are not read again; a changed file with the same
	// totals writes nothing.
	if res, err := f.capture.Work(ctx, in); err != nil || !res.Unchanged {
		t.Errorf("second Work = %+v, %v", res, err)
	}
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fh.WriteString(`{"type":"ai-title","sessionId":"s1","aiTitle":"Export"}` + "\n")
	fh.Close()
	if res, err := f.capture.Work(ctx, in); err != nil || res.Unchanged || res.Events != 0 {
		t.Errorf("Work after a change = %+v, %v", res, err)
	}

	// A new turn on the second task adds to its segment only.
	transcript(t, dir, f.repo, []time.Time{atA, atA, atB.Add(time.Second), atB.Add(2 * time.Second)}, []int{10, 20, 300, 4000})
	if res, err := f.capture.Work(ctx, in); err != nil || res.UsageReported != 1 {
		t.Errorf("Work after a turn = %+v, %v", res, err)
	}
}

func TestWorkerFailures(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	if _, err := f.capture.Work(ctx, f.input(EventStop, "")); err == nil {
		t.Error("no transcript: no error")
	}
	if _, err := f.capture.Work(ctx, f.input(EventStop, filepath.Join(t.TempDir(), "missing.jsonl"))); err == nil {
		t.Error("missing transcript: no error")
	}
	in := f.input(EventStop, "/t/s1.jsonl")
	in.Harness = "codex"
	if _, err := f.capture.Work(ctx, in); err == nil {
		t.Error("codex: no error")
	}
	// A transcript without a conversation yet records nothing.
	empty := filepath.Join(t.TempDir(), "s1.jsonl")
	os.WriteFile(empty, []byte(`{"type":"mode","sessionId":"s1"}`+"\n"), 0o600)
	if res, err := f.capture.Work(ctx, f.input(EventStop, empty)); err != nil || res.Events != 0 {
		t.Errorf("empty transcript = %+v, %v", res, err)
	}
}
