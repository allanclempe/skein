package githook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/hooks"
)

// ScopeGlobal is the scope of the git hooks every repository of the user
// runs, through the global core.hooksPath (ADR 0030).
const ScopeGlobal hooks.Scope = "global"

// GlobalDirName is the directory of the global hooks in ~/.skein.
const GlobalDirName = "git-hooks"

// HooksPathKey is the git setting that points git at a hooks directory.
const HooksPathKey = "core.hooksPath"

// globalMarker marks a hook as skein's global one, which never runs itself
// as a repository's own hook.
const globalMarker = "# skein-global-hook"

// GlobalDir is the directory of skein's global hooks: ~/.skein/git-hooks,
// whatever the data directory is.
func GlobalDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, config.DirName, GlobalDirName), nil
}

// GlobalScript is the POSIX sh global hook name that runs binary. It runs
// the repository's own <git-common-dir>/hooks/<name> first, when it is
// executable, and exits with its code. It runs skein only when that hook is
// not skein's per-repository hook, which runs skein itself, so a commit
// gets one trailer and one link; and for commit-msg only when the
// repository's hook accepted the message. skein itself never fails the
// commit.
func GlobalScript(binary, name string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString(marker + command(binary, name) + "\n")
	b.WriteString(globalMarker + "\n")
	b.WriteString("# Installed by `skein hooks install git --global`; `skein hooks uninstall git --global`\n")
	b.WriteString("# removes it. It runs the repository's own hook first and never fails the commit (ADR 0030).\n")
	b.WriteString("status=0\nskein=1\n")
	b.WriteString("common=$(git rev-parse --path-format=absolute --git-common-dir 2>/dev/null) || common=\n")
	b.WriteString("hook=\"$common/hooks/" + name + "\"\n")
	b.WriteString("if [ -n \"$common\" ] && [ -x \"$hook\" ]; then\n")
	b.WriteString("\thead=$(sed -n '1,3p' \"$hook\" 2>/dev/null)\n")
	b.WriteString("\tcase \"$head\" in\n")
	b.WriteString("\t*\"" + globalMarker + "\"*) ;;\n")
	b.WriteString("\t*)\n")
	b.WriteString("\t\tcase \"$head\" in *\"" + strings.TrimSpace(marker) + "\"*) skein=0 ;; esac\n")
	b.WriteString("\t\t\"$hook\" \"$@\" || status=$?\n")
	b.WriteString("\t\t;;\n\tesac\nfi\n")
	run := command(binary, name)
	if name == "commit-msg" {
		b.WriteString("if [ \"$skein\" -eq 1 ] && [ \"$status\" -eq 0 ]; then\n\t" + run + " \"$1\" </dev/null >/dev/null 2>&1 || true\nfi\n")
	} else {
		b.WriteString("if [ \"$skein\" -eq 1 ]; then\n\t" + run + " </dev/null >/dev/null 2>&1 || true\nfi\n")
	}
	b.WriteString("exit \"$status\"\n")
	return b.String()
}

// globalHooksPath returns the global core.hooksPath, with ~ expanded, and
// whether it is set.
func globalHooksPath(ctx context.Context, home string) (string, bool, error) {
	out, err := gitrepo.Git(ctx, home, "config", "--global", "--path", "--get", HooksPathKey)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return out, true, nil
}

// samePath reports whether a and b name the same directory, through
// symbolic links too.
func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

// isGlobalDir reports whether dir is skein's global hooks directory.
func isGlobalDir(dir string) bool {
	g, err := GlobalDir()
	return err == nil && samePath(dir, g)
}

// InstallGlobal writes skein's global commit-msg and post-commit hooks to
// ~/.skein/git-hooks, or updates them in place, and points the global
// core.hooksPath at it. A global core.hooksPath set to another directory
// is refused with an *UnmanagedError, and nothing is changed.
func InstallGlobal(ctx context.Context, o hooks.InstallOptions) (hooks.Change, error) {
	if o.Binary == "" {
		return hooks.Change{}, errors.New("install needs the skein binary")
	}
	gd, err := GlobalDir()
	if err != nil {
		return hooks.Change{}, err
	}
	home := filepath.Dir(filepath.Dir(gd))
	current, set, err := globalHooksPath(ctx, home)
	if err != nil {
		return hooks.Change{}, err
	}
	if set && !samePath(current, gd) {
		return hooks.Change{}, &UnmanagedError{Dir: current, Binary: o.Binary, Global: true}
	}
	ch := hooks.Change{Harness: Harness, Scope: ScopeGlobal, Path: gd, DryRun: o.DryRun}
	type write struct{ path, script string }
	var writes []write
	for _, name := range HookNames {
		path := filepath.Join(gd, name)
		script := GlobalScript(o.Binary, name)
		e := hooks.EventChange{Event: name, Command: command(o.Binary, name)}
		_, ours, found, err := owned(path)
		if err != nil {
			return ch, err
		}
		switch {
		case !found:
			e.Action = hooks.ActionAdded
		case !ours:
			return hooks.Change{}, fmt.Errorf("%s is not skein's; move it away", path)
		default:
			b, err := os.ReadFile(path)
			if err != nil {
				return ch, err
			}
			e.Action = hooks.ActionUpdated
			if string(b) == script {
				e.Action = hooks.ActionUnchanged
			}
		}
		ch.Events = append(ch.Events, e)
		if e.Action != hooks.ActionUnchanged {
			writes = append(writes, write{path, script})
		}
	}
	hp := hooks.EventChange{Event: HooksPathKey, Action: hooks.ActionUnchanged, Command: gd}
	if !set {
		hp.Action = hooks.ActionAdded
	}
	ch.Events = append(ch.Events, hp)
	ch.Changed = len(writes) > 0 || !set
	if o.DryRun || !ch.Changed {
		return ch, nil
	}
	if err := os.MkdirAll(gd, 0o755); err != nil {
		return ch, err
	}
	for _, w := range writes {
		if err := writeHook(w.path, w.script); err != nil {
			return ch, err
		}
	}
	if !set {
		if _, err := gitrepo.Git(ctx, home, "config", "--global", HooksPathKey, gd); err != nil {
			return ch, err
		}
	}
	return ch, nil
}

// UninstallGlobal removes skein's global hooks, and ~/.skein/git-hooks
// when nothing else is left in it, and unsets the global core.hooksPath
// only when it still points there. No other setting is touched.
func UninstallGlobal(ctx context.Context, o hooks.InstallOptions) (hooks.Change, error) {
	gd, err := GlobalDir()
	if err != nil {
		return hooks.Change{}, err
	}
	home := filepath.Dir(filepath.Dir(gd))
	current, set, err := globalHooksPath(ctx, home)
	if err != nil {
		return hooks.Change{}, err
	}
	ch := hooks.Change{Harness: Harness, Scope: ScopeGlobal, Path: gd, DryRun: o.DryRun}
	var remove []string
	for _, name := range HookNames {
		path := filepath.Join(gd, name)
		cmd, ours, found, err := owned(path)
		if err != nil {
			return ch, err
		}
		e := hooks.EventChange{Event: name, Action: hooks.ActionAbsent, Command: cmd}
		switch {
		case ours:
			e.Action = hooks.ActionRemoved
			remove = append(remove, path)
		case found:
			ch.Warnings = append(ch.Warnings, fmt.Sprintf("%s is not skein's, so it stays", path))
		}
		ch.Events = append(ch.Events, e)
	}
	ours := set && samePath(current, gd)
	hp := hooks.EventChange{Event: HooksPathKey, Action: hooks.ActionAbsent}
	switch {
	case ours:
		hp.Action, hp.Command = hooks.ActionRemoved, current
	case set:
		ch.Warnings = append(ch.Warnings, fmt.Sprintf("the global %s is %s, not skein's, so it stays", HooksPathKey, current))
	}
	ch.Events = append(ch.Events, hp)
	ch.Changed = len(remove) > 0 || ours
	if o.DryRun || !ch.Changed {
		return ch, nil
	}
	// Unset first, so git never points at a directory without hooks.
	if ours {
		if _, err := gitrepo.Git(ctx, home, "config", "--global", "--unset", HooksPathKey); err != nil {
			return ch, err
		}
	}
	for _, p := range remove {
		if err := os.Remove(p); err != nil {
			return ch, err
		}
	}
	// Remove fails, and leaves the directory, when anything else is in it.
	if err := os.Remove(gd); err == nil || os.IsNotExist(err) {
		return ch, nil
	}
	ch.Warnings = append(ch.Warnings, fmt.Sprintf("%s holds other files, so it stays", gd))
	return ch, nil
}

// StatusGlobal reports which of skein's global hooks are installed and
// whether git runs them.
func StatusGlobal(ctx context.Context) (hooks.Status, error) {
	gd, err := GlobalDir()
	if err != nil {
		return hooks.Status{}, err
	}
	current, set, err := globalHooksPath(ctx, filepath.Dir(filepath.Dir(gd)))
	if err != nil {
		return hooks.Status{}, err
	}
	st := hooks.Status{Harness: Harness, Scope: ScopeGlobal, Path: gd, Exists: exists(gd)}
	installed := false
	for _, name := range HookNames {
		path := filepath.Join(gd, name)
		cmd, ours, found, err := owned(path)
		if err != nil {
			return st, err
		}
		es := hooks.EventStatus{Event: name, Installed: ours, Commands: []string{}}
		switch {
		case ours:
			es.Commands = []string{cmd}
			installed = true
		case found:
			es.State = "another hook is installed"
		}
		st.Events = append(st.Events, es)
	}
	switch {
	case set && !samePath(current, gd):
		if installed {
			st.Warnings = append(st.Warnings, fmt.Sprintf("the global %s is %s, so git does not run these hooks", HooksPathKey, current))
		}
	case !set && installed:
		st.Warnings = append(st.Warnings, fmt.Sprintf("the global %s is not set, so git does not run these hooks", HooksPathKey))
	case set && !installed:
		st.Warnings = append(st.Warnings, fmt.Sprintf("the global %s points here, but skein's hooks are missing", HooksPathKey))
	}
	return st, nil
}
