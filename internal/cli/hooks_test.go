package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/hooks"
	"github.com/allanclempe/skein/internal/scanner"
)

// runStdin is run with stdin.
func runStdin(t *testing.T, home, stdin string, args ...string) result {
	t.Helper()
	t.Setenv(config.EnvHome, home)
	var stdout, stderr bytes.Buffer
	root := newRootCmd("v0.1.0", &stdout, &stderr)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(args)
	code := 0
	if err := root.Execute(); err != nil {
		stderr.WriteString(err.Error())
		code = 1
	}
	return result{code, stdout.String(), stderr.String()}
}

// claudeConfig isolates Claude Code's user settings in a temporary
// directory and returns the settings.json path. Codex is not installed.
func claudeConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "no-codex"))
	return filepath.Join(dir, "settings.json")
}

// codexHome isolates Codex's home in a temporary directory and returns it.
func codexHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	return dir
}

const sessionStart = `{"session_id":"s1","transcript_path":"/t/s1.jsonl","cwd":"/work","hook_event_name":"SessionStart","source":"startup"}`

func TestHookBeforeInit(t *testing.T) {
	home := filepath.Join(t.TempDir(), "skein")
	for _, args := range [][]string{
		{"hook", "claude", "SessionStart"},
		{"hook", "claude"},
		{"hook"},
		{"hook", "nope", "x", "--unknown-flag"},
	} {
		r := runStdin(t, home, sessionStart, args...)
		if r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Errorf("%v = %+v, want a silent exit 0", args, r)
		}
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("hook created %s", home)
	}
}

func TestHookFailsOpen(t *testing.T) {
	home := initHome(t)
	for _, tc := range []struct {
		args  []string
		stdin string
		log   string
	}{
		{[]string{"hook", "claude", "Notification"}, `{}`, ""},
		{[]string{"hook", "claude"}, `{"hook_event_name":"PreToolUse"}`, ""},
		{[]string{"hook", "claude", "stop", "--worker", "--payload-b64", "!!"}, ``, "worker payload"},
		{[]string{"hook", "claude", "Stop", "--bogus"}, `not json`, "decode Claude Code hook input"},
		{[]string{"hook", "emacs", "Stop"}, `{}`, `unknown harness "emacs"`},
		{[]string{"hook"}, ``, "no harness named"},
	} {
		os.Remove(filepath.Join(home, hooks.LogFile))
		r := runStdin(t, home, tc.stdin, tc.args...)
		if r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Errorf("%v = %+v, want a silent exit 0", tc.args, r)
		}
		b, _ := os.ReadFile(filepath.Join(home, hooks.LogFile))
		if tc.log == "" && len(b) != 0 || !strings.Contains(string(b), tc.log) {
			t.Errorf("%v: hook.log = %q, want %q", tc.args, b, tc.log)
		}
	}
}

func TestHooksInstallStatusUninstall(t *testing.T) {
	home := initHome(t)
	path := claudeConfig(t)
	if err := os.WriteFile(path, []byte(`{"model": "opus", "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "mine.sh"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	r := run(t, home, "hooks", "install", "--dry-run", "--binary", "/opt/my tools/skein")
	if r.code != 0 || !strings.Contains(r.stdout, "nothing was written") || !strings.Contains(r.stdout, "'/opt/my tools/skein' hook claude session-start") {
		t.Fatalf("dry run = %+v", r)
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "skein") {
		t.Fatal("dry run wrote the file")
	}

	r = run(t, home, "hooks", "install", "--binary", "skein", "--json")
	if r.code != 0 {
		t.Fatalf("install = %+v", r)
	}
	var chs []hooks.Change
	if err := json.Unmarshal([]byte(r.stdout), &chs); err != nil || len(chs) != 1 {
		t.Fatalf("install --json = %s, %v", r.stdout, err)
	}
	if ch := chs[0]; !ch.Changed || ch.Path != path || len(ch.Events) != 5 || ch.Events[0].Action != hooks.ActionAdded {
		t.Errorf("install change = %+v", ch)
	}

	r = run(t, home, "hooks", "install", "--binary", "skein")
	if r.code != 0 || !strings.Contains(r.stdout, "already installed") {
		t.Errorf("reinstall = %+v", r)
	}

	r = run(t, home, "hooks", "status", "--scope", "user")
	if r.code != 0 || strings.Count(r.stdout, "installed") != 5 || strings.Contains(r.stdout, "missing") {
		t.Errorf("status = %+v", r)
	}
	r = run(t, home, "hooks", "status", "--json")
	var all []hooks.Status
	if err := json.Unmarshal([]byte(r.stdout), &all); err != nil || len(all) != 3 || all[0].Scope != hooks.ScopeUser || !all[0].Events[3].Installed {
		t.Errorf("status --json = %s, %v", r.stdout, err)
	}

	r = run(t, home, "hooks", "uninstall")
	if r.code != 0 || !strings.Contains(r.stdout, "Removed") {
		t.Errorf("uninstall = %+v", r)
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "skein") || !strings.Contains(string(b), "mine.sh") || !strings.Contains(string(b), `"model": "opus"`) {
		t.Errorf("after uninstall: %s", b)
	}
	r = run(t, home, "hooks", "uninstall")
	if r.code != 0 || !strings.Contains(r.stdout, "No skein claude hooks") {
		t.Errorf("second uninstall = %+v", r)
	}
}

func TestHooksInstallMalformed(t *testing.T) {
	home := initHome(t)
	path := claudeConfig(t)
	bad := `{"hooks": `
	if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	r := run(t, home, "hooks", "install", "--binary", "skein")
	if r.code != 1 || !strings.Contains(r.stderr, "not valid JSON") {
		t.Errorf("install = %+v", r)
	}
	if b, _ := os.ReadFile(path); string(b) != bad {
		t.Errorf("file changed to %s", b)
	}
}

func TestHooksProjectScope(t *testing.T) {
	home := initHome(t)
	claudeConfig(t)
	proj := t.TempDir()
	t.Chdir(proj)
	r := run(t, home, "hooks", "install", "--scope", "project", "--binary", "skein")
	if r.code != 0 {
		t.Fatalf("install = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(proj, ".claude", "settings.json")); err != nil {
		t.Error(err)
	}
	if r := run(t, home, "hooks", "install", "--scope", "global"); r.code != 1 {
		t.Errorf("bad scope = %+v", r)
	}
	if r := run(t, home, "hooks", "status", "--harness", "emacs"); r.code != 1 {
		t.Errorf("bad harness = %+v", r)
	}
}

func TestHookClaudeLiveCapture(t *testing.T) {
	home := initHome(t)
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Tickets.Prefixes = map[string]string{"BLA": "linear"}
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	work, _ := workRepo(t, "https://github.com/acme/app.git")
	if out, err := exec.Command("git", "-C", work, "checkout", "-q", "-b", "feat/bla-1-x").CombinedOutput(); err != nil {
		t.Fatalf("git checkout: %v: %s", err, out)
	}
	transcriptPath := filepath.Join(t.TempDir(), "s1.jsonl")
	input := func(event, extra string) string {
		b, _ := json.Marshal(map[string]string{"session_id": "s1", "transcript_path": transcriptPath, "cwd": work, "hook_event_name": event})
		return strings.TrimSuffix(string(b), "}") + extra + "}"
	}

	r := runStdin(t, home, input("SessionStart", `,"source":"startup"`), "hook", "claude", "session-start")
	var out struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out.HookSpecificOutput.HookEventName != "SessionStart" ||
		!strings.HasPrefix(out.HookSpecificOutput.AdditionalContext, `[skein] Task "BLA-1: x"`) ||
		!strings.HasSuffix(out.HookSpecificOutput.AdditionalContext, "session:s1") {
		t.Fatalf("session-start = %+v (%v)", r, err)
	}

	// A prompt without a ticket key prints nothing.
	if r := runStdin(t, home, input("UserPromptSubmit", `,"prompt":"say hi"`), "hook", "claude", "user-prompt"); r.stdout != "" || r.code != 0 {
		t.Errorf("user-prompt = %+v", r)
	}

	// Stop hands the transcript to a detached worker, without the prompt.
	var spawned []hooks.HookInput
	defer func(orig func(string, hooks.HookInput) error) { spawnWorker = orig }(spawnWorker)
	spawnWorker = func(_ string, in hooks.HookInput) error {
		spawned = append(spawned, in)
		return nil
	}
	if r := runStdin(t, home, input("Stop", ""), "hook", "claude", "stop"); r.stdout != "" || len(spawned) != 1 ||
		spawned[0].NativeEvent != "Stop" || spawned[0].TranscriptPath != transcriptPath {
		t.Fatalf("stop = %+v, spawned %+v", r, spawned)
	}

	// The worker records the usage.
	ts := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	transcript := `{"type":"user","message":{"role":"user","content":"hi"},"uuid":"u1","timestamp":"` + ts + `","cwd":"` + work + `","sessionId":"s1"}` + "\n" +
		`{"type":"assistant","message":{"model":"claude-opus-4-5","id":"m1","role":"assistant","content":[],"usage":{"input_tokens":12,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":3}},"uuid":"a1","timestamp":"` + ts + `","cwd":"` + work + `","sessionId":"s1"}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	// With a sync remote set, the worker then starts a background sync.
	syncCfg, _ := config.Load(home)
	syncCfg.Sync.RemoteURL = filepath.Join(t.TempDir(), "data.git")
	if err := config.Save(home, syncCfg); err != nil {
		t.Fatal(err)
	}
	var synced []string
	defer func(orig func(string) error) { spawnSync = orig }(spawnSync)
	spawnSync = func(h string) error {
		synced = append(synced, h)
		return nil
	}
	if r := runStdin(t, home, "", "hook", "claude", "Stop", "--worker", "--payload-b64", hooks.EncodePayload(spawned[0])); r.code != 0 || r.stdout != "" {
		t.Fatalf("worker = %+v", r)
	}
	if len(synced) != 1 || synced[0] != home {
		t.Errorf("background syncs started by the worker = %v", synced)
	}
	if b, _ := os.ReadFile(filepath.Join(home, hooks.LogFile)); len(b) != 0 {
		t.Errorf("hook.log = %s", b)
	}
	var report struct {
		Tasks []struct {
			Title string `json:"title"`
			Input int64  `json:"input"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(mustRun(t, home, "cost", "--json")), &report); err != nil || len(report.Tasks) != 1 ||
		report.Tasks[0].Title != "BLA-1: x" || report.Tasks[0].Input != 12 {
		t.Errorf("cost = %+v, %v", report, err)
	}

	// It also wrote the handoff summary, which a later scan, once the
	// session is idle, leaves alone.
	if out := mustRun(t, home, "list", "-q", "hi"); !strings.Contains(out, "BLA-1: x") {
		t.Errorf("list -q hi = %q", out)
	}
	age(t, filepath.Dir(transcriptPath))
	res := decodeJSON[scanner.Result](t, mustRun(t, home, "scan", "--source", "claude", "--path", filepath.Dir(transcriptPath), "--full", "--json"))
	if res.Events != 0 || res.Sources[0].Sessions != 1 {
		t.Errorf("scan after the hook = %+v", res)
	}
}

func TestHooksInstallDetectsHarnesses(t *testing.T) {
	home := initHome(t)
	claudePath := claudeConfig(t)
	codex := codexHome(t)
	config := "[features]\nhooks = false\n"
	if err := os.WriteFile(filepath.Join(codex, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	r := run(t, home, "hooks", "install", "--binary", "skein")
	if r.code != 0 || !strings.Contains(r.stdout, "Installed skein's claude hooks in "+claudePath) ||
		!strings.Contains(r.stdout, "Installed skein's codex hooks in "+filepath.Join(codex, "hooks.json")) ||
		!strings.Contains(r.stdout, "warning: hooks are turned off") || !strings.Contains(r.stdout, "/hooks in Codex") {
		t.Fatalf("install = %+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(codex, "config.toml")); string(b) != config {
		t.Errorf("config.toml changed to %s", b)
	}

	r = run(t, home, "hooks", "status", "--json")
	var all []hooks.Status
	if err := json.Unmarshal([]byte(r.stdout), &all); err != nil || len(all) != 5 {
		t.Fatalf("status --json = %s, %v", r.stdout, err)
	}
	if st := all[3]; st.Harness != "codex" || st.Scope != hooks.ScopeUser || !st.Events[0].Installed ||
		st.Events[0].State != hooks.TrustPending || len(st.Warnings) != 1 {
		t.Errorf("codex status = %+v", st)
	}
	r = run(t, home, "hooks", "status", "--harness", "codex", "--scope", "user")
	if r.code != 0 || strings.Count(r.stdout, "installed, review pending") != 4 || !strings.Contains(r.stdout, "features.hooks = false") {
		t.Errorf("status = %+v", r)
	}
	if r := run(t, home, "hooks", "install", "--harness", "codex", "--scope", "local"); r.code != 1 || !strings.Contains(r.stderr, "no local scope") {
		t.Errorf("codex local = %+v", r)
	}

	r = run(t, home, "hooks", "uninstall", "--json")
	var chs []hooks.Change
	if err := json.Unmarshal([]byte(r.stdout), &chs); err != nil || len(chs) != 2 || !chs[0].Changed || !chs[1].Changed {
		t.Errorf("uninstall = %s, %v", r.stdout, err)
	}

	// Neither harness installed: install says so.
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(t.TempDir(), "none"))
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "none"))
	if r := run(t, home, "hooks", "install", "--binary", "skein"); r.code != 1 || !strings.Contains(r.stderr, "--harness") {
		t.Errorf("install without harnesses = %+v", r)
	}
}

func TestHookCodexLiveCapture(t *testing.T) {
	home := initHome(t)
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Tickets.Prefixes = map[string]string{"BLA": "linear"}
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
	codex := codexHome(t)
	work, _ := workRepo(t, "https://github.com/acme/app.git")
	if out, err := exec.Command("git", "-C", work, "checkout", "-q", "-b", "feat/bla-1-x").CombinedOutput(); err != nil {
		t.Fatalf("git checkout: %v: %s", err, out)
	}
	const session = "01a23119-d585-7e00-8531-66ebc83e69f4"
	// Codex's input, as recorded from Codex CLI 0.162.1, with a null
	// transcript_path as an ephemeral or older session may send.
	input := func(event, extra string) string {
		b, _ := json.Marshal(map[string]any{"session_id": session, "transcript_path": nil, "cwd": work, "hook_event_name": event,
			"model": "gpt-5.5", "permission_mode": "default"})
		return strings.TrimSuffix(string(b), "}") + extra + "}"
	}

	r := runStdin(t, home, input("SessionStart", `,"source":"startup"`), "hook", "codex", "session-start")
	var out struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil || out.HookSpecificOutput.HookEventName != "SessionStart" ||
		!strings.HasPrefix(out.HookSpecificOutput.AdditionalContext, `[skein] Task "BLA-1: x"`) ||
		!strings.HasSuffix(out.HookSpecificOutput.AdditionalContext, "session:"+session) {
		t.Fatalf("session-start = %+v (%v)", r, err)
	}
	if r := runStdin(t, home, input("UserPromptSubmit", `,"turn_id":"t1","prompt":"say hi"`), "hook", "codex", "user-prompt"); r.stdout != "" || r.code != 0 {
		t.Errorf("user-prompt = %+v", r)
	}

	var spawned []hooks.HookInput
	defer func(orig func(string, hooks.HookInput) error) { spawnWorker = orig }(spawnWorker)
	spawnWorker = func(_ string, in hooks.HookInput) error {
		spawned = append(spawned, in)
		return nil
	}
	stop := input("Stop", `,"turn_id":"t1","stop_hook_active":false,"last_assistant_message":"hi"`)
	if r := runStdin(t, home, stop, "hook", "codex", "stop"); r.stdout != "" || r.code != 0 || len(spawned) != 1 ||
		spawned[0].Harness != "codex" || spawned[0].NativeEvent != "Stop" || spawned[0].TranscriptPath != "" {
		t.Fatalf("stop = %+v, spawned %+v", r, spawned)
	}

	// The worker finds the rollout by session id and records its usage.
	now := time.Now().UTC()
	ts := now.Format("2006-01-02T15:04:05.000Z")
	day := filepath.Join(codex, "sessions", now.Format("2006/01/02"))
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	rollout := `{"timestamp":"` + ts + `","type":"session_meta","payload":{"session_id":"` + session + `","id":"` + session + `","timestamp":"` + ts + `","cwd":"` + work + `","source":"cli"}}` + "\n" +
		`{"timestamp":"` + ts + `","type":"turn_context","payload":{"turn_id":"t1","cwd":"` + work + `","model":"gpt-5.5"}}` + "\n" +
		`{"timestamp":"` + ts + `","type":"token_usage_record","payload":{"thread_id":"` + session + `","turn_id":"t1","session_id":"` + session + `","response_id":"r1","usage":{"input_tokens":12,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":3,"reasoning_output_tokens":0,"total_tokens":15}}}` + "\n"
	if err := os.WriteFile(filepath.Join(day, "rollout-"+now.Format("2006-01-02T15-04-05")+"-"+session+".jsonl"), []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := runStdin(t, home, "", "hook", "codex", "Stop", "--worker", "--payload-b64", hooks.EncodePayload(spawned[0])); r.code != 0 || r.stdout != "" {
		t.Fatalf("worker = %+v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(home, hooks.LogFile)); len(b) != 0 {
		t.Errorf("hook.log = %s", b)
	}
	var report struct {
		Tasks []struct {
			Title string `json:"title"`
			Input int64  `json:"input"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(mustRun(t, home, "cost", "--json")), &report); err != nil || len(report.Tasks) != 1 ||
		report.Tasks[0].Title != "BLA-1: x" || report.Tasks[0].Input != 12 {
		t.Errorf("cost = %+v, %v", report, err)
	}

	// Broken input still exits 0 silently.
	if r := runStdin(t, home, "not json", "hook", "codex", "session-end"); r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Errorf("broken input = %+v", r)
	}
}
