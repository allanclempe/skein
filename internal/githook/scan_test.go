package githook

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

// isolate points git at empty configs and a temporary HOME, so nothing on
// the machine changes what the tests see.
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
	t.Setenv("HOME", t.TempDir())
}

// repo is a temporary git repository with an origin remote.
type repo struct {
	t   *testing.T
	dir string
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	r := &repo{t: t, dir: filepath.Join(t.TempDir(), "app")}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r.git("init", "-q", "-b", "main")
	r.git("config", "user.name", "Test")
	r.git("config", "user.email", "test@example.com")
	r.git("remote", "add", "origin", "git@github.com:Acme/App.git")
	return r
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", r.dir}, args...)...).CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit makes an empty commit with message msg and returns its id.
func (r *repo) commit(msg string) string {
	r.t.Helper()
	r.git("commit", "-q", "--allow-empty", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

// data is an initialized data directory with tasks.
type data struct {
	t      *testing.T
	home   string
	linker *Linker
}

func newData(t *testing.T) *data {
	t.Helper()
	home := t.TempDir()
	ctx := context.Background()
	if _, err := store.InitRepo(ctx, home); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(home, &config.Config{Device: config.Device{ID: "laptop-7f3a"}}); err != nil {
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
	return &data{t: t, home: home, linker: &Linker{Store: s, Index: ix}}
}

// task creates a task and returns its id.
func (d *data) task(title string) string {
	d.t.Helper()
	id := taskid.New()
	d.append(id, event.TaskCreatedData{Title: title})
	return id
}

func (d *data) append(task string, p event.Payload) {
	d.t.Helper()
	ctx := context.Background()
	_, err := d.linker.Store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		e, err := event.New(clock, p.EventType(), task, p)
		return []event.Event{e}, err
	})
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.linker.Index.Sync(ctx, d.linker.Store); err != nil {
		d.t.Fatal(err)
	}
}

// links returns the task's active commit links as "task sha".
func (d *data) links(task string) []string {
	d.t.Helper()
	ls, err := d.linker.Index.CommitLinks(context.Background(), task)
	if err != nil {
		d.t.Fatal(err)
	}
	var out []string
	for _, l := range ls {
		if l.Repo != "github.com/acme/app" {
			d.t.Errorf("link repo = %q", l.Repo)
		}
		out = append(out, l.SHA)
	}
	return out
}

// linkedEvents counts the commit.linked events in the log.
func (d *data) linkedEvents() int {
	d.t.Helper()
	read, err := d.linker.Store.ReadAll(context.Background())
	if err != nil {
		d.t.Fatal(err)
	}
	n := 0
	for _, e := range read.Events {
		if e.Type == event.CommitLinked {
			n++
		}
	}
	return n
}

func TestParseCommit(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want Commit
		ok   bool
	}{
		{"\nABC\x00", Commit{SHA: "abc"}, true},
		{"abc\x00 01X \x1f02Y (note)\x1f01X\x1f \n", Commit{SHA: "abc", Values: []string{"01X", "02Y"}}, true},
		{"", Commit{}, false},
		{"abc", Commit{}, false},
	} {
		got, ok := parseCommit(tc.in)
		if ok != tc.ok || got.SHA != tc.want.SHA || !slices.Equal(got.Values, tc.want.Values) {
			t.Errorf("parseCommit(%q) = %+v, %v; want %+v, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestScanHistory(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	d := newData(t)
	a, b := d.task("Export invoices"), d.task("Timezone fix")
	r := newRepo(t)

	r.commit("init")
	single := r.commit("export csv\n\nSkein-Task: " + a)
	multi := r.commit("shared fix\n\nBody text.\n\nSkein-Task: " + strings.ToLower(a) + "\nskein-task: " + b[len(b)-8:] + " (timezone)")
	r.commit("mentions Skein-Task: " + a + " only in the subject")
	unknown := r.commit("nothing\n\nSkein-Task: 01ZZZZZZZZZZZZZZZZZZZZZZZZ")
	r.git("checkout", "-q", "-b", "side")
	side := r.commit("side work\n\nSkein-Task: " + b)
	r.git("checkout", "-q", "main")

	commits, err := ReadHistory(ctx, r.dir, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 3 || commits[0].SHA != unknown || commits[1].SHA != multi || commits[2].SHA != single {
		t.Fatalf("ReadHistory = %+v", commits)
	}
	if len(commits[1].Values) != 2 {
		t.Errorf("multi-trailer values = %q", commits[1].Values)
	}

	res, err := d.linker.ScanHistory(ctx, r.dir, ScanOptions{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Repo != "github.com/acme/app" || res.Commits != 4 || len(res.Linked) != 4 || res.AlreadyLinked != 0 {
		t.Errorf("first scan = %+v", res)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].SHA != unknown || res.Skipped[0].Reason != "no such task" {
		t.Errorf("skipped = %+v", res.Skipped)
	}
	if got := d.links(a); !slices.Equal(got, []string{multi, single}) && !slices.Equal(got, []string{single, multi}) {
		t.Errorf("a's commits = %q", got)
	}
	if got := d.links(b); len(got) != 2 || !slices.Contains(got, multi) || !slices.Contains(got, side) {
		t.Errorf("b's commits = %q", got)
	}
	if n := d.linkedEvents(); n != 4 {
		t.Errorf("commit.linked events = %d, want 4", n)
	}

	// Scanning again writes nothing.
	res, err = d.linker.ScanHistory(ctx, r.dir, ScanOptions{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Linked) != 0 || res.AlreadyLinked != 4 || res.Commit != "" || d.linkedEvents() != 4 {
		t.Errorf("rescan = %+v, events %d", res, d.linkedEvents())
	}

	// An unlinked commit is never linked again.
	ls, err := d.linker.Index.CommitLinks(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range ls {
		if l.SHA == single {
			d.append(a, event.CommitUnlinkedData{Link: l.LinkID})
		}
	}
	res, err = d.linker.ScanHistory(ctx, r.dir, ScanOptions{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Linked) != 0 || res.Unlinked != 1 || res.AlreadyLinked != 3 || d.linkedEvents() != 4 {
		t.Errorf("scan after unlink = %+v", res)
	}
	if got := d.links(a); !slices.Equal(got, []string{multi}) {
		t.Errorf("a's commits after unlink and rescan = %q", got)
	}

}

func TestReadHistorySince(t *testing.T) {
	isolate(t)
	r := newRepo(t)
	t.Setenv("GIT_COMMITTER_DATE", "2001-02-03T04:05:06Z")
	r.commit("old\n\nSkein-Task: 01OLD")
	t.Setenv("GIT_COMMITTER_DATE", "")
	recent := r.commit("recent\n\nSkein-Task: 01NEW")
	commits, err := ReadHistory(context.Background(), r.dir, ScanOptions{Since: "2020-01-01"})
	if err != nil || len(commits) != 1 || commits[0].SHA != recent {
		t.Errorf("ReadHistory since 2020 = %+v, %v", commits, err)
	}
}

func TestLinkHead(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	d := newData(t)
	a := d.task("Export invoices")
	r := newRepo(t)

	r.commit("no trailer")
	res, err := d.linker.LinkHead(ctx, r.dir)
	if err != nil || res.Commits != 0 || len(res.Linked) != 0 || d.linkedEvents() != 0 {
		t.Fatalf("LinkHead without a trailer = %+v, %v", res, err)
	}

	head := r.commit("export\n\nSkein-Task: " + a)
	for range 2 {
		if res, err = d.linker.LinkHead(ctx, r.dir); err != nil {
			t.Fatal(err)
		}
	}
	if res.AlreadyLinked != 1 || d.linkedEvents() != 1 || !slices.Equal(d.links(a), []string{head}) {
		t.Errorf("LinkHead twice = %+v, events %d", res, d.linkedEvents())
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"linked":[]`) {
		t.Errorf("JSON = %s", raw)
	}
}
