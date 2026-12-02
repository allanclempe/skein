package store

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"--git-dir", dir}, args...)...)
	cmd.Env = append(gitEnv(),
		"GIT_AUTHOR_NAME=skein", "GIT_AUTHOR_EMAIL=skein@example.com",
		"GIT_COMMITTER_NAME=skein", "GIT_COMMITTER_EMAIL=skein@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestInitRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	home := t.TempDir()
	path, err := InitRepo(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	if path != RepoPath(home) {
		t.Errorf("path = %q, want %q", path, RepoPath(home))
	}
	if got := git(t, path, "rev-parse", "--is-bare-repository"); got != "true" {
		t.Fatalf("is-bare-repository = %q", got)
	}

	tree := git(t, path, "mktree")
	commit := git(t, path, "commit-tree", "-m", "batch", tree)
	git(t, path, "update-ref", "refs/skein/dev/laptop-7f3a", commit)

	if _, err := InitRepo(context.Background(), home); err != nil {
		t.Fatalf("second InitRepo: %v", err)
	}
	if got := git(t, path, "rev-parse", "refs/skein/dev/laptop-7f3a"); got != commit {
		t.Errorf("ref after re-init = %q, want %q", got, commit)
	}
}

func TestInitRepoWithoutGit(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := InitRepo(context.Background(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "git") {
		t.Fatalf("InitRepo = %v, want a missing git error", err)
	}
}
