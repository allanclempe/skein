// Package store keeps the event log in a bare git repository in the data
// directory (ADR 0002, ADR 0004).
package store

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// RepoDir is the bare repository's name in the data directory.
const RepoDir = "store.git"

// RepoPath returns the path of the bare repository in home.
func RepoPath(home string) string {
	return filepath.Join(home, RepoDir)
}

// InitRepo creates the bare repository in home with `git init --bare` and
// returns its path. Running it on an existing repository keeps its objects
// and refs. It fails when no git binary is on PATH.
func InitRepo(ctx context.Context, home string) (string, error) {
	git, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("skein needs git on PATH: %w", err)
	}
	path := RepoPath(home)
	cmd := exec.CommandContext(ctx, git, "init", "--bare", "--quiet", path)
	cmd.Env = gitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git init --bare %s: %w: %s", path, err, strings.TrimSpace(string(out)))
	}
	return path, nil
}

// GitEnv returns the environment without the variables that point git at
// another repository, for git commands other packages run on the store.
func GitEnv() []string { return gitEnv() }

// gitEnv returns the environment without the variables that point git at
// another repository, which are set when skein runs inside a git hook.
func gitEnv() []string {
	env := os.Environ()
	out := env[:0:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_PREFIX":
			continue
		}
		out = append(out, kv)
	}
	return out
}
