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
		Long: `Add up token usage, agent runtime and cost in three reconciling buckets —
tasks, untasked (by repo and branch), and acknowledged ad-hoc (detached and
dismissed) — or per thread (the default with --task) or per model, most
expensive first, reconciling to 100% of total usage.

Cost is priced when shown, never stored (ADR 0015): the cost a harness
reported, else an estimate from the price table marked "~" (skein prices),
else "?" for a model the table lacks; "$3.10 + ?" means part of the usage is
unpriced. A price added to config.toml or fetched by skein prices update
applies on the next run.

--task keeps one task's usage. --since keeps the usage reported within a
duration (90m, 24h, 7d, 2w); usage totals are cumulative per thread and
model, so a thread reported to since then counts whole. --json prints every
breakdown (buckets, tasks, untasked, ad_hoc, threads, models) with exact
tokens, runtime_ms, cost_usd and the estimated and unknown flags, whatever
--by says.`,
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
				return writeCost(cmd.OutOrStdout(), rep, by, ref != "")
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

const (
	labelUntasked = "(untasked)"
	labelAdHoc    = "(ad-hoc)"
)

// writeCost prints rep broken down by task (with three reconciling buckets),
// thread, or model.
func writeCost(w io.Writer, rep task.CostReport, by string, singleTask bool) error {
	tw := newTable(w)
	switch by {
	case "task":
		fmt.Fprintln(tw, "TASK\t"+usageColumns+"\tTITLE")
		for _, t := range rep.Tasks {
			fmt.Fprintln(tw, t.ShortID+"\t"+usageCells(t.Spend)+"\t"+orNone(t.Title))
		}
		if !singleTask {
			for _, u := range rep.Untasked {
				loc := untaskedLabel(u)
				fmt.Fprintln(tw, labelUntasked+"\t"+usageCells(u.Spend)+"\t"+loc)
			}
			if rep.AdHoc.Threads > 0 {
				fmt.Fprintf(tw, "%s\t%s\t%d %s\n", labelAdHoc, usageCells(rep.AdHoc.Spend),
					rep.AdHoc.Threads, plural(rep.AdHoc.Threads, "thread", "threads"))
			}
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		if !singleTask {
			fmt.Fprintln(w)
			bw := newTable(w)
			fmt.Fprintln(bw, "BUCKET\t"+usageColumns+"\tSHARE")
			fmt.Fprintln(bw, "tasks\t"+bucketUsageCells(rep.Buckets.Tasks)+"\t"+bucketShare(rep.Buckets.Tasks, rep.Total))
			fmt.Fprintln(bw, "untasked\t"+bucketUsageCells(rep.Buckets.Untasked)+"\t"+bucketShare(rep.Buckets.Untasked, rep.Total))
			fmt.Fprintln(bw, "ad-hoc\t"+bucketUsageCells(rep.Buckets.AdHoc)+"\t"+bucketShare(rep.Buckets.AdHoc, rep.Total))
			fmt.Fprintln(bw, "total\t"+usageCells(rep.Total)+"\t100%")
			return bw.Flush()
		}
		return nil
	case "thread":
		fmt.Fprintln(tw, "THREAD\tTASK\t"+usageColumns)
		for _, t := range rep.Threads {
			id := t.TaskShortID
			if t.Task == "" {
				if t.Bucket == task.BucketAdHoc {
					id = labelAdHoc
				} else {
					id = labelUntasked
				}
			}
			fmt.Fprintln(tw, t.Harness+" "+t.Session+"\t"+id+"\t"+usageCells(t.Spend))
		}
		if len(rep.Threads) > 1 {
			fmt.Fprintln(tw, "total\t\t"+usageCells(rep.Total))
		}
		return tw.Flush()
	case "model":
		fmt.Fprintln(tw, "MODEL\t"+usageColumns)
		for _, m := range rep.Models {
			fmt.Fprintln(tw, m.Model+"\t"+usageCells(m.Spend))
		}
		if len(rep.Models) > 1 {
			fmt.Fprintln(tw, "total\t"+usageCells(rep.Total))
		}
		return tw.Flush()
	}
	return tw.Flush()
}

func bucketUsageCells(sp task.Spend) string {
	if sp == (task.Spend{}) {
		return "0\t0\t0\t0\t0s\t" + none
	}
	return usageCells(sp)
}

func untaskedLabel(u task.UntaskedCost) string {
	var parts []string
	if u.Repo != "" {
		parts = append(parts, u.Repo)
	}
	if u.Branch != "" {
		parts = append(parts, u.Branch)
	}
	base := strings.Join(parts, " · ")
	if base == "" {
		base = "(no repo)"
	}
	return fmt.Sprintf("%s (%d %s)", base, u.Threads, plural(u.Threads, "thread", "threads"))
}

// bucketShare returns part's share of total as a percentage string, using
// cost_usd when total has a non-zero cost, else total tokens.
func bucketShare(part, tot task.Spend) string {
	if tot.CostUSD != nil && *tot.CostUSD > 0 {
		var p float64
		if part.CostUSD != nil {
			p = *part.CostUSD
		}
		return fmt.Sprintf("%.0f%%", (p / *tot.CostUSD)*100)
	}
	totTok := tot.Input + tot.Output + tot.CacheRead + tot.CacheWrite
	if totTok > 0 {
		partTok := part.Input + part.Output + part.CacheRead + part.CacheWrite
		return fmt.Sprintf("%.0f%%", (float64(partTok)/float64(totTok))*100)
	}
	return "0%"
}
