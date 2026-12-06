package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// userSettings isolates the user scope in a temporary CLAUDE_CONFIG_DIR and
// returns its settings.json path.
func userSettings(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "no-codex"))
	path := filepath.Join(dir, "settings.json")
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

const existing = `{
  "model": "opus",
  "hooks": {
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "guard.sh"}]}
    ],
    "Stop": [
      {"hooks": [{"type": "command", "command": "notify-send done"}]}
    ]
  },
  "env": {"A": "1"}
}`

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func actions(ch Change) string {
	var parts []string
	for _, e := range ch.Events {
		parts = append(parts, e.Event+"="+e.Action)
	}
	return strings.Join(parts, " ")
}

func TestClaudeInstall(t *testing.T) {
	path := userSettings(t, existing)
	c := Claude{}
	ch, err := c.Install(InstallOptions{Binary: "skein"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "SessionStart=added UserPromptSubmit=added Notification=added Stop=added SessionEnd=added"; actions(ch) != want || !ch.Changed || ch.Path != path || ch.Scope != ScopeUser {
		t.Errorf("change = %+v, want %s", ch, want)
	}
	root, err := ParseObject([]byte(read(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(root.Keys(), ","); got != "model,hooks,env" {
		t.Errorf("top-level keys = %s", got)
	}
	hooks := root.vals["hooks"].(*Object)
	if got := strings.Join(hooks.Keys(), ","); got != "PreToolUse,Stop,SessionStart,UserPromptSubmit,Notification,SessionEnd" {
		t.Errorf("events = %s", got)
	}
	stop := hooks.vals["Stop"].([]any)
	if len(stop) != 2 {
		t.Fatalf("Stop groups = %d, want the user's and skein's", len(stop))
	}
	if cmd := stop[0].(*Object).vals["hooks"].([]any)[0].(*Object).vals["command"]; cmd != "notify-send done" {
		t.Errorf("user's Stop hook = %v", cmd)
	}
	for _, e := range claudeEvents {
		hs := claudeFile.handlers(hooks, e.native)
		if len(hs) != 1 {
			t.Fatalf("%s: %d skein hooks", e.native, len(hs))
		}
		if got := hs[0].hook.vals["command"]; got != "skein hook claude "+e.arg {
			t.Errorf("%s command = %v", e.native, got)
		}
		if got := hs[0].hook.vals["type"]; got != "command" {
			t.Errorf("%s type = %v", e.native, got)
		}
	}
	if !strings.Contains(read(t, path), `"command": "skein hook claude session-end",`+"\n"+`            "timeout": 5`) {
		t.Errorf("SessionEnd timeout missing:\n%s", read(t, path))
	}

	// Running it again changes nothing, byte for byte.
	before := read(t, path)
	ch, err = c.Install(InstallOptions{Binary: "skein"})
	if err != nil {
		t.Fatal(err)
	}
	if ch.Changed || actions(ch) != "SessionStart=unchanged UserPromptSubmit=unchanged Notification=unchanged Stop=unchanged SessionEnd=unchanged" {
		t.Errorf("rerun = %+v", ch)
	}
	if read(t, path) != before {
		t.Error("rerun rewrote the file")
	}
}

func TestClaudeInstallUpdatesInPlace(t *testing.T) {
	path := userSettings(t, `{"hooks": {"Stop": [
	  {"hooks": [{"type": "command", "command": "/old/skein hook claude Stop", "timeout": 3}, {"type": "command", "command": "mine.sh"}]},
	  {"hooks": [{"type": "command", "command": "skein hook claude Stop"}]},
	  {"matcher": "", "hooks": [{"type": "command", "command": "'/x y/skein' hook claude Stop"}]}
	]}}`)
	c := Claude{}
	ch, err := c.Install(InstallOptions{Binary: "'/new path/skein'"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(actions(ch), "Stop=updated") {
		t.Errorf("change = %s", actions(ch))
	}
	root, _ := ParseObject([]byte(read(t, path)))
	stop := root.vals["hooks"].(*Object).vals["Stop"].([]any)
	if len(stop) != 1 {
		t.Fatalf("Stop groups = %d, want the duplicates' groups dropped", len(stop))
	}
	hs := stop[0].(*Object).vals["hooks"].([]any)
	if len(hs) != 2 {
		t.Fatalf("hooks = %v", hs)
	}
	first := hs[0].(*Object)
	if first.vals["command"] != "'/new path/skein' hook claude stop" || first.vals["timeout"].(interface{ String() string }).String() != "10" {
		t.Errorf("updated hook = %v", first.vals)
	}
	if hs[1].(*Object).vals["command"] != "mine.sh" {
		t.Errorf("user's hook = %v", hs[1])
	}
	st, err := c.Status(InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range st.Events {
		if !e.Installed || len(e.Commands) != 1 {
			t.Errorf("status %s = %+v", e.Event, e)
		}
	}
}

func TestClaudeUninstall(t *testing.T) {
	path := userSettings(t, existing)
	c := Claude{}
	if _, err := c.Install(InstallOptions{Binary: "skein"}); err != nil {
		t.Fatal(err)
	}
	// A stray skein hook in another event goes too.
	content := strings.Replace(read(t, path), `"command": "guard.sh"`, `"command": "guard.sh"}, {"type": "command", "command": "skein hook claude PreToolUse"`, 1)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	ch, err := c.Uninstall(InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "SessionStart=removed UserPromptSubmit=removed Notification=removed Stop=removed SessionEnd=removed PreToolUse=removed"; actions(ch) != want {
		t.Errorf("change = %s, want %s", actions(ch), want)
	}
	want, _ := ParseObject([]byte(existing))
	wantText, _ := want.Marshal()
	if got := read(t, path); got != string(wantText) {
		t.Errorf("after uninstall:\n%s\nwant\n%s", got, wantText)
	}
	ch, err = c.Uninstall(InstallOptions{})
	if err != nil || ch.Changed {
		t.Errorf("second uninstall = %+v, %v", ch, err)
	}
}

func TestClaudeUninstallDropsEmptyHooks(t *testing.T) {
	path := userSettings(t, `{"a": 1}`)
	c := Claude{}
	if _, err := c.Install(InstallOptions{Binary: "skein"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Uninstall(InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path); got != "{\n  \"a\": 1\n}\n" {
		t.Errorf("file = %q", got)
	}
}

func TestClaudeUninstallMissingFile(t *testing.T) {
	path := userSettings(t, "")
	ch, err := Claude{}.Uninstall(InstallOptions{})
	if err != nil || ch.Changed {
		t.Fatalf("uninstall = %+v, %v", ch, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("uninstall created %s", path)
	}
}

func TestClaudeMalformed(t *testing.T) {
	for name, content := range map[string]string{
		"invalid JSON":      `{"hooks": {`,
		"hooks not object":  `{"hooks": []}`,
		"event not a list":  `{"hooks": {"Stop": {}}}`,
		"top-level not obj": `[1]`,
	} {
		t.Run(name, func(t *testing.T) {
			path := userSettings(t, content)
			c := Claude{}
			if _, err := c.Install(InstallOptions{Binary: "skein"}); err == nil {
				t.Error("install succeeded")
			}
			if _, err := c.Uninstall(InstallOptions{}); err == nil {
				t.Error("uninstall succeeded")
			}
			if got := read(t, path); got != content {
				t.Errorf("file changed to %s", got)
			}
		})
	}
}

func TestClaudeInstallNeedsBinary(t *testing.T) {
	userSettings(t, "")
	if _, err := (Claude{}).Install(InstallOptions{}); err == nil {
		t.Error("install without a binary succeeded")
	}
}

func TestClaudeScopes(t *testing.T) {
	userSettings(t, "")
	c := Claude{}
	cfg := os.Getenv("CLAUDE_CONFIG_DIR")
	for _, tc := range []struct {
		scope Scope
		want  string
	}{
		{"", filepath.Join(cfg, "settings.json")},
		{ScopeUser, filepath.Join(cfg, "settings.json")},
		{ScopeProject, filepath.Join("/p", ".claude", "settings.json")},
		{ScopeLocal, filepath.Join("/p", ".claude", "settings.local.json")},
	} {
		got, err := c.SettingsPath(tc.scope, "/p")
		if err != nil || got != tc.want {
			t.Errorf("SettingsPath(%q) = %q, %v; want %q", tc.scope, got, err, tc.want)
		}
	}
	if _, err := c.SettingsPath(ScopeProject, ""); err == nil {
		t.Error("project scope without a project succeeded")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if got, _ := c.SettingsPath(ScopeUser, ""); got != filepath.Join(home, ".claude", "settings.json") {
		t.Errorf("default user settings = %s", got)
	}

	proj := t.TempDir()
	if _, err := c.Install(InstallOptions{Scope: ScopeLocal, ProjectDir: proj, Binary: "skein"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(proj, ".claude", "settings.local.json")); err != nil {
		t.Error(err)
	}
	st, err := c.Status(InstallOptions{Scope: ScopeProject, ProjectDir: proj})
	if err != nil || st.Exists || st.Events[0].Installed {
		t.Errorf("project status = %+v, %v", st, err)
	}
}

func TestClaudeIsSkeinCommand(t *testing.T) {
	c := Claude{}
	for cmd, want := range map[string]bool{
		"skein hook claude Stop":                 true,
		"/usr/local/bin/skein hook claude":       true,
		"'/a b/skein' hook claude SessionStart":  true,
		`C:/Users/x/skein.exe hook  claude Stop`: true,
		"skein hook codex Stop":                  false,
		"skein hook claudette":                   false,
		"hook claude Stop":                       false,
		"notify-send done":                       false,
	} {
		if got := c.IsSkeinCommand(cmd); got != want {
			t.Errorf("IsSkeinCommand(%q) = %v", cmd, got)
		}
	}
}

func TestClaudeDecode(t *testing.T) {
	c := Claude{}
	for native, want := range map[string]HookInput{
		"SessionStart":     {Event: EventSessionStart, Source: "startup"},
		"UserPromptSubmit": {Event: EventPrompt, Prompt: "say hi"},
		"Stop":             {Event: EventStop},
		"SessionEnd":       {Event: EventSessionEnd, Reason: "other"},
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", "claude", native+".json"))
		if err != nil {
			t.Fatal(err)
		}
		for _, arg := range []string{native, ""} {
			in, err := c.Decode(arg, raw)
			if err != nil {
				t.Fatal(err)
			}
			if in.Harness != "claude" || in.NativeEvent != native || in.Event != want.Event ||
				in.Source != want.Source || in.Prompt != want.Prompt || in.Reason != want.Reason ||
				in.SessionID != "20be32c1-5d04-47dd-8bce-3dc1b9c89e33" || in.Cwd != "/work/app" ||
				!strings.HasSuffix(in.TranscriptPath, "20be32c1-5d04-47dd-8bce-3dc1b9c89e33.jsonl") {
				t.Errorf("Decode(%q) = %+v", arg, in)
			}
		}
	}
	for arg, native := range map[string]string{"session-start": "SessionStart", "user-prompt": "UserPromptSubmit", "notification": "Notification", "stop": "Stop", "session-end": "SessionEnd"} {
		in, err := c.Decode(arg, []byte(`{}`))
		if err != nil || in.NativeEvent != native || in.Event != c.Normalize(native) || in.Event == "" {
			t.Errorf("Decode(%q) = %+v, %v", arg, in, err)
		}
	}
	if in, err := c.Decode("PreCompact", []byte(`{}`)); err != nil || in.Event != "" {
		t.Errorf("unknown event = %+v, %v", in, err)
	}
	if in, err := c.Decode("notification", []byte(`{"session_id":"s1","notification_type":"permission_prompt"}`)); err != nil ||
		in.Event != EventNotification || in.NativeEvent != "Notification" || in.NotificationType != "permission_prompt" {
		t.Errorf("notification decode = %+v, %v", in, err)
	}
	if _, err := c.Decode("Stop", []byte(`nope`)); err == nil {
		t.Error("invalid input decoded")
	}
}

func TestClaudeEncode(t *testing.T) {
	c := Claude{}
	out := HookOutput{Context: "[skein] Task"}
	for event, want := range map[string]string{
		EventSessionStart: `{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"[skein] Task"}}` + "\n",
		EventPrompt:       `{"hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"[skein] Task"}}` + "\n",
		EventStop:         "",
		EventSessionEnd:   "",
	} {
		if got := string(c.Encode(HookInput{Event: event}, out)); got != want {
			t.Errorf("Encode(%s) = %q, want %q", event, got, want)
		}
	}
	if got := c.Encode(HookInput{Event: EventSessionStart}, HookOutput{}); got != nil {
		t.Errorf("empty output = %q", got)
	}
}
