package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// codexHome isolates Codex's home in a temporary CODEX_HOME holding
// hooks and config (either may be "" for none) and returns the paths of
// hooks.json and config.toml.
func codexHome(t *testing.T, hooks, config string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("HOME", t.TempDir())
	hooksPath, configPath := filepath.Join(dir, "hooks.json"), filepath.Join(dir, "config.toml")
	for path, content := range map[string]string{hooksPath: hooks, configPath: config} {
		if content != "" {
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return hooksPath, configPath
}

const codexExisting = `{
  "description": "team hooks",
  "hooks": {
    "SessionStart": [
      {"matcher": "startup", "hooks": [{"type": "command", "command": "load-conventions.sh"}]}
    ],
    "Stop": [
      {"hooks": [{"type": "command", "command": "notify-send done"}, {"type": "command", "command": "log-turn.sh"}]}
    ]
  }
}`

// commandsAt returns, by trust key, the command of every hook in the file.
func commandsAt(t *testing.T, path string) map[string]string {
	t.Helper()
	root, err := ParseObject([]byte(read(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	hooks, _ := root.vals["hooks"].(*Object)
	if hooks == nil {
		return out
	}
	for _, ev := range hooks.Keys() {
		gs, _ := groups(hooks, ev)
		for gi, g := range gs {
			hs, _ := g.(*Object).vals["hooks"].([]any)
			for hi, h := range hs {
				cmd, _ := h.(*Object).vals["command"].(string)
				out[TrustKey(path, ev, gi, hi)] = cmd
			}
		}
	}
	return out
}

func TestCodexInstallAppendsKeepingTrustKeys(t *testing.T) {
	path, configPath := codexHome(t, codexExisting, "[model]\n")
	before := commandsAt(t, path)
	c := Codex{}
	ch, err := c.Install(InstallOptions{Binary: "skein"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "SessionStart=added UserPromptSubmit=added Stop=added SessionEnd=added"; actions(ch) != want || !ch.Changed || ch.Path != path || ch.Harness != "codex" {
		t.Errorf("change = %+v, want %s", ch, want)
	}
	if len(ch.Warnings) != 1 || !strings.Contains(ch.Warnings[0], "/hooks") {
		t.Errorf("warnings = %q, want the review reminder", ch.Warnings)
	}
	after := commandsAt(t, path)
	// The user's hooks keep their keys, so Codex keeps trusting them.
	for key, cmd := range before {
		if after[key] != cmd {
			t.Errorf("%s = %q, was %q", key, after[key], cmd)
		}
	}
	for key, want := range map[string]string{
		TrustKey(path, "SessionStart", 1, 0):     "skein hook codex session-start",
		TrustKey(path, "UserPromptSubmit", 0, 0): "skein hook codex user-prompt",
		TrustKey(path, "Stop", 1, 0):             "skein hook codex stop",
		TrustKey(path, "SessionEnd", 0, 0):       "skein hook codex session-end",
	} {
		if after[key] != want {
			t.Errorf("%s = %q, want %q", key, after[key], want)
		}
	}
	content := read(t, path)
	if !strings.HasPrefix(content, "{\n  \"description\": \"team hooks\",") {
		t.Errorf("description moved:\n%s", content)
	}
	if !strings.Contains(content, `"command": "skein hook codex session-end",`+"\n"+`            "timeout": 3`) {
		t.Errorf("SessionEnd timeout is not Codex's maximum:\n%s", content)
	}

	// Running it again changes nothing, byte for byte.
	ch, err = c.Install(InstallOptions{Binary: "skein"})
	if err != nil {
		t.Fatal(err)
	}
	if ch.Changed || len(ch.Warnings) != 0 || read(t, path) != content {
		t.Errorf("rerun = %+v", ch)
	}
	if got := read(t, configPath); got != "[model]\n" {
		t.Errorf("config.toml changed to %q", got)
	}
}

func TestCodexInstallUpdatesInPlace(t *testing.T) {
	path, _ := codexHome(t, `{"hooks": {"Stop": [
  {"hooks": [{"type": "command", "command": "/old/skein hook codex stop", "timeout": 60}]},
  {"hooks": [{"type": "command", "command": "mine.sh"}]},
  {"hooks": [{"type": "command", "command": "skein hook codex Stop"}]}
]}}`, "")
	ch, err := Codex{}.Install(InstallOptions{Binary: "skein"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(actions(ch), "Stop=updated") {
		t.Errorf("change = %+v", ch)
	}
	got := commandsAt(t, path)
	if got[TrustKey(path, "Stop", 0, 0)] != "skein hook codex stop" || got[TrustKey(path, "Stop", 1, 0)] != "mine.sh" || got[TrustKey(path, "Stop", 2, 0)] != "" {
		t.Errorf("Stop = %v", got)
	}
}

func TestCodexUninstall(t *testing.T) {
	path, _ := codexHome(t, codexExisting, "")
	c := Codex{}
	if _, err := c.Install(InstallOptions{Binary: "skein"}); err != nil {
		t.Fatal(err)
	}
	ch, err := c.Uninstall(InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "SessionStart=removed UserPromptSubmit=removed Stop=removed SessionEnd=removed"; actions(ch) != want || !ch.Changed {
		t.Errorf("change = %+v", ch)
	}
	root, err := ParseObject([]byte(read(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := ParseObject([]byte(codexExisting))
	if got, w := string(mustMarshal(t, root)), string(mustMarshal(t, want)); got != w {
		t.Errorf("after uninstall:\n%s\nwant\n%s", got, w)
	}
	if ch, err := c.Uninstall(InstallOptions{}); err != nil || ch.Changed {
		t.Errorf("second uninstall = %+v, %v", ch, err)
	}
}

func mustMarshal(t *testing.T, o *Object) []byte {
	t.Helper()
	b, err := o.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCodexStatusTrust(t *testing.T) {
	path, configPath := codexHome(t, "", "")
	c := Codex{}
	st, err := c.Status(InstallOptions{})
	if err != nil || st.Exists || len(st.Warnings) != 0 || st.Events[0].Installed || st.Events[0].State != "" {
		t.Fatalf("before install = %+v, %v", st, err)
	}
	if _, err := c.Install(InstallOptions{Binary: "skein"}); err != nil {
		t.Fatal(err)
	}
	abs, _ := filepath.Abs(path)
	config := `[features]
hooks = true

[hooks.state."` + TrustKey(abs, "SessionStart", 0, 0) + `"]
trusted_hash = "sha256:52baa1a4"

[hooks.state."` + TrustKey(abs, "Stop", 0, 0) + `"]
trusted_hash = "sha256:6a48550b"
enabled = false

[hooks.state."` + TrustKey(abs, "UserPromptSubmit", 3, 0) + `"]
trusted_hash = "sha256:elsewhere"
`
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err = c.Status(InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var states []string
	for _, e := range st.Events {
		states = append(states, e.Event+"="+e.State)
	}
	if got := strings.Join(states, " "); got != "SessionStart=trusted UserPromptSubmit=review pending Stop=disabled SessionEnd=review pending" {
		t.Errorf("states = %s", got)
	}
	if len(st.Warnings) != 0 {
		t.Errorf("warnings = %q", st.Warnings)
	}

	for _, off := range []string{"[features]\nhooks = false\n", "[features]\ncodex_hooks = false\n"} {
		if err := os.WriteFile(configPath, []byte(off), 0o600); err != nil {
			t.Fatal(err)
		}
		if st, err = c.Status(InstallOptions{}); err != nil || len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "features.hooks = false") {
			t.Errorf("%q: status = %+v, %v", off, st.Warnings, err)
		}
	}

	// A config.toml skein cannot read is a warning, never a failure.
	if err := os.WriteFile(configPath, []byte("[features\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err = c.Status(InstallOptions{}); err != nil || len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "config.toml") ||
		st.Events[0].State != TrustPending {
		t.Errorf("broken config = %+v, %v", st, err)
	}
	if got := read(t, configPath); got != "[features\n" {
		t.Errorf("config.toml changed to %q", got)
	}
}

func TestCodexProjectScope(t *testing.T) {
	_, configPath := codexHome(t, "", "")
	proj := t.TempDir()
	c := Codex{}
	o := InstallOptions{Scope: ScopeProject, ProjectDir: proj, Binary: "skein"}
	ch, err := c.Install(o)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Path != filepath.Join(proj, ".codex", "hooks.json") || len(ch.Warnings) != 2 || !strings.Contains(ch.Warnings[0], "not marked trusted") {
		t.Errorf("install = %+v", ch)
	}
	if err := os.WriteFile(configPath, []byte(`[projects."`+proj+`"]`+"\ntrust_level = \"trusted\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := c.Status(o)
	if err != nil || len(st.Warnings) != 0 || !st.Events[0].Installed || st.Events[0].State != TrustPending {
		t.Errorf("status = %+v, %v", st, err)
	}
	if _, err := c.Install(InstallOptions{Scope: ScopeLocal, ProjectDir: proj, Binary: "skein"}); err == nil || !strings.Contains(err.Error(), "no local scope") {
		t.Errorf("local scope = %v", err)
	}
	if got := c.Scopes(); len(got) != 2 {
		t.Errorf("scopes = %v", got)
	}
}

func TestCodexDetected(t *testing.T) {
	codexHome(t, "", "")
	if !(Codex{}).Detected() {
		t.Error("existing CODEX_HOME not detected")
	}
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "missing"))
	if (Codex{}).Detected() {
		t.Error("missing CODEX_HOME detected")
	}
}

func TestCodexIsSkeinCommand(t *testing.T) {
	c := Codex{}
	for cmd, want := range map[string]bool{
		"skein hook codex stop":                   true,
		"'/a b/skein' hook codex SessionStart":    true,
		"skein hook claude Stop":                  false,
		"skein hook codexx":                       false,
		"/tmp/codexe2e/dump.sh hook-codex stop":   false,
		"C:/Users/x/skein.exe hook codex user-pr": true,
	} {
		if got := c.IsSkeinCommand(cmd); got != want {
			t.Errorf("IsSkeinCommand(%q) = %v", cmd, got)
		}
	}
}

// The inputs in testdata/codex were recorded from Codex CLI 0.162.1.
func TestCodexDecode(t *testing.T) {
	c := Codex{}
	for native, want := range map[string]HookInput{
		"SessionStart":     {Event: EventSessionStart, Source: "startup"},
		"UserPromptSubmit": {Event: EventPrompt, Prompt: "say hi"},
		"Stop":             {Event: EventStop},
		"SessionEnd":       {Event: EventSessionEnd, Reason: "other"},
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", "codex", native+".json"))
		if err != nil {
			t.Fatal(err)
		}
		for _, arg := range []string{native, ""} {
			in, err := c.Decode(arg, raw)
			if err != nil {
				t.Fatal(err)
			}
			if in.Harness != "codex" || in.NativeEvent != native || in.Event != want.Event ||
				in.Source != want.Source || in.Prompt != want.Prompt || in.Reason != want.Reason ||
				in.SessionID != "01a23119-d585-7e00-8531-66ebc83e69f4" || in.Cwd != "/work/app" ||
				!strings.HasSuffix(in.TranscriptPath, "01a23119-d585-7e00-8531-66ebc83e69f4.jsonl") {
				t.Errorf("Decode(%q) = %+v", arg, in)
			}
		}
	}
	in, err := c.Decode("stop", []byte(`{"session_id":"s1","transcript_path":null,"cwd":"/w"}`))
	if err != nil || in.NativeEvent != "Stop" || in.Event != EventStop || in.TranscriptPath != "" || in.SessionID != "s1" {
		t.Errorf("null transcript = %+v, %v", in, err)
	}
	if in, err := c.Decode("PreToolUse", []byte(`{}`)); err != nil || in.Event != "" {
		t.Errorf("unknown event = %+v, %v", in, err)
	}
	if _, err := c.Decode("Stop", []byte(`nope`)); err == nil {
		t.Error("invalid input decoded")
	}
}

func TestCodexEncode(t *testing.T) {
	c := Codex{}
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
}

func TestCodexBudgetWithinTimeout(t *testing.T) {
	for _, e := range codexEvents {
		if Budget(e.event)+2*time.Second > time.Duration(e.timeout)*time.Second {
			t.Errorf("%s: budget %s leaves too little of the %ds timeout", e.native, Budget(e.event), e.timeout)
		}
	}
}

func TestDetect(t *testing.T) {
	codexHome(t, "", "")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "missing"))
	if got := Detect(); len(got) != 1 || got[0].Name() != "codex" {
		t.Errorf("Detect = %v", got)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if got := Detect(); len(got) != 2 || got[0].Name() != "claude" || got[1].Name() != "codex" {
		t.Errorf("Detect = %v", got)
	}
}
