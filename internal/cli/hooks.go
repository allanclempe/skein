package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/githook"
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/hooks"
	"github.com/allanclempe/skein/internal/live"
	"github.com/allanclempe/skein/internal/pr"
	"github.com/allanclempe/skein/internal/task"
)

// hookFlags are the flags of `skein hook`.
type hookFlags struct {
	// worker runs the detached work of an event instead of the hook.
	worker bool
	// payload is the worker's input, from hooks.EncodePayload.
	payload string
}

func newHookCmd(opts *options) *cobra.Command {
	f := &hookFlags{}
	cmd := &cobra.Command{
		Use:   "hook <harness> [<event>]",
		Short: "Handle a harness hook (run by the harness, not by hand)",
		Long: `Handle one hook event of a harness: read its JSON input on stdin and print
what the harness should pass on to the agent, if anything. The event defaults
to the one the input names. ` + "`skein hooks install`" + ` sets harnesses up to run it.

The harnesses are claude (Claude Code), codex (Codex CLI) and agy (Antigravity
CLI); claude and codex use session-start, user-prompt, stop and session-end,
agy uses session-start, pre-invocation and stop (their native names, such as
SessionStart, work too). session-start records the thread and its task and
tells the agent both; user-prompt / pre-invocation update live state, follow
mid-session worktree/branch moves, and suggest tasks of ticket keys the prompt
names; stop and session-end start a detached worker (--worker) that records the
session's usage from its transcript, which for Codex and agy is looked up by
session id when the input names none (ADR 0017, ADR 0018, ADR 0039), then
starts ` + "`skein sync --background`" + ` when a sync remote is set and auto_sync is on (ADR 0026).

` + "`skein hook git commit-msg <file>`" + ` adds a Skein-Task trailer naming the task of
the commit being made, and ` + "`skein hook git post-commit`" + ` links the commit just
made to the tasks its trailers name (ADR 0021, ADR 0022).

It always exits 0 and prints nothing when anything goes wrong: errors, panics
and timeouts go to hook.log in the data directory. Before ` + "`skein init`" + ` it
does nothing at all.`,
		Annotations:        skipInit(),
		Args:               cobra.ArbitraryArgs,
		FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true},
		RunE: func(cmd *cobra.Command, args []string) error {
			runHook(cmd.Context(), opts, f, args, cmd.InOrStdin(), cmd.OutOrStdout())
			return nil
		},
	}
	cmd.AddCommand(newHookGitCmd(opts))
	cmd.Flags().BoolVar(&f.worker, "worker", false, "run the detached work of the event (started by the hook itself)")
	cmd.Flags().StringVar(&f.payload, "payload-b64", "", "the worker's input")
	_ = cmd.Flags().MarkHidden("worker")
	_ = cmd.Flags().MarkHidden("payload-b64")
	return cmd
}

// spawnWorker starts `skein hook <harness> <event> --worker` detached,
// for the same data directory. Tests replace it.
var spawnWorker = func(home string, in hooks.HookInput) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"--home", home, "hook", in.Harness, in.NativeEvent, "--worker", "--payload-b64", hooks.EncodePayload(in)}
	_, err = hooks.SpawnDetached(exe, args, "", nil)
	return err
}

// newCapture returns live capture over the data directory home, opening it
// only when a handler needs it.
func newCapture(home string, cfg *config.Config, log *hooks.Logger) *hooks.Capture {
	return &hooks.Capture{
		Config:      cfg,
		Log:         log,
		LiveDir:     live.Dir(home),
		PRStatePath: pr.StatePath(home),
		Open: func(ctx context.Context) (*hooks.Data, func() error, error) {
			d, err := openData(ctx, &options{home: home})
			if err != nil {
				return nil, nil, err
			}
			tasks := d.tasks()
			// Hooks fail open: a broken price table leaves costs to the
			// built-in snapshot, or unknown (ADR 0015).
			if prices, _ := loadPricesLeniently(home, cfg); prices != nil {
				tasks.Estimate = task.TableEstimator(prices)
			}
			return &hooks.Data{Home: home, Store: d.store, Index: d.index, Tasks: tasks}, d.Close, nil
		},
		Spawn: func(in hooks.HookInput) error { return spawnWorker(home, in) },
	}
}

// runHook runs one hook, or one worker, failing open: it returns without
// output whatever happens.
func runHook(ctx context.Context, opts *options, f *hookFlags, args []string, stdin io.Reader, stdout io.Writer) {
	var log *hooks.Logger
	defer func() {
		if r := recover(); r != nil {
			log.Printf("hook %v: panic: %v", args, r)
		}
	}()
	home, err := config.ResolveHome(opts.home)
	if err != nil {
		return
	}
	cfg, err := config.Load(home)
	if err != nil {
		if !errors.Is(err, config.ErrNotInitialized) {
			hooks.NewLogger(home).Printf("hook %v: %v", args, err)
		}
		return
	}
	log = hooks.NewLogger(home)
	if len(args) == 0 {
		log.Printf("hook: no harness named")
		return
	}
	h, err := hooks.Lookup(args[0])
	if err != nil {
		log.Printf("hook: %v", err)
		return
	}
	native := ""
	if len(args) > 1 {
		native = args[1]
	}
	capture := newCapture(home, cfg, log)
	if f.worker {
		runWorker(ctx, capture, h, native, f.payload, log)
		startBackgroundSync(home, cfg, log)
		return
	}
	hooks.Run(ctx, h, capture.Dispatcher(), native, stdin, stdout, log)
}

// runWorker runs the detached work of an event within hooks.WorkerBudget,
// logging what goes wrong.
func runWorker(ctx context.Context, c *hooks.Capture, h hooks.Harness, native, payload string, log *hooks.Logger) {
	label := h.Name() + " " + native + " worker"
	hooks.RunSafe(ctx, io.Discard, hooks.WorkerBudget, log, label, func(ctx context.Context) ([]byte, error) {
		in, err := hooks.DecodePayload(payload)
		if err != nil {
			return nil, err
		}
		if in.Harness != h.Name() {
			return nil, fmt.Errorf("payload of harness %q", in.Harness)
		}
		_, err = c.Work(ctx, in)
		return nil, err
	})
}

// hooksFlags are the flags of `skein hooks` and its subcommands.
type hooksFlags struct {
	harness string
	scope   string
	binary  string
	dryRun  bool
	jsonOut bool
	// global sets up git hooks for every repository (ADR 0030).
	global bool
}

func newHooksCmd() *cobra.Command {
	f := &hooksFlags{}
	cmd := &cobra.Command{
		Use:   "hooks",
		Short: "Install, remove or check skein's hooks in a harness or git repository",
		Long: `Install, remove or check the hooks through which a harness runs
` + "`skein hook`" + ` on session start, prompt submit, stop and session end (ADR 0016).

Without --harness, every harness installed for this user is set up: Claude
Code when ~/.claude ($CLAUDE_CONFIG_DIR) exists, Codex when ~/.codex
($CODEX_HOME) does, and Antigravity CLI when ~/.gemini/antigravity-cli does.
Git hooks are never set up that way: they are opt-in, per repository, with
--harness git (or ` + "`skein hooks install git`" + `).

Claude Code's hooks go in ~/.claude/settings.json ($CLAUDE_CONFIG_DIR when
set) with --scope user (the default), .claude/settings.json of the project
with --scope project, or .claude/settings.local.json with --scope local.
Codex's go in ~/.codex/hooks.json ($CODEX_HOME when set) or .codex/hooks.json
of the project; Codex runs them only once trusted with /hooks in Codex, and
skein never edits its config.toml, only reads it to warn when hooks are off
or wait for review (ADR 0018). Antigravity CLI's go in
~/.gemini/config/hooks.json or .agents/hooks.json of the project, under the
"skein" entry (ADR 0039). The project is the git worktree the command
runs in, else the current directory. Every other setting and hook in the
file is kept as it is.

--harness git installs commit-msg and post-commit hooks in the git
repository the command runs in, which add a Skein-Task trailer to each
commit whose session or branch resolves to a task and link the commit to it
(ADR 0022). A hook already there is kept as <name>.skein-chained and run
first, with its exit code kept; uninstall puts it back. Hooks that live
outside the git directory (core.hooksPath, such as .husky) are left alone:
install prints the line to add to them instead. Turn trailers off for a
repository with ` + "`git config --local skein.trailers false`" + `, or for one
commit with SKEIN_NO_TRAILER=1.

--harness git --global installs them for every repository instead: in
~/.skein/git-hooks, with the global core.hooksPath pointing there. They run
each repository's own .git/hooks hook first, with its exit code kept, and
run skein only when that hook is not skein's per-repository one. A global
core.hooksPath already set to another directory is left alone: install
prints the line to add to its hooks instead. Uninstall --global unsets
core.hooksPath only while it points at ~/.skein/git-hooks. A repository's
own core.hooksPath (.husky, lefthook) still wins over the global one
(ADR 0030).`,
		Args: cobra.NoArgs,
	}
	pf := cmd.PersistentFlags()
	pf.StringVar(&f.harness, "harness", "", "the harness: "+fmt.Sprint(hooks.Names())+" (default: every one installed), or "+githook.Harness+" for this repository's git hooks")
	pf.StringVar(&f.scope, "scope", "", "the settings file: user, project or local")
	pf.BoolVar(&f.jsonOut, "json", false, "print the result as JSON")

	install := &cobra.Command{
		Use:   "install [<harness>]",
		Short: "Add skein's hooks, or update them in place",
		Long: `Add skein's hooks to the harness's settings, or update the ones already there,
so running it again changes nothing. Hooks run bare ` + "`skein`" + ` when it is on PATH,
else this executable's path; --binary names another path, which is quoted for
the shell as needed. The harness may be named as an argument instead of with
--harness.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runHooksChange(cmd, f, args, true) },
	}
	install.Flags().StringVar(&f.binary, "binary", "", "how hooks run skein (default: skein when on PATH, else this executable)")
	install.Flags().BoolVar(&f.dryRun, "dry-run", false, "report the change without writing it")
	install.Flags().BoolVar(&f.global, "global", false, "git hooks for every repository, through the global core.hooksPath")

	uninstall := &cobra.Command{
		Use:   "uninstall [<harness>]",
		Short: "Remove skein's hooks, and only them",
		Args:  cobra.MaximumNArgs(1),
		RunE:  func(cmd *cobra.Command, args []string) error { return runHooksChange(cmd, f, args, false) },
	}
	uninstall.Flags().BoolVar(&f.dryRun, "dry-run", false, "report the change without writing it")
	uninstall.Flags().BoolVar(&f.global, "global", false, "the git hooks for every repository, and the global core.hooksPath")

	status := &cobra.Command{
		Use:   "status [<harness>]",
		Short: "Show which of skein's hooks are installed",
		Long: `Show which of skein's hooks are installed, in every scope unless --scope names
one, and for Codex whether each is trusted, disabled or waiting for review.
--harness git shows the git hooks of the repository the command runs in, when
it runs in one, and the global git hooks (--global).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runHooksStatus(cmd, f, args) },
	}
	cmd.AddCommand(install, uninstall, status)
	return cmd
}

// projectDir is the root of the git worktree the command runs in, else
// the current directory.
func projectDir(ctx context.Context) (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if info, _ := gitrepo.Inspect(ctx, wd); info.Worktree != "" {
		return info.Worktree, nil
	}
	return wd, nil
}

func installOptions(ctx context.Context, f *hooksFlags, scope hooks.Scope) (hooks.InstallOptions, error) {
	o := hooks.InstallOptions{Scope: scope, DryRun: f.dryRun}
	if scope != hooks.ScopeUser {
		dir, err := projectDir(ctx)
		if err != nil {
			return o, err
		}
		o.ProjectDir = dir
	}
	return o, nil
}

// selectHarnesses returns the harness --harness names, else the ones
// installed for this user; all of them when none is and all is set.
func selectHarnesses(name string, all bool) ([]hooks.Harness, error) {
	if name != "" {
		h, err := hooks.Lookup(name)
		if err != nil {
			return nil, err
		}
		return []hooks.Harness{h}, nil
	}
	if found := hooks.Detect(); len(found) > 0 {
		return found, nil
	}
	if !all {
		return nil, errors.New("found no harness to set up (no ~/.claude, ~/.codex or ~/.gemini/antigravity-cli); name one with --harness")
	}
	var out []hooks.Harness
	for _, n := range hooks.Names() {
		h, _ := hooks.Lookup(n)
		out = append(out, h)
	}
	return out, nil
}

// harnessArg merges the harness named as an argument into --harness.
func harnessArg(f *hooksFlags, args []string) error {
	if len(args) == 0 {
		return nil
	}
	if f.harness != "" && f.harness != args[0] {
		return fmt.Errorf("harness named twice: %q and --harness %q", args[0], f.harness)
	}
	f.harness = args[0]
	return nil
}

// binary is how installed hooks run skein: --binary, else skein when on
// PATH, else this executable.
func binary(f *hooksFlags) (string, error) {
	if f.binary != "" {
		return hooks.ShellQuote(f.binary), nil
	}
	return hooks.ResolveBinary(exec.LookPath, os.Executable)
}

// gitRepoDir is the directory the git hooks commands work on: the current
// one, which git finds the repository from.
func gitRepoDir(f *hooksFlags) (string, error) {
	if f.scope != "" {
		return "", fmt.Errorf("--scope does not apply to git hooks, which are per repository")
	}
	return os.Getwd()
}

func runGitHooksChange(cmd *cobra.Command, f *hooksFlags, install bool) error {
	dir, err := gitRepoDir(f)
	if err != nil {
		return err
	}
	o := hooks.InstallOptions{DryRun: f.dryRun}
	if install {
		if o.Binary, err = binary(f); err != nil {
			return err
		}
	}
	var ch hooks.Change
	switch {
	case install && f.global:
		ch, err = githook.InstallGlobal(cmd.Context(), o)
	case install:
		ch, err = githook.Install(cmd.Context(), dir, o)
	case f.global:
		ch, err = githook.UninstallGlobal(cmd.Context(), o)
	default:
		ch, err = githook.Uninstall(cmd.Context(), dir, o)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", githook.Harness, err)
	}
	out := cmd.OutOrStdout()
	if f.jsonOut {
		return writeJSON(out, []hooks.Change{ch})
	}
	return printChange(out, ch, install)
}

func runHooksChange(cmd *cobra.Command, f *hooksFlags, args []string, install bool) error {
	if err := harnessArg(f, args); err != nil {
		return err
	}
	if f.harness == githook.Harness {
		return runGitHooksChange(cmd, f, install)
	}
	if f.global {
		return fmt.Errorf("--global applies only to git hooks (skein hooks %s git --global)", cmd.Name())
	}
	hs, err := selectHarnesses(f.harness, false)
	if err != nil {
		return err
	}
	scope, err := hooks.ParseScope(f.scope)
	if err != nil {
		return err
	}
	o, err := installOptions(cmd.Context(), f, scope)
	if err != nil {
		return err
	}
	if install {
		if o.Binary, err = binary(f); err != nil {
			return err
		}
	}
	var changes []hooks.Change
	for _, h := range hs {
		var ch hooks.Change
		if install {
			ch, err = h.Install(o)
		} else {
			ch, err = h.Uninstall(o)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", h.Name(), err)
		}
		changes = append(changes, ch)
	}
	out := cmd.OutOrStdout()
	if f.jsonOut {
		return writeJSON(out, changes)
	}
	for _, ch := range changes {
		if err := printChange(out, ch, install); err != nil {
			return err
		}
	}
	return nil
}

func printChange(out io.Writer, ch hooks.Change, install bool) error {
	verb := map[bool]string{true: "Installed skein's %s hooks in", false: "Removed skein's %s hooks from"}[install]
	switch {
	case !ch.Changed && install:
		fmt.Fprintf(out, "skein's %s hooks are already installed in %s (%s scope)\n", ch.Harness, ch.Path, ch.Scope)
	case !ch.Changed:
		fmt.Fprintf(out, "No skein %s hooks in %s (%s scope)\n", ch.Harness, ch.Path, ch.Scope)
		return nil
	case ch.DryRun:
		fmt.Fprintf(out, "Would change %s (%s scope); nothing was written:\n", ch.Path, ch.Scope)
	default:
		fmt.Fprintf(out, verb+" %s (%s scope):\n", ch.Harness, ch.Path, ch.Scope)
	}
	tw := newTable(out)
	for _, e := range ch.Events {
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", e.Event, e.Action, e.Command)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	printWarnings(out, ch.Warnings)
	return nil
}

func printWarnings(out io.Writer, warnings []string) {
	for _, w := range warnings {
		fmt.Fprintf(out, "  warning: %s\n", w)
	}
}

func runHooksStatus(cmd *cobra.Command, f *hooksFlags, args []string) error {
	if err := harnessArg(f, args); err != nil {
		return err
	}
	all, err := hooksStatuses(cmd.Context(), f)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if f.jsonOut {
		if all == nil {
			all = []hooks.Status{}
		}
		return writeJSON(out, all)
	}
	for _, st := range all {
		tw := newTable(out)
		fmt.Fprintf(tw, "%s\t%s\t%s\n", st.Harness, st.Scope, st.Path)
		for _, e := range st.Events {
			state, cmdline := "missing", ""
			if e.Installed {
				state, cmdline = "installed", e.Commands[0]
			}
			if len(e.Commands) > 1 {
				state = fmt.Sprintf("installed %d times", len(e.Commands))
			}
			if e.State != "" {
				state += ", " + e.State
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\n", e.Event, state, cmdline)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		printWarnings(out, st.Warnings)
	}
	return nil
}

// hooksStatuses returns the status of every settings file, or of the git
// hooks, f selects.
func hooksStatuses(ctx context.Context, f *hooksFlags) ([]hooks.Status, error) {
	if f.harness == githook.Harness {
		dir, err := gitRepoDir(f)
		if err != nil {
			return nil, err
		}
		var all []hooks.Status
		st, err := githook.Status(ctx, dir)
		switch {
		case err == nil:
			all = append(all, st)
		case !errors.Is(err, gitrepo.ErrNotRepo):
			return nil, fmt.Errorf("%s: %w", githook.Harness, err)
		}
		gst, err := githook.StatusGlobal(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", githook.Harness, err)
		}
		return append(all, gst), nil
	}
	hs, err := selectHarnesses(f.harness, true)
	if err != nil {
		return nil, err
	}
	var only hooks.Scope
	if f.scope != "" {
		if only, err = hooks.ParseScope(f.scope); err != nil {
			return nil, err
		}
	}
	var all []hooks.Status
	for _, h := range hs {
		for _, s := range h.Scopes() {
			if only != "" && s != only {
				continue
			}
			o, err := installOptions(ctx, f, s)
			if err != nil {
				return nil, err
			}
			st, err := h.Status(o)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", h.Name(), err)
			}
			all = append(all, st)
		}
	}
	return all, nil
}
