package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/task"
)

func newFindCmd(opts *options) *cobra.Command {
	var (
		asJSON     bool
		threads    bool
		tasksOnly  bool
		unattached bool
		all        bool
		closed     bool
		so         task.SearchOptions
	)
	cmd := &cobra.Command{
		Use:     "find [query...]",
		Aliases: []string{"search"},
		Short:   "Find tasks and sessions across titles, summaries and local prompts",
		Long: `Search tasks, unattached threads, and local redacted user prompts in one
command, ranked best match first, with the shell command that resumes each
local session (ADR 0033). Without a query, lists recent work newest first.

By default, returns matching tasks (with prompt matches rolled up to their
task and matching threads promoted first) alongside matching unattached
threads. Use --threads (-t) for a flat list of every matching session
(attached or unattached), --tasks for tasks only, or --unattached (-u) for
unattached threads only.

A query word ending in * matches as a prefix. Local prompt indexing can be
turned off with [index] index_prompts = false in config.toml.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			so.Query = strings.Join(args, " ")
			switch {
			case threads:
				so.Scope = task.ScopeThreads
			case tasksOnly:
				so.Scope = task.ScopeTasks
			case unattached:
				so.Scope = task.ScopeUnattached
			}
			switch {
			case closed:
				so.Status = task.Closed
			case all:
				so.Status = task.All
			}
			if so.Limit < 0 {
				return fmt.Errorf("--limit must be 0 or more")
			}
			return withPricedTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				res, err := s.Search(ctx, so)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				if len(res.Results) == 0 {
					msg := "No matches."
					if res.Query == "" {
						msg = "No recent work."
					}
					_, err := fmt.Fprintln(cmd.ErrOrStderr(), msg)
					return err
				}
				return writeFindResults(cmd.OutOrStdout(), res)
			})
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&threads, "threads", "t", false, "list matching threads flat (attached and unattached)")
	f.BoolVar(&tasksOnly, "tasks", false, "list matching tasks only")
	f.BoolVarP(&unattached, "unattached", "u", false, "list matching unattached threads only")
	f.BoolVarP(&all, "all", "a", false, "include closed tasks")
	f.BoolVar(&closed, "closed", false, "only closed tasks (or threads of closed tasks with --threads)")
	f.BoolVar(&so.IncludeDismissed, "dismissed", false, "include dismissed threads")
	f.StringVar(&so.Harness, "harness", "", "only threads from this harness (claude, codex, agy)")
	f.StringVar(&so.Repo, "repo", "", "only threads matching this repository substring")
	f.StringVar(&so.Branch, "branch", "", "only threads matching this branch or glob")
	f.IntVarP(&so.Limit, "limit", "n", 0, "maximum results to return (default 20)")
	cmd.MarkFlagsMutuallyExclusive("threads", "tasks", "unattached")
	cmd.MarkFlagsMutuallyExclusive("all", "closed")
	cmd.MarkFlagsMutuallyExclusive("unattached", "closed")
	jsonFlag(cmd, &asJSON)
	return cmd
}

func writeFindResults(w io.Writer, res task.SearchResult) error {
	for i, h := range res.Results {
		if i > 0 {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		switch h.Kind {
		case "task":
			if err := writeFoundTask(w, h.Task); err != nil {
				return err
			}
		case "thread":
			if err := writeFoundThread(w, h.Thread); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeFoundTask(w io.Writer, t *task.FoundTask) error {
	if t == nil {
		return nil
	}
	parts := []string{"TASK", t.ShortID, string(t.Status)}
	if t.Cost != (task.Spend{}) {
		parts = append(parts, cost(t.Cost))
	}
	parts = append(parts, orNone(t.Title))
	if len(t.Tickets) > 0 {
		parts = append(parts, "["+strings.Join(t.Tickets, " ")+"]")
	}
	if _, err := fmt.Fprintln(w, strings.Join(parts, "  ")); err != nil {
		return err
	}
	for _, th := range t.Threads {
		meta := []string{th.Harness + " " + th.Session}
		if th.StartedAt != nil {
			meta = append(meta, timeOrNone(th.StartedAt))
		}
		if th.Branch != "" {
			meta = append(meta, th.Branch)
		}
		if !th.Local && th.Device != "" {
			meta = append(meta, "on "+th.Device)
		}
		if _, err := fmt.Fprintf(w, "  %s\n", strings.Join(meta, "  ")); err != nil {
			return err
		}
		if th.MatchedPrompt != "" {
			if _, err := fmt.Fprintf(w, "    prompt: %q\n", th.MatchedPrompt); err != nil {
				return err
			}
		} else if th.Summary != "" {
			if _, err := fmt.Fprintf(w, "    %s\n", firstLine(th.Summary)); err != nil {
				return err
			}
		}
		if th.ResumeCommand != "" {
			if _, err := fmt.Fprintf(w, "    resume: %s\n", th.ResumeCommand); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeFoundThread(w io.Writer, th *task.FoundThread) error {
	if th == nil {
		return nil
	}
	badge := "(no task)"
	if th.Task != nil {
		badge = "[" + th.Task.ShortID + " " + th.Task.Title + "]"
	}
	parts := []string{"THREAD", th.Harness + " " + th.Session, badge}
	if th.Cost != (task.Spend{}) {
		parts = append(parts, cost(th.Cost))
	}
	if th.StartedAt != nil {
		parts = append(parts, timeOrNone(th.StartedAt))
	}
	if th.Branch != "" {
		parts = append(parts, th.Branch)
	}
	if th.Cwd != "" {
		parts = append(parts, th.Cwd)
	}
	if !th.Local && th.Device != "" {
		parts = append(parts, "on "+th.Device)
	}
	if _, err := fmt.Fprintln(w, strings.Join(parts, "  ")); err != nil {
		return err
	}
	if th.Title != "" {
		if _, err := fmt.Fprintf(w, "  %s\n", th.Title); err != nil {
			return err
		}
	}
	if th.MatchedPrompt != "" {
		if _, err := fmt.Fprintf(w, "  prompt: %q\n", th.MatchedPrompt); err != nil {
			return err
		}
	}
	if th.ResumeCommand != "" {
		if _, err := fmt.Fprintf(w, "  resume: %s\n", th.ResumeCommand); err != nil {
			return err
		}
	}
	return nil
}
