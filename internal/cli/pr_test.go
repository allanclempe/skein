package cli

import (
	"encoding/json"
	"fmt"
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
	"github.com/allanclempe/skein/internal/pr"
)

// deadEndpoint is where pull requests are read from unless a test says
// otherwise: nothing listens there.
const deadEndpoint = "http://127.0.0.1:1/graphql"

// TestMain keeps every test away from GitHub and from real credentials:
// the token variables are cleared, a gh that fails comes first on PATH, and
// the provider points at deadEndpoint.
func TestMain(m *testing.M) {
	os.Unsetenv("GH_TOKEN")
	os.Unsetenv("GITHUB_TOKEN")
	dir, err := os.MkdirTemp("", "skein-cli-gh-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	newPRProvider = func() pr.Provider { return githubAt(deadEndpoint) }
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func githubAt(url string) *pr.GitHub {
	return &pr.GitHub{Endpoint: func(string) string { return url }}
}

// withToken puts a gh first on PATH that prints a fake token.
func withToken(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake gh is a shell script")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\necho fake-token\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// usePRProvider makes commands read pull requests from url until the test
// ends.
func usePRProvider(t *testing.T, url string) {
	t.Helper()
	old := newPRProvider
	newPRProvider = func() pr.Provider { return githubAt(url) }
	t.Cleanup(func() { newPRProvider = old })
}

type fakePR struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Draft  bool   `json:"isDraft"`
	Branch string `json:"headRefName"`
}

// prServer is a GitHub GraphQL mock for github.com/acme/app, default
// branch main.
type prServer struct {
	mu       sync.Mutex
	prs      []*fakePR
	requests int
	srv      *httptest.Server
}

var (
	mockBranch = regexp.MustCompile(`(b\d+): pullRequests\(headRefName: \$(b\d+)`)
	mockNumber = regexp.MustCompile(`(n\d+): pullRequest\(number: (\d+)\)`)
)

func newPRServer(t *testing.T, prs ...*fakePR) *prServer {
	t.Helper()
	s := &prServer{prs: prs}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.requests++
		if r.Header.Get("Authorization") != "bearer fake-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Query     string            `json:"query"`
			Variables map[string]string `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		repo := map[string]any{"defaultBranchRef": map[string]any{"name": "main"}}
		for _, a := range mockBranch.FindAllStringSubmatch(req.Query, -1) {
			nodes := []*fakePR{}
			for _, p := range s.prs {
				if p.Branch == req.Variables[a[2]] {
					nodes = append(nodes, p)
				}
			}
			repo[a[1]] = map[string]any{"nodes": nodes}
		}
		for _, a := range mockNumber.FindAllStringSubmatch(req.Query, -1) {
			n, _ := strconv.Atoi(a[2])
			repo[a[1]] = nil
			for _, p := range s.prs {
				if p.Number == n {
					repo[a[1]] = p
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": repo}})
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *prServer) url() string { return s.srv.URL + "/graphql" }

func (s *prServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

func (s *prServer) set(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn()
}

// taskOnBranch creates a task whose thread runs on branch of
// github.com/acme/app.
func taskOnBranch(t *testing.T, home, id, title, session, branch string) {
	t.Helper()
	appendEvents(t, home,
		newEvent(t, id, event.TaskCreatedData{Title: title}),
		newEvent(t, "", event.ThreadSeenData{Harness: "claude", Session: session, Cwd: "/work/app",
			Branch: branch, Repo: "github.com/acme/app", StartedAt: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)}),
	)
	appendEvents(t, home, newEvent(t, id, event.SegmentStartedData{Harness: "claude", Session: session}))
}

func TestPRRefreshCommand(t *testing.T) {
	withToken(t)
	home := initHome(t)
	const feat, onMain = "01JDW8H2C5E9QK7M3T1V6R4XNA", "01JDW8H2C5E9QK7M3T1V6R4XNB"
	taskOnBranch(t, home, feat, "Export invoices", "s1", "feat/export")
	taskOnBranch(t, home, onMain, "Hotfix on main", "s2", "main")
	srv := newPRServer(t,
		&fakePR{Number: 12, URL: "https://github.com/acme/app/pull/12", Title: "Export invoices", State: "OPEN", Branch: "feat/export"},
		&fakePR{Number: 3, URL: "https://github.com/acme/app/pull/3", Title: "Old export", State: "MERGED", Branch: "feat/export"},
		&fakePR{Number: 4, URL: "https://github.com/acme/app/pull/4", Title: "Release", State: "OPEN", Branch: "main"},
	)
	usePRProvider(t, srv.url())

	r := run(t, home, "pr", "refresh")
	if r.code != 0 || r.stderr != "" || !strings.Contains(r.stdout, "Linked github.com/acme/app#12 to") ||
		!strings.Contains(r.stdout, "github.com/acme/app#12 is open: Export invoices") || strings.Contains(r.stdout, "#3") || strings.Contains(r.stdout, "#4") {
		t.Fatalf("pr refresh = %+v", r)
	}
	list := mustRun(t, home, "list")
	if !strings.Contains(list, "in review") {
		t.Errorf("list after refresh:\n%s", list)
	}
	show := mustRun(t, home, "show", onMain)
	if strings.Contains(show, "#4") {
		t.Errorf("the task on main got a pull request:\n%s", show)
	}

	events := eventCount(t, home)
	if out := mustRun(t, home, "pr", "refresh"); out != "Pull requests are up to date.\n" {
		t.Errorf("rerun = %q", out)
	}
	if n := eventCount(t, home); n != events {
		t.Errorf("rerun wrote %d events", n-events)
	}

	if r := run(t, home, "pr", "refresh", "--task", "nosuchtask"); r.code == 0 {
		t.Errorf("--task with an unknown task = %+v", r)
	}
	srv.set(func() { srv.prs[0].State = "MERGED" })
	if out := mustRun(t, home, "pr", "refresh", "--task", feat); !strings.Contains(out, "#12 is merged") {
		t.Errorf("--task = %q", out)
	}
	if list := mustRun(t, home, "list", "--state", "done"); !strings.Contains(list, "Export invoices") {
		t.Errorf("list --state done:\n%s", list)
	}
}

func TestPRRefreshSilentWithoutGitHub(t *testing.T) {
	home := initHome(t)
	taskOnBranch(t, home, "01JDW8H2C5E9QK7M3T1V6R4XNA", "Export invoices", "s1", "feat/export")
	srv := newPRServer(t, &fakePR{Number: 12, State: "OPEN", Branch: "feat/export"})

	// No token, and gh fails (TestMain).
	usePRProvider(t, srv.url())
	if r := run(t, home, "pr", "refresh"); r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Errorf("without credentials = %+v", r)
	}
	if srv.count() != 0 {
		t.Errorf("%d requests without credentials", srv.count())
	}
	// gh missing altogether: PATH holds git alone.
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	onlyGit := t.TempDir()
	if err := os.Symlink(gitBin, filepath.Join(onlyGit, "git")); err != nil {
		t.Skip("cannot symlink git:", err)
	}
	t.Setenv("PATH", onlyGit)
	if r := run(t, home, "pr", "refresh"); r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Errorf("without gh = %+v", r)
	}
	if r := run(t, home, "pr", "refresh", "--verbose"); r.code != 0 || !strings.Contains(r.stderr, "no GitHub credentials") {
		t.Errorf("--verbose without gh = %+v", r)
	}
	// Unreachable endpoint.
	withToken(t)
	usePRProvider(t, deadEndpoint)
	if r := run(t, home, "pr", "refresh"); r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Errorf("unreachable = %+v", r)
	}
	if r := run(t, home, "pr", "refresh", "--verbose"); r.code != 0 || !strings.Contains(r.stderr, "not refreshed") {
		t.Errorf("--verbose unreachable = %+v", r)
	}
}

func TestSyncRefreshesPullRequests(t *testing.T) {
	withToken(t)
	a, b := initHome(t), initHome(t)
	remote := bareRemote(t)
	mustRun(t, a, "sync", "remote", "set", remote)
	mustRun(t, b, "sync", "remote", "set", remote)
	const id = "01JDW8H2C5E9QK7M3T1V6R4XNA"
	taskOnBranch(t, a, id, "Export invoices", "s1", "feat/export")
	srv := newPRServer(t, &fakePR{Number: 12, URL: "https://github.com/acme/app/pull/12", Title: "Export invoices", State: "OPEN", Branch: "feat/export"})

	// A sync ends with a refresh, which links the pull request.
	usePRProvider(t, srv.url())
	if out := mustRun(t, a, "sync"); !strings.Contains(out, "Linked github.com/acme/app#12") {
		t.Errorf("sync of a = %q", out)
	}
	if srv.count() != 1 {
		t.Fatalf("%d requests after a sync", srv.count())
	}
	st, err := pr.LoadState(a)
	if err != nil || st.LastAttemptAt.IsZero() {
		t.Errorf("pr.state = %+v, %v", st, err)
	}
	// Within 5 minutes, a sync does not refresh again.
	srv.set(func() { srv.prs[0].State = "MERGED" })
	mustRun(t, a, "sync")
	mustRun(t, a, "sync", "--quiet")
	if srv.count() != 1 {
		t.Errorf("%d requests after syncs within the TTL", srv.count())
	}

	// B, with GitHub unreachable, takes the state from the synced events.
	usePRProvider(t, deadEndpoint)
	if r := run(t, b, "sync"); r.code != 0 || r.stderr != "" {
		t.Fatalf("sync of b = %+v", r)
	}
	if list := mustRun(t, b, "list"); !strings.Contains(list, "in review") {
		t.Errorf("b's list:\n%s", list)
	}

	// An on-demand refresh ignores the TTL; once synced, B sees the merge.
	usePRProvider(t, srv.url())
	if out := mustRun(t, a, "pr", "refresh"); !strings.Contains(out, "#12 is merged") {
		t.Errorf("pr refresh = %q", out)
	}
	mustRun(t, a, "sync")
	usePRProvider(t, deadEndpoint)
	mustRun(t, b, "sync")
	if list := mustRun(t, b, "list"); !strings.Contains(list, "done") || strings.Contains(list, "in review") {
		t.Errorf("b's list after the merge:\n%s", list)
	}

	// A background sync refreshes too, once the TTL has passed.
	st, _ = pr.LoadState(a)
	st.LastAttemptAt = st.LastAttemptAt.Add(-pr.TTL)
	if err := pr.SaveState(a, st); err != nil {
		t.Fatal(err)
	}
	sst := syncState(t, a)
	sst.LastAttemptAt = sst.LastAttemptAt.Add(-time.Hour)
	b2, _ := json.Marshal(sst)
	if err := os.WriteFile(filepath.Join(a, "sync.state"), b2, 0o600); err != nil {
		t.Fatal(err)
	}
	usePRProvider(t, srv.url())
	before := srv.count()
	backgroundSilent(t, a)
	if srv.count() != before+1 {
		t.Errorf("background sync made %d requests", srv.count()-before)
	}
	// And a sync that fails to reach its remote does not.
	cfg, _ := config.Load(a)
	cfg.Sync.RemoteURL = filepath.Join(t.TempDir(), "gone.git")
	if err := config.Save(a, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(pr.StatePath(a)); err != nil {
		t.Fatal(err)
	}
	if r := run(t, a, "sync"); r.code == 0 {
		t.Errorf("sync to a missing remote = %+v", r)
	}
	if srv.count() != before+1 {
		t.Errorf("a failed sync refreshed pull requests")
	}
}
