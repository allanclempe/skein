package githook

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/allanclempe/skein/internal/hooks"
)

// globalGit runs git config --global in the isolated environment of
// isolate, and returns its trimmed output.
func globalGit(t *testing.T, args ...string) (string, error) {
	t.Helper()
	if os.Getenv("GIT_CONFIG_GLOBAL") == "" {
		t.Fatal("GIT_CONFIG_GLOBAL is not isolated")
	}
	out, err := exec.Command("git", append([]string{"config", "--global"}, args...)...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func TestGlobalInstallUninstall(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	gd, err := GlobalDir()
	if err != nil || gd != filepath.Join(os.Getenv("HOME"), ".skein", "git-hooks") {
		t.Fatalf("GlobalDir = %q, %v", gd, err)
	}
	if _, err := globalGit(t, "user.name", "Someone"); err != nil {
		t.Fatal(err)
	}

	// A dry run writes nothing.
	ch, err := InstallGlobal(ctx, hooks.InstallOptions{Binary: "skein", DryRun: true})
	if err != nil || !ch.Changed || ch.Scope != ScopeGlobal || actions(ch) != "commit-msg=added post-commit=added core.hooksPath=added" {
		t.Fatalf("dry run = %+v, %v", ch, err)
	}
	if _, err := os.Stat(gd); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote %s: %v", gd, err)
	}
	if out, err := globalGit(t, "--get", HooksPathKey); err == nil {
		t.Fatalf("dry run set core.hooksPath = %q", out)
	}

	ch, err = InstallGlobal(ctx, hooks.InstallOptions{Binary: "skein"})
	if err != nil || !ch.Changed || ch.Path != gd || actions(ch) != "commit-msg=added post-commit=added core.hooksPath=added" {
		t.Fatalf("install = %+v, %v", ch, err)
	}
	for _, name := range HookNames {
		b, err := os.ReadFile(filepath.Join(gd, name))
		if err != nil || string(b) != GlobalScript("skein", name) {
			t.Errorf("%s = %q, %v", name, b, err)
		}
	}
	if out, _ := globalGit(t, "--get", HooksPathKey); out != gd {
		t.Errorf("core.hooksPath = %q, want %q", out, gd)
	}
	if ch, err := InstallGlobal(ctx, hooks.InstallOptions{Binary: "skein"}); err != nil || ch.Changed ||
		actions(ch) != "commit-msg=unchanged post-commit=unchanged core.hooksPath=unchanged" {
		t.Errorf("reinstall = %+v, %v", ch, err)
	}
	if ch, err := InstallGlobal(ctx, hooks.InstallOptions{Binary: "/opt/skein"}); err != nil ||
		actions(ch) != "commit-msg=updated post-commit=updated core.hooksPath=unchanged" {
		t.Errorf("install other binary = %+v, %v", ch, err)
	}
	st, err := StatusGlobal(ctx)
	if err != nil || st.Scope != ScopeGlobal || !st.Exists || len(st.Events) != 2 || !st.Events[0].Installed ||
		st.Events[1].Commands[0] != "/opt/skein hook git post-commit" || len(st.Warnings) != 0 {
		t.Errorf("status = %+v, %v", st, err)
	}

	// A repository's own hooks stay in its git directory.
	r := newRepo(t)
	if st, err := Status(ctx, r.dir); err != nil || st.Path != filepath.Join(r.dir, ".git", "hooks") || len(st.Warnings) != 0 {
		t.Errorf("repository status under the global hooks = %+v, %v", st, err)
	}

	// Uninstall removes the directory and core.hooksPath, and nothing else.
	ch, err = UninstallGlobal(ctx, hooks.InstallOptions{})
	if err != nil || !ch.Changed || actions(ch) != "commit-msg=removed post-commit=removed core.hooksPath=removed" {
		t.Fatalf("uninstall = %+v, %v", ch, err)
	}
	if _, err := os.Stat(gd); !os.IsNotExist(err) {
		t.Errorf("%s left: %v", gd, err)
	}
	if out, err := globalGit(t, "--get", HooksPathKey); err == nil {
		t.Errorf("core.hooksPath left = %q", out)
	}
	if out, _ := globalGit(t, "--get", "user.name"); out != "Someone" {
		t.Errorf("user.name = %q", out)
	}
	if ch, err := UninstallGlobal(ctx, hooks.InstallOptions{}); err != nil || ch.Changed {
		t.Errorf("second uninstall = %+v, %v", ch, err)
	}
	if st, err := StatusGlobal(ctx); err != nil || st.Exists || st.Events[0].Installed || len(st.Warnings) != 0 {
		t.Errorf("status after uninstall = %+v, %v", st, err)
	}
}

func TestGlobalInstallRefusesOtherHooksPath(t *testing.T) {
	isolate(t)
	ctx := context.Background()
	other := filepath.Join(t.TempDir(), "my-hooks")
	if _, err := globalGit(t, HooksPathKey, other); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(os.Getenv("GIT_CONFIG_GLOBAL"))

	_, err := InstallGlobal(ctx, hooks.InstallOptions{Binary: "skein"})
	var un *UnmanagedError
	if !errors.As(err, &un) || !un.Global || !strings.Contains(err.Error(), "global core.hooksPath") ||
		!strings.Contains(err.Error(), other) || !strings.Contains(err.Error(), `skein hook git commit-msg "$1" || true`) {
		t.Fatalf("install = %v", err)
	}
	gd, _ := GlobalDir()
	if _, err := os.Stat(gd); !os.IsNotExist(err) {
		t.Errorf("install wrote %s: %v", gd, err)
	}
	if after, _ := os.ReadFile(os.Getenv("GIT_CONFIG_GLOBAL")); string(after) != string(before) {
		t.Errorf("global config changed:\n%s\nto\n%s", before, after)
	}

	// Uninstall leaves another core.hooksPath alone.
	ch, err := UninstallGlobal(ctx, hooks.InstallOptions{})
	if err != nil || ch.Changed || len(ch.Warnings) != 1 {
		t.Errorf("uninstall = %+v, %v", ch, err)
	}
	if out, _ := globalGit(t, "--get", HooksPathKey); out != other {
		t.Errorf("core.hooksPath = %q", out)
	}
}

// TestGlobalHookScripts runs the global scripts through git, with a stub in
// place of skein, alone and over skein's per-repository hooks.
func TestGlobalHookScripts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh hooks")
	}
	isolate(t)
	r := newRepo(t)
	ctx := context.Background()
	hd := filepath.Join(r.dir, ".git", "hooks")
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	ran := filepath.Join(bin, "ran")
	skein := stub(t, bin, "skein", `echo "$*" >> '`+calls+`'
[ "$3" = commit-msg ] && printf '\nSkein-Task: STUB\n' >> "$4"
echo noise; echo noise >&2; exit 7
`)
	// The repository's own commit-msg records that it ran and rejects
	// messages containing "bad".
	stub(t, hd, "commit-msg", `echo ran >> '`+ran+`'
grep -q bad "$1" && { echo rejected >&2; exit 3; }; exit 0
`)
	if _, err := InstallGlobal(ctx, hooks.InstallOptions{Binary: hooks.ShellQuote(skein)}); err != nil {
		t.Fatal(err)
	}
	commit := func(msg string) (string, error) {
		out, err := exec.Command("git", "-C", r.dir, "commit", "--allow-empty", "-q", "-m", msg).CombinedOutput()
		return string(out), err
	}
	readLines := func(path string) []string {
		b, _ := os.ReadFile(path)
		_ = os.Remove(path)
		if len(b) == 0 {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	check := func(label string) {
		t.Helper()
		out, err := commit(label)
		if err != nil || strings.Contains(out, "noise") {
			t.Fatalf("%s: commit = %v: %s", label, err, out)
		}
		if msg := r.git("log", "-1", "--format=%B"); strings.Count(msg, "Skein-Task: STUB") != 1 {
			t.Errorf("%s: message = %q", label, msg)
		}
		if lines := readLines(calls); len(lines) != 2 || !strings.HasPrefix(lines[0], "hook git commit-msg ") || lines[1] != "hook git post-commit" {
			t.Errorf("%s: skein calls = %q", label, lines)
		}
		if lines := readLines(ran); len(lines) != 1 {
			t.Errorf("%s: the repository's commit-msg ran %d times", label, len(lines))
		}
	}

	check("global")

	// The repository's hook failing fails the commit, with its exit code,
	// and skein's commit-msg does not run.
	head := r.git("rev-parse", "HEAD")
	out, err := commit("bad")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !strings.Contains(out, "rejected") || r.git("rev-parse", "HEAD") != head {
		t.Errorf("commit rejected by the repository's hook = %v: %s", err, out)
	}
	if lines := readLines(calls); len(lines) != 0 {
		t.Errorf("skein ran after the repository's hook failed: %q", lines)
	}
	_ = readLines(ran)
	gd, _ := GlobalDir()
	msg := filepath.Join(t.TempDir(), "msg")
	if err := os.WriteFile(msg, []byte("bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(gd, "commit-msg"), msg)
	cmd.Dir = r.dir
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Errorf("global commit-msg exit = %v, want 3", err)
	}
	_ = readLines(ran)

	// skein's per-repository hooks too: they chain the repository's hook
	// and run skein, and the global hooks run them and not skein again.
	ch, err := Install(ctx, r.dir, hooks.InstallOptions{Binary: hooks.ShellQuote(skein)})
	if err != nil || ch.Path != hd || ch.Scope != ScopeRepo {
		t.Fatalf("repository install under the global hooks = %+v, %v", ch, err)
	}
	check("both")

	// Without the binary the commit still goes through.
	if err := os.Remove(skein); err != nil {
		t.Fatal(err)
	}
	if out, err := commit("good again"); err != nil {
		t.Errorf("commit without skein = %v: %s", err, out)
	}
}
