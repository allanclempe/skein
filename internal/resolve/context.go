package resolve

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/allanclempe/skein/internal/format"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/task"
)

// Report is what `skein resolve` prints: the resolution, what was
// recorded, the task at a glance and the context line hooks inject.
type Report struct {
	Source Source `json:"source"`
	// Via is the provenance of the active segment (explicit, triage,
	// ticket, branch, pr) when known.
	Via string `json:"via,omitempty"`
	// Task is the resolved task; nil when unattached, or when a read-only
	// resolve found a task to create (Create).
	Task *TaskSummary `json:"task"`
	// Ticket is the configured ticket key found in the branch, if any.
	Ticket *Ticket `json:"ticket,omitempty"`
	// Create is the title of the task a recording resolve would create;
	// set only by a read-only resolve.
	Create        string   `json:"create,omitempty"`
	Repo          string   `json:"repo,omitempty"`
	Branch        string   `json:"branch,omitempty"`
	BranchIgnored bool     `json:"branch_ignored,omitempty"`
	Worktree      string   `json:"worktree,omitempty"`
	Recorded      Recorded `json:"recorded"`
	// Context is the one or two lines a hook shows the agent; empty when
	// no task is resolved.
	Context string `json:"context"`
	// PricingError says why the price table could not be loaded in full;
	// costs were then estimated from the built-in snapshot, or not at all.
	// Resolve never fails over it (ADR 0015).
	PricingError string `json:"pricing_error,omitempty"`
}

// TaskSummary is a task at a glance.
type TaskSummary struct {
	ID           string             `json:"id"`
	ShortID      string             `json:"short_id"`
	Title        string             `json:"title"`
	Tickets      []task.Ticket      `json:"tickets"`
	PullRequests []task.PullRequest `json:"pull_requests"`
	// EarlierThreads counts the task's other threads: every thread with a
	// segment on it but the one resolving.
	EarlierThreads int `json:"earlier_threads"`
	// LastSummary is the latest summary written by any of its threads.
	LastSummary string `json:"last_summary,omitempty"`
	// CostUSD is the task's cost so far, priced at read time: reported
	// costs plus estimates; nil when no usage has a cost. CostEstimated:
	// part of it is an estimate. CostUnknown: part of the usage has no cost.
	CostUSD       *float64 `json:"cost_usd,omitempty"`
	CostEstimated bool     `json:"cost_estimated,omitempty"`
	CostUnknown   bool     `json:"cost_unknown,omitempty"`
}

// NewReport builds the report of res for the thread (harness, session),
// reading the task from tasks and ix.
func NewReport(ctx context.Context, tasks *task.Service, ix *index.Index, in Input, res Resolution, rec Recorded) (Report, error) {
	r := Report{Source: res.Source, Via: res.Via, Ticket: res.Ticket, Create: res.Create, BranchIgnored: res.BranchIgnored, Recorded: rec}
	if res.Git != nil {
		r.Repo, r.Branch, r.Worktree = res.Git.Repo, res.Git.Branch, res.Git.Worktree
	} else {
		r.Branch = in.Branch
	}
	if res.Task == nil {
		return r, nil
	}
	d, err := tasks.Show(ctx, res.Task.ID)
	if err != nil {
		return Report{}, err
	}
	s := &TaskSummary{
		ID: d.ID, ShortID: d.ShortID, Title: d.Title,
		Tickets: d.Tickets, PullRequests: d.PullRequests,
		CostUSD: d.Cost.CostUSD, CostEstimated: d.Cost.Estimated, CostUnknown: d.Cost.Unknown,
	}
	for _, th := range d.Threads {
		if th.Harness != in.Harness || th.Session != in.Session {
			s.EarlierThreads++
		}
	}
	c, ok, err := ix.TaskContextSummary(ctx, d.ID)
	if err != nil {
		return Report{}, err
	}
	if ok && c.Summary != nil {
		s.LastSummary = c.Summary.Text
	}
	r.Task, r.Context = s, s.Context()
	return r, nil
}

// summaryMax is the most characters of the last summary the context shows.
const summaryMax = 100

// Context renders the summary in at most two lines, leaving out what is
// not known:
//
//	[skein] Task "Export invoices as CSV" (1v6r4xna) · BLA-733 · PR #88 (open)
//	        4 earlier threads · last: "pagination done, timezone bug left" · ~$3.10 so far
func (s *TaskSummary) Context() string {
	first := []string{`[skein] Task "` + s.Title + `" (` + s.ShortID + `)`}
	var keys []string
	for _, t := range s.Tickets {
		keys = appendNew(keys, t.Key)
	}
	if len(keys) > 0 {
		first = append(first, strings.Join(keys, ", "))
	}
	var prs []string
	for _, p := range s.PullRequests {
		pr := "PR #" + strconv.Itoa(p.Number)
		if p.State != "" {
			pr += " (" + p.State + ")"
		}
		prs = appendNew(prs, pr)
	}
	if len(prs) > 0 {
		first = append(first, strings.Join(prs, ", "))
	}

	var second []string
	switch s.EarlierThreads {
	case 0:
	case 1:
		second = append(second, "1 earlier thread")
	default:
		second = append(second, strconv.Itoa(s.EarlierThreads)+" earlier threads")
	}
	if text := clip(s.LastSummary, summaryMax); text != "" {
		second = append(second, `last: "`+text+`"`)
	}
	if s.CostUSD != nil || s.CostUnknown {
		second = append(second, format.USD(s.CostUSD, s.CostEstimated, s.CostUnknown)+" so far")
	}

	out := strings.Join(first, " · ")
	if len(second) > 0 {
		out += "\n        " + strings.Join(second, " · ")
	}
	return out
}

func appendNew(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

// clip puts text on one line and shortens it to at most n characters,
// ending in "…" when cut.
func clip(text string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) <= n {
		return text
	}
	runes := []rune(text)
	return strings.TrimRight(string(runes[:n-1]), " ") + "…"
}
