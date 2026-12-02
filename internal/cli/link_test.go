package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// workRepo makes a git repository with one commit on main and origin
// remote, with git isolated from the machine's configuration, and moves
// the test into it.
func workRepo(t *testing.T, origin string) (dir, head string) {
	t.Helper()
	requireGit(t)
	empty := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", t.TempDir())
	dir = filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitIn("init", "-q", "-b", "main")
	gitIn("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "one")
	if origin != "" {
		gitIn("remote", "add", "origin", origin)
	}
	t.Chdir(dir)
	return dir, gitIn("rev-parse", "HEAD")
}

type jsonRefs struct {
	Tickets []struct {
		Provider, Key, URL string
	} `json:"tickets"`
	PullRequests []struct {
		Provider, Repo string
		Number         int
	} `json:"pull_requests"`
	Commits []struct{ Repo, SHA string } `json:"commits"`
}

type jsonLink struct {
	ID        string   `json:"id"`
	Changed   jsonRefs `json:"changed"`
	Unchanged jsonRefs `json:"unchanged"`
}

func TestLinkAndUnlink(t *testing.T) {
	home := initHome(t)
	_, head := workRepo(t, "git@github.com:Acme/App.git")
	a := decodeJSON[jsonTask](t, mustRun(t, home, "new", "Export invoices", "--json"))
	b := decodeJSON[jsonTask](t, mustRun(t, home, "new", "Timezone fix", "--ticket", "BLA-733", "--json"))

	out := mustRun(t, home, "link", a.ShortID,
		"--ticket", "https://linear.app/acme/issue/bla-733/export",
		"--ticket", "OPS-1",
		"--pr", "#88", "--pr", "https://gitlab.com/g/sub/r/-/merge_requests/4",
		"--commit", "HEAD", "--commit", "acme/other@"+strings.Repeat("ab", 20))
	for _, want := range []string{
		"Linked to " + a.ShortID + "  Export invoices",
		"+ ticket  linear:BLA-733", "+ ticket  OPS-1",
		"+ pr      github.com/acme/app#88", "+ pr      gitlab.com/g/sub/r#4",
		"+ commit  " + head[:12] + " github.com/acme/app", "+ commit  abababababab github.com/acme/other",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("link output lacks %q:\n%s", want, out)
		}
	}

	out = mustRun(t, home, "show", a.ShortID)
	for _, want := range []string{
		"linear:BLA-733", "https://linear.app/acme/issue/bla-733/export", "  OPS-1",
		"github.com/acme/app#88  github", "gitlab.com/g/sub/r#4    gitlab",
		head[:12] + "  github.com/acme/app",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("show lacks %q:\n%s", want, out)
		}
	}

	// Relinking is a no-op.
	r := decodeJSON[jsonLink](t, mustRun(t, home, "link", a.ShortID, "--pr", "acme/app#88", "--commit", head[:7], "--json"))
	if r.ID != a.ID || len(r.Changed.PullRequests) != 0 || len(r.Unchanged.PullRequests) != 1 || len(r.Unchanged.Commits) != 1 {
		t.Errorf("relink --json = %+v", r)
	}
	if out := mustRun(t, home, "link", a.ShortID, "--pr", "#88"); !strings.HasPrefix(out, "Unchanged ") || !strings.Contains(out, "(already linked)") {
		t.Errorf("relink = %q", out)
	}

	// --url alone links what it points at; --repo overrides the repository.
	r = decodeJSON[jsonLink](t, mustRun(t, home, "link", b.ShortID, "--url", "https://github.com/acme/app/pull/88", "--json"))
	if len(r.Changed.PullRequests) != 1 || r.Changed.PullRequests[0].Number != 88 {
		t.Errorf("link --url = %+v", r)
	}
	r = decodeJSON[jsonLink](t, mustRun(t, home, "link", b.ShortID, "--ticket", "jira:ops-9", "--url", "https://jira.acme.io/browse/OPS-9", "--json"))
	if len(r.Changed.Tickets) != 1 || r.Changed.Tickets[0].Key != "OPS-9" || r.Changed.Tickets[0].URL != "https://jira.acme.io/browse/OPS-9" {
		t.Errorf("link --ticket --url = %+v", r)
	}
	r = decodeJSON[jsonLink](t, mustRun(t, home, "link", b.ShortID, "--repo", "acme/portal", "--pr", "#7", "--commit", strings.Repeat("CD", 20), "--json"))
	if len(r.Changed.PullRequests) != 1 || r.Changed.PullRequests[0].Repo != "github.com/acme/portal" ||
		len(r.Changed.Commits) != 1 || r.Changed.Commits[0].Repo != "github.com/acme/portal" || r.Changed.Commits[0].SHA != strings.Repeat("cd", 20) {
		t.Errorf("link --repo = %+v", r)
	}

	// Unlink removes a's links only.
	out = mustRun(t, home, "unlink", a.ShortID, "--ticket", "BLA-733", "--pr", "https://github.com/acme/app/pull/88", "--commit", "HEAD", "--ticket", "jira:NOPE-1")
	for _, want := range []string{"Unlinked from " + a.ShortID, "- ticket  linear:BLA-733", "- pr      github.com/acme/app#88", "- commit  " + head[:12], "= ticket  jira:NOPE-1  (not linked)"} {
		if !strings.Contains(out, want) {
			t.Errorf("unlink output lacks %q:\n%s", want, out)
		}
	}
	out = mustRun(t, home, "show", a.ShortID)
	if strings.Contains(out, "BLA-733") || strings.Contains(out, "#88") || strings.Contains(out, head[:12]) || !strings.Contains(out, "OPS-1") {
		t.Errorf("show after unlink:\n%s", out)
	}
	out = mustRun(t, home, "show", b.ShortID)
	if !strings.Contains(out, "  BLA-733") || !strings.Contains(out, "github.com/acme/app#88") {
		t.Errorf("other task after unlink:\n%s", out)
	}
	if list := decodeJSON[[]jsonTask](t, mustRun(t, home, "list", "--ticket", "BLA-733", "--json")); len(list) != 1 || list[0].ID != b.ID {
		t.Errorf("list --ticket after unlink = %+v", list)
	}

	for _, args := range [][]string{
		{"link", a.ShortID},
		{"link", a.ShortID, "--ticket", "A-1", "--ticket", "B-2", "--url", "https://linear.app/x/issue/A-1"},
		{"link", a.ShortID, "--pr", "nope"},
		{"link", a.ShortID, "--commit", "no-such-branch"},
		{"link", a.ShortID, "--ticket", "https://example.com/issue/1"},
		{"link", "zzzz", "--ticket", "A-1"},
		{"unlink", a.ShortID},
		{"new", "x", "--pr", "#0"},
	} {
		if r := run(t, home, args...); r.code == 0 {
			t.Errorf("%v succeeded: %q", args, r.stdout)
		}
	}
}

func TestLinkOutsideARepository(t *testing.T) {
	home := initHome(t)
	t.Chdir(t.TempDir())
	a := decodeJSON[jsonTask](t, mustRun(t, home, "new", "Export", "--json"))
	if r := run(t, home, "link", a.ShortID, "--pr", "#3"); r.code == 0 || !strings.Contains(r.stderr, "--repo") {
		t.Errorf("link #3 outside a repo = %d, %q", r.code, r.stderr)
	}
	if r := run(t, home, "link", a.ShortID, "--commit", "HEAD"); r.code == 0 {
		t.Error("link HEAD outside a repo succeeded")
	}
	mustRun(t, home, "link", a.ShortID, "--pr", "acme/app#3", "--commit", "github.com/acme/app@"+strings.Repeat("ab", 20))
}

func TestLinkInARepositoryWithoutRemote(t *testing.T) {
	home := initHome(t)
	_, head := workRepo(t, "")
	id := decodeJSON[jsonTask](t, mustRun(t, home, "new", "Spike", "--commit", "HEAD", "--json")).ShortID
	if out := mustRun(t, home, "show", id); !strings.Contains(out, head[:12]+"  local:"+head[:12]+"/app") {
		t.Errorf("show of a commit in a repo without remote:\n%s", out)
	}
	if r := run(t, home, "link", id, "--pr", "#1"); r.code == 0 || !strings.Contains(r.stderr, "no remote") {
		t.Errorf("link #1 without a remote = %d, %q", r.code, r.stderr)
	}
}
