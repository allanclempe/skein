package index

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Lookups for resolving a session's task (internal/resolve). They only
// read, so they can run inside a store.Append callback.

// Candidate is a task a resolution lookup found, with its latest activity.
type Candidate struct {
	Task
	// Activity is the HLC of the latest event seen for the task: its
	// creation, rename, close or reopen, a ticket, pull request or commit
	// link, a segment, or usage reported for one of its segments.
	Activity string
}

// activity is an SQL expression for the latest activity HLC of the task
// whose id is in column col; ” when nothing is known of it.
func activity(col string) string {
	return strings.ReplaceAll(`max(
		coalesce((SELECT max(created_hlc, title_hlc, closed_hlc) FROM tasks WHERE id = @), ''),
		coalesce((SELECT max(hlc) FROM ticket_links WHERE task = @), ''),
		coalesce((SELECT max(hlc) FROM pr_links WHERE task = @), ''),
		coalesce((SELECT max(hlc) FROM commit_links WHERE task = @), ''),
		coalesce((SELECT max(hlc) FROM segments WHERE task = @), ''),
		coalesce((SELECT max(u.hlc) FROM segments s
			JOIN usage u ON u.harness = s.harness AND u.session = s.session AND u.segment_id = s.id
			WHERE s.task = @), ''))`, "@", col)
}

// candidateSelect selects the tasks whose ids the subquery c yields, with
// their activity. A task known only from events other than task.* has no
// row in tasks and counts as open.
func candidateSelect(c string) string {
	return `SELECT c.id, coalesce(t.title, ''), coalesce(t.closed, 0), coalesce(t.created_hlc, ''), ` +
		activity("c.id") + ` AS activity
	FROM (` + c + `) c
	LEFT JOIN tasks t ON t.id = c.id `
}

func scanCandidate(r *sql.Rows) (Candidate, error) {
	var c Candidate
	err := r.Scan(&c.ID, &c.Title, &c.Closed, &c.CreatedHLC, &c.Activity)
	return c, err
}

// SessionCurrentTask returns the task of the thread (harness, session)'s
// latest segment, closed or not; ok is false when the thread has none.
func (ix *Index) SessionCurrentTask(ctx context.Context, harness, session string) (t Task, ok bool, err error) {
	err = ix.db.QueryRowContext(ctx,
		`SELECT s.task, coalesce(t.title, ''), coalesce(t.closed, 0), coalesce(t.created_hlc, '')
		FROM thread_segments s LEFT JOIN tasks t ON t.id = s.task
		WHERE s.harness = ? AND s.session = ?`, harness, session).
		Scan(&t.ID, &t.Title, &t.Closed, &t.CreatedHLC)
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, false, nil
	}
	if err != nil {
		return Task{}, false, wrap("session current task", err)
	}
	return t, true, nil
}

// latestOpen returns the open task with the latest activity among the
// current tasks (latest segment) of the threads where selects.
func (ix *Index) latestOpen(ctx context.Context, what, where string, args ...any) (Candidate, bool, error) {
	found, err := query(ctx, ix.db, what, candidateSelect(`SELECT DISTINCT s.task AS id
		FROM threads th
		JOIN thread_segments s ON s.harness = th.harness AND s.session = th.session
		WHERE `+where)+`WHERE coalesce(t.closed, 0) = 0 ORDER BY activity DESC, c.id DESC LIMIT 1`,
		args, scanCandidate)
	if err != nil || len(found) == 0 {
		return Candidate{}, false, err
	}
	return found[0], true, nil
}

// LatestOpenTaskByBranch returns the open task, latest activity first,
// that a thread last seen on branch of repo is currently on (its latest
// segment). ok is false when there is none, and always for an empty repo
// or branch.
func (ix *Index) LatestOpenTaskByBranch(ctx context.Context, repo, branch string) (Candidate, bool, error) {
	if repo == "" || branch == "" {
		return Candidate{}, false, nil
	}
	return ix.latestOpen(ctx, "task by branch", `th.repo = ? AND th.branch = ?`, repo, branch)
}

// LatestOpenTaskByWorktree returns the open task, latest activity first,
// that a thread last seen in the worktree rooted at worktree on device is
// currently on. Worktree paths are local to a device, so they match only
// on it. ok is false when there is none, and always for an empty device
// or worktree.
func (ix *Index) LatestOpenTaskByWorktree(ctx context.Context, device, worktree string) (Candidate, bool, error) {
	if device == "" || worktree == "" {
		return Candidate{}, false, nil
	}
	return ix.latestOpen(ctx, "task by worktree", `th.device = ? AND th.worktree = ?`, device, worktree)
}

// TasksByTicketKey returns the tasks, open and closed, with an active link
// to the ticket key (any case) of provider, latest activity first. Links
// to the key without a provider (a bare key linked before its prefix was
// configured) match too; an empty provider matches every tracker.
func (ix *Index) TasksByTicketKey(ctx context.Context, provider, key string) ([]Candidate, error) {
	return query(ctx, ix.db, "tasks by ticket key", candidateSelect(`SELECT DISTINCT task AS id
		FROM active_ticket_links
		WHERE key = ?2 COLLATE NOCASE AND (?1 = '' OR provider = ?1 OR provider = '')`)+
		`ORDER BY activity DESC, c.id DESC`,
		[]any{provider, key}, scanCandidate)
}

// TaskContext is what a hook or agent needs to know about a task at a
// glance.
type TaskContext struct {
	Task
	// Activity is the HLC of the task's latest activity (Candidate).
	Activity string
	Tickets  []TicketLink
	PRs      []PRLink
	// Threads counts the threads with a segment on the task.
	Threads int
	// Summary is the latest summary of those threads; nil when none has
	// one.
	Summary *Summary
}

// TaskContextSummary returns the task's context; ok is false when the
// index knows nothing of it.
func (ix *Index) TaskContextSummary(ctx context.Context, id string) (c TaskContext, ok bool, err error) {
	found, err := query(ctx, ix.db, "task context", candidateSelect(`SELECT ? AS id`), []any{id}, scanCandidate)
	if err != nil {
		return TaskContext{}, false, err
	}
	if len(found) == 0 || (found[0].Activity == "") {
		return TaskContext{}, false, nil
	}
	c.Task, c.Activity = found[0].Task, found[0].Activity
	if c.Tickets, err = ix.TicketLinks(ctx, id); err != nil {
		return TaskContext{}, false, err
	}
	if c.PRs, err = ix.PRLinks(ctx, id); err != nil {
		return TaskContext{}, false, err
	}
	err = ix.db.QueryRowContext(ctx,
		`SELECT count(*) FROM (SELECT DISTINCT harness, session FROM segments WHERE task = ?)`, id).Scan(&c.Threads)
	if err != nil {
		return TaskContext{}, false, wrap("task context", err)
	}
	var s Summary
	err = ix.db.QueryRowContext(ctx, `SELECT m.text, m.source, m.hlc FROM summaries m
		WHERE EXISTS (SELECT 1 FROM segments g WHERE g.task = ? AND g.harness = m.harness AND g.session = m.session)
		ORDER BY m.hlc DESC LIMIT 1`, id).Scan(&s.Text, &s.Source, &s.HLC)
	switch {
	case err == nil:
		c.Summary = &s
	case !errors.Is(err, sql.ErrNoRows):
		return TaskContext{}, false, wrap("task context", err)
	}
	return c, true, nil
}
