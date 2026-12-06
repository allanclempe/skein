package pr

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

const repo = "github.com/acme/app"

// fakeGH puts a gh first on PATH that prints token, or fails when token is
// empty, and clears the token variables, so no test reads a real
// credential.
func fakeGH(t *testing.T, token string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake gh is a shell script")
	}
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	dir := t.TempDir()
	script := "#!/bin/sh\nexit 1\n"
	if token != "" {
		script = "#!/bin/sh\n[ \"$1 $2 $3 $4\" = \"auth token --hostname github.com\" ] || exit 2\necho " + token + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// mock is a GitHub GraphQL endpoint serving prs for acme/app.
type mock struct {
	mu        sync.Mutex
	prs       []*ghPR
	def       string
	requests  int
	aliases   []int
	auth      []string
	status    int
	header    http.Header
	notFound  bool
	srv       *httptest.Server
	lastQuery string
}

var (
	branchAlias = regexp.MustCompile(`(b\d+): pullRequests\(headRefName: \$(b\d+)`)
	numberAlias = regexp.MustCompile(`(n\d+): pullRequest\(number: (\d+)\)`)
)

func newMock(t *testing.T) *mock {
	t.Helper()
	m := &mock{def: "develop"}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mock) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests++
	m.auth = append(m.auth, r.Header.Get("Authorization"))
	for k, v := range m.header {
		w.Header()[k] = v
	}
	if m.status != 0 {
		w.WriteHeader(m.status)
		_, _ = w.Write([]byte(`{"message":"no"}`))
		return
	}
	var req struct {
		Query     string            `json:"query"`
		Variables map[string]string `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m.lastQuery = req.Query
	if m.notFound || req.Variables["owner"] != "acme" || req.Variables["name"] != "app" {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": nil},
			"errors": []any{map[string]any{"type": "NOT_FOUND"}}})
		return
	}
	repo := map[string]any{"defaultBranchRef": map[string]any{"name": m.def}}
	n := 0
	for _, a := range branchAlias.FindAllStringSubmatch(req.Query, -1) {
		n++
		var nodes []*ghPR
		for _, p := range m.prs {
			if p.HeadRefName == req.Variables[a[2]] {
				nodes = append(nodes, p)
			}
		}
		repo[a[1]] = map[string]any{"nodes": nodes}
	}
	for _, a := range numberAlias.FindAllStringSubmatch(req.Query, -1) {
		n++
		num, _ := strconv.Atoi(a[2])
		repo[a[1]] = nil
		for _, p := range m.prs {
			if p.Number == num {
				repo[a[1]] = p
			}
		}
	}
	m.aliases = append(m.aliases, n)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": repo}})
}

func (m *mock) add(number int, branch, state string, draft bool) *ghPR {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := &ghPR{Number: number, URL: "https://github.com/acme/app/pull/" + strconv.Itoa(number),
		Title: "PR " + strconv.Itoa(number), State: strings.ToUpper(state), IsDraft: draft, HeadRefName: branch}
	m.prs = append([]*ghPR{p}, m.prs...)
	return p
}

func (m *mock) set(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn()
}

func (m *mock) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests
}

func (m *mock) provider() *GitHub {
	return &GitHub{Client: m.srv.Client(), Endpoint: func(string) string { return m.srv.URL + "/graphql" }}
}

// data is an initialized data directory.
type data struct {
	t    *testing.T
	home string
	s    *store.Store
	ix   *index.Index
}

func newData(t *testing.T) *data {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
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
	return &data{t: t, home: home, s: s, ix: ix}
}

func (d *data) append(task string, ps ...event.Payload) []event.Event {
	d.t.Helper()
	ctx := context.Background()
	b, err := d.s.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		var out []event.Event
		for _, p := range ps {
			e, err := event.New(clock, p.EventType(), task, p)
			if err != nil {
				return nil, err
			}
			out = append(out, e)
		}
		return out, nil
	})
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.ix.Sync(ctx, d.s); err != nil {
		d.t.Fatal(err)
	}
	return b.Events
}

// task creates a task with a thread on branch of repo r (no repo when r is
// "", then cwd names it) and returns its id.
func (d *data) task(title, session, r, branch, cwd string) string {
	d.t.Helper()
	id := taskid.New()
	d.append(id, event.TaskCreatedData{Title: title})
	d.thread(id, session, r, branch, cwd)
	return id
}

func (d *data) thread(task, session, r, branch, cwd string) {
	d.t.Helper()
	if cwd == "" {
		cwd = "/work/app"
	}
	d.append("", event.ThreadSeenData{Harness: "claude", Session: session, Cwd: cwd, Branch: branch, Repo: r,
		StartedAt: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)})
	d.append(task, event.SegmentStartedData{Harness: "claude", Session: session})
}

func (d *data) refresher(p Provider) *Refresher {
	return &Refresher{Home: d.home, Store: d.s, Index: d.ix, Provider: p}
}

func (d *data) refresh(p Provider, opts Options) Result {
	d.t.Helper()
	res, err := d.refresher(p).Refresh(context.Background(), opts)
	if err != nil {
		d.t.Fatal(err)
	}
	return res
}

func (d *data) links(task string) []string {
	d.t.Helper()
	ls, err := d.ix.PRLinks(context.Background(), task)
	if err != nil {
		d.t.Fatal(err)
	}
	var out []string
	for _, l := range ls {
		out = append(out, l.Repo+"#"+strconv.Itoa(l.Number)+" "+l.Status()+" "+l.Title)
	}
	return out
}

func (d *data) events() int {
	d.t.Helper()
	read, err := d.s.ReadAll(context.Background())
	if err != nil {
		d.t.Fatal(err)
	}
	return len(read.Events)
}

func (d *data) status(task string) string {
	d.t.Helper()
	st, err := d.ix.TaskState(context.Background(), task)
	if err != nil {
		d.t.Fatal(err)
	}
	return string(st)
}

func TestRefreshDiscoversLinksAndRefreshes(t *testing.T) {
	fakeGH(t, "fake-gh-token")
	d, m := newData(t), newMock(t)
	feat := d.task("Export invoices", "s1", repo, "feat-x", "")
	d.thread(feat, "s2", repo, "main", "")
	dev := d.task("On the default branch", "s3", repo, "develop", "")
	other := d.task("Other forge", "s4", "gitlab.com/acme/app", "feat-y", "")
	old := m.add(2, "feat-x", "merged", false) // an earlier pull request of a reused branch
	old.CreatedAt = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	p1 := m.add(1, "feat-x", "open", true)
	m.add(3, "main", "open", false)
	m.add(4, "develop", "open", false)
	fork := m.add(5, "feat-x", "open", false)
	fork.IsCrossRepository = true

	res := d.refresh(m.provider(), Options{})
	if !res.Asked || res.Skipped != nil || len(res.Linked) != 1 || res.Linked[0].Number != 1 || len(res.Refreshed) != 1 {
		t.Fatalf("first refresh = %+v", res)
	}
	if got := d.links(feat); len(got) != 1 || got[0] != repo+"#1 draft PR 1" {
		t.Errorf("links of feat = %q", got)
	}
	if got := d.links(dev); len(got) != 0 {
		t.Errorf("the default branch's pull request was linked: %q", got)
	}
	if got := d.links(other); len(got) != 0 {
		t.Errorf("links of the gitlab task = %q", got)
	}
	if strings.Contains(m.lastQuery, `"main"`) || m.auth[0] != "bearer fake-gh-token" {
		t.Errorf("query %q, auth %q", m.lastQuery, m.auth)
	}
	if got := d.status(feat); got != "active" {
		t.Errorf("status with a draft = %q", got)
	}

	// A rerun with nothing changed writes nothing.
	n := d.events()
	res = d.refresh(m.provider(), Options{})
	if len(res.Linked) != 0 || len(res.Refreshed) != 0 || d.events() != n {
		t.Errorf("rerun = %+v, events %d -> %d", res, n, d.events())
	}

	// Ready for review, then merged: one pr.refreshed each.
	m.set(func() { p1.IsDraft = false })
	if res = d.refresh(m.provider(), Options{}); len(res.Refreshed) != 1 || res.Refreshed[0].Status != "open" {
		t.Errorf("ready for review = %+v", res)
	}
	if got := d.status(feat); got != "in review" {
		t.Errorf("status with an open pull request = %q", got)
	}
	m.set(func() { p1.State = "MERGED"; p1.Title = "Export invoices" })
	if res = d.refresh(m.provider(), Options{}); len(res.Refreshed) != 1 || res.Refreshed[0].Status != "merged" {
		t.Errorf("merged = %+v", res)
	}
	if got := d.status(feat); got != "done" {
		t.Errorf("status after the merge = %q", got)
	}
	// A merged pull request is not asked about again, and writes nothing.
	n = d.events()
	d.refresh(m.provider(), Options{})
	if d.events() != n || strings.Contains(m.lastQuery, "pullRequest(number: 1)") {
		t.Errorf("after the merge: events %d -> %d, query %q", n, d.events(), m.lastQuery)
	}
}

func TestRefreshNeverRelinksAnUnlinkedPullRequest(t *testing.T) {
	fakeGH(t, "fake-gh-token")
	d, m := newData(t), newMock(t)
	id := d.task("Export invoices", "s1", repo, "feat-x", "")
	m.add(7, "feat-x", "open", false)
	d.refresh(m.provider(), Options{})
	ls, _ := d.ix.PRLinks(context.Background(), id)
	if len(ls) != 1 {
		t.Fatalf("links = %+v", ls)
	}
	d.append(id, event.PRUnlinkedData{Link: ls[0].LinkID})

	m.set(func() { m.prs[0].Title = "Renamed" })
	n := d.events()
	res := d.refresh(m.provider(), Options{})
	if len(res.Linked) != 0 || len(res.Refreshed) != 0 || d.events() != n {
		t.Errorf("after unlink = %+v", res)
	}
	if got := d.links(id); len(got) != 0 {
		t.Errorf("links after unlink = %q", got)
	}
}

func TestRefreshLinkedByNumberAndScope(t *testing.T) {
	fakeGH(t, "fake-gh-token")
	d, m := newData(t), newMock(t)
	id := taskid.New()
	d.append(id, event.TaskCreatedData{Title: "Linked by hand"})
	d.append(id, event.PRLinkedData{Provider: "github", Repo: repo, Number: 9})
	closed := d.task("Closed", "s9", repo, "old", "")
	d.append(closed, event.TaskClosedData{})
	m.add(9, "someone-elses-branch", "closed", false)
	m.add(10, "old", "open", false)

	res := d.refresh(m.provider(), Options{})
	if len(res.Linked) != 0 || len(res.Refreshed) != 1 || res.Refreshed[0].Number != 9 || res.Refreshed[0].Status != "closed" {
		t.Errorf("refresh = %+v", res)
	}
	// --task names one task; a closed one is covered when named, or with
	// All.
	if res = d.refresh(m.provider(), Options{Task: id}); len(res.Linked) != 0 {
		t.Errorf("--task = %+v", res)
	}
	if res = d.refresh(m.provider(), Options{All: true}); len(res.Linked) != 1 || res.Linked[0].Task != closed {
		t.Errorf("--all = %+v", res)
	}
}

func TestRefreshRecordsPRHeadBranch(t *testing.T) {
	fakeGH(t, "fake-gh-token")
	d, m := newData(t), newMock(t)
	id := d.task("Head branch anchor", "s1", repo, "feat-head", "")
	m.add(99, "feat-head", "open", false)

	res := d.refresh(m.provider(), Options{})
	if len(res.Linked) != 1 || len(res.Refreshed) != 1 {
		t.Fatalf("refresh = %+v; want 1 linked, 1 refreshed", res)
	}
	pr, ok, err := d.ix.PullRequest(context.Background(), "github", repo, 99)
	if err != nil || !ok || pr.Head != "feat-head" {
		t.Fatalf("PullRequest = %+v, %v, %v; want Head=feat-head", pr, ok, err)
	}
	cand, ok, err := d.ix.LatestOpenTaskByPRHead(context.Background(), repo, "feat-head")
	if err != nil || !ok || cand.ID != id {
		t.Fatalf("LatestOpenTaskByPRHead = %+v, %v, %v; want %s", cand, ok, err, id)
	}
	// Second refresh with unchanged head/state/title writes nothing.
	if res2 := d.refresh(m.provider(), Options{}); len(res2.Refreshed) != 0 {
		t.Fatalf("second refresh wrote %+v; want none", res2)
	}
}

func TestRefreshRepoFromWorkingDirectory(t *testing.T) {
	fakeGH(t, "fake-gh-token")
	d, m := newData(t), newMock(t)
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "git@github.com:Acme/App.git"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	id := d.task("No repo in thread.seen", "s1", "", "feat-x", dir)
	gone := d.task("Worktree deleted", "s2", "", "feat-z", filepath.Join(dir, "gone"))
	m.add(1, "feat-x", "open", false)
	m.add(2, "feat-z", "open", false)
	d.refresh(m.provider(), Options{})
	if got := d.links(id); len(got) != 1 {
		t.Errorf("links = %q", got)
	}
	if got := d.links(gone); len(got) != 0 {
		t.Errorf("links of a task whose directory is gone = %q", got)
	}
}

func TestRefreshChunksRequests(t *testing.T) {
	fakeGH(t, "fake-gh-token")
	d, m := newData(t), newMock(t)
	id := d.task("Many branches", "s0", repo, "b-0", "")
	for i := 1; i < 30; i++ {
		d.thread(id, "s"+strconv.Itoa(i), repo, "b-"+strconv.Itoa(i), "")
	}
	d.refresh(m.provider(), Options{})
	if m.count() != 2 || m.aliases[0] != MaxAliases || m.aliases[1] != 5 {
		t.Errorf("requests %d, aliases %v", m.count(), m.aliases)
	}
}

func TestRefreshSkipsSilently(t *testing.T) {
	d, m := newData(t), newMock(t)
	d.task("Export invoices", "s1", repo, "feat-x", "")
	m.add(1, "feat-x", "open", false)

	// Not logged in: gh fails, nothing is asked.
	fakeGH(t, "")
	res := d.refresh(m.provider(), Options{})
	if !errors.Is(res.Skipped, ErrNoCredentials) || m.count() != 0 {
		t.Errorf("without credentials = %+v, %d requests", res, m.count())
	}

	// Unreachable endpoint.
	fakeGH(t, "fake-gh-token")
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	res = d.refresh(&GitHub{Endpoint: func(string) string { return srv.URL }}, Options{})
	if res.Skipped == nil || len(res.Linked) != 0 {
		t.Errorf("unreachable = %+v", res)
	}

	// A refused token.
	m.set(func() { m.status = http.StatusUnauthorized })
	if res = d.refresh(m.provider(), Options{}); !errors.Is(res.Skipped, ErrNoCredentials) {
		t.Errorf("401 = %+v", res)
	}

	// Rate limited: recorded, and nothing is sent until the reset.
	reset := time.Now().Add(time.Hour).Truncate(time.Second)
	m.set(func() {
		m.status = http.StatusForbidden
		m.header = http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {strconv.FormatInt(reset.Unix(), 10)}}
	})
	res = d.refresh(m.provider(), Options{})
	var rl *RateLimitError
	if !errors.As(res.Skipped, &rl) || !rl.Reset.Equal(reset) {
		t.Fatalf("rate limited = %+v", res)
	}
	st, err := LoadState(d.home)
	if err != nil || !st.RateLimitedUntil.Equal(reset) || st.Due(time.Now()) {
		t.Errorf("state = %+v, %v", st, err)
	}
	m.set(func() { m.status, m.header = 0, nil })
	before := m.count()
	if res = d.refresh(m.provider(), Options{}); !errors.Is(res.Skipped, ErrRateLimited) || m.count() != before {
		t.Errorf("while rate limited = %+v", res)
	}
	r := d.refresher(m.provider())
	r.Now = func() time.Time { return reset.Add(time.Second) }
	if res, err = r.Refresh(context.Background(), Options{}); err != nil || res.Skipped != nil || len(res.Linked) != 1 {
		t.Errorf("after the reset = %+v, %v", res, err)
	}

	// A repository GitHub does not show is skipped.
	m.set(func() { m.notFound = true })
	r = d.refresher(m.provider())
	r.Now = func() time.Time { return reset.Add(time.Second) }
	if res, err = r.Refresh(context.Background(), Options{}); err != nil || res.Skipped != nil || !res.Asked {
		t.Errorf("not found = %+v, %v", res, err)
	}
}

func TestDefaultToken(t *testing.T) {
	ctx := context.Background()
	fakeGH(t, "fake-gh-token")
	t.Setenv("GITHUB_TOKEN", "fake-github-token")
	if tok, err := DefaultToken(ctx, "github.com"); tok != "fake-github-token" || err != nil {
		t.Errorf("GITHUB_TOKEN: %q, %v", tok, err)
	}
	t.Setenv("GH_TOKEN", "fake-gh-env-token")
	if tok, err := DefaultToken(ctx, "github.com"); tok != "fake-gh-env-token" || err != nil {
		t.Errorf("GH_TOKEN: %q, %v", tok, err)
	}
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	if tok, err := DefaultToken(ctx, "github.com"); tok != "fake-gh-token" || err != nil {
		t.Errorf("gh: %q, %v", tok, err)
	}
	if _, err := DefaultToken(ctx, "ghe.example.com"); !errors.Is(err, ErrNoCredentials) {
		t.Errorf("gh for another host: %v", err)
	}
	t.Setenv("PATH", t.TempDir()) // no gh at all
	if _, err := DefaultToken(ctx, "github.com"); !errors.Is(err, ErrNoCredentials) {
		t.Errorf("without gh: %v", err)
	}

	calls := 0
	g := &GitHub{Token: func(context.Context, string) (string, error) { calls++; return "", ErrNoCredentials }}
	for range 2 {
		if _, err := g.Fetch(ctx, Query{Repo: repo, Branches: []string{"x"}}); !errors.Is(err, ErrNoCredentials) {
			t.Error(err)
		}
	}
	if calls != 1 {
		t.Errorf("token looked up %d times", calls)
	}
}

func TestStateDue(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		st   State
		want bool
	}{
		{State{}, true},
		{State{LastAttemptAt: now.Add(-TTL + time.Second)}, false},
		{State{LastAttemptAt: now.Add(-TTL)}, true},
		{State{LastAttemptAt: now.Add(time.Hour)}, true},
		{State{RateLimitedUntil: now.Add(time.Minute)}, false},
		{State{RateLimitedUntil: now}, true},
	}
	for _, c := range cases {
		if got := c.st.Due(now); got != c.want {
			t.Errorf("%+v.Due = %t", c.st, got)
		}
	}
	home := t.TempDir()
	if !Due(home, now) {
		t.Error("missing pr.state is not due")
	}
	if err := SaveState(home, State{LastAttemptAt: now}); err != nil {
		t.Fatal(err)
	}
	if Due(home, now.Add(time.Minute)) {
		t.Error("due a minute after a refresh")
	}
	if fi, err := os.Stat(StatePath(home)); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Errorf("pr.state: %v, %v", fi, err)
	}
}

func TestRefreshLinksPullRequestsMergedBeforeDiscovery(t *testing.T) {
	fakeGH(t, "fake-gh-token")
	d, m := newData(t), newMock(t)
	// The threads start at 2026-11-30 09:00 UTC.
	merged := d.task("Merged while offline", "s1", repo, "feat-offline", "")
	reused := d.task("Reused branch name", "s2", repo, "fix-typo", "")
	closed := d.task("Closed while offline", "s3", repo, "feat-abandoned", "")

	mergedAt := time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC)
	p := m.add(1, "feat-offline", "merged", false)
	p.CreatedAt, p.MergedAt = time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC), &mergedAt
	old := m.add(2, "fix-typo", "merged", false)
	old.CreatedAt, old.MergedAt = time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC), &mergedAt
	c := m.add(3, "feat-abandoned", "closed", false)
	c.CreatedAt = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC) // at the start counts

	res := d.refresh(m.provider(), Options{})
	if len(res.Linked) != 2 || len(res.Refreshed) != 2 {
		t.Fatalf("refresh = %+v", res)
	}
	if got := d.links(merged); len(got) != 1 || got[0] != repo+"#1 merged PR 1" {
		t.Errorf("links of the task merged offline = %q", got)
	}
	if got := d.status(merged); got != "done" {
		t.Errorf("status of the task merged offline = %q", got)
	}
	if got := d.links(reused); len(got) != 0 {
		t.Errorf("an old merged pull request of a reused branch was linked: %q", got)
	}
	if got := d.status(reused); got != "active" {
		t.Errorf("status of the reused branch's task = %q", got)
	}
	if got := d.links(closed); len(got) != 1 || got[0] != repo+"#3 closed PR 3" {
		t.Errorf("links of the closed pull request's task = %q", got)
	}
	n := d.events()
	d.refresh(m.provider(), Options{})
	if d.events() != n {
		t.Errorf("rerun wrote %d events", d.events()-n)
	}
}
