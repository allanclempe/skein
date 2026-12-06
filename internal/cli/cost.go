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
			shares := bucketShares(rep.Buckets, rep.Total)
			bw := newTable(w)
			fmt.Fprintln(bw, "BUCKET\t"+usageColumns+"\tSHARE")
			fmt.Fprintln(bw, "tasks\t"+bucketUsageCells(rep.Buckets.Tasks)+"\t"+shares[0])
			fmt.Fprintln(bw, "untasked\t"+bucketUsageCells(rep.Buckets.Untasked)+"\t"+shares[1])
			fmt.Fprintln(bw, "ad-hoc\t"+bucketUsageCells(rep.Buckets.AdHoc)+"\t"+shares[2])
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

// bucketShares computes integer percentage shares for [tasks, untasked, ad-hoc]
// using largest-remainder rounding so the displayed percentages always sum to
// 100%. Uses cost_usd when total has no unknown-cost usage and cost > 0, else
// total tokens.
func bucketShares(b task.CostBuckets, tot task.Spend) [3]string {
	parts := [3]task.Spend{b.Tasks, b.Untasked, b.AdHoc}
	var vals [3]float64
	var sum float64
	if !tot.Unknown && tot.CostUSD != nil && *tot.CostUSD > 0 {
		sum = *tot.CostUSD
		for i, p := range parts {
			if p.CostUSD != nil {
				vals[i] = *p.CostUSD
			}
		}
	} else {
		totTok := tot.Input + tot.Output + tot.CacheRead + tot.CacheWrite
		sum = float64(totTok)
		for i, p := range parts {
			vals[i] = float64(p.Input + p.Output + p.CacheRead + p.CacheWrite)
		}
	}
	if sum <= 0 {
		return [3]string{"0%", "0%", "0%"}
	}
	var floors [3]int
	var rems [3]float64
	rem := 100
	for i, v := range vals {
		exact := (v / sum) * 100
		floors[i] = int(exact)
		rems[i] = exact - float64(floors[i])
		rem -= floors[i]
	}
	for rem > 0 {
		best := 0
		for i := 1; i < 3; i++ {
			if rems[i] > rems[best] {
				best = i
			}
		}
		floors[best]++
		rems[best] = -1
		rem--
	}
	return [3]string{
		fmt.Sprintf("%d%%", floors[0]),
		fmt.Sprintf("%d%%", floors[1]),
		fmt.Sprintf("%d%%", floors[2]),
	}
}
