package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"github.com/BurntSushi/toml"
)

// Codex is Codex CLI's hooks (ADR 0018). They live in hooks.json files laid
// out like Claude Code's settings, $CODEX_HOME/hooks.json for the user and
// .codex/hooks.json in a trusted project, and receive the same JSON on
// stdin (session_id, transcript_path, which may be null, cwd and
// hook_event_name, plus source, prompt or reason), and SessionStart and
// UserPromptSubmit pass hookSpecificOutput.additionalContext on to the
// model.
//
// Codex runs a hook only once it is trusted: config.toml records, under
// [hooks.state."<hooks.json path>:<event>:<group>:<hook>"], the
// trusted_hash of the hook at that position (and enabled = false for one
// the user turned off). skein never writes config.toml; it only reads it to
// report hooks waiting for review in Codex's /hooks.
type Codex struct{}

func init() { register(Codex{}) }

// codexEvents are the events install adds, in order. SessionEnd's timeout
// is the most Codex allows for it.
var codexEvents = []hookEvent{
	{"SessionStart", "session-start", EventSessionStart, 10},
	{"UserPromptSubmit", "user-prompt", EventPrompt, 10},
	{"Stop", "stop", EventStop, 10},
	{"SessionEnd", "session-end", EventSessionEnd, 3},
}

// codexFile edits Codex's hooks.json files.
var codexFile = hookFile{harness: "codex", events: codexEvents, command: skeinCommand("codex")}

// codexStateEvents are Codex's names of the events in trust keys.
var codexStateEvents = map[string]string{
	"SessionStart":     "session_start",
	"UserPromptSubmit": "user_prompt_submit",
	"Stop":             "stop",
	"SessionEnd":       "session_end",
}

// Name implements Harness.
func (Codex) Name() string { return "codex" }

// Normalize implements Harness. It takes the event as Codex names it
// (SessionStart) or as hook commands do (session-start).
func (Codex) Normalize(native string) string { return codexFile.normalize(native) }

// Scopes implements Harness: Codex has no local hooks file.
func (Codex) Scopes() []Scope { return []Scope{ScopeUser, ScopeProject} }

// Home is $CODEX_HOME, else ~/.codex.
func (Codex) Home() (string, error) {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codex"), nil
}

// Detected implements Harness: Codex is installed when its home exists.
func (c Codex) Detected() bool {
	dir, err := c.Home()
	if err != nil {
		return false
	}
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}

// HooksPath returns the hooks file of scope: hooks.json in Home for
// ScopeUser, .codex/hooks.json in the project for ScopeProject.
func (c Codex) HooksPath(scope Scope, projectDir string) (string, error) {
	switch scope {
	case "", ScopeUser:
		dir, err := c.Home()
		if err != nil {
			return "", err
		}
		return filepath.Join(dir, "hooks.json"), nil
	case ScopeProject:
		if projectDir == "" {
			return "", fmt.Errorf("the %s scope needs a project directory", scope)
		}
		return filepath.Join(projectDir, ".codex", "hooks.json"), nil
	case ScopeLocal:
		return "", errors.New("codex has no local scope: use --scope user or project")
	}
	return "", fmt.Errorf("unknown scope %q", scope)
}

// IsSkeinCommand reports whether command runs one of skein's Codex hooks:
// a binary followed by `hook codex`, whatever the binary's path.
func (Codex) IsSkeinCommand(command string) bool { return codexFile.command.MatchString(command) }

// Command returns the hook command of a native event for binary.
func (Codex) Command(binary, native string) string { return codexFile.commandFor(binary, native) }

// Install implements Harness, as Claude's does: an existing skein hook is
// updated where it is and new ones are appended after the event's other
// groups, so no hook the user trusted changes position, which would void
// its trust. It warns when Codex will not run the hooks yet.
func (c Codex) Install(o InstallOptions) (Change, error) {
	path, err := c.HooksPath(o.Scope, o.ProjectDir)
	if err != nil {
		return Change{}, err
	}
	ch, err := codexFile.install(path, o)
	if err != nil {
		return ch, err
	}
	cfg, err := c.readConfig()
	if err != nil {
		ch.Warnings = append(ch.Warnings, err.Error())
	}
	ch.Warnings = append(ch.Warnings, cfg.warnings(o)...)
	if ch.Changed {
		ch.Warnings = append(ch.Warnings, "Codex runs new or changed hooks only once trusted: review them with /hooks in Codex")
	}
	return ch, nil
}

// Uninstall implements Harness. Groups after a removed one move up, and
// Codex asks to review again any hook of the user's among them.
func (c Codex) Uninstall(o InstallOptions) (Change, error) {
	path, err := c.HooksPath(o.Scope, o.ProjectDir)
	if err != nil {
		return Change{}, err
	}
	return codexFile.uninstall(path, o)
}

// Status implements Harness. Each installed event's State says whether
// Codex will run skein's hook: trusted, disabled, or review pending (no
// trust recorded for its position). A recorded trust is not checked against
// the hook's hash, which Codex computes; Install warns after any change.
func (c Codex) Status(o InstallOptions) (Status, error) {
	path, err := c.HooksPath(o.Scope, o.ProjectDir)
	if err != nil {
		return Status{}, err
	}
	st, found, err := codexFile.status(path, o.Scope)
	if err != nil {
		return st, err
	}
	cfg, err := c.readConfig()
	if err != nil {
		st.Warnings = append(st.Warnings, err.Error())
	}
	if st.Exists {
		st.Warnings = append(st.Warnings, cfg.warnings(o)...)
	}
	key := path
	if abs, err := filepath.Abs(path); err == nil {
		key = abs
	}
	for i, es := range st.Events {
		if !es.Installed {
			continue
		}
		h := found[es.Event][0]
		st.Events[i].State = cfg.trust(TrustKey(key, es.Event, h.group, h.index))
	}
	return st, nil
}

// Trust states of an installed Codex hook.
const (
	TrustTrusted  = "trusted"
	TrustPending  = "review pending"
	TrustDisabled = "disabled"
)

// TrustKey is Codex's key of the hook at position group, index of event in
// the hooks file at path, under which config.toml records its trust.
func TrustKey(path, native string, group, index int) string {
	ev, ok := codexStateEvents[native]
	if !ok {
		ev = native
	}
	return path + ":" + ev + ":" + strconv.Itoa(group) + ":" + strconv.Itoa(index)
}

// codexConfig is the part of Codex's config.toml skein reads.
type codexConfig struct {
	Features struct {
		Hooks *bool `toml:"hooks"`
		// CodexHooks is the deprecated name of Hooks.
		CodexHooks *bool `toml:"codex_hooks"`
	} `toml:"features"`
	Hooks struct {
		State map[string]struct {
			TrustedHash string `toml:"trusted_hash"`
			Enabled     *bool  `toml:"enabled"`
		} `toml:"state"`
	} `toml:"hooks"`
	Projects map[string]struct {
		TrustLevel string `toml:"trust_level"`
	} `toml:"projects"`
}

// readConfig reads config.toml in Home; a missing file is an empty one.
func (c Codex) readConfig() (codexConfig, error) {
	var cfg codexConfig
	dir, err := c.Home()
	if err != nil {
		return cfg, err
	}
	path := filepath.Join(dir, "config.toml")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return codexConfig{}, fmt.Errorf("cannot read %s to check hook trust: %v", path, err)
	}
	return cfg, nil
}

// hooksEnabled reports whether the hooks feature is on, as it is unless
// features.hooks (or its older name) turns it off.
func (cfg codexConfig) hooksEnabled() bool {
	switch {
	case cfg.Features.Hooks != nil:
		return *cfg.Features.Hooks
	case cfg.Features.CodexHooks != nil:
		return *cfg.Features.CodexHooks
	}
	return true
}

// warnings say why Codex would not run the hooks of o's scope at all.
func (cfg codexConfig) warnings(o InstallOptions) []string {
	var out []string
	if !cfg.hooksEnabled() {
		out = append(out, "hooks are turned off in Codex's config.toml (features.hooks = false); Codex runs none until it is removed or set to true")
	}
	if o.Scope == ScopeProject && cfg.Projects[o.ProjectDir].TrustLevel != "trusted" {
		out = append(out, "Codex loads project hooks only in trusted projects, and "+o.ProjectDir+" is not marked trusted in its config.toml")
	}
	return out
}

// trust is the trust state of the hook at key.
func (cfg codexConfig) trust(key string) string {
	s, ok := cfg.Hooks.State[key]
	switch {
	case ok && s.Enabled != nil && !*s.Enabled:
		return TrustDisabled
	case ok && s.TrustedHash != "":
		return TrustTrusted
	}
	return TrustPending
}

// codexInput is Codex's hook input; unknown fields are ignored and a null
// transcript_path decodes as "".
type codexInput struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	HookEventName  string `json:"hook_event_name"`
	Source         string `json:"source"`
	Prompt         string `json:"prompt"`
	Reason         string `json:"reason"`
}

// Decode implements Harness, as Claude's does.
func (c Codex) Decode(native string, raw []byte) (HookInput, error) {
	var ci codexInput
	if err := json.Unmarshal(raw, &ci); err != nil {
		return HookInput{}, fmt.Errorf("decode Codex hook input: %w", err)
	}
	if native == "" {
		native = ci.HookEventName
	}
	if e, ok := codexFile.eventOf(native); ok {
		native = e.native
	}
	return HookInput{
		Harness:        c.Name(),
		Event:          c.Normalize(native),
		NativeEvent:    native,
		SessionID:      ci.SessionID,
		TranscriptPath: ci.TranscriptPath,
		Cwd:            ci.Cwd,
		Source:         ci.Source,
		Prompt:         ci.Prompt,
		Reason:         ci.Reason,
		Raw:            raw,
	}, nil
}

// Encode implements Harness: the context as
// hookSpecificOutput.additionalContext on SessionStart and
// UserPromptSubmit, nothing otherwise (Stop would need JSON, and empty
// output with exit 0 is success). A system message is dropped: the
// recorded contract does not show Codex rendering one on Stop (ADR 0024).
func (Codex) Encode(in HookInput, out HookOutput) []byte {
	if out.Context == "" || (in.Event != EventSessionStart && in.Event != EventPrompt) {
		return nil
	}
	return additionalContext(codexFile.nativeOf(in.Event), out.Context)
}
