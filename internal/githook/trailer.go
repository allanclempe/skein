package githook

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/resolve"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

// Environment variables the commit-msg hook reads (ADR 0022).
const (
	// EnvNoTrailer set to 1 leaves the commit message alone.
	EnvNoTrailer = "SKEIN_NO_TRAILER"
	// EnvTask names the task outright, by full or short id.
	EnvTask = "SKEIN_TASK"
	// EnvSession and EnvHarness name the harness session committing.
	EnvSession = "SKEIN_SESSION"
	EnvHarness = "SKEIN_HARNESS"
	// EnvClaudeSession, EnvCodexThread, and EnvAgyConversation are the
	// session ids Claude Code, Codex, and Antigravity CLI give commands
	// their agents run.
	EnvClaudeSession   = "CLAUDE_CODE_SESSION_ID"
	EnvCodexThread     = "CODEX_THREAD_ID"
	EnvAgyConversation = "AGY_CONVERSATION_ID"
)

// ConfigTrailers is the git config key that turns trailers off for a
// repository when false.
const ConfigTrailers = "skein.trailers"

// inProgress are the git-path files and directories present while git
// merges, rebases, cherry-picks or reverts: commits whose message is not
// the person's own.
var inProgress = []string{"MERGE_HEAD", "rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD", "REVERT_HEAD"}

// Data is the opened data directory the commit-msg hook resolves against.
type Data struct {
	Store  *store.Store
	Index  *index.Index
	Config *config.Config
}

// Trailerer adds a Skein-Task trailer to the message of a commit being
// made, for the task the commit's session or branch resolves to.
type Trailerer struct {
	// Getenv reads the environment; os.Getenv when nil.
	Getenv func(string) string
	// Open opens the data directory, only once the message is one a
	// trailer may go in.
	Open func(ctx context.Context) (*Data, func() error, error)
}

// TrailerResult is what CommitMsg did.
type TrailerResult struct {
	// Task is the full id of the task the trailer names, "" when none was
	// added.
	Task string
	// Skipped says why no trailer was added, "" when one was.
	Skipped string
}

// CommitMsg adds `Skein-Task: <ULID>` to the commit message in msgPath, a
// commit of the repository dir is in, unless SKEIN_NO_TRAILER=1, git config
// skein.trailers is false, a merge, rebase, cherry-pick or revert is in
// progress, the message is empty once comments are stripped (git then
// aborts the commit), or nothing resolves. The task is SKEIN_TASK, else
// what read-only resolution finds for the session (SKEIN_SESSION and
// SKEIN_HARNESS, CLAUDE_CODE_SESSION_ID or CODEX_THREAD_ID), branch or
// worktree; a task is never created for a commit. A message that already
// has a Skein-Task trailer is left as it is.
func (t *Trailerer) CommitMsg(ctx context.Context, dir, msgPath string) (TrailerResult, error) {
	getenv := t.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if getenv(EnvNoTrailer) == "1" {
		return TrailerResult{Skipped: EnvNoTrailer + "=1"}, nil
	}
	if skip, err := skipRepo(ctx, dir); skip != "" || err != nil {
		return TrailerResult{Skipped: skip}, err
	}
	msg, err := os.ReadFile(msgPath)
	if err != nil {
		return TrailerResult{}, err
	}
	empty, err := emptyMessage(ctx, dir, msg)
	if err != nil {
		return TrailerResult{}, err
	}
	if empty {
		return TrailerResult{Skipped: "empty message"}, nil
	}

	d, closeData, err := t.Open(ctx)
	if err != nil {
		return TrailerResult{}, err
	}
	defer func() { _ = closeData() }()
	id, skip, err := findTask(ctx, d, getenv, dir)
	if skip != "" || err != nil {
		return TrailerResult{Skipped: skip}, err
	}
	if _, err := gitrepo.Git(ctx, dir, "interpret-trailers", "--in-place", "--if-exists", "doNothing",
		"--trailer", TrailerKey+": "+id, "--", msgPath); err != nil {
		return TrailerResult{}, err
	}
	return TrailerResult{Task: id}, nil
}

// skipRepo says why the repository dir is in takes no trailer now, ""
// when it does.
func skipRepo(ctx context.Context, dir string) (string, error) {
	// --get exits 1 when unset; an invalid value fails too and keeps
	// trailers on, as unset does.
	if v, _ := gitrepo.Git(ctx, dir, "config", "--bool", "--get", ConfigTrailers); v == "false" {
		return ConfigTrailers + " is false", nil
	}
	args := []string{"rev-parse", "--path-format=absolute"}
	for _, p := range inProgress {
		args = append(args, "--git-path", p)
	}
	out, err := gitrepo.Git(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	for i, p := range strings.Split(out, "\n") {
		if _, err := os.Stat(p); err == nil {
			return inProgress[i] + " exists", nil
		}
	}
	return "", nil
}

// scissors marks the line below which `git commit -v` puts the diff,
// which git cuts off whatever the comment character.
const scissors = "------------------------ >8 ------------------------"

// emptyMessage reports whether msg holds nothing once git's comments, the
// verbose diff and blank lines are stripped, which is when git aborts the
// commit: adding a trailer then would commit it instead.
func emptyMessage(ctx context.Context, dir string, msg []byte) (bool, error) {
	if i := bytes.Index(msg, []byte(scissors)); i >= 0 {
		msg = msg[:i]
		if j := bytes.LastIndexByte(msg, '\n'); j >= 0 {
			msg = msg[:j+1]
		} else {
			msg = nil
		}
	}
	out, err := gitrepo.GitInput(ctx, dir, bytes.NewReader(msg), "stripspace", "--strip-comments")
	if err != nil {
		return false, err
	}
	return out == "", nil
}

// findTask returns the full id of the task a commit in dir goes to, or why
// there is none.
func findTask(ctx context.Context, d *Data, getenv func(string) string, dir string) (id, skip string, err error) {
	if v := strings.TrimSpace(getenv(EnvTask)); v != "" {
		if _, err := d.Index.Sync(ctx, d.Store); err != nil {
			return "", "", err
		}
		tasks, err := d.Index.Tasks(ctx)
		if err != nil {
			return "", "", err
		}
		ids := make([]string, len(tasks))
		for i, t := range tasks {
			ids[i] = t.ID
		}
		id, err := taskid.Resolve(v, ids)
		if err != nil {
			return "", fmt.Sprintf("%s=%s: %s", EnvTask, v, reason(err)), nil
		}
		return id, "", nil
	}

	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}
	in := resolve.Input{Cwd: abs, Device: d.Store.Device()}
	in.Harness, in.Session = session(getenv)
	res, err := resolve.NewRecorder(d.Store, d.Index, d.Config).Peek(ctx, in)
	if err != nil {
		return "", "", err
	}
	if res.Task == nil {
		// Includes a ticket key that would create a task: a commit never
		// creates one.
		return "", "no task resolved", nil
	}
	return res.Task.ID, "", nil
}

// session returns the harness session the commit runs in, from the
// environment: SKEIN_SESSION with SKEIN_HARNESS, else Claude Code's, else
// Codex's; both empty when there is none.
func session(getenv func(string) string) (harness, id string) {
	if s, h := getenv(EnvSession), getenv(EnvHarness); s != "" && event.KnownHarness(h) {
		return h, s
	}
	if s := getenv(EnvClaudeSession); s != "" {
		return event.HarnessClaude, s
	}
	if s := getenv(EnvCodexThread); s != "" {
		return event.HarnessCodex, s
	}
	if s := getenv(EnvAgyConversation); s != "" {
		return event.HarnessAgy, s
	}
	return "", ""
}
