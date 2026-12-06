package task

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/resume"
)

// Detail is everything skein knows about one task: its links, threads and
// what they cost. Empty lists are empty, not nil, so they encode as [].
type Detail struct {
	Task
	Tickets      []Ticket      `json:"tickets"`
	PullRequests []PullRequest `json:"pull_requests"`
	Commits      []Commit      `json:"commits"`
	Threads      []Thread      `json:"threads"`
	// Usage is the task's usage per model, ordered by model.
	Usage []ModelUsage `json:"usage"`
	// Cost is the task's usage over every model and thread.
	Cost Spend `json:"cost"`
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

// PullRequest is a linked pull request, with its last refreshed state
// (empty until refreshed).
type PullRequest struct {
	Provider string `json:"provider"`
	Repo     string `json:"repo"`
	Number   int    `json:"number"`
	URL      string `json:"url,omitempty"`
	Title    string `json:"title,omitempty"`
	// State is open, merged or closed, and Draft whether an open pull
	// request is a draft, as last refreshed.
	State string `json:"state,omitempty"`
	Draft bool   `json:"draft,omitempty"`
	// Status is open, draft, merged or closed; empty until refreshed.
	Status string `json:"status,omitempty"`
}

// Commit is a linked commit.
type Commit struct {
	Repo string `json:"repo"`
	SHA  string `json:"sha"`
}

// Thread is a harness session with a segment on the task.
type Thread struct {
	Harness string `json:"harness"`
	Session string `json:"session"`
	// Title is a short single-line title computed at read time (ADR 0033):
	// harness title, else summary headline, else first prompt, else branch/cwd.
	Title     string     `json:"title,omitempty"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	Cwd       string     `json:"cwd,omitempty"`
	Branch    string     `json:"branch,omitempty"`
	Repo      string     `json:"repo,omitempty"`
	Worktree  string     `json:"worktree,omitempty"`
	Path      string     `json:"path,omitempty"`
	Device    string     `json:"device,omitempty"`
	// Local is true when the thread ran on this device.
	Local bool `json:"local"`
	// ResumeCommand resumes the thread in a POSIX shell when Local and Cwd is known.
	ResumeCommand string `json:"resume_command,omitempty"`
	Dismissed     bool   `json:"dismissed"`
	// Current is true when the thread's latest segment is on this task;
	// false when it has moved on to another task since.
	Current bool `json:"current"`
	// SplitPending is true when a backdated segment split is newer than the
	// thread's latest usage.reported and awaits transcript re-partitioning.
	SplitPending bool   `json:"split_pending,omitempty"`
	Summary      string `json:"summary,omitempty"`
	// Cost is the thread's usage counting toward this task.
	Cost Spend `json:"cost"`
}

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
		d.PullRequests = append(d.PullRequests, PullRequest{
			Provider: l.Provider, Repo: l.Repo, Number: l.Number, URL: l.URL, Title: l.Title,
			State: l.State, Draft: l.Draft, Status: l.Status(),
		})
	}
	commits, err := s.index.CommitLinks(ctx, t.ID)
	if err != nil {
		return Detail{}, err
	}
	for _, l := range commits {
		d.Commits = append(d.Commits, Commit{Repo: l.Repo, SHA: l.SHA})
	}

	if d.Threads, err = s.threads(ctx, t.ID, 0); err != nil {
		return Detail{}, err
	}

	rows, err := s.usage(ctx, index.UsageFilter{Task: t.ID})
	if err != nil {
		return Detail{}, err
	}
	threadCost := sumBy(rows, threadKey)
	for i, th := range d.Threads {
		d.Threads[i].Cost = threadCost[th.Harness+"\x00"+th.Session]
	}
	d.Usage = byModel(rows)
	slices.SortFunc(d.Usage, func(a, b ModelUsage) int { return strings.Compare(a.Model, b.Model) })
	d.Cost = total(rows)
	return d, nil
}

// RecentThreads returns at most n (every one when n <= 0) of the task id's
// threads, newest first, with their summaries but without cost.
func (s *Service) RecentThreads(ctx context.Context, id string, n int) ([]Thread, error) {
	return s.threads(ctx, id, n)
}

func (s *Service) threads(ctx context.Context, id string, n int) ([]Thread, error) {
	threads, err := s.index.TaskThreads(ctx, id)
	if err != nil {
		return nil, err
	}
	splitPending, err := s.index.SplitPendingThreads(ctx)
	if err != nil {
		return nil, err
	}
	out := []Thread{}
	for _, th := range threads {
		if n > 0 && len(out) == n {
			break
		}
		sum, ok, err := s.index.Summary(ctx, th.Harness, th.Session)
		if err != nil {
			return nil, err
		}
		var sumText string
		if ok {
			sumText = sum.Text
		}
		local, _, err := s.index.ThreadLocalOf(ctx, th.Harness, th.Session)
		if err != nil {
			return nil, err
		}
		built := s.buildThread(th, id, sumText, local)
		built.SplitPending = splitPending[index.ThreadKey{Harness: th.Harness, Session: th.Session}]
		out = append(out, built)
	}
	return out, nil
}

// buildThread populates a Thread with computed title, Local flag, and ResumeCommand.
func (s *Service) buildThread(th index.Thread, task, summaryText string, local index.ThreadLocal) Thread {
	dev := s.store.Device()
	isLocal := th.Device != "" && th.Device == dev
	firstPrompt := ""
	if s.indexPromptsEnabled() && len(local.Prompts) > 0 {
		firstPrompt = local.Prompts[0]
	}
	t := Thread{
		Harness:       th.Harness,
		Session:       th.Session,
		Title:         ThreadTitle(local.Title, summaryText, firstPrompt, th.Branch, th.Cwd, s.ignoredBranches()),
		Cwd:           th.Cwd,
		Branch:        th.Branch,
		Repo:          th.Repo,
		Worktree:      th.Worktree,
		Path:          th.Path,
		Device:        th.Device,
		Local:         isLocal,
		ResumeCommand: resume.LocalCommand(th.Harness, th.Session, th.Cwd, th.Device, dev),
		Dismissed:     th.Dismissed,
		Current:       task != "" && th.Task == task,
		Summary:       summaryText,
	}
	if !th.StartedAt.IsZero() {
		at := th.StartedAt
		t.StartedAt = &at
	}
	return t
}
