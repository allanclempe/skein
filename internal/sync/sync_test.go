package sync

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/task"
)

// isolateGit keeps the user's git configuration out of the tests.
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

func runGit(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRemote creates an empty bare repository to sync through.
func newRemote(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data.git")
	runGit(t, "init", "--bare", "--quiet", dir)
	return dir
}

// newDevice sets up a data directory for device, as skein init does, syncing
// through remote in mode.
func newDevice(t *testing.T, device, remote, mode string) string {
	t.Helper()
	home := t.TempDir()
	if _, err := store.InitRepo(context.Background(), home); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Device: config.Device{ID: device}, Sync: config.Sync{RemoteURL: remote, RefMode: mode}}
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	return home
}

// withTasks opens home's store and index as the task service.
func withTasks(t *testing.T, home string, fn func(*task.Service, *index.Index)) {
	t.Helper()
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	ix, err := index.Open(context.Background(), index.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	fn(task.New(s, ix), ix)
}

func createTask(t *testing.T, home, title string) task.Task {
	t.Helper()
	var created task.Task
	withTasks(t, home, func(svc *task.Service, _ *index.Index) {
		var err error
		if created, err = svc.Create(context.Background(), title); err != nil {
			t.Fatal(err)
		}
	})
	return created
}

// indexState is what an index holds, to compare two devices'.
type indexState struct {
	Tasks  []index.Task
	MaxHLC string
}

func stateOf(t *testing.T, home string) indexState {
	t.Helper()
	var st indexState
	withTasks(t, home, func(svc *task.Service, ix *index.Index) {
		ctx := context.Background()
		if err := svc.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		var err error
		if st.Tasks, err = ix.Tasks(ctx); err != nil {
			t.Fatal(err)
		}
		if st.MaxHLC, err = ix.MaxHLC(ctx); err != nil {
			t.Fatal(err)
		}
	})
	return st
}

func mustSync(t *testing.T, home string, opts Options) Result {
	t.Helper()
	res, err := Run(context.Background(), home, opts)
	if err != nil {
		t.Fatalf("sync %s: %v", home, err)
	}
	return res
}

func remoteRefs(t *testing.T, remote string) []string {
	t.Helper()
	out := runGit(t, "--git-dir", remote, "for-each-ref", "--format=%(refname)")
	return strings.Fields(out)
}

func TestSyncConverges(t *testing.T) {
	for _, mode := range []string{config.RefModeCustom, config.RefModeBranch} {
		t.Run(mode, func(t *testing.T) {
			isolateGit(t)
			remote := newRemote(t)
			a := newDevice(t, "laptop-a1", remote, mode)
			b := newDevice(t, "desk-b2", "file://"+filepath.ToSlash(remote), mode)

			// Device a's clock runs an hour ahead: b must stamp after it.
			ahead := hlc.Timestamp{WallMs: time.Now().Add(time.Hour).UnixMilli(), Device: "laptop-a1"}
			if err := os.WriteFile(filepath.Join(a, store.HLCFile), []byte(ahead.String()+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			createTask(t, a, "Ship sync")
			createTask(t, b, "Write docs")

			res := mustSync(t, a, Options{})
			if res.Push != Pushed || !res.Fetched || len(res.Updated) != 0 {
				t.Errorf("first sync of a = %+v", res)
			}
			res = mustSync(t, b, Options{})
			if res.Push != Pushed || !slices.Equal(res.Updated, []string{"laptop-a1"}) || res.Index.Events == 0 {
				t.Errorf("sync of b = %+v", res)
			}
			res = mustSync(t, a, Options{})
			if res.Push != PushUpToDate || !slices.Equal(res.Updated, []string{"desk-b2"}) {
				t.Errorf("second sync of a = %+v", res)
			}

			sa, sb := stateOf(t, a), stateOf(t, b)
			if len(sa.Tasks) != 2 || !reflect.DeepEqual(sa, sb) {
				t.Errorf("devices differ:\na %+v\nb %+v", sa, sb)
			}

			// b observed a's clock, so its next event is stamped after it.
			later := createTask(t, b, "After sync")
			withTasks(t, b, func(svc *task.Service, ix *index.Index) {
				if err := svc.Sync(context.Background()); err != nil {
					t.Fatal(err)
				}
				max, err := ix.MaxHLC(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if ts, _ := hlc.Parse(max); ts.Device != "desk-b2" || ts.WallMs < ahead.WallMs {
					t.Errorf("b's newest HLC %s is not after a's %s (task %s)", max, ahead, later.ID)
				}
			})

			refs := remoteRefs(t, remote)
			var want []string
			for _, d := range []string{"desk-b2", "laptop-a1"} {
				want = append(want, RemoteRef(mode, d))
			}
			if !slices.Equal(refs, want) {
				t.Errorf("remote refs = %v, want %v", refs, want)
			}
			if got := runGit(t, "--git-dir", store.RepoPath(b), "for-each-ref", "--format=%(refname)", store.RemotePrefix); !strings.Contains(got, "refs/skein/remote/laptop-a1") {
				t.Errorf("b's fetched refs = %q", got)
			}
		})
	}
}

func TestSyncPushOnlyFetchOnly(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	a := newDevice(t, "laptop-a1", remote, "")
	b := newDevice(t, "desk-b2", remote, "")

	if res := mustSync(t, a, Options{}); res.Push != PushNothing {
		t.Errorf("sync with no events: push = %v", res.Push)
	}
	createTask(t, a, "Ship sync")
	res := mustSync(t, a, Options{PushOnly: true})
	if res.Push != Pushed || res.Fetched {
		t.Errorf("push-only = %+v", res)
	}
	createTask(t, b, "Write docs")
	res = mustSync(t, b, Options{FetchOnly: true})
	if res.Push != PushSkipped || !res.Fetched || !slices.Equal(res.Updated, []string{"laptop-a1"}) {
		t.Errorf("fetch-only = %+v", res)
	}
	if refs := remoteRefs(t, remote); !slices.Equal(refs, []string{"refs/skein/dev/laptop-a1"}) {
		t.Errorf("fetch-only pushed: remote refs = %v", refs)
	}
	if _, err := Run(context.Background(), b, Options{PushOnly: true, FetchOnly: true}); err == nil {
		t.Error("push-only with fetch-only succeeded")
	}
}

func TestSyncCustomRefRejected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell hook")
	}
	isolateGit(t)
	remote := newRemote(t)
	hook := filepath.Join(remote, "hooks", "pre-receive")
	script := "#!/bin/sh\nwhile read old new ref; do case \"$ref\" in refs/heads/*) ;; *) echo \"only branches\" >&2; exit 1;; esac; done\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a := newDevice(t, "laptop-a1", remote, config.RefModeCustom)
	createTask(t, a, "Ship sync")

	_, err := Run(context.Background(), a, Options{})
	var rejected *RefRejectedError
	if !errors.As(err, &rejected) || !strings.Contains(err.Error(), "--ref-mode branch") || !strings.Contains(err.Error(), "refs/heads/skein/dev/laptop-a1") {
		t.Fatalf("sync to a host refusing custom refs = %v", err)
	}

	cfg, _ := config.Load(a)
	cfg.Sync.RefMode = config.RefModeBranch
	if err := config.Save(a, cfg); err != nil {
		t.Fatal(err)
	}
	if res := mustSync(t, a, Options{}); res.Push != Pushed {
		t.Errorf("branch mode push = %v", res.Push)
	}
}

func TestSyncDiverged(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	a := newDevice(t, "laptop-a1", remote, "")
	twin := newDevice(t, "laptop-a1", remote, "")
	createTask(t, a, "Ship sync")
	createTask(t, twin, "Other")
	mustSync(t, a, Options{})
	_, err := Run(context.Background(), twin, Options{})
	var diverged *DivergedError
	if !errors.As(err, &diverged) || !strings.Contains(err.Error(), "same device id") {
		t.Fatalf("push of a diverged ref = %v", err)
	}
}

func TestSyncRewrittenRemoteRef(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	a := newDevice(t, "laptop-a1", remote, "")
	b := newDevice(t, "desk-b2", remote, "")
	createTask(t, a, "Before compaction")
	mustSync(t, a, Options{})
	mustSync(t, b, Options{})

	// a's ref is replaced on the remote by unrelated history, as a
	// compaction would; the fetch must take it and b's index rebuild.
	rewritten := newDevice(t, "laptop-a1", remote, "")
	createTask(t, rewritten, "After compaction")
	runGit(t, "--git-dir", store.RepoPath(rewritten), "push", "--quiet", remote, "+refs/skein/dev/laptop-a1:refs/skein/dev/laptop-a1")

	res := mustSync(t, b, Options{})
	if !res.Index.Rebuilt || !slices.Equal(res.Updated, []string{"laptop-a1"}) {
		t.Errorf("sync after rewrite = %+v", res)
	}
	st := stateOf(t, b)
	if len(st.Tasks) != 1 || st.Tasks[0].Title != "After compaction" {
		t.Errorf("b's tasks after rewrite = %+v", st.Tasks)
	}
}

func TestSyncErrors(t *testing.T) {
	isolateGit(t)
	home := newDevice(t, "laptop-a1", "", "")
	if _, err := Run(context.Background(), home, Options{}); !errors.Is(err, ErrNoRemote) {
		t.Errorf("sync without remote = %v", err)
	}

	home = newDevice(t, "laptop-a1", newRemote(t), "")
	l := flock.New(filepath.Join(home, LockFile))
	if ok, err := l.TryLock(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	defer l.Close()
	if _, err := Run(context.Background(), home, Options{}); !errors.Is(err, ErrBusy) {
		t.Errorf("sync while locked = %v", err)
	}
	l.Close()

	missing := newDevice(t, "laptop-a1", filepath.Join(t.TempDir(), "missing.git"), "")
	if _, err := Run(context.Background(), missing, Options{FetchOnly: true}); err == nil || !strings.Contains(err.Error(), "fetch") {
		t.Errorf("sync with a missing remote = %v", err)
	}
}

func TestRefspecs(t *testing.T) {
	for _, tc := range []struct{ mode, push, fetch string }{
		{config.RefModeCustom, "refs/skein/dev/me:refs/skein/dev/me", "+refs/skein/dev/*:refs/skein/remote/*"},
		{config.RefModeBranch, "refs/skein/dev/me:refs/heads/skein/dev/me", "+refs/heads/skein/dev/*:refs/skein/remote/*"},
	} {
		if push, fetch := Refspecs(tc.mode, "me"); push != tc.push || fetch != tc.fetch {
			t.Errorf("%s: %q %q", tc.mode, push, fetch)
		}
	}
}

func TestListRemoteForeignRefs(t *testing.T) {
	isolateGit(t)
	remote := newRemote(t)
	a := newDevice(t, "laptop-a1", remote, "")
	refs, err := ListRemote(context.Background(), a, remote)
	if err != nil || len(refs) != 0 {
		t.Fatalf("empty remote: %v %v", refs, err)
	}
	createTask(t, a, "Ship sync")
	mustSync(t, a, Options{})
	runGit(t, "--git-dir", store.RepoPath(a), "push", "--quiet", remote, "refs/skein/dev/laptop-a1:refs/heads/main")
	refs, err = ListRemote(context.Background(), a, remote)
	if err != nil {
		t.Fatal(err)
	}
	if got := ForeignRefs(refs); !slices.Equal(got, []string{"refs/heads/main"}) {
		t.Errorf("foreign refs of %v = %v", refs, got)
	}
}

func TestProbeURL(t *testing.T) {
	for remote, want := range map[string]string{
		"https://github.com/me/skein-data.git":       "https://github.com/me/skein-data.git/info/refs?service=git-upload-pack",
		"https://user:tok@git.example.com:8443/a/b/": "https://git.example.com:8443/a/b.git/info/refs?service=git-upload-pack",
		"git@github.com:me/skein-data.git":           "https://github.com/me/skein-data.git/info/refs?service=git-upload-pack",
		"gitlab.com:group/sub/data":                  "https://gitlab.com/group/sub/data.git/info/refs?service=git-upload-pack",
		"ssh://git@bitbucket.org/me/data.git":        "https://bitbucket.org/me/data.git/info/refs?service=git-upload-pack",
		"git@nas.local:srv/data.git":                 "",
		"ssh://git@nas.local/srv/data.git":           "",
		"http://git.example.com/a/b.git":             "",
		"file:///srv/data.git":                       "",
		"/srv/data.git":                              "",
		"C:\\data\\skein.git":                        "",
		"https://github.com/":                        "",
	} {
		got, ok := ProbeURL(remote)
		if got != want || ok != (want != "") {
			t.Errorf("ProbeURL(%q) = %q %v, want %q", remote, got, ok, want)
		}
	}
}

func TestProbe(t *testing.T) {
	status := http.StatusOK
	var path, auth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.RequestURI(), r.Header.Get("Authorization")
		w.WriteHeader(status)
	}))
	defer srv.Close()
	remote := srv.URL + "/me/skein-data.git"
	ctx := context.Background()

	res := Probe(ctx, srv.Client(), remote)
	if res.Visibility != Public || path != "/me/skein-data.git/info/refs?service=git-upload-pack" || auth != "" {
		t.Errorf("200: %+v, path %q, auth %q", res, path, auth)
	}
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		status = code
		if res := Probe(ctx, srv.Client(), remote); res.Visibility != Private {
			t.Errorf("%d: %+v", code, res)
		}
	}
	status = http.StatusInternalServerError
	if res := Probe(ctx, srv.Client(), remote); res.Visibility != Unknown || res.Err == nil {
		t.Errorf("500: %+v", res)
	}
	if res := Probe(ctx, srv.Client(), "/srv/data.git"); res.Visibility != NotProbed {
		t.Errorf("local path: %+v", res)
	}
	srv.Close()
	if res := Probe(ctx, srv.Client(), remote); res.Visibility != Unknown || res.Err == nil {
		t.Errorf("closed server: %+v", res)
	}
}

// unreachable returns remote URLs that fail the way an offline device or a
// refused credential does, without leaving this machine: a path that does
// not exist, a closed localhost port, and a local server asking for a
// password git may not prompt for.
func unreachable(t *testing.T) map[string]string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + ln.Addr().String() + "/me/skein-data.git"
	ln.Close()
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(auth.Close)
	return map[string]string{
		"missing path": filepath.Join(t.TempDir(), "missing.git"),
		"closed port":  closed,
		"auth refused": auth.URL + "/me/skein-data.git",
	}
}

func TestBackgroundOffline(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	for name, url := range unreachable(t) {
		t.Run(name, func(t *testing.T) {
			home := newDevice(t, "laptop-a1", url, "")
			createTask(t, home, "Offline work")
			now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			got, err := Background(ctx, home, now)
			if got != Synced || err == nil {
				t.Fatalf("Background = %v, %v", got, err)
			}
			st, err := LoadState(home)
			if err != nil {
				t.Fatal(err)
			}
			if !st.LastAttemptAt.Equal(now) || !st.LastSuccessAt.IsZero() || st.LastError == "" {
				t.Errorf("state = %+v", st)
			}
			// Back to back: the second call within min_interval_secs does
			// not reach the remote again.
			if got, err := Background(ctx, home, now.Add(29*time.Second)); got != SkippedRecent || err != nil {
				t.Errorf("second Background = %v, %v", got, err)
			}
			if again, _ := LoadState(home); again != st {
				t.Errorf("a skipped sync changed the state: %+v", again)
			}
		})
	}
}

func TestBackground(t *testing.T) {
	isolateGit(t)
	ctx := context.Background()
	remote := newRemote(t)

	if got, err := Background(ctx, newDevice(t, "laptop-a1", "", ""), time.Now()); got != SkippedNoRemote || err != nil {
		t.Errorf("Background without remote = %v, %v", got, err)
	}

	home := newDevice(t, "laptop-a1", remote, "")
	createTask(t, home, "Ship background sync")

	l := flock.New(filepath.Join(home, LockFile))
	if ok, err := l.TryLock(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if got, err := Background(ctx, home, time.Now()); got != SkippedBusy || err != nil {
		t.Errorf("Background while locked = %v, %v", got, err)
	}
	l.Close()
	if _, err := os.Stat(StatePath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a skipped sync wrote %s: %v", StateFile, err)
	}

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if got, err := Background(ctx, home, t0); got != Synced || err != nil {
		t.Fatalf("Background = %v, %v", got, err)
	}
	if refs := remoteRefs(t, remote); !slices.Contains(refs, "refs/skein/dev/laptop-a1") {
		t.Errorf("remote refs = %v", refs)
	}
	st, _ := LoadState(home)
	if want := (State{LastAttemptAt: t0, LastSuccessAt: t0}); st != want {
		t.Errorf("state = %+v, want %+v", st, want)
	}
	if got, _ := Background(ctx, home, t0.Add(10*time.Second)); got != SkippedRecent {
		t.Errorf("Background 10s later = %v", got)
	}
	if got, err := Background(ctx, home, t0.Add(30*time.Second)); got != Synced || err != nil {
		t.Errorf("Background 30s later = %v, %v", got, err)
	}

	// A failure is recorded, and the next success clears it.
	cfg, _ := config.Load(home)
	cfg.Sync.RemoteURL = filepath.Join(t.TempDir(), "missing.git")
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(time.Minute)
	if _, err := Background(ctx, home, t1); err == nil {
		t.Fatal("Background to a missing remote succeeded")
	}
	if st, _ := LoadState(home); st.LastError == "" || !st.LastSuccessAt.Equal(t0.Add(30*time.Second)) {
		t.Errorf("state after a failure = %+v", st)
	}
	cfg.Sync.RemoteURL, cfg.Sync.MinIntervalSecs = remote, 5
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	if got, err := Background(ctx, home, t1.Add(5*time.Second)); got != Synced || err != nil {
		t.Errorf("Background after min_interval_secs 5 = %v, %v", got, err)
	}
	if st, _ := LoadState(home); st.LastError != "" || !st.LastSuccessAt.Equal(t1.Add(5*time.Second)) {
		t.Errorf("state after recovering = %+v", st)
	}

	// A foreground sync records its outcome too.
	before := time.Now()
	mustSync(t, home, Options{})
	if st, _ := LoadState(home); st.LastSuccessAt.Before(before) || st.LastError != "" {
		t.Errorf("state after skein sync = %+v", st)
	}
	if Due(home, cfg, time.Now()) {
		t.Error("Due right after a sync")
	}
	if !Due(home, cfg, time.Now().Add(5*time.Second)) {
		t.Error("not Due after min_interval_secs")
	}
}

func TestStateDue(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		st   State
		now  time.Time
		want bool
	}{
		{State{}, t0, true},
		{State{LastAttemptAt: t0}, t0.Add(29 * time.Second), false},
		{State{LastAttemptAt: t0}, t0.Add(30 * time.Second), true},
		{State{LastAttemptAt: t0}, t0.Add(-time.Hour), true}, // clock set back
	} {
		if got := c.st.Due(30, c.now); got != c.want {
			t.Errorf("%+v.Due(30, %s) = %t", c.st, c.now, got)
		}
	}
}
