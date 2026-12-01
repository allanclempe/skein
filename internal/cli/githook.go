package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/githook"
	"github.com/allanclempe/skein/internal/hooks"
)

func newCommitsCmd(opts *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "commits",
		Short: "Link commits to tasks by their Skein-Task trailers",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newCommitsScanCmd(opts))
	return cmd
}

func newCommitsScanCmd(opts *options) *cobra.Command {
	var (
		repoDir string
		scan    githook.ScanOptions
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Link the commits in a repository's history to the tasks their trailers name",
		Long: `Read the commits of a git repository that carry a Skein-Task trailer and link
each to the tasks its trailers name (ADR 0021):

    Skein-Task: 01JD4S3Q9B6V2Z8X7W5T1R0M9K

A trailer names a task by its full id or a unique suffix of 4 or more
characters; a commit may carry several. Values that name no task, or
several, are reported and skipped. Commits are written once per task in one
batch, so scanning again writes nothing, and a commit that was unlinked
from a task (skein unlink --commit) is never linked to it again.

It reads HEAD's history, or every branch and tag with --all, of the
repository --repo is in (default: the current directory); --since keeps
commits more recent than a date git log reads ("2026-11-01", "2 weeks ago").`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir := repoDir
			if dir == "" {
				wd, err := os.Getwd()
				if err != nil {
					return err
				}
				dir = wd
			}
			dir, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			d, err := openData(ctx, opts)
			if err != nil {
				return err
			}
			defer d.Close()
			l := &githook.Linker{Store: d.store, Index: d.index}
			res, err := l.ScanHistory(ctx, dir, scan)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			return writeScanResult(cmd.OutOrStdout(), res)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&repoDir, "repo", "", "directory of the git repository to scan (default: the current one)")
	fl.BoolVar(&scan.All, "all", false, "scan every branch and tag, not only HEAD's history")
	fl.StringVar(&scan.Since, "since", "", "only commits more recent than this date (as git log --since reads it)")
	jsonFlag(cmd, &asJSON)
	return cmd
}

// writeScanResult prints what a commit scan linked and left.
func writeScanResult(w io.Writer, res githook.Result) error {
	tw := newTable(w)
	fmt.Fprintf(tw, "%s: %d %s with a Skein-Task trailer, %d linked\n",
		res.Repo, res.Commits, plural(res.Commits, "commit", "commits"), len(res.Linked))
	for _, l := range res.Linked {
		fmt.Fprintf(tw, "  + %s\t%s\t%s\n", shortSHA(l.SHA), l.ShortID, l.Title)
	}
	for _, s := range res.Skipped {
		fmt.Fprintf(tw, "  ? %s\t%s\t(%s)\n", shortSHA(s.SHA), s.Value, s.Reason)
	}
	var left []string
	if res.AlreadyLinked > 0 {
		left = append(left, fmt.Sprintf("%d already linked", res.AlreadyLinked))
	}
	if res.Unlinked > 0 {
		left = append(left, fmt.Sprintf("%d unlinked before, left unlinked", res.Unlinked))
	}
	if len(left) > 0 {
		fmt.Fprintf(tw, "Unchanged: %s\n", strings.Join(left, ", "))
	}
	return tw.Flush()
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// gitHookBudget bounds a git hook, so a stuck lock never holds up a commit
// for long.
const gitHookBudget = 5 * time.Second

func newHookGitCmd(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "git <event> [<args>]",
		Short: "Handle a git hook (run by git, not by hand)",
		Long: `Handle a git hook; ` + "`skein hooks install --harness git`" + ` sets a repository up
to run them (ADR 0022).

commit-msg <file> adds a Skein-Task trailer naming the task of the commit:
SKEIN_TASK, else the task the session (SKEIN_SESSION and SKEIN_HARNESS,
CLAUDE_CODE_SESSION_ID or CODEX_THREAD_ID), branch or linked worktree is on,
found without recording anything; a task is never created for a commit. It
leaves the message alone when SKEIN_NO_TRAILER=1, git config skein.trailers
is false, a merge, rebase, cherry-pick or revert is in progress, the message
is empty (so git still aborts the commit), it already has a Skein-Task
trailer, or nothing resolves.

post-commit links the commit just made to the tasks its Skein-Task trailers
name, as skein commits scan does; a commit without one is left alone (ADR
0021).

It always exits 0 and prints nothing: errors go to hook.log in the data
directory. Before ` + "`skein init`" + ` it does nothing at all.`,
		Args:               cobra.ArbitraryArgs,
		FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true},
		RunE: func(cmd *cobra.Command, args []string) error {
			runGitHook(cmd.Context(), opts, args)
			return nil
		},
	}
}

// runGitHook runs one git hook in the current directory, failing open.
func runGitHook(ctx context.Context, opts *options, args []string) {
	var log *hooks.Logger
	defer func() {
		if r := recover(); r != nil {
			log.Printf("hook git %v: panic: %v", args, r)
		}
	}()
	home, err := config.ResolveHome(opts.home)
	if err != nil {
		return
	}
	cfg, err := config.Load(home)
	if err != nil {
		if !errors.Is(err, config.ErrNotInitialized) {
			hooks.NewLogger(home).Printf("hook git %v: %v", args, err)
		}
		return
	}
	log = hooks.NewLogger(home)
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	var work func(ctx context.Context) ([]byte, error)
	switch {
	case name == "post-commit":
		work = func(ctx context.Context) ([]byte, error) { return nil, gitPostCommit(ctx, home, log) }
	case name == "commit-msg" && len(args) > 1:
		work = func(ctx context.Context) ([]byte, error) { return nil, gitCommitMsg(ctx, home, cfg, args[1], log) }
	default:
		log.Printf("hook git %v: not a git hook skein handles", args)
		return
	}
	hooks.RunSafe(ctx, io.Discard, gitHookBudget, log, "git "+name, work)
}

// gitPostCommit links HEAD to the tasks its trailers name.
func gitPostCommit(ctx context.Context, home string, log *hooks.Logger) error {
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	// Reading HEAD first keeps a commit without a trailer from opening
	// the index at all.
	c, err := githook.ReadHead(ctx, wd)
	if err != nil || len(c.Values) == 0 {
		return err
	}
	d, err := openData(ctx, &options{home: home})
	if err != nil {
		return err
	}
	defer d.Close()
	l := &githook.Linker{Store: d.store, Index: d.index}
	res, err := l.LinkCommit(ctx, wd, c)
	if err != nil {
		return err
	}
	for _, s := range res.Skipped {
		log.Printf("git post-commit: %s: Skein-Task %q skipped: %s", shortSHA(s.SHA), s.Value, s.Reason)
	}
	return nil
}

// gitCommitMsg adds the Skein-Task trailer to the message in msgPath.
func gitCommitMsg(ctx context.Context, home string, cfg *config.Config, msgPath string, log *hooks.Logger) error {
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	if !filepath.IsAbs(msgPath) {
		msgPath = filepath.Join(wd, msgPath)
	}
	t := &githook.Trailerer{
		Open: func(ctx context.Context) (*githook.Data, func() error, error) {
			d, err := openData(ctx, &options{home: home})
			if err != nil {
				return nil, nil, err
			}
			return &githook.Data{Store: d.store, Index: d.index, Config: cfg}, d.Close, nil
		},
	}
	res, err := t.CommitMsg(ctx, wd, msgPath)
	if err != nil {
		return err
	}
	if strings.HasPrefix(res.Skipped, githook.EnvTask+"=") {
		log.Printf("git commit-msg: %s", res.Skipped)
	}
	return nil
}
