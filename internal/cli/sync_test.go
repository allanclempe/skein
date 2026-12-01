package cli

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/store"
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
