package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/task"
)

const device = "laptop-7f3a"

// newHome sets up a data directory for dev, as skein init does, with BLA
// tickets on Linear.
func newHome(t *testing.T, dev string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	empty := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	home := t.TempDir()
	if _, err := store.InitRepo(context.Background(), home); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Device: config.Device{ID: dev}, Tickets: config.Tickets{Prefixes: map[string]string{"BLA": "linear"}}}
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	return home
}

// opener opens home per call, as skein mcp does.
func opener(home string) func(context.Context) (*Backend, error) {
	return func(ctx context.Context) (*Backend, error) {
		cfg, err := config.Load(home)
		if err != nil {
			return nil, err
		}
		s, err := store.Open(home)
		if err != nil {
			return nil, err
		}
		ix, err := index.Open(ctx, index.Path(home))
		if err != nil {
			return nil, err
		}
		return &Backend{Tasks: task.New(s, ix), Config: cfg, Close: ix.Close}, nil
	}
}

// connect starts the server on home over in-memory transports and returns
// a connected client session.
func connect(t *testing.T, home string) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	srv := New(Options{Version: "test", Open: opener(home)})
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// callTool calls a tool and decodes its structured result into out; it
// returns the error text when the tool failed.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if res.IsError {
		var texts []string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				texts = append(texts, tc.Text)
			}
		}
		return strings.Join(texts, "\n")
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s: decode %s: %v", name, raw, err)
		}
	}
	return ""
}

// mustCall is callTool for a call that must succeed.
func mustCall(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) {
	t.Helper()
	if msg := callTool(t, cs, name, args, out); msg != "" {
		t.Fatalf("%s(%v) failed: %s", name, args, msg)
	}
}

// appendRaw writes events to home's log as another process would: through
// its own store, without folding them into the index.
func appendRaw(t *testing.T, home string, events ...event.Event) {
	t.Helper()
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvents(context.Background(), events); err != nil {
		t.Fatal(err)
	}
}

func ev(t *testing.T, task string, p event.Payload) event.Event {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return event.Event{Type: p.EventType(), Task: task, Data: raw}
}

func seen(t *testing.T, harness, session, cwd string) event.Event {
	return ev(t, "", event.ThreadSeenData{Harness: harness, Session: session, Cwd: cwd, StartedAt: time.Now().UTC().Truncate(time.Second)})
}

func summary(t *testing.T, harness, session, text string) event.Event {
	return ev(t, "", event.SummaryWrittenData{Harness: harness, Session: session, Text: text})
}

func TestListTools(t *testing.T) {
	cs := connect(t, newHome(t, device))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		got[tool.Name] = tool
	}
	for name, readOnly := range map[string]bool{
		"find_tasks": true, "show_task": true, "resume_thread": true,
		"start_task": false, "link_ticket": false, "switch_task": false, "detach": false,
	} {
		tool, ok := got[name]
		if !ok {
			t.Errorf("tool %s missing", name)
			continue
		}
		a := tool.Annotations
		if a == nil || a.ReadOnlyHint != readOnly || a.OpenWorldHint == nil || *a.OpenWorldHint || a.Title == "" {
			t.Errorf("%s annotations = %+v", name, a)
		}
		if !readOnly && (a.DestructiveHint == nil || *a.DestructiveHint) {
			t.Errorf("%s is not marked non-destructive", name)
		}
		if tool.OutputSchema == nil {
			t.Errorf("%s has no output schema", name)
		}
	}
	if len(got) != 7 {
		t.Errorf("got %d tools, want 7", len(got))
	}
	if !got["link_ticket"].Annotations.IdempotentHint || !got["detach"].Annotations.IdempotentHint || got["start_task"].Annotations.IdempotentHint {
		t.Error("idempotent hints are wrong")
	}
}

func TestNotInitialized(t *testing.T) {
	cs := connect(t, t.TempDir())
	msg := callTool(t, cs, "find_tasks", map[string]any{}, nil)
	if !strings.Contains(msg, "not initialized") || !strings.Contains(msg, "skein init") {
		t.Errorf("find_tasks before init = %q", msg)
	}
}

type startOut struct {
	ID             string          `json:"id"`
	ShortID        string          `json:"short_id"`
	Title          string          `json:"title"`
	State          string          `json:"state"`
	Created        bool            `json:"created"`
	TicketLinked   bool            `json:"ticket_linked"`
	SegmentStarted bool            `json:"segment_started"`
	Thread         *task.ThreadRef `json:"thread"`
}

func TestTools(t *testing.T) {
	home := newHome(t, device)
	appendRaw(t, home,
		seen(t, "claude", "s-local", "/work/app"),
		summary(t, "claude", "s-local", "pagination done, timezone bug left"),
		seen(t, "codex", "c-1", "/tmp/it's here"),
	)
	// A thread of another device, fetched into this repository.
	other := newHome(t, "desk-1")
	appendRaw(t, other, seen(t, "codex", "s-remote", "/home/desk/app"), summary(t, "codex", "s-remote", "remote handoff"))
	if out, err := exec.Command("git", "--git-dir", store.RepoPath(home), "fetch", "-q", store.RepoPath(other),
		"+"+store.DeviceRef("desk-1")+":"+store.RemoteRef("desk-1")).CombinedOutput(); err != nil {
		t.Fatalf("fetch: %v: %s", err, out)
	}
	cs := connect(t, home)

	// start_task creates, links and moves the session.
	var first startOut
	mustCall(t, cs, "start_task", map[string]any{"title": "Export invoices", "ticket": "bla-733", "session": "session:s-local"}, &first)
	if !first.Created || !first.TicketLinked || !first.SegmentStarted || first.Title != "Export invoices" || first.State != "open" ||
		first.Thread == nil || first.Thread.Harness != "claude" {
		t.Fatalf("start_task = %+v", first)
	}
	// Again for the same ticket: the open task is reused.
	var again startOut
	mustCall(t, cs, "start_task", map[string]any{"title": "something else", "ticket": "linear:BLA-733", "session": "s-local"}, &again)
	if again.Created || again.TicketLinked || again.SegmentStarted || again.ID != first.ID {
		t.Fatalf("start_task again = %+v, want reuse of %s", again, first.ID)
	}
	// force_new creates another one; without a title the ticket names it.
	var forced startOut
	mustCall(t, cs, "start_task", map[string]any{"ticket": "BLA-733", "force_new": true}, &forced)
	if !forced.Created || forced.ID == first.ID || forced.Title != "BLA-733" || forced.SegmentStarted {
		t.Fatalf("start_task force_new = %+v", forced)
	}
	if msg := callTool(t, cs, "start_task", map[string]any{"title": "x", "session": "nope"}, nil); !strings.Contains(msg, "not seen") {
		t.Errorf("start_task with an unknown session = %q", msg)
	}

	// link_ticket is idempotent.
	var link task.LinkResult
	mustCall(t, cs, "link_ticket", map[string]any{"task": first.ShortID, "ticket": "BLA-9", "url": "https://linear.app/acme/issue/BLA-9"}, &link)
	if len(link.Changed.Tickets) != 1 || link.Changed.Tickets[0].Provider != "linear" {
		t.Fatalf("link_ticket = %+v", link)
	}
	mustCall(t, cs, "link_ticket", map[string]any{"task": first.ID, "ticket": "linear:bla-9"}, &link)
	if len(link.Changed.Tickets) != 0 || len(link.Unchanged.Tickets) != 1 {
		t.Fatalf("link_ticket again = %+v", link)
	}

	// find_tasks searches, with the 3 most recent threads.
	var found FindTasksOutput
	mustCall(t, cs, "find_tasks", map[string]any{"query": "invoices"}, &found)
	if len(found.Tasks) != 1 || found.Tasks[0].ID != first.ID || !slices.Contains(found.Tasks[0].Tickets, "linear:BLA-9") {
		t.Fatalf("find_tasks = %+v", found)
	}
	if th := found.Tasks[0].RecentThreads; len(th) != 1 || th[0].Session != "s-local" || !th[0].Local || th[0].Summary == "" {
		t.Errorf("recent threads = %+v", th)
	}
	mustCall(t, cs, "find_tasks", map[string]any{"query": "timezone"}, &found)
	if len(found.Tasks) != 1 || found.Tasks[0].ID != first.ID {
		t.Errorf("find_tasks by summary = %+v", found)
	}
	mustCall(t, cs, "find_tasks", map[string]any{}, &found)
	if len(found.Tasks) != 2 || found.Tasks[0].ID != forced.ID {
		t.Errorf("find_tasks newest first = %+v", found)
	}
	if msg := callTool(t, cs, "find_tasks", map[string]any{"status": "done"}, nil); !strings.Contains(msg, "open, closed or all") {
		t.Errorf("find_tasks bad status = %q", msg)
	}

	// show_task by ticket key, with every thread.
	var shown ShowTaskOutput
	mustCall(t, cs, "show_task", map[string]any{"task": "bla-9"}, &shown)
	if shown.ID != first.ID || len(shown.Tickets) != 2 || len(shown.Threads) != 1 || !shown.Threads[0].Local || !shown.Threads[0].Current {
		t.Fatalf("show_task = %+v", shown)
	}
	if msg := callTool(t, cs, "show_task", map[string]any{"task": "BLA-404"}, nil); !strings.Contains(msg, "no task") {
		t.Errorf("show_task of an unknown ticket = %q", msg)
	}

	// Both carry the status derived from the task's pull requests.
	if shown.Status != index.StateActive {
		t.Errorf("show_task status before any pull request = %q", shown.Status)
	}
	appendRaw(t, home,
		ev(t, first.ID, event.PRLinkedData{Provider: "github", Repo: "github.com/acme/app", Number: 7}),
		ev(t, first.ID, event.PRRefreshedData{Provider: "github", Repo: "github.com/acme/app", Number: 7, State: "open", Title: "Export"}),
	)
	mustCall(t, cs, "show_task", map[string]any{"task": first.ID}, &shown)
	if shown.Status != index.StateInReview || len(shown.PullRequests) != 1 ||
		shown.PullRequests[0].Status != "open" || shown.PullRequests[0].Title != "Export" {
		t.Errorf("show_task with an open pull request = %+v, %+v", shown.Status, shown.PullRequests)
	}
	mustCall(t, cs, "find_tasks", map[string]any{"query": "invoices"}, &found)
	if len(found.Tasks) != 1 || found.Tasks[0].Status != index.StateInReview || found.Tasks[0].State != "open" {
		t.Errorf("find_tasks with an open pull request = %+v", found.Tasks)
	}

	// switch_task moves the session, once, and fails closed.
	var sw SwitchTaskOutput
	mustCall(t, cs, "switch_task", map[string]any{"task": forced.ShortID, "session": "session:s-local"}, &sw)
	if !sw.Switched || sw.ID != forced.ID || sw.Previous == nil || sw.Previous.ID != first.ID {
		t.Fatalf("switch_task = %+v", sw)
	}
	mustCall(t, cs, "switch_task", map[string]any{"task": forced.ID, "session": "s-local"}, &sw)
	if sw.Switched {
		t.Errorf("switch_task again = %+v", sw)
	}
	for _, args := range []map[string]any{
		{"task": first.ID},
		{"task": first.ID, "session": "session:"},
		{"task": first.ID, "session": "missing"},
		{"task": first.ID, "session": "s-local", "harness": "codex"},
	} {
		if msg := callTool(t, cs, "switch_task", args, nil); !strings.Contains(msg, "session") {
			t.Errorf("switch_task(%v) = %q, want a session error", args, msg)
		}
	}
	mustCall(t, cs, "show_task", map[string]any{"task": first.ID}, &shown)
	if len(shown.Threads) != 1 || shown.Threads[0].Current {
		t.Errorf("first task's thread after the switch = %+v", shown.Threads)
	}

	// resume_thread: local threads get a quoted command, remote ones none.
	var res ResumeThreadOutput
	mustCall(t, cs, "resume_thread", map[string]any{"session": "s-local"}, &res)
	if !res.Local || res.Command != "cd '/work/app' && claude -r s-local" || res.Task == nil || res.Task.ID != forced.ID {
		t.Errorf("resume local claude = %+v", res)
	}
	mustCall(t, cs, "resume_thread", map[string]any{"session": "c-1"}, &res)
	if !res.Local || res.Command != `codex resume -C '/tmp/it'\''s here' c-1` {
		t.Errorf("resume local codex = %+v", res)
	}
	res = ResumeThreadOutput{}
	mustCall(t, cs, "resume_thread", map[string]any{"session": "s-remote"}, &res)
	if res.Local || res.Command != "" || res.Task != nil || res.Device != "desk-1" || res.Summary != "remote handoff" || !strings.Contains(res.Guidance, "handoff") {
		t.Errorf("resume remote = %+v", res)
	}
	mustCall(t, cs, "resume_thread", map[string]any{"task": forced.ShortID}, &res)
	if res.Session != "s-local" || !res.Local {
		t.Errorf("resume by task = %+v", res)
	}
	if msg := callTool(t, cs, "resume_thread", map[string]any{}, nil); msg == "" {
		t.Error("resume_thread without a session or task succeeded")
	}
}

func TestSwitchToClosedTask(t *testing.T) {
	home := newHome(t, device)
	appendRaw(t, home, seen(t, "claude", "s1", "/w"))
	cs := connect(t, home)
	var st startOut
	mustCall(t, cs, "start_task", map[string]any{"title": "done already"}, &st)
	appendRaw(t, home, event.Event{Type: event.TaskClosed, Task: st.ID})
	if msg := callTool(t, cs, "switch_task", map[string]any{"task": st.ID, "session": "s1"}, nil); !strings.Contains(msg, "closed") {
		t.Errorf("switch to a closed task = %q", msg)
	}
}

func TestSeesOtherProcessesWrites(t *testing.T) {
	home := newHome(t, device)
	cs := connect(t, home)
	var found FindTasksOutput
	mustCall(t, cs, "find_tasks", map[string]any{}, &found)
	if len(found.Tasks) != 0 {
		t.Fatalf("find_tasks on an empty log = %+v", found)
	}

	// Written by another process, not folded into the index yet.
	appendRaw(t, home, ev(t, "01JABCDEFGHJKMNPQRSTVWXYZ0", event.TaskCreatedData{Title: "from another process"}))
	mustCall(t, cs, "find_tasks", map[string]any{"query": "another"}, &found)
	if len(found.Tasks) != 1 || found.Tasks[0].Title != "from another process" {
		t.Fatalf("find_tasks after another process wrote = %+v", found)
	}

	// Written by another process through its own index.
	s, err := opener(home)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Tasks.Create(context.Background(), "second writer"); err != nil {
		t.Fatal(err)
	}
	mustCall(t, cs, "find_tasks", map[string]any{}, &found)
	if len(found.Tasks) != 2 || found.Tasks[0].Title != "second writer" {
		t.Errorf("find_tasks after a second writer = %+v", found)
	}
}

func TestResumeCommand(t *testing.T) {
	for _, c := range []struct{ harness, session, cwd, want string }{
		{"claude", "0c1d-2e", "/a b", "cd '/a b' && claude -r 0c1d-2e"},
		{"codex", "019a", "/x/it's", `codex resume -C '/x/it'\''s' 019a`},
		{"claude", "a;rm -rf", "/w", `cd '/w' && claude -r 'a;rm -rf'`},
	} {
		got, err := ResumeCommand(c.harness, c.session, c.cwd)
		if err != nil || got != c.want {
			t.Errorf("ResumeCommand(%q, %q, %q) = %q, %v; want %q", c.harness, c.session, c.cwd, got, err, c.want)
		}
	}
	if _, err := ResumeCommand("emacs", "x", "/w"); err == nil {
		t.Error("ResumeCommand of an unknown harness succeeded")
	}
}

func TestRetroactiveFirstSegmentMCP(t *testing.T) {
	home := newHome(t, device)
	usd := func(v float64) *float64 { return &v }
	appendRaw(t, home,
		seen(t, "claude", "s-start", "/w"),
		ev(t, "", event.UsageReportedData{
			Harness: "claude", Session: "s-start", Segment: "", Model: "claude-sonnet-4-5",
			Input: 2000, Output: 400, RuntimeMs: 4000, CostUSD: usd(1.50),
		}),
		seen(t, "claude", "s-switch", "/w"),
		ev(t, "", event.UsageReportedData{
			Harness: "claude", Session: "s-switch", Segment: "", Model: "claude-sonnet-4-5",
			Input: 900, Output: 100, RuntimeMs: 2000, CostUSD: usd(0.80),
		}),
		seen(t, "claude", "s-detached", "/w"),
		ev(t, "", event.UsageReportedData{
			Harness: "claude", Session: "s-detached", Segment: "", Model: "claude-sonnet-4-5",
			Input: 500, Output: 50, RuntimeMs: 1000, CostUSD: usd(0.45),
		}),
		ev(t, "", event.SegmentDetachedData{Harness: "claude", Session: "s-detached"}),
	)
	cs := connect(t, home)

	// 1. start_task on untasked thread claims pre-segment usage retroactively.
	var taskA startOut
	mustCall(t, cs, "start_task", map[string]any{"title": "Task A", "session": "s-start"}, &taskA)
	if !taskA.SegmentStarted {
		t.Fatalf("start_task = %+v", taskA)
	}
	var shownA ShowTaskOutput
	mustCall(t, cs, "show_task", map[string]any{"task": taskA.ID}, &shownA)
	if shownA.Cost.Input != 2000 || shownA.Cost.CostUSD == nil || *shownA.Cost.CostUSD != 1.50 {
		t.Errorf("show_task A cost = %+v, want input=2000 cost=$1.50", shownA.Cost)
	}

	// 2. switch_task on untasked thread claims pre-segment usage retroactively.
	var taskB startOut
	mustCall(t, cs, "start_task", map[string]any{"title": "Task B"}, &taskB)
	var sw SwitchTaskOutput
	mustCall(t, cs, "switch_task", map[string]any{"task": taskB.ID, "session": "s-switch"}, &sw)
	if !sw.Switched || sw.Previous != nil {
		t.Fatalf("switch_task B = %+v", sw)
	}
	var shownB ShowTaskOutput
	mustCall(t, cs, "show_task", map[string]any{"task": taskB.ID}, &shownB)
	if shownB.Cost.Input != 900 || shownB.Cost.CostUSD == nil || *shownB.Cost.CostUSD != 0.80 {
		t.Errorf("show_task B cost = %+v, want input=900 cost=$0.80", shownB.Cost)
	}

	// 3. Switching s-switch to task C is non-retroactive; task B keeps its usage.
	var taskC startOut
	mustCall(t, cs, "start_task", map[string]any{"title": "Task C"}, &taskC)
	mustCall(t, cs, "switch_task", map[string]any{"task": taskC.ID, "session": "s-switch"}, &sw)
	if !sw.Switched || sw.Previous == nil || sw.Previous.ID != taskB.ID {
		t.Fatalf("switch_task C = %+v", sw)
	}
	var shownC ShowTaskOutput
	mustCall(t, cs, "show_task", map[string]any{"task": taskC.ID}, &shownC)
	if shownC.Cost.Input != 0 || shownC.Cost.CostUSD != nil {
		t.Errorf("show_task C cost = %+v, want 0", shownC.Cost)
	}

	// 4. Explicitly detached thread calling start_task is non-retroactive.
	var taskD startOut
	mustCall(t, cs, "start_task", map[string]any{"title": "Task D", "session": "s-detached"}, &taskD)
	if !taskD.SegmentStarted {
		t.Fatalf("start_task D = %+v", taskD)
	}
	var shownD ShowTaskOutput
	mustCall(t, cs, "show_task", map[string]any{"task": taskD.ID}, &shownD)
	if shownD.Cost.Input != 0 || shownD.Cost.CostUSD != nil {
		t.Errorf("show_task D cost = %+v, want 0 (detached usage must stay ad-hoc)", shownD.Cost)
	}

	// Verify segment flags in the index directly.
	ix, err := index.Open(context.Background(), index.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	for _, tc := range []struct {
		session string
		want    []bool
	}{
		{"s-start", []bool{true}},
		{"s-switch", []bool{true, false}},
		{"s-detached", []bool{false}},
	} {
		segs, err := ix.ThreadSegments(context.Background(), "claude", tc.session)
		if err != nil {
			t.Fatal(err)
		}
		if len(segs) != len(tc.want) {
			t.Fatalf("%s: got %d segments, want %d", tc.session, len(segs), len(tc.want))
		}
		for i, seg := range segs {
			if seg.Retroactive != tc.want[i] || seg.Via != event.ViaExplicit {
				t.Errorf("%s seg[%d] = {retroactive:%v via:%q}, want {retroactive:%v via:%q}",
					tc.session, i, seg.Retroactive, seg.Via, tc.want[i], event.ViaExplicit)
			}
		}
	}
}

func TestDetachTool(t *testing.T) {
	home := newHome(t, device)
	appendRaw(t, home, seen(t, "claude", "s-det", "/work/app"))
	cs := connect(t, home)

	var started StartTaskOutput
	mustCall(t, cs, "start_task", map[string]any{"title": "Export CSV", "session": "session:s-det"}, &started)

	// Detach removes the session from its task and returns previous.
	var det task.DetachResult
	mustCall(t, cs, "detach", map[string]any{"session": "session:s-det"}, &det)
	if !det.Detached || det.Previous == nil || det.Previous.ID != started.ID || det.Thread.Session != "s-det" {
		t.Fatalf("detach = %+v, want detached from %s", det, started.ID)
	}

	// Second detach is idempotent (writes nothing, Detached=false).
	var again task.DetachResult
	mustCall(t, cs, "detach", map[string]any{"session": "s-det"}, &again)
	if again.Detached {
		t.Fatalf("second detach = %+v, want Detached=false", again)
	}

	// Unknown session fails closed.
	if msg := callTool(t, cs, "detach", map[string]any{"session": "unknown-999"}, nil); !strings.Contains(msg, "unknown") {
		t.Errorf("unknown session error = %q, want unknown", msg)
	}
}
