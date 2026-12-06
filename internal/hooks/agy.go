package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"

	"github.com/allanclempe/skein/internal/scanner/agy"
)

// Agy is the Antigravity CLI's hooks (ADR 0039). They live in hooks.json
// files keyed by hook name, ~/.gemini/config/hooks.json for the user and
// .agents/hooks.json in a project, as
//
//	{"<name>": {"enabled": true, "<Event>": [{"type": "command", "command": "...", "timeout": <seconds>}]}}
//
// with tool events (PreToolUse, PostToolUse) wrapping handlers in matcher
// groups, which skein does not use. skein's hooks are the entry named
// "skein". A hook receives camelCase JSON on stdin (conversationId,
// transcriptPath, cwd, workspacePaths, lastUserInput, plus invocationNum
// on PreInvocation) and passes context to the model as a system message
// in injectSteps. Writing nothing changes nothing.
type Agy struct{}

func init() { register(Agy{}) }

// agyEntry is the name of skein's entry in a hooks.json.
const agyEntry = "skein"

// agyEvents are the events install adds, in order. agy has no prompt or
// session end event: the first PreInvocation of a turn carries the prompt,
// and every Stop records usage.
var agyEvents = []hookEvent{
	{"SessionStart", "session-start", EventSessionStart, 10},
	{"PreInvocation", "pre-invocation", EventPrompt, 10},
	{"Stop", "stop", EventStop, 10},
}

// agyFile names agy's events and matches skein's commands; agy's file
// layout is not hookFile's, so Agy edits it itself.
var agyFile = hookFile{harness: "agy", events: agyEvents, command: skeinCommand("agy")}

// Name implements Harness.
func (Agy) Name() string { return "agy" }

// Normalize implements Harness. It takes the event as agy names it
// (SessionStart) or as hook commands do (session-start).
func (Agy) Normalize(native string) string { return agyFile.normalize(native) }

// Scopes implements Harness: agy has no local hooks file.
func (Agy) Scopes() []Scope { return []Scope{ScopeUser, ScopeProject} }

// ConfigDir is ~/.gemini/config, which the Antigravity CLI, IDE and app
// share.
func (Agy) ConfigDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "config"), nil
}

// Detected implements Harness: the Antigravity CLI is installed when its
// data directory exists.
func (Agy) Detected() bool {
	dir, err := agy.AppDataDir()
	if err != nil {
		return false
	}
	info, err := os.Stat(dir)
	return err == nil && info.IsDir()
}

// HooksPath returns the hooks file of scope: hooks.json in ConfigDir for
// ScopeUser, .agents/hooks.json in the project for ScopeProject.
func (a Agy) HooksPath(scope Scope, projectDir string) (string, error) {
	switch scope {
	case "", ScopeUser:
		dir, err := a.ConfigDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(dir, "hooks.json"), nil
	case ScopeProject:
		if projectDir == "" {
			return "", fmt.Errorf("the %s scope needs a project directory", scope)
		}
		return filepath.Join(projectDir, ".agents", "hooks.json"), nil
	case ScopeLocal:
		return "", errors.New("agy has no local scope: use --scope user or project")
	}
	return "", fmt.Errorf("unknown scope %q", scope)
}

// IsSkeinCommand reports whether command runs one of skein's agy hooks:
// a binary followed by `hook agy`, whatever the binary's path.
func (Agy) IsSkeinCommand(command string) bool { return agyFile.command.MatchString(command) }

// Command returns the hook command of a native event for binary.
func (Agy) Command(binary, native string) string { return agyFile.commandFor(binary, native) }

// Install implements Harness: each of skein's events in the "skein" entry
// gets exactly one skein handler, after any of the user's, and skein's
// commands found elsewhere are removed, so running it again changes
// nothing. Everything else in the file, the entry's "enabled" and the
// user's handlers in it included, stays as it is.
func (a Agy) Install(o InstallOptions) (Change, error) {
	if o.Binary == "" {
		return Change{}, errors.New("install needs the skein binary")
	}
	path, err := a.HooksPath(o.Scope, o.ProjectDir)
	if err != nil {
		return Change{}, err
	}
	ch := Change{Harness: a.Name(), Scope: scopeOrUser(o.Scope), Path: path, DryRun: o.DryRun}
	res, err := PatchJSONFile(path, o.DryRun, func(root *Object) (bool, error) {
		entry, err := agyEntryOf(root, path)
		if err != nil {
			return false, err
		}
		removed, err := removeAgyCommands(root, path, agyEntry)
		if err != nil {
			return false, err
		}
		changed := removed > 0
		created := entry == nil
		if created {
			entry = NewObject()
		}
		ours := map[string]bool{}
		for _, e := range agyEvents {
			ours[e.native] = true
			cmd := agyFile.commandFor(o.Binary, e.native)
			action := agyAction(entry, e.native, cmd, e.timeout)
			if removed > 0 && action == ActionUnchanged {
				action = ActionUpdated
			}
			ch.Events = append(ch.Events, EventChange{Event: e.native, Action: action, Command: cmd})
			if action == ActionUnchanged {
				continue
			}
			changed = true
			// The user's own handlers of the event stay; skein's are
			// replaced by one, after them.
			var list []any
			if v, ok := entry.Get(e.native); ok {
				l, ok := v.([]any)
				if !ok {
					return false, fmt.Errorf("%s: %s.%s is not a list; fix it by hand, it was left unchanged", path, agyEntry, e.native)
				}
				list, _ = dropAgySkein(l)
			}
			h := NewObject()
			h.Set("type", "command")
			h.Set("command", cmd)
			h.Set("timeout", json.Number(fmt.Sprint(e.timeout)))
			entry.Set(e.native, append(list, h))
		}
		// skein's commands under events it no longer hooks.
		for _, ev := range entry.Keys() {
			l, ok := entry.vals[ev].([]any)
			if ours[ev] || !ok {
				continue
			}
			if kept, n := dropAgySkein(l); n > 0 {
				changed = true
				if len(kept) == 0 {
					entry.Delete(ev)
				} else {
					entry.Set(ev, kept)
				}
			}
		}
		if !changed {
			return false, nil
		}
		if created {
			root.Set(agyEntry, entry)
		}
		return true, nil
	})
	if err != nil {
		return ch, err
	}
	ch.Changed = res.Changed
	if w := agyDisabled(path); w != "" {
		ch.Warnings = append(ch.Warnings, w)
	}
	return ch, nil
}

// Uninstall implements Harness: skein's commands are removed from every
// entry, the "skein" one included, then the events and entries they leave
// empty; the user's handlers stay where they are.
func (a Agy) Uninstall(o InstallOptions) (Change, error) {
	path, err := a.HooksPath(o.Scope, o.ProjectDir)
	if err != nil {
		return Change{}, err
	}
	ch := Change{Harness: a.Name(), Scope: scopeOrUser(o.Scope), Path: path, DryRun: o.DryRun}
	res, err := PatchJSONFile(path, o.DryRun, func(root *Object) (bool, error) {
		before := agyFound(root)
		if _, err := agyEntryOf(root, path); err != nil {
			return false, err
		}
		removed, err := removeAgyCommands(root, path, "")
		if err != nil {
			return false, err
		}
		seen := map[string]bool{}
		for _, e := range agyEvents {
			seen[e.native] = true
			action := ActionAbsent
			if len(before[e.native]) > 0 {
				action = ActionRemoved
			}
			ch.Events = append(ch.Events, EventChange{Event: e.native, Action: action})
		}
		for _, ev := range slices.Sorted(maps.Keys(before)) {
			if !seen[ev] && len(before[ev]) > 0 {
				ch.Events = append(ch.Events, EventChange{Event: ev, Action: ActionRemoved})
			}
		}
		return removed > 0, nil
	})
	if err != nil {
		return ch, err
	}
	ch.Changed = res.Changed
	return ch, nil
}

// Status implements Harness. It warns when the "skein" entry is
// disabled.
func (a Agy) Status(o InstallOptions) (Status, error) {
	path, err := a.HooksPath(o.Scope, o.ProjectDir)
	if err != nil {
		return Status{}, err
	}
	st := Status{Harness: a.Name(), Scope: scopeOrUser(o.Scope), Path: path}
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
	found := agyFound(root)
	for _, e := range agyEvents {
		cmds := found[e.native]
		if cmds == nil {
			cmds = []string{}
		}
		st.Events = append(st.Events, EventStatus{Event: e.native, Installed: len(cmds) > 0, Commands: cmds})
	}
	if w := agyDisabled(path); w != "" {
		st.Warnings = append(st.Warnings, w)
	}
	return st, nil
}

// agyEntryOf returns skein's entry of root, nil when it has none.
func agyEntryOf(root *Object, path string) (*Object, error) {
	v, ok := root.Get(agyEntry)
	if !ok {
		return nil, nil
	}
	entry, ok := v.(*Object)
	if !ok {
		return nil, fmt.Errorf("%s: %q is not an object; fix it by hand, it was left unchanged", path, agyEntry)
	}
	return entry, nil
}

// agyAction is what installing command with timeout on event does to
// entry, skein's entry as it is (nil when absent).
func agyAction(entry *Object, event, command string, timeout int) string {
	if entry == nil {
		return ActionAdded
	}
	v, ok := entry.Get(event)
	if !ok {
		return ActionAdded
	}
	list, ok := v.([]any)
	if !ok {
		return ActionUpdated
	}
	// The user's handlers do not count; skein's must be one, outside any
	// matcher group, exactly as install writes it.
	var flat []*Object
	grouped := 0
	for _, x := range list {
		o, ok := x.(*Object)
		if !ok {
			continue
		}
		if hs, ok := o.vals["hooks"].([]any); ok {
			for _, h := range hs {
				if ho, ok := h.(*Object); ok && isAgySkein(ho) {
					grouped++
				}
			}
			continue
		}
		if isAgySkein(o) {
			flat = append(flat, o)
		}
	}
	switch {
	case len(flat) == 0 && grouped == 0:
		return ActionAdded
	case len(flat) != 1 || grouped > 0:
		return ActionUpdated
	}
	h := flat[0]
	if h.Len() != 3 {
		return ActionUpdated
	}
	typ, _ := h.vals["type"].(string)
	cmd, _ := h.vals["command"].(string)
	if typ != "command" || cmd != command || fmt.Sprint(h.vals["timeout"]) != fmt.Sprint(timeout) {
		return ActionUpdated
	}
	return ActionUnchanged
}

// agyHandlers returns the handlers of an event's list: the list itself,
// or those of its matcher groups.
func agyHandlers(list []any) []*Object {
	var out []*Object
	for _, v := range list {
		o, ok := v.(*Object)
		if !ok {
			continue
		}
		if hs, ok := o.vals["hooks"].([]any); ok {
			for _, h := range hs {
				if ho, ok := h.(*Object); ok {
					out = append(out, ho)
				}
			}
			continue
		}
		out = append(out, o)
	}
	return out
}

// isAgySkein reports whether handler h runs one of skein's agy hooks; a
// handler without a type is a command.
func isAgySkein(h *Object) bool {
	typ, hasType := h.vals["type"].(string)
	cmd, _ := h.vals["command"].(string)
	return (!hasType || typ == "command") && agyFile.command.MatchString(cmd)
}

// agyFound returns skein's commands in every entry of root, by event.
func agyFound(root *Object) map[string][]string {
	out := map[string][]string{}
	for _, name := range root.Keys() {
		entry, ok := root.vals[name].(*Object)
		if !ok {
			continue
		}
		for _, ev := range entry.Keys() {
			list, ok := entry.vals[ev].([]any)
			if !ok {
				continue
			}
			for _, h := range agyHandlers(list) {
				if isAgySkein(h) {
					cmd, _ := h.vals["command"].(string)
					out[ev] = append(out[ev], cmd)
				}
			}
		}
	}
	return out
}

// removeAgyCommands drops skein's handlers from every entry but skip,
// then the groups, events and entries that leaves empty. It returns how
// many it dropped.
func removeAgyCommands(root *Object, path, skip string) (int, error) {
	dropped := 0
	for _, name := range root.Keys() {
		if name == skip {
			continue
		}
		entry, ok := root.vals[name].(*Object)
		if !ok {
			continue
		}
		touched := false
		for _, ev := range entry.Keys() {
			list, ok := entry.vals[ev].([]any)
			if !ok {
				continue
			}
			kept, n := dropAgySkein(list)
			if n == 0 {
				continue
			}
			dropped += n
			touched = true
			if len(kept) == 0 {
				entry.Delete(ev)
			} else {
				entry.Set(ev, kept)
			}
		}
		if touched && !hasAgyEvents(entry) {
			root.Delete(name)
		}
	}
	return dropped, nil
}

// dropAgySkein returns list without skein's handlers, also inside matcher
// groups (a group left empty goes), and how many it dropped.
func dropAgySkein(list []any) ([]any, int) {
	var kept []any
	n := 0
	for _, v := range list {
		o, ok := v.(*Object)
		if !ok {
			kept = append(kept, v)
			continue
		}
		if hs, ok := o.vals["hooks"].([]any); ok {
			var keep []any
			for _, h := range hs {
				if ho, ok := h.(*Object); ok && isAgySkein(ho) {
					n++
					continue
				}
				keep = append(keep, h)
			}
			if len(keep) == 0 && len(hs) > 0 {
				continue
			}
			if len(keep) != len(hs) {
				o.Set("hooks", keep)
			}
			kept = append(kept, o)
			continue
		}
		if isAgySkein(o) {
			n++
			continue
		}
		kept = append(kept, o)
	}
	return kept, n
}

// hasAgyEvents reports whether entry still has an event key.
func hasAgyEvents(entry *Object) bool {
	for _, k := range entry.Keys() {
		if k != "enabled" {
			return true
		}
	}
	return false
}

// agyDisabled warns when skein's entry in the file at path is turned off.
func agyDisabled(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	root, err := ParseObject(data)
	if err != nil {
		return ""
	}
	entry, _ := root.vals[agyEntry].(*Object)
	if entry == nil {
		return ""
	}
	if on, ok := entry.vals["enabled"].(bool); ok && !on {
		return fmt.Sprintf("skein's hooks are turned off in %s (\"enabled\": false); agy runs none of them until it is removed or set to true", path)
	}
	return ""
}

// agyInput is agy's hook input; unknown fields are ignored.
type agyInput struct {
	ConversationID string   `json:"conversationId"`
	TranscriptPath string   `json:"transcriptPath"`
	Cwd            string   `json:"cwd"`
	WorkspacePaths []string `json:"workspacePaths"`
	HookEventName  string   `json:"hookEventName"`
	LastUserInput  string   `json:"lastUserInput"`
	InvocationNum  *int64   `json:"invocationNum"`
}

// Decode implements Harness. PreInvocation runs before every model call;
// only the first of a turn (invocationNum 0) is the prompt, and the others
// decode to no event. cwd, empty without a workspace, falls back to the
// first workspace path.
func (a Agy) Decode(native string, raw []byte) (HookInput, error) {
	var ai agyInput
	if err := json.Unmarshal(raw, &ai); err != nil {
		return HookInput{}, fmt.Errorf("decode agy hook input: %w", err)
	}
	if native == "" {
		native = ai.HookEventName
	}
	if e, ok := agyFile.eventOf(native); ok {
		native = e.native
	}
	in := HookInput{
		Harness:        a.Name(),
		Event:          a.Normalize(native),
		NativeEvent:    native,
		SessionID:      ai.ConversationID,
		TranscriptPath: ai.TranscriptPath,
		Cwd:            ai.Cwd,
		Raw:            raw,
	}
	if in.Cwd == "" {
		for _, w := range ai.WorkspacePaths {
			if p := localPath(w); p != "" {
				in.Cwd = p
				break
			}
		}
	}
	if in.Event == EventPrompt {
		if ai.InvocationNum != nil && *ai.InvocationNum > 0 {
			in.Event = EventHeartbeat
		} else {
			in.Prompt = agy.UserRequest(ai.LastUserInput)
		}
	}
	return in, nil
}

// localPath returns p, or the path of a file:// URI, when absolute.
func localPath(p string) string {
	if u, err := url.Parse(p); err == nil && u.Scheme == "file" {
		p = filepath.FromSlash(u.Path)
	}
	if !filepath.IsAbs(p) {
		return ""
	}
	return p
}

// Encode implements Harness: on SessionStart and the prompt, the context
// as a system message in injectSteps; nothing otherwise. Stop's
// systemMessage is dropped: agy shows a Stop hook's reason only when it
// sends the agent back to work.
func (Agy) Encode(in HookInput, out HookOutput) []byte {
	if out.Context == "" || (in.Event != EventSessionStart && in.Event != EventPrompt) {
		return nil
	}
	type message struct {
		SystemMessage string `json:"systemMessage"`
	}
	type step struct {
		SystemMessage message `json:"systemMessage"`
	}
	b, err := json.Marshal(struct {
		InjectSteps []step `json:"injectSteps"`
	}{[]step{{message{out.Context}}}})
	if err != nil {
		return nil
	}
	return append(b, '\n')
}
