package githook

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
)

// trailerFixture is a repository, a data directory and a Trailerer over
// them with an environment of its own.
type trailerFixture struct {
	t      *testing.T
	repo   *repo
	data   *data
	cfg    *config.Config
	env    map[string]string
	opened int
	tr     *Trailerer
}

func newTrailerFixture(t *testing.T) *trailerFixture {
	t.Helper()
	isolate(t)
	f := &trailerFixture{t: t, repo: newRepo(t), data: newData(t), cfg: &config.Config{}, env: map[string]string{}}
	f.repo.commit("one")
	f.tr = &Trailerer{
		Getenv: func(k string) string { return f.env[k] },
		Open: func(context.Context) (*Data, func() error, error) {
			f.opened++
			return &Data{Store: f.data.linker.Store, Index: f.data.linker.Index, Config: f.cfg}, func() error { return nil }, nil
		},
	}
	return f
}

// thread records a Claude Code session on branch of the repository, on task.
func (f *trailerFixture) thread(session, branch, task string) {
	f.t.Helper()
	f.data.append("", event.ThreadSeenData{
		Harness: event.HarnessClaude, Session: session, Cwd: f.repo.dir, StartedAt: time.Now().UTC(),
		Branch: branch, Repo: "github.com/acme/app", Worktree: f.repo.dir,
	})
	f.data.append(task, event.SegmentStartedData{Harness: event.HarnessClaude, Session: session})
}

// commitMsg runs CommitMsg on a message file holding msg and returns the
// result and the file's content afterwards.
func (f *trailerFixture) commitMsg(msg string) (TrailerResult, string) {
	f.t.Helper()
	path := filepath.Join(f.t.TempDir(), "COMMIT_EDITMSG")
	if err := os.WriteFile(path, []byte(msg), 0o644); err != nil {
		f.t.Fatal(err)
	}
	res, err := f.tr.CommitMsg(context.Background(), f.repo.dir, path)
	if err != nil {
		f.t.Fatalf("CommitMsg(%q): %v", msg, err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return res, string(b)
}

func TestCommitMsgAddsTheTrailerOfTheBranchTask(t *testing.T) {
	f := newTrailerFixture(t)
	a := f.data.task("Export invoices")
	f.thread("s1", "feat/export", a)
	f.repo.git("checkout", "-q", "-b", "feat/export")

	res, got := f.commitMsg("Export CSV\n\nBody.\n")
	if res.Task != a || got != "Export CSV\n\nBody.\n\nSkein-Task: "+a+"\n" {
		t.Fatalf("CommitMsg = %+v, message %q", res, got)
	}
	if len(a) != 26 {
		t.Fatalf("task id %q is not a ULID", a)
	}

	// A message with a trailer already, as --amend gives, is left as it is.
	b := f.data.task("Other")
	f.env[EnvTask] = b
	msg := "Export CSV\n\nSkein-Task: " + a + "\n"
	if res, got := f.commitMsg(msg); got != msg || res.Task != b {
		t.Errorf("existing trailer: %+v, message %q", res, got)
	}

	// git commit -v: the trailer goes above the comments and the diff.
	delete(f.env, EnvTask)
	verbose := "Subject\n# Please enter the commit message\n# ------------------------ >8 ------------------------\n# Do not modify or remove the line above.\ndiff --git a/x b/x\n+Skein-Task: nope\n"
	_, got = f.commitMsg(verbose)
	if !strings.HasPrefix(got, "Subject\n\nSkein-Task: "+a+"\n") || !strings.Contains(got, "diff --git a/x b/x\n+Skein-Task: nope\n") {
		t.Errorf("verbose message = %q", got)
	}
}

func TestCommitMsgResolvesTheSessionFirst(t *testing.T) {
	f := newTrailerFixture(t)
	a, b := f.data.task("Branch task"), f.data.task("Session task")
	f.thread("s1", "feat/export", a)
	f.thread("s2", "other", b)
	f.repo.git("checkout", "-q", "-b", "feat/export")

	for _, env := range []map[string]string{
		{EnvClaudeSession: "s2"},
		{EnvSession: "s2", EnvHarness: "claude", EnvCodexThread: "x"},
	} {
		f.env = env
		if res, got := f.commitMsg("m\n"); res.Task != b || !strings.HasSuffix(got, "Skein-Task: "+b+"\n") {
			t.Errorf("env %v: %+v, %q", env, res, got)
		}
	}
	// An unknown session falls back to the branch.
	f.env = map[string]string{EnvCodexThread: "unknown"}
	if res, _ := f.commitMsg("m\n"); res.Task != a {
		t.Errorf("unknown codex thread: %+v", res)
	}
	// SKEIN_TASK wins, by short id; a value naming no task adds nothing.
	f.env = map[string]string{EnvTask: b[len(b)-6:], EnvClaudeSession: "s1"}
	if res, _ := f.commitMsg("m\n"); res.Task != b {
		t.Errorf("SKEIN_TASK: %+v", res)
	}
	f.env = map[string]string{EnvTask: "nope"}
	if res, got := f.commitMsg("m\n"); res.Task != "" || got != "m\n" || !strings.Contains(res.Skipped, "no such task") {
		t.Errorf("SKEIN_TASK=nope: %+v, %q", res, got)
	}
}

func TestCommitMsgLeavesMessagesAlone(t *testing.T) {
	f := newTrailerFixture(t)
	a := f.data.task("Export invoices")
	f.thread("s1", "feat/export", a)
	f.repo.git("checkout", "-q", "-b", "feat/export")
	gitDir := filepath.Join(f.repo.dir, ".git")

	check := func(name, msg, skipped string, opens bool) {
		t.Helper()
		before := f.opened
		res, got := f.commitMsg(msg)
		if got != msg || res.Task != "" || !strings.Contains(res.Skipped, skipped) {
			t.Errorf("%s: %+v, message %q", name, res, got)
		}
		if opened := f.opened > before; opened != opens {
			t.Errorf("%s: opened the data directory = %v", name, opened)
		}
	}

	// An empty message keeps git's abort.
	check("empty", "\n# Please enter the commit message\n#\n", "empty message", false)
	check("verbose empty", "# c\n# ------------------------ >8 ------------------------\ndiff\n", "empty message", false)

	f.env[EnvNoTrailer] = "1"
	check("SKEIN_NO_TRAILER", "m\n", EnvNoTrailer, false)
	delete(f.env, EnvNoTrailer)

	f.repo.git("config", "--local", ConfigTrailers, "false")
	check("skein.trailers false", "m\n", ConfigTrailers, false)
	f.repo.git("config", "--local", ConfigTrailers, "yes")
	if res, _ := f.commitMsg("m\n"); res.Task != a {
		t.Errorf("skein.trailers yes: %+v", res)
	}
	f.repo.git("config", "--local", "--unset", ConfigTrailers)

	for _, p := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"} {
		path := filepath.Join(gitDir, p)
		var err error
		if strings.HasPrefix(p, "rebase") {
			err = os.Mkdir(path, 0o755)
		} else {
			err = os.WriteFile(path, []byte(f.repo.git("rev-parse", "HEAD")+"\n"), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
		check(p, "m\n", p, false)
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}

	// A branch no task is on, and one whose ticket key would create a
	// task: nothing is added and nothing created.
	f.repo.git("checkout", "-q", "-b", "chore/other")
	check("unresolved", "m\n", "no task resolved", true)
	f.cfg.Tickets.Prefixes = map[string]string{"BLA": "linear"}
	f.repo.git("checkout", "-q", "-b", "feat/bla-7-x")
	tasks, _ := f.data.linker.Index.Tasks(context.Background())
	check("ticket key", "m\n", "no task resolved", true)
	if after, _ := f.data.linker.Index.Tasks(context.Background()); len(after) != len(tasks) {
		t.Errorf("tasks %d -> %d", len(tasks), len(after))
	}
}

func TestSessionEnvAgy(t *testing.T) {
	h, id := session(func(k string) string {
		if k == EnvAgyConversation {
			return "agy-conv-7"
		}
		return ""
	})
	if h != event.HarnessAgy || id != "agy-conv-7" {
		t.Errorf("session(AGY_CONVERSATION_ID) = (%q, %q), want (%q, %q)", h, id, event.HarnessAgy, "agy-conv-7")
	}
}
