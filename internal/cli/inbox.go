package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/inbox"
	"github.com/allanclempe/skein/internal/inbox/tui"
	"github.com/allanclempe/skein/internal/task"
)

// withInbox opens the data directory and runs fn with the inbox, which
// prices usage from the price table (ADR 0015); a price table that cannot
// be loaded is a warning on stderr, not an error.
func withInbox(cmd *cobra.Command, opts *options, fn func(context.Context, *inbox.Service) error) error {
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
	cfg, err := config.Load(d.home)
	if err != nil {
		return err
	}
	return explain(fn(ctx, inbox.New(d.store, d.index, s, cfg)))
}

func newInboxCmd(opts *options) *cobra.Command {
	var asJSON, noTUI bool
	cmd := &cobra.Command{
		Use:   "inbox",
		Short: "Triage unattached threads in batches",
		Long: `List the threads no task claims, grouped into proposals: threads that are
likely one piece of work, with the open task they likely belong to and why,
and what they cost so far. Listing writes no event.

Threads are grouped by a shared feature branch, the files they edited, similar
summaries, the same repository and start times close together (ADR 0023).
Edited files are known only for threads whose transcript is on this device.

Each proposal has an ID made from its threads: accept or dismiss it by that ID.
When new threads join a group, its ID changes, and the old one is refused
rather than applied to different threads.

  skein inbox accept <id>...           attach to the matched task, or to a new
                                       task with the proposed title
  skein inbox accept <id> --task <id>  attach to an existing task
  skein inbox accept <id> --title ...  attach to a new task with this title
  skein inbox dismiss <id>...          hide the threads from the inbox
  skein inbox attach <session> <task>  attach one thread to a task
  skein inbox restore <session>        bring a dismissed thread back

Attaching counts the usage a thread reported before it had a task toward the
task, whichever device reported it.

On a terminal, skein inbox opens an interactive triage instead of printing
the list (ADR 0031): move with the arrows, a accepts and d dismisses a group,
A accepts every undecided group, e expands a group into its threads, s splits
the thread under the cursor (or, on a group, every thread) into its own group,
m picks an existing task by fuzzy search, r renames the new task, ctrl+r
reloads. Nothing is written until w, which records every decision in one
batch; q quits without writing. --no-tui, --json or a piped output print the
list instead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withInbox(cmd, opts, func(ctx context.Context, s *inbox.Service) error {
				in, err := s.List(ctx)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), in)
				}
				if len(in.Proposals) == 0 {
					_, err := fmt.Fprintln(cmd.ErrOrStderr(), "Inbox empty: every thread is attached or dismissed.")
					return err
				}
				if noTUI || !interactive(cmd) {
					return writeInbox(cmd.OutOrStdout(), in)
				}
				tasks, err := s.Tasks(ctx)
				if err != nil {
					return err
				}
				res, err := tui.Run(ctx, s, in, tasks, cmd.InOrStdin(), cmd.OutOrStdout())
				if res == nil {
					if err == nil {
						_, err = fmt.Fprintln(cmd.ErrOrStderr(), "Nothing written.")
					}
					return err
				}
				writeAccepted(cmd.OutOrStdout(), res.Accepted)
				writeDismissed(cmd.OutOrStdout(), res.Dismissed)
				return err
			})
		},
	}
	cmd.Flags().BoolVar(&noTUI, "no-tui", false, "print the list instead of opening the interactive triage")
	jsonFlag(cmd, &asJSON)
	cmd.AddCommand(newInboxAcceptCmd(opts), newInboxDismissCmd(opts), newInboxAttachCmd(opts), newInboxRestoreCmd(opts))
	return cmd
}

// proposalArgs reads <ids|all>.
func proposalArgs(args []string) (ids []string, all bool, err error) {
	for _, a := range args {
		if strings.EqualFold(a, "all") {
			all = true
			continue
		}
		ids = append(ids, a)
	}
	if all && len(ids) > 0 {
		return nil, false, fmt.Errorf("give proposal IDs or all, not both")
	}
	return ids, all, nil
}

func newInboxAcceptCmd(opts *options) *cobra.Command {
	var (
		asJSON bool
		to     inbox.Target
	)
	cmd := &cobra.Command{
		Use:   "accept <id>... | all",
		Short: "Attach the threads of proposals to tasks",
		Long: `Attach the threads of the proposals named (every proposal with all) to a
task, in one batch: the proposal's matched task, else a new task with its
proposed title. --task attaches them all to an existing task (its id, short id
or a linked ticket key); --title to one new task with that title.

Each thread gets a retroactive segment on the task, which claims the usage it
reported before it had a task.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ids, all, err := proposalArgs(args)
			if err != nil {
				return err
			}
			return withInbox(cmd, opts, func(ctx context.Context, s *inbox.Service) error {
				res, err := s.Accept(ctx, ids, all, to)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				writeAccepted(cmd.OutOrStdout(), res)
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&to.Task, "task", "", "attach to this existing task")
	cmd.Flags().StringVar(&to.Title, "title", "", "attach to a new task with this title")
	cmd.MarkFlagsMutuallyExclusive("task", "title")
	jsonFlag(cmd, &asJSON)
	return cmd
}

func newInboxDismissCmd(opts *options) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "dismiss <id>... | all",
		Short: "Hide the threads of proposals from the inbox",
		Long: `Dismiss the threads of the proposals named (every proposal with all): they
leave the inbox on every device, and stay out after skein reindex. Nothing is
deleted; skein inbox restore <session> brings a thread back.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ids, all, err := proposalArgs(args)
			if err != nil {
				return err
			}
			return withInbox(cmd, opts, func(ctx context.Context, s *inbox.Service) error {
				res, err := s.Dismiss(ctx, ids, all)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				writeDismissed(cmd.OutOrStdout(), res)
				return nil
			})
		},
	}
	jsonFlag(cmd, &asJSON)
	return cmd
}

func harnessFlag(cmd *cobra.Command, v *string) {
	cmd.Flags().StringVar(v, "harness", "", "the session's harness ("+event.HarnessClaude+" or "+event.HarnessCodex+"), when both have the id")
}

func newInboxAttachCmd(opts *options) *cobra.Command {
	var (
		asJSON  bool
		harness string
	)
	cmd := &cobra.Command{
		Use:   "attach <session> <task>",
		Short: "Attach one thread to a task",
		Long: `Attach the thread of a harness session to a task (its id, short id or a linked
ticket key) with a retroactive segment, which claims the usage the thread
reported before it had a task. The thread need not be in the inbox; a thread
on another task moves to this one from now on.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withInbox(cmd, opts, func(ctx context.Context, s *inbox.Service) error {
				res, err := s.Attach(ctx, harness, args[0], args[1])
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				if !res.Changed {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s is already attached to %s  %s\n", res.Thread.Harness, res.Thread.Session, res.Task.ShortID, res.Task.Title)
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Attached %s %s to %s  %s\n", res.Thread.Harness, res.Thread.Session, res.Task.ShortID, res.Task.Title)
				return err
			})
		},
	}
	harnessFlag(cmd, &harness)
	jsonFlag(cmd, &asJSON)
	return cmd
}

func newInboxRestoreCmd(opts *options) *cobra.Command {
	var (
		asJSON  bool
		harness string
	)
	cmd := &cobra.Command{
		Use:   "restore <session>",
		Short: "Bring a dismissed thread back into the inbox",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withInbox(cmd, opts, func(ctx context.Context, s *inbox.Service) error {
				res, err := s.Restore(ctx, harness, args[0])
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				if !res.Changed {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s is not dismissed\n", res.Thread.Harness, res.Thread.Session)
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Restored %s %s\n", res.Thread.Harness, res.Thread.Session)
				return err
			})
		},
	}
	harnessFlag(cmd, &harness)
	jsonFlag(cmd, &asJSON)
	return cmd
}

// interactive reports whether the command reads from and writes to a
// terminal, where skein inbox opens the triage TUI.
func interactive(cmd *cobra.Command) bool {
	isTerm := func(v any) bool {
		f, ok := v.(*os.File)
		return ok && term.IsTerminal(f.Fd())
	}
	return isTerm(cmd.OutOrStdout()) && isTerm(cmd.InOrStdin())
}

func writeAccepted(w io.Writer, res []inbox.Accepted) {
	for _, a := range res {
		verb := "Attached"
		if a.Created {
			verb = "Created " + a.Task.ShortID + " and attached"
		}
		fmt.Fprintf(w, "%s %d %s of %s to %s  %s\n", verb, len(a.Threads), plural(len(a.Threads), "thread", "threads"),
			a.Proposal, a.Task.ShortID, a.Task.Title)
	}
}

func writeDismissed(w io.Writer, res []inbox.Dismissed) {
	for _, d := range res {
		fmt.Fprintf(w, "Dismissed %d %s of %s\n", len(d.Threads), plural(len(d.Threads), "thread", "threads"), d.Proposal)
	}
}

// writeInbox prints the proposals, each with its threads.
func writeInbox(w io.Writer, in inbox.Inbox) error {
	fmt.Fprintf(w, "%d unattached %s in %d %s, %s\n", in.Threads, plural(in.Threads, "thread", "threads"),
		len(in.Proposals), plural(len(in.Proposals), "proposal", "proposals"), spent(in.Cost))
	for _, p := range in.Proposals {
		fmt.Fprintln(w)
		target := fmt.Sprintf("new task %q", p.Title)
		if p.Match != nil {
			target = fmt.Sprintf("%s  %s  (match %.2f)", p.Match.ShortID, p.Match.Title, p.Match.Scores.Total)
		}
		fmt.Fprintf(w, "%s  %d %s  %s  -> %s\n", p.ID, len(p.Threads), plural(len(p.Threads), "thread", "threads"), spent(p.Cost), target)
		if len(p.Reasons) > 0 {
			fmt.Fprintf(w, "  grouped: %s\n", strings.Join(p.Reasons, "; "))
		}
		if p.Match != nil && len(p.Match.Reasons) > 0 {
			fmt.Fprintf(w, "  matched: %s\n", strings.Join(p.Match.Reasons, "; "))
		}
		tw := newTable(w)
		for _, t := range p.Threads {
			turns := none
			if t.Turns != nil {
				turns = fmt.Sprintf("%d %s", *t.Turns, plural(*t.Turns, "turn", "turns"))
			}
			fmt.Fprintf(tw, "  %s %s\t%s\t%s\t%s\t%s\t%s\n", t.Harness, t.Session, timeOrNone(t.StartedAt),
				orNone(t.Branch), turns, spent(t.Cost), orNone(clip(firstLine(t.Summary), 80)))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(w, "\nskein inbox accept <id> [--task <id> | --title <title>]  ·  skein inbox dismiss <id>")
	return err
}

// spent is the cost of s, or — without usage.
func spent(s task.Spend) string { return costOrNone(s, s != task.Spend{}) }

// clip cuts s to n runes with an ellipsis.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
