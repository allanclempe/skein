package task

import (
	"context"
	"time"

	"github.com/allanclempe/skein/internal/index"
)

// Detail is everything skein knows about one task: its links, threads and
// what they cost. Empty lists are empty, not nil, so they encode as [].
type Detail struct {
	Task
	Tickets      []Ticket      `json:"tickets"`
	PullRequests []PullRequest `json:"pull_requests"`
	Commits      []Commit      `json:"commits"`
	Threads      []Thread      `json:"threads"`
	Usage        []ModelUsage  `json:"usage"`
	Cost         Cost          `json:"cost"`
}

// Ticket is a linked tracker ticket, with its last refreshed title and
// status (empty until refreshed).
type Ticket struct {
	Provider string `json:"provider"`
	Key      string `json:"key"`
	URL      string `json:"url,omitempty"`
	Title    string `json:"title,omitempty"`
	Status   string `json:"status,omitempty"`
}

// PullRequest is a linked pull request, with its last refreshed state.
type PullRequest struct {
	Provider string `json:"provider"`
	Repo     string `json:"repo"`
	Number   int    `json:"number"`
	URL      string `json:"url,omitempty"`
	State    string `json:"state,omitempty"`
}

// Commit is a linked commit.
type Commit struct {
	Repo string `json:"repo"`
	SHA  string `json:"sha"`
}

// Thread is a harness session with a segment on the task.
type Thread struct {
	Harness   string     `json:"harness"`
	Session   string     `json:"session"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	Cwd       string     `json:"cwd,omitempty"`
	Branch    string     `json:"branch,omitempty"`
	Repo      string     `json:"repo,omitempty"`
	Worktree  string     `json:"worktree,omitempty"`
	Path      string     `json:"path,omitempty"`
	Device    string     `json:"device,omitempty"`
	Dismissed bool       `json:"dismissed"`
	// Current is true when the thread's latest segment is on this task;
	// false when it has moved on to another task since.
	Current bool   `json:"current"`
	Summary string `json:"summary,omitempty"`
}

// Tokens are token counts and agent runtime.
type Tokens struct {
	Input        int64 `json:"input"`
	Output       int64 `json:"output"`
	CacheRead    int64 `json:"cache_read"`
	CacheWrite   int64 `json:"cache_write"`
	CacheWrite1h int64 `json:"cache_write_1h"`
	RuntimeMs    int64 `json:"runtime_ms"`
}

func (t *Tokens) add(u Tokens) {
	t.Input += u.Input
	t.Output += u.Output
	t.CacheRead += u.CacheRead
	t.CacheWrite += u.CacheWrite
	t.CacheWrite1h += u.CacheWrite1h
	t.RuntimeMs += u.RuntimeMs
}

// ModelUsage is one model's usage summed over the task's segments.
type ModelUsage struct {
	Model string `json:"model"`
	Tokens
	// ReportedUSD sums the costs the harness reported; nil when it reported
	// none.
	ReportedUSD *float64 `json:"reported_usd,omitempty"`
	// EstimatedUSD is the read-time estimate, made only when no cost was
	// reported and an Estimator is set; never stored in events.
	EstimatedUSD *float64 `json:"estimated_usd,omitempty"`
	// CostUSD is ReportedUSD, else EstimatedUSD; nil when neither is known.
	CostUSD *float64 `json:"cost_usd,omitempty"`
	// Partial is true when part of this usage has no cost.
	Partial bool `json:"partial"`
}

// Cost is a task's usage and cost over every model.
type Cost struct {
	Tokens
	ReportedUSD  *float64 `json:"reported_usd,omitempty"`
	EstimatedUSD *float64 `json:"estimated_usd,omitempty"`
	// TotalUSD sums each model's CostUSD; nil when no model has one.
	TotalUSD *float64 `json:"total_usd,omitempty"`
	// Partial is true when some usage has no cost, so the real total is
	// higher than TotalUSD.
	Partial bool `json:"partial"`
}

// Estimator prices one model's usage at read time, from a price table, for
// usage the harness reported no cost for; ok is false when it cannot price
// the model. Estimates are computed on every read and never written into
// events (docs/spec/events.md). Service.Estimate is nil until a price table
// exists, so cost is the reported cost alone.
type Estimator func(u index.Usage) (usd float64, ok bool)

// Show returns the task ref names with its links, threads and cost.
func (s *Service) Show(ctx context.Context, ref string) (Detail, error) {
	t, err := s.Resolve(ctx, ref)
	if err != nil {
		return Detail{}, err
	}
	d := Detail{
		Task:         t,
		Tickets:      []Ticket{},
		PullRequests: []PullRequest{},
		Commits:      []Commit{},
		Threads:      []Thread{},
		Usage:        []ModelUsage{},
	}

	tickets, err := s.index.TicketLinks(ctx, t.ID)
	if err != nil {
		return Detail{}, err
	}
	for _, l := range tickets {
		d.Tickets = append(d.Tickets, Ticket{Provider: l.Provider, Key: l.Key, URL: l.URL, Title: l.Title, Status: l.Status})
	}
	prs, err := s.index.PRLinks(ctx, t.ID)
	if err != nil {
		return Detail{}, err
	}
	for _, l := range prs {
		d.PullRequests = append(d.PullRequests, PullRequest{Provider: l.Provider, Repo: l.Repo, Number: l.Number, URL: l.URL, State: l.State})
	}
	commits, err := s.index.CommitLinks(ctx, t.ID)
	if err != nil {
		return Detail{}, err
	}
	for _, l := range commits {
		d.Commits = append(d.Commits, Commit{Repo: l.Repo, SHA: l.SHA})
	}

	threads, err := s.index.TaskThreads(ctx, t.ID)
	if err != nil {
		return Detail{}, err
	}
	for _, th := range threads {
		out := Thread{
			Harness: th.Harness, Session: th.Session, Cwd: th.Cwd, Branch: th.Branch,
			Repo: th.Repo, Worktree: th.Worktree, Path: th.Path, Device: th.Device,
			Dismissed: th.Dismissed, Current: th.Task == t.ID,
		}
		if !th.StartedAt.IsZero() {
			at := th.StartedAt
			out.StartedAt = &at
		}
		sum, ok, err := s.index.Summary(ctx, th.Harness, th.Session)
		if err != nil {
			return Detail{}, err
		}
		if ok {
			out.Summary = sum.Text
		}
		d.Threads = append(d.Threads, out)
	}

	usage, err := s.index.TaskUsage(ctx, t.ID)
	if err != nil {
		return Detail{}, err
	}
	d.Usage, d.Cost = costOf(usage, s.Estimate)
	return d, nil
}

// costOf prices each model's usage and adds it up. A model the harness
// reported a cost for keeps it, even when only part of its usage had one;
// estimate, when not nil, prices only models with no reported cost at all.
func costOf(usage []index.Usage, estimate Estimator) ([]ModelUsage, Cost) {
	out := []ModelUsage{}
	var total Cost
	for _, u := range usage {
		m := ModelUsage{
			Model: u.Model,
			Tokens: Tokens{
				Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite,
				CacheWrite1h: u.CacheWrite1h, RuntimeMs: u.RuntimeMs,
			},
			ReportedUSD: u.CostUSD,
			Partial:     u.CostPartial,
		}
		switch {
		case u.CostUSD != nil:
			m.CostUSD = u.CostUSD
			total.ReportedUSD = addUSD(total.ReportedUSD, *u.CostUSD)
		case estimate != nil:
			if usd, ok := estimate(u); ok {
				m.EstimatedUSD, m.CostUSD, m.Partial = &usd, &usd, false
				total.EstimatedUSD = addUSD(total.EstimatedUSD, usd)
			}
		}
		if m.CostUSD == nil {
			m.Partial = true
		} else {
			total.TotalUSD = addUSD(total.TotalUSD, *m.CostUSD)
		}
		total.Partial = total.Partial || m.Partial
		total.add(m.Tokens)
		out = append(out, m)
	}
	return out, total
}

func addUSD(sum *float64, v float64) *float64 {
	if sum == nil {
		return &v
	}
	v += *sum
	return &v
}
