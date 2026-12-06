package index

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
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
	// State is open, merged or closed; empty until a pr.refreshed is
	// folded. Draft qualifies an open pull request.
	State string
	Draft bool
	Title string
	Head  string
}

// Status is the pull request's PRStatus: open, draft, merged or closed.
func (l PRLink) Status() string { return PRStatus(l.State, l.Draft) }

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
	// Detached is true when the thread's latest segment state is detached
	// (a segment.detached after its latest segment.started, or its latest
	// segment.started was reassigned to "").
	Detached bool
	// Segment and Task are the thread's latest active segment and its
	// effective task; empty when the thread has none or is detached.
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

// TasksWithTicket returns the tasks with an active link to the ticket key,
// oldest first. The key matches in any case; provider, when not empty,
// restricts the match to that tracker.
func (ix *Index) TasksWithTicket(ctx context.Context, provider, key string) ([]Task, error) {
	return ix.tasks(ctx, `WHERE id IN (SELECT task FROM active_ticket_links
		WHERE key = ?2 COLLATE NOCASE AND (?1 = '' OR provider = ?1))`, provider, key)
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
		`SELECT l.id, l.task, l.provider, l.repo, l.number, l.url, coalesce(p.state, ''),
			coalesce(p.draft, 0), coalesce(p.title, ''), coalesce(p.head, '')
		FROM active_pr_links l
		LEFT JOIN pull_requests p ON p.provider = l.provider AND p.repo = l.repo AND p.number = l.number
		WHERE l.task = ? ORDER BY l.hlc`,
		[]any{task}, func(r *sql.Rows) (PRLink, error) {
			var l PRLink
			err := r.Scan(&l.LinkID, &l.Task, &l.Provider, &l.Repo, &l.Number, &l.URL, &l.State, &l.Draft, &l.Title, &l.Head)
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

// CommitKey is the natural key of a commit link within one repo.
type CommitKey struct {
	Task string
	SHA  string
}

// CommitLinkHistory returns every (task, sha) that has ever been linked in
// repo, unlinked or not: true while at least one of its links is active,
// false once every one was unlinked. Writers that infer links (commit
// trailer scans) check it so they never link again what a person unlinked.
func (ix *Index) CommitLinkHistory(ctx context.Context, repo string) (map[CommitKey]bool, error) {
	type seen struct {
		key    CommitKey
		active bool
	}
	rows, err := query(ctx, ix.db, "commit link history",
		`SELECT l.task, l.sha, max(NOT EXISTS (SELECT 1 FROM commit_unlinks u WHERE u.link = l.id))
		FROM commit_links l WHERE l.repo = ? GROUP BY l.task, l.sha`,
		[]any{repo}, func(r *sql.Rows) (seen, error) {
			var v seen
			err := r.Scan(&v.key.Task, &v.key.SHA, &v.active)
			return v, err
		})
	if err != nil {
		return nil, err
	}
	out := make(map[CommitKey]bool, len(rows))
	for _, v := range rows {
		out[v.key] = v.active
	}
	return out, nil
}

const threadDetachedExpr = `(
	EXISTS (
		SELECT 1 FROM segment_detaches d
		WHERE d.harness = t.harness AND d.session = t.session
			AND NOT EXISTS (
				SELECT 1 FROM segments x
				WHERE x.harness = t.harness AND x.session = t.session
					AND (x.effective_ms > d.effective_ms OR (x.effective_ms = d.effective_ms AND x.hlc > d.hlc))
			)
	)
	OR EXISTS (
		SELECT 1 FROM effective_segments es
		WHERE es.harness = t.harness AND es.session = t.session AND es.task = ''
			AND es.id = (
				SELECT x.id FROM segments x
				WHERE x.harness = t.harness AND x.session = t.session
				ORDER BY x.effective_ms DESC, x.hlc DESC LIMIT 1
			)
	)
)`

const threadSelect = `SELECT t.harness, t.session, t.cwd, t.started_at, t.branch, t.path, t.repo,
	t.worktree, t.device, t.dismissed, ` + threadDetachedExpr + `, coalesce(s.id, ''), coalesce(s.task, '')
	FROM threads t
	LEFT JOIN thread_segments s ON s.harness = t.harness AND s.session = t.session `

func scanThread(r *sql.Rows) (Thread, error) {
	var t Thread
	var started string
	err := r.Scan(&t.Harness, &t.Session, &t.Cwd, &started, &t.Branch, &t.Path, &t.Repo,
		&t.Worktree, &t.Device, &t.Dismissed, &t.Detached, &t.Segment, &t.Task)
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

// TaskThreads returns the threads with a segment on task, any segment and
// not only their latest, dismissed ones included, newest first. A thread
// whose thread.seen has not been folded yet has only its harness, session
// and segment set.
func (ix *Index) TaskThreads(ctx context.Context, task string) ([]Thread, error) {
	return query(ctx, ix.db, "task threads",
		`SELECT k.harness, k.session, coalesce(t.cwd, ''), coalesce(t.started_at, ''),
			coalesce(t.branch, ''), coalesce(t.path, ''), coalesce(t.repo, ''),
			coalesce(t.worktree, ''), coalesce(t.device, ''), coalesce(t.dismissed, 0),
			(
				EXISTS (
					SELECT 1 FROM segment_detaches d
					WHERE d.harness = k.harness AND d.session = k.session
						AND NOT EXISTS (
							SELECT 1 FROM segments x
							WHERE x.harness = k.harness AND x.session = k.session
								AND (x.effective_ms > d.effective_ms OR (x.effective_ms = d.effective_ms AND x.hlc > d.hlc))
						)
				)
				OR EXISTS (
					SELECT 1 FROM effective_segments es
					WHERE es.harness = k.harness AND es.session = k.session AND es.task = ''
						AND es.id = (
							SELECT x.id FROM segments x
							WHERE x.harness = k.harness AND x.session = k.session
							ORDER BY x.effective_ms DESC, x.hlc DESC LIMIT 1
						)
				)
			),
			coalesce(s.id, ''), coalesce(s.task, '')
		FROM (SELECT DISTINCT harness, session FROM effective_segments WHERE task = ?) k
		LEFT JOIN threads t ON t.harness = k.harness AND t.session = k.session
		LEFT JOIN thread_segments s ON s.harness = k.harness AND s.session = k.session
		ORDER BY coalesce(t.started_at, '') DESC, k.harness, k.session`,
		[]any{task}, scanThread)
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

// DefaultSearchLimit is the number of hits Search returns when asked for
// none in particular.
const DefaultSearchLimit = 20

// SearchHit is one search result: a task, or an unattached thread (one with
// no segment) found through its summary.
type SearchHit struct {
	// Task is the task found; empty for a thread hit.
	Task string
	// Harness and Session are the thread found; empty for a task hit.
	Harness string
	Session string
	// Score is the hit's BM25 score; lower is a better match.
	Score float64
}

// Search weights: a match in a task's title counts ten times one in a
// summary, a match in a linked ticket's key or title five times. A thread
// summary weighs as a task's summaries do. Unindexed columns weigh nothing.
const searchSQL = `SELECT 0 AS kind, task_id, '', '', bm25(tasks_fts, 0.0, 10.0, 5.0, 1.0) AS score
		FROM tasks_fts WHERE tasks_fts MATCH ?1
	UNION ALL
	SELECT 1, '', harness, session, bm25(threads_fts, 0.0, 0.0, 1.0)
		FROM threads_fts WHERE threads_fts MATCH ?1
	ORDER BY score, kind, 2, 3, 4
	LIMIT ?2`

// Search returns the tasks and unattached threads matching text, best
// first, at most limit of them (DefaultSearchLimit when limit <= 0). Every
// word of text must match, in any field of the task: its title, a linked
// ticket's key or title, or a summary of one of its threads. A word ending
// in * matches as a prefix. Punctuation in a word only separates its parts,
// which must then match next to each other, so "BLA-733" finds the ticket
// BLA-733; FTS5 syntax is never interpreted, so no input is a syntax error.
// Text without letters or digits matches nothing.
func (ix *Index) Search(ctx context.Context, text string, limit int) ([]SearchHit, error) {
	match := matchExpr(text)
	if match == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	return query(ctx, ix.db, "search", searchSQL, []any{match, limit}, func(r *sql.Rows) (SearchHit, error) {
		var h SearchHit
		var kind int
		err := r.Scan(&kind, &h.Task, &h.Harness, &h.Session, &h.Score)
		return h, err
	})
}

// matchExpr turns free text into an FTS5 query of quoted phrases, one per
// whitespace-separated word, which FTS5 joins with AND. Each phrase holds
// the word's runs of letters, digits and marks; everything else, quotes and
// FTS5 operators included, only separates them. A trailing * makes the
// phrase a prefix query.
func matchExpr(text string) string {
	var phrases []string
	for _, word := range strings.Fields(text) {
		parts := strings.FieldsFunc(word, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
		})
		if len(parts) == 0 {
			continue
		}
		p := `"` + strings.Join(parts, " ") + `"`
		if strings.HasSuffix(word, "*") {
			p += "*"
		}
		phrases = append(phrases, p)
	}
	return strings.Join(phrases, " ")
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

// Segment is one segment.started of a thread, with its effective task
// (after any segment.reassigned).
type Segment struct {
	ID           string // id of the segment.started event
	Task         string // effective task id; "" when reassigned to untasked
	OriginalTask string // task id from the segment.started envelope
	Retroactive  bool
	Via          string
	At           *time.Time // non-nil when backdated
	EffectiveMs  int64      // effective start in Unix milliseconds (At or HLC wall time)
	HLC          string
}

// ThreadSegments returns every segment of the thread (harness, session),
// oldest first by (effective_ms, hlc).
func (ix *Index) ThreadSegments(ctx context.Context, harness, session string) ([]Segment, error) {
	return query(ctx, ix.db, "thread segments",
		`SELECT id, task, original_task, retroactive, via, at, effective_ms, hlc FROM effective_segments WHERE harness = ? AND session = ? ORDER BY effective_ms, hlc`,
		[]any{harness, session}, func(r *sql.Rows) (Segment, error) {
			var s Segment
			var atStr string
			err := r.Scan(&s.ID, &s.Task, &s.OriginalTask, &s.Retroactive, &s.Via, &atStr, &s.EffectiveMs, &s.HLC)
			if err == nil && atStr != "" {
				if parsed, perr := time.Parse(time.RFC3339Nano, atStr); perr == nil {
					s.At = &parsed
				}
			}
			return s, err
		})
}

// SegmentBoundary is a point in a thread's segment timeline used to
// partition transcript usage: a segment.started or a segment.detached.
type SegmentBoundary struct {
	ID          string
	HLC         string
	EffectiveMs int64
	At          string
	Detached    bool
}

// ThreadSegmentBoundaries returns the thread's segment.started and
// segment.detached boundaries, oldest first by (effective_ms, hlc). Each
// boundary carries its event ULID so post-detach usage is keyed by the
// detach event id and never collides with pre-segment "" usage or triggers
// retroactive adoption.
func (ix *Index) ThreadSegmentBoundaries(ctx context.Context, harness, session string) ([]SegmentBoundary, error) {
	return query(ctx, ix.db, "thread segment boundaries",
		`SELECT id, hlc, effective_ms, at, 0 AS detached FROM segments WHERE harness = ?1 AND session = ?2
		UNION ALL
		SELECT id, hlc, effective_ms, at, 1 AS detached FROM segment_detaches WHERE harness = ?1 AND session = ?2
		ORDER BY effective_ms, hlc`,
		[]any{harness, session}, func(r *sql.Rows) (SegmentBoundary, error) {
			var b SegmentBoundary
			err := r.Scan(&b.ID, &b.HLC, &b.EffectiveMs, &b.At, &b.Detached)
			return b, err
		})
}

// SegmentsHash returns a deterministic fingerprint of a thread's ordered
// segment boundaries, or "" when the thread has no boundaries.
func SegmentsHash(boundaries []SegmentBoundary) string {
	if len(boundaries) == 0 {
		return ""
	}
	h := sha256.New()
	for _, b := range boundaries {
		h.Write([]byte(b.ID))
		h.Write([]byte{':'})
		h.Write([]byte(strconv.FormatInt(b.EffectiveMs, 10)))
		h.Write([]byte{':'})
		h.Write([]byte(b.HLC))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// ThreadSegmentsHash returns the SegmentsHash of (harness, session).
func (ix *Index) ThreadSegmentsHash(ctx context.Context, harness, session string) (string, error) {
	boundaries, err := ix.ThreadSegmentBoundaries(ctx, harness, session)
	if err != nil {
		return "", err
	}
	return SegmentsHash(boundaries), nil
}

// AllThreadSegmentHashes returns SegmentsHash for every thread that has at
// least one segment or detach boundary.
func (ix *Index) AllThreadSegmentHashes(ctx context.Context) (map[ThreadKey]string, error) {
	type row struct {
		k ThreadKey
		b SegmentBoundary
	}
	rows, err := query(ctx, ix.db, "all thread segment hashes",
		`SELECT harness, session, id, hlc, effective_ms, at, 0 AS detached FROM segments
		UNION ALL
		SELECT harness, session, id, hlc, effective_ms, at, 1 AS detached FROM segment_detaches
		ORDER BY harness, session, effective_ms, hlc`,
		nil, func(r *sql.Rows) (row, error) {
			var v row
			err := r.Scan(&v.k.Harness, &v.k.Session, &v.b.ID, &v.b.HLC, &v.b.EffectiveMs, &v.b.At, &v.b.Detached)
			return v, err
		})
	if err != nil {
		return nil, err
	}
	grouped := map[ThreadKey][]SegmentBoundary{}
	for _, v := range rows {
		grouped[v.k] = append(grouped[v.k], v.b)
	}
	out := make(map[ThreadKey]string, len(grouped))
	for k, bs := range grouped {
		out[k] = SegmentsHash(bs)
	}
	return out, nil
}

// ThreadSplitPending reports whether (harness, session) has a backdated
// segment or detach boundary (at <> ”) whose event HLC is newer than the
// thread's latest usage.reported HLC, indicating its transcript has not yet
// been re-partitioned since the split.
func (ix *Index) ThreadSplitPending(ctx context.Context, harness, session string) (bool, error) {
	var pending int
	err := ix.db.QueryRowContext(ctx, `SELECT (
		EXISTS (SELECT 1 FROM usage u WHERE u.harness = ?1 AND u.session = ?2)
		AND coalesce((
			SELECT MAX(hlc) FROM (
				SELECT hlc FROM segments WHERE harness = ?1 AND session = ?2 AND at <> ''
				UNION ALL
				SELECT hlc FROM segment_detaches WHERE harness = ?1 AND session = ?2 AND at <> ''
			)
		), '') > coalesce((SELECT MAX(reported_hlc) FROM usage WHERE harness = ?1 AND session = ?2), '')
	)`, harness, session).Scan(&pending)
	if err != nil {
		return false, wrap("thread split pending", err)
	}
	return pending != 0, nil
}

// SplitPendingThreads returns the set of threads that currently have a
// backdated split awaiting transcript re-partitioning.
func (ix *Index) SplitPendingThreads(ctx context.Context) (map[ThreadKey]bool, error) {
	rows, err := query(ctx, ix.db, "split pending threads",
		`SELECT b.harness, b.session
		FROM (
			SELECT harness, session, MAX(hlc) AS max_split_hlc FROM (
				SELECT harness, session, hlc FROM segments WHERE at <> ''
				UNION ALL
				SELECT harness, session, hlc FROM segment_detaches WHERE at <> ''
			) GROUP BY harness, session
		) b
		JOIN (
			SELECT harness, session, MAX(reported_hlc) AS max_usage_hlc
			FROM usage GROUP BY harness, session
		) u ON u.harness = b.harness AND u.session = b.session
		WHERE b.max_split_hlc > u.max_usage_hlc`,
		nil, func(r *sql.Rows) (ThreadKey, error) {
			var k ThreadKey
			err := r.Scan(&k.Harness, &k.Session)
			return k, err
		})
	if err != nil {
		return nil, err
	}
	out := make(map[ThreadKey]bool, len(rows))
	for _, k := range rows {
		out[k] = true
	}
	return out, nil
}

// ThreadPathsByHarness returns a map of [harness, transcript_path] -> session
// for threads that have a recorded path, used to look up session ids for
// legacy scan-state.json entries.
func (ix *Index) ThreadPathsByHarness(ctx context.Context) (map[[2]string]string, error) {
	type row struct {
		harness, path, session string
	}
	rows, err := query(ctx, ix.db, "thread paths",
		`SELECT harness, path, session FROM threads WHERE path <> ''`,
		nil, func(r *sql.Rows) (row, error) {
			var v row
			err := r.Scan(&v.harness, &v.path, &v.session)
			return v, err
		})
	if err != nil {
		return nil, err
	}
	out := make(map[[2]string]string, len(rows))
	for _, v := range rows {
		out[[2]string{v.harness, v.path}] = v.session
	}
	return out, nil
}

// SegmentTasks returns, for every thread that has at least one effective
// segment on a task, the distinct task ids it has segments on, ordered by
// latest segment HLC first.
func (ix *Index) SegmentTasks(ctx context.Context) (map[ThreadKey][]string, error) {
	type row struct {
		k    ThreadKey
		task string
	}
	rows, err := query(ctx, ix.db, "segment tasks",
		`SELECT harness, session, task FROM effective_segments
		WHERE task <> ''
		GROUP BY harness, session, task
		ORDER BY harness, session, MAX(hlc) DESC`,
		nil, func(r *sql.Rows) (row, error) {
			var v row
			err := r.Scan(&v.k.Harness, &v.k.Session, &v.task)
			return v, err
		})
	if err != nil {
		return nil, err
	}
	out := make(map[ThreadKey][]string, len(rows))
	for _, v := range rows {
		out[v.k] = append(out[v.k], v.task)
	}
	return out, nil
}

// UsageTotals is the latest cumulative usage.reported of one
// (harness, session, segment, model), as folded.
type UsageTotals struct {
	Segment      string // "" for unattached usage
	Model        string
	Input        int64
	Output       int64
	CacheRead    int64
	CacheWrite   int64
	CacheWrite1h int64
	RuntimeMs    int64
	CostUSD      *float64 // nil when the harness reported none
}

// ThreadUsage returns the thread's folded usage rows, one per segment and
// model, as reported: unattached usage keeps segment "" whatever adopts it.
func (ix *Index) ThreadUsage(ctx context.Context, harness, session string) ([]UsageTotals, error) {
	return query(ctx, ix.db, "thread usage",
		`SELECT segment_id, model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
			cache_write_1h_tokens, runtime_ms, cost_usd
		FROM usage WHERE harness = ? AND session = ? ORDER BY segment_id, model`,
		[]any{harness, session}, func(r *sql.Rows) (UsageTotals, error) {
			var u UsageTotals
			var cost sql.NullFloat64
			err := r.Scan(&u.Segment, &u.Model, &u.Input, &u.Output, &u.CacheRead, &u.CacheWrite,
				&u.CacheWrite1h, &u.RuntimeMs, &cost)
			if cost.Valid {
				u.CostUSD = &cost.Float64
			}
			return u, err
		})
}

// UsageFilter selects attributed usage. Empty fields match all usage.
type UsageFilter struct {
	// Task keeps the usage counting toward this task.
	Task string
	// SinceHLC keeps the usage whose latest report is at or after this HLC
	// (or HLC prefix, such as a zero-padded wall time in milliseconds).
	SinceHLC string
	// Harness and Session, when Session is set, keep one thread's usage.
	Harness string
	Session string
}

// UsageRow is usage summed per task, thread and model, split by whether
// the harness reported its cost, so each row can be priced on its own.
type UsageRow struct {
	// Task is the task the usage counts toward; empty while nothing
	// claims it.
	Task         string
	Harness      string
	Session      string
	Model        string
	Input        int64
	Output       int64
	CacheRead    int64
	CacheWrite   int64
	CacheWrite1h int64
	RuntimeMs    int64
	// CostUSD sums the costs the harness reported; nil when the row's
	// usage has none.
	CostUSD *float64
	// AdHoc is true for unclaimed usage (Task == "") that has been
	// acknowledged as ad-hoc: the thread is dismissed or detached, or the
	// usage's segment was explicitly reassigned to untasked.
	AdHoc bool
}

// UsageRows returns the usage f selects through attributed_usage, so
// unattached usage counts toward the task that retroactively adopted it,
// one row per task, thread, model, whether a cost was reported, and whether
// unclaimed usage is acknowledged ad-hoc, ordered by task, harness, session
// and model.
func (ix *Index) UsageRows(ctx context.Context, f UsageFilter) ([]UsageRow, error) {
	return query(ctx, ix.db, "usage rows",
		`SELECT coalesce(u.task, ''), u.harness, u.session, u.model, sum(u.input_tokens), sum(u.output_tokens),
			sum(u.cache_read_tokens), sum(u.cache_write_tokens), sum(u.cache_write_1h_tokens),
			sum(u.runtime_ms), sum(u.cost_usd),
			CASE WHEN u.task IS NULL AND (
				u.reassigned_untasked = 1
				OR coalesce(th.dismissed, 0) = 1
				OR EXISTS (SELECT 1 FROM segment_detaches d WHERE d.id = u.segment_id)
				OR (u.segment_id = '' AND EXISTS (SELECT 1 FROM segment_detaches d WHERE d.harness = u.harness AND d.session = u.session))
			) THEN 1 ELSE 0 END AS ad_hoc
		FROM attributed_usage u
		LEFT JOIN threads th ON th.harness = u.harness AND th.session = u.session
		WHERE (?1 = '' OR u.task = ?1) AND (?2 = '' OR u.hlc >= ?2)
			AND (?4 = '' OR (u.harness = ?3 AND u.session = ?4))
		GROUP BY coalesce(u.task, ''), u.harness, u.session, u.model, u.cost_usd IS NULL, ad_hoc
		ORDER BY 1, u.harness, u.session, u.model, u.cost_usd IS NULL, ad_hoc`,
		[]any{f.Task, f.SinceHLC, f.Harness, f.Session}, func(r *sql.Rows) (UsageRow, error) {
			var u UsageRow
			var cost sql.NullFloat64
			err := r.Scan(&u.Task, &u.Harness, &u.Session, &u.Model, &u.Input, &u.Output, &u.CacheRead,
				&u.CacheWrite, &u.CacheWrite1h, &u.RuntimeMs, &cost, &u.AdHoc)
			if cost.Valid {
				u.CostUSD = &cost.Float64
			}
			return u, err
		})
}

// ThreadLastUsage returns the latest usage report UTC timestamp (from the
// 13-digit millisecond wall-clock prefix of HLC) for every thread that has
// recorded usage.
func (ix *Index) ThreadLastUsage(ctx context.Context) (map[ThreadKey]time.Time, error) {
	type row struct {
		k   ThreadKey
		hlc string
	}
	rows, err := query(ctx, ix.db, "thread last usage",
		`SELECT harness, session, max(hlc) FROM attributed_usage GROUP BY harness, session`,
		nil, func(r *sql.Rows) (row, error) {
			var v row
			err := r.Scan(&v.k.Harness, &v.k.Session, &v.hlc)
			return v, err
		})
	if err != nil {
		return nil, err
	}
	out := make(map[ThreadKey]time.Time, len(rows))
	for _, v := range rows {
		if len(v.hlc) < 13 {
			continue
		}
		var ms int64
		for i := 0; i < 13; i++ {
			c := v.hlc[i]
			if c < '0' || c > '9' {
				ms = -1
				break
			}
			ms = ms*10 + int64(c-'0')
		}
		if ms >= 0 {
			out[v.k] = time.UnixMilli(ms).UTC()
		}
	}
	return out, nil
}

// PRLinkKey is the natural key of a pull request link.
type PRLinkKey struct {
	Task     string
	Provider string
	Repo     string
	Number   int
}

// PRLinkHistory returns every (task, provider, repo, number) that has ever
// been linked, unlinked or not: true while at least one of its links is
// active, false once every one was unlinked. Writers that discover pull
// requests check it so they never link again what a person unlinked.
func (ix *Index) PRLinkHistory(ctx context.Context) (map[PRLinkKey]bool, error) {
	type seen struct {
		key    PRLinkKey
		active bool
	}
	rows, err := query(ctx, ix.db, "pr link history",
		`SELECT l.task, l.provider, l.repo, l.number, max(NOT EXISTS (SELECT 1 FROM pr_unlinks u WHERE u.link = l.id))
		FROM pr_links l GROUP BY l.task, l.provider, l.repo, l.number`,
		nil, func(r *sql.Rows) (seen, error) {
			var v seen
			err := r.Scan(&v.key.Task, &v.key.Provider, &v.key.Repo, &v.key.Number, &v.active)
			return v, err
		})
	if err != nil {
		return nil, err
	}
	out := make(map[PRLinkKey]bool, len(rows))
	for _, v := range rows {
		out[v.key] = v.active
	}
	return out, nil
}

// PullRequest is a pull request's folded state from pr.refreshed.
type PullRequest struct {
	State string // open, merged or closed; empty until refreshed
	Draft bool
	Title string
	Head  string
}

// PullRequest returns the folded state of a pull request; ok is false when
// no pr.refreshed for it has been folded.
func (ix *Index) PullRequest(ctx context.Context, provider, repo string, number int) (p PullRequest, ok bool, err error) {
	rows, err := query(ctx, ix.db, "pull request",
		`SELECT state, draft, title, head FROM pull_requests WHERE provider = ? AND repo = ? AND number = ?`,
		[]any{provider, repo, number}, func(r *sql.Rows) (PullRequest, error) {
			var p PullRequest
			err := r.Scan(&p.State, &p.Draft, &p.Title, &p.Head)
			return p, err
		})
	if err != nil || len(rows) == 0 {
		return PullRequest{}, false, err
	}
	return rows[0], true, nil
}
