package githook

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/hooks"
)

// Harness is the name git hooks go by in `skein hooks` and `skein hook`.
const Harness = "git"

// ScopeRepo is the only scope of git hooks: one repository.
const ScopeRepo hooks.Scope = "repo"

// HookNames are the git hooks skein installs, in the order they run.
var HookNames = []string{"commit-msg", "post-commit"}

// ChainedSuffix is appended to the name of a hook skein's replaces; skein's
// runs it first and keeps its exit code.
const ChainedSuffix = ".skein-chained"

// marker starts the line that marks a hook as skein's and holds the
// command it runs.
const marker = "# skein-hook: "

// command is the command line the hook name runs, binary as the shell
// reads it.
func command(binary, name string) string { return binary + " hook git " + name }

// Script is the POSIX sh hook name that runs binary. It runs the hook it
// chained first, when there is one, and exits with its code; skein itself
// never fails the commit. commit-msg adds the trailer only when the
// chained hook accepted the message.
func Script(binary, name string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString(marker + command(binary, name) + "\n")
	b.WriteString("# Installed by `skein hooks install --harness git`; `skein hooks uninstall --harness git`\n")
	b.WriteString("# removes it and restores the hook it chained. It never fails the commit (ADR 0022).\n")
	b.WriteString("status=0\n")
	b.WriteString(`chained="$0` + ChainedSuffix + "\"\n")
	b.WriteString("if [ -x \"$chained\" ]; then\n\t\"$chained\" \"$@\" || status=$?\nfi\n")
	run := command(binary, name)
	if name == "commit-msg" {
		b.WriteString("if [ \"$status\" -eq 0 ]; then\n\t" + run + " \"$1\" </dev/null >/dev/null 2>&1 || true\nfi\n")
	} else {
		b.WriteString(run + " </dev/null >/dev/null 2>&1 || true\n")
	}
	b.WriteString("exit \"$status\"\n")
	return b.String()
}

// UnmanagedError is returned when a repository's hooks live outside its
// git directory (core.hooksPath, such as .husky), or the global
// core.hooksPath points at another directory than skein's, which skein
// does not write to.
type UnmanagedError struct {
	Dir    string
	Binary string
	// Global is set when Dir is the global core.hooksPath.
	Global bool
}

func (e *UnmanagedError) Error() string {
	bin := e.Binary
	if bin == "" {
		bin = "skein"
	}
	setting := "core.hooksPath"
	if e.Global {
		setting = "global core.hooksPath"
	}
	return fmt.Sprintf("hooks run from %s (%s), which skein does not manage; add `%s \"$1\" || true` to its commit-msg and `%s || true` to its post-commit",
		e.Dir, setting, command(bin, "commit-msg"), command(bin, "post-commit"))
}

// hooksDir returns the directory of the hooks of the repository dir is in,
// and whether it is inside the repository's git directory, where skein may
// manage hooks. When git runs skein's global hooks (ADR 0030), it is the
// repository's own <git-common-dir>/hooks, which they run first.
func hooksDir(ctx context.Context, dir string) (string, bool, error) {
	out, err := gitrepo.Git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", "hooks", "--git-common-dir")
	lines := strings.Split(out, "\n")
	if err != nil || len(lines) != 2 {
		return "", false, fmt.Errorf("%s: %w", dir, gitrepo.ErrNotRepo)
	}
	hd, common := filepath.Clean(lines[0]), filepath.Clean(lines[1])
	if isGlobalDir(hd) {
		return filepath.Join(common, "hooks"), true, nil
	}
	rel, err := filepath.Rel(common, hd)
	managed := err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	return hd, managed, nil
}

// owned returns the command skein's hook at path runs, and whether the
// file is skein's; exists is false when there is no file.
func owned(path string) (cmd string, ours, exists bool, err error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, true, err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for i := 0; i < 3 && sc.Scan(); i++ {
		if c, ok := strings.CutPrefix(sc.Text(), marker); ok {
			return c, true, true, nil
		}
	}
	return "", false, true, nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Install adds skein's commit-msg and post-commit hooks to the repository
// dir is in, or updates them in place. A hook that is not skein's is
// renamed to <name>.skein-chained and run by skein's. Hooks outside the
// git directory (core.hooksPath) are refused with an *UnmanagedError.
func Install(ctx context.Context, dir string, o hooks.InstallOptions) (hooks.Change, error) {
	if o.Binary == "" {
		return hooks.Change{}, errors.New("install needs the skein binary")
	}
	hd, managed, err := hooksDir(ctx, dir)
	if err != nil {
		return hooks.Change{}, err
	}
	if !managed {
		return hooks.Change{}, &UnmanagedError{Dir: hd, Binary: o.Binary}
	}
	ch := hooks.Change{Harness: Harness, Scope: ScopeRepo, Path: hd, DryRun: o.DryRun}
	if !o.DryRun {
		if err := os.MkdirAll(hd, 0o755); err != nil {
			return ch, err
		}
	}
	for _, name := range HookNames {
		path := filepath.Join(hd, name)
		script := Script(o.Binary, name)
		e := hooks.EventChange{Event: name, Command: command(o.Binary, name)}
		_, ours, found, err := owned(path)
		if err != nil {
			return ch, err
		}
		chain := false
		switch {
		case !found:
			e.Action = hooks.ActionAdded
		case ours:
			b, err := os.ReadFile(path)
			if err != nil {
				return ch, err
			}
			e.Action = hooks.ActionUpdated
			if string(b) == script {
				e.Action = hooks.ActionUnchanged
			}
		default:
			if exists(path + ChainedSuffix) {
				return ch, fmt.Errorf("both %s and %s exist and neither is skein's; move one away", path, path+ChainedSuffix)
			}
			e.Action, chain = hooks.ActionAdded, true
			ch.Warnings = append(ch.Warnings, fmt.Sprintf("the existing %s hook runs first, as %s", name, name+ChainedSuffix))
		}
		ch.Events = append(ch.Events, e)
		if e.Action == hooks.ActionUnchanged {
			continue
		}
		ch.Changed = true
		if o.DryRun {
			continue
		}
		if chain {
			if err := os.Rename(path, path+ChainedSuffix); err != nil {
				return ch, err
			}
		}
		if err := writeHook(path, script); err != nil {
			return ch, err
		}
	}
	return ch, nil
}

// writeHook writes an executable hook through a temporary file, so git
// never runs half of it.
func writeHook(path, script string) error {
	tmp := path + ".skein-tmp"
	if err := os.WriteFile(tmp, []byte(script), 0o755); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Uninstall removes skein's hooks from the repository dir is in, and only
// them, and puts back the hooks they chained.
func Uninstall(ctx context.Context, dir string, o hooks.InstallOptions) (hooks.Change, error) {
	hd, _, err := hooksDir(ctx, dir)
	if err != nil {
		return hooks.Change{}, err
	}
	ch := hooks.Change{Harness: Harness, Scope: ScopeRepo, Path: hd, DryRun: o.DryRun}
	for _, name := range HookNames {
		path := filepath.Join(hd, name)
		cmd, ours, found, err := owned(path)
		if err != nil {
			return ch, err
		}
		chained := exists(path + ChainedSuffix)
		e := hooks.EventChange{Event: name, Action: hooks.ActionAbsent, Command: cmd}
		switch {
		case ours || (!found && chained):
			e.Action = hooks.ActionRemoved
		case chained:
			ch.Warnings = append(ch.Warnings, fmt.Sprintf("%s is not skein's, so %s stays where it is", path, name+ChainedSuffix))
		}
		ch.Events = append(ch.Events, e)
		if e.Action != hooks.ActionRemoved {
			continue
		}
		ch.Changed = true
		if o.DryRun {
			continue
		}
		if ours {
			if err := os.Remove(path); err != nil {
				return ch, err
			}
		}
		if chained {
			if err := os.Rename(path+ChainedSuffix, path); err != nil {
				return ch, err
			}
		}
	}
	return ch, nil
}

// Status reports which of skein's hooks the repository dir is in has.
func Status(ctx context.Context, dir string) (hooks.Status, error) {
	hd, managed, err := hooksDir(ctx, dir)
	if err != nil {
		return hooks.Status{}, err
	}
	st := hooks.Status{Harness: Harness, Scope: ScopeRepo, Path: hd, Exists: exists(hd)}
	if !managed {
		st.Warnings = append(st.Warnings, (&UnmanagedError{Dir: hd}).Error())
	}
	for _, name := range HookNames {
		path := filepath.Join(hd, name)
		cmd, ours, found, err := owned(path)
		if err != nil {
			return st, err
		}
		es := hooks.EventStatus{Event: name, Installed: ours, Commands: []string{}}
		switch {
		case ours:
			es.Commands = []string{cmd}
			if exists(path + ChainedSuffix) {
				es.State = "runs " + name + ChainedSuffix + " first"
			}
		case found:
			es.State = "another hook is installed"
		}
		st.Events = append(st.Events, es)
	}
	return st, nil
}
