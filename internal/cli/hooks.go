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
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/hooks"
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

Claude Code's events are session-start, user-prompt, stop and session-end
(its own names, such as SessionStart, work too). session-start records the
thread and its task and tells the agent both; user-prompt suggests the tasks
of ticket keys the prompt names, without storing the prompt; stop and
session-end start a detached worker (--worker) that records the session's
usage from its transcript (ADR 0017).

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
		Config: cfg,
		Log:    log,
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
}

func newHooksCmd() *cobra.Command {
	f := &hooksFlags{}
	cmd := &cobra.Command{
		Use:   "hooks",
		Short: "Install, remove or check skein's hooks in a harness",
		Long: `Install, remove or check the hooks through which a harness runs
` + "`skein hook`" + ` on session start, prompt submit, stop and session end (ADR 0016).

Claude Code's hooks go in ~/.claude/settings.json ($CLAUDE_CONFIG_DIR when
set) with --scope user (the default), .claude/settings.json of the project
with --scope project, or .claude/settings.local.json with --scope local. The
project is the git worktree the command runs in, else the current directory.
Every other setting and hook in the file is kept as it is.`,
		Args: cobra.NoArgs,
	}
	pf := cmd.PersistentFlags()
	pf.StringVar(&f.harness, "harness", "claude", "the harness: "+fmt.Sprint(hooks.Names()))
	pf.StringVar(&f.scope, "scope", "", "the settings file: user, project or local")
	pf.BoolVar(&f.jsonOut, "json", false, "print the result as JSON")

	install := &cobra.Command{
		Use:   "install",
		Short: "Add skein's hooks, or update them in place",
		Long: `Add skein's hooks to the harness's settings, or update the ones already there,
so running it again changes nothing. Hooks run bare ` + "`skein`" + ` when it is on PATH,
else this executable's path; --binary names another path, which is quoted for
the shell as needed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runHooksChange(cmd, f, true) },
	}
	install.Flags().StringVar(&f.binary, "binary", "", "how hooks run skein (default: skein when on PATH, else this executable)")
	install.Flags().BoolVar(&f.dryRun, "dry-run", false, "report the change without writing it")

	uninstall := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove skein's hooks, and only them",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runHooksChange(cmd, f, false) },
	}
	uninstall.Flags().BoolVar(&f.dryRun, "dry-run", false, "report the change without writing it")

	status := &cobra.Command{
		Use:   "status",
		Short: "Show which of skein's hooks are installed",
		Long:  "Show which of skein's hooks are installed, in every scope unless --scope names one.",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return runHooksStatus(cmd, f) },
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

func runHooksChange(cmd *cobra.Command, f *hooksFlags, install bool) error {
	h, err := hooks.Lookup(f.harness)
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
	var ch hooks.Change
	if install {
		o.Binary = hooks.ShellQuote(f.binary)
		if f.binary == "" {
			if o.Binary, err = hooks.ResolveBinary(exec.LookPath, os.Executable); err != nil {
				return err
			}
		}
		ch, err = h.Install(o)
	} else {
		ch, err = h.Uninstall(o)
	}
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if f.jsonOut {
		return writeJSON(out, ch)
	}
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
	return tw.Flush()
}

func runHooksStatus(cmd *cobra.Command, f *hooksFlags) error {
	h, err := hooks.Lookup(f.harness)
	if err != nil {
		return err
	}
	scopes := []hooks.Scope{hooks.ScopeUser, hooks.ScopeProject, hooks.ScopeLocal}
	if f.scope != "" {
		s, err := hooks.ParseScope(f.scope)
		if err != nil {
			return err
		}
		scopes = []hooks.Scope{s}
	}
	var all []hooks.Status
	for _, s := range scopes {
		o, err := installOptions(cmd.Context(), f, s)
		if err != nil {
			return err
		}
		st, err := h.Status(o)
		if err != nil {
			return err
		}
		all = append(all, st)
	}
	out := cmd.OutOrStdout()
	if f.jsonOut {
		return writeJSON(out, all)
	}
	tw := newTable(out)
	for _, st := range all {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", st.Harness, st.Scope, st.Path)
		for _, e := range st.Events {
			state, cmdline := "missing", ""
			if e.Installed {
				state, cmdline = "installed", e.Commands[0]
			}
			if len(e.Commands) > 1 {
				state = fmt.Sprintf("installed %d times", len(e.Commands))
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\n", e.Event, state, cmdline)
		}
	}
	return tw.Flush()
}
