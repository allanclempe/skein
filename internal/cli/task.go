package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/task"
)

// Task commands are bare verbs on the root (`skein new`, `skein list`):
// tasks are skein's primary noun. Other nouns get their own command with
// verbs below it (`skein thread ...`, `skein inbox`); those names are
// reserved for them (ADR 0007).
func newTaskCmds(opts *options) []*cobra.Command {
	return []*cobra.Command{
		newNewCmd(opts),
		newListCmd(opts),
		newShowCmd(opts),
		newRenameCmd(opts),
		newCloseCmd(opts, true),
		newCloseCmd(opts, false),
		newLinkCmd(opts, true),
		newLinkCmd(opts, false),
	}
}

// withTasks opens the data directory, runs fn with the task service, and
// closes it again.
func withTasks(cmd *cobra.Command, opts *options, fn func(context.Context, *task.Service) error) error {
	ctx := cmd.Context()
	d, err := openData(ctx, opts)
	if err != nil {
		return err
	}
	defer d.Close()
	return explain(fn(ctx, d.tasks()))
}

// withPricedTasks is withTasks for commands that show cost: the service
// estimates cost from the price table. A price table that cannot be loaded
// is a warning on stderr, not an error (ADR 0015).
func withPricedTasks(cmd *cobra.Command, opts *options, fn func(context.Context, *task.Service) error) error {
	ctx := cmd.Context()
	d, err := openData(ctx, opts)
	if err != nil {
		return err
	}
	defer d.Close()
	s, warning, err := d.pricedTasks()
	if err != nil {
		return err
	}
	if warning != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "skein: warning: %v\n", warning)
	}
	return explain(fn(ctx, s))
}

// explain turns an ambiguous task id into an error listing the candidates.
func explain(err error) error {
	var amb *task.AmbiguousError
	if !errors.As(err, &amb) {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "task id %q is ambiguous; it matches:\n", amb.Ref)
	writeTaskTable(&b, amb.Candidates, nil, nil, false)
	return errors.New(strings.TrimRight(b.String(), "\n"))
}

func newNewCmd(opts *options) *cobra.Command {
	var (
		asJSON bool
		rf     refFlags
	)
	cmd := &cobra.Command{
		Use:     "new <title>...",
		Aliases: []string{"create"},
		Short:   "Create a task",
		Long: `Create a task with the given title. The words of the title may be given as
separate arguments. Prints the task's short id and title.

--ticket, --pr and --commit link the new task to them, as skein link does.

` + refFlagsHelp,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			refs, err := rf.parse(cmd.Context())
			if err != nil {
				return err
			}
			return withTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				t, err := s.CreateLinked(ctx, strings.Join(args, " "), refs)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), t)
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Created %s  %s\n", t.ShortID, t.Title)
				return err
			})
		},
	}
	rf.register(cmd)
	jsonFlag(cmd, &asJSON)
	return cmd
}

func newListCmd(opts *options) *cobra.Command {
	var (
		asJSON, all, closed bool
		state               string
		lo                  task.ListOptions
	)
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List tasks",
		Long: `List open tasks, newest first, with what each cost so far and its agent
runtime: "~" marks a cost estimated from the price table, "?" usage it cannot
price (skein cost explains).

--all lists closed tasks too, --closed only closed ones. --ticket keeps the
tasks linked to a ticket key (BLA-733, or linear:BLA-733 for one tracker).
-q searches task titles, ticket keys and titles, and thread summaries, and
lists the matches best first.

STATUS is the task's state derived from its pull requests and lifecycle
events: done when closed, or when a linked pull request is merged and none is
open or a draft with no work started on the task since; in review while a
linked pull request is open and not a draft; active otherwise. --state keeps
the tasks in one of them (active, in-review or done); with --state, closed
tasks are listed too unless --closed is given.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if state != "" {
				st, err := task.ParseTaskState(state)
				if err != nil {
					return err
				}
				lo.State = st
			}
			switch {
			case closed:
				lo.Status = task.Closed
			case all, lo.State != "":
				lo.Status = task.All
			}
			if lo.Limit < 0 {
				return fmt.Errorf("--limit must be 0 or more")
			}
			return withPricedTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				tasks, err := s.List(ctx, lo)
				if err != nil {
					return err
				}
				tickets := make(map[string][]string, len(tasks))
				for _, t := range tasks {
					if tickets[t.ID], err = s.Tickets(ctx, t.ID); err != nil {
						return err
					}
				}
				costs, err := s.Costs(ctx)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), listJSON(tasks, tickets, costs))
				}
				if len(tasks) == 0 {
					_, err := fmt.Fprintln(cmd.ErrOrStderr(), "No tasks.")
					return err
				}
				return writeTaskTable(cmd.OutOrStdout(), tasks, tickets, costs, true)
			})
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&all, "all", "a", false, "include closed tasks")
	f.BoolVar(&closed, "closed", false, "list closed tasks only")
	f.StringVar(&lo.Ticket, "ticket", "", "only tasks linked to this ticket key")
	f.StringVar(&state, "state", "", "only tasks in this derived state: active, in-review or done")
	f.StringVarP(&lo.Query, "query", "q", "", "full-text search, best match first")
	f.IntVarP(&lo.Limit, "limit", "n", 0, "list at most this many tasks (0 for all)")
	cmd.MarkFlagsMutuallyExclusive("all", "closed")
	jsonFlag(cmd, &asJSON)
	return cmd
}

func newShowCmd(opts *options) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show <id>",
		Short: "Show a task with its links, threads and cost",
		Long: `Show a task: its tickets, pull requests, commits, threads with their latest
summaries, runtime and cost, and token usage, runtime and cost per model.

Status is the task's state derived from its pull requests and lifecycle events
(active, in review or done; skein list --help explains). Each pull request
shows its status as last refreshed: open, draft, merged or closed. Everything
is read from the local index; nothing is fetched.

Cost is priced when shown: the cost a harness reported, else an estimate from
the price table marked "~" (skein prices), else "?" for a model the table
lacks; "$3.10 + ?" means part of the usage is unpriced.

<id> is the task's full id or a suffix of at least 4 characters, such as its
short id, in either case. When a suffix matches several tasks, show lists
them.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withPricedTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				d, err := s.Show(ctx, args[0])
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), d)
				}
				return writeDetail(cmd.OutOrStdout(), d)
			})
		},
	}
	jsonFlag(cmd, &asJSON)
	return cmd
}

func newRenameCmd(opts *options) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "rename <id> <title>...",
		Short: "Change a task's title",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				t, err := s.Rename(ctx, args[0], strings.Join(args[1:], " "))
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), t)
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Renamed %s  %s\n", t.ShortID, t.Title)
				return err
			})
		},
	}
	jsonFlag(cmd, &asJSON)
	return cmd
}

// newCloseCmd returns `close` when closing, else `reopen`.
func newCloseCmd(opts *options, closing bool) *cobra.Command {
	var asJSON bool
	use, short, done := "reopen", "Reopen a closed task", "Reopened"
	if closing {
		use, short, done = "close", "Close a task", "Closed"
	}
	cmd := &cobra.Command{
		Use:   use + " <id>",
		Short: short,
		Long:  short + ". Doing it again changes nothing.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				op := s.Reopen
				if closing {
					op = s.Close
				}
				t, changed, err := op(ctx, args[0])
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), changedJSON{t, changed})
				}
				if !changed {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s is already %s  %s\n", t.ShortID, t.State(), t.Title)
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s  %s\n", done, t.ShortID, t.Title)
				return err
			})
		},
	}
	jsonFlag(cmd, &asJSON)
	return cmd
}

func jsonFlag(cmd *cobra.Command, v *bool) {
	cmd.Flags().BoolVar(v, "json", false, "print JSON")
}
