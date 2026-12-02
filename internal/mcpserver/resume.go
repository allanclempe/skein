package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/task"
)

// ResumeThreadInput is resume_thread's input.
type ResumeThreadInput struct {
	Session string `json:"session,omitempty" jsonschema:"the thread's session id; leave empty to resume the task's most recent thread"`
	Harness string `json:"harness,omitempty" jsonschema:"claude, codex or agy; needed only when several have a session with this id"`
	Task    string `json:"task,omitempty" jsonschema:"without session: the task (id, short id or ticket key) whose most recent thread to resume, one on this device first"`
}

// ResumeThreadOutput is resume_thread's output.
type ResumeThreadOutput struct {
	Harness string `json:"harness"`
	Session string `json:"session"`
	// Task is the thread's current task; nil when it is on none.
	Task   *task.Task `json:"task,omitempty"`
	Cwd    string     `json:"cwd,omitempty"`
	Device string     `json:"device,omitempty"`
	// Local is true when the thread ran on this device, so it can be
	// resumed here.
	Local bool `json:"local"`
	// Command resumes the thread from a shell; empty when it is not local.
	Command string `json:"command,omitempty"`
	// Summary is the thread's latest handoff summary.
	Summary string `json:"summary,omitempty"`
	// Guidance says what to do with the result.
	Guidance string `json:"guidance"`
}

func resumeThread(ctx context.Context, b *Backend, in ResumeThreadInput) (ResumeThreadOutput, error) {
	var th task.Thread
	switch {
	case strings.TrimSpace(in.Session) != "":
		ref, err := findThread(ctx, b, in.Session, in.Harness)
		if err != nil {
			return ResumeThreadOutput{}, err
		}
		if th, err = b.Tasks.Thread(ctx, ref); err != nil {
			return ResumeThreadOutput{}, err
		}
	case strings.TrimSpace(in.Task) != "":
		t, err := b.Tasks.Find(ctx, strings.TrimSpace(in.Task))
		if err != nil {
			return ResumeThreadOutput{}, err
		}
		threads, err := b.Tasks.RecentThreads(ctx, t.ID, 0)
		if err != nil {
			return ResumeThreadOutput{}, err
		}
		if len(threads) == 0 {
			return ResumeThreadOutput{}, fmt.Errorf("task %s %q has no threads to resume", t.ShortID, t.Title)
		}
		th = threads[0]
		for _, c := range threads {
			if isLocal(b, c.Device) {
				th = c
				break
			}
		}
	default:
		return ResumeThreadOutput{}, errors.New("give a session id, or a task to resume its most recent thread")
	}

	out := ResumeThreadOutput{
		Harness: th.Harness, Session: th.Session, Cwd: th.Cwd, Device: th.Device,
		Local: isLocal(b, th.Device), Summary: th.Summary,
	}
	if cur, ok, err := b.Tasks.SessionTask(ctx, task.ThreadRef{Harness: th.Harness, Session: th.Session}); err != nil {
		return ResumeThreadOutput{}, err
	} else if ok {
		out.Task = &cur
	}
	switch {
	case !out.Local:
		where := "another device"
		if th.Device != "" {
			where = "device " + th.Device
		}
		out.Guidance = "This thread ran on " + where + ", so its transcript is not on this machine and it cannot be resumed here. " +
			"Treat its summary (and the summaries of the task's other threads, from show_task) as a handoff and continue in this session; " +
			"switch_task moves this session onto the task."
	case th.Cwd == "":
		out.Local = false
		out.Guidance = "skein does not know this thread's working directory, so it cannot build a resume command; use its summary as a handoff."
	default:
		cmd, err := ResumeCommand(th.Harness, th.Session, th.Cwd)
		if err != nil {
			return ResumeThreadOutput{}, err
		}
		out.Command = cmd
		out.Guidance = "Run the command in a terminal (not inside this session) to resume the thread in its working directory."
		if _, err := os.Stat(th.Cwd); err != nil {
			out.Guidance += " Its working directory " + th.Cwd + " no longer exists here, so recreate it (or the worktree) first."
		}
	}
	return out, nil
}

// ResumeCommand returns the shell command that resumes the harness's
// session in cwd, quoted for POSIX shells:
//
//	claude: cd '<cwd>' && claude -r <session>
//	codex:  codex resume -C '<cwd>' <session>
//	agy:    cd '<cwd>' && agy --conversation <session>
func ResumeCommand(harness, session, cwd string) (string, error) {
	switch harness {
	case event.HarnessClaude:
		return "cd " + ShellQuote(cwd) + " && claude -r " + quoteWord(session), nil
	case event.HarnessCodex:
		return "codex resume -C " + ShellQuote(cwd) + " " + quoteWord(session), nil
	case event.HarnessAgy:
		return "cd " + ShellQuote(cwd) + " && agy --conversation " + quoteWord(session), nil
	}
	return "", fmt.Errorf("skein does not know how to resume a %q thread", harness)
}

// ShellQuote quotes s in single quotes for a POSIX shell. A single quote
// in s closes the quoting, is escaped with a backslash and reopens it.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// quoteWord quotes s unless it is made only of characters a shell leaves
// alone, as session ids are.
func quoteWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return ShellQuote(s)
}
