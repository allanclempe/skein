package resolve

import (
	"context"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/gitrepo"
)

func TestResolveDetachedStaysUntasked(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	brTask := f.task("branch task")
	tkTask := f.task("ticket task")
	f.add(tkTask, event.TicketLinkedData{Provider: "linear", Key: "BLA-42"})
	f.thread("s-other", "feat/bla-42-work", "/work/app", brTask)

	// Session s-det was on brTask, then explicitly detached.
	f.thread("s-det", "feat/bla-42-work", "/work/app", brTask)
	f.add("", event.SegmentDetachedData{Harness: event.HarnessClaude, Session: "s-det"})

	cfg := &config.Config{Tickets: config.Tickets{Prefixes: map[string]string{"BLA": "linear"}}}
	r := New(f.index, cfg)
	r.inspect = fakeGit(map[string]gitrepo.Info{
		"/work/app":    {Repo: repo, Worktree: "/work/app", Branch: "feat/bla-42-work"},
		"/wt/app-link": {Repo: repo, Worktree: "/wt/app-link", Branch: "feat/bla-42-work", Linked: true},
	})

	// Detached session stays Unattached across resumes/compaction even on a
	// bound branch, ticket branch, or linked worktree.
	for _, cwd := range []string{"/work/app", "/wt/app-link"} {
		res, err := r.Resolve(ctx, Input{Harness: event.HarnessClaude, Session: "s-det", Device: device, Cwd: cwd})
		if err != nil {
			t.Fatal(err)
		}
		if res.Source != Unattached || res.Task != nil || res.Create != "" {
			t.Errorf("detached session in %s = %+v; want Unattached", cwd, res)
		}
	}
}

func TestResolveDeferPrimaryBranch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	brTask := f.task("feature branch task")
	tkTask := f.task("ticket branch task")
	wtTask := f.task("worktree task")
	f.add(tkTask, event.TicketLinkedData{Provider: "linear", Key: "BLA-77"})
	f.thread("s-br", "feat-alpha", "/work/app", brTask)
	f.thread("s-tk", "feat/bla-77-impl", "/work/app", tkTask)
	f.thread("s-wt", "feat-wt", "/wt/linked", wtTask)

	cfg := &config.Config{Tickets: config.Tickets{Prefixes: map[string]string{"BLA": "linear"}}}
	r := New(f.index, cfg)
	r.inspect = fakeGit(map[string]gitrepo.Info{
		"/work/app-br": {Repo: repo, Worktree: "/work/app", Branch: "feat-alpha", Linked: false},
		"/work/app-tk": {Repo: repo, Worktree: "/work/app", Branch: "feat/bla-77-impl", Linked: false},
		"/wt/linked":   {Repo: repo, Worktree: "/wt/linked", Branch: "feat-wt", Linked: true},
	})

	// 1. Primary checkout + DeferPrimaryBranch: non-ticket branch match is deferred.
	res, err := r.Resolve(ctx, Input{
		Harness: event.HarnessClaude, Session: "new", Device: device,
		Cwd: "/work/app-br", DeferPrimaryBranch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != Unattached || res.Task != nil || !res.Deferred {
		t.Errorf("primary checkout deferred = %+v; want Unattached, Deferred=true", res)
	}

	// 2. Primary checkout + DeferPrimaryBranch: ticket branch still binds eagerly via ticket.
	res, err = r.Resolve(ctx, Input{
		Harness: event.HarnessClaude, Session: "new", Device: device,
		Cwd: "/work/app-tk", DeferPrimaryBranch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != FromTicket || res.Task == nil || res.Task.ID != tkTask || res.Deferred {
		t.Errorf("primary checkout ticket branch = %+v; want FromTicket(%s)", res, tkTask)
	}

	// 3. Linked worktree + DeferPrimaryBranch: binds eagerly!
	res, err = r.Resolve(ctx, Input{
		Harness: event.HarnessClaude, Session: "new", Device: device,
		Cwd: "/wt/linked", DeferPrimaryBranch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if (res.Source != FromBranch && res.Source != FromWorktree) || res.Task == nil || res.Task.ID != wtTask || res.Deferred {
		t.Errorf("linked worktree = %+v; want eager match for %s", res, wtTask)
	}

	// 4. Primary checkout with DeferPrimaryBranch=false (e.g. on Stop): binds via branch.
	res, err = r.Resolve(ctx, Input{
		Harness: event.HarnessClaude, Session: "new", Device: device,
		Cwd: "/work/app-br", DeferPrimaryBranch: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != FromBranch || res.Task == nil || res.Task.ID != brTask || res.Deferred {
		t.Errorf("primary checkout on Stop = %+v; want FromBranch(%s)", res, brTask)
	}
}

func TestRecorderWritesSegmentVia(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	brTask := f.task("branch task")
	f.thread("s-seed", "feat-alpha", "/work/app", brTask)

	cfg := &config.Config{Tickets: config.Tickets{Prefixes: map[string]string{"BLA": "linear"}}}
	rec := NewRecorder(f.store, f.index, cfg)
	rec.now = func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) }
	rec.resolver.inspect = fakeGit(map[string]gitrepo.Info{
		"/work/app-br": {Repo: repo, Worktree: "/work/app", Branch: "feat-alpha"},
		"/work/app-tk": {Repo: repo, Worktree: "/work/app", Branch: "feat/bla-99-new"},
	})

	// Branch match writes via: "branch".
	if _, r, err := rec.Record(ctx, Input{Harness: "claude", Session: "s-br", Device: device, Cwd: "/work/app-br"}); err != nil || !r.SegmentStarted {
		t.Fatalf("Record(branch) = %+v, %v", r, err)
	}
	segs, err := f.index.ThreadSegments(ctx, "claude", "s-br")
	if err != nil || len(segs) != 1 || segs[0].Via != event.ViaBranch {
		t.Fatalf("s-br segments = %+v, %v; want via=%q", segs, err, event.ViaBranch)
	}

	// Ticket match writes via: "ticket".
	if _, r, err := rec.Record(ctx, Input{Harness: "claude", Session: "s-tk", Device: device, Cwd: "/work/app-tk"}); err != nil || !r.SegmentStarted {
		t.Fatalf("Record(ticket) = %+v, %v", r, err)
	}
	segs, err = f.index.ThreadSegments(ctx, "claude", "s-tk")
	if err != nil || len(segs) != 1 || segs[0].Via != event.ViaTicket {
		t.Fatalf("s-tk segments = %+v, %v; want via=%q", segs, err, event.ViaTicket)
	}
}
