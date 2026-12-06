// Package live tracks running coding-agent sessions on this machine
// using small atomic JSON files in $XDG_RUNTIME_DIR/skein/live (or
// <home>/live when unset), keeping SQLite closed on every hook prompt
// (ADR 0034).
package live

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/allanclempe/skein/internal/redact"
)

// EnvRuntimeDir overrides the runtime directory when set (useful in tests).
const EnvRuntimeDir = "SKEIN_RUNTIME_DIR"

// TurnState is a session's live execution state on this device.
type TurnState string

const (
	// StateWorking means the agent is actively running a turn or writing to
	// its transcript.
	StateWorking TurnState = "working"
	// StateNeedsYou means the agent is blocked waiting on user attention
	// (such as a permission prompt or elicitation dialog).
	StateNeedsYou TurnState = "needs_you"
	// StateWaiting means the harness process is alive and idle at the prompt.
	StateWaiting TurnState = "waiting"
	// StateEnded means the session ended or its harness process is gone.
	StateEnded TurnState = "ended"
)

// ActiveWindow is how recently a transcript write or prompt update keeps a
// live session in StateWorking.
const ActiveWindow = 30 * time.Second

// StaleNoPIDWindow is how long a live file without a PID stays considered
// alive before degrading to StateEnded.
const StaleNoPIDWindow = 10 * time.Minute

// PruneEndedAfter is how long explicitly ended live files are retained
// before Write prunes them from LiveDir (relevant when XDG_RUNTIME_DIR
// is unset and files live under <home>/live).
const PruneEndedAfter = 7 * 24 * time.Hour

// MaxPromptSnippetRunes caps the redacted last-prompt snippet stored in a
// live file.
const MaxPromptSnippetRunes = 120

// State is the runtime metadata written for one (harness, session) on this
// device. It is local-only, never synced, and safe to lose on reboot.
type State struct {
	Harness            string    `json:"harness"`
	Session            string    `json:"session"`
	State              TurnState `json:"state"`
	PID                int       `json:"pid,omitempty"`
	ProcessStartTicks  uint64    `json:"process_start_ticks,omitempty"`
	TTY                string    `json:"tty,omitempty"`
	TmuxPane           string    `json:"tmux_pane,omitempty"`
	KittyWindowID      string    `json:"kitty_window_id,omitempty"`
	WeztermPane        string    `json:"wezterm_pane,omitempty"`
	TermSessionID      string    `json:"term_session_id,omitempty"`
	Cwd                string    `json:"cwd,omitempty"`
	GitDir             string    `json:"git_dir,omitempty"`
	Repo               string    `json:"repo,omitempty"`
	Worktree           string    `json:"worktree,omitempty"`
	Branch             string    `json:"branch,omitempty"`
	ResolvedGitDir     string    `json:"resolved_git_dir,omitempty"`
	ResolvedBranch     string    `json:"resolved_branch,omitempty"`
	PendingDetach      bool      `json:"pending_detach,omitempty"`
	PendingDetachMtime int64     `json:"pending_detach_mtime,omitempty"`
	TranscriptPath     string    `json:"transcript_path,omitempty"`
	TaskID             string    `json:"task_id,omitempty"`
	TaskShortID        string    `json:"task_short_id,omitempty"`
	TaskTitle          string    `json:"task_title,omitempty"`
	ResolveSource      string    `json:"resolve_source,omitempty"`
	LastPrompt         string    `json:"last_prompt,omitempty"`
	Notification       string    `json:"notification,omitempty"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// ProcInfo describes the ancestor harness process and terminal of a hook.
type ProcInfo struct {
	PID        int
	StartTicks uint64
	TTY        string
}

// EnvAnchors holds terminal/multiplexer identifiers inherited by a hook.
type EnvAnchors struct {
	TmuxPane      string
	KittyWindowID string
	WeztermPane   string
	TermSessionID string
}

// CaptureEnv reads terminal/multiplexer anchors from the environment.
func CaptureEnv() EnvAnchors {
	return EnvAnchors{
		TmuxPane:      strings.TrimSpace(os.Getenv("TMUX_PANE")),
		KittyWindowID: strings.TrimSpace(os.Getenv("KITTY_WINDOW_ID")),
		WeztermPane:   strings.TrimSpace(os.Getenv("WEZTERM_PANE")),
		TermSessionID: strings.TrimSpace(os.Getenv("TERM_SESSION_ID")),
	}
}

// Dir returns the directory holding live session JSON files:
// $SKEIN_RUNTIME_DIR/live, else $XDG_RUNTIME_DIR/skein/live (when
// XDG_RUNTIME_DIR exists), else <home>/live.
func Dir(home string) string {
	if env := strings.TrimSpace(os.Getenv(EnvRuntimeDir)); env != "" {
		return filepath.Join(env, "live")
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		if info, err := os.Stat(xdg); err == nil && info.IsDir() {
			return filepath.Join(xdg, "skein", "live")
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, "live")
}

// FilePath returns a safe path inside dir for (harness, session).
func FilePath(dir, harness, session string) string {
	return filepath.Join(dir, safeName(harness)+"-"+safeName(session)+".json")
}

func safeName(s string) string {
	if s == "" {
		return "_"
	}
	clean := true
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			clean = false
			break
		}
	}
	if clean && !strings.HasPrefix(s, ".") && len(s) <= 80 {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return "h" + hex.EncodeToString(sum[:8])
}

// Read loads the live state of (harness, session); ok is false when absent
// or unreadable.
func Read(dir, harness, session string) (State, bool) {
	if dir == "" || harness == "" || session == "" {
		return State{}, false
	}
	return readFile(FilePath(dir, harness, session))
}

func readFile(path string) (State, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return State{}, false
	}
	var s State
	if err := json.Unmarshal(raw, &s); err != nil || s.Harness == "" || s.Session == "" {
		return State{}, false
	}
	return s, true
}

// Write atomically writes s to dir as JSON (mode 0600).
func Write(dir string, s State) error {
	if dir == "" || s.Harness == "" || s.Session == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("live dir: %w", err)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encode live state: %w", err)
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(dir, ".live-*.tmp")
	if err != nil {
		return fmt.Errorf("create live temp: %w", err)
	}
	name := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		os.Remove(name)
		return fmt.Errorf("write live temp: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(name)
		return fmt.Errorf("chmod live temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return fmt.Errorf("close live temp: %w", err)
	}
	if err := os.Rename(name, FilePath(dir, s.Harness, s.Session)); err != nil {
		os.Remove(name)
		return fmt.Errorf("rename live state: %w", err)
	}
	pruneEnded(dir, time.Now().UTC(), PruneEndedAfter)
	return nil
}

// pruneEnded removes explicitly ended runtime files whose UpdatedAt is older
// than maxAge. Errors are ignored because pruning is best-effort housekeeping.
func pruneEnded(dir string, now time.Time, maxAge time.Duration) {
	if maxAge <= 0 {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := now.Add(-maxAge)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var s State
		if json.Unmarshal(data, &s) != nil {
			continue
		}
		if (s.State == StateEnded || DeriveState(s, now, nil) == StateEnded) && !s.UpdatedAt.IsZero() && s.UpdatedAt.Before(cutoff) {
			_ = os.Remove(p)
		}
	}
}

// Update reads any existing state for (harness, session), applies fn, and
// writes the result atomically.
func Update(dir, harness, session string, fn func(*State)) error {
	if dir == "" || harness == "" || session == "" {
		return nil
	}
	s, _ := Read(dir, harness, session)
	s.Harness = harness
	s.Session = session
	fn(&s)
	return Write(dir, s)
}

// List reads every valid live state file in dir. Missing directories return
// nil, nil; corrupt or temporary files are skipped.
func List(dir string) ([]State, error) {
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []State
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if s, ok := readFile(filepath.Join(dir, e.Name())); ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// DeriveState computes the effective TurnState of s at now. alive checks
// whether the recorded harness PID is still running (defaults to IsAlive).
func DeriveState(s State, now time.Time, alive func(pid int, startTicks uint64) bool) TurnState {
	if alive == nil {
		alive = IsAlive
	}
	if s.State == StateEnded {
		return StateEnded
	}
	if s.PID > 0 {
		if !alive(s.PID, s.ProcessStartTicks) {
			return StateEnded
		}
	} else if !s.UpdatedAt.IsZero() && now.Sub(s.UpdatedAt) > StaleNoPIDWindow {
		return StateEnded
	}
	var transcriptMod time.Time
	if s.TranscriptPath != "" {
		if info, err := os.Stat(s.TranscriptPath); err == nil {
			transcriptMod = info.ModTime()
		}
	}
	transcriptRecent := !transcriptMod.IsZero() && now.Sub(transcriptMod) >= 0 && now.Sub(transcriptMod) <= ActiveWindow

	// Require transcript writes to be at least 2s after UpdatedAt so
	// immediate post-hook transcript entries (e.g. stop-hook summaries)
	// do not bounce a Waiting or NeedsYou session back to Working.
	transcriptAfterHook := transcriptRecent && (s.UpdatedAt.IsZero() || transcriptMod.After(s.UpdatedAt.Add(2*time.Second)))

	if s.State == StateNeedsYou {
		// If the transcript was written after the notification fired, the
		// user has unblocked the prompt and the agent is working again.
		if transcriptAfterHook {
			return StateWorking
		}
		return StateNeedsYou
	}
	if s.State == StateWorking {
		if transcriptRecent {
			return StateWorking
		}
		if !s.UpdatedAt.IsZero() {
			if d := now.Sub(s.UpdatedAt); d >= 0 && d <= ActiveWindow {
				return StateWorking
			}
		}
		return StateWaiting
	}
	// For StateWaiting (e.g. after Stop) or unknown states, only flip back to
	// working if the transcript was written meaningfully after UpdatedAt.
	if transcriptAfterHook {
		return StateWorking
	}
	return StateWaiting
}

// FocusHint returns a concise human-readable terminal/pane anchor for a
// live session, such as "tmux %7", "kitty #4", "wezterm #2", or
// "pts/3 · pid 4121".
func FocusHint(s State) string {
	switch {
	case s.TmuxPane != "":
		return "tmux " + s.TmuxPane
	case s.KittyWindowID != "":
		return "kitty #" + s.KittyWindowID
	case s.WeztermPane != "":
		return "wezterm #" + s.WeztermPane
	case s.TTY != "" && s.PID > 0:
		return fmt.Sprintf("%s · pid %d", s.TTY, s.PID)
	case s.TTY != "":
		return s.TTY
	case s.PID > 0:
		return fmt.Sprintf("pid %d", s.PID)
	default:
		return ""
	}
}

// RedactedSnippet redacts credentials on raw text first, collapses
// whitespace to a single line, and caps at maxRunes.
func RedactedSnippet(text string, maxRunes int) string {
	text = strings.TrimSpace(text)
	if text == "" || maxRunes <= 0 {
		return ""
	}
	clean := strings.Join(strings.Fields(redact.Text(text)), " ")
	if utf8.RuneCountInString(clean) <= maxRunes {
		return clean
	}
	r := []rune(clean)[:maxRunes-1]
	cut := string(r)
	if i := strings.LastIndexByte(cut, ' '); i > 0 && utf8.RuneCountInString(cut[:i]) >= maxRunes*2/3 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,;:·…-") + "…"
}

// ResolveGitDir walks up from cwd looking for a .git directory or worktree
// gitdir pointer file without spawning git. Returns "" outside a repo.
func ResolveGitDir(cwd string) string {
	if cwd == "" {
		return ""
	}
	dir := filepath.Clean(cwd)
	for {
		dotGit := filepath.Join(dir, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			if info.IsDir() {
				return dotGit
			}
			// Linked worktree or submodule: .git is a file containing "gitdir: <path>".
			raw, err := os.ReadFile(dotGit)
			if err != nil {
				return ""
			}
			line, _, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
			if target, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:"); ok {
				target = strings.TrimSpace(target)
				if !filepath.IsAbs(target) {
					target = filepath.Join(dir, target)
				}
				return filepath.Clean(target)
			}
			return ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// ReadHeadBranch reads <gitDir>/HEAD directly (one small file read, no git
// subprocess). Returns the branch name for symbolic refs under refs/heads/,
// "HEAD" for a detached HEAD, or "" when unreadable.
func ReadHeadBranch(gitDir string) string {
	if gitDir == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(raw))
	if line == "" {
		return ""
	}
	if ref, ok := strings.CutPrefix(line, "ref:"); ok {
		ref = strings.TrimSpace(ref)
		if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			return branch
		}
		return "HEAD"
	}
	return "HEAD"
}
