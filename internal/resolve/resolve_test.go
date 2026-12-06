package resolve

import (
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
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

const (
	device = "laptop-7f3a"
	repo   = "github.com/acme/app"
)

// isolate points git at empty configs and a fixed identity.
func isolate(t *testing.T) {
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
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
}

// fixture is a data directory whose index holds what its events fold to.
type fixture struct {
	t     *testing.T
	home  string
	store *store.Store
	index *index.Index
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	isolate(t)
	ctx := context.Background()
	home := t.TempDir()
	if _, err := store.InitRepo(ctx, home); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(home, &config.Config{Device: config.Device{ID: device}}); err != nil {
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
	return &fixture{t: t, home: home, store: s, index: ix}
}

// add appends one event, later than every earlier one, and folds it.
func (f *fixture) add(task string, p event.Payload) {
	f.t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		f.t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := f.store.AppendEvents(ctx, []event.Event{{Type: p.EventType(), Task: task, Data: raw}}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.index.Sync(ctx, f.store); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) task(title string) string {
	id := taskid.New()
	f.add(id, event.TaskCreatedData{Title: title})
	return id
}

// thread records a thread seen on branch in worktree, on task.
func (f *fixture) thread(session, branch, worktree, task string) {
	f.add("", event.ThreadSeenData{
		Harness: event.HarnessClaude, Session: session, Cwd: worktree, StartedAt: time.Now().UTC(),
		Branch: branch, Repo: repo, Worktree: worktree,
	})
	f.add(task, event.SegmentStartedData{Harness: event.HarnessClaude, Session: session})
}

// fakeGit answers Inspect from a table of directories.
func fakeGit(dirs map[string]gitrepo.Info) func(context.Context, string) (gitrepo.Info, error) {
	return func(_ context.Context, dir string) (gitrepo.Info, error) {
		info, ok := dirs[dir]
		if !ok {
			return gitrepo.Info{}, fmt.Errorf("%s: %w", dir, gitrepo.ErrNotRepo)
		}
		return info, nil
	}
}

func TestResolve(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sess := f.task("session task")
	br := f.task("branch task")
	brDone := f.task("done branch task")
	onMain := f.task("main task")
	closed := f.task("closed task")
	tk := f.task("ticket task")
	wt := f.task("worktree task")

	f.thread("s-sess", "elsewhere", "/work/app", sess)
	f.thread("s-closed", "feat-closed", "/work/app", closed)
	f.thread("s-br", "feat-x", "/work/app", br)
	f.thread("s-br-done", "feat-done", "/work/app", brDone)
	f.thread("s-main", "main", "/work/app", onMain)
	f.thread("s-brk", "feat/bla-7-part-two", "/work/app", br)
	f.add(closed, event.TicketLinkedData{Provider: "linear", Key: "BLA-9"})
	f.add(closed, event.TaskClosedData{})
	f.add(tk, event.TicketLinkedData{Provider: "linear", Key: "BLA-7"})
	// A task whose pull request is merged has derived state done: new
	// sessions stop binding to it by branch (SKE-39 / ADR 0035).
	f.add(brDone, event.PRLinkedData{Provider: "github", Repo: repo, Number: 5})
	f.add(brDone, event.PRRefreshedData{Provider: "github", Repo: repo, Number: 5, State: event.PRMerged})
	if st, err := f.index.TaskState(ctx, brDone); err != nil || st != index.StateDone {
		t.Fatalf("done branch task state = %q, %v; want done", st, err)
	}
	f.thread("s-wt", "other", "/wt/app-linked", wt) // newest activity

	primary := func(branch string) gitrepo.Info {
		return gitrepo.Info{Repo: repo, Worktree: "/work/app", Branch: branch}
	}
	linked := func(branch string) gitrepo.Info {
		return gitrepo.Info{Repo: repo, Worktree: "/wt/app-linked", Branch: branch, Linked: true}
	}
	unnamed := gitrepo.Info{Worktree: "/new", Branch: "bla-7"}

	cfg := &config.Config{Tickets: config.Tickets{Prefixes: map[string]string{"BLA": "linear", "OS": "jira"}}}
	off := false
	noCreate := &config.Config{Tickets: cfg.Tickets, Resolve: config.Resolve{AutoCreate: &off}}

	for _, tc := range []struct {
		name    string
		cfg     *config.Config
		session string
		git     gitrepo.Info
		source  Source
		task    string
		create  string
		ticket  string
	}{
		// 1. The session's own task wins over everything else.
		{name: "session beats branch", session: "s-sess", git: primary("feat-x"), source: FromSession, task: sess},
		{name: "session beats ticket", session: "s-sess", git: primary("bla-7"), source: FromSession, task: sess, ticket: "BLA-7"},
		// A session on a closed task falls through.
		{name: "closed session task", session: "s-closed", git: primary("feat-x"), source: FromBranch, task: br},

		// 2. Branch and linked worktree.
		{name: "branch", session: "new", git: primary("feat-x"), source: FromBranch, task: br},
		{name: "branch beats ticket", session: "new", git: primary("feat/bla-7-part-two"), source: FromBranch, task: br, ticket: "BLA-7"},
		{name: "branch of a closed task", session: "new", git: primary("feat-closed"), source: Unattached},
		{name: "branch of a done (PR-merged) task", session: "new", git: primary("feat-done"), source: Unattached},
		{name: "branch in another repo", session: "new", git: gitrepo.Info{Repo: "github.com/acme/other", Worktree: "/x", Branch: "feat-x"}, source: Unattached},
		{name: "linked worktree beats ticket", session: "new", git: linked("bla-7-new"), source: FromWorktree, task: wt, ticket: "BLA-7"},
		{name: "linked worktree, newest of branch and worktree", session: "new", git: linked("feat-x"), source: FromWorktree, task: wt},
		{name: "primary checkout is not a worktree match", session: "new", git: gitrepo.Info{Repo: repo, Worktree: "/wt/app-linked", Branch: "bla-7"}, source: FromTicket, task: tk, ticket: "BLA-7"},
		{name: "ignored branch", session: "new", git: primary("main"), source: Unattached},
		{name: "ignored branch in a linked worktree", session: "new", git: linked("main"), source: FromWorktree, task: wt},
		{name: "ignore_branches configured", cfg: &config.Config{Resolve: config.Resolve{IgnoreBranches: []string{"feat-x"}}}, session: "new", git: primary("feat-x"), source: Unattached},
		{name: "ignore_branches glob", cfg: &config.Config{Resolve: config.Resolve{IgnoreBranches: []string{"feat-*"}}}, session: "new", git: primary("feat-x"), source: Unattached},
		{name: "ignore_branches emptied", cfg: &config.Config{Resolve: config.Resolve{IgnoreBranches: []string{}}}, session: "new", git: primary("main"), source: FromBranch, task: onMain},

		// 3. Ticket key.
		{name: "ticket linked to an open task", session: "new", git: primary("feat/bla-7-more"), source: FromTicket, task: tk, ticket: "BLA-7"},
		{name: "ticket creates a task", session: "new", git: primary("feat/bla-733-export-csv"), source: FromTicket, create: "BLA-733: export csv", ticket: "BLA-733"},
		{name: "ticket without a slug", session: "new", git: primary("BLA-733"), source: FromTicket, create: "BLA-733", ticket: "BLA-733"},
		{name: "ticket of a closed task creates", session: "new", git: primary("bla-9-again"), source: FromTicket, create: "BLA-9: again", ticket: "BLA-9"},
		{name: "auto_create off", cfg: noCreate, session: "new", git: primary("bla-733-x"), source: Unattached, ticket: "BLA-733"},
		{name: "prefix inside a word", session: "new", git: primary("fix/macos-15"), source: Unattached},
		{name: "unconfigured prefix", cfg: &config.Config{}, session: "new", git: primary("bla-7"), source: Unattached},
		{name: "ticket on an ignored branch", cfg: &config.Config{Tickets: cfg.Tickets, Resolve: config.Resolve{IgnoreBranches: []string{"bla-7"}}}, session: "new", git: primary("bla-7"), source: Unattached},
		{name: "repository without a name", session: "new", git: unnamed, source: FromTicket, task: tk, ticket: "BLA-7"},

		// 4. Nothing.
		{name: "unknown branch", session: "new", git: primary("feat-q"), source: Unattached},
		{name: "no session, no git", source: Unattached},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg
			if tc.cfg != nil {
				c = tc.cfg
			}
			r := New(f.index, c)
			dirs := map[string]gitrepo.Info{}
			in := Input{Harness: event.HarnessClaude, Session: tc.session, Device: device}
			if tc.git.Worktree != "" {
				in.Cwd = tc.git.Worktree + "/sub"
				dirs[in.Cwd] = tc.git
			}
			r.inspect = fakeGit(dirs)
			if tc.git == unnamed {
				r.inspect = func(context.Context, string) (gitrepo.Info, error) {
					return unnamed, errors.New("no remote and no commit")
				}
			}

			res, err := r.Resolve(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if res.Task != nil {
				got = res.Task.ID
			}
			key := ""
			if res.Ticket != nil {
				key = res.Ticket.Key
			}
			if res.Source != tc.source || got != tc.task || res.Create != tc.create || key != tc.ticket {
				t.Errorf("Resolve = %s task %q create %q ticket %q; want %s task %q create %q ticket %q",
					res.Source, got, res.Create, key, tc.source, tc.task, tc.create, tc.ticket)
			}
		})
	}
}

func TestResolveWritesNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.thread("s1", "feat-x", "/work/app", f.task("one"))

	before, err := f.store.Refs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	beforeHLC, _ := f.index.MaxHLC(ctx)
	r := New(f.index, &config.Config{Tickets: config.Tickets{Prefixes: map[string]string{"BLA": "linear"}}})
	r.inspect = fakeGit(map[string]gitrepo.Info{"/work/app": {Repo: repo, Worktree: "/work/app", Branch: "bla-1-new"}})
	for _, in := range []Input{
		{Harness: event.HarnessClaude, Session: "s1", Device: device, Cwd: "/work/app"},
		{Harness: event.HarnessClaude, Session: "s2", Device: device, Cwd: "/work/app"},
		{Harness: event.HarnessClaude, Session: "s3", Device: device},
	} {
		if _, err := r.Resolve(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	after, err := f.store.Refs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	afterHLC, _ := f.index.MaxHLC(ctx)
	if fmt.Sprint(before) != fmt.Sprint(after) || beforeHLC != afterHLC {
		t.Errorf("Resolve wrote: refs %v -> %v, index %s -> %s", before, after, beforeHLC, afterHLC)
	}
	if res, _ := r.Resolve(ctx, Input{Harness: event.HarnessClaude, Session: "s2", Device: device, Cwd: "/work/app"}); res.Source != FromTicket || res.Task != nil {
		t.Errorf("a ticket without a task = %+v", res)
	}
}

// TestResolveGitWorktrees runs against real git: a linked worktree maps to
// the task of a thread seen in it, the primary checkout does not.
func TestResolveGitWorktrees(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(base, "app")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	git(main, "init", "-q", "-b", "trunk-work")
	git(main, "commit", "-q", "--allow-empty", "-m", "root")
	git(main, "remote", "add", "origin", "git@github.com:acme/app.git")
	linkedDir := filepath.Join(base, "app-linked")
	git(main, "worktree", "add", "-q", "--detach", linkedDir)

	// One thread worked in each worktree, both detached by now.
	wtTask, mainTask := f.task("linked"), f.task("primary")
	f.add("", event.ThreadSeenData{Harness: "claude", Session: "a", Cwd: linkedDir, StartedAt: time.Now().UTC(), Repo: repo, Worktree: linkedDir})
	f.add(wtTask, event.SegmentStartedData{Harness: "claude", Session: "a"})
	f.add("", event.ThreadSeenData{Harness: "claude", Session: "b", Cwd: main, StartedAt: time.Now().UTC(), Repo: repo, Worktree: main})
	f.add(mainTask, event.SegmentStartedData{Harness: "claude", Session: "b"})
	git(main, "checkout", "-q", "--detach")

	r := New(f.index, &config.Config{})
	res, err := r.Resolve(ctx, Input{Harness: "claude", Session: "new", Device: device, Cwd: linkedDir})
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != FromWorktree || res.Task == nil || res.Task.ID != wtTask || res.Git == nil || !res.Git.Linked {
		t.Errorf("Resolve in the linked worktree = %+v", res)
	}
	// Another device's identical path does not match.
	if res, _ := r.Resolve(ctx, Input{Harness: "claude", Session: "new", Device: "desktop-1b2c", Cwd: linkedDir}); res.Source != Unattached {
		t.Errorf("Resolve on another device = %+v", res)
	}
	res, err = r.Resolve(ctx, Input{Harness: "claude", Session: "new", Device: device, Cwd: main})
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != Unattached || res.Git == nil || res.Git.Linked {
		t.Errorf("Resolve in the primary checkout = %+v", res)
	}
	// Outside a repository only the session counts.
	if res, err := r.Resolve(ctx, Input{Harness: "claude", Session: "b", Device: device, Cwd: base}); err != nil || res.Source != FromSession || res.Git != nil {
		t.Errorf("Resolve outside a repository = %+v, %v", res, err)
	}
}

func TestResolvePRHeadAnchor(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	prTask := f.task("Open PR task")
	otherTask := f.task("Other task")
	f.add(prTask, event.PRLinkedData{Provider: "github", Repo: repo, Number: 42})
	f.add(prTask, event.PRRefreshedData{Provider: "github", Repo: repo, Number: 42, State: event.PROpen, Title: "Feature", Head: "no-ticket-branch"})

	r := New(f.index, &config.Config{})
	r.inspect = fakeGit(map[string]gitrepo.Info{
		"/work/app": {Repo: repo, Worktree: "/work/app", Branch: "no-ticket-branch"},
	})

	// Binds directly via pr even on primary checkout with DeferPrimaryBranch=true.
	res, err := r.Resolve(ctx, Input{
		Harness: event.HarnessClaude, Session: "s-pr", Device: device, Cwd: "/work/app",
		DeferPrimaryBranch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != FromPR || res.Via != event.ViaPR || res.Task == nil || res.Task.ID != prTask || res.Deferred {
		t.Fatalf("Resolve(PR head) = %+v; want FromPR(%s, via=pr, deferred=false)", res, prTask)
	}

	// FollowMove switches from otherTask to prTask via PR head anchor.
	f.thread("s-move", "other-branch", "/work/other", otherTask)
	res, err = r.Resolve(ctx, Input{
		Harness: event.HarnessClaude, Session: "s-move", Device: device, Cwd: "/work/app",
		FollowMove: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != FromPR || res.Via != event.ViaPR || res.Task == nil || res.Task.ID != prTask {
		t.Fatalf("Resolve(FollowMove PR head) = %+v; want FromPR(%s)", res, prTask)
	}
}
