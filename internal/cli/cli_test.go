package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/store"
)

type result struct {
	code           int
	stdout, stderr string
}

// run executes skein with SKEIN_HOME set to home, with extra commands added
// to the root.
func run(t *testing.T, home string, args ...string) result {
	t.Helper()
	return runWith(t, home, "v0.1.0", nil, args...)
}

func runWith(t *testing.T, home, version string, extra []*cobra.Command, args ...string) result {
	t.Helper()
	t.Setenv(config.EnvHome, home)
	var stdout, stderr bytes.Buffer
	root := newRootCmd(version, &stdout, &stderr)
	root.AddCommand(extra...)
	root.SetArgs(args)
	code := 0
	if err := root.Execute(); err != nil {
		stderr.WriteString(err.Error())
		code = 1
	}
	return result{code, stdout.String(), stderr.String()}
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
}

func git(t *testing.T, gitDir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"--git-dir", gitDir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=skein", "GIT_AUTHOR_EMAIL=skein@example.com",
		"GIT_COMMITTER_NAME=skein", "GIT_COMMITTER_EMAIL=skein@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestInit(t *testing.T) {
	requireGit(t)
	home := filepath.Join(t.TempDir(), "skein")

	r := run(t, home, "init")
	if r.code != 0 {
		t.Fatalf("init = %d, stderr %q", r.code, r.stderr)
	}
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.stdout, cfg.Device.ID) {
		t.Errorf("stdout %q does not name device %q", r.stdout, cfg.Device.ID)
	}
	repo := store.RepoPath(home)
	if got := git(t, repo, "rev-parse", "--is-bare-repository"); got != "true" {
		t.Fatalf("store.git is-bare-repository = %q", got)
	}

	commit := git(t, repo, "commit-tree", "-m", "batch", git(t, repo, "mktree"))
	git(t, repo, "update-ref", "refs/skein/dev/"+cfg.Device.ID, commit)

	r = run(t, home, "init")
	if r.code != 0 {
		t.Fatalf("second init = %d, stderr %q", r.code, r.stderr)
	}
	again, err := config.Load(home)
	if err != nil || again.Device.ID != cfg.Device.ID {
		t.Fatalf("device after re-init = %+v, %v; want %q", again, err, cfg.Device.ID)
	}
	if got := git(t, repo, "rev-parse", "refs/skein/dev/"+cfg.Device.ID); got != commit {
		t.Errorf("ref after re-init = %q, want %q", got, commit)
	}

	if r := run(t, home, "init", "--device", cfg.Device.ID); r.code != 0 {
		t.Errorf("init with the same --device = %d, stderr %q", r.code, r.stderr)
	}
	r = run(t, home, "init", "--device", "other-0000")
	if r.code == 0 || !strings.Contains(r.stderr, "already initialized") {
		t.Errorf("init with a different --device = %d, stderr %q", r.code, r.stderr)
	}
	if again, _ := config.Load(home); again.Device.ID != cfg.Device.ID {
		t.Errorf("device changed to %q", again.Device.ID)
	}
}

func TestInitDeviceFlag(t *testing.T) {
	requireGit(t)
	home := t.TempDir()
	if r := run(t, home, "init", "--device", "laptop-7f3a"); r.code != 0 {
		t.Fatalf("init = %d, stderr %q", r.code, r.stderr)
	}
	if cfg, err := config.Load(home); err != nil || cfg.Device.ID != "laptop-7f3a" {
		t.Fatalf("config = %+v, %v", cfg, err)
	}
}

func TestInitHomeFlag(t *testing.T) {
	requireGit(t)
	env := t.TempDir()
	flag := filepath.Join(t.TempDir(), "flag")
	if r := run(t, env, "--home", flag, "init"); r.code != 0 {
		t.Fatalf("init = %d, stderr %q", r.code, r.stderr)
	}
	if _, err := config.Load(flag); err != nil {
		t.Errorf("--home not used: %v", err)
	}
	if _, err := config.Load(env); err == nil {
		t.Errorf("%s used despite --home", config.EnvHome)
	}
}

func TestInitInvalidDevice(t *testing.T) {
	home := filepath.Join(t.TempDir(), "skein")
	for _, id := range []string{"Laptop", "-x", "a.b", "a_b"} {
		r := run(t, home, "init", "--device", id)
		if r.code == 0 || !strings.Contains(r.stderr, "invalid device id") {
			t.Errorf("init --device %q = %d, stderr %q", id, r.code, r.stderr)
		}
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("data directory created for an invalid device: %v", err)
	}
}

func TestInitGuard(t *testing.T) {
	ran, treeRan := false, false
	// Fresh commands per run: cobra keeps parsed flags such as --help on them.
	extra := func() []*cobra.Command {
		status := &cobra.Command{Use: "status", RunE: func(*cobra.Command, []string) error { ran = true; return nil }}
		// The real hook and mcp commands are tested in hooks_test.go and
		// mcp_test.go; tree stands in for any exempt command tree.
		tree := &cobra.Command{Use: "tree", Annotations: skipInit()}
		tree.AddCommand(&cobra.Command{Use: "serve", RunE: func(*cobra.Command, []string) error { treeRan = true; return nil }})
		return []*cobra.Command{status, tree}
	}

	home := filepath.Join(t.TempDir(), "skein")
	r := runWith(t, home, "v0.1.0", extra(), "status")
	if r.code == 0 || ran {
		t.Fatalf("status ran before init")
	}
	if !strings.Contains(r.stderr, "skein init") || !strings.Contains(r.stderr, home) {
		t.Errorf("stderr %q does not point to skein init", r.stderr)
	}

	for _, args := range [][]string{{"version"}, {"--version"}, {"help"}, {"help", "status"}, {"--help"}, {"status", "--help"}, {"completion", "bash"}, {}} {
		if r := runWith(t, home, "v0.1.0", extra(), args...); r.code != 0 {
			t.Errorf("%v before init = %d, stderr %q", args, r.code, r.stderr)
		}
	}
	if r := runWith(t, home, "v0.1.0", extra(), "tree", "serve"); r.code != 0 || !treeRan {
		t.Errorf("exempt subcommand before init = %d (ran %v), stderr %q", r.code, treeRan, r.stderr)
	}
	if r := runWith(t, home, "v0.1.0", nil, "mcp", "--help"); r.code != 0 {
		t.Errorf("mcp --help before init = %+v", r)
	}
	if r := runWith(t, home, "v0.1.0", nil, "hook", "claude", "SessionStart"); r.code != 0 || r.stdout != "" {
		t.Errorf("hook before init = %+v", r)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("exempt commands created the data directory: %v", err)
	}

	if err := config.Save(home, &config.Config{Device: config.Device{ID: "laptop-7f3a"}}); err != nil {
		t.Fatal(err)
	}
	if r := runWith(t, home, "v0.1.0", extra(), "status"); r.code != 0 || !ran {
		t.Errorf("status after init = %d, stderr %q", r.code, r.stderr)
	}
}

func TestVersion(t *testing.T) {
	for _, args := range [][]string{{"version"}, {"--version"}} {
		r := run(t, t.TempDir(), args...)
		if r.code != 0 || r.stdout != "skein v0.1.0\n" {
			t.Errorf("%v = %d %q %q", args, r.code, r.stdout, r.stderr)
		}
	}
}

func TestExecuteUnknownCommand(t *testing.T) {
	t.Setenv(config.EnvHome, t.TempDir())
	var stdout, stderr bytes.Buffer
	if code := Execute([]string{"nope"}, &stdout, &stderr, "dev"); code != 1 {
		t.Errorf("Execute(nope) = %d", code)
	}
	if !strings.HasPrefix(stderr.String(), "skein: unknown command") {
		t.Errorf("stderr = %q", stderr.String())
	}
}
