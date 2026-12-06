package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allanclempe/skein/skills"
)

func TestSkillInstallStatusUninstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	claudeDir := filepath.Join(home, ".claude")
	codexDir := filepath.Join(home, ".codex")
	agyDataDir := filepath.Join(home, ".gemini", "antigravity-cli")
	for _, d := range []string{claudeDir, codexDir, agyDataDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("CODEX_HOME", codexDir)

	run := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errBuf bytes.Buffer
		code := Execute(args, &out, &errBuf, "test")
		return code, out.String(), errBuf.String()
	}

	// Dry-run does not write files.
	code, out, errOut := run("skill", "install", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("dry-run failed (%d): %s", code, errOut)
	}
	var dryChanges []skillChange
	if err := json.Unmarshal([]byte(out), &dryChanges); err != nil || len(dryChanges) != 3 {
		t.Fatalf("dry-run json = %q, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(claudeDir, "skills", "skein", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote file: %v", err)
	}

	// Install for all three detected harnesses (works before skein init).
	code, out, errOut = run("skill", "install")
	if code != 0 {
		t.Fatalf("install failed (%d): %s", code, errOut)
	}
	if !strings.Contains(out, "claude (user): added") || !strings.Contains(out, "codex (user): added") || !strings.Contains(out, "agy (user): added") {
		t.Errorf("install output = %q", out)
	}
	for _, p := range []string{
		filepath.Join(claudeDir, "skills", "skein", "SKILL.md"),
		filepath.Join(home, ".gemini", "config", "skills", "skein", "SKILL.md"),
	} {
		raw, err := os.ReadFile(p)
		if err != nil || string(raw) != skills.SkeinSKILL {
			t.Fatalf("installed skill %s content mismatch: err=%v", p, err)
		}
	}

	// Re-installing is idempotent (unchanged).
	code, out, errOut = run("skill", "install", "claude")
	if code != 0 || !strings.Contains(out, "unchanged") {
		t.Fatalf("re-install = (%d) %q / %q", code, out, errOut)
	}

	// Status reports installed & up_to_date.
	code, out, errOut = run("skill", "status", "--json")
	if code != 0 {
		t.Fatalf("status failed (%d): %s", code, errOut)
	}
	var statuses []skillStatus
	if err := json.Unmarshal([]byte(out), &statuses); err != nil || len(statuses) != 3 {
		t.Fatalf("status json = %q, %v", out, err)
	}
	for _, st := range statuses {
		if !st.Installed || !st.UpToDate {
			t.Errorf("status = %+v, want installed & up_to_date", st)
		}
	}

	// Project scope for agy installs into .agents/skills/skein/SKILL.md.
	proj := t.TempDir()
	origWD, _ := os.Getwd()
	if err := os.Chdir(proj); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()
	code, out, errOut = run("skill", "install", "agy", "--scope", "project")
	if code != 0 || !strings.Contains(out, "agy (project): added") {
		t.Fatalf("agy project install = (%d) %q / %q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(proj, ".agents", "skills", "skein", "SKILL.md")); err != nil {
		t.Fatalf("agy project skill missing: %v", err)
	}

	// Uninstall removes the file.
	code, out, errOut = run("skill", "uninstall", "claude")
	if code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("uninstall = (%d) %q / %q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(claudeDir, "skills", "skein", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("uninstall left file behind: %v", err)
	}
	// Second uninstall reports absent.
	code, out, errOut = run("skill", "uninstall", "claude")
	if code != 0 || !strings.Contains(out, "absent") {
		t.Fatalf("second uninstall = (%d) %q / %q", code, out, errOut)
	}
}
