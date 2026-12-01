package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
