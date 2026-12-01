package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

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
	Tickets []string `json:"tickets"`
}

func listJSON(tasks []task.Task, tickets map[string][]string) []listedTask {
	out := make([]listedTask, 0, len(tasks))
	for _, t := range tasks {
		tk := tickets[t.ID]
		if tk == nil {
			tk = []string{}
		}
		out = append(out, listedTask{t, tk})
	}
	return out
}

// changedJSON is what close and reopen print with --json.
type changedJSON struct {
	task.Task
	Changed bool `json:"changed"`
}

// writeTaskTable prints one line per task: short id, state, creation time,
// title and, when tickets is not nil, linked tickets.
func writeTaskTable(w io.Writer, tasks []task.Task, tickets map[string][]string, header bool) error {
	tw := newTable(w)
	if header {
		h := "ID\tSTATE\tCREATED\tTITLE"
		if tickets != nil {
			h += "\tTICKETS"
		}
		fmt.Fprintln(tw, h)
	}
	for _, t := range tasks {
		line := strings.Join([]string{t.ShortID, t.State(), timeOrNone(t.CreatedAt), orNone(t.Title)}, "\t")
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
	fmt.Fprintf(tw, "Created:\t%s\n", timeOrNone(d.CreatedAt))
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
			fmt.Fprintf(tw, "  %s#%d\t%s\t%s\t%s\n", p.Repo, p.Number, p.Provider, orNone(p.State), p.URL)
		}
	})
	section(w, "Commits", len(d.Commits), func(tw *tabwriter.Writer) {
		for _, c := range d.Commits {
			fmt.Fprintf(tw, "  %s\t%s\n", shortSHA(c.SHA), c.Repo)
		}
	})
	section(w, "Threads", len(d.Threads), func(tw *tabwriter.Writer) {
		for _, t := range d.Threads {
			var notes []string
			if t.Branch != "" {
				notes = append(notes, t.Branch)
			}
			if !t.Current {
				notes = append(notes, "moved to another task")
			}
			if t.Dismissed {
				notes = append(notes, "dismissed")
			}
			fmt.Fprintf(tw, "  %s %s\t%s\t%s\t%s\n", t.Harness, t.Session, timeOrNone(t.StartedAt), orNone(t.Cwd), strings.Join(notes, ", "))
			if t.Summary != "" {
				fmt.Fprintf(tw, "    %s\n", firstLine(t.Summary))
			}
		}
	})
	section(w, "Cost", len(d.Usage), func(tw *tabwriter.Writer) {
		fmt.Fprintln(tw, "  MODEL\tINPUT\tOUTPUT\tCACHE READ\tCACHE WRITE\tRUNTIME\tCOST")
		for _, u := range d.Usage {
			usageLine(tw, u.Model, u.Tokens, u.CostUSD, u.Partial)
		}
		if len(d.Usage) > 1 {
			usageLine(tw, "total", d.Cost.Tokens, d.Cost.TotalUSD, d.Cost.Partial)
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

func usageLine(w io.Writer, model string, t task.Tokens, usd *float64, partial bool) {
	fmt.Fprintf(w, "  %s\t%d\t%d\t%d\t%d\t%s\t%s\n", model, t.Input, t.Output, t.CacheRead, t.CacheWrite,
		time.Duration(t.RuntimeMs)*time.Millisecond, money(usd, partial))
}

// money prints a cost in USD, "—" when unknown, with a "+" when part of the
// usage has no cost so the real cost is higher.
func money(usd *float64, partial bool) string {
	if usd == nil {
		return none
	}
	s := "$" + strconv.FormatFloat(*usd, 'f', 2, 64)
	if partial {
		s += "+"
	}
	return s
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
