package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Task is a task's folded state.
type Task struct {
	ID     string
	Title  string
	Closed bool
	// CreatedHLC is the HLC of its earliest task.created; empty while only
	// later events of the task have been seen.
	CreatedHLC string
}

// TicketLink is an active link from a task to a tracker ticket, with the
// ticket's latest refreshed state.
type TicketLink struct {
	LinkID   string // id of the ticket.linked event
	Task     string
	Provider string
	Key      string
	URL      string
	Title    string
	Status   string
}

// PRLink is an active link from a task to a pull request, with its latest
// refreshed state.
type PRLink struct {
	LinkID   string // id of the pr.linked event
	Task     string
	Provider string
	Repo     string
	Number   int
	URL      string
	State    string
}

// CommitLink is an active link from a task to a commit.
type CommitLink struct {
	LinkID string // id of the commit.linked event
	Task   string
	Repo   string
	SHA    string
}

// Thread is a harness session's folded state.
type Thread struct {
	Harness   string
	Session   string
	Cwd       string
	StartedAt time.Time // zero until a thread.seen is folded
	Branch    string
	Path      string
	Repo      string
	Worktree  string
	Device    string // the device of the latest thread.seen
	Dismissed bool
	// Segment and Task are the thread's latest segment and its task; empty
	// when the thread has none.
	Segment string
	Task    string
}

// ThreadFilter selects threads. Empty fields match every thread.
type ThreadFilter struct {
	Branch string
	Cwd    string
	// Dismissed includes dismissed threads, which are hidden otherwise.
	Dismissed bool
}

// Usage is the usage of one model summed over a task's segments.
type Usage struct {
	Model        string
	Input        int64
	Output       int64
	CacheRead    int64
	CacheWrite   int64
	CacheWrite1h int64
	RuntimeMs    int64
	// CostUSD sums the costs harnesses reported; nil when none did.
	CostUSD *float64
	// CostPartial is true when some of the usage has no reported cost.
	CostPartial bool
}

// Summary is a thread's latest summary.
type Summary struct {
	Text   string
	Source string
	HLC    string
}

// MaxHLC returns the latest HLC folded into the index, events skipped by
// the read included; empty for an empty index.
func (ix *Index) MaxHLC(ctx context.Context) (string, error) {
	var s string
	err := ix.db.QueryRowContext(ctx, `SELECT max_hlc FROM meta WHERE id = 1`).Scan(&s)
	return s, wrap("max hlc", err)
}

// Task returns the task with id; ok is false when the index has none.
func (ix *Index) Task(ctx context.Context, id string) (t Task, ok bool, err error) {
	tasks, err := ix.tasks(ctx, `WHERE id = ?`, id)
	if err != nil || len(tasks) == 0 {
		return Task{}, false, err
	}
	return tasks[0], true, nil
}

// Tasks returns every task, oldest first.
func (ix *Index) Tasks(ctx context.Context) ([]Task, error) {
	return ix.tasks(ctx, "")
}

func (ix *Index) tasks(ctx context.Context, where string, args ...any) ([]Task, error) {
	return query(ctx, ix.db, "tasks",
		`SELECT id, title, closed, created_hlc FROM tasks `+where+` ORDER BY created_hlc = '', created_hlc, id`,
		args, func(r *sql.Rows) (Task, error) {
			var t Task
			err := r.Scan(&t.ID, &t.Title, &t.Closed, &t.CreatedHLC)
			return t, err
		})
}

// TicketLinks returns a task's active ticket links, oldest first. A ticket
// linked more than once is returned once per active link.
func (ix *Index) TicketLinks(ctx context.Context, task string) ([]TicketLink, error) {
	return query(ctx, ix.db, "ticket links",
		`SELECT l.id, l.task, l.provider, l.key, l.url, coalesce(t.title, ''), coalesce(t.status, '')
		FROM active_ticket_links l
		LEFT JOIN tickets t ON t.provider = l.provider AND t.key = l.key
		WHERE l.task = ? ORDER BY l.hlc`,
		[]any{task}, func(r *sql.Rows) (TicketLink, error) {
			var l TicketLink
			err := r.Scan(&l.LinkID, &l.Task, &l.Provider, &l.Key, &l.URL, &l.Title, &l.Status)
			return l, err
		})
}

// PRLinks returns a task's active pull request links, oldest first.
func (ix *Index) PRLinks(ctx context.Context, task string) ([]PRLink, error) {
	return query(ctx, ix.db, "pr links",
		`SELECT l.id, l.task, l.provider, l.repo, l.number, l.url, coalesce(p.state, '')
		FROM active_pr_links l
		LEFT JOIN pull_requests p ON p.provider = l.provider AND p.repo = l.repo AND p.number = l.number
		WHERE l.task = ? ORDER BY l.hlc`,
		[]any{task}, func(r *sql.Rows) (PRLink, error) {
			var l PRLink
			err := r.Scan(&l.LinkID, &l.Task, &l.Provider, &l.Repo, &l.Number, &l.URL, &l.State)
			return l, err
		})
}

// CommitLinks returns a task's active commit links, oldest first.
func (ix *Index) CommitLinks(ctx context.Context, task string) ([]CommitLink, error) {
	return query(ctx, ix.db, "commit links",
		`SELECT id, task, repo, sha FROM active_commit_links WHERE task = ? ORDER BY hlc`,
		[]any{task}, func(r *sql.Rows) (CommitLink, error) {
			var l CommitLink
			err := r.Scan(&l.LinkID, &l.Task, &l.Repo, &l.SHA)
			return l, err
		})
}

const threadSelect = `SELECT t.harness, t.session, t.cwd, t.started_at, t.branch, t.path, t.repo,
	t.worktree, t.device, t.dismissed, coalesce(s.id, ''), coalesce(s.task, '')
	FROM threads t
	LEFT JOIN thread_segments s ON s.harness = t.harness AND s.session = t.session `

func scanThread(r *sql.Rows) (Thread, error) {
	var t Thread
	var started string
	err := r.Scan(&t.Harness, &t.Session, &t.Cwd, &started, &t.Branch, &t.Path, &t.Repo,
		&t.Worktree, &t.Device, &t.Dismissed, &t.Segment, &t.Task)
	if err == nil && started != "" {
		t.StartedAt, err = time.Parse(time.RFC3339Nano, started)
	}
	return t, err
}

// Thread returns the thread (harness, session); ok is false when the index
// has none.
func (ix *Index) Thread(ctx context.Context, harness, session string) (t Thread, ok bool, err error) {
	threads, err := query(ctx, ix.db, "thread", threadSelect+`WHERE t.harness = ? AND t.session = ?`,
		[]any{harness, session}, scanThread)
	if err != nil || len(threads) == 0 {
		return Thread{}, false, err
	}
	return threads[0], true, nil
}

// Threads returns the threads f selects, newest first.
func (ix *Index) Threads(ctx context.Context, f ThreadFilter) ([]Thread, error) {
	where := `WHERE (?1 = '' OR t.branch = ?1) AND (?2 = '' OR t.cwd = ?2) AND (?3 OR t.dismissed = 0)`
	return query(ctx, ix.db, "threads", threadSelect+where+` ORDER BY t.started_at DESC, t.harness, t.session`,
		[]any{f.Branch, f.Cwd, f.Dismissed}, scanThread)
}

// TaskUsage returns a task's usage per model, summed over its segments,
// retroactively adopted usage included, ordered by model.
func (ix *Index) TaskUsage(ctx context.Context, task string) ([]Usage, error) {
	return query(ctx, ix.db, "task usage",
		`SELECT model, sum(input_tokens), sum(output_tokens), sum(cache_read_tokens),
			sum(cache_write_tokens), sum(cache_write_1h_tokens), sum(runtime_ms),
			sum(cost_usd), count(*) - count(cost_usd)
		FROM attributed_usage WHERE task = ? GROUP BY model ORDER BY model`,
		[]any{task}, func(r *sql.Rows) (Usage, error) {
			var u Usage
			var cost sql.NullFloat64
			var missing int
			err := r.Scan(&u.Model, &u.Input, &u.Output, &u.CacheRead, &u.CacheWrite,
				&u.CacheWrite1h, &u.RuntimeMs, &cost, &missing)
			if cost.Valid {
				u.CostUSD = &cost.Float64
			}
			u.CostPartial = missing > 0
			return u, err
		})
}

// Summary returns a thread's latest summary; ok is false when it has none.
func (ix *Index) Summary(ctx context.Context, harness, session string) (s Summary, ok bool, err error) {
	err = ix.db.QueryRowContext(ctx, `SELECT text, source, hlc FROM summaries WHERE harness = ? AND session = ?`,
		harness, session).Scan(&s.Text, &s.Source, &s.HLC)
	if errors.Is(err, sql.ErrNoRows) {
		return Summary{}, false, nil
	}
	if err != nil {
		return Summary{}, false, wrap("summary", err)
	}
	return s, true, nil
}

// query runs q and scans every row with scan.
func query[T any](ctx context.Context, q queryer, what, sqlText string, args []any, scan func(*sql.Rows) (T, error)) ([]T, error) {
	rows, err := q.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, fmt.Errorf("index: %s: %w", what, err)
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, fmt.Errorf("index: %s: %w", what, err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("index: %s: %w", what, err)
	}
	return out, nil
}
