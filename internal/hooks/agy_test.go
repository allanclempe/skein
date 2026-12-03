package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// agyHome isolates HOME and writes hooks (when not "") as the user's agy
// hooks.json, whose path it returns.
func agyHome(t *testing.T, hooks string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, ".gemini", "config", "hooks.json")
	if hooks != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(hooks), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

const agyExisting = `{
  "herdr": {
    "PreInvocation": [
      {"command": "bash herdr.sh session", "timeout": 10, "type": "command"}
    ]
  },
  "lint": {
    "PostToolUse": [{"matcher": "edit_file", "hooks": [{"command": "./lint.sh"}]}]
  }
}`

func TestAgyInstall(t *testing.T) {
	path := agyHome(t, agyExisting)
	a := Agy{}
	ch, err := a.Install(InstallOptions{Binary: "skein"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "SessionStart=added PreInvocation=added Stop=added"; actions(ch) != want || !ch.Changed || ch.Path != path || ch.Harness != "agy" {
		t.Errorf("change = %+v, want %s", ch, want)
	}
	got := read(t, path)
	for _, want := range []string{
		`"herdr"`, `"bash herdr.sh session"`, `"./lint.sh"`,
		`"skein": {`,
		`"command": "skein hook agy session-start"`,
		`"command": "skein hook agy pre-invocation"`,
		`"command": "skein hook agy stop"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("hooks.json lacks %s:\n%s", want, got)
		}
	}
	// The user's entries keep their place, before skein's.
	if strings.Index(got, `"herdr"`) > strings.Index(got, `"skein"`) || strings.Index(got, `"lint"`) > strings.Index(got, `"skein"`) {
		t.Errorf("entries reordered:\n%s", got)
	}

	// Again: nothing changes.
	ch, err = a.Install(InstallOptions{Binary: "skein"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "SessionStart=unchanged PreInvocation=unchanged Stop=unchanged"; actions(ch) != want || ch.Changed {
		t.Errorf("second install = %+v", ch)
	}
	if read(t, path) != got {
		t.Error("second install rewrote the file")
	}

	st, err := a.Status(InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !st.Exists || len(st.Events) != 3 || !st.Events[0].Installed || st.Events[1].Commands[0] != "skein hook agy pre-invocation" || len(st.Warnings) != 0 {
		t.Errorf("status = %+v", st)
	}
}

func TestAgyInstallUpdatesAndKeepsEnabled(t *testing.T) {
	path := agyHome(t, `{
  "skein": {
    "enabled": false,
    "SessionStart": [{"type": "command", "command": "/old/skein hook agy session-start", "timeout": 10}],
    "Stop": [{"type": "command", "command": "skein hook agy stop", "timeout": 10}],
    "PostToolUse": [{"matcher": "", "hooks": [{"command": "skein hook agy post-tool"}]}]
  },
  "mine": {
    "Stop": [{"command": "skein hook agy stop"}, {"command": "notify-send done"}]
  }
}`)
	ch, err := Agy{}.Install(InstallOptions{Binary: "skein"})
	if err != nil {
		t.Fatal(err)
	}
	// A stray skein command under another entry is moved into skein's.
	if want := "SessionStart=updated PreInvocation=added Stop=updated"; actions(ch) != want || !ch.Changed {
		t.Errorf("change = %+v, want %s", ch, want)
	}
	if len(ch.Warnings) != 1 || !strings.Contains(ch.Warnings[0], `"enabled": false`) {
		t.Errorf("warnings = %q, want the disabled warning", ch.Warnings)
	}
	got := read(t, path)
	if strings.Contains(got, "/old/skein") || strings.Contains(got, "post-tool") || strings.Count(got, "skein hook agy stop") != 1 ||
		!strings.Contains(got, `"enabled": false`) || !strings.Contains(got, "notify-send done") {
		t.Errorf("hooks.json:\n%s", got)
	}
	st, err := Agy{}.Status(InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Warnings) != 1 {
		t.Errorf("status warnings = %q", st.Warnings)
	}
}

func TestAgyKeepsUserHandlersInSkeinEntry(t *testing.T) {
	path := agyHome(t, `{
  "skein": {
    "PreToolUse": [{"matcher": "run_command", "hooks": [{"command": "/me/audit.sh"}]}],
    "Stop": [{"type": "command", "command": "/me/notify.sh"}]
  }
}`)
	if _, err := (Agy{}).Install(InstallOptions{Binary: "skein"}); err != nil {
		t.Fatal(err)
	}
	got := read(t, path)
	if !strings.Contains(got, "/me/audit.sh") || !strings.Contains(got, "/me/notify.sh") || !strings.Contains(got, "skein hook agy stop") {
		t.Fatalf("install lost the user's handlers:\n%s", got)
	}
	ch, err := Agy{}.Install(InstallOptions{Binary: "skein"})
	if err != nil {
		t.Fatal(err)
	}
	if ch.Changed {
		t.Errorf("second install changed %+v", ch)
	}
	if _, err := (Agy{}).Uninstall(InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	got = read(t, path)
	if !strings.Contains(got, "/me/audit.sh") || !strings.Contains(got, "/me/notify.sh") || strings.Contains(got, "hook agy") {
		t.Errorf("uninstall:\n%s", got)
	}
}

func TestAgyUninstall(t *testing.T) {
	path := agyHome(t, agyExisting)
	if _, err := (Agy{}).Install(InstallOptions{Binary: "skein"}); err != nil {
		t.Fatal(err)
	}
	// A skein hook the user added under an entry of their own goes too,
	// with the entry it leaves empty.
	root, err := ParseObject([]byte(read(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	extra := NewObject()
	h := NewObject()
	h.Set("command", "skein hook agy stop")
	extra.Set("Stop", []any{h})
	root.Set("extra", extra)
	data, _ := root.Marshal()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	ch, err := Agy{}.Uninstall(InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "SessionStart=removed PreInvocation=removed Stop=removed"; actions(ch) != want || !ch.Changed {
		t.Errorf("change = %+v, want %s", ch, want)
	}
	got := read(t, path)
	if strings.Contains(got, "skein") || strings.Contains(got, "extra") || !strings.Contains(got, "herdr.sh") || !strings.Contains(got, "./lint.sh") {
		t.Errorf("hooks.json:\n%s", got)
	}
	ch, err = Agy{}.Uninstall(InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if want := "SessionStart=absent PreInvocation=absent Stop=absent"; actions(ch) != want || ch.Changed {
		t.Errorf("second uninstall = %+v", ch)
	}
}

func TestAgyMissingAndMalformed(t *testing.T) {
	path := agyHome(t, "")
	st, err := Agy{}.Status(InstallOptions{})
	if err != nil || st.Exists || st.Events[0].Installed {
		t.Errorf("status = %+v, %v", st, err)
	}
	ch, err := Agy{}.Uninstall(InstallOptions{})
	if err != nil || ch.Changed {
		t.Errorf("uninstall of nothing = %+v, %v", ch, err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("uninstall created the file")
	}
	if _, err := (Agy{}).Install(InstallOptions{}); err == nil {
		t.Error("install without a binary succeeded")
	}
	if _, err := (Agy{}).Install(InstallOptions{Binary: "skein", DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("dry run created the file")
	}

	agyHome(t, `{"skein": "oops"}`)
	if _, err := (Agy{}).Install(InstallOptions{Binary: "skein"}); err == nil || !strings.Contains(err.Error(), "not an object") {
		t.Errorf("install over a malformed entry: %v", err)
	}
}

func TestAgyScopes(t *testing.T) {
	agyHome(t, "")
	project := t.TempDir()
	ch, err := Agy{}.Install(InstallOptions{Scope: ScopeProject, ProjectDir: project, Binary: "/opt/skein"})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(project, ".agents", "hooks.json"); ch.Path != want || !strings.Contains(read(t, want), "/opt/skein hook agy stop") {
		t.Errorf("project install at %s", ch.Path)
	}
	if _, err := (Agy{}).HooksPath(ScopeLocal, project); err == nil {
		t.Error("agy has a local scope")
	}
	if _, err := (Agy{}).HooksPath(ScopeProject, ""); err == nil {
		t.Error("project scope without a project")
	}
}

func TestAgyDetected(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if (Agy{}).Detected() {
		t.Error("detected without ~/.gemini/antigravity-cli")
	}
	// ~/.gemini alone is the Gemini CLI's, not agy's.
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if (Agy{}).Detected() {
		t.Error("detected with ~/.gemini alone")
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !(Agy{}).Detected() {
		t.Error("not detected")
	}
}

func TestAgyDecode(t *testing.T) {
	a := Agy{}
	in, err := a.Decode("session-start", []byte(`{"conversationId":"c1","transcriptPath":"/b/c1/.system_generated/logs/transcript.jsonl","cwd":"/w/app","workspacePaths":["/w/app"],"modelName":"Gemini 4 Neon","hookEventName":"SessionStart","lastUserInput":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	if in.Harness != "agy" || in.Event != EventSessionStart || in.NativeEvent != "SessionStart" || in.SessionID != "c1" ||
		in.TranscriptPath != "/b/c1/.system_generated/logs/transcript.jsonl" || in.Cwd != "/w/app" || in.Prompt != "" {
		t.Errorf("session start = %+v", in)
	}

	// The first model call of a turn is the prompt, unwrapped; cwd falls
	// back to the first workspace, given as a path or a file URI.
	in, err = a.Decode("", []byte(`{"conversationId":"c1","cwd":"","workspacePaths":["file:///w/my%20app"],"hookEventName":"PreInvocation","invocationNum":0,"initialNumSteps":3,"lastUserInput":"<USER_REQUEST>\nwork on BLA-12\n</USER_REQUEST>"}`))
	if err != nil {
		t.Fatal(err)
	}
	if in.Event != EventPrompt || in.NativeEvent != "PreInvocation" || in.Prompt != "work on BLA-12" || in.Cwd != filepath.FromSlash("/w/my app") {
		t.Errorf("first invocation = %+v", in)
	}
	// Later calls of the turn are no event.
	in, err = a.Decode("pre-invocation", []byte(`{"conversationId":"c1","invocationNum":2,"lastUserInput":"work on BLA-12"}`))
	if err != nil {
		t.Fatal(err)
	}
	if in.Event != "" || in.Prompt != "" || in.NativeEvent != "PreInvocation" {
		t.Errorf("later invocation = %+v", in)
	}
	in, err = a.Decode("stop", []byte(`{"conversationId":"c1","transcriptPath":"/t.jsonl","executionNum":0,"terminationReason":"NO_TOOL_CALL","fullyIdle":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if in.Event != EventStop || in.TranscriptPath != "/t.jsonl" {
		t.Errorf("stop = %+v", in)
	}
	if in, _ := a.Decode("PostToolUse", []byte(`{}`)); in.Event != "" {
		t.Errorf("unknown event normalized to %q", in.Event)
	}
	if _, err := a.Decode("stop", []byte(`not json`)); err == nil {
		t.Error("decoded garbage")
	}
}

func TestAgyEncode(t *testing.T) {
	a := Agy{}
	want := `{"injectSteps":[{"systemMessage":{"systemMessage":"[skein] task"}}]}` + "\n"
	for _, ev := range []string{EventSessionStart, EventPrompt} {
		if got := string(a.Encode(HookInput{Event: ev}, HookOutput{Context: "[skein] task"})); got != want {
			t.Errorf("%s: %q, want %q", ev, got, want)
		}
	}
	// Nothing to say, or a Stop message agy would not show: no output,
	// which agy reads as carrying on.
	for _, c := range []struct {
		ev  string
		out HookOutput
	}{{EventSessionStart, HookOutput{}}, {EventStop, HookOutput{SystemMessage: "attach?"}}, {"", HookOutput{Context: "x"}}} {
		if got := a.Encode(HookInput{Event: c.ev}, c.out); got != nil {
			t.Errorf("%s: %q, want nothing", c.ev, got)
		}
	}
}

func TestAgyBudgetWithinTimeout(t *testing.T) {
	for _, e := range agyEvents {
		if Budget(e.event)+2*time.Second > time.Duration(e.timeout)*time.Second {
			t.Errorf("%s: budget %s leaves too little of the %ds timeout", e.native, Budget(e.event), e.timeout)
		}
	}
}

func TestAgyTranscripts(t *testing.T) {
	tr, ok := transcriptsOf["agy"]
	if !ok || tr.find == nil || tr.settle <= 0 || tr.source != "agy" {
		t.Errorf("transcripts = %+v", tr)
	}
	if !canFindTranscript(HookInput{Harness: "agy", SessionID: "c1"}) {
		t.Error("agy transcripts cannot be found by session id")
	}
}
