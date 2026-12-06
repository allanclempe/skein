package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/task"
)

func newThreadCmd(opts *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "thread",
		Short: "Detach or move harness threads between tasks",
		Long: `Manage how harness threads are attributed to tasks.

  skein thread detach <session>               detach a session back to acknowledged ad-hoc
  skein thread move <session> <task>          reassign a session's segments to another task
  skein thread move <session> --untasked      reassign a session's segments to ad-hoc`,
	}
	cmd.AddCommand(newThreadDetachCmd(opts), newThreadMoveCmd(opts))
	return cmd
}

func newThreadDetachCmd(opts *options) *cobra.Command {
	var (
		harness string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "detach <session>",
		Short: "Detach a thread from its task (keep untasked across resumes)",
		Long: `End the thread's current segment and mark it detached (acknowledged ad-hoc).
Future turns and resumes keep the session untasked instead of re-binding to a
branch. Usage reported after detaching counts in the ad-hoc bucket.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				th, err := s.ResolveThread(ctx, harness, args[0])
				if err != nil {
					return err
				}
				res, err := s.DetachThread(ctx, th)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				if !res.Detached {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s is already detached\n", res.Thread.Harness, res.Thread.Session)
					return err
				}
				if res.Previous != nil {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "Detached %s %s from %s  %s\n", res.Thread.Harness, res.Thread.Session, res.Previous.ShortID, res.Previous.Title)
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Detached %s %s\n", res.Thread.Harness, res.Thread.Session)
				return err
			})
		},
	}
	harnessFlag(cmd, &harness)
	jsonFlag(cmd, &asJSON)
	return cmd
}

func newThreadMoveCmd(opts *options) *cobra.Command {
	var (
		harness  string
		segment  string
		untasked bool
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "move <session> [<task>]",
		Short: "Reassign a thread's segments to another task or to ad-hoc",
		Long: `Reassign a thread's existing segments to another task (its id, short id or
linked ticket key) or to acknowledged ad-hoc (--untasked), preserving reported
usage and harness cost without needing the transcript.

With --segment <id>, only that segment is reassigned. Moving an unattached or
detached thread onto a task also starts a retroactive explicit segment.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := ""
			if len(args) == 2 {
				target = args[1]
			}
			return withTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				th, err := s.ResolveThread(ctx, harness, args[0])
				if err != nil {
					return err
				}
				res, err := s.MoveThread(ctx, task.MoveOptions{
					Thread:   th,
					Task:     target,
					Untasked: untasked,
					Segment:  segment,
				})
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				if !res.Changed {
					if res.Task != nil {
						_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s is already on %s  %s\n", res.Thread.Harness, res.Thread.Session, res.Task.ShortID, res.Task.Title)
					} else {
						_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s is already untasked\n", res.Thread.Harness, res.Thread.Session)
					}
					return err
				}
				if res.Task != nil {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "Moved %s %s to %s  %s (%d %s)\n",
						res.Thread.Harness, res.Thread.Session, res.Task.ShortID, res.Task.Title,
						len(res.Reassigned), plural(len(res.Reassigned), "segment reassigned", "segments reassigned"))
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Moved %s %s to ad-hoc (%d %s)\n",
					res.Thread.Harness, res.Thread.Session,
					len(res.Reassigned), plural(len(res.Reassigned), "segment reassigned", "segments reassigned"))
				return err
			})
		},
	}
	harnessFlag(cmd, &harness)
	cmd.Flags().StringVar(&segment, "segment", "", "reassign only this segment id")
	cmd.Flags().BoolVar(&untasked, "untasked", false, "reassign segment(s) to acknowledged ad-hoc and detach")
	jsonFlag(cmd, &asJSON)
	return cmd
}
