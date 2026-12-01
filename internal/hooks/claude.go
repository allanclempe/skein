package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

// claudeEvent is one Claude Code event skein hooks into.
type claudeEvent struct {
	// native is Claude Code's name of the event, arg the one hook commands
	// use (`skein hook claude session-start`), event the normalized one.
	native, arg, event string
	// timeout is the settings' timeout in seconds, the most Claude Code
	// waits: well above Budget, which bounds the hook itself.
	timeout int
}

// claudeEvents are the events install adds, in order. SessionEnd keeps a
// short timeout: Claude Code waits for it while exiting.
var claudeEvents = []claudeEvent{
	{"SessionStart", "session-start", EventSessionStart, 10},
	{"UserPromptSubmit", "user-prompt", EventPrompt, 10},
	{"Stop", "stop", EventStop, 10},
	{"SessionEnd", "session-end", EventSessionEnd, 5},
}

// Name implements Harness.
func (Claude) Name() string { return "claude" }

// Normalize implements Harness. It takes the event as Claude Code names it
// (SessionStart) or as hook commands do (session-start).
func (Claude) Normalize(native string) string {
	if e, ok := claudeEventOf(native); ok {
		return e.event
	}
	return ""
}

// claudeEventOf finds the event named name, natively or as an argument.
func claudeEventOf(name string) (claudeEvent, bool) {
	for _, e := range claudeEvents {
		if e.native == name || e.arg == name {
			return e, true
		}
	}
	return claudeEvent{}, false
}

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

// claudeCommand matches the commands of skein's Claude Code hooks: a
// binary followed by `hook claude`, whatever the binary's path.
var claudeCommand = regexp.MustCompile(`\S\s+hook\s+claude(\s|$)`)

// IsSkeinCommand reports whether command runs one of skein's Claude Code
// hooks.
func (Claude) IsSkeinCommand(command string) bool { return claudeCommand.MatchString(command) }

// Command returns the hook command of a native event for binary, which
// names the event as an argument (session-start).
func (Claude) Command(binary, native string) string {
	if e, ok := claudeEventOf(native); ok {
		native = e.arg
	}
	return binary + " hook claude " + native
}

// Install implements Harness. A skein hook already in an event is updated
// in place, and any further one removed, so running it again changes
// nothing; new hooks go in a group of their own, without a matcher.
func (c Claude) Install(o InstallOptions) (Change, error) {
	if o.Binary == "" {
		return Change{}, errors.New("install needs the skein binary")
	}
	return c.patch(o, func(hooks *Object) ([]EventChange, bool, error) {
		var (
			changes []EventChange
			changed bool
		)
		for _, e := range claudeEvents {
			cmd := c.Command(o.Binary, e.native)
			action, err := c.upsert(hooks, e.native, cmd, e.timeout)
			if err != nil {
				return nil, false, err
			}
			changes = append(changes, EventChange{Event: e.native, Action: action, Command: cmd})
			changed = changed || action != ActionUnchanged
		}
		return changes, changed, nil
	})
}

// Uninstall implements Harness. It removes skein's hooks from every event,
// then the groups, events and hooks object it left empty.
func (c Claude) Uninstall(o InstallOptions) (Change, error) {
	return c.patch(o, func(hooks *Object) ([]EventChange, bool, error) {
		removed := map[string]bool{}
		for _, ev := range hooks.Keys() {
			n, err := c.remove(hooks, ev, -1)
			if err != nil {
				return nil, false, err
			}
			removed[ev] = n > 0
		}
		var changes []EventChange
		seen := map[string]bool{}
		for _, e := range claudeEvents {
			seen[e.native] = true
			action := ActionAbsent
			if removed[e.native] {
				action = ActionRemoved
			}
			changes = append(changes, EventChange{Event: e.native, Action: action})
		}
		changed := false
		for _, ev := range slices.Sorted(maps.Keys(removed)) {
			if removed[ev] {
				changed = true
				if !seen[ev] {
					changes = append(changes, EventChange{Event: ev, Action: ActionRemoved})
				}
			}
		}
		return changes, changed, nil
	})
}

// Status implements Harness.
func (c Claude) Status(o InstallOptions) (Status, error) {
	path, err := c.SettingsPath(o.Scope, o.ProjectDir)
	if err != nil {
		return Status{}, err
	}
	st := Status{Harness: c.Name(), Scope: scopeOrUser(o.Scope), Path: path}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		st.Exists = true
	case errors.Is(err, fs.ErrNotExist):
	default:
		return st, err
	}
	root, err := ParseObject(data)
	if err != nil {
		return st, fmt.Errorf("%s is not valid JSON: %v", path, err)
	}
	hooks, _ := root.vals["hooks"].(*Object)
	for _, e := range claudeEvents {
		es := EventStatus{Event: e.native, Commands: []string{}}
		if hooks != nil {
			for _, h := range c.handlers(hooks, e.native) {
				cmd, _ := h.vals["command"].(string)
				es.Commands = append(es.Commands, cmd)
			}
		}
		es.Installed = len(es.Commands) > 0
		st.Events = append(st.Events, es)
	}
	return st, nil
}

// patch applies edit to the hooks object of the scope's settings file,
// creating the object when needed and dropping it when edit leaves it
// empty.
func (c Claude) patch(o InstallOptions, edit func(*Object) ([]EventChange, bool, error)) (Change, error) {
	path, err := c.SettingsPath(o.Scope, o.ProjectDir)
	if err != nil {
		return Change{}, err
	}
	ch := Change{Harness: c.Name(), Scope: scopeOrUser(o.Scope), Path: path, DryRun: o.DryRun}
	res, err := PatchJSONFile(path, o.DryRun, func(root *Object) (bool, error) {
		v, had := root.Get("hooks")
		hooks, ok := v.(*Object)
		switch {
		case !had:
			hooks = NewObject()
		case !ok:
			return false, fmt.Errorf("%s: \"hooks\" is not an object; fix it by hand, it was left unchanged", path)
		}
		events, changed, err := edit(hooks)
		if err != nil {
			return false, err
		}
		ch.Events = events
		if !changed {
			return false, nil
		}
		if hooks.Len() == 0 {
			root.Delete("hooks")
		} else {
			root.Set("hooks", hooks)
		}
		return true, nil
	})
	if err != nil {
		return ch, err
	}
	ch.Changed = res.Changed
	return ch, nil
}

// groups returns the matcher groups of event, nil when it has none.
func groups(hooks *Object, event string) ([]any, error) {
	v, ok := hooks.Get(event)
	if !ok {
		return nil, nil
	}
	gs, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("hooks.%s is not a list; fix it by hand, it was left unchanged", event)
	}
	return gs, nil
}

// handlers returns skein's command hooks in event, in order.
func (c Claude) handlers(hooks *Object, event string) []*Object {
	gs, _ := groups(hooks, event)
	var out []*Object
	for _, g := range gs {
		group, ok := g.(*Object)
		if !ok {
			continue
		}
		hs, _ := group.vals["hooks"].([]any)
		for _, h := range hs {
			if hook, ok := h.(*Object); ok && c.isSkein(hook) {
				out = append(out, hook)
			}
		}
	}
	return out
}

func (c Claude) isSkein(hook *Object) bool {
	typ, _ := hook.vals["type"].(string)
	cmd, _ := hook.vals["command"].(string)
	return typ == "command" && c.IsSkeinCommand(cmd)
}

// upsert makes event hold exactly one skein hook running command.
func (c Claude) upsert(hooks *Object, event, command string, timeout int) (string, error) {
	if _, err := groups(hooks, event); err != nil {
		return "", err
	}
	found := c.handlers(hooks, event)
	if len(found) == 0 {
		gs, _ := groups(hooks, event)
		hook := NewObject()
		hook.Set("type", "command")
		hook.Set("command", command)
		hook.Set("timeout", json.Number(fmt.Sprint(timeout)))
		group := NewObject()
		group.Set("hooks", []any{hook})
		hooks.Set(event, append(gs, group))
		return ActionAdded, nil
	}
	action := ActionUnchanged
	first := found[0]
	if cur, _ := first.vals["command"].(string); cur != command {
		first.Set("command", command)
		action = ActionUpdated
	}
	if cur, ok := first.vals["timeout"]; !ok || fmt.Sprint(cur) != fmt.Sprint(timeout) {
		first.Set("timeout", json.Number(fmt.Sprint(timeout)))
		action = ActionUpdated
	}
	if len(found) > 1 {
		if _, err := c.remove(hooks, event, 1); err != nil {
			return "", err
		}
		action = ActionUpdated
	}
	return action, nil
}

// remove drops skein's hooks from event after the first keep of them
// (keep < 0 drops them all), then the groups it emptied and the event
// when no group is left. It returns how many it dropped.
func (c Claude) remove(hooks *Object, event string, keep int) (int, error) {
	gs, err := groups(hooks, event)
	if err != nil || gs == nil {
		return 0, err
	}
	seen, dropped := 0, 0
	var kept []any
	for _, g := range gs {
		group, ok := g.(*Object)
		if !ok {
			kept = append(kept, g)
			continue
		}
		hs, ok := group.vals["hooks"].([]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		var keepHooks []any
		for _, h := range hs {
			if hook, ok := h.(*Object); ok && c.isSkein(hook) {
				seen++
				if keep < 0 || seen > keep {
					dropped++
					continue
				}
			}
			keepHooks = append(keepHooks, h)
		}
		if len(keepHooks) == len(hs) {
			kept = append(kept, g)
			continue
		}
		if len(keepHooks) == 0 {
			continue
		}
		group.Set("hooks", keepHooks)
		kept = append(kept, group)
	}
	if dropped == 0 {
		return 0, nil
	}
	if len(kept) == 0 {
		hooks.Delete(event)
	} else {
		hooks.Set(event, kept)
	}
	return dropped, nil
}

// claudeInput is Claude Code's hook input; unknown fields are ignored.
type claudeInput struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	HookEventName  string `json:"hook_event_name"`
	Source         string `json:"source"`
	Prompt         string `json:"prompt"`
	Reason         string `json:"reason"`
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
	if e, ok := claudeEventOf(native); ok {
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

// Encode implements Harness: on the events whose output Claude Code passes
// on to the model, the context as hookSpecificOutput.additionalContext;
// nothing otherwise.
func (Claude) Encode(in HookInput, out HookOutput) []byte {
	if out.Context == "" || (in.Event != EventSessionStart && in.Event != EventPrompt) {
		return nil
	}
	type specific struct {
		HookEventName     string `json:"hookEventName"`
		AdditionalContext string `json:"additionalContext"`
	}
	var native string
	for _, e := range claudeEvents {
		if e.event == in.Event {
			native = e.native
		}
	}
	b, err := json.Marshal(struct {
		HookSpecificOutput specific `json:"hookSpecificOutput"`
	}{specific{native, out.Context}})
	if err != nil {
		return nil
	}
	return append(b, '\n')
}

func scopeOrUser(s Scope) Scope {
	if s == "" {
		return ScopeUser
	}
	return s
}
