package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
)

// hookEvent is one harness event skein hooks into.
type hookEvent struct {
	// native is the harness's name of the event, arg the one hook commands
	// use (`skein hook claude session-start`), event the normalized one.
	native, arg, event string
	// timeout is the settings' timeout in seconds, the most the harness
	// waits: well above Budget, which bounds the hook itself.
	timeout int
}

// hookFile edits the hooks of a JSON settings file laid out as
//
//	{"hooks": {"<Event>": [{"matcher": "...", "hooks": [{"type": "command", "command": "...", "timeout": <seconds>}]}]}}
//
// which Claude Code's settings.json and Codex's hooks.json share. skein's
// hooks are the command hooks whose command matches command; everything
// else in the file is left as it is.
type hookFile struct {
	harness string
	// events are the events install adds, in order.
	events  []hookEvent
	command *regexp.Regexp
}

// skeinCommand matches the commands of skein's hooks of harness: a binary
// followed by `hook <harness>`, whatever the binary's path.
func skeinCommand(harness string) *regexp.Regexp {
	return regexp.MustCompile(`\S\s+hook\s+` + regexp.QuoteMeta(harness) + `(\s|$)`)
}

// eventOf finds the event named name, natively or as an argument.
func (f hookFile) eventOf(name string) (hookEvent, bool) {
	for _, e := range f.events {
		if e.native == name || e.arg == name {
			return e, true
		}
	}
	return hookEvent{}, false
}

// normalize returns the normalized event of name, "" when unknown.
func (f hookFile) normalize(name string) string {
	if e, ok := f.eventOf(name); ok {
		return e.event
	}
	return ""
}

// nativeOf returns the native name of a normalized event.
func (f hookFile) nativeOf(event string) string {
	for _, e := range f.events {
		if e.event == event {
			return e.native
		}
	}
	return ""
}

// commandFor returns the hook command of an event for binary, which names
// the event as an argument (session-start).
func (f hookFile) commandFor(binary, native string) string {
	if e, ok := f.eventOf(native); ok {
		native = e.arg
	}
	return binary + " hook " + f.harness + " " + native
}

// install adds skein's hooks to the file at path. A skein hook already in
// an event is updated in place, and any further one removed, so running it
// again changes nothing; new hooks go in a group of their own, without a
// matcher, appended after the event's other groups so their positions stay
// as they are.
func (f hookFile) install(path string, o InstallOptions) (Change, error) {
	if o.Binary == "" {
		return Change{}, errors.New("install needs the skein binary")
	}
	return f.patch(path, o, func(hooks *Object) ([]EventChange, bool, error) {
		var (
			changes []EventChange
			changed bool
		)
		for _, e := range f.events {
			cmd := f.commandFor(o.Binary, e.native)
			action, err := f.upsert(hooks, e.native, cmd, e.timeout)
			if err != nil {
				return nil, false, err
			}
			changes = append(changes, EventChange{Event: e.native, Action: action, Command: cmd})
			changed = changed || action != ActionUnchanged
		}
		return changes, changed, nil
	})
}

// uninstall removes skein's hooks from every event of the file at path,
// then the groups, events and hooks object it left empty.
func (f hookFile) uninstall(path string, o InstallOptions) (Change, error) {
	return f.patch(path, o, func(hooks *Object) ([]EventChange, bool, error) {
		removed := map[string]bool{}
		for _, ev := range hooks.Keys() {
			n, err := f.remove(hooks, ev, -1)
			if err != nil {
				return nil, false, err
			}
			removed[ev] = n > 0
		}
		var changes []EventChange
		seen := map[string]bool{}
		for _, e := range f.events {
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

// skeinHook is one of skein's hooks found in a file, with its position.
type skeinHook struct {
	hook *Object
	// group and index are the hook's positions in the event's groups and
	// in its group's hooks.
	group, index int
}

// status reports which of skein's hooks the file at path holds, with the
// positions of each.
func (f hookFile) status(path string, scope Scope) (Status, map[string][]skeinHook, error) {
	st := Status{Harness: f.harness, Scope: scopeOrUser(scope), Path: path}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		st.Exists = true
	case errors.Is(err, fs.ErrNotExist):
	default:
		return st, nil, err
	}
	root, err := ParseObject(data)
	if err != nil {
		return st, nil, fmt.Errorf("%s is not valid JSON: %v", path, err)
	}
	hooks, _ := root.vals["hooks"].(*Object)
	found := map[string][]skeinHook{}
	for _, e := range f.events {
		es := EventStatus{Event: e.native, Commands: []string{}}
		if hooks != nil {
			found[e.native] = f.handlers(hooks, e.native)
			for _, h := range found[e.native] {
				cmd, _ := h.hook.vals["command"].(string)
				es.Commands = append(es.Commands, cmd)
			}
		}
		es.Installed = len(es.Commands) > 0
		st.Events = append(st.Events, es)
	}
	return st, found, nil
}

// patch applies edit to the hooks object of the file at path, creating the
// object when needed and dropping it when edit leaves it empty.
func (f hookFile) patch(path string, o InstallOptions, edit func(*Object) ([]EventChange, bool, error)) (Change, error) {
	ch := Change{Harness: f.harness, Scope: scopeOrUser(o.Scope), Path: path, DryRun: o.DryRun}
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
func (f hookFile) handlers(hooks *Object, event string) []skeinHook {
	gs, _ := groups(hooks, event)
	var out []skeinHook
	for gi, g := range gs {
		group, ok := g.(*Object)
		if !ok {
			continue
		}
		hs, _ := group.vals["hooks"].([]any)
		for hi, h := range hs {
			if hook, ok := h.(*Object); ok && f.isSkein(hook) {
				out = append(out, skeinHook{hook, gi, hi})
			}
		}
	}
	return out
}

func (f hookFile) isSkein(hook *Object) bool {
	typ, _ := hook.vals["type"].(string)
	cmd, _ := hook.vals["command"].(string)
	return typ == "command" && f.command.MatchString(cmd)
}

// upsert makes event hold exactly one skein hook running command.
func (f hookFile) upsert(hooks *Object, event, command string, timeout int) (string, error) {
	gs, err := groups(hooks, event)
	if err != nil {
		return "", err
	}
	found := f.handlers(hooks, event)
	if len(found) == 0 {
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
	first := found[0].hook
	if cur, _ := first.vals["command"].(string); cur != command {
		first.Set("command", command)
		action = ActionUpdated
	}
	if cur, ok := first.vals["timeout"]; !ok || fmt.Sprint(cur) != fmt.Sprint(timeout) {
		first.Set("timeout", json.Number(fmt.Sprint(timeout)))
		action = ActionUpdated
	}
	if len(found) > 1 {
		if _, err := f.remove(hooks, event, 1); err != nil {
			return "", err
		}
		action = ActionUpdated
	}
	return action, nil
}

// remove drops skein's hooks from event after the first keep of them
// (keep < 0 drops them all), then the groups it emptied and the event
// when no group is left. It returns how many it dropped.
func (f hookFile) remove(hooks *Object, event string, keep int) (int, error) {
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
			if hook, ok := h.(*Object); ok && f.isSkein(hook) {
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

// additionalContext renders context as the JSON that passes it on to the
// model on native, hookSpecificOutput.additionalContext, which Claude Code
// and Codex share.
func additionalContext(native, context string) []byte {
	type specific struct {
		HookEventName     string `json:"hookEventName"`
		AdditionalContext string `json:"additionalContext"`
	}
	b, err := json.Marshal(struct {
		HookSpecificOutput specific `json:"hookSpecificOutput"`
	}{specific{native, context}})
	if err != nil {
		return nil
	}
	return append(b, '\n')
}

// systemMessage renders a message for the user as {"systemMessage": ...}.
func systemMessage(msg string) []byte {
	b, err := json.Marshal(struct {
		SystemMessage string `json:"systemMessage"`
	}{msg})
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
