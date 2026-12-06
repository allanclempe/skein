package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/allanclempe/skein/internal/format"
	"github.com/allanclempe/skein/internal/task"
)

// none stands for a value skein does not have.
const none = "—"

// timeLayout is how times are printed, in the local time zone.
const timeLayout = "2006-01-02 15:04"

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func newTable(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
}

// listedTask is a task as `list --json` prints it.
type listedTask struct {
	task.Task
	Tickets []string   `json:"tickets"`
	Cost    task.Spend `json:"cost"`
}

func listJSON(tasks []task.Task, tickets map[string][]string, costs map[string]task.Spend) []listedTask {
	out := make([]listedTask, 0, len(tasks))
	for _, t := range tasks {
		tk := tickets[t.ID]
		if tk == nil {
			tk = []string{}
		}
		out = append(out, listedTask{t, tk, costs[t.ID]})
	}
	return out
}

// changedJSON is what close and reopen print with --json.
type changedJSON struct {
	task.Task
	Changed bool `json:"changed"`
}

// writeTaskTable prints one line per task: short id, open or closed state,
// derived state, creation time,
// when costs is not nil cost and runtime, title and, when tickets is not
// nil, linked tickets.
func writeTaskTable(w io.Writer, tasks []task.Task, tickets map[string][]string, costs map[string]task.Spend, header bool) error {
	tw := newTable(w)
	if header {
		h := "ID\tSTATE\tSTATUS\tCREATED\t"
		if costs != nil {
			h += "COST\tRUNTIME\t"
		}
		h += "TITLE"
		if tickets != nil {
			h += "\tTICKETS"
		}
		fmt.Fprintln(tw, h)
	}
	for _, t := range tasks {
		cols := []string{t.ShortID, t.State(), string(t.Status), timeOrNone(t.CreatedAt)}
		if costs != nil {
			c, ok := costs[t.ID]
			cols = append(cols, costOrNone(c, ok), runtimeOrNone(c, ok))
		}
		line := strings.Join(append(cols, orNone(t.Title)), "\t")
		if tickets != nil {
			line += "\t" + orNone(strings.Join(tickets[t.ID], " "))
		}
		fmt.Fprintln(tw, line)
	}
	return tw.Flush()
}

// writeDetail prints what `skein show` shows.
func writeDetail(w io.Writer, d task.Detail) error {
	tw := newTable(w)
	fmt.Fprintf(tw, "%s\t%s\n", d.ShortID, orNone(d.Title))
	fmt.Fprintf(tw, "ID:\t%s\n", d.ID)
	fmt.Fprintf(tw, "State:\t%s\n", d.State())
	fmt.Fprintf(tw, "Status:\t%s\n", d.Status)
	fmt.Fprintf(tw, "Created:\t%s\n", timeOrNone(d.CreatedAt))
	used := len(d.Usage) > 0
	fmt.Fprintf(tw, "Cost:\t%s\n", costOrNone(d.Cost, used))
	fmt.Fprintf(tw, "Runtime:\t%s\n", runtimeOrNone(d.Cost, used))
	if err := tw.Flush(); err != nil {
		return err
	}

	section(w, "Tickets", len(d.Tickets), func(tw *tabwriter.Writer) {
		for _, t := range d.Tickets {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", task.TicketName(t.Provider, t.Key), orNone(t.Title), orNone(t.Status), t.URL)
		}
	})
	section(w, "Pull requests", len(d.PullRequests), func(tw *tabwriter.Writer) {
		for _, p := range d.PullRequests {
			fmt.Fprintf(tw, "  %s#%d\t%s\t%s\t%s\t%s\n", p.Repo, p.Number, p.Provider, orNone(p.Status), orNone(p.Title), p.URL)
		}
	})
	section(w, "Commits", len(d.Commits), func(tw *tabwriter.Writer) {
		for _, c := range d.Commits {
			fmt.Fprintf(tw, "  %s\t%s\n", shortSHA(c.SHA), c.Repo)
		}
	})
	fmt.Fprintf(w, "\nThreads\n")
	if len(d.Threads) == 0 {
		fmt.Fprintf(w, "  %s\n", none)
	} else {
		var hdr bytes.Buffer
		tw := newTable(&hdr)
		for _, t := range d.Threads {
			var notes []string
			if t.Branch != "" {
				notes = append(notes, t.Branch)
			}
			if !t.Local && t.Device != "" {
				notes = append(notes, "on "+t.Device)
			}
			if !t.Current {
				notes = append(notes, "moved to another task")
			}
			if t.Dismissed {
				notes = append(notes, "dismissed")
			}
			if t.SplitPending {
				notes = append(notes, "split pending")
			}
			used := t.Cost != (task.Spend{})
			fmt.Fprintf(tw, "  %s %s\t%s\t%s\t%s\t%s\t%s\n", t.Harness, t.Session, timeOrNone(t.StartedAt),
				runtimeOrNone(t.Cost, used), costOrNone(t.Cost, used), orNone(t.Cwd), strings.Join(notes, ", "))
		}
		tw.Flush()
		lines := strings.Split(strings.TrimRight(hdr.String(), "\n"), "\n")
		for i, t := range d.Threads {
			fmt.Fprintln(w, strings.TrimRight(lines[i], " "))
			if t.Summary != "" {
				fmt.Fprintf(w, "    %s\n", firstLine(t.Summary))
			} else if t.Title != "" && t.Title != t.Branch && !strings.HasPrefix(t.Title, "Work in ") {
				fmt.Fprintf(w, "    %s\n", firstLine(t.Title))
			}
			if t.ResumeCommand != "" {
				fmt.Fprintf(w, "    resume: %s\n", t.ResumeCommand)
			}
		}
	}
	section(w, "Usage by model", len(d.Usage), func(tw *tabwriter.Writer) {
		fmt.Fprintln(tw, "  MODEL\t"+usageColumns)
		for _, u := range d.Usage {
			fmt.Fprintln(tw, "  "+u.Model+"\t"+usageCells(u.Spend))
		}
		if len(d.Usage) > 1 {
			fmt.Fprintln(tw, "  total\t"+usageCells(d.Cost))
		}
	})
	return nil
}

// section prints a heading and either the rows rows writes, aligned, or
// none when n is 0.
func section(w io.Writer, title string, n int, rows func(*tabwriter.Writer)) {
	fmt.Fprintf(w, "\n%s\n", title)
	if n == 0 {
		fmt.Fprintf(w, "  %s\n", none)
		return
	}
	var buf bytes.Buffer
	tw := newTable(&buf)
	rows(tw)
	tw.Flush()
	// Padding of an empty last column is not worth printing.
	for line := range strings.Lines(buf.String()) {
		fmt.Fprintln(w, strings.TrimRight(line, " \n"))
	}
}

// usageColumns are the headers of usageCells.
const usageColumns = "INPUT\tOUTPUT\tCACHE READ\tCACHE WRITE\tRUNTIME\tCOST"

// usageCells are the tab-separated cells of one usage row: tokens
// compactly, then runtime and cost.
func usageCells(s task.Spend) string {
	return strings.Join([]string{format.Tokens(s.Input), format.Tokens(s.Output), format.Tokens(s.CacheRead),
		format.Tokens(s.CacheWrite), format.Runtime(s.RuntimeMs), cost(s)}, "\t")
}

// cost prints what s cost: "$3.10", "~$3.10" when estimated, "?" when
// unknown, "$3.10 + ?" when part is unknown.
func cost(s task.Spend) string { return format.USD(s.CostUSD, s.Estimated, s.Unknown) }

// costOrNone is cost, or — without usage.
func costOrNone(s task.Spend, used bool) string {
	if !used {
		return none
	}
	return cost(s)
}

func runtimeOrNone(s task.Spend, used bool) string {
	if !used {
		return none
	}
	return format.Runtime(s.RuntimeMs)
}

func orNone(s string) string {
	if s == "" {
		return none
	}
	return s
}

func timeOrNone(t *time.Time) string {
	if t == nil {
		return none
	}
	return t.Local().Format(timeLayout)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}
