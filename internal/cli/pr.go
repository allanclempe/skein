package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/pr"
	"github.com/allanclempe/skein/internal/taskid"
)

// newPRProvider returns the forge pull requests are read from; tests
// replace it.
var newPRProvider = func() pr.Provider { return pr.NewGitHub() }

// prRefreshBudget bounds a whole refresh, every repository included.
const prRefreshBudget = 30 * time.Second

func newPRCmd(opts *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pr",
		Short: "Keep pull request links and states up to date",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newPRRefreshCmd(opts))
	return cmd
}

func newPRRefreshCmd(opts *options) *cobra.Command {
	var (
		taskRef string
		all     bool
		verbose bool
	)
	cmd := &cobra.Command{
		Use:   "refresh",
		Short: "Discover pull requests of task branches and refresh linked ones",
		Long: `Ask GitHub about the pull requests of the open tasks (ADR 0028): the pull
requests opened from the branches their threads ran on, which are linked to
the task, and the state, draft flag and title of the pull requests linked to
them, which are recorded when they changed. Branches main, master and the
repository's default branch are skipped, a pull request already merged or
closed when found is linked only if it was opened after the task's work on
that branch started, and a pull request unlinked from a task is never linked
to it again. The events sync to every device, so each derives the same task
status offline.

The token is GH_TOKEN, else GITHUB_TOKEN, else what ` + "`gh auth token`" + ` prints.
Without one, offline, or while GitHub's rate limit holds, it does nothing,
prints nothing and exits 0; --verbose says why. skein sync runs a refresh
too, at most once every 5 minutes.

--task limits it to one task, closed or not; --all includes closed tasks.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), prRefreshBudget)
			defer cancel()
			d, err := openData(ctx, opts)
			if err != nil {
				return err
			}
			defer d.Close()
			ro := pr.Options{All: all}
			if taskRef != "" {
				t, err := d.tasks().Resolve(ctx, taskRef)
				if err != nil {
					return err
				}
				ro.Task = t.ID
			}
			stderr := cmd.ErrOrStderr()
			r := &pr.Refresher{Home: d.home, Store: d.store, Index: d.index, Provider: newPRProvider()}
			if verbose {
				r.Log = stderr
			}
			res, err := r.Refresh(ctx, ro)
			if err != nil {
				return err
			}
			if res.Skipped != nil {
				if verbose {
					fmt.Fprintf(stderr, "skein: pull requests not refreshed: %v\n", res.Skipped)
				}
				if len(res.Linked) == 0 && len(res.Refreshed) == 0 {
					return nil
				}
			}
			return printPRRefresh(ctx, cmd.OutOrStdout(), d.index, res, true)
		},
	}
	cmd.Flags().StringVar(&taskRef, "task", "", "refresh only this task's pull requests")
	cmd.Flags().BoolVar(&all, "all", false, "include closed tasks")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "say what was skipped and why, on stderr")
	return cmd
}

// printPRRefresh prints what a refresh linked and refreshed; with
// upToDate, a refresh that asked the forge and changed nothing says so.
func printPRRefresh(ctx context.Context, out io.Writer, ix *index.Index, res pr.Result, upToDate bool) error {
	if len(res.Linked) == 0 && len(res.Refreshed) == 0 {
		if upToDate && res.Asked {
			_, err := fmt.Fprintln(out, "Pull requests are up to date.")
			return err
		}
		return nil
	}
	tasks, err := ix.Tasks(ctx)
	if err != nil {
		return err
	}
	ids := make([]string, len(tasks))
	titles := map[string]string{}
	for i, t := range tasks {
		ids[i], titles[t.ID] = t.ID, t.Title
	}
	short := taskid.Shorten(ids)
	for _, l := range res.Linked {
		if _, err := fmt.Fprintf(out, "Linked %s#%d to %s %s\n", l.Repo, l.Number, short[l.Task], titles[l.Task]); err != nil {
			return err
		}
	}
	for _, p := range res.Refreshed {
		if _, err := fmt.Fprintf(out, "%s#%d is %s: %s\n", p.Repo, p.Number, p.Status, p.Title); err != nil {
			return err
		}
	}
	return nil
}

// refreshAfterSync is the last step of a sync that reached its remote: a
// pull request refresh, when none ran within pr.TTL and the rate limit
// allows (ADR 0028). It never fails the sync; out, when not nil, receives
// what changed.
func refreshAfterSync(ctx context.Context, home string, out io.Writer) {
	defer func() { _ = recover() }()
	if !pr.Due(home, time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, prRefreshBudget)
	defer cancel()
	d, err := openData(ctx, &options{home: home})
	if err != nil {
		return
	}
	defer d.Close()
	r := &pr.Refresher{Home: home, Store: d.store, Index: d.index, Provider: newPRProvider()}
	res, err := r.Refresh(ctx, pr.Options{})
	if err != nil || out == nil {
		return
	}
	_ = printPRRefresh(ctx, out, d.index, res, false)
}
