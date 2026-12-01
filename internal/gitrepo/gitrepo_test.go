package gitrepo

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeRemote(t *testing.T) {
	for _, tc := range []struct {
		remote, want string
	}{
		{"git@github.com:allanclempe/skein.git", "github.com/allanclempe/skein"},
		{"git@github.com:allanclempe/skein", "github.com/allanclempe/skein"},
		{"github.com:allanclempe/skein.git", "github.com/allanclempe/skein"},
		{"ssh://git@github.com/allanclempe/skein.git", "github.com/allanclempe/skein"},
		{"ssh://git@gitlab.example.com:2222/group/sub/app.git", "gitlab.example.com/group/sub/app"},
		{"git+ssh://git@github.com/allanclempe/skein", "github.com/allanclempe/skein"},
		{"https://github.com/allanclempe/skein.git", "github.com/allanclempe/skein"},
		{"https://github.com/allanclempe/skein/", "github.com/allanclempe/skein"},
		{"https://user:token@GitHub.com/AllanClempe/Skein.git", "github.com/allanclempe/skein"},
		{"http://gitlab.com/a/b/c/d", "gitlab.com/a/b/c/d"},
		{"git://example.org/owner/repo.git", "example.org/owner/repo"},
		{"  https://bitbucket.org/acme/portal.git\n", "bitbucket.org/acme/portal"},
	} {
		if got, ok := NormalizeRemote(tc.remote); !ok || got != tc.want {
			t.Errorf("NormalizeRemote(%q) = %q, %v; want %q", tc.remote, got, ok, tc.want)
		}
	}
	for _, remote := range []string{
		"", "/srv/git/app.git", "../app", "file:///srv/git/app.git", "C:/repos/app",
		"https://github.com/skein", "git@github.com:skein.git", "ftp://example.org/a/b",
	} {
		if got, ok := NormalizeRemote(remote); ok {
			t.Errorf("NormalizeRemote(%q) = %q, want no repo", remote, got)
		}
	}
}

func TestLocalID(t *testing.T) {
	if got := LocalID("ABCDEF0123456789abcdef0123456789abcdef01", "/home/me/work/app"); got != "local:abcdef012345/app" {
		t.Errorf("LocalID = %q", got)
	}
}

// isolate points git at empty configs, so nothing on the machine changes
// what the tests see.
func isolate(t *testing.T) {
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
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestInspect(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := Inspect(ctx, dir); !errors.Is(err, ErrNotRepo) {
		t.Fatalf("Inspect outside a repo = %v", err)
	}
	run(t, dir, "init", "-q", "-b", "main")
	if info, err := Inspect(ctx, dir); err == nil || errors.Is(err, ErrNotRepo) || info.Repo != "" || info.Branch != "main" {
		t.Fatalf("Inspect of an empty repo without a remote = %+v, %v", info, err)
	}

	run(t, dir, "commit", "-q", "--allow-empty", "-m", "root")
	root := run(t, dir, "rev-parse", "HEAD")
	sub := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	info, err := Inspect(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	wantLocal := "local:" + root[:12] + "/app"
	top, _ := filepath.EvalSymlinks(dir)
	if info.Repo != wantLocal || info.Branch != "main" || !sameDir(info.Worktree, top) || info.Linked {
		t.Errorf("Inspect without a remote = %+v, want repo %s", info, wantLocal)
	}

	// A linked worktree is the same repository, on its own branch.
	wt := filepath.Join(t.TempDir(), "app-feature")
	run(t, dir, "worktree", "add", "-q", "-b", "feature", wt)
	info, err = Inspect(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if info.Repo != wantLocal || info.Branch != "feature" || !info.Linked || !sameDir(info.Worktree, wt) {
		t.Errorf("Inspect of a linked worktree = %+v", info)
	}

	// Detached HEAD has no branch.
	run(t, dir, "checkout", "-q", "--detach")
	if info, err := Inspect(ctx, dir); err != nil || info.Branch != "" {
		t.Errorf("Inspect detached = %+v, %v", info, err)
	}

	// origin wins over other remotes; a remote that does not normalize is
	// skipped.
	run(t, dir, "remote", "add", "a-local", "/srv/git/app.git")
	run(t, dir, "remote", "add", "fork", "git@github.com:someone/app.git")
	if info, _ := Inspect(ctx, dir); info.Repo != "github.com/someone/app" {
		t.Errorf("Inspect with a fork remote = %q", info.Repo)
	}
	run(t, dir, "remote", "add", "origin", "https://github.com/Acme/App.git")
	if info, _ := Inspect(ctx, wt); info.Repo != "github.com/acme/app" {
		t.Errorf("Inspect with origin = %q", info.Repo)
	}
}

func sameDir(a, b string) bool {
	ra, _ := filepath.EvalSymlinks(a)
	rb, _ := filepath.EvalSymlinks(b)
	return ra == rb
}

func TestResolveCommit(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	dir := t.TempDir()
	run(t, dir, "init", "-q", "-b", "main")
	run(t, dir, "commit", "-q", "--allow-empty", "-m", "one")
	run(t, dir, "tag", "v1")
	run(t, dir, "commit", "-q", "--allow-empty", "-m", "two")
	head := run(t, dir, "rev-parse", "HEAD")
	first := run(t, dir, "rev-parse", "HEAD~1")

	for rev, want := range map[string]string{
		"HEAD": head, "main": head, head[:7]: head, strings.ToUpper(head): head,
		"v1": first, "HEAD~1": first,
	} {
		if got, err := ResolveCommit(ctx, dir, rev); err != nil || got != want {
			t.Errorf("ResolveCommit(%q) = %q, %v; want %s", rev, got, err, want)
		}
	}
	for _, rev := range []string{"", "nope", "--all", "0000000"} {
		if got, err := ResolveCommit(ctx, dir, rev); err == nil {
			t.Errorf("ResolveCommit(%q) = %q", rev, got)
		}
	}
}
