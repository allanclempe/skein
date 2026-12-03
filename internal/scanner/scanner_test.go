package scanner

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

const device = "laptop-7f3a"

// mockFile is one input of the mock source: its state on "disk" and the
// sessions parsing it yields.
type mockFile struct {
	size    int64
	mtime   time.Time
	reports []SessionReport
}

type fileInfo struct {
	name  string
	size  int64
	mtime time.Time
}

func (f fileInfo) Name() string       { return f.name }
func (f fileInfo) Size() int64        { return f.size }
func (f fileInfo) Mode() fs.FileMode  { return 0o600 }
func (f fileInfo) ModTime() time.Time { return f.mtime }
func (f fileInfo) IsDir() bool        { return false }
func (f fileInfo) Sys() any           { return nil }

// mockSource is an in-memory file source.
type mockSource struct {
	name    string
	version int
	files   map[string]*mockFile
	parses  int
}

func newMock() *mockSource {
	return &mockSource{name: "mock", version: 1, files: map[string]*mockFile{}}
}

func (m *mockSource) Name() string           { return m.name }
func (m *mockSource) DefaultRoots() []string { return []string{"/mock"} }

func (m *mockSource) Scan(_ context.Context, sc *Scope) error {
	paths := make([]string, 0, len(m.files))
	for p := range m.files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		f := m.files[p]
		info := fileInfo{filepath.Base(p), f.size, f.mtime}
		if sc.Unchanged(p, info, m.version) {
			continue
		}
		m.parses++
		for _, r := range f.reports {
			sc.Report(r)
		}
		sc.Parsed(p, info, m.version)
	}
	return nil
}

// set replaces the file at path, as if it was written again.
func (m *mockSource) set(path string, reports ...SessionReport) {
	f := m.files[path]
	if f == nil {
		f = &mockFile{mtime: time.Unix(1764000000, 0)}
		m.files[path] = f
	}
	f.size++
	f.mtime = f.mtime.Add(time.Second)
	f.reports = reports
}

type fixture struct {
	t     *testing.T
	home  string
	store *store.Store
	index *index.Index
}

func newFixture(t *testing.T) *fixture {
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

// add appends one event and folds it; it returns the event's id and the
// wall time of its HLC.
func (f *fixture) add(task string, p event.Payload) (string, time.Time) {
	f.t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		f.t.Fatal(err)
	}
	ctx := context.Background()
	b, err := f.store.AppendEvents(ctx, []event.Event{{Type: p.EventType(), Task: task, Data: raw}})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.index.Sync(ctx, f.store); err != nil {
		f.t.Fatal(err)
	}
	ts, err := hlc.Parse(b.Events[0].HLC)
	if err != nil {
		f.t.Fatal(err)
	}
	// Keep the next event's wall time distinct, so points can fall
	// between two segments.
	time.Sleep(3 * time.Millisecond)
	return b.Events[0].ID, time.UnixMilli(ts.WallMs)
}

func (f *fixture) scan(src Source, opts Options) Result {
	f.t.Helper()
	res, err := NewRunner(f.store, f.index, f.home).Run(context.Background(), []Source{src}, opts)
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

func (f *fixture) commits() string {
	f.t.Helper()
	out, err := exec.Command("git", "--git-dir", store.RepoPath(f.home), "rev-list", "--count", "--all").Output()
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) usage(session string) map[string]index.UsageTotals {
	f.t.Helper()
	rows, err := f.index.ThreadUsage(context.Background(), event.HarnessClaude, session)
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]index.UsageTotals{}
	for _, u := range rows {
		out[u.Segment+"/"+u.Model] = u
	}
	return out
}

var start = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

func report(session string, points ...UsagePoint) SessionReport {
	return SessionReport{
		Harness: event.HarnessClaude, Session: session, Cwd: "/work/app", StartedAt: start,
		Branch: "main", Path: "/mock/" + session + ".jsonl", Usage: points,
	}
}

func point(at time.Time, model string, input, output int64) UsagePoint {
	return UsagePoint{At: at, Model: model, Input: input, Output: output, RuntimeMs: 100}
}

func TestScanIsIncrementalAndIdempotent(t *testing.T) {
	f := newFixture(t)
	m := newMock()
	cost := 0.25
	p := point(start.Add(time.Minute), "opus", 10, 5)
	p.CostUSD = &cost
	m.set("/mock/s1.jsonl", report("s1", p, point(start.Add(2*time.Minute), "opus", 1, 1), point(start, "haiku", 3, 3)))
	m.set("/mock/s2.jsonl", report("s2"))

	res := f.scan(m, Options{})
	if res.Events != 4 || res.Commit == "" || res.Sources[0].FilesParsed != 2 || res.Sources[0].Sessions != 2 ||
		res.Sources[0].ThreadsSeen != 2 || res.Sources[0].UsageReported != 2 {
		t.Fatalf("first scan = %+v", res)
	}
	u := f.usage("s1")
	if got := u["/opus"]; got.Input != 11 || got.Output != 6 || got.RuntimeMs != 200 || got.CostUSD == nil || *got.CostUSD != 0.25 {
		t.Errorf("opus usage = %+v", got)
	}
	if got := u["/haiku"]; got.Input != 3 || got.CostUSD != nil {
		t.Errorf("haiku usage = %+v", got)
	}
	th, ok, err := f.index.Thread(context.Background(), event.HarnessClaude, "s1")
	if err != nil || !ok || !th.StartedAt.Equal(start) || th.Path != "/mock/s1.jsonl" || th.Branch != "main" {
		t.Errorf("thread = %+v, %v, %v", th, ok, err)
	}
	if _, err := os.Stat(filepath.Join(f.home, StateFile)); err != nil {
		t.Errorf("cache not saved: %v", err)
	}
	commits := f.commits()

	// Unchanged inputs: nothing parsed, nothing written.
	res = f.scan(m, Options{})
	if res.Events != 0 || res.Commit != "" || res.Sources[0].FilesParsed != 0 || res.Sources[0].FilesUnchanged != 2 || m.parses != 2 {
		t.Errorf("second scan = %+v, %d parses", res, m.parses)
	}
	if c := f.commits(); c != commits {
		t.Errorf("second scan made commits: %s, was %s", c, commits)
	}

	// Without the cache, everything is parsed again and nothing written.
	if err := os.Remove(filepath.Join(f.home, StateFile)); err != nil {
		t.Fatal(err)
	}
	res = f.scan(m, Options{})
	if res.Events != 0 || res.Sources[0].FilesParsed != 2 || m.parses != 4 {
		t.Errorf("scan without cache = %+v, %d parses", res, m.parses)
	}
	if c := f.commits(); c != commits {
		t.Errorf("scan without cache made commits: %s, was %s", c, commits)
	}

	// --full re-parses, and still writes nothing.
	if res = f.scan(m, Options{Full: true}); res.Events != 0 || res.Sources[0].FilesParsed != 2 {
		t.Errorf("full scan = %+v", res)
	}

	// A file that grew is parsed again, and only the key that changed is
	// reported.
	m.set("/mock/s1.jsonl", report("s1", p, point(start.Add(2*time.Minute), "opus", 1, 1), point(start, "haiku", 3, 3),
		point(start.Add(3*time.Minute), "opus", 4, 0)))
	res = f.scan(m, Options{})
	if res.Events != 1 || res.Sources[0].UsageReported != 1 || res.Sources[0].ThreadsSeen != 0 || res.Sources[0].FilesParsed != 1 {
		t.Errorf("scan of a changed file = %+v", res)
	}
	if got := f.usage("s1")["/opus"]; got.Input != 15 {
		t.Errorf("opus usage after the change = %+v", got)
	}

	// A new parser version re-parses everything.
	m.version = 2
	if res = f.scan(m, Options{}); res.Sources[0].FilesParsed != 2 || res.Events != 0 {
		t.Errorf("scan with a new parser = %+v", res)
	}
}

func TestScanDryRunWritesNothing(t *testing.T) {
	f := newFixture(t)
	m := newMock()
	m.set("/mock/s1.jsonl", report("s1", point(start, "opus", 1, 1)))
	commits := f.commits()
	res := f.scan(m, Options{DryRun: true})
	if res.Events != 2 || !res.DryRun || res.Commit != "" {
		t.Errorf("dry run = %+v", res)
	}
	if c := f.commits(); c != commits {
		t.Errorf("dry run made commits")
	}
	if _, err := os.Stat(filepath.Join(f.home, StateFile)); !os.IsNotExist(err) {
		t.Errorf("dry run saved the cache: %v", err)
	}
	if res := f.scan(m, Options{}); res.Events != 2 {
		t.Errorf("scan after a dry run = %+v", res)
	}
}

func TestScanPartitionsUsageIntoSegments(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	m := newMock()
	a, b := taskid.New(), taskid.New()
	f.add(a, event.TaskCreatedData{Title: "A"})
	f.add(b, event.TaskCreatedData{Title: "B"})
	f.add("", event.ThreadSeenData{Harness: event.HarnessClaude, Session: "s1", Cwd: "/work/app", StartedAt: start,
		Repo: "github.com/acme/app", Worktree: "/work/app"})

	// Before any segment, everything is unattached.
	before := time.Now().Add(-time.Hour)
	m.set("/mock/s1.jsonl", report("s1", point(before, "opus", 1, 0)))
	if res := f.scan(m, Options{}); res.Events != 2 {
		t.Fatalf("first scan = %+v", res)
	}

	segA, atA := f.add(a, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "s1"})
	segB, atB := f.add(b, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "s1"})
	m.set("/mock/s1.jsonl", report("s1",
		point(before, "opus", 1, 0),
		point(atA, "opus", 10, 0), // at a segment's start: in it
		point(atA.Add(time.Millisecond), "opus", 20, 0),
		point(atB.Add(time.Minute), "opus", 100, 0),
		point(atB.Add(2*time.Minute), "haiku", 1000, 0)))
	res := f.scan(m, Options{})
	if res.Events != 3 || res.Sources[0].ThreadsSeen != 0 {
		t.Errorf("scan with segments = %+v", res)
	}
	u := f.usage("s1")
	if len(u) != 4 || u["/opus"].Input != 1 || u[segA+"/opus"].Input != 30 || u[segB+"/opus"].Input != 100 ||
		u[segB+"/haiku"].Input != 1000 {
		t.Errorf("usage = %+v", u)
	}
	for task, want := range map[string]int64{a: 30, b: 1100} {
		rows, err := f.index.TaskUsage(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		for _, r := range rows {
			sum += r.Input
		}
		if sum != want {
			t.Errorf("task usage = %d, want %d", sum, want)
		}
	}
	// The hook's facts are kept: the scan saw nothing new about the thread.
	th, _, _ := f.index.Thread(ctx, event.HarnessClaude, "s1")
	if th.Repo != "github.com/acme/app" || th.Worktree != "/work/app" || th.Path != "/mock/s1.jsonl" {
		t.Errorf("thread = %+v", th)
	}
	if res := f.scan(m, Options{Full: true}); res.Events != 0 {
		t.Errorf("rescan = %+v", res)
	}

	// Without usage before the first segment, the earlier unattached total
	// is reported as zero instead of conflicting with the segments'.
	m.set("/mock/s1.jsonl", report("s1", point(atA, "opus", 31, 0), point(atB.Add(time.Minute), "opus", 100, 0),
		point(atB.Add(2*time.Minute), "haiku", 1000, 0)))
	if res := f.scan(m, Options{}); res.Events != 2 {
		t.Errorf("scan without unattached usage = %+v", res)
	}
	u = f.usage("s1")
	if z := u["/opus"]; z.Input != 0 || z.Output != 0 || z.RuntimeMs != 0 || u[segA+"/opus"].Input != 31 {
		t.Errorf("usage = %+v", u)
	}
	if res := f.scan(m, Options{Full: true}); res.Events != 0 {
		t.Errorf("rescan = %+v", res)
	}
}

func TestScanLeavesUnattachedUsageToRetroactiveSegments(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	m := newMock()
	a := taskid.New()
	f.add(a, event.TaskCreatedData{Title: "A"})
	m.set("/mock/s1.jsonl", report("s1", point(time.Now().Add(-time.Hour), "opus", 7, 0)))
	f.scan(m, Options{})

	// A retroactive segment adopts the unattached total at fold time; the
	// usage itself stays on segment "" and a rescan writes nothing.
	f.add(a, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "s1", Retroactive: true})
	if res := f.scan(m, Options{Full: true}); res.Events != 0 {
		t.Errorf("rescan = %+v", res)
	}
	rows, err := f.index.TaskUsage(ctx, a)
	if err != nil || len(rows) != 1 || rows[0].Input != 7 {
		t.Errorf("task usage = %+v, %v", rows, err)
	}
}

func TestScanMergesASessionAcrossInputs(t *testing.T) {
	f := newFixture(t)
	m := newMock()
	later := report("s1", point(start.Add(time.Hour), "opus", 2, 0))
	later.StartedAt, later.Branch = start.Add(time.Hour), "feat"
	m.set("/mock/a.jsonl", report("s1", point(start, "opus", 1, 0)))
	m.set("/mock/b.jsonl", later)
	res := f.scan(m, Options{})
	if res.Events != 2 || res.Sources[0].Sessions != 1 {
		t.Errorf("scan = %+v", res)
	}
	th, _, _ := f.index.Thread(context.Background(), event.HarnessClaude, "s1")
	if !th.StartedAt.Equal(start) || th.Branch != "feat" || f.usage("s1")["/opus"].Input != 3 {
		t.Errorf("thread = %+v, usage %+v", th, f.usage("s1"))
	}
}

func TestScanRejectsBadReports(t *testing.T) {
	f := newFixture(t)
	for name, r := range map[string]SessionReport{
		"harness": {Harness: "vim", Session: "s", Cwd: "/w", StartedAt: start},
		"cwd":     {Harness: event.HarnessClaude, Session: "s", Cwd: "w", StartedAt: start},
		"start":   {Harness: event.HarnessClaude, Session: "s", Cwd: "/w"},
		"model":   {Harness: event.HarnessClaude, Session: "s", Cwd: "/w", StartedAt: start, Usage: []UsagePoint{{At: start}}},
	} {
		m := newMock()
		m.set("/mock/x", r)
		if _, err := NewRunner(f.store, f.index, f.home).Run(context.Background(), []Source{m}, Options{}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestCursorStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), StateFile)
	c, err := LoadCursorStore(path)
	if err != nil {
		t.Fatal(err)
	}
	c.SetFile("codex", "/a", FileState{Size: 1, MtimeNs: 2, ParserVersion: 3})
	c.SetCursor("other", "db", "row-42")
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("cache file = %v, %v", info, err)
	}
	c, err = LoadCursorStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := c.File("codex", "/a"); !ok || f != (FileState{1, 2, 3}) {
		t.Errorf("file = %+v, %v", f, ok)
	}
	if _, ok := c.File("other", "/a"); ok {
		t.Error("files are not per source")
	}
	if got := c.Cursor("other", "db"); got != "row-42" {
		t.Errorf("cursor = %q", got)
	}

	// A cache that cannot be read is an empty one.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err = LoadCursorStore(path); err != nil || c.Cursor("other", "db") != "" {
		t.Errorf("corrupt cache = %v", err)
	}
}

func TestWalkFiles(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a.jsonl", "sub/b.jsonl", "c.txt"} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cache, err := LoadCursorStore(filepath.Join(t.TempDir(), StateFile))
	if err != nil {
		t.Fatal(err)
	}
	walk := func() (*Scope, []string) {
		sc := &Scope{Roots: []string{root, filepath.Join(root, "missing")}, source: "x", cache: cache}
		var parsed []string
		err := WalkFiles(context.Background(), sc, 1, func(p string) bool { return strings.HasSuffix(p, ".jsonl") },
			func(p string) ([]SessionReport, error) {
				parsed = append(parsed, filepath.Base(p))
				return []SessionReport{{Session: p}}, nil
			})
		if err != nil {
			t.Fatal(err)
		}
		return sc, parsed
	}
	sc, parsed := walk()
	if strings.Join(parsed, ",") != "a.jsonl,b.jsonl" || len(sc.reports) != 2 || sc.parsed != 2 {
		t.Errorf("first walk parsed %v, %d reports", parsed, len(sc.reports))
	}
	if sc, parsed = walk(); len(parsed) != 0 || sc.skipped != 2 {
		t.Errorf("second walk parsed %v, skipped %d", parsed, sc.skipped)
	}
}

func TestRegistry(t *testing.T) {
	r := &Registry{}
	if got, err := r.Select(nil); err != nil || len(got) != 0 {
		t.Errorf("empty registry = %v, %v", got, err)
	}
	b, a := newMock(), newMock()
	b.name, a.name = "b", "a"
	r.Register(b)
	r.Register(a)
	if got := r.All(); len(got) != 2 || got[0].Name() != "a" {
		t.Errorf("All = %v", got)
	}
	if got, err := r.Select([]string{"b", "b"}); err != nil || len(got) != 1 || got[0].Name() != "b" {
		t.Errorf("Select = %v, %v", got, err)
	}
	if _, err := r.Select([]string{"nope"}); err == nil || !strings.Contains(err.Error(), "a, b") {
		t.Errorf("Select unknown = %v", err)
	}
	defer func() {
		if recover() == nil {
			t.Error("a duplicate registered")
		}
	}()
	r.Register(newMock())
	r.Register(newMock())
}

func TestWalkGroups(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"s1.jsonl", "s1/sub.jsonl", "s2.jsonl", "skip.txt"} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cache, err := LoadCursorStore(filepath.Join(t.TempDir(), StateFile))
	if err != nil {
		t.Fatal(err)
	}
	group := func(p string) (string, error) {
		rel, _ := filepath.Rel(root, p)
		if !strings.HasSuffix(rel, ".jsonl") {
			return "", nil
		}
		return strings.SplitN(strings.TrimSuffix(rel, ".jsonl"), string(filepath.Separator), 2)[0], nil
	}
	walk := func() (*Scope, []string) {
		sc := &Scope{Roots: []string{root}, source: "x", cache: cache}
		var parsed []string
		err := WalkGroups(context.Background(), sc, 1, group, func(name string, paths []string) ([]SessionReport, error) {
			parsed = append(parsed, fmt.Sprintf("%s:%d", name, len(paths)))
			return []SessionReport{{Session: name}}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return sc, parsed
	}
	if sc, parsed := walk(); strings.Join(parsed, ",") != "s1:2,s2:1" || len(sc.reports) != 2 || sc.parsed != 3 {
		t.Errorf("first walk parsed %v, %d files", parsed, sc.parsed)
	}
	// One changed file re-parses its whole group.
	if err := os.WriteFile(filepath.Join(root, "s1", "sub.jsonl"), []byte("xy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sc, parsed := walk(); strings.Join(parsed, ",") != "s1:2" || sc.parsed != 2 || sc.skipped != 1 {
		t.Errorf("second walk parsed %v, %d files, skipped %d", parsed, sc.parsed, sc.skipped)
	}
}

func TestParseGroups(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cache, err := LoadCursorStore(filepath.Join(t.TempDir(), StateFile))
	if err != nil {
		t.Fatal(err)
	}
	groups := map[string][]string{
		"s1":   {b, a},
		"gone": {filepath.Join(dir, "missing.jsonl")},
	}
	run := func() (*Scope, []string) {
		sc := &Scope{source: "x", cache: cache}
		var parsed []string
		err := ParseGroups(context.Background(), sc, 1, groups, func(name string, paths []string) ([]SessionReport, error) {
			parsed = append(parsed, name+":"+strings.Join([]string{filepath.Base(paths[0]), filepath.Base(paths[len(paths)-1])}, ","))
			return []SessionReport{{Session: name}}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return sc, parsed
	}
	// A group's files are parsed in lexical order; one whose files are all
	// gone is skipped.
	if sc, parsed := run(); strings.Join(parsed, ";") != "s1:a.jsonl,b.jsonl" || sc.parsed != 2 ||
		len(sc.files[[2]string{"", "s1"}]) != 2 {
		t.Errorf("first run parsed %v, %d files", parsed, sc.parsed)
	}
	if sc, parsed := run(); len(parsed) != 0 || sc.skipped != 2 {
		t.Errorf("second run parsed %v, skipped %d", parsed, sc.skipped)
	}

	// A group with nothing to report yet is read again, though unchanged.
	c := filepath.Join(dir, "c.jsonl")
	if err := os.WriteFile(c, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		sc := &Scope{source: "x", cache: cache}
		calls := 0
		err := ParseGroups(context.Background(), sc, 1, map[string][]string{"later": {c}}, func(string, []string) ([]SessionReport, error) {
			calls++
			return []SessionReport{{Session: "partial"}}, ErrNotYet
		})
		// What it reported is kept, its file is not cached.
		if err != nil || calls != 1 || sc.parsed != 0 || len(sc.reports) != 1 {
			t.Errorf("run %d: err %v, calls %d, parsed %d", i, err, calls, sc.parsed)
		}
	}
}

func TestScanDropsHarnessCostAcrossSegments(t *testing.T) {
	f := newFixture(t)
	m := newMock()
	a, b := taskid.New(), taskid.New()
	f.add(a, event.TaskCreatedData{Title: "A"})
	f.add(b, event.TaskCreatedData{Title: "B"})
	_, atA := f.add(a, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "s1"})
	cost := 0.5
	withCost := point(atA.Add(time.Millisecond), "opus", 10, 0)
	withCost.CostUSD = &cost

	// In one segment, the harness's cost is kept.
	m.set("/mock/s1.jsonl", report("s1", withCost))
	f.scan(m, Options{})
	if c := f.usage("s1")[f.segments("s1")[0]+"/opus"].CostUSD; c == nil || *c != cost {
		t.Errorf("one segment: cost = %v", c)
	}

	// Once the usage spans two segments, the session-wide cost would land
	// on one of them: it is dropped and estimated at read time instead.
	_, atB := f.add(b, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "s1"})
	later := point(atB.Add(time.Minute), "opus", 5, 0)
	later.CostUSD = &cost
	m.set("/mock/s1.jsonl", report("s1", point(atA.Add(time.Millisecond), "opus", 10, 0), later))
	if res := f.scan(m, Options{}); res.Events != 2 {
		t.Errorf("scan = %+v", res)
	}
	for k, u := range f.usage("s1") {
		if u.CostUSD != nil {
			t.Errorf("%s: cost %v kept across segments", k, *u.CostUSD)
		}
	}
}

func (f *fixture) segments(session string) []string {
	f.t.Helper()
	segs, err := f.index.ThreadSegments(context.Background(), event.HarnessClaude, session)
	if err != nil {
		f.t.Fatal(err)
	}
	ids := make([]string, len(segs))
	for i, s := range segs {
		ids[i] = s.ID
	}
	return ids
}

// digestSource reports one session per .jsonl file under its roots, with
// a digest whose text is the file's content.
type digestSource struct{ parses *int }

func (digestSource) Name() string           { return "digest" }
func (digestSource) DefaultRoots() []string { return nil }

func (s digestSource) Scan(ctx context.Context, sc *Scope) error {
	return WalkFiles(ctx, sc, 1, func(p string) bool { return strings.HasSuffix(p, ".jsonl") },
		func(p string) ([]SessionReport, error) {
			*s.parses++
			raw, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			rep := report(strings.TrimSuffix(filepath.Base(p), ".jsonl"))
			rep.Digest = &Digest{Texts: []string{string(raw)}}
			return []SessionReport{rep}, nil
		})
}

func TestScanSummaries(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "s1.jsonl")
	if err := os.WriteFile(path, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	mod := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
	parses := 0
	src := digestSource{&parses}
	var deferNext bool
	var seen []*index.Summary
	runner := NewRunner(f.store, f.index, f.home)
	runner.Summarize = func(rep SessionReport, have *index.Summary) SummaryDecision {
		seen = append(seen, have)
		if !rep.ModTime.Equal(mod) {
			t.Errorf("mod time = %v, want %v", rep.ModTime, mod)
		}
		if deferNext {
			return SummaryDecision{Defer: true}
		}
		text := rep.Digest.Texts[0]
		if have != nil && have.Text == text {
			return SummaryDecision{}
		}
		return SummaryDecision{Write: &event.SummaryWrittenData{Text: text, Source: "heuristic"}}
	}
	run := func() Result {
		t.Helper()
		res, err := runner.Run(context.Background(), []Source{src}, Options{Roots: []string{dir}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// A deferred summary writes nothing and leaves the file out of the
	// cache, so the next scan reads it again.
	deferNext = true
	if res := run(); res.Sources[0].SummaryWritten != 0 || len(res.Deferred) != 1 || parses != 1 {
		t.Fatalf("deferred = %+v, parses %d", res, parses)
	}
	deferNext = false
	res := run()
	if res.Sources[0].SummaryWritten != 1 || res.Sources[0].ThreadsSeen != 0 || parses != 2 || res.Events != 1 {
		t.Fatalf("written = %+v, parses %d", res, parses)
	}
	s, ok, err := f.index.Summary(context.Background(), event.HarnessClaude, "s1")
	if err != nil || !ok || s.Text != "first" || s.Source != "heuristic" {
		t.Errorf("summary = %+v, %v, %v", s, ok, err)
	}
	read, err := f.store.ReadAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range read.Events {
		if e.Type == event.SummaryWritten && e.Task != "" {
			t.Errorf("summary.written names task %s", e.Task)
		}
	}
	// Now cached: not read again; read in full, the same text writes
	// nothing.
	if res := run(); res.Events != 0 || parses != 2 {
		t.Errorf("rescan = %+v, parses %d", res, parses)
	}
	if res, err := runner.Run(context.Background(), []Source{src}, Options{Roots: []string{dir}, Full: true}); err != nil ||
		res.Events != 0 || seen[len(seen)-1] == nil {
		t.Errorf("full rescan = %+v, %v", res, err)
	}
}

func TestSummaryPrepareAndSummariesOnly(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	rep := report("s1")
	rep.Digest = &Digest{Texts: []string{"done"}}
	rep.Usage = []UsagePoint{{At: rep.StartedAt, Model: "opus", Input: 5, Output: 2}}

	var prepared []*index.Summary
	asked := ""
	runner := NewRunner(f.store, f.index, f.home)
	runner.Prepare = func(_ context.Context, r SessionReport, have *index.Summary) {
		prepared = append(prepared, have)
		asked = "llm: " + r.Digest.Texts[0]
	}
	runner.Summarize = func(_ SessionReport, have *index.Summary) SummaryDecision {
		if asked == "" || (have != nil && have.Text == asked) {
			return SummaryDecision{}
		}
		return SummaryDecision{Write: &event.SummaryWrittenData{Text: asked, Source: "llm"}}
	}

	// A dry run never prepares.
	dry := *runner
	if _, err := dry.Run(ctx, nil, Options{DryRun: true}); err != nil || len(prepared) != 0 {
		t.Fatalf("dry run prepared %d, %v", len(prepared), err)
	}

	// Summaries writes summary.written only, prepared on the latest log.
	res, err := runner.Summaries(ctx, []SessionReport{rep})
	if err != nil || res.Events != 1 || res.Sources[0].SummaryWritten != 1 || res.Sources[0].UsageReported != 0 || len(prepared) != 1 || prepared[0] != nil {
		t.Fatalf("summaries = %+v, %v, prepared %v", res, err, prepared)
	}
	read, err := f.store.ReadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range read.Events {
		if e.Type != event.SummaryWritten {
			t.Errorf("summarize wrote %s", e.Type)
		}
	}
	// Prepare sees the summary written; nothing new to write.
	if res, err := runner.Summaries(ctx, []SessionReport{rep}); err != nil || res.Events != 0 || prepared[1] == nil || prepared[1].Text != "llm: done" {
		t.Errorf("again = %+v, %v", res, err)
	}
	// Report still writes the rest, the summary aside.
	if res, err := runner.Report(ctx, []SessionReport{rep}); err != nil || res.Sources[0].ThreadsSeen != 1 || res.Sources[0].UsageReported != 1 {
		t.Errorf("report = %+v, %v", res, err)
	}
}

func TestDigestLimits(t *testing.T) {
	var d Digest
	d.SetPrompt("  ")
	d.SetPrompt(" first ")
	d.SetPrompt("second")
	if d.FirstPrompt != "first" {
		t.Errorf("prompt = %q", d.FirstPrompt)
	}
	for i := 0; i < DigestTexts+3; i++ {
		d.AddText(fmt.Sprint("text ", i))
		d.AddText(fmt.Sprint("text ", i))
	}
	if len(d.Texts) != DigestTexts || d.Texts[0] != "text 3" || d.Texts[DigestTexts-1] != fmt.Sprint("text ", DigestTexts+2) {
		t.Errorf("texts = %q", d.Texts)
	}
	d.AddText(strings.Repeat("é", digestRunes+10))
	if n := len([]rune(d.Texts[DigestTexts-1])); n != digestRunes {
		t.Errorf("long text kept %d runes", n)
	}
	for i := 0; i < DigestFiles+5; i++ {
		d.AddFile(fmt.Sprint("f", i%(DigestFiles+5)))
		d.AddFile("f0")
	}
	if len(d.Files) != DigestFiles || d.Files[0] != "f0" || d.Files[1] != "f1" {
		t.Errorf("files = %d %q", len(d.Files), d.Files[:2])
	}
}
