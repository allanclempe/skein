package cli

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/hooks"
	"github.com/allanclempe/skein/internal/store"
	skeinsync "github.com/allanclempe/skein/internal/sync"
)

func bareRemote(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data.git")
	if out, err := exec.Command("git", "init", "--bare", "--quiet", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	return dir
}

// withProbe points the public-repository probe at a server answering status.
func withProbe(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	old := probeClient
	probeClient = srv.Client()
	t.Cleanup(func() { probeClient = old })
	return srv
}

func TestSyncCommand(t *testing.T) {
	a, b := initHome(t), initHome(t)
	remote := bareRemote(t)

	if r := run(t, a, "sync"); r.code == 0 || !strings.Contains(r.stderr, "skein sync remote set") {
		t.Errorf("sync without remote = %d, stderr %q", r.code, r.stderr)
	}
	out := mustRun(t, a, "sync", "remote", "set", remote)
	if !strings.Contains(out, "ref mode custom") {
		t.Errorf("remote set = %q", out)
	}
	mustRun(t, b, "sync", "remote", "set", "--ref-mode", "branch", remote)
	mustRun(t, b, "sync", "remote", "set", remote) // back to custom
	if cfg, _ := config.Load(b); cfg.Sync.RefMode != "" || cfg.Sync.RemoteURL != remote {
		t.Errorf("b's sync config = %+v", cfg.Sync)
	}

	mustRun(t, a, "new", "Ship sync")
	mustRun(t, b, "new", "Write docs")
	if out := mustRun(t, a, "sync"); !strings.Contains(out, "Pushed this device's events") || !strings.Contains(out, "No new events") {
		t.Errorf("sync of a = %q", out)
	}
	if out := mustRun(t, b, "sync"); !strings.Contains(out, "Fetched new events from") {
		t.Errorf("sync of b = %q", out)
	}
	if out := mustRun(t, a, "sync", "--quiet"); out != "" {
		t.Errorf("sync --quiet printed %q", out)
	}
	la, lb := mustRun(t, a, "list"), mustRun(t, b, "list")
	if la != lb || !strings.Contains(la, "Ship sync") || !strings.Contains(la, "Write docs") {
		t.Errorf("lists differ:\n%s\n%s", la, lb)
	}
	if out := mustRun(t, a, "sync", "--push-only"); !strings.Contains(out, "up to date") || strings.Contains(out, "events from") {
		t.Errorf("sync --push-only = %q", out)
	}
	if r := run(t, a, "sync", "--push-only", "--fetch-only"); r.code == 0 {
		t.Error("sync --push-only --fetch-only succeeded")
	}
}

func TestSyncRemoteShowRemove(t *testing.T) {
	home := initHome(t)
	if out := mustRun(t, home, "sync", "remote", "show"); !strings.Contains(out, "No sync remote") {
		t.Errorf("show without remote = %q", out)
	}
	if r := run(t, home, "sync", "remote", "set", "--ref-mode", "tags", bareRemote(t)); r.code == 0 || !strings.Contains(r.stderr, "ref_mode") {
		t.Errorf("set --ref-mode tags = %d %q", r.code, r.stderr)
	}
	remote := bareRemote(t)
	mustRun(t, home, "sync", "remote", "set", "--ref-mode", "branch", remote)
	out := mustRun(t, home, "sync", "remote", "show")
	for _, want := range []string{remote, "branch", "auto_sync          true", "min_interval_secs  30"} {
		if !strings.Contains(out, want) {
			t.Errorf("show = %q, want %q", out, want)
		}
	}
	mustRun(t, home, "sync", "remote", "remove")
	if cfg, _ := config.Load(home); cfg.Sync.RemoteURL != "" || cfg.Sync.RefMode != "" {
		t.Errorf("after remove: %+v", cfg.Sync)
	}
	if r := run(t, home, "sync", "remote", "remove"); r.code == 0 {
		t.Error("remove without remote succeeded")
	}
}

func TestSyncRemoteSetPublic(t *testing.T) {
	home := initHome(t)
	srv := withProbe(t, http.StatusOK)
	url := srv.URL + "/me/skein-data.git"

	r := run(t, home, "sync", "remote", "set", url)
	if r.code == 0 || !strings.Contains(r.stderr, "public repository") || !strings.Contains(r.stderr, "--allow-public") {
		t.Errorf("set public = %d, stderr %q", r.code, r.stderr)
	}
	if cfg, _ := config.Load(home); cfg.Sync.RemoteURL != "" {
		t.Errorf("public remote was saved: %+v", cfg.Sync)
	}

	r = run(t, home, "sync", "remote", "set", "--allow-public", url)
	if r.code != 0 || !strings.Contains(r.stderr, "readable by anyone") {
		t.Errorf("set --allow-public = %d, stderr %q", r.code, r.stderr)
	}
	if cfg, _ := config.Load(home); cfg.Sync.RemoteURL != url {
		t.Errorf("allowed public remote not saved: %+v", cfg.Sync)
	}
}

func TestSyncRemoteSetPrivateAndUnknown(t *testing.T) {
	home := initHome(t)
	srv := withProbe(t, http.StatusNotFound)
	r := run(t, home, "sync", "remote", "set", srv.URL+"/me/skein-data.git")
	if r.code != 0 || strings.Contains(r.stderr, "public") {
		t.Errorf("set private = %d, stderr %q", r.code, r.stderr)
	}
	// The remote could not be listed (its certificate is not trusted by git).
	if !strings.Contains(r.stderr, "could not list") {
		t.Errorf("unlisted remote: stderr %q", r.stderr)
	}

	srv.Close()
	r = run(t, home, "sync", "remote", "set", srv.URL+"/me/skein-data.git")
	if r.code != 0 || !strings.Contains(r.stderr, "could not check whether") {
		t.Errorf("set unknown = %d, stderr %q", r.code, r.stderr)
	}
}

func TestSyncRemoteSetForeignRefs(t *testing.T) {
	home := initHome(t)
	mustRun(t, home, "new", "Ship sync")
	remote := bareRemote(t)
	cfg, _ := config.Load(home)
	git(t, store.RepoPath(home), "push", "--quiet", remote, store.DeviceRef(cfg.Device.ID)+":refs/heads/main")
	r := run(t, home, "sync", "remote", "set", remote)
	if r.code != 0 || !strings.Contains(r.stderr, "not skein's (such as refs/heads/main)") {
		t.Errorf("set with foreign refs = %d, stderr %q", r.code, r.stderr)
	}
}

// backgroundSilent runs `skein sync --background` and fails unless it
// printed nothing and exited 0.
func backgroundSilent(t *testing.T, home string) {
	t.Helper()
	if r := run(t, home, "sync", "--background"); r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Errorf("sync --background = %+v", r)
	}
}

func syncState(t *testing.T, home string) skeinsync.State {
	t.Helper()
	st, err := skeinsync.LoadState(home)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestSyncBackground(t *testing.T) {
	// Before init, and without a remote, it does nothing.
	backgroundSilent(t, filepath.Join(t.TempDir(), "skein"))
	home := initHome(t)
	backgroundSilent(t, home)
	if _, err := os.Stat(skeinsync.StatePath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("sync.state without a remote: %v", err)
	}

	// Offline: silent, exit 0, the error in sync.state.
	mustRun(t, home, "new", "Ship sync")
	cfg, _ := config.Load(home)
	cfg.Sync.RemoteURL = filepath.Join(t.TempDir(), "missing.git")
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	backgroundSilent(t, home)
	st := syncState(t, home)
	if st.LastAttemptAt.IsZero() || !st.LastSuccessAt.IsZero() || !strings.Contains(st.LastError, "missing.git") {
		t.Errorf("state after an offline sync = %+v", st)
	}
	// Back to back within min_interval_secs: nothing runs.
	backgroundSilent(t, home)
	if again := syncState(t, home); again != st {
		t.Errorf("the second background sync ran: %+v", again)
	}

	// While another sync holds the lock: silent, nothing runs.
	remote := bareRemote(t)
	cfg.Sync.RemoteURL = remote
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(skeinsync.StatePath(home)); err != nil {
		t.Fatal(err)
	}
	l := flock.New(filepath.Join(home, skeinsync.LockFile))
	if ok, err := l.TryLock(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	backgroundSilent(t, home)
	l.Close()
	if _, err := os.Stat(skeinsync.StatePath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a background sync ran while the lock was held: %v", err)
	}

	// Online: it pushes.
	backgroundSilent(t, home)
	if out := git(t, remote, "for-each-ref", "--format=%(refname)"); !strings.Contains(out, "refs/skein/dev/"+cfg.Device.ID) {
		t.Errorf("remote refs after a background sync = %q", out)
	}
	ok := syncState(t, home)
	if ok.LastSuccessAt.IsZero() || ok.LastError != "" {
		t.Errorf("state after a background sync = %+v", ok)
	}
	out := mustRun(t, home, "sync", "status")
	for _, want := range []string{"remote        " + remote, "ref mode      custom", "auto sync     on, at most every 30s", "last success  " + ok.LastSuccessAt.Local().Format(time.RFC3339), "last error    none"} {
		if !strings.Contains(out, want) {
			t.Errorf("status = %q, want %q", out, want)
		}
	}

	// Offline again, once min_interval_secs has passed: status shows the
	// last success and the offline error.
	ok.LastAttemptAt = ok.LastAttemptAt.Add(-time.Hour)
	b, _ := json.Marshal(ok)
	if err := os.WriteFile(skeinsync.StatePath(home), b, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Sync.RemoteURL = filepath.Join(t.TempDir(), "gone.git")
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	backgroundSilent(t, home)
	out = mustRun(t, home, "sync", "status")
	for _, want := range []string{"last success  " + ok.LastSuccessAt.Local().Format(time.RFC3339), "last error    push to " + cfg.Sync.RemoteURL} {
		if !strings.Contains(out, want) {
			t.Errorf("status = %q, want %q", out, want)
		}
	}

	// The init guard still applies without --background.
	if r := run(t, filepath.Join(t.TempDir(), "skein"), "sync", "status"); r.code == 0 || !strings.Contains(r.stderr, "skein init") {
		t.Errorf("status before init = %+v", r)
	}
	if r := run(t, home, "sync", "--background", "--push-only"); r.code == 0 {
		t.Error("--background --push-only succeeded")
	}
}

func TestSyncStatusWithoutRemote(t *testing.T) {
	home := initHome(t)
	out := mustRun(t, home, "sync", "status")
	for _, want := range []string{"No sync remote is set", "last attempt  never", "last success  never", "last error    none"} {
		if !strings.Contains(out, want) {
			t.Errorf("status = %q, want %q", out, want)
		}
	}
}

func TestStartBackgroundSync(t *testing.T) {
	home := initHome(t)
	var spawned []string
	defer func(orig func(string) error) { spawnSync = orig }(spawnSync)
	spawnSync = func(h string) error {
		spawned = append(spawned, h)
		return nil
	}
	log := hooks.NewLogger(home)
	off := false
	for _, c := range []struct {
		name  string
		sync  config.Sync
		state *skeinsync.State
		want  int
	}{
		{"no remote", config.Sync{}, nil, 0},
		{"auto_sync off", config.Sync{RemoteURL: "/x.git", AutoSync: &off}, nil, 0},
		{"synced just now", config.Sync{RemoteURL: "/x.git"}, &skeinsync.State{LastAttemptAt: time.Now()}, 0},
		{"due", config.Sync{RemoteURL: "/x.git"}, &skeinsync.State{LastAttemptAt: time.Now().Add(-time.Minute)}, 1},
	} {
		spawned = nil
		os.Remove(skeinsync.StatePath(home))
		if c.state != nil {
			b, _ := json.Marshal(c.state)
			if err := os.WriteFile(skeinsync.StatePath(home), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		startBackgroundSync(home, &config.Config{Sync: c.sync}, log)
		if len(spawned) != c.want || (c.want == 1 && spawned[0] != home) {
			t.Errorf("%s: spawned %v", c.name, spawned)
		}
	}
}
