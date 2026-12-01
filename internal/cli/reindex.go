package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
)

func newReindexCmd(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "reindex",
		Short: "Rebuild the index from the event log",
		Long: `Rebuild index.db, the local SQLite index, from the event log in store.git.

The index is derived data and is never synced. reindex folds the whole log
into it again, also when index.db is missing or corrupt.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runReindex(cmd, opts)
		},
	}
}

func runReindex(cmd *cobra.Command, opts *options) error {
	ctx := cmd.Context()
	home, err := config.ResolveHome(opts.home)
	if err != nil {
		return err
	}
	s, err := store.Open(home)
	if err != nil {
		return err
	}
	ix, err := index.Open(ctx, index.Path(home))
	if err != nil {
		return err
	}
	defer ix.Close()

	res, err := ix.Rebuild(ctx, s)
	if err != nil {
		return err
	}
	tasks, err := ix.Tasks(ctx)
	if err != nil {
		return err
	}
	threads, err := ix.Threads(ctx, index.ThreadFilter{Dismissed: true})
	if err != nil {
		return err
	}

	stderr := cmd.ErrOrStderr()
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "skein: warning: %s\n", w)
	}
	for _, r := range res.Rejected {
		fmt.Fprintf(stderr, "skein: warning: not folded: %v\n", r)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Reindexed %s: %d events, %d tasks, %d threads\n",
		index.Path(home), res.Events, len(tasks), len(threads))
	return err
}
