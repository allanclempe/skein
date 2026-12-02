package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/scanner"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/task"
)

// device is one data directory with its inbox.
type device struct {
	home  string
	store *store.Store
	index *index.Index
	inbox *Service
}

func isolateGit(t *testing.T) {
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
}

func newDevice(t *testing.T, id string) *device {
	t.Helper()
	home := t.TempDir()
	if _, err := store.InitRepo(context.Background(), home); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Device: config.Device{ID: id}}
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	return openDevice(t, home, cfg)
}

func openDevice(t *testing.T, home string, cfg *config.Config) *device {
	t.Helper()
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	ix, err := index.Open(context.Background(), index.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	return &device{home, s, ix, New(s, ix, task.New(s, ix), cfg)}
}

func (d *device) append(t *testing.T, events ...event.Event) {
	t.Helper()
	if _, err := d.store.AppendEvents(context.Background(), events); err != nil {
		t.Fatal(err)
	}
}

// fetch copies other's device ref into d's remote refs, as a sync does.
func (d *device) fetch(t *testing.T, other *device) {
	t.Helper()
	ref := store.DeviceRef(other.store.Device())
	cmd := exec.Command("git", "--git-dir", store.RepoPath(d.home), "fetch", "--quiet",
		store.RepoPath(other.home), "+"+ref+":"+store.RemoteRef(other.store.Device()))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fetch: %v\n%s", err, out)
	}
}

func (d *device) list(t *testing.T) Inbox {
	t.Helper()
	in, err := d.inbox.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func (d *device) events(t *testing.T) int {
	t.Helper()
	read, err := d.store.ReadAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(read.Events)
}

func ev(t *testing.T, taskID string, p event.Payload) event.Event {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return event.Event{Type: p.EventType(), Task: taskID, Data: raw}
}

func seen(t *testing.T, session, branch, path string, at time.Time) event.Event {
	return ev(t, "", event.ThreadSeenData{Harness: "claude", Session: session, Cwd: "/w/app", StartedAt: at,
		Branch: branch, Path: path, Repo: "github.com/acme/app", Worktree: "/w/app"})
}

func usage(t *testing.T, session string, usd float64) event.Event {
	return ev(t, "", event.UsageReportedData{Harness: "claude", Session: session, Segment: "", Model: "claude-opus-4-5",
		Input: 100, Output: 10, CostUSD: &usd})
}

func TestStaleProposalIDIsRefused(t *testing.T) {
	isolateGit(t)
	d := newDevice(t, "laptop-7f3a")
	d.append(t, seen(t, "s1", "feat/export", "", t0), seen(t, "s2", "feat/export", "", t0.Add(time.Hour)))
	in := d.list(t)
	if len(in.Proposals) != 1 || len(in.Proposals[0].Threads) != 2 {
		t.Fatalf("proposals = %+v", in.Proposals)
	}
	old := in.Proposals[0].ID

	// A new thread joins the group: the old ID no longer names it.
	d.append(t, seen(t, "s3", "feat/export", "", t0.Add(2*time.Hour)))
	before := d.events(t)
	if _, err := d.inbox.Accept(context.Background(), []string{old}, false, Target{}); !errors.Is(err, ErrUnknownProposal) {
		t.Fatalf("accept of a stale id = %v", err)
	}
	if _, err := d.inbox.Dismiss(context.Background(), []string{old}, false); !errors.Is(err, ErrUnknownProposal) {
		t.Fatalf("dismiss of a stale id = %v", err)
	}
	if n := d.events(t); n != before {
		t.Fatalf("events %d -> %d after refused calls", before, n)
	}
	fresh := d.list(t).Proposals[0].ID
	if fresh == old {
		t.Fatal("the group kept its id with a new member")
	}
	res, err := d.inbox.Accept(context.Background(), []string{fresh}, false, Target{})
	if err != nil || len(res) != 1 || !res[0].Created || res[0].Task.Title != "Export" || len(res[0].Threads) != 3 {
		t.Fatalf("accept = %+v, %v", res, err)
	}
}

func TestDismissStaysAcrossSyncAndReindex(t *testing.T) {
	isolateGit(t)
	laptop, desktop := newDevice(t, "laptop-7f3a"), newDevice(t, "desktop-01")
	// The desktop ran a session; the laptop sees it after a sync, without
	// its transcript.
	desktop.append(t, seen(t, "d1", "main", "/desktop/d1.jsonl", t0), usage(t, "d1", 0.5))
	laptop.fetch(t, desktop)
	in := laptop.list(t)
	if len(in.Proposals) != 1 || in.Proposals[0].Threads[0].Local || in.Proposals[0].Threads[0].Turns != nil {
		t.Fatalf("remote thread = %+v", in.Proposals)
	}
	if c := in.Proposals[0].Cost.CostUSD; c == nil || *c != 0.5 {
		t.Errorf("remote thread cost = %v", c)
	}
	if _, err := laptop.inbox.Dismiss(context.Background(), nil, true); err != nil {
		t.Fatal(err)
	}
	if in := laptop.list(t); len(in.Proposals) != 0 {
		t.Fatalf("after dismiss: %+v", in.Proposals)
	}
	if _, err := laptop.index.Rebuild(context.Background(), laptop.store); err != nil {
		t.Fatal(err)
	}
	if in := laptop.list(t); len(in.Proposals) != 0 {
		t.Fatalf("after reindex: %+v", in.Proposals)
	}
	desktop.fetch(t, laptop)
	if in := desktop.list(t); len(in.Proposals) != 0 {
		t.Fatalf("on the other device after sync: %+v", in.Proposals)
	}

	// Restore brings it back, once.
	res, err := desktop.inbox.Restore(context.Background(), "", "d1")
	if err != nil || !res.Changed {
		t.Fatalf("restore = %+v, %v", res, err)
	}
	if res, err := desktop.inbox.Restore(context.Background(), "claude", "d1"); err != nil || res.Changed {
		t.Fatalf("second restore = %+v, %v", res, err)
	}
	if in := desktop.list(t); len(in.Proposals) != 1 {
		t.Fatalf("after restore: %+v", in.Proposals)
	}
}

func TestThreadLocalIsFilledAndSurvivesReindex(t *testing.T) {
	isolateGit(t)
	d := newDevice(t, "laptop-7f3a")
	transcript := filepath.Join(t.TempDir(), "s1.jsonl")
	if err := os.WriteFile(transcript, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parses := 0
	d.inbox.Parsers["claude"] = func(_ context.Context, path string) (scanner.SessionReport, error) {
		parses++
		return scanner.SessionReport{Digest: &scanner.Digest{Files: []string{"/w/app/export.go"}, Turns: 4}}, nil
	}
	d.append(t, seen(t, "s1", "feat/export", transcript, t0))
	in := d.list(t)
	if parses != 1 {
		t.Fatalf("parses = %d, want 1", parses)
	}
	var local Thread
	for _, p := range in.Proposals {
		for _, th := range p.Threads {
			if th.Session == "s1" {
				local = th
			}
		}
	}
	if !local.Local || local.Turns == nil || *local.Turns != 4 || local.Files != 1 {
		t.Fatalf("local thread = %+v", local)
	}
	// Unchanged transcripts are not read again.
	d.list(t)
	if parses != 1 {
		t.Errorf("parses after a second list = %d", parses)
	}

	// Rebuilding the index keeps thread_local: nothing is read again.
	if _, err := d.index.Rebuild(context.Background(), d.store); err != nil {
		t.Fatal(err)
	}
	rows, err := d.index.ThreadLocals(context.Background())
	if err != nil || len(rows) != 1 || rows[index.ThreadKey{Harness: "claude", Session: "s1"}].Files[0] != "/w/app/export.go" {
		t.Fatalf("thread_local after rebuild = %+v, %v", rows, err)
	}
	d.list(t)
	if parses != 1 {
		t.Errorf("parses after rebuild = %d", parses)
	}

	// A changed transcript is read again.
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(transcript, later, later); err != nil {
		t.Fatal(err)
	}
	d.list(t)
	if parses != 2 {
		t.Errorf("parses after a change = %d", parses)
	}
}

func TestAttach(t *testing.T) {
	isolateGit(t)
	d := newDevice(t, "laptop-7f3a")
	d.append(t, seen(t, "s1", "main", "", t0), usage(t, "s1", 2))
	tk, err := task.New(d.store, d.index).Create(context.Background(), "Invoice export")
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.inbox.Attach(context.Background(), "", "s1", tk.ShortID)
	if err != nil || !res.Changed || res.Task.ID != tk.ID {
		t.Fatalf("attach = %+v, %v", res, err)
	}
	if res, err := d.inbox.Attach(context.Background(), "", "s1", tk.ShortID); err != nil || res.Changed {
		t.Fatalf("attach again = %+v, %v", res, err)
	}
	if _, err := d.inbox.Attach(context.Background(), "", "nope", tk.ShortID); !errors.Is(err, task.ErrUnknownThread) {
		t.Fatalf("attach of an unknown session = %v", err)
	}
	costs, err := task.New(d.store, d.index).Costs(context.Background())
	if err != nil || costs[tk.ID].CostUSD == nil || *costs[tk.ID].CostUSD != 2 {
		t.Fatalf("task cost = %+v, %v", costs[tk.ID], err)
	}
	if in := d.list(t); len(in.Proposals) != 0 {
		t.Errorf("inbox after attach = %+v", in.Proposals)
	}
}
