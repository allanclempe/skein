package hooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Claude is Claude Code's hooks. They live in a settings.json, as
//
//	{"hooks": {"<Event>": [{"matcher": "...", "hooks": [{"type": "command", "command": "...", "timeout": <seconds>}]}]}}
//
// and receive a JSON object on stdin with session_id, transcript_path, cwd
// and hook_event_name, plus source on SessionStart, prompt on
// UserPromptSubmit and reason on SessionEnd. A SessionStart or
// UserPromptSubmit hook that exits 0 passes context to the model in
// hookSpecificOutput.additionalContext of a JSON object on stdout.
type Claude struct{}

func init() { register(Claude{}) }

// claudeEvents are the events install adds, in order. SessionEnd keeps a
// short timeout: Claude Code waits for it while exiting.
var claudeEvents = []hookEvent{
	{"SessionStart", "session-start", EventSessionStart, 10},
	{"UserPromptSubmit", "user-prompt", EventPrompt, 10},
	{"Notification", "notification", EventNotification, 5},
	{"Stop", "stop", EventStop, 10},
	{"SessionEnd", "session-end", EventSessionEnd, 5},
}

// claudeFile edits Claude Code's settings files.
var claudeFile = hookFile{harness: "claude", events: claudeEvents, command: skeinCommand("claude")}

// Name implements Harness.
func (Claude) Name() string { return "claude" }

// Normalize implements Harness. It takes the event as Claude Code names it
// (SessionStart) or as hook commands do (session-start).
func (Claude) Normalize(native string) string { return claudeFile.normalize(native) }

// ConfigDir is $CLAUDE_CONFIG_DIR, else ~/.claude.
func (Claude) ConfigDir() (string, error) {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude"), nil
}

// Detected implements Harness: Claude Code is installed when ConfigDir
// exists.
func (c Claude) Detected() bool {
	dir, err := c.ConfigDir()
	if err != nil {
		return false
	}
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}

// Scopes implements Harness.
func (Claude) Scopes() []Scope { return []Scope{ScopeUser, ScopeProject, ScopeLocal} }

// SettingsPath returns the settings file of scope: settings.json in
// ConfigDir for ScopeUser, .claude/settings.json in the project for
// ScopeProject, and .claude/settings.local.json for ScopeLocal.
func (c Claude) SettingsPath(scope Scope, projectDir string) (string, error) {
	switch scope {
	case "", ScopeUser:
		dir, err := c.ConfigDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(dir, "settings.json"), nil
	case ScopeProject, ScopeLocal:
		if projectDir == "" {
			return "", fmt.Errorf("the %s scope needs a project directory", scope)
		}
		name := "settings.json"
		if scope == ScopeLocal {
			name = "settings.local.json"
		}
		return filepath.Join(projectDir, ".claude", name), nil
	}
	return "", fmt.Errorf("unknown scope %q", scope)
}

// IsSkeinCommand reports whether command runs one of skein's Claude Code
// hooks: a binary followed by `hook claude`, whatever the binary's path.
func (Claude) IsSkeinCommand(command string) bool { return claudeFile.command.MatchString(command) }

// Command returns the hook command of a native event for binary, which
// names the event as an argument (session-start).
func (Claude) Command(binary, native string) string { return claudeFile.commandFor(binary, native) }

// Install implements Harness. A skein hook already in an event is updated
// in place, and any further one removed, so running it again changes
// nothing; new hooks go in a group of their own, without a matcher.
func (c Claude) Install(o InstallOptions) (Change, error) {
	path, err := c.SettingsPath(o.Scope, o.ProjectDir)
	if err != nil {
		return Change{}, err
	}
	return claudeFile.install(path, o)
}

// Uninstall implements Harness. It removes skein's hooks from every event,
// then the groups, events and hooks object it left empty.
func (c Claude) Uninstall(o InstallOptions) (Change, error) {
	path, err := c.SettingsPath(o.Scope, o.ProjectDir)
	if err != nil {
		return Change{}, err
	}
	return claudeFile.uninstall(path, o)
}

// Status implements Harness.
func (c Claude) Status(o InstallOptions) (Status, error) {
	path, err := c.SettingsPath(o.Scope, o.ProjectDir)
	if err != nil {
		return Status{}, err
	}
	st, _, err := claudeFile.status(path, o.Scope)
	return st, err
}

// claudeInput is Claude Code's hook input; unknown fields are ignored.
type claudeInput struct {
	SessionID        string `json:"session_id"`
	TranscriptPath   string `json:"transcript_path"`
	Cwd              string `json:"cwd"`
	HookEventName    string `json:"hook_event_name"`
	Source           string `json:"source"`
	Prompt           string `json:"prompt"`
	Reason           string `json:"reason"`
	NotificationType string `json:"notification_type"`
}

// Decode implements Harness. The event named in the command wins over
// hook_event_name, which only fills it in when the command names none;
// NativeEvent is Claude Code's name either way.
func (c Claude) Decode(native string, raw []byte) (HookInput, error) {
	var ci claudeInput
	if err := json.Unmarshal(raw, &ci); err != nil {
		return HookInput{}, fmt.Errorf("decode Claude Code hook input: %w", err)
	}
	if native == "" {
		native = ci.HookEventName
	}
	if e, ok := claudeFile.eventOf(native); ok {
		native = e.native
	}
	return HookInput{
		Harness:          c.Name(),
		Event:            c.Normalize(native),
		NativeEvent:      native,
		SessionID:        ci.SessionID,
		TranscriptPath:   ci.TranscriptPath,
		Cwd:              ci.Cwd,
		Source:           ci.Source,
		Prompt:           ci.Prompt,
		Reason:           ci.Reason,
		NotificationType: ci.NotificationType,
		Raw:              raw,
	}, nil
}

// Encode implements Harness: on the events whose output Claude Code passes
// on to the model, the context as hookSpecificOutput.additionalContext; on
// Stop, the system message as systemMessage, which Claude Code shows the
// user without blocking the stop or starting another turn; nothing
// otherwise.
func (Claude) Encode(in HookInput, out HookOutput) []byte {
	if in.Event == EventStop {
		if out.SystemMessage == "" {
			return nil
		}
		return systemMessage(out.SystemMessage)
	}
	if out.Context == "" || (in.Event != EventSessionStart && in.Event != EventPrompt) {
		return nil
	}
	return additionalContext(claudeFile.nativeOf(in.Event), out.Context)
}
