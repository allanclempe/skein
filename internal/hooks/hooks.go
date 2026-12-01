// Package hooks is the runtime harness hooks share (ADR 0016): a fail-open
// runner, a dispatcher from normalized events to handlers, detached
// workers, and installers that patch each harness's settings file.
package hooks

import (
	"context"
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
)

// Normalized events, the same for every harness.
const (
	EventSessionStart = "session_start"
	EventPrompt       = "prompt"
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
	// Raw is the harness's input as received.
	Raw json.RawMessage `json:"-"`
}

// HookOutput is what a handler returns to the harness.
type HookOutput struct {
	// Context is text for the agent to see, on the events whose harness
	// passes hook output on as context; "" adds nothing.
	Context string `json:"context,omitempty"`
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
}

// EventStatus is whether skein's hook is installed for one event.
type EventStatus struct {
	Event     string `json:"event"`
	Installed bool   `json:"installed"`
	// Commands are skein's hook commands found for the event; more than
	// one means a duplicate, which install removes.
	Commands []string `json:"commands"`
}

// Status is which of skein's hooks a settings file holds.
type Status struct {
	Harness string        `json:"harness"`
	Scope   Scope         `json:"scope"`
	Path    string        `json:"path"`
	Exists  bool          `json:"exists"`
	Events  []EventStatus `json:"events"`
}

// Harness is one harness's hooks: its installer and its input and output
// formats.
type Harness interface {
	// Name is the harness's name in commands (claude).
	Name() string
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
	case EventSessionEnd:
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
