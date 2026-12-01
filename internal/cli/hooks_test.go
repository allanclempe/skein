package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/hooks"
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
// directory and returns the settings.json path.
func claudeConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", t.TempDir())
	return filepath.Join(dir, "settings.json")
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
		{[]string{"hook", "claude", "SessionStart"}, sessionStart, ""},
		{[]string{"hook", "claude"}, sessionStart, ""},
		{[]string{"hook", "claude", "Notification"}, `{}`, ""},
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
	if r.code != 0 || !strings.Contains(r.stdout, "nothing was written") || !strings.Contains(r.stdout, "'/opt/my tools/skein' hook claude SessionStart") {
		t.Fatalf("dry run = %+v", r)
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "skein") {
		t.Fatal("dry run wrote the file")
	}

	r = run(t, home, "hooks", "install", "--binary", "skein", "--json")
	if r.code != 0 {
		t.Fatalf("install = %+v", r)
	}
	var ch hooks.Change
	if err := json.Unmarshal([]byte(r.stdout), &ch); err != nil {
		t.Fatal(err)
	}
	if !ch.Changed || ch.Path != path || len(ch.Events) != 4 || ch.Events[0].Action != hooks.ActionAdded {
		t.Errorf("install change = %+v", ch)
	}

	r = run(t, home, "hooks", "install", "--binary", "skein")
	if r.code != 0 || !strings.Contains(r.stdout, "already installed") {
		t.Errorf("reinstall = %+v", r)
	}

	r = run(t, home, "hooks", "status", "--scope", "user")
	if r.code != 0 || strings.Count(r.stdout, "installed") != 4 || strings.Contains(r.stdout, "missing") {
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
