package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/hooks"
	"github.com/allanclempe/skein/skills"
)

type skillFlags struct {
	harness string
	scope   string
	dryRun  bool
	jsonOut bool
}

type skillChange struct {
	Harness string      `json:"harness"`
	Scope   hooks.Scope `json:"scope"`
	Path    string      `json:"path"`
	Action  string      `json:"action"`
	DryRun  bool        `json:"dry_run"`
	Changed bool        `json:"changed"`
}

type skillStatus struct {
	Harness   string      `json:"harness"`
	Scope     hooks.Scope `json:"scope"`
	Path      string      `json:"path"`
	Installed bool        `json:"installed"`
	UpToDate  bool        `json:"up_to_date"`
}

func newSkillCmd() *cobra.Command {
	f := &skillFlags{}
	cmd := &cobra.Command{
		Use:   "skill",
		Short: "Install, remove or check the optional /skein agent skill",
		Long: `Install, remove or check the optional /skein skill (SKILL.md) that gives
explicit /skein switch, /skein new, /skein off and /skein find control inside
Claude Code, Codex and Antigravity CLI sessions (ADR 0037, ADR 0039).

Without --harness, every harness installed for this user is targeted: Claude
Code (~/.claude/skills/skein/SKILL.md, or $CLAUDE_CONFIG_DIR), Codex
(~/.codex/skills/skein/SKILL.md, or $CODEX_HOME) and Antigravity CLI
(~/.gemini/config/skills/skein/SKILL.md). Use --scope project to install into
the current project's .claude/skills/skein, .codex/skills/skein or
.agents/skills/skein.`,
		Annotations: skipInit(),
		Args:        cobra.NoArgs,
	}
	pf := cmd.PersistentFlags()
	pf.StringVar(&f.harness, "harness", "", "the harness: "+strings.Join(hooks.Names(), ", ")+" (default: every one installed)")
	pf.StringVar(&f.scope, "scope", "", "where to install: user (default) or project")
	pf.BoolVar(&f.jsonOut, "json", false, "print the result as JSON")

	install := &cobra.Command{
		Use:   "install [<harness>]",
		Short: "Install or update the /skein skill",
		Args:  cobra.MaximumNArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return runSkillChange(cmd, f, args, true) },
	}
	install.Flags().BoolVar(&f.dryRun, "dry-run", false, "report the change without writing it")

	uninstall := &cobra.Command{
		Use:   "uninstall [<harness>]",
		Short: "Remove the /skein skill",
		Args:  cobra.MaximumNArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return runSkillChange(cmd, f, args, false) },
	}
	uninstall.Flags().BoolVar(&f.dryRun, "dry-run", false, "report the change without writing it")

	status := &cobra.Command{
		Use:   "status [<harness>]",
		Short: "Report whether the /skein skill is installed",
		Args:  cobra.MaximumNArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return runSkillStatus(cmd, f, args) },
	}

	cmd.AddCommand(install, uninstall, status)
	return cmd
}

func skillPath(harness string, scope hooks.Scope, projectDir string) (string, error) {
	switch scope {
	case "", hooks.ScopeUser:
		switch harness {
		case "claude":
			dir, err := (hooks.Claude{}).ConfigDir()
			if err != nil {
				return "", err
			}
			return filepath.Join(dir, "skills", "skein", "SKILL.md"), nil
		case "codex":
			dir, err := (hooks.Codex{}).Home()
			if err != nil {
				return "", err
			}
			return filepath.Join(dir, "skills", "skein", "SKILL.md"), nil
		case "agy":
			dir, err := (hooks.Agy{}).ConfigDir()
			if err != nil {
				return "", err
			}
			return filepath.Join(dir, "skills", "skein", "SKILL.md"), nil
		default:
			return "", fmt.Errorf("unknown harness %q: want one of %s", harness, strings.Join(hooks.Names(), ", "))
		}
	case hooks.ScopeProject:
		if projectDir == "" {
			return "", errors.New("the project scope needs a project directory")
		}
		switch harness {
		case "claude":
			return filepath.Join(projectDir, ".claude", "skills", "skein", "SKILL.md"), nil
		case "codex":
			return filepath.Join(projectDir, ".codex", "skills", "skein", "SKILL.md"), nil
		case "agy":
			return filepath.Join(projectDir, ".agents", "skills", "skein", "SKILL.md"), nil
		default:
			return "", fmt.Errorf("unknown harness %q: want one of %s", harness, strings.Join(hooks.Names(), ", "))
		}
	default:
		return "", fmt.Errorf("--scope %q: want user or project", scope)
	}
}

func selectSkillHarnesses(cmd *cobra.Command, f *skillFlags, args []string) ([]hooks.Harness, hooks.Scope, string, error) {
	name := f.harness
	if len(args) > 0 {
		if name != "" && name != args[0] {
			return nil, "", "", fmt.Errorf("give the harness once, not both --harness %s and %s", name, args[0])
		}
		name = args[0]
	}
	scope, err := hooks.ParseScope(f.scope)
	if err != nil {
		return nil, "", "", err
	}
	if scope == hooks.ScopeLocal {
		return nil, "", "", errors.New("--scope local is not supported for skills: use user or project")
	}
	var projectDir string
	if scope == hooks.ScopeProject {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, "", "", err
		}
		if info, err := gitrepo.Inspect(cmd.Context(), cwd); err == nil && info.Worktree != "" {
			projectDir = info.Worktree
		} else {
			projectDir = cwd
		}
	}
	if name != "" {
		h, err := hooks.Lookup(name)
		if err != nil {
			return nil, "", "", err
		}
		return []hooks.Harness{h}, scope, projectDir, nil
	}
	detected := hooks.Detect()
	if len(detected) == 0 {
		return nil, "", "", fmt.Errorf("no supported harness detected; pass --harness (%s)", strings.Join(hooks.Names(), ", "))
	}
	return detected, scope, projectDir, nil
}

func runSkillChange(cmd *cobra.Command, f *skillFlags, args []string, install bool) error {
	hs, scope, projectDir, err := selectSkillHarnesses(cmd, f, args)
	if err != nil {
		return err
	}
	changes := make([]skillChange, 0, len(hs))
	for _, h := range hs {
		p, err := skillPath(h.Name(), scope, projectDir)
		if err != nil {
			return err
		}
		var ch skillChange
		if install {
			ch, err = installSkillFile(h.Name(), scope, p, f.dryRun)
		} else {
			ch, err = uninstallSkillFile(h.Name(), scope, p, f.dryRun)
		}
		if err != nil {
			return err
		}
		changes = append(changes, ch)
	}
	if f.jsonOut {
		return writeJSON(cmd.OutOrStdout(), changes)
	}
	for _, ch := range changes {
		dry := ""
		if ch.DryRun {
			dry = " (dry run)"
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s (%s): %s %s%s\n", ch.Harness, ch.Scope, ch.Action, ch.Path, dry)
	}
	return nil
}

func installSkillFile(harness string, scope hooks.Scope, path string, dryRun bool) (skillChange, error) {
	ch := skillChange{Harness: harness, Scope: scope, Path: path, DryRun: dryRun}
	existing, err := os.ReadFile(path)
	switch {
	case err == nil && string(existing) == skills.SkeinSKILL:
		ch.Action = hooks.ActionUnchanged
		return ch, nil
	case err == nil:
		ch.Action = hooks.ActionUpdated
		ch.Changed = true
	case errors.Is(err, fs.ErrNotExist):
		ch.Action = hooks.ActionAdded
		ch.Changed = true
	default:
		return skillChange{}, err
	}
	if dryRun {
		return ch, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return skillChange{}, err
	}
	if err := os.WriteFile(path, []byte(skills.SkeinSKILL), 0o644); err != nil {
		return skillChange{}, err
	}
	return ch, nil
}

func uninstallSkillFile(harness string, scope hooks.Scope, path string, dryRun bool) (skillChange, error) {
	ch := skillChange{Harness: harness, Scope: scope, Path: path, DryRun: dryRun}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		ch.Action = hooks.ActionAbsent
		return ch, nil
	} else if err != nil {
		return skillChange{}, err
	}
	ch.Action = hooks.ActionRemoved
	ch.Changed = true
	if dryRun {
		return ch, nil
	}
	if err := os.Remove(path); err != nil {
		return skillChange{}, err
	}
	// Best-effort removal of now-empty skills/skein directory.
	_ = os.Remove(filepath.Dir(path))
	return ch, nil
}

func runSkillStatus(cmd *cobra.Command, f *skillFlags, args []string) error {
	hs, scope, projectDir, err := selectSkillHarnesses(cmd, f, args)
	if err != nil {
		return err
	}
	statuses := make([]skillStatus, 0, len(hs))
	for _, h := range hs {
		p, err := skillPath(h.Name(), scope, projectDir)
		if err != nil {
			return err
		}
		st := skillStatus{Harness: h.Name(), Scope: scope, Path: p}
		if raw, err := os.ReadFile(p); err == nil {
			st.Installed = true
			st.UpToDate = string(raw) == skills.SkeinSKILL
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		statuses = append(statuses, st)
	}
	if f.jsonOut {
		return writeJSON(cmd.OutOrStdout(), statuses)
	}
	for _, st := range statuses {
		state := "not installed"
		if st.Installed {
			if st.UpToDate {
				state = "installed"
			} else {
				state = "installed (outdated)"
			}
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s (%s): %s (%s)\n", st.Harness, st.Scope, state, st.Path)
	}
	return nil
}
