package task

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseTicket(t *testing.T) {
	for in, want := range map[string]TicketRef{
		"linear:BLA-733":   {Provider: "linear", Key: "BLA-733"},
		"Linear:bla-733":   {Provider: "linear", Key: "BLA-733"},
		"BLA-733":          {Key: "BLA-733"},
		" bla-733 ":        {Key: "BLA-733"},
		"github:acme#12":   {Provider: "github", Key: "acme#12"},
		"jira:OPS_2-9":     {Provider: "jira", Key: "OPS_2-9"},
		"custom-key":       {Key: "custom-key"},
		"x:with:colon-key": {Provider: "x", Key: "with:colon-key"},
		"https://linear.app/acme/issue/BLA-733/export-invoices": {Provider: "linear", Key: "BLA-733",
			URL: "https://linear.app/acme/issue/BLA-733/export-invoices"},
		"https://acme.atlassian.net/browse/ops-12": {Provider: "jira", Key: "OPS-12",
			URL: "https://acme.atlassian.net/browse/ops-12"},
		"https://jira.acme.io/jira/software/projects/OPS/boards/1?selectedIssue=OPS-3": {Provider: "jira", Key: "OPS-3",
			URL: "https://jira.acme.io/jira/software/projects/OPS/boards/1?selectedIssue=OPS-3"},
	} {
		if got, err := ParseTicket(in); err != nil || got != want {
			t.Errorf("ParseTicket(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{"", " ", "linear:", ":BLA-1", "1x:BLA-1", "BLA 733", "https://example.com/x/y", "https://linear.app/acme/team/BLA"} {
		if got, err := ParseTicket(in); err == nil {
			t.Errorf("ParseTicket(%q) = %+v, want error", in, got)
		}
	}
}

func TestParseRepo(t *testing.T) {
	for in, want := range map[string]string{
		"github.com/acme/app":                   "github.com/acme/app",
		"Acme/App":                              "github.com/acme/app",
		"gitlab.com/group/sub/app":              "gitlab.com/group/sub/app",
		"git@github.com:acme/app.git":           "github.com/acme/app",
		"https://gitlab.com/group/sub/app.git":  "gitlab.com/group/sub/app",
		"local:0123456789ab/My-App":             "local:0123456789ab/My-App",
		"ssh://git@example.org:22/acme/app.git": "example.org/acme/app",
	} {
		if got, err := ParseRepo(in); err != nil || got != want {
			t.Errorf("ParseRepo(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "app", "local:xyz/app", "/srv/git/app", "a//b"} {
		if got, err := ParseRepo(in); err == nil {
			t.Errorf("ParseRepo(%q) = %q, want error", in, got)
		}
	}
}

func TestParsePR(t *testing.T) {
	here := Here{Repo: "github.com/acme/app"}
	for in, want := range map[string]PRRef{
		"#88":                 {Provider: "github", Repo: "github.com/acme/app", Number: 88},
		"88":                  {Provider: "github", Repo: "github.com/acme/app", Number: 88},
		"acme/portal#7":       {Provider: "github", Repo: "github.com/acme/portal", Number: 7},
		"gitlab.com/g/s/r#3":  {Provider: "gitlab", Repo: "gitlab.com/g/s/r", Number: 3},
		"bitbucket.org/a/b#1": {Provider: "bitbucket", Repo: "bitbucket.org/a/b", Number: 1},
		"https://github.com/Acme/Portal/pull/88/files": {Provider: "github", Repo: "github.com/acme/portal", Number: 88,
			URL: "https://github.com/Acme/Portal/pull/88/files"},
		"https://gitlab.com/g/s/r/-/merge_requests/4": {Provider: "gitlab", Repo: "gitlab.com/g/s/r", Number: 4,
			URL: "https://gitlab.com/g/s/r/-/merge_requests/4"},
		"https://bitbucket.org/a/b/pull-requests/5": {Provider: "bitbucket", Repo: "bitbucket.org/a/b", Number: 5,
			URL: "https://bitbucket.org/a/b/pull-requests/5"},
	} {
		if got, err := ParsePR(in, here); err != nil || got != want {
			t.Errorf("ParsePR(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for in, h := range map[string]Here{
		"#88":                         {},
		"#0":                          here,
		"acme/app#x":                  here,
		"acme":                        here,
		"#1":                          {Repo: "local:0123456789ab/app"},
		"example.org/a/b#1":           here,
		"https://github.com/acme/app": here,
	} {
		if got, err := ParsePR(in, h); err == nil {
			t.Errorf("ParsePR(%q, %+v) = %+v, want error", in, h, got)
		}
	}
}

func TestParseCommit(t *testing.T) {
	ctx := context.Background()
	sha := strings.Repeat("ab", 20)
	far := Here{Repo: "github.com/acme/app"}
	for in, want := range map[string]CommitRef{
		strings.ToUpper(sha):                    {Repo: "github.com/acme/app", SHA: sha},
		"acme/portal@" + sha:                    {Repo: "github.com/acme/portal", SHA: sha},
		"git@github.com:acme/portal.git@" + sha: {Repo: "github.com/acme/portal", SHA: sha},
		"local:0123456789ab/app@" + sha:         {Repo: "local:0123456789ab/app", SHA: sha},
	} {
		if got, err := ParseCommit(ctx, in, far); err != nil || got != want {
			t.Errorf("ParseCommit(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for in, h := range map[string]Here{
		sha:                {},
		"HEAD":             far, // no directory to resolve it in
		"acme/app@abababa": far,
		"nope@" + sha:      far,
		"acme/portal@HEAD": {Repo: "github.com/acme/app", Dir: "."},
	} {
		if got, err := ParseCommit(ctx, in, h); err == nil {
			t.Errorf("ParseCommit(%q, %+v) = %+v, want error", in, h, got)
		}
	}

	// In a repository, refs resolve there.
	dir := gitRepo(t)
	head := gitOut(t, dir, "rev-parse", "HEAD")
	here := Here{Repo: "github.com/acme/app", Dir: dir}
	for _, in := range []string{"HEAD", "main", head[:8], "github.com/acme/app@" + head[:8], "acme/app@HEAD"} {
		if got, err := ParseCommit(ctx, in, here); err != nil || got != (CommitRef{Repo: here.Repo, SHA: head}) {
			t.Errorf("ParseCommit(%q) in a repo = %+v, %v", in, got, err)
		}
	}
	if _, err := ParseCommit(ctx, "missing-branch", here); err == nil {
		t.Error("ParseCommit of a missing branch succeeded")
	}
}

// gitRepo makes a repository with one commit on main, with git isolated
// from the machine's configuration.
func gitRepo(t *testing.T) string {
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
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	gitOut(t, dir, "init", "-q", "-b", "main")
	gitOut(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "one")
	return dir
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
