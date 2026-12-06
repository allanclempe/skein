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
	claudeDir := filepath.Join(t.TempDir(), ".claude")
	codexDir := filepath.Join(t.TempDir(), ".codex")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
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
	if err := json.Unmarshal([]byte(out), &dryChanges); err != nil || len(dryChanges) != 2 {
		t.Fatalf("dry-run json = %q, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(claudeDir, "skills", "skein", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote file: %v", err)
	}

	// Install for both detected harnesses (works before skein init).
	code, out, errOut = run("skill", "install")
	if code != 0 {
		t.Fatalf("install failed (%d): %s", code, errOut)
	}
	if !strings.Contains(out, "claude (user): added") || !strings.Contains(out, "codex (user): added") {
		t.Errorf("install output = %q", out)
	}
	raw, err := os.ReadFile(filepath.Join(claudeDir, "skills", "skein", "SKILL.md"))
	if err != nil || string(raw) != skills.SkeinSKILL {
		t.Fatalf("installed skill content mismatch: err=%v", err)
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
	if err := json.Unmarshal([]byte(out), &statuses); err != nil || len(statuses) != 2 {
		t.Fatalf("status json = %q, %v", out, err)
	}
	for _, st := range statuses {
		if !st.Installed || !st.UpToDate {
			t.Errorf("status = %+v, want installed & up_to_date", st)
		}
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
