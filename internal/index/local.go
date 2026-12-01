package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// localTables are the tables of facts this device read itself rather than
// folded from the log. They are never synced, never written into events,
// and kept when the index is rebuilt (ADR 0023): a rebuild only replaces
// what the log can give back.
var localTables = []string{"thread_local"}

// localSchema creates the local tables when they do not exist.
//
// thread_local holds what this device read from a thread's transcript for
// triage (ADR 0023): the files it edited, as a JSON array of paths as the
// transcript names them, and how many prompts the user typed, NULL when
// unknown. source_mtime is the transcript's modification time when it was
// read (RFC 3339), so it is read again only once it changes.
// attach_prompted_at is when the user was last asked to attach the thread
// (RFC 3339), for the nudge (SKE-27); NULL until then.
const localSchema = `
CREATE TABLE IF NOT EXISTS thread_local (
	harness            TEXT NOT NULL,
	session            TEXT NOT NULL,
	touched_files_json TEXT NOT NULL DEFAULT '[]',
	turn_count         INTEGER,
	source_mtime       TEXT NOT NULL DEFAULT '',
	attach_prompted_at TEXT,
	PRIMARY KEY (harness, session)
);
`

// ThreadLocal is what this device read from a thread's transcript.
type ThreadLocal struct {
	Harness string
	Session string
	// Files are the paths of the files the thread edited, as the
	// transcript names them.
	Files []string
	// Turns is how many prompts the user typed; nil when unknown.
	Turns *int
	// SourceMtime is the transcript's modification time when it was read.
	SourceMtime time.Time
}

// ThreadKey names a thread.
type ThreadKey struct{ Harness, Session string }

// ThreadLocals returns every thread_local row by thread.
func (ix *Index) ThreadLocals(ctx context.Context) (map[ThreadKey]ThreadLocal, error) {
	rows, err := query(ctx, ix.db, "thread local",
		`SELECT harness, session, touched_files_json, turn_count, source_mtime FROM thread_local`,
		nil, func(r *sql.Rows) (ThreadLocal, error) {
			var (
				l     ThreadLocal
				files string
				turns sql.NullInt64
				mtime string
			)
			if err := r.Scan(&l.Harness, &l.Session, &files, &turns, &mtime); err != nil {
				return l, err
			}
			// A row that does not decode is treated as holding no files; the
			// next read of the transcript rewrites it.
			_ = json.Unmarshal([]byte(files), &l.Files)
			if turns.Valid {
				n := int(turns.Int64)
				l.Turns = &n
			}
			l.SourceMtime, _ = time.Parse(time.RFC3339Nano, mtime)
			return l, nil
		})
	if err != nil {
		return nil, err
	}
	out := make(map[ThreadKey]ThreadLocal, len(rows))
	for _, l := range rows {
		out[ThreadKey{l.Harness, l.Session}] = l
	}
	return out, nil
}

// PutThreadLocal records what was read from a thread's transcript,
// keeping its attach_prompted_at.
func (ix *Index) PutThreadLocal(ctx context.Context, l ThreadLocal) error {
	files := l.Files
	if files == nil {
		files = []string{}
	}
	raw, err := json.Marshal(files)
	if err != nil {
		return wrap("put thread local", err)
	}
	var turns any
	if l.Turns != nil {
		turns = *l.Turns
	}
	mtime := ""
	if !l.SourceMtime.IsZero() {
		mtime = l.SourceMtime.UTC().Format(time.RFC3339Nano)
	}
	_, err = ix.db.ExecContext(ctx, `INSERT INTO thread_local (harness, session, touched_files_json, turn_count, source_mtime)
		VALUES (?1, ?2, ?3, ?4, ?5)
		ON CONFLICT (harness, session) DO UPDATE SET touched_files_json = excluded.touched_files_json,
			turn_count = excluded.turn_count, source_mtime = excluded.source_mtime`,
		l.Harness, l.Session, string(raw), turns, mtime)
	return wrap("put thread local", err)
}

// UnattachedThreads returns the threads triage offers: seen, not
// dismissed, and with no segment at all, so no task claims their usage;
// ordered by harness and session.
func (ix *Index) UnattachedThreads(ctx context.Context) ([]Thread, error) {
	return query(ctx, ix.db, "unattached threads", threadSelect+`WHERE t.seen_hlc <> '' AND t.dismissed = 0
		AND NOT EXISTS (SELECT 1 FROM segments g WHERE g.harness = t.harness AND g.session = t.session)
		ORDER BY t.harness, t.session`, nil, scanThread)
}

// TaskThread is a thread with a segment on a task.
type TaskThread struct {
	Task string
	Thread
}

// OpenTaskThreads returns, for every open task, the seen threads with any
// segment on it, ordered by task, harness and session.
func (ix *Index) OpenTaskThreads(ctx context.Context) ([]TaskThread, error) {
	return query(ctx, ix.db, "open task threads",
		`SELECT k.task, t.harness, t.session, t.cwd, t.started_at, t.branch, t.path, t.repo,
			t.worktree, t.device, t.dismissed, coalesce(s.id, ''), coalesce(s.task, '')
		FROM (SELECT DISTINCT task, harness, session FROM segments) k
		JOIN tasks o ON o.id = k.task AND o.closed = 0
		JOIN threads t ON t.harness = k.harness AND t.session = k.session AND t.seen_hlc <> ''
		LEFT JOIN thread_segments s ON s.harness = k.harness AND s.session = k.session
		ORDER BY k.task, t.harness, t.session`,
		nil, func(r *sql.Rows) (TaskThread, error) {
			var task string
			var started string
			var t Thread
			err := r.Scan(&task, &t.Harness, &t.Session, &t.Cwd, &started, &t.Branch, &t.Path, &t.Repo,
				&t.Worktree, &t.Device, &t.Dismissed, &t.Segment, &t.Task)
			if err == nil && started != "" {
				t.StartedAt, err = time.Parse(time.RFC3339Nano, started)
			}
			return TaskThread{task, t}, err
		})
}

// TaskDoc is a task's search document (ADR 0006).
type TaskDoc struct {
	Task         string
	Title        string
	TicketTitles string // "KEY title" per active ticket, one per line
	Summaries    string // its threads' summaries, one per line
}

// OpenTaskDocs returns the search documents of the open tasks, ordered by
// task id.
func (ix *Index) OpenTaskDocs(ctx context.Context) ([]TaskDoc, error) {
	return query(ctx, ix.db, "open task docs",
		`SELECT f.task_id, f.title, f.ticket_titles, f.summaries FROM tasks_fts f
		JOIN tasks t ON t.id = f.task_id AND t.closed = 0 ORDER BY f.task_id`,
		nil, func(r *sql.Rows) (TaskDoc, error) {
			var d TaskDoc
			err := r.Scan(&d.Task, &d.Title, &d.TicketTitles, &d.Summaries)
			return d, err
		})
}

// Summaries returns every thread's latest summary text by thread.
func (ix *Index) Summaries(ctx context.Context) (map[ThreadKey]string, error) {
	type row struct {
		k    ThreadKey
		text string
	}
	rows, err := query(ctx, ix.db, "summaries", `SELECT harness, session, text FROM summaries`, nil,
		func(r *sql.Rows) (row, error) {
			var v row
			err := r.Scan(&v.k.Harness, &v.k.Session, &v.text)
			return v, err
		})
	if err != nil {
		return nil, err
	}
	out := make(map[ThreadKey]string, len(rows))
	for _, v := range rows {
		out[v.k] = v.text
	}
	return out, nil
}
