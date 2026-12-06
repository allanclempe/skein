// Package hooks is the runtime harness hooks share (ADR 0016): a fail-open
// runner, a dispatcher from normalized events to handlers, detached
// workers, and installers that patch each harness's settings file.
package hooks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/live"
	"github.com/allanclempe/skein/internal/resolve"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/summary"
	"github.com/allanclempe/skein/internal/task"
)

// Normalized events, the same for every harness.
const (
	EventSessionStart = "session_start"
	EventPrompt       = "prompt"
	EventHeartbeat    = "heartbeat"
	EventNotification = "notification"
	EventStop         = "stop"
	EventSessionEnd   = "session_end"
)

// HookInput is what a harness passes a hook, normalized across harnesses.
type HookInput struct {
	Harness string `json:"harness"`
	// Event is the normalized event, "" when skein does not know the
	// harness's event.
	Event string `json:"event"`
	// NativeEvent is the event as the harness names it (SessionStart).
	NativeEvent    string `json:"native_event"`
	SessionID      string `json:"session_id,omitempty"`
	TranscriptPath string `json:"transcript_path,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	// Source is why a session started (startup, resume, clear, compact).
	Source string `json:"source,omitempty"`
	// Prompt is the submitted prompt, on EventPrompt.
	Prompt string `json:"prompt,omitempty"`
	// Reason is why a session ended, on EventSessionEnd.
	Reason string `json:"reason,omitempty"`
	// NotificationType is why a harness notified the user, on
	// EventNotification (e.g. permission_prompt, elicitation_dialog, idle_prompt).
	NotificationType string `json:"notification_type,omitempty"`
	// Raw is the harness's input as received.
	Raw json.RawMessage `json:"-"`
}

// HookOutput is what a handler returns to the harness.
type HookOutput struct {
	// Context is text for the agent to see, on the events whose harness
	// passes hook output on as context; "" adds nothing.
	Context string `json:"context,omitempty"`
	// SystemMessage is a line for the user to see, not the agent, on the
	// events whose harness shows one (Claude Code's Stop); "" adds
	// nothing.
	SystemMessage string `json:"system_message,omitempty"`
}

// Scope is which settings file of a harness an installer patches.
type Scope string

// Scopes, from the most to the least shared.
const (
	ScopeUser    Scope = "user"
	ScopeProject Scope = "project"
	ScopeLocal   Scope = "local"
)

// ParseScope validates s; "" is ScopeUser.
func ParseScope(s string) (Scope, error) {
	switch Scope(s) {
	case "", ScopeUser:
		return ScopeUser, nil
	case ScopeProject, ScopeLocal:
		return Scope(s), nil
	}
	return "", fmt.Errorf("--scope %q: want user, project or local", s)
}

// InstallOptions say where and how an installer works.
type InstallOptions struct {
	Scope Scope
	// ProjectDir is the project root, for ScopeProject and ScopeLocal.
	ProjectDir string
	// Binary is how hooks invoke skein, ready for a shell command line
	// (see ResolveBinary); Install needs it.
	Binary string
	// DryRun reports the change without writing it.
	DryRun bool
}

// Actions an installer reports per event.
const (
	ActionAdded     = "added"
	ActionUpdated   = "updated"
	ActionUnchanged = "unchanged"
	ActionRemoved   = "removed"
	ActionAbsent    = "absent"
)

// EventChange is what an install or uninstall did to one event's hooks.
type EventChange struct {
	Event   string `json:"event"`
	Action  string `json:"action"`
	Command string `json:"command,omitempty"`
}

// Change is what an install or uninstall did to a settings file.
type Change struct {
	Harness string        `json:"harness"`
	Scope   Scope         `json:"scope"`
	Path    string        `json:"path"`
	DryRun  bool          `json:"dry_run"`
	Changed bool          `json:"changed"`
	Events  []EventChange `json:"events"`
	// Warnings say why the harness may not run the hooks yet.
	Warnings []string `json:"warnings,omitempty"`
}

// EventStatus is whether skein's hook is installed for one event.
type EventStatus struct {
	Event     string `json:"event"`
	Installed bool   `json:"installed"`
	// Commands are skein's hook commands found for the event; more than
	// one means a duplicate, which install removes.
	Commands []string `json:"commands"`
	// State is whether the harness will run the installed hook, for
	// harnesses that gate hooks (Codex: trusted, review pending,
	// disabled); "" otherwise.
	State string `json:"state,omitempty"`
}

// Status is which of skein's hooks a settings file holds.
type Status struct {
	Harness string        `json:"harness"`
	Scope   Scope         `json:"scope"`
	Path    string        `json:"path"`
	Exists  bool          `json:"exists"`
	Events  []EventStatus `json:"events"`
	// Warnings say why the harness may not run the hooks.
	Warnings []string `json:"warnings,omitempty"`
}

// Harness is one harness's hooks: its installer and its input and output
// formats.
type Harness interface {
	// Name is the harness's name in commands (claude).
	Name() string
	// Detected reports whether the harness is installed for this user:
	// its configuration directory exists.
	Detected() bool
	// Scopes are the scopes the harness has settings files for.
	Scopes() []Scope
	// Install adds or updates skein's hooks in the settings file of the
	// scope, leaving everything else as it is.
	Install(InstallOptions) (Change, error)
	// Uninstall removes skein's hooks, and only them.
	Uninstall(InstallOptions) (Change, error)
	// Status reports which of skein's hooks are installed.
	Status(InstallOptions) (Status, error)
	// Normalize returns the normalized event of nativeEvent, "" for an
	// event skein does not handle.
	Normalize(nativeEvent string) string
	// Decode normalizes the input of nativeEvent, the event named in the
	// hook command (taken from the input when "").
	Decode(nativeEvent string, raw []byte) (HookInput, error)
	// Encode renders out for the harness; nil writes nothing.
	Encode(in HookInput, out HookOutput) []byte
}

var harnesses = map[string]Harness{}

func register(h Harness) { harnesses[h.Name()] = h }

// Lookup returns the harness named name.
func Lookup(name string) (Harness, error) {
	if h, ok := harnesses[name]; ok {
		return h, nil
	}
	return nil, fmt.Errorf("unknown harness %q: want one of %s", name, strings.Join(Names(), ", "))
}

// Names lists the harnesses with hooks, in order.
func Names() []string {
	names := make([]string, 0, len(harnesses))
	for n := range harnesses {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Detect returns the harnesses installed for this user, in order.
func Detect() []Harness {
	var out []Harness
	for _, n := range Names() {
		if h := harnesses[n]; h.Detected() {
			out = append(out, h)
		}
	}
	return out
}

// Handler handles one normalized event.
type Handler func(context.Context, HookInput) (HookOutput, error)

// Dispatcher routes normalized events to their handlers. An event without
// a handler does nothing.
type Dispatcher struct {
	handlers map[string]Handler
}

// NewDispatcher returns a dispatcher without handlers.
func NewDispatcher() *Dispatcher { return &Dispatcher{handlers: map[string]Handler{}} }

// Handle sets the handler of event.
func (d *Dispatcher) Handle(event string, h Handler) { d.handlers[event] = h }

// Dispatch runs the handler of in.Event.
func (d *Dispatcher) Dispatch(ctx context.Context, in HookInput) (HookOutput, error) {
	h, ok := d.handlers[in.Event]
	if !ok {
		return HookOutput{}, nil
	}
	return h(ctx, in)
}

// Budget is how long a hook may take on event before RunSafe gives up on
// it. It stays well inside the timeout installers write into the
// harness's settings, so the harness never has to kill a hook.
func Budget(event string) time.Duration {
	switch event {
	case EventPrompt:
		return 2 * time.Second
	case EventSessionEnd, EventNotification, EventHeartbeat:
		return time.Second
	default:
		return 5 * time.Second
	}
}

// maxInput caps what a hook reads from stdin.
const maxInput = 16 << 20

// Run reads the harness's input from stdin, dispatches it and writes the
// output to stdout, all inside RunSafe with the event's Budget: whatever
// goes wrong is logged and the hook writes nothing.
func Run(ctx context.Context, h Harness, d *Dispatcher, nativeEvent string, stdin io.Reader, stdout io.Writer, log *Logger) {
	budget := Budget(h.Normalize(nativeEvent))
	label := h.Name() + " " + nativeEvent
	RunSafe(ctx, stdout, budget, log, label, func(ctx context.Context) ([]byte, error) {
		raw, err := io.ReadAll(io.LimitReader(stdin, maxInput))
		if err != nil {
			return nil, fmt.Errorf("read input: %w", err)
		}
		in, err := h.Decode(nativeEvent, raw)
		if err != nil {
			return nil, err
		}
		out, err := d.Dispatch(ctx, in)
		if err != nil {
			return nil, err
		}
		return h.Encode(in, out), nil
	})
}

// ErrTimeout is logged when a hook runs past its budget.
var ErrTimeout = errors.New("hook timed out")

// RunSafe runs fn with a deadline of timeout and writes what it returns to
// stdout. It never fails and never panics: a panic, an error or running
// past the deadline is logged to log and leaves stdout empty, so a broken
// hook can never block or confuse the harness. A timed-out fn is left
// running; hooks exit right after RunSafe, which ends it.
func RunSafe(ctx context.Context, stdout io.Writer, timeout time.Duration, log *Logger, label string, fn func(context.Context) ([]byte, error)) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- result{err: fmt.Errorf("panic: %v\n%s", r, debug.Stack())}
			}
		}()
		out, err := fn(ctx)
		done <- result{out, err}
	}()
	var res result
	select {
	case res = <-done:
	case <-ctx.Done():
		res.err = fmt.Errorf("%w after %s", ErrTimeout, timeout)
	}
	if res.err != nil {
		log.Printf("%s: %v", label, res.err)
		return
	}
	if len(res.out) == 0 {
		return
	}
	if _, err := stdout.Write(res.out); err != nil {
		log.Printf("%s: write output: %v", label, err)
	}
}

// LogFile is the hook log's name in the data directory.
const LogFile = "hook.log"

// maxLog is the size past which the hook log is moved to hook.log.1.
const maxLog = 1 << 20

// Logger appends lines to the hook log. A nil Logger, or one whose
// directory does not exist (skein is not initialized), logs nothing, and
// failing to log is ignored: logging must never break a hook.
type Logger struct {
	Path string
	// Now is time.Now, replaced in tests.
	Now func() time.Time
	mu  sync.Mutex
}

// NewLogger returns a logger writing to hook.log in home.
func NewLogger(home string) *Logger {
	return &Logger{Path: filepath.Join(home, LogFile), Now: time.Now}
}

// Printf logs one line, prefixed with the time and process id.
func (l *Logger) Printf(format string, args ...any) {
	if l == nil || l.Path == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := os.Stat(filepath.Dir(l.Path)); err != nil {
		return
	}
	if info, err := os.Stat(l.Path); err == nil && info.Size() > maxLog {
		_ = os.Rename(l.Path, l.Path+".1")
	}
	f, err := os.OpenFile(l.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	msg := strings.TrimRight(fmt.Sprintf(format, args...), "\n")
	_, _ = fmt.Fprintf(f, "%s [%d] %s\n", now().UTC().Format(time.RFC3339), os.Getpid(), msg)
}

// ResolveBinary returns how hooks should invoke skein: bare "skein" when
// lookPath finds it on PATH, else the path of the running executable as
// executable returns it (symbolic links are kept, so a Homebrew or
// go-install link keeps pointing at upgrades), quoted for a shell.
func ResolveBinary(lookPath func(string) (string, error), executable func() (string, error)) (string, error) {
	if _, err := lookPath("skein"); err == nil {
		return "skein", nil
	}
	exe, err := executable()
	if err != nil {
		return "", fmt.Errorf("cannot find the skein executable (%v); pass --binary", err)
	}
	return ShellQuote(filepath.ToSlash(exe)), nil
}

// ShellQuote quotes s for a POSIX shell when it holds anything but
// letters, digits and -_./:@+~=,.
func ShellQuote(s string) string {
	if s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:@+~=,", r))
	}) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Data is the opened data directory live capture works on.
type Data struct {
	Home  string
	Store *store.Store
	Index *index.Index
	// Tasks reads tasks with costs priced leniently: a broken price table
	// never fails a hook (ADR 0015).
	Tasks *task.Service
}

// Capture is live capture (ADR 0017): the handlers of the four normalized
// events. Only what a handler needs is opened: a prompt without a ticket
// key never touches the index.
type Capture struct {
	// Config is the loaded config.toml; its [tickets] prefixes are
	// compiled once into a TicketMatcher.
	Config *config.Config
	// Open opens the data directory and returns it with its closer.
	Open func(context.Context) (*Data, func() error, error)
	// Spawn starts the detached worker that runs Work for in.
	Spawn func(in HookInput) error
	// Log receives what handlers recover from without failing.
	Log *Logger
	// Now is time.Now, replaced in tests; it times the summary debounce
	// and stamps the nudge.
	Now func() time.Time
	// NudgeBudget bounds the nudge on Stop; 0 means NudgeBudget.
	NudgeBudget time.Duration
	// LiveDir is where runtime live-session JSON files are written
	// (ADR 0034); empty disables live state writes.
	LiveDir string
	// PRStatePath is the path of pr.state (pr.StatePath(home)). Used only
	// via os.Stat (zero SQLite opens) to re-check pending auto-detach on an
	// ignored branch after PR state refreshes, without firing on unrelated
	// index writes (ADR 0037).
	PRStatePath string
	// Proc detects the ancestor harness PID/start-time/tty; nil uses
	// live.DetectHarnessProc.
	Proc func() live.ProcInfo
	// Env reads terminal/multiplexer anchors; nil uses live.CaptureEnv.
	Env func() live.EnvAnchors

	once    sync.Once
	tickets *TicketMatcher
}

// Dispatcher routes the normalized events to c's handlers: SessionStart
// resolves and records the session, a prompt updates live state and suggests
// tasks of ticket keys it names, Notification records needs-you state, Stop
// nudges once to attach a substantial unattached session, and Stop and
// SessionEnd hand the transcript to a detached worker.
func (c *Capture) Dispatcher() *Dispatcher {
	d := NewDispatcher()
	d.Handle(EventSessionStart, c.SessionStart)
	d.Handle(EventPrompt, c.Prompt)
	d.Handle(EventHeartbeat, c.Heartbeat)
	d.Handle(EventNotification, c.Notification)
	d.Handle(EventStop, c.Stop)
	d.Handle(EventSessionEnd, c.SessionEnd)
	return d
}

func (c *Capture) procInfo() live.ProcInfo {
	if c.Proc != nil {
		return c.Proc()
	}
	return live.DetectHarnessProc()
}

func (c *Capture) envAnchors() live.EnvAnchors {
	if c.Env != nil {
		return c.Env()
	}
	return live.CaptureEnv()
}

// liveDelta compares the session's current worktree (gitdir) and branch
// against the ones last processed by SessionStart, Prompt, or Stop worker
// (ADR 0037). Comparing gitdir rather than raw cwd ensures subdirectory `cd`
// inside the same worktree stays on the zero-SQLite fast path and never
// overrides an explicit task switch.
type liveDelta struct {
	existed            bool
	cwd                string
	gitDir             string
	branch             string
	resolvedGitDir     string
	resolvedBranch     string
	pendingDetach      bool
	pendingDetachMtime int64
}

func (d liveDelta) moved(prStatePath string) bool {
	if !d.existed {
		return false
	}
	gitDirMoved := d.gitDir != d.resolvedGitDir
	branchMoved := d.branch != "" && d.branch != d.resolvedBranch
	if gitDirMoved || branchMoved {
		return true
	}
	if d.pendingDetach && prStatePath != "" {
		if mtime := fileMtimeUnixNano(prStatePath); mtime != 0 && mtime != d.pendingDetachMtime {
			return true
		}
	}
	return false
}

func fileMtimeUnixNano(path string) int64 {
	if path == "" {
		return 0
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.ModTime().UnixNano()
}

// updateLive updates the runtime live file for in without touching SQLite.
// Failures are logged and never fail the hook.
func (c *Capture) updateLive(in HookInput, fn func(*live.State)) liveDelta {
	if c.LiveDir == "" || in.Harness == "" || in.SessionID == "" {
		return liveDelta{}
	}
	var delta liveDelta
	err := live.Update(c.LiveDir, in.Harness, in.SessionID, func(s *live.State) {
		existed := !s.UpdatedAt.IsZero()
		// Upgrade path for live files written before ResolvedGitDir/ResolvedBranch existed.
		if existed && s.ResolvedGitDir == "" && s.GitDir != "" {
			s.ResolvedGitDir = s.GitDir
			s.ResolvedBranch = s.Branch
		}
		p := c.procInfo()
		if p.PID > 0 {
			s.PID = p.PID
			s.ProcessStartTicks = p.StartTicks
		}
		if p.TTY != "" {
			s.TTY = p.TTY
		}
		env := c.envAnchors()
		if env.TmuxPane != "" {
			s.TmuxPane = env.TmuxPane
		}
		if env.KittyWindowID != "" {
			s.KittyWindowID = env.KittyWindowID
		}
		if env.WeztermPane != "" {
			s.WeztermPane = env.WeztermPane
		}
		if env.TermSessionID != "" {
			s.TermSessionID = env.TermSessionID
		}
		if in.Cwd != "" && in.Cwd != s.Cwd {
			s.Cwd = in.Cwd
			s.GitDir = live.ResolveGitDir(in.Cwd)
			if s.GitDir == "" {
				s.Branch = ""
			}
		} else if s.GitDir == "" && s.Cwd != "" {
			s.GitDir = live.ResolveGitDir(s.Cwd)
		}
		if s.GitDir != "" {
			if b := live.ReadHeadBranch(s.GitDir); b != "" {
				s.Branch = b
			}
		}
		if !existed {
			s.ResolvedGitDir = s.GitDir
			s.ResolvedBranch = s.Branch
		}
		delta = liveDelta{
			existed:            existed,
			cwd:                s.Cwd,
			gitDir:             s.GitDir,
			branch:             s.Branch,
			resolvedGitDir:     s.ResolvedGitDir,
			resolvedBranch:     s.ResolvedBranch,
			pendingDetach:      s.PendingDetach,
			pendingDetachMtime: s.PendingDetachMtime,
		}
		if in.TranscriptPath != "" {
			s.TranscriptPath = in.TranscriptPath
		}
		s.UpdatedAt = c.now().UTC()
		if fn != nil {
			fn(s)
		}
	})
	if err != nil {
		c.Log.Printf("%s %s: live state: %v", in.Harness, in.NativeEvent, err)
	}
	return delta
}

// SessionStart records the thread and resolves its task in-process, as
// `skein resolve` does (thread.seen, and task.created and segment.started
// as needed; nothing twice, so resume, clear and compact add nothing), and
// tells the agent its task and session id. The session id is given even
// when recording fails, so the agent can always name its session.
func (c *Capture) SessionStart(ctx context.Context, in HookInput) (HookOutput, error) {
	if in.SessionID == "" {
		return HookOutput{}, errors.New("no session id in the hook input")
	}
	report, err := c.resolve(ctx, in)
	if err != nil {
		c.Log.Printf("%s %s: %v", in.Harness, in.NativeEvent, err)
	}
	c.updateLive(in, func(s *live.State) {
		s.State = live.StateWaiting
		s.Notification = ""
		if report.Repo != "" {
			s.Repo = report.Repo
		}
		if report.Worktree != "" {
			s.Worktree = report.Worktree
		}
		if report.Branch != "" {
			s.Branch = report.Branch
		}
		if report.Source != "" {
			s.ResolveSource = string(report.Source)
		}
		if report.Task != nil {
			s.TaskID = report.Task.ID
			s.TaskShortID = report.Task.ShortID
			s.TaskTitle = report.Task.Title
		} else if err == nil {
			s.TaskID, s.TaskShortID, s.TaskTitle = "", "", ""
		}
		s.ResolvedGitDir = s.GitDir
		s.ResolvedBranch = s.Branch
		s.PendingDetach = false
		s.PendingDetachMtime = 0
	})
	return HookOutput{Context: SessionContext(in.SessionID, report)}, nil
}

func (c *Capture) resolve(ctx context.Context, in HookInput) (resolve.Report, error) {
	d, closeData, err := c.Open(ctx)
	if err != nil {
		return resolve.Report{}, err
	}
	defer closeData()
	ri := resolve.Input{
		Harness: in.Harness, Session: in.SessionID, Device: d.Store.Device(),
		Cwd: in.Cwd, Path: in.TranscriptPath, DeferPrimaryBranch: true,
	}
	if t, ok := transcriptsOf[in.Harness]; ok && ri.Path == "" && t.find != nil {
		// The transcript may not exist yet; thread.seen then goes without.
		ri.Path, _ = t.find(in.SessionID)
	}
	res, rec, err := resolve.NewRecorder(d.Store, d.Index, c.Config).Record(ctx, ri)
	if err != nil {
		return resolve.Report{}, err
	}
	return resolve.NewReport(ctx, d.Tasks, d.Index, ri, res, rec)
}

// provenanceNote returns a short resolution provenance label ("via branch wip",
// "via ticket BLA-1", "via worktree wt-1") and whether the binding is weak
// enough to merit a conservative detach hint for the agent (ADR 0037).
func provenanceNote(r resolve.Report) (tag string, weak bool) {
	switch r.Source {
	case resolve.FromTicket:
		if r.Ticket != nil {
			return "via ticket " + r.Ticket.Key, false
		}
		return "via ticket", false
	case resolve.FromPR:
		if r.Branch != "" {
			return "via pr " + r.Branch, false
		}
		return "via pr", false
	case resolve.FromBranch:
		if r.Branch != "" {
			return "via branch " + r.Branch, true
		}
		return "via branch", true
	case resolve.FromWorktree:
		if r.Worktree != "" {
			return "via worktree " + filepath.Base(r.Worktree), false
		}
		return "via worktree", false
	case resolve.FromSession:
		switch r.Via {
		case event.ViaTicket:
			if r.Ticket != nil {
				return "via ticket " + r.Ticket.Key, false
			}
			return "via ticket", false
		case event.ViaPR:
			if r.Branch != "" && !r.BranchIgnored {
				return "via pr " + r.Branch, false
			}
			return "via pr", false
		case event.ViaBranch:
			if r.Branch != "" && !r.BranchIgnored {
				return "via branch " + r.Branch, true
			}
			return "via branch", true
		}
	}
	return "", false
}

// SessionContext is what SessionStart (and mid-session attach) shows the agent:
// the task's context lines with resolution provenance and the session id, or a
// line saying the session is on no task.
func SessionContext(session string, r resolve.Report) string {
	if r.Context == "" {
		return "[skein] No task for this session yet (session:" + session + ")"
	}
	ctx := r.Context
	tag, weak := provenanceNote(r)
	if tag != "" {
		first, rest, hasRest := strings.Cut(ctx, "\n")
		first += " · " + tag
		if hasRest {
			ctx = first + "\n" + rest
		} else {
			ctx = first
		}
	}
	if weak {
		ctx += "\n        if this session is unrelated, call skein detach"
	}
	return ctx + "\n        session:" + session
}

// SwitchContext is what Prompt shows the agent when a mid-session move switches
// the session from prevTitle onto a new direct-anchor task in r.
func SwitchContext(session string, r resolve.Report, prevTitle string) string {
	if r.Task == nil {
		return ""
	}
	parts := []string{fmt.Sprintf(`[skein] Switched to %q (%s)`, r.Task.Title, r.Task.ShortID)}
	if tag, _ := provenanceNote(r); tag != "" {
		parts = append(parts, tag)
	}
	line := strings.Join(parts, " · ")
	if prevTitle != "" {
		line += fmt.Sprintf(" (from %q)", prevTitle)
	}
	return line + "\n        session:" + session
}

// matcher returns the compiled ticket key matcher.
func (c *Capture) matcher() *TicketMatcher {
	c.once.Do(func() {
		var prefixes map[string]string
		if c.Config != nil {
			prefixes = c.Config.Tickets.Prefixes
		}
		c.tickets = NewTicketMatcher(prefixes)
	})
	return c.tickets
}

// Prompt updates live state, follows any mid-session cwd/branch move (including
// auto-detaching an in-review/done task on an ignored branch), and suggests the
// open task of any configured ticket key the prompt names. When neither cwd nor
// .git/HEAD changed and no ticket key is present, it returns without opening
// SQLite or spawning git (ADR 0037).
func (c *Capture) Prompt(ctx context.Context, in HookInput) (HookOutput, error) {
	var delta liveDelta
	if in.SessionID != "" {
		delta = c.updateLive(in, func(s *live.State) {
			s.State = live.StateWorking
			s.Notification = ""
			if sn := live.RedactedSnippet(in.Prompt, live.MaxPromptSnippetRunes); sn != "" {
				s.LastPrompt = sn
			}
		})
	}
	moved := delta.moved(c.PRStatePath)
	keys := c.matcher().ExtractTicketKeys(in.Prompt)
	if (!moved && len(keys) == 0) || in.SessionID == "" {
		return HookOutput{}, nil
	}
	d, closeData, err := c.Open(ctx)
	if err != nil {
		return HookOutput{}, err
	}
	defer closeData()
	if _, err := d.Index.Sync(ctx, d.Store); err != nil {
		return HookOutput{}, err
	}
	var parts []string
	if moved {
		if notice := c.followPromptMove(ctx, d, in, delta); notice != "" {
			parts = append(parts, notice)
		}
	}
	if len(keys) > 0 {
		sug, err := c.promptTicketSuggestions(ctx, d, in, keys)
		if err != nil {
			return HookOutput{}, err
		}
		if sug != "" {
			parts = append(parts, sug)
		}
	}
	if len(parts) == 0 {
		return HookOutput{}, nil
	}
	return HookOutput{Context: strings.Join(parts, "\n")}, nil
}

func (c *Capture) promptTicketSuggestions(ctx context.Context, d *Data, in HookInput, keys []TicketKey) (string, error) {
	cur, on, err := d.Index.SessionCurrentTask(ctx, in.Harness, in.SessionID)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, k := range keys {
		found, err := d.Index.TasksByTicketKey(ctx, k.Provider, k.Key)
		if err != nil {
			return "", err
		}
		var open *index.Candidate
		for i := range found {
			if !found[i].Closed {
				open = &found[i]
				break
			}
		}
		switch {
		case open == nil:
			lines = append(lines, "[skein] "+k.Key+" has no open task yet")
		case on && open.ID == cur.ID:
		default:
			t, err := d.Tasks.Resolve(ctx, open.ID)
			if err != nil {
				return "", err
			}
			lines = append(lines, `[skein] `+k.Key+` is task "`+t.Title+`" (`+t.ShortID+`)`)
		}
	}
	if len(lines) == 0 {
		return "", nil
	}
	where := "this session is on no task"
	if on {
		where = `this session is on "` + cur.Title + `"`
	}
	lines = append(lines, "        "+where+"; if the work moves there, switch this session (session:"+in.SessionID+")")
	return strings.Join(lines, "\n"), nil
}

// followPromptMove handles a mid-session cwd or branch move detected on
// UserPromptSubmit: auto-detaches an in-review/done task on an ignored branch,
// or resolves/records a move into a linked worktree, bound branch, or ticket
// branch.
func (c *Capture) followPromptMove(ctx context.Context, d *Data, in HookInput, delta liveDelta) string {
	cwd := in.Cwd
	if cwd == "" {
		cwd = delta.cwd
	}
	if cwd == "" {
		return ""
	}
	cfg := c.Config
	if cfg == nil {
		cfg = &config.Config{}
	}
	st, err := d.Index.SessionState(ctx, in.Harness, in.SessionID)
	if err != nil {
		c.Log.Printf("%s %s: move session state: %v", in.Harness, in.NativeEvent, err)
		return ""
	}

	// Auto-detach when an in-review or done task sits on main / an ignored
	// branch at the next user prompt (never on detached HEAD or active tasks).
	branch := delta.branch
	isDetachedHead := branch == "" || branch == "HEAD"
	onIgnoredBranch := !isDetachedHead && config.BranchIgnored(branch, cfg.Resolve.IgnoredBranches())
	if st.HasTask && onIgnoredBranch {
		taskState, err := d.Index.TaskState(ctx, st.Task.ID)
		if err != nil {
			c.Log.Printf("%s %s: move task state: %v", in.Harness, in.NativeEvent, err)
			return ""
		}
		if taskState == index.StateInReview || taskState == index.StateDone {
			// Detach BEFORE recording updated thread.seen so Resolver exits at
			// Step 1 (Detached -> Unattached) and can never bind a spurious new
			// segment (e.g. if st.Task was closed and another task is open in
			// this worktree).
			det, err := d.Tasks.DetachThread(ctx, task.ThreadRef{Harness: in.Harness, Session: in.SessionID})
			if err != nil {
				c.Log.Printf("%s %s: auto-detach: %v", in.Harness, in.NativeEvent, err)
				return ""
			}
			ri := resolve.Input{
				Harness: in.Harness, Session: in.SessionID, Device: d.Store.Device(),
				Cwd: cwd, Path: in.TranscriptPath,
			}
			_, _, _ = resolve.NewRecorder(d.Store, d.Index, cfg).Record(ctx, ri)

			c.updateLive(in, func(s *live.State) {
				s.TaskID, s.TaskShortID, s.TaskTitle, s.ResolveSource = "", "", "", ""
				s.ResolvedGitDir = delta.gitDir
				s.ResolvedBranch = branch
				s.PendingDetach = false
				s.PendingDetachMtime = 0
			})
			if !det.Detached {
				return ""
			}
			title := st.Task.Title
			shortID := st.Task.ID
			if det.Previous != nil {
				title = det.Previous.Title
				shortID = det.Previous.ShortID
			}
			return fmt.Sprintf("[skein] Detached from %q (%s, %s) on %s (session:%s)", title, shortID, taskState, branch, in.SessionID)
		}
	}

	th, seen, err := d.Index.Thread(ctx, in.Harness, in.SessionID)
	if err != nil {
		c.Log.Printf("%s %s: move thread: %v", in.Harness, in.NativeEvent, err)
		return ""
	}
	if seen && th.Dismissed {
		c.updateLive(in, func(s *live.State) {
			s.ResolvedGitDir = delta.gitDir
			s.ResolvedBranch = branch
			s.PendingDetach = false
			s.PendingDetachMtime = 0
		})
		return ""
	}

	prevTaskID := ""
	prevTaskTitle := ""
	if st.HasTask {
		prevTaskID = st.Task.ID
		prevTaskTitle = st.Task.Title
	}
	ri := resolve.Input{
		Harness:     in.Harness,
		Session:     in.SessionID,
		Device:      d.Store.Device(),
		Cwd:         cwd,
		Path:        in.TranscriptPath,
		Retroactive: true,
		FollowMove:  true,
	}
	res, rec, err := resolve.NewRecorder(d.Store, d.Index, cfg).Record(ctx, ri)
	if err != nil {
		c.Log.Printf("%s %s: follow move: %v", in.Harness, in.NativeEvent, err)
		return ""
	}
	report, err := resolve.NewReport(ctx, d.Tasks, d.Index, ri, res, rec)
	if err != nil {
		c.Log.Printf("%s %s: follow move report: %v", in.Harness, in.NativeEvent, err)
		return ""
	}
	// If the session stays on an active task while sitting on an ignored branch,
	// record the current pr.state mtime so a later PR refresh (marking the task
	// in review or done) triggers an auto-detach check on the next prompt while
	// unrelated index writes (e.g. Stop worker usage) stay on the zero-SQLite
	// fast path.
	keepPendingDetach := report.Task != nil && onIgnoredBranch
	pendingMtime := int64(0)
	if keepPendingDetach {
		pendingMtime = fileMtimeUnixNano(c.PRStatePath)
	}
	c.updateLive(in, func(s *live.State) {
		if report.Repo != "" {
			s.Repo = report.Repo
		}
		if report.Worktree != "" {
			s.Worktree = report.Worktree
		}
		if report.Source != "" {
			s.ResolveSource = string(report.Source)
		}
		if report.Task != nil {
			s.TaskID = report.Task.ID
			s.TaskShortID = report.Task.ShortID
			s.TaskTitle = report.Task.Title
		} else {
			s.TaskID, s.TaskShortID, s.TaskTitle = "", "", ""
		}
		s.ResolvedGitDir = delta.gitDir
		s.ResolvedBranch = branch
		s.PendingDetach = keepPendingDetach
		s.PendingDetachMtime = pendingMtime
	})
	if !rec.SegmentStarted || report.Task == nil {
		return ""
	}
	if prevTaskID != "" && prevTaskID != report.Task.ID {
		return SwitchContext(in.SessionID, report, prevTaskTitle)
	}
	return SessionContext(in.SessionID, report)
}

// Heartbeat refreshes live working state (UpdatedAt) on mid-turn follow-up
// model calls (e.g. agy PreInvocation with invocationNum > 0) without
// opening SQLite, overwriting LastPrompt, or re-running move/ticket checks.
func (c *Capture) Heartbeat(_ context.Context, in HookInput) (HookOutput, error) {
	if in.SessionID == "" {
		return HookOutput{}, nil
	}
	c.updateLive(in, func(s *live.State) {
		s.State = live.StateWorking
		s.Notification = ""
	})
	return HookOutput{}, nil
}

// Notification updates live state when the harness asks for user attention
// (e.g. permission_prompt or elicitation_dialog), without opening SQLite.
func (c *Capture) Notification(_ context.Context, in HookInput) (HookOutput, error) {
	if in.SessionID == "" {
		return HookOutput{}, nil
	}
	c.updateLive(in, func(s *live.State) {
		s.Notification = in.NotificationType
		switch in.NotificationType {
		case "permission_prompt", "elicitation_dialog", "":
			s.State = live.StateNeedsYou
		case "idle_prompt":
			s.State = live.StateWaiting
		default:
			// Informational notifications (e.g. auth_success) leave state as-is.
		}
	})
	return HookOutput{}, nil
}

// SessionEnd marks the live session ended and hands the transcript to a
// detached worker.
func (c *Capture) SessionEnd(ctx context.Context, in HookInput) (HookOutput, error) {
	if in.SessionID != "" {
		c.updateLive(in, func(s *live.State) {
			s.State = live.StateEnded
			s.Notification = ""
		})
	}
	return c.Detach(ctx, in)
}

// Detach hands in to a detached worker, so Stop and SessionEnd return at
// once and the transcript is parsed after the hook has exited. Without a
// transcript path, the worker looks the transcript up by session id where
// the harness allows it (Codex).
func (c *Capture) Detach(_ context.Context, in HookInput) (HookOutput, error) {
	if !canFindTranscript(in) {
		return HookOutput{}, nil
	}
	return HookOutput{}, c.Spawn(in)
}

// Work is the detached worker of Stop and SessionEnd: it records the
// session's usage from its transcript (RecordUsage), with its handoff
// summary unless [summary] mode is off (ADR 0020). After Stop, a
// heuristic summary is written at most once a minute; SessionEnd writes
// it whenever it changed, and with mode "llm" asks the LLM for it first,
// falling back to the heuristic (ADR 0029); Stop never calls the LLM.
// The summary's text and the digest are never logged.
func (c *Capture) Work(ctx context.Context, in HookInput) (UsageResult, error) {
	if err := settle(ctx, in.Harness); err != nil {
		return UsageResult{}, err
	}
	d, closeData, err := c.Open(ctx)
	if err != nil {
		return UsageResult{}, err
	}
	defer closeData()
	if in.SessionID != "" && in.Event == EventStop {
		c.followStopMove(ctx, d, in)
	}
	trigger := summary.Stop
	if in.Event == EventSessionEnd {
		trigger = summary.End
	}
	var cfg config.Summary
	indexPrompts := true
	if c.Config != nil {
		cfg = c.Config.Summary
		indexPrompts = c.Config.Index.IndexPromptsEnabled()
	}
	p := summary.New(cfg, c.Log.Printf)
	p.Now = c.Now
	decide, prepare := p.Funcs(trigger)
	return recordUsage(ctx, d, in, decide, prepare, indexPrompts)
}

// followStopMove resolves a session at Stop before recording usage: it binds a
// deferred primary-checkout branch or an untasked session that entered a
// worktree/branch, and follows mid-session moves onto a new direct anchor
// (Task A -> Task B). Auto-detach of in-review/done tasks on ignored branches
// is left to the next UserPromptSubmit so the turn that finished the work keeps
// its usage and the agent sees the 1-line detach notice.
func (c *Capture) followStopMove(ctx context.Context, d *Data, in HookInput) {
	if _, err := d.Index.Sync(ctx, d.Store); err != nil {
		c.Log.Printf("%s %s: stop move sync: %v", in.Harness, in.NativeEvent, err)
		return
	}
	st, err := d.Index.SessionState(ctx, in.Harness, in.SessionID)
	if err != nil {
		return
	}
	th, seen, err := d.Index.Thread(ctx, in.Harness, in.SessionID)
	if err != nil || (seen && th.Dismissed) {
		return
	}
	cwd := in.Cwd
	if cwd == "" && seen {
		cwd = th.Cwd
	}
	if cwd == "" {
		return
	}
	gitDir := live.ResolveGitDir(cwd)
	curBranch := live.ReadHeadBranch(gitDir)
	curBranchForThread := curBranch
	if curBranchForThread == "HEAD" {
		curBranchForThread = ""
	}
	prevGitDir := ""
	if seen {
		prevGitDir = live.ResolveGitDir(th.Cwd)
	}
	moved := seen && (gitDir != prevGitDir || curBranchForThread != th.Branch)
	if (st.HasTask || st.Detached) && !moved {
		return
	}
	cfg := c.Config
	if cfg == nil {
		cfg = &config.Config{}
	}
	ri := resolve.Input{
		Harness:     in.Harness,
		Session:     in.SessionID,
		Device:      d.Store.Device(),
		Cwd:         cwd,
		Path:        in.TranscriptPath,
		Retroactive: true,
		FollowMove:  true,
	}
	res, rec, err := resolve.NewRecorder(d.Store, d.Index, cfg).Record(ctx, ri)
	if err != nil {
		c.Log.Printf("%s %s: stop move resolve: %v", in.Harness, in.NativeEvent, err)
		return
	}
	if c.LiveDir == "" {
		return
	}
	// If the session is on a task and moved onto an ignored branch (not detached
	// HEAD), leave ResolvedBranch unchanged so the next UserPromptSubmit detects
	// the move and auto-detaches if the task is in review or done.
	pendingAutoDetach := st.HasTask && !rec.SegmentStarted && curBranch != "" && curBranch != "HEAD" &&
		config.BranchIgnored(curBranch, cfg.Resolve.IgnoredBranches())
	shortID := ""
	if rec.SegmentStarted && res.Task != nil {
		if t, err := d.Tasks.Resolve(ctx, res.Task.ID); err == nil {
			shortID = t.ShortID
		}
	}
	c.updateLive(in, func(s *live.State) {
		if res.Git != nil {
			if res.Git.Repo != "" {
				s.Repo = res.Git.Repo
			}
			if res.Git.Worktree != "" {
				s.Worktree = res.Git.Worktree
			}
		}
		if rec.SegmentStarted && res.Task != nil {
			s.TaskID = res.Task.ID
			s.TaskShortID = shortID
			s.TaskTitle = res.Task.Title
			s.ResolveSource = string(res.Source)
		}
		if !pendingAutoDetach {
			s.ResolvedGitDir = gitDir
			s.ResolvedBranch = curBranch
		}
	})
}

// WorkerBudget bounds a detached worker. Nobody waits for it, but a stuck
// worker must not hold the store lock forever.
const WorkerBudget = 2 * time.Minute

// workerPayload is the part of a HookInput a worker gets: never the
// prompt or the raw input.
type workerPayload struct {
	Harness        string `json:"harness"`
	Event          string `json:"event"`
	NativeEvent    string `json:"native_event"`
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	Reason         string `json:"reason,omitempty"`
}

// EncodePayload renders in for a worker's --payload-b64, leaving out the
// prompt and the raw input.
func EncodePayload(in HookInput) string {
	b, _ := json.Marshal(workerPayload{
		Harness: in.Harness, Event: in.Event, NativeEvent: in.NativeEvent, SessionID: in.SessionID,
		TranscriptPath: in.TranscriptPath, Cwd: in.Cwd, Reason: in.Reason,
	})
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodePayload reads a worker's --payload-b64.
func DecodePayload(s string) (HookInput, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return HookInput{}, fmt.Errorf("worker payload: %w", err)
	}
	var p workerPayload
	if err := json.Unmarshal(b, &p); err != nil {
		return HookInput{}, fmt.Errorf("worker payload: %w", err)
	}
	return HookInput{
		Harness: p.Harness, Event: p.Event, NativeEvent: p.NativeEvent, SessionID: p.SessionID,
		TranscriptPath: p.TranscriptPath, Cwd: p.Cwd, Reason: p.Reason,
	}, nil
}
