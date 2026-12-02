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

// stub writes an executable shell script and returns its path.
func stub(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func actions(ch hooks.Change) string {
	var out []string
	for _, e := range ch.Events {
		out = append(out, e.Event+"="+e.Action)
	}
	return strings.Join(out, " ")
}

func TestInstallUninstall(t *testing.T) {
	isolate(t)
	r := newRepo(t)
	ctx := context.Background()
	hd := filepath.Join(r.dir, ".git", "hooks")

	// A dry run writes nothing.
	ch, err := Install(ctx, r.dir, hooks.InstallOptions{Binary: "skein", DryRun: true})
	if err != nil || !ch.Changed || actions(ch) != "commit-msg=added post-commit=added" {
		t.Fatalf("dry run = %+v, %v", ch, err)
	}
	if _, err := os.Stat(filepath.Join(hd, "commit-msg")); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote commit-msg: %v", err)
	}

	// An existing commit-msg hook is chained.
	old := "#!/bin/sh\nexit 0\n"
	if err := os.WriteFile(filepath.Join(hd, "commit-msg"), []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	ch, err = Install(ctx, r.dir, hooks.InstallOptions{Binary: "skein"})
	if err != nil || !ch.Changed || ch.Path != hd || ch.Harness != "git" || ch.Scope != ScopeRepo ||
		actions(ch) != "commit-msg=added post-commit=added" || len(ch.Warnings) != 1 {
		t.Fatalf("install = %+v, %v", ch, err)
	}
	for _, name := range HookNames {
		b, err := os.ReadFile(filepath.Join(hd, name))
		if err != nil || string(b) != Script("skein", name) {
			t.Errorf("%s = %q, %v", name, b, err)
		}
		if fi, _ := os.Stat(filepath.Join(hd, name)); runtime.GOOS != "windows" && fi.Mode()&0o111 == 0 {
			t.Errorf("%s is not executable: %v", name, fi.Mode())
		}
	}
	if b, _ := os.ReadFile(filepath.Join(hd, "commit-msg"+ChainedSuffix)); string(b) != old {
		t.Errorf("chained hook = %q", b)
	}

	// Again: unchanged; with another binary: updated, chain kept.
	if ch, err := Install(ctx, r.dir, hooks.InstallOptions{Binary: "skein"}); err != nil || ch.Changed || actions(ch) != "commit-msg=unchanged post-commit=unchanged" {
		t.Errorf("reinstall = %+v, %v", ch, err)
	}
	if ch, err := Install(ctx, r.dir, hooks.InstallOptions{Binary: "'/opt/my skein'"}); err != nil || actions(ch) != "commit-msg=updated post-commit=updated" {
		t.Errorf("install other binary = %+v, %v", ch, err)
	}
	st, err := Status(ctx, r.dir)
	if err != nil || len(st.Events) != 2 || !st.Events[0].Installed || st.Events[0].Commands[0] != "'/opt/my skein' hook git commit-msg" ||
		!strings.Contains(st.Events[0].State, ChainedSuffix) || st.Events[1].State != "" {
		t.Errorf("status = %+v, %v", st, err)
	}

	// Uninstall removes skein's hooks and restores the chained one.
	ch, err = Uninstall(ctx, r.dir, hooks.InstallOptions{})
	if err != nil || actions(ch) != "commit-msg=removed post-commit=removed" {
		t.Fatalf("uninstall = %+v, %v", ch, err)
	}
	if b, _ := os.ReadFile(filepath.Join(hd, "commit-msg")); string(b) != old {
		t.Errorf("restored commit-msg = %q", b)
	}
	for _, p := range []string{"post-commit", "commit-msg" + ChainedSuffix} {
		if _, err := os.Stat(filepath.Join(hd, p)); !os.IsNotExist(err) {
			t.Errorf("%s left after uninstall: %v", p, err)
		}
	}
	if ch, err := Uninstall(ctx, r.dir, hooks.InstallOptions{}); err != nil || ch.Changed || actions(ch) != "commit-msg=absent post-commit=absent" {
		t.Errorf("second uninstall = %+v, %v", ch, err)
	}
	if st, _ := Status(ctx, r.dir); st.Events[0].Installed || st.Events[0].State != "another hook is installed" {
		t.Errorf("status after uninstall = %+v", st)
	}

	// Both a foreign hook and a foreign .skein-chained: refused.
	if err := os.WriteFile(filepath.Join(hd, "commit-msg"+ChainedSuffix), []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(ctx, r.dir, hooks.InstallOptions{Binary: "skein"}); err == nil {
		t.Error("install over a hook and a chained hook succeeded")
	}
}

func TestInstallRefusesHooksPath(t *testing.T) {
	isolate(t)
	r := newRepo(t)
	r.git("config", "core.hooksPath", ".husky")
	_, err := Install(context.Background(), r.dir, hooks.InstallOptions{Binary: "skein"})
	var un *UnmanagedError
	if !errors.As(err, &un) || !strings.Contains(err.Error(), `skein hook git commit-msg "$1" || true`) ||
		!strings.Contains(err.Error(), filepath.Join(r.dir, ".husky")) {
		t.Fatalf("install with core.hooksPath = %v", err)
	}
	if _, err := os.Stat(filepath.Join(r.dir, ".husky")); !os.IsNotExist(err) {
		t.Errorf("install wrote into .husky: %v", err)
	}
	if st, err := Status(context.Background(), r.dir); err != nil || len(st.Warnings) != 1 {
		t.Errorf("status = %+v, %v", st, err)
	}
	if _, err := Install(context.Background(), t.TempDir(), hooks.InstallOptions{Binary: "skein"}); err == nil {
		t.Error("install outside a repository succeeded")
	}
}

// TestHookScripts runs the installed scripts through git, with a stub in
// place of skein.
func TestHookScripts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh hooks")
	}
	isolate(t)
	r := newRepo(t)
	ctx := context.Background()
	hd := filepath.Join(r.dir, ".git", "hooks")
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	// The stub records its arguments, appends a trailer on commit-msg,
	// prints noise and fails: none of it may reach the commit.
	skein := stub(t, bin, "skein", `echo "$*" >> '`+calls+`'
[ "$3" = commit-msg ] && printf '\nSkein-Task: STUB\n' >> "$4"
echo noise; echo noise >&2; exit 7
`)
	// The repository's own commit-msg rejects messages containing "bad".
	stub(t, hd, "commit-msg", `grep -q bad "$1" && { echo rejected >&2; exit 3; }; exit 0
`)
	if _, err := Install(ctx, r.dir, hooks.InstallOptions{Binary: hooks.ShellQuote(skein)}); err != nil {
		t.Fatal(err)
	}

	commit := func(msg string) (string, error) {
		cmd := exec.Command("git", "-C", r.dir, "commit", "--allow-empty", "-q", "-m", msg)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	out, err := commit("good")
	if err != nil || strings.Contains(out, "noise") {
		t.Fatalf("commit = %v: %s", err, out)
	}
	if msg := r.git("log", "-1", "--format=%B"); !strings.Contains(msg, "Skein-Task: STUB") {
		t.Errorf("message = %q", msg)
	}
	b, _ := os.ReadFile(calls)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "hook git commit-msg ") || lines[1] != "hook git post-commit" {
		t.Errorf("calls = %q", lines)
	}

	// The chained hook's failure fails the commit with its own message,
	// and skein's commit-msg does not run.
	head := r.git("rev-parse", "HEAD")
	_ = os.Remove(calls)
	out, err = commit("bad")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !strings.Contains(out, "rejected") || r.git("rev-parse", "HEAD") != head {
		t.Errorf("commit rejected by the chained hook = %v: %s", err, out)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Errorf("skein ran after the chained hook failed")
	}

	// The exit code of the chained hook is the hook's.
	msg := filepath.Join(t.TempDir(), "msg")
	if err := os.WriteFile(msg, []byte("bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(filepath.Join(hd, "commit-msg"), msg).Run(); !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Errorf("commit-msg exit = %v, want 3", err)
	}

	// Without the binary the commit still goes through.
	if err := os.Remove(skein); err != nil {
		t.Fatal(err)
	}
	if out, err := commit("good again"); err != nil {
		t.Errorf("commit without skein = %v: %s", err, out)
	}
}
