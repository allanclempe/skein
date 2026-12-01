package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// Identity written as author and committer of every commit, so a commit does
// not depend on the user's git configuration.
const (
	gitUserName  = "skein"
	gitUserEmail = "skein@localhost"
)

// gitRunner runs git plumbing on one bare repository, isolated from the
// repository skein may be running in, from terminal prompts, and from the
// user settings that change how paths and line endings are written.
type gitRunner struct {
	bin string // git binary
	dir string // bare repository (GIT_DIR)
}

func newGitRunner(dir string) (*gitRunner, error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("skein needs git on PATH: %w", err)
	}
	return &gitRunner{bin: bin, dir: dir}, nil
}

// gitCall describes one git invocation.
type gitCall struct {
	args  []string
	stdin io.Reader
	env   []string // extra variables, applied last
}

// run executes c and returns its trimmed standard output. A failure wraps
// git's standard error.
func (g *gitRunner) run(ctx context.Context, c gitCall) (string, error) {
	args := append([]string{"-c", "core.quotepath=false", "-c", "core.autocrlf=false"}, c.args...)
	cmd := exec.CommandContext(ctx, g.bin, args...)
	cmd.Env = append(gitEnv(),
		"GIT_DIR="+g.dir,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME="+gitUserName,
		"GIT_AUTHOR_EMAIL="+gitUserEmail,
		"GIT_COMMITTER_NAME="+gitUserName,
		"GIT_COMMITTER_EMAIL="+gitUserEmail,
	)
	cmd.Env = append(cmd.Env, c.env...)
	cmd.Stdin = c.stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", c.args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// git runs git with args and no input.
func (g *gitRunner) git(ctx context.Context, args ...string) (string, error) {
	return g.run(ctx, gitCall{args: args})
}

// resolve returns the commit ref points at, or "" when ref does not exist.
func (g *gitRunner) resolve(ctx context.Context, ref string) (string, error) {
	out, err := g.git(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil // --quiet: exit status 1 without output means no such ref
	}
	return out, err
}
