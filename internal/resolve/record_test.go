package resolve

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/task"
)

var ticketConfig = &config.Config{
	Device:  config.Device{ID: device},
	Tickets: config.Tickets{Prefixes: map[string]string{"BLA": "linear"}},
}

var started = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// recorder returns a recorder over s and ix whose git answers from dirs.
func recorder(s *store.Store, ix *index.Index, dirs map[string]gitrepo.Info) *Recorder {
	r := NewRecorder(s, ix, ticketConfig)
	r.resolver.inspect = fakeGit(dirs)
	r.now = func() time.Time { return started }
	return r
}

// typeCounts counts the events of each type in the log.
func typeCounts(t *testing.T, s *store.Store) map[event.Type]int {
	t.Helper()
	read, err := s.ReadAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n := map[event.Type]int{}
	for _, e := range read.Events {
		n[e.Type]++
	}
	return n
}

func record(t *testing.T, r *Recorder, in Input) (Resolution, Recorded) {
	t.Helper()
	res, rec, err := r.Record(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return res, rec
}

func TestRecordIsIdempotent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	git := map[string]gitrepo.Info{
		"/work/app":   {Repo: repo, Worktree: "/work/app", Branch: "feat/bla-733-export-csv"},
		"/work/app/x": {Repo: repo, Worktree: "/work/app", Branch: "feat/bla-733-export-csv"},
		"/work/main":  {Repo: repo, Worktree: "/work/main", Branch: "main"},
	}
	r := recorder(f.store, f.index, git)
	s1 := Input{Harness: event.HarnessClaude, Session: "s1", Device: device, Cwd: "/work/app"}

	// A ticket-key branch without a task: one batch creates the task,
	// links the ticket, sees the thread and starts its segment.
	res, rec := record(t, r, s1)
	if res.Source != FromTicket || res.Task == nil || res.Task.Title != "BLA-733: export csv" || res.Create != "" ||
		rec != (Recorded{TaskCreated: true, ThreadSeen: true, SegmentStarted: true}) {
		t.Fatalf("first Record = %+v, %+v", res, rec)
	}
	created := res.Task.ID
	if n, c := typeCounts(t, f.store), commits(t, f); c != "1" || len(n) != 4 {
		t.Errorf("first Record wrote %s batches of %v, want one of 4 events", c, n)
	}
	links, err := f.index.TicketLinks(ctx, created)
	if err != nil || len(links) != 1 || links[0].Provider != "linear" || links[0].Key != "BLA-733" {
		t.Errorf("ticket links = %+v, %v", links, err)
	}
	th, _, _ := f.index.Thread(ctx, event.HarnessClaude, "s1")
	if th.Cwd != "/work/app" || th.Branch != "feat/bla-733-export-csv" || th.Repo != repo ||
		th.Worktree != "/work/app" || !th.StartedAt.Equal(started) || th.Task != created {
		t.Errorf("thread = %+v", th)
	}

	// Again: the session's own task, nothing written.
	for range 2 {
		res, rec = record(t, r, s1)
		if res.Source != FromSession || res.Task.ID != created || rec.Any() {
			t.Errorf("repeated Record = %+v, %+v", res, rec)
		}
	}

	// A new cwd sees the thread again, keeping when it started; no new
	// segment.
	r.now = func() time.Time { return started.Add(time.Hour) }
	moved := s1
	moved.Cwd = "/work/app/x"
	if _, rec = record(t, r, moved); rec != (Recorded{ThreadSeen: true}) {
		t.Errorf("Record after a cwd change = %+v", rec)
	}
	if th, _, _ := f.index.Thread(ctx, event.HarnessClaude, "s1"); th.Cwd != "/work/app/x" || !th.StartedAt.Equal(started) {
		t.Errorf("thread after a cwd change = %+v", th)
	}

	// Another session on the branch joins the task without creating one.
	res, rec = record(t, r, Input{Harness: event.HarnessCodex, Session: "s2", Device: device, Cwd: "/work/app"})
	if res.Source != FromBranch || res.Task.ID != created || rec != (Recorded{ThreadSeen: true, SegmentStarted: true}) {
		t.Errorf("second session = %+v, %+v", res, rec)
	}

	// An unattached session is seen once, with no segment.
	main := Input{Harness: event.HarnessClaude, Session: "s3", Device: device, Cwd: "/work/main"}
	for i, want := range []Recorded{{ThreadSeen: true}, {}} {
		if res, rec = record(t, r, main); res.Source != Unattached || res.Task != nil || rec != want {
			t.Errorf("unattached Record %d = %+v, %+v; want %+v", i, res, rec, want)
		}
	}

	// --branch names the branch instead of git.
	res, rec = record(t, r, Input{Harness: event.HarnessClaude, Session: "s3", Device: device, Cwd: "/work/main", Branch: "bla-733"})
	if res.Source != FromTicket || res.Task.ID != created || rec != (Recorded{ThreadSeen: true, SegmentStarted: true}) {
		t.Errorf("Record with a branch = %+v, %+v", res, rec)
	}

	n := typeCounts(t, f.store)
	if n[event.TaskCreated] != 1 || n[event.TicketLinked] != 1 || n[event.SegmentStarted] != 3 || n[event.ThreadSeen] != 5 {
		t.Errorf("events = %v", n)
	}
}

// commits counts the commits, one per batch, on the device ref.
func commits(t *testing.T, f *fixture) string {
	t.Helper()
	out, err := exec.Command("git", "--git-dir", store.RepoPath(f.home), "rev-list", "--count", f.store.Ref()).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestRecordMovesASessionOffAClosedTask(t *testing.T) {
	f := newFixture(t)
	old := f.task("old")
	f.thread("s1", "feat/bla-9", "/work/app", old)
	f.add(old, event.TaskClosedData{})
	r := recorder(f.store, f.index, map[string]gitrepo.Info{"/work/app": {Repo: repo, Worktree: "/work/app", Branch: "feat/bla-9"}})

	res, rec := record(t, r, Input{Harness: event.HarnessClaude, Session: "s1", Device: device, Cwd: "/work/app"})
	if res.Source != FromTicket || res.Task == nil || res.Task.ID == old || rec != (Recorded{TaskCreated: true, SegmentStarted: true}) {
		t.Errorf("Record = %+v, %+v", res, rec)
	}
}

func TestRecordWithoutAThread(t *testing.T) {
	f := newFixture(t)
	r := recorder(f.store, f.index, map[string]gitrepo.Info{"/work/app": {Repo: repo, Worktree: "/work/app", Branch: "bla-5"}})
	in := Input{Device: device, Cwd: "/work/app"}
	if res, rec := record(t, r, in); res.Task == nil || rec != (Recorded{TaskCreated: true}) {
		t.Errorf("Record without a thread = %+v, %+v", res, rec)
	}
	if res, rec := record(t, r, in); res.Source != FromTicket || rec.Any() {
		t.Errorf("Record without a thread again = %+v, %+v", res, rec)
	}
}

func TestPeekWritesNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	r := recorder(f.store, f.index, map[string]gitrepo.Info{"/work/app": {Repo: repo, Worktree: "/work/app", Branch: "bla-5-x"}})
	res, err := r.Peek(ctx, Input{Harness: event.HarnessClaude, Session: "s1", Device: device, Cwd: "/work/app"})
	if err != nil || res.Source != FromTicket || res.Create != "BLA-5: x" || res.Task != nil {
		t.Errorf("Peek = %+v, %v", res, err)
	}
	if refs, err := f.store.Refs(ctx); err != nil || len(refs) != 0 {
		t.Errorf("refs after Peek = %v, %v", refs, err)
	}
}

func TestRecordRejectsBadInput(t *testing.T) {
	f := newFixture(t)
	r := recorder(f.store, f.index, nil)
	for _, in := range []Input{
		{Harness: event.HarnessClaude, Cwd: "/w"},
		{Session: "s1", Cwd: "/w"},
		{Harness: "gpt", Session: "s1", Cwd: "/w"},
		{Harness: event.HarnessClaude, Session: "s1"},
		{Cwd: "relative"},
	} {
		if _, _, err := r.Record(context.Background(), in); err == nil {
			t.Errorf("Record(%+v) succeeded", in)
		}
		if _, err := r.Peek(context.Background(), in); err == nil {
			t.Errorf("Peek(%+v) succeeded", in)
		}
	}
}

// TestConcurrentRecordsCreateOneTask runs resolves on the same ticket-key
// branch at once, each with its own store and index as separate hook
// processes have: exactly one creates the task, every one joins it.
func TestConcurrentRecordsCreateOneTask(t *testing.T) {
	f := newFixture(t)
	git := map[string]gitrepo.Info{"/work/app": {Repo: repo, Worktree: "/work/app", Branch: "feat/bla-42-race"}}
	const n = 6
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		ids  = map[string]bool{}
		made int
		errs []error
	)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.Background()
			s, err := store.Open(f.home)
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}
			ix, err := index.Open(ctx, index.Path(f.home))
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}
			defer ix.Close()
			res, rec, err := recorder(s, ix, git).Record(ctx, Input{
				Harness: event.HarnessClaude, Session: fmt.Sprintf("s%d", i), Device: device, Cwd: "/work/app",
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			ids[res.Task.ID] = true
			if rec.TaskCreated {
				made++
			}
			if !rec.SegmentStarted {
				errs = append(errs, fmt.Errorf("session s%d started no segment", i))
			}
		}()
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if len(ids) != 1 || made != 1 {
		t.Errorf("concurrent Records resolved to %d tasks, %d created; want 1 and 1", len(ids), made)
	}
	if c := typeCounts(t, f.store); c[event.TaskCreated] != 1 || c[event.SegmentStarted] != n {
		t.Errorf("events = %v", c)
	}
}

func TestContextLine(t *testing.T) {
	usd := 3.1
	full := TaskSummary{
		ShortID: "1v6r4xna", Title: "Export invoices as CSV",
		Tickets: []task.Ticket{{Provider: "linear", Key: "BLA-733"}, {Provider: "", Key: "BLA-733"}, {Provider: "jira", Key: "OPS-2"}},
		PullRequests: []task.PullRequest{
			{Provider: "github", Repo: repo, Number: 88, State: "open"},
			{Provider: "github", Repo: repo, Number: 90},
		},
		EarlierThreads: 4,
		LastSummary:    "pagination done,\n  timezone bug left",
		CostUSD:        &usd,
	}
	want := `[skein] Task "Export invoices as CSV" (1v6r4xna) · BLA-733, OPS-2 · PR #88 (open), PR #90` + "\n" +
		`        4 earlier threads · last: "pagination done, timezone bug left" · $3.10 so far`
	if got := full.Context(); got != want {
		t.Errorf("full context =\n%s\nwant\n%s", got, want)
	}

	partial := TaskSummary{ShortID: "abcd", Title: "T", EarlierThreads: 1, CostUSD: &usd, CostEstimated: true, CostUnknown: true}
	if got, want := partial.Context(), "[skein] Task \"T\" (abcd)\n        1 earlier thread · ~$3.10 + ? so far"; got != want {
		t.Errorf("partial context = %q, want %q", got, want)
	}
	unknown := TaskSummary{ShortID: "abcd", Title: "T", CostUnknown: true}
	if got, want := unknown.Context(), "[skein] Task \"T\" (abcd)\n        ? so far"; got != want {
		t.Errorf("unknown cost context = %q, want %q", got, want)
	}
	bare := TaskSummary{ShortID: "abcd", Title: "T"}
	if got := bare.Context(); got != `[skein] Task "T" (abcd)` {
		t.Errorf("bare context = %q", got)
	}
	long := TaskSummary{ShortID: "abcd", Title: "T", LastSummary: strings.Repeat("é", 150)}
	line := strings.SplitN(long.Context(), "\n", 2)[1]
	if !strings.HasSuffix(line, `…"`) || strings.Count(line, "é") != summaryMax-1 {
		t.Errorf("long summary line = %q", line)
	}
}
