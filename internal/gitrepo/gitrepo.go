// Package gitrepo reads what skein needs from the git repository a command
// runs in: its canonical repo id, branch and worktree, and full commit ids.
// It shells out to git, like the store does.
package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/allanclempe/skein/internal/event"
)

// ErrNotRepo is returned when a directory is not inside a git worktree.
var ErrNotRepo = errors.New("not in a git repository")

// Info is what skein knows about the git worktree a directory is in.
type Info struct {
	// Repo is the canonical repo id (docs/spec/events.md): host/owner/repo
	// from the remote, else local:<root-sha-12>/<basename>.
	Repo string
	// Worktree is the absolute root of the worktree the directory is in.
	Worktree string
	// Branch is the checked out branch, "" when HEAD is detached.
	Branch string
	// Linked is true in a linked worktree (git worktree add), whose git
	// directory differs from the repository's common one, and false in
	// the main worktree.
	Linked bool
}

// Inspect returns the repo, worktree, branch and kind of worktree of the
// git worktree dir is in. It fails with an error wrapping ErrNotRepo
// outside a worktree. When the repository has neither a remote nor a
// commit to name it by, it fails too but still returns the worktree,
// branch and Linked, with Repo empty.
func Inspect(ctx context.Context, dir string) (Info, error) {
	out, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir")
	lines := strings.Split(out, "\n")
	if err != nil || len(lines) != 3 || lines[0] == "" {
		return Info{}, fmt.Errorf("%s: %w", dir, ErrNotRepo)
	}
	info := Info{
		Worktree: filepath.Clean(lines[0]),
		Linked:   filepath.Clean(lines[1]) != filepath.Clean(lines[2]),
	}
	info.Branch, _ = git(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if info.Repo, err = repoID(ctx, dir); err != nil {
		return info, err
	}
	return info, nil
}

// repoID names the repository dir is in: from its remote (origin, else the
// first in name order) when that normalizes, else from its root commit.
func repoID(ctx context.Context, dir string) (string, error) {
	out, _ := git(ctx, dir, "remote")
	remotes := strings.Fields(out)
	slices.Sort(remotes)
	if i := slices.Index(remotes, "origin"); i > 0 {
		remotes = append([]string{"origin"}, slices.Delete(remotes, i, i+1)...)
	}
	for _, name := range remotes {
		u, err := git(ctx, dir, "remote", "get-url", name)
		if err != nil {
			continue
		}
		if id, ok := NormalizeRemote(u); ok {
			return id, nil
		}
	}

	roots, err := git(ctx, dir, "rev-list", "--max-parents=0", "HEAD")
	if err != nil || roots == "" {
		return "", fmt.Errorf("the repository in %s has no remote and no commit to name it by", dir)
	}
	common, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	return LocalID(slices.Min(strings.Fields(roots)), mainDir(common)), nil
}

// mainDir returns the top-level directory of the main worktree of the
// repository whose git directory is common, so linked worktrees of one
// repository share its basename. A bare repository is named after itself.
func mainDir(common string) string {
	common = filepath.Clean(common)
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}
	return strings.TrimSuffix(common, ".git")
}

// LocalID is the repo id of a repository without a remote: local: and the
// first 12 hex digits of its root commit, then the basename of its
// top-level directory.
func LocalID(rootCommit, topLevel string) string {
	return "local:" + strings.ToLower(rootCommit[:min(12, len(rootCommit))]) + "/" + filepath.Base(topLevel)
}

var scpLike = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):(.+)$`)

// NormalizeRemote turns a git remote URL into a canonical repo id,
// host/owner/repo, in lowercase: the user, port, scheme and a trailing .git
// are dropped and nested groups keep their full path. It handles
// scp-like SSH (git@github.com:owner/repo.git), ssh://, git://, http(s)://
// and git+ssh:// URLs; ok is false for anything else, such as a local path.
func NormalizeRemote(remote string) (id string, ok bool) {
	remote = strings.TrimSpace(remote)
	var host, path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil {
			return "", false
		}
		switch u.Scheme {
		case "ssh", "git+ssh", "ssh+git", "git", "http", "https":
		default:
			return "", false
		}
		host, path = u.Hostname(), u.Path
	} else {
		m := scpLike.FindStringSubmatch(remote)
		// A single letter before the colon is a Windows drive, not a host.
		if m == nil || len(m[1]) == 1 {
			return "", false
		}
		host, path = m[1], m[2]
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	id = strings.ToLower(host + "/" + strings.Trim(path, "/"))
	if !event.ValidRepo(id) {
		return "", false
	}
	return id, true
}

var hexSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// ResolveCommit resolves rev (a SHA or a prefix of one, HEAD, a branch or
// tag) in the repository dir is in to the full lowercase id of a commit.
func ResolveCommit(ctx context.Context, dir, rev string) (string, error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", fmt.Errorf("%q is not a commit", rev)
	}
	sha, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	sha = strings.ToLower(sha)
	if err != nil || !hexSHA.MatchString(sha) {
		return "", fmt.Errorf("%q is not a commit in %s", rev, dir)
	}
	return sha, nil
}

// Git runs git with args in the repository dir is in, as the rest of this
// package does: isolated from the repository variables of a calling git
// (such as GIT_DIR in a git hook), without terminal prompts. It returns the
// output with surrounding whitespace trimmed.
func Git(ctx context.Context, dir string, args ...string) (string, error) {
	return GitInput(ctx, dir, nil, args...)
}

// GitInput is Git with stdin read from in (nothing when nil).
func GitInput(ctx context.Context, dir string, in io.Reader, args ...string) (string, error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("skein needs git on PATH: %w", err)
	}
	cmd := exec.CommandContext(ctx, bin, append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cleanEnv(), "GIT_TERMINAL_PROMPT=0")
	cmd.Stdin = in
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// git runs git in dir, isolated from the repository variables of a calling
// git (such as GIT_DIR in a hook), and returns its trimmed output.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	return GitInput(ctx, dir, nil, args...)
}

func cleanEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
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
