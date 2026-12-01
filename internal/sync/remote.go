// Package sync pushes the device's ref to a git remote and fetches other
// devices' refs from it, then folds what was fetched into the index
// (ADR 0002, ADR 0025).
package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/store"
)

// Timeout bounds every git call that talks to the remote, so an unreachable
// host or a credential helper that waits cannot hang skein.
const Timeout = 30 * time.Second

// Refspecs returns the refspec that pushes device's ref to the remote and the
// one that fetches every device's ref into refs/skein/remote/*, for mode.
// The push is fast-forward only: only this device writes its ref. The fetch
// is forced, so a ref another device compacted or rewrote is taken as it is;
// the index sees the rewrite and rebuilds.
func Refspecs(mode, device string) (push, fetch string) {
	local := store.DeviceRef(device)
	if mode == config.RefModeBranch {
		return local + ":" + BranchRef(device), "+refs/heads/skein/dev/*:" + store.RemotePrefix + "*"
	}
	return local + ":" + local, "+refs/skein/dev/*:" + store.RemotePrefix + "*"
}

// BranchRef returns the branch a device's ref is pushed to in branch mode.
func BranchRef(device string) string {
	return "refs/heads/skein/dev/" + device
}

// RemoteRef returns where mode puts device's ref on the remote.
func RemoteRef(mode, device string) string {
	if mode == config.RefModeBranch {
		return BranchRef(device)
	}
	return store.DeviceRef(device)
}

// git runs git on the store's bare repository, unable to prompt for
// credentials on a terminal, through SSH_ASKPASS or a credential helper.
type git struct {
	bin string
	dir string
}

func newGit(home string) (*git, error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("skein needs git on PATH: %w", err)
	}
	return &git{bin: bin, dir: store.RepoPath(home)}, nil
}

// gitError is a failed git call, with what git wrote.
type gitError struct {
	args   []string
	err    error
	output string // standard output and error, trimmed
}

func (e *gitError) Error() string {
	if e.output == "" {
		return fmt.Sprintf("git %s: %v", e.args[0], e.err)
	}
	return fmt.Sprintf("git %s: %v: %s", e.args[0], e.err, e.output)
}

func (e *gitError) Unwrap() error { return e.err }

// run executes git with args within Timeout and returns its trimmed standard
// output.
func (g *git) run(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	full := append([]string{"--git-dir", g.dir, "-c", "credential.interactive=never", "-c", "core.quotepath=false"}, args...)
	cmd := exec.CommandContext(ctx, g.bin, full...)
	cmd.Env = append(store.GitEnv(),
		"GIT_TERMINAL_PROMPT=0",
		"SSH_ASKPASS_REQUIRE=never",
		"GCM_INTERACTIVE=never",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("timed out after %s", Timeout)
		}
		out := strings.TrimSpace(strings.TrimSpace(stdout.String()) + "\n" + strings.TrimSpace(stderr.String()))
		return "", &gitError{args: args, err: err, output: out}
	}
	return strings.TrimSpace(stdout.String()), nil
}

// tip returns the commit ref points at, or "" when it does not exist.
func (g *git) tip(ctx context.Context, ref string) (string, error) {
	out, err := g.run(ctx, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		return "", err
	}
	first, _, _ := strings.Cut(out, "\n")
	return first, nil
}

// remoteTips maps the name of every fetched device ref to its tip.
func (g *git) remoteTips(ctx context.Context) (map[string]string, error) {
	out, err := g.run(ctx, "for-each-ref", "--format=%(objectname) %(refname)", store.RemotePrefix)
	if err != nil {
		return nil, err
	}
	tips := map[string]string{}
	for line := range strings.Lines(out) {
		tip, name, _ := strings.Cut(strings.TrimSpace(line), " ")
		tips[name] = tip
	}
	return tips, nil
}

// ListRemote returns the names of the refs the remote at url has, HEAD left
// out. It runs git ls-remote from the store in home.
func ListRemote(ctx context.Context, home, url string) ([]string, error) {
	g, err := newGit(home)
	if err != nil {
		return nil, err
	}
	out, err := g.run(ctx, "ls-remote", "--", url)
	if err != nil {
		return nil, err
	}
	var refs []string
	for line := range strings.Lines(out) {
		_, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && name != "HEAD" {
			refs = append(refs, name)
		}
	}
	return refs, nil
}

// ForeignRefs returns the refs that are not skein's: neither device refs
// (refs/skein/...) nor device branches (refs/heads/skein/...). A remote that
// has them is not a dedicated data repository.
func ForeignRefs(refs []string) []string {
	var out []string
	for _, r := range refs {
		if !strings.HasPrefix(r, "refs/skein/") && !strings.HasPrefix(r, "refs/heads/skein/") {
			out = append(out, r)
		}
	}
	return out
}

// isRejectedRef reports whether a failed push's output says the remote
// refused the ref itself rather than the update: a host that accepts only
// branches and tags.
func isRejectedRef(output string) bool {
	for _, s := range []string{"[remote rejected]", "funny refname", "deny", "hidden ref"} {
		if strings.Contains(output, s) {
			return true
		}
	}
	return false
}

// isNonFastForward reports whether a failed push's output says the remote's
// ref has commits the local one lacks.
func isNonFastForward(output string) bool {
	return strings.Contains(output, "non-fast-forward") || strings.Contains(output, "fetch first")
}

func outputOf(err error) string {
	var ge *gitError
	if errors.As(err, &ge) {
		return ge.output
	}
	return ""
}
