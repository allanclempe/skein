package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/githook"
	"github.com/allanclempe/skein/internal/hooks"
)

// commitIn makes an empty commit with message msg in dir, with the
// identity set in the repository's own config, and returns its id.
func commitIn(t *testing.T, dir, msg string) string {
	t.Helper()
	gitIn := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitIn("config", "user.name", "Test")
	gitIn("config", "user.email", "test@example.com")
	gitIn("commit", "-q", "--allow-empty", "-m", msg)
	return gitIn("rev-parse", "HEAD")
}

type jsonScan struct {
	Repo    string `json:"repo"`
	Commits int    `json:"commits"`
	Linked  []struct {
		Task, SHA string
	} `json:"linked"`
	AlreadyLinked int `json:"already_linked"`
	Unlinked      int `json:"unlinked"`
	Skipped       []struct {
		SHA, Value, Reason string
	} `json:"skipped"`
}

func TestCommitsScan(t *testing.T) {
	home := initHome(t)
	dir, _ := workRepo(t, "git@github.com:Acme/App.git")
	a := decodeJSON[jsonTask](t, mustRun(t, home, "new", "Export invoices", "--json"))
	b := decodeJSON[jsonTask](t, mustRun(t, home, "new", "Timezone fix", "--json"))

	single := commitIn(t, dir, "export\n\nSkein-Task: "+a.ID)
	multi := commitIn(t, dir, "both\n\nSkein-Task: "+a.ShortID+"\nSkein-Task: "+b.ID)
	commitIn(t, dir, "typo\n\nSkein-Task: nope")

	// Run from elsewhere, naming the repository with --repo.
	t.Chdir(t.TempDir())
	out := mustRun(t, home, "commits", "scan", "--all", "--repo", dir)
	for _, want := range []string{
		"github.com/acme/app: 3 commits with a Skein-Task trailer, 3 linked",
		"+ " + single[:12], "+ " + multi[:12], "? ", "nope", "(no such task)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scan output lacks %q:\n%s", want, out)
		}
	}
	show := mustRun(t, home, "show", a.ShortID)
	if !strings.Contains(show, single[:12]) || !strings.Contains(show, multi[:12]) {
		t.Errorf("show a after scan:\n%s", show)
	}
	events := eventCount(t, home)

	// Scanning again writes nothing.
	r := decodeJSON[jsonScan](t, mustRun(t, home, "commits", "scan", "--all", "--repo", dir, "--json"))
	if len(r.Linked) != 0 || r.AlreadyLinked != 3 || r.Commits != 3 || len(r.Skipped) != 1 || eventCount(t, home) != events {
		t.Errorf("rescan = %+v", r)
	}

	// An unlinked commit stays unlinked.
	t.Chdir(dir)
	mustRun(t, home, "unlink", a.ShortID, "--commit", single)
	r = decodeJSON[jsonScan](t, mustRun(t, home, "commits", "scan", "--json"))
	if len(r.Linked) != 0 || r.Unlinked != 1 || r.AlreadyLinked != 2 {
		t.Errorf("scan after unlink = %+v", r)
	}
	if show := mustRun(t, home, "show", a.ShortID); strings.Contains(show, single[:12]) || !strings.Contains(show, multi[:12]) {
		t.Errorf("show a after unlink and rescan:\n%s", show)
	}
	if out := mustRun(t, home, "commits", "scan"); !strings.Contains(out, "Unchanged: 2 already linked, 1 unlinked before, left unlinked") {
		t.Errorf("scan output after unlink:\n%s", out)
	}

	// Outside a repository it fails.
	t.Chdir(t.TempDir())
	if r := run(t, home, "commits", "scan"); r.code == 0 {
		t.Errorf("scan outside a repository succeeded: %q", r.stdout)
	}
}

func TestCommitsScanNeedsInit(t *testing.T) {
	home := filepath.Join(t.TempDir(), "skein")
	if r := run(t, home, "commits", "scan"); r.code == 0 || !strings.Contains(r.stderr, "skein init") {
		t.Errorf("scan before init = %+v", r)
	}
}

func TestHookGitPostCommit(t *testing.T) {
	home := initHome(t)
	dir, _ := workRepo(t, "")
	a := decodeJSON[jsonTask](t, mustRun(t, home, "new", "Export invoices", "--json"))
	logPath := filepath.Join(home, hooks.LogFile)

	// No trailer: a silent no-op.
	commitIn(t, dir, "plain")
	events := eventCount(t, home)
	r := runStdin(t, home, "", "hook", "git", "post-commit")
	if r.code != 0 || r.stdout != "" || r.stderr != "" || eventCount(t, home) != events {
		t.Errorf("post-commit without trailer = %+v", r)
	}
	if b, _ := os.ReadFile(logPath); len(b) != 0 {
		t.Errorf("hook.log = %q", b)
	}

	// A trailer links HEAD, once.
	head := commitIn(t, dir, "export\n\nSkein-Task: "+a.ID)
	for range 2 {
		if r := runStdin(t, home, "", "hook", "git", "post-commit"); r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Errorf("post-commit = %+v", r)
		}
	}
	if got := eventCount(t, home); got != events+1 {
		t.Errorf("events after post-commit twice = %d, want %d", got, events+1)
	}
	if show := mustRun(t, home, "show", a.ShortID); !strings.Contains(show, head[:12]+"  local:") {
		t.Errorf("show after post-commit:\n%s", show)
	}

	// Unknown values and hooks are logged, never reported.
	commitIn(t, dir, "typo\n\nSkein-Task: nope")
	for _, args := range [][]string{{"hook", "git", "post-commit"}, {"hook", "git", "pre-push", "--x"}, {"hook", "git"}} {
		if r := runStdin(t, home, "", args...); r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Errorf("%v = %+v", args, r)
		}
	}
	b, _ := os.ReadFile(logPath)
	for _, want := range []string{`Skein-Task "nope" skipped: no such task`, "[pre-push]: not a git hook skein handles"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("hook.log lacks %q:\n%s", want, b)
		}
	}

	// Outside a repository it logs and exits 0.
	t.Chdir(t.TempDir())
	if r := runStdin(t, home, "", "hook", "git", "post-commit"); r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Errorf("post-commit outside a repository = %+v", r)
	}

	// The harness hooks still route past the git subcommand.
	if r := runStdin(t, home, "{}", "hook", "claude", "Notification"); r.code != 0 || r.stdout != "" {
		t.Errorf("hook claude = %+v", r)
	}
}

func TestHookGitBeforeInit(t *testing.T) {
	home := filepath.Join(t.TempDir(), "skein")
	workRepo(t, "")
	if r := runStdin(t, home, "", "hook", "git", "post-commit"); r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Errorf("post-commit before init = %+v", r)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("hook created %s", home)
	}
}

// noSession clears the environment the commit-msg hook resolves a session
// or task from, which the test itself may run under.
func noSession(t *testing.T) {
	t.Helper()
	for _, k := range []string{githook.EnvNoTrailer, githook.EnvTask, githook.EnvSession, githook.EnvHarness, githook.EnvClaudeSession, githook.EnvCodexThread} {
		t.Setenv(k, "")
	}
}

func TestHookGitCommitMsg(t *testing.T) {
	home := initHome(t)
	dir, _ := workRepo(t, "")
	noSession(t)
	a := decodeJSON[jsonTask](t, mustRun(t, home, "new", "Export invoices", "--json"))
	msg := filepath.Join(dir, ".git", "COMMIT_EDITMSG")
	write := func(s string) {
		if err := os.WriteFile(msg, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		b, _ := os.ReadFile(msg)
		return string(b)
	}

	// Nothing resolves on main: the message is left alone, silently.
	write("plain\n")
	events := eventCount(t, home)
	if r := runStdin(t, home, "", "hook", "git", "commit-msg", ".git/COMMIT_EDITMSG"); r.code != 0 || r.stdout != "" || r.stderr != "" || read() != "plain\n" {
		t.Errorf("commit-msg unresolved = %+v, %q", r, read())
	}

	// SKEIN_TASK names the task; the relative path is the repository's.
	t.Setenv(githook.EnvTask, a.ShortID)
	if r := runStdin(t, home, "", "hook", "git", "commit-msg", ".git/COMMIT_EDITMSG"); r.code != 0 || r.stdout != "" || read() != "plain\n\nSkein-Task: "+a.ID+"\n" {
		t.Errorf("commit-msg SKEIN_TASK = %+v, %q", r, read())
	}
	if eventCount(t, home) != events {
		t.Error("commit-msg wrote events")
	}

	// A value naming no task and a missing file are logged.
	t.Setenv(githook.EnvTask, "nope")
	write("x\n")
	runStdin(t, home, "", "hook", "git", "commit-msg", ".git/COMMIT_EDITMSG")
	runStdin(t, home, "", "hook", "git", "commit-msg", "missing")
	runStdin(t, home, "", "hook", "git", "commit-msg")
	b, _ := os.ReadFile(filepath.Join(home, hooks.LogFile))
	for _, want := range []string{"SKEIN_TASK=nope: no such task", "missing", "[commit-msg]: not a git hook skein handles"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("hook.log lacks %q:\n%s", want, b)
		}
	}
}

func TestHooksInstallGit(t *testing.T) {
	home := initHome(t)
	claudeConfig(t)
	dir, _ := workRepo(t, "")
	hd := filepath.Join(dir, ".git", "hooks")

	// Bare install sets up the harnesses found, never git.
	if r := run(t, home, "hooks", "install", "--binary", "skein"); r.code != 0 {
		t.Fatalf("install = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(hd, "commit-msg")); !os.IsNotExist(err) {
		t.Fatalf("bare install added a git hook: %v", err)
	}

	r := run(t, home, "hooks", "install", "git", "--binary", "/opt/my tools/skein")
	if r.code != 0 || !strings.Contains(r.stdout, "Installed skein's git hooks in "+hd+" (repo scope)") ||
		!strings.Contains(r.stdout, "added  '/opt/my tools/skein' hook git commit-msg") {
		t.Fatalf("install git = %+v", r)
	}
	if r := run(t, home, "hooks", "install", "--harness", "git", "--binary", "/opt/my tools/skein"); r.code != 0 || !strings.Contains(r.stdout, "already installed") {
		t.Errorf("install --harness git = %+v", r)
	}
	if r := run(t, home, "hooks", "status", "git"); r.code != 0 || !strings.Contains(r.stdout, "installed  '/opt/my tools/skein' hook git post-commit") {
		t.Errorf("status git = %+v", r)
	}
	for _, args := range [][]string{
		{"hooks", "install", "git", "--harness", "claude"},
		{"hooks", "install", "git", "--scope", "user"},
		{"hooks", "install", "nope"},
	} {
		if r := run(t, home, args...); r.code == 0 {
			t.Errorf("%v succeeded: %+v", args, r)
		}
	}
	if r := run(t, home, "hooks", "uninstall", "--harness", "git"); r.code != 0 || !strings.Contains(r.stdout, "Removed skein's git hooks") {
		t.Errorf("uninstall git = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(hd, "commit-msg")); !os.IsNotExist(err) {
		t.Errorf("commit-msg left: %v", err)
	}

	// Outside a repository it fails.
	t.Chdir(t.TempDir())
	if r := run(t, home, "hooks", "install", "git", "--binary", "skein"); r.code == 0 {
		t.Errorf("install git outside a repository = %+v", r)
	}
}

// TestGitHooksEndToEnd builds skein, installs its git hooks in a repository
// and commits through git.
func TestGitHooksEndToEnd(t *testing.T) {
	if testing.Short() || runtime.GOOS == "windows" {
		t.Skip("builds skein and runs POSIX sh hooks")
	}
	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/skein")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	home := initHome(t)
	dir, _ := workRepo(t, "")
	noSession(t)
	t.Setenv(config.EnvHome, home)
	gitIn := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := gitIn(args...)
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return out
	}
	must("config", "user.name", "Test")
	must("config", "user.email", "test@example.com")
	mustRun(t, home, "hooks", "install", "git", "--binary", bin)

	// A session on a ticket-key branch creates the task, which the branch
	// then resolves to.
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Tickets.Prefixes = map[string]string{"BLA": "linear"}
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	must("checkout", "-q", "-b", "feat/bla-7-export")
	res := decodeJSON[resolved](t, mustRun(t, home, "resolve", "--harness", "claude", "--session", "s1"))
	if res.Task == nil || !res.Recorded.TaskCreated {
		t.Fatalf("resolve = %+v", res)
	}
	a := res.Task
	tasks := strings.Count(mustRun(t, home, "list", "--json"), `"id"`)

	must("commit", "-q", "--allow-empty", "-m", "Export CSV")
	head := must("rev-parse", "HEAD")
	if msg := must("log", "-1", "--format=%B"); msg != "Export CSV\n\nSkein-Task: "+a.ID {
		t.Fatalf("message = %q", msg)
	}
	if show := mustRun(t, home, "show", a.ShortID); !strings.Contains(show, head[:12]) {
		t.Errorf("show after commit:\n%s", show)
	}

	// --amend keeps the one trailer; an empty message still aborts.
	must("commit", "-q", "--amend", "--allow-empty", "--no-edit")
	if msg := must("log", "-1", "--format=%B"); strings.Count(msg, "Skein-Task") != 1 {
		t.Errorf("amended message = %q", msg)
	}
	if out, err := gitIn("commit", "--allow-empty", "-m", ""); err == nil {
		t.Errorf("empty commit succeeded: %s", out)
	}

	// A branch no task is on, a ticket key no task has (never created
	// from a commit), and the opt-outs add nothing.
	must("checkout", "-q", "-b", "chore/other")
	must("commit", "-q", "--allow-empty", "-m", "Other")
	must("checkout", "-q", "-b", "feat/bla-8-other", "feat/bla-7-export")
	must("commit", "-q", "--allow-empty", "-m", "Ticket")
	if n := strings.Count(mustRun(t, home, "list", "--json"), `"id"`); n != tasks {
		t.Errorf("%d tasks after a commit on a new ticket branch, want %d", n, tasks)
	}
	must("checkout", "-q", "feat/bla-7-export")
	must("config", "skein.trailers", "false")
	must("commit", "-q", "--allow-empty", "-m", "Opted out")
	must("config", "--unset", "skein.trailers")
	t.Setenv(githook.EnvNoTrailer, "1")
	must("commit", "-q", "--allow-empty", "-m", "No trailer")
	t.Setenv(githook.EnvNoTrailer, "")
	if log := must("log", "--all", "--format=%s %(trailers:key=Skein-Task,valueonly)"); strings.Count(log, a.ID) != 1 {
		t.Errorf("log:\n%s", log)
	}

	// A merge keeps git's message.
	must("merge", "-q", "--no-ff", "--no-edit", "chore/other")
	if msg := must("log", "-1", "--format=%B"); strings.Contains(msg, "Skein-Task") {
		t.Errorf("merge message = %q", msg)
	}

	// Without a data directory the commit goes through.
	t.Setenv(config.EnvHome, filepath.Join(t.TempDir(), "none"))
	if out, err := gitIn("commit", "-q", "--allow-empty", "-m", "No store"); err != nil {
		t.Errorf("commit without a data directory: %v: %s", err, out)
	}
}

func TestHooksInstallGitGlobal(t *testing.T) {
	home := initHome(t)
	dir, _ := workRepo(t, "")
	gd := filepath.Join(os.Getenv("HOME"), ".skein", "git-hooks")
	globalConfig := os.Getenv("GIT_CONFIG_GLOBAL")
	hooksPath := func() string {
		out, _ := exec.Command("git", "config", "--global", "--get", "core.hooksPath").Output()
		return strings.TrimSpace(string(out))
	}

	r := run(t, home, "hooks", "install", "git", "--global", "--binary", "skein")
	if r.code != 0 || !strings.Contains(r.stdout, "Installed skein's git hooks in "+gd+" (global scope)") ||
		!strings.Contains(r.stdout, "core.hooksPath  added") {
		t.Fatalf("install --global = %+v", r)
	}
	if hooksPath() != gd {
		t.Errorf("core.hooksPath = %q", hooksPath())
	}
	// Status reports the repository's hooks and the global ones.
	r = run(t, home, "hooks", "status", "git")
	if r.code != 0 || !strings.Contains(r.stdout, "repo     "+filepath.Join(dir, ".git", "hooks")) ||
		!strings.Contains(r.stdout, "global     "+gd) || !strings.Contains(r.stdout, "installed  skein hook git commit-msg") {
		t.Errorf("status git = %+v", r)
	}
	// Outside a repository only the global hooks are reported.
	t.Chdir(t.TempDir())
	if r := run(t, home, "hooks", "status", "git", "--json"); r.code != 0 || strings.Count(r.stdout, `"scope"`) != 1 || !strings.Contains(r.stdout, `"scope": "global"`) {
		t.Errorf("status git outside a repository = %+v", r)
	}
	if r := run(t, home, "hooks", "install", "claude", "--global"); r.code == 0 || !strings.Contains(r.stderr, "--global applies only to git hooks") {
		t.Errorf("install claude --global = %+v", r)
	}

	r = run(t, home, "hooks", "uninstall", "git", "--global")
	if r.code != 0 || !strings.Contains(r.stdout, "Removed skein's git hooks from "+gd) {
		t.Errorf("uninstall --global = %+v", r)
	}
	if _, err := os.Stat(gd); !os.IsNotExist(err) || hooksPath() != "" {
		t.Errorf("after uninstall: %v, core.hooksPath %q", err, hooksPath())
	}

	// Another global core.hooksPath: refused with the snippet, nothing changed.
	if out, err := exec.Command("git", "config", "--global", "core.hooksPath", "~/hooks").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	before, _ := os.ReadFile(globalConfig)
	r = run(t, home, "hooks", "install", "git", "--global", "--binary", "skein")
	if r.code == 0 || !strings.Contains(r.stderr, "global core.hooksPath") || !strings.Contains(r.stderr, `skein hook git commit-msg "$1" || true`) {
		t.Errorf("install over another core.hooksPath = %+v", r)
	}
	if after, _ := os.ReadFile(globalConfig); string(after) != string(before) {
		t.Errorf("global config changed to %s", after)
	}
	if _, err := os.Stat(gd); !os.IsNotExist(err) {
		t.Errorf("install wrote %s", gd)
	}
}

// TestGitHooksGlobalEndToEnd builds skein, installs its global git hooks
// and commits in two repositories through git, one of them with its own
// commit-msg hook and one with skein's per-repository hooks too.
func TestGitHooksGlobalEndToEnd(t *testing.T) {
	if testing.Short() || runtime.GOOS == "windows" {
		t.Skip("builds skein and runs POSIX sh hooks")
	}
	bin := filepath.Join(t.TempDir(), "skein")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/skein")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	home := initHome(t)
	first, _ := workRepo(t, "")
	second := filepath.Join(t.TempDir(), "other")
	noSession(t)
	t.Setenv(config.EnvHome, home)
	gitIn := func(dir string, args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	must := func(dir string, args ...string) string {
		t.Helper()
		out, err := gitIn(dir, args...)
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return out
	}
	must(first, "config", "--global", "user.name", "Test")
	must(first, "config", "--global", "user.email", "test@example.com")
	must(first, "init", "-q", "-b", "main", second)
	mustRun(t, home, "hooks", "install", "git", "--global", "--binary", bin)

	a := decodeJSON[jsonTask](t, mustRun(t, home, "new", "Export invoices", "--json"))
	t.Setenv(githook.EnvTask, a.ID)

	// The first repository's own commit-msg runs and rejects "bad".
	ran := filepath.Join(t.TempDir(), "ran")
	hook := "#!/bin/sh\necho ran >> '" + ran + "'\ngrep -q bad \"$1\" && { echo rejected >&2; exit 3; }; exit 0\n"
	if err := os.WriteFile(filepath.Join(first, ".git", "hooks", "commit-msg"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	trailers := func(dir string) string {
		return must(dir, "log", "-1", "--format=%(trailers:key=Skein-Task,valueonly)")
	}
	for _, dir := range []string{first, second} {
		must(dir, "commit", "-q", "--allow-empty", "-m", "Export CSV")
		if got := trailers(dir); got != a.ID {
			t.Errorf("%s: trailers = %q", dir, got)
		}
		if show := mustRun(t, home, "show", a.ShortID); !strings.Contains(show, must(dir, "rev-parse", "HEAD")[:12]) {
			t.Errorf("%s: show after commit:\n%s", dir, show)
		}
	}
	if b, _ := os.ReadFile(ran); strings.Count(string(b), "ran") != 1 {
		t.Errorf("the repository's commit-msg ran %q", b)
	}
	head := must(first, "rev-parse", "HEAD")
	if out, err := gitIn(first, "commit", "-q", "--allow-empty", "-m", "bad"); err == nil || !strings.Contains(out, "rejected") || must(first, "rev-parse", "HEAD") != head {
		t.Errorf("commit rejected by the repository's hook = %v: %s", err, out)
	}

	// The opt-out leaves the message alone and still runs the local hook.
	_ = os.Remove(ran)
	must(first, "config", "--local", "skein.trailers", "false")
	must(first, "commit", "-q", "--allow-empty", "-m", "Opted out")
	if got := trailers(first); got != "" {
		t.Errorf("opted out: trailers = %q", got)
	}
	if b, _ := os.ReadFile(ran); strings.Count(string(b), "ran") != 1 {
		t.Errorf("opted out: the repository's commit-msg ran %q", b)
	}
	must(first, "config", "--local", "--unset", "skein.trailers")

	// skein's per-repository hooks too: one trailer, one link, the
	// repository's own hook run once.
	_ = os.Remove(ran)
	t.Chdir(first)
	mustRun(t, home, "hooks", "install", "git", "--binary", bin)
	events := eventCount(t, home)
	must(first, "commit", "-q", "--allow-empty", "-m", "Both")
	if msg := must(first, "log", "-1", "--format=%B"); strings.Count(msg, "Skein-Task") != 1 {
		t.Errorf("both: message = %q", msg)
	}
	if n := eventCount(t, home); n != events+1 {
		t.Errorf("both: %d events written, want 1", n-events)
	}
	if b, _ := os.ReadFile(ran); strings.Count(string(b), "ran") != 1 {
		t.Errorf("both: the repository's commit-msg ran %q", b)
	}
	// post-commit linking is idempotent all the same.
	events = eventCount(t, home)
	if r := runStdin(t, home, "", "hook", "git", "post-commit"); r.code != 0 || eventCount(t, home) != events {
		t.Errorf("post-commit again = %+v, %d events written", r, eventCount(t, home)-events)
	}

	mustRun(t, home, "hooks", "uninstall", "git", "--global")
	if out, err := gitIn(first, "config", "--global", "--get", "core.hooksPath"); err == nil {
		t.Errorf("core.hooksPath left: %s", out)
	}
	if got := must(first, "config", "--global", "--get", "user.name"); got != "Test" {
		t.Errorf("user.name = %q", got)
	}
}
