package task

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/index"
)

// LogOptions configure Service.Log (ADR 0034).
type LogOptions struct {
	Since time.Time
	Repo  string
	Now   func() time.Time
}

// LogReport is the standup / daily work rollup (`skein log --json`).
type LogReport struct {
	Since    time.Time     `json:"since"`
	Tasks    []LogTask     `json:"tasks"`
	Untasked []FoundThread `json:"untasked"`
	Total    Spend         `json:"total"`
}

// LogTask is one task active in the log window with its threads and spend.
type LogTask struct {
	Task
	Tickets []string      `json:"tickets"`
	Threads []FoundThread `json:"threads"`
	Cost    Spend         `json:"cost"`
}

// ParseSince parses a human-friendly --since value into a UTC timestamp:
// "", "24h", "7d", "today", "yesterday", a Go duration, a YYYY-MM-DD date,
// or an RFC 3339 timestamp.
func ParseSince(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return now.UTC().Add(-24 * time.Hour), nil
	}
	local := now.In(now.Location())
	switch strings.ToLower(s) {
	case "today":
		y, m, d := local.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, local.Location()).UTC(), nil
	case "yesterday":
		y, m, d := local.AddDate(0, 0, -1).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, local.Location()).UTC(), nil
	}
	if strings.HasSuffix(s, "d") {
		if days, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil && days > 0 {
			return now.UTC().Add(-time.Duration(days) * 24 * time.Hour), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return now.UTC().Add(-d), nil
	}
	if t, err := time.ParseInLocation("2006-01-02", s, local.Location()); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid --since %q: use today, yesterday, a duration like 24h or 7d, or YYYY-MM-DD", s)
}

// Log returns a standup-style rollup of work active at or after opts.Since,
// grouped by task plus untasked threads (ADR 0034).
func (s *Service) Log(ctx context.Context, opts LogOptions) (LogReport, error) {
	if err := s.Sync(ctx); err != nil {
		return LogReport{}, err
	}
	since := opts.Since.UTC()
	if since.IsZero() {
		nowFn := opts.Now
		if nowFn == nil {
			nowFn = time.Now
		}
		since = nowFn().UTC().Add(-24 * time.Hour)
	}
	out := LogReport{Since: since, Tasks: []LogTask{}, Untasked: []FoundThread{}}

	allTasks, names, err := s.all(ctx)
	if err != nil {
		return LogReport{}, err
	}
	taskByID := make(map[string]index.Task, len(allTasks))
	for _, t := range allTasks {
		taskByID[t.ID] = t
	}
	allThreads, err := s.index.Threads(ctx, index.ThreadFilter{Dismissed: false})
	if err != nil {
		return LogReport{}, err
	}
	summaries, err := s.index.Summaries(ctx)
	if err != nil {
		return LogReport{}, err
	}
	usageRows, err := s.usage(ctx, index.UsageFilter{})
	if err != nil {
		return LogReport{}, err
	}
	threadCosts := sumBy(usageRows, threadKey)

	// Also mark any thread that reported usage at or after since as active.
	sinceHLC := fmt.Sprintf("%013d", since.UnixMilli())
	recentUsage, err := s.index.UsageRows(ctx, index.UsageFilter{SinceHLC: sinceHLC})
	if err != nil {
		return LogReport{}, err
	}
	activeByUsage := map[index.ThreadKey]bool{}
	for _, r := range recentUsage {
		activeByUsage[index.ThreadKey{Harness: r.Harness, Session: r.Session}] = true
	}

	byTask := map[string][]FoundThread{}
	taskLatest := map[string]time.Time{}
	for _, th := range allThreads {
		k := index.ThreadKey{Harness: th.Harness, Session: th.Session}
		if th.StartedAt.Before(since) && !activeByUsage[k] {
			continue
		}
		if opts.Repo != "" {
			hay := firstNonEmpty(th.Repo, th.Cwd)
			if !strings.Contains(strings.ToLower(hay), strings.ToLower(opts.Repo)) {
				continue
			}
		}
		loc, _, err := s.index.ThreadLocalOf(ctx, th.Harness, th.Session)
		if err != nil {
			return LogReport{}, err
		}
		built := s.buildThread(th, th.Task, summaries[k], loc)
		built.Cost = threadCosts[th.Harness+"\x00"+th.Session]
		ft := FoundThread{Thread: built}
		out.Total.Add(built.Cost)

		if th.Task != "" {
			if _, ok := taskByID[th.Task]; ok {
				byTask[th.Task] = append(byTask[th.Task], ft)
				if th.StartedAt.After(taskLatest[th.Task]) {
					taskLatest[th.Task] = th.StartedAt
				}
				continue
			}
		}
		out.Untasked = append(out.Untasked, ft)
	}

	taskIDs := make([]string, 0, len(byTask))
	for id := range byTask {
		taskIDs = append(taskIDs, id)
	}
	slices.SortFunc(taskIDs, func(a, b string) int {
		if taskLatest[a].After(taskLatest[b]) {
			return -1
		}
		if taskLatest[b].After(taskLatest[a]) {
			return 1
		}
		return strings.Compare(a, b)
	})

	for _, id := range taskIDs {
		tickets, err := s.Tickets(ctx, id)
		if err != nil {
			return LogReport{}, err
		}
		if tickets == nil {
			tickets = []string{}
		}
		ths := byTask[id]
		var taskSpend Spend
		for _, th := range ths {
			taskSpend.Add(th.Cost)
		}
		out.Tasks = append(out.Tasks, LogTask{
			Task:    toTask(taskByID[id], names),
			Tickets: tickets,
			Threads: ths,
			Cost:    taskSpend,
		})
	}
	return out, nil
}
