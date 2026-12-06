package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/task"
)

func newLogCmd(opts *options) *cobra.Command {
	var (
		asJSON   bool
		sinceStr string
		repo     string
	)
	cmd := &cobra.Command{
		Use:   "log",
		Short: "Show a standup-style rollup of recent tasks and untasked sessions",
		Long: `Show work active since --since (default 24h), grouped by task with
threads and cost, followed by untasked sessions listed by title (ADR 0034).

--since accepts today, yesterday, a duration (24h, 7d), a date (2026-12-05),
or an RFC 3339 timestamp.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			since, err := task.ParseSince(sinceStr, time.Now())
			if err != nil {
				return err
			}
			return withPricedTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				rep, err := s.Log(ctx, task.LogOptions{Since: since, Repo: repo})
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), rep)
				}
				if len(rep.Tasks) == 0 && len(rep.Untasked) == 0 {
					_, err := fmt.Fprintln(cmd.ErrOrStderr(), "No activity in this window.")
					return err
				}
				return writeLogReport(cmd.OutOrStdout(), rep)
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&sinceStr, "since", "", "include activity since (today, yesterday, 24h, 7d, YYYY-MM-DD; default 24h)")
	f.StringVar(&repo, "repo", "", "only sessions matching this repository substring")
	jsonFlag(cmd, &asJSON)
	return cmd
}

func writeLogReport(w io.Writer, rep task.LogReport) error {
	first := true
	for _, t := range rep.Tasks {
		if !first {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		first = false
		parts := []string{t.ShortID, string(t.Status)}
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
			note := firstLine(th.Summary)
			if note == "" {
				note = th.Title
			}
			line := fmt.Sprintf("  %s %s", th.Harness, th.Session)
			if th.Branch != "" {
				line += "  (" + th.Branch + ")"
			}
			if note != "" {
				line += "  — " + note
			}
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
	}
	if len(rep.Untasked) > 0 {
		if !first {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(w, "Untasked"); err != nil {
			return err
		}
		for _, th := range rep.Untasked {
			parts := []string{"  " + th.Harness + " " + th.Session}
			if th.Cost != (task.Spend{}) {
				parts = append(parts, cost(th.Cost))
			}
			if th.Branch != "" {
				parts = append(parts, "("+th.Branch+")")
			}
			if th.Title != "" {
				parts = append(parts, th.Title)
			}
			if _, err := fmt.Fprintln(w, strings.Join(parts, "  ")); err != nil {
				return err
			}
			if th.ResumeCommand != "" {
				if _, err := fmt.Fprintf(w, "    resume: %s\n", th.ResumeCommand); err != nil {
					return err
				}
			}
		}
	}
	if rep.Total != (task.Spend{}) {
		if _, err := fmt.Fprintf(w, "\nTotal: %s\n", cost(rep.Total)); err != nil {
			return err
		}
	}
	return nil
}
