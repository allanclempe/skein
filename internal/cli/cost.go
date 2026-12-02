package cli

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/task"
)

func newCostCmd(opts *options) *cobra.Command {
	var (
		asJSON    bool
		ref, by   string
		sinceFlag string
	)
	cmd := &cobra.Command{
		Use:   "cost",
		Short: "Show tokens, runtime and cost per task, thread or model",
		Long: `Add up token usage, agent runtime and cost per task (the default), per
thread (the default with --task) or per model, most expensive first, with a
total. Usage no task claims is listed as unattached.

Cost is priced when shown, never stored (ADR 0015): the cost a harness
reported, else an estimate from the price table marked "~" (skein prices),
else "?" for a model the table lacks; "$3.10 + ?" means part of the usage is
unpriced. A price added to config.toml or fetched by skein prices update
applies on the next run.

--task keeps one task's usage. --since keeps the usage reported within a
duration (90m, 24h, 7d, 2w); usage totals are cumulative per thread and
model, so a thread reported to since then counts whole. --json prints every
breakdown (tasks, threads, models) with exact tokens, runtime_ms, cost_usd
and the estimated and unknown flags, whatever --by says.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if by == "" {
				by = "task"
				if ref != "" {
					by = "thread"
				}
			}
			if by != "task" && by != "thread" && by != "model" {
				return fmt.Errorf("--by %q: want task, thread or model", by)
			}
			co := task.CostOptions{Task: ref}
			if sinceFlag != "" {
				d, err := parseSince(sinceFlag)
				if err != nil {
					return fmt.Errorf("--since: %w", err)
				}
				co.Since = time.Now().Add(-d)
			}
			return withPricedTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				rep, err := s.Cost(ctx, co)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), rep)
				}
				if len(rep.Models) == 0 {
					_, err := fmt.Fprintln(cmd.ErrOrStderr(), "No usage.")
					return err
				}
				return writeCost(cmd.OutOrStdout(), rep, by)
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&ref, "task", "", "only this task's usage")
	f.StringVar(&by, "by", "", "break down by task, thread or model (default task, or thread with --task)")
	f.StringVar(&sinceFlag, "since", "", "only usage reported within this duration, such as 24h or 7d")
	jsonFlag(cmd, &asJSON)
	return cmd
}

// parseSince parses a positive duration: Go's (90m, 24h) or a whole number
// of days (7d) or weeks (2w).
func parseSince(s string) (time.Duration, error) {
	var d time.Duration
	if n, unit := strings.TrimRight(s, "dw"), strings.TrimLeft(s, "0123456789"); (unit == "d" || unit == "w") && n != "" {
		v, err := strconv.Atoi(n)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		day := 24 * time.Hour
		if unit == "w" {
			day *= 7
		}
		d = time.Duration(v) * day
	} else {
		var err error
		if d, err = time.ParseDuration(s); err != nil {
			return 0, fmt.Errorf("invalid duration %q: use 90m, 24h, 7d or 2w", s)
		}
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid duration %q: must be positive", s)
	}
	return d, nil
}

// unattached names usage no task claims.
const unattached = "(unattached)"

// writeCost prints rep broken down by task, thread or model.
func writeCost(w io.Writer, rep task.CostReport, by string) error {
	tw := newTable(w)
	rows := 0
	switch by {
	case "task":
		fmt.Fprintln(tw, "TASK\t"+usageColumns+"\tTITLE")
		for _, t := range rep.Tasks {
			id, title := t.ShortID, t.Title
			if t.ID == "" {
				id, title = none, unattached
			}
			fmt.Fprintln(tw, id+"\t"+usageCells(t.Spend)+"\t"+orNone(title))
		}
		rows = len(rep.Tasks)
	case "thread":
		fmt.Fprintln(tw, "THREAD\tTASK\t"+usageColumns)
		for _, t := range rep.Threads {
			id := t.TaskShortID
			if t.Task == "" {
				id = unattached
			}
			fmt.Fprintln(tw, t.Harness+" "+t.Session+"\t"+id+"\t"+usageCells(t.Spend))
		}
		rows = len(rep.Threads)
	case "model":
		fmt.Fprintln(tw, "MODEL\t"+usageColumns)
		for _, m := range rep.Models {
			fmt.Fprintln(tw, m.Model+"\t"+usageCells(m.Spend))
		}
		rows = len(rep.Models)
	}
	if rows > 1 {
		lead := "total"
		if by == "thread" {
			lead += "\t"
		}
		fmt.Fprintln(tw, lead+"\t"+usageCells(rep.Total))
	}
	return tw.Flush()
}
