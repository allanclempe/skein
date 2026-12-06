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
// triage (ADR 0023) and local search (ADR 0033): the files it edited, as a
// JSON array of paths as the transcript names them, how many prompts the
// user typed (NULL when unknown), its redacted single-line harness title,
// its redacted typed prompts as a JSON array, and the transcript path and
// modification time when it was read (RFC 3339), so it is read again only
// once it changes.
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
	title              TEXT NOT NULL DEFAULT '',
	prompts_json       TEXT NOT NULL DEFAULT '[]',
	source_path        TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (harness, session)
);
`

// promptsFTSSchema is the local-only FTS5 index over thread_local's title
// and redacted prompts. It is derived from thread_local, so resetSchema
// drops, recreates and repopulates it cleanly on every rebuild without
// touching FTS5 shadow tables in localTables.
const promptsFTSSchema = `
CREATE VIRTUAL TABLE IF NOT EXISTS prompts_fts USING fts5(
	harness UNINDEXED, session UNINDEXED, title, prompts,
	tokenize = 'unicode61 remove_diacritics 2'
);
`

// localSchemaReady reports whether thread_local (with all current columns)
// and prompts_fts already exist, using read-only queries so Index.Open on an
// up-to-date database never takes a BEGIN IMMEDIATE write lock.
func localSchemaReady(ctx context.Context, q queryer) (bool, error) {
	var tables int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name IN ('thread_local', 'prompts_fts')`).Scan(&tables); err != nil {
		return false, err
	}
	if tables < 2 {
		return false, nil
	}
	have, err := tableColumns(ctx, q, "thread_local")
	if err != nil {
		return false, err
	}
	return have["title"] && have["prompts_json"] && have["source_path"], nil
}

func tableColumns(ctx context.Context, q queryer, table string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for rows.Next() {
		var (
			cid       int
			name, typ string
			notnull   int
			dflt      sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return nil, err
		}
		have[name] = true
	}
	return have, rows.Close()
}

// initLocal creates thread_local, adds any columns missing from an older
// index, and ensures prompts_fts exists.
func initLocal(ctx context.Context, q queryer) error {
	if _, err := q.ExecContext(ctx, localSchema); err != nil {
		return err
	}
	if err := ensureLocalColumns(ctx, q); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, promptsFTSSchema)
	return err
}

// ensureLocalColumns migrates an existing thread_local table created by an
// earlier skein version.
func ensureLocalColumns(ctx context.Context, q queryer) error {
	have, err := tableColumns(ctx, q, "thread_local")
	if err != nil {
		return err
	}
	for _, col := range []struct {
		name, ddl string
	}{
		{"title", `ALTER TABLE thread_local ADD COLUMN title TEXT NOT NULL DEFAULT ''`},
		{"prompts_json", `ALTER TABLE thread_local ADD COLUMN prompts_json TEXT NOT NULL DEFAULT '[]'`},
		{"source_path", `ALTER TABLE thread_local ADD COLUMN source_path TEXT NOT NULL DEFAULT ''`},
	} {
		if !have[col.name] {
			if _, err := q.ExecContext(ctx, col.ddl); err != nil {
				return err
			}
		}
	}
	return nil
}

// rebuildPromptsFTS repopulates prompts_fts from thread_local inside tx,
// keying every FTS5 row by thread_local.rowid so updates delete by rowid
// in O(log N) rather than scanning UNINDEXED columns.
func rebuildPromptsFTS(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM prompts_fts`); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid, harness, session, title, prompts_json FROM thread_local WHERE title <> '' OR prompts_json <> '[]'`)
	if err != nil {
		return err
	}
	type doc struct {
		rowid                            int64
		harness, session, title, prompts string
	}
	var docs []doc
	for rows.Next() {
		var rowid int64
		var harness, session, title, raw string
		if err := rows.Scan(&rowid, &harness, &session, &title, &raw); err != nil {
			rows.Close()
			return err
		}
		var prompts []string
		_ = json.Unmarshal([]byte(raw), &prompts)
		joined := joinLines(prompts)
		if title == "" && joined == "" {
			continue
		}
		docs = append(docs, doc{rowid, harness, session, title, joined})
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, d := range docs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO prompts_fts (rowid, harness, session, title, prompts) VALUES (?1, ?2, ?3, ?4, ?5)`,
			d.rowid, d.harness, d.session, d.title, d.prompts); err != nil {
			return err
		}
	}
	return nil
}

func joinLines(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	var n int
	for _, s := range ss {
		n += len(s) + 1
	}
	buf := make([]byte, 0, n)
	for i, s := range ss {
		if i > 0 {
			buf = append(buf, '\n')
		}
		buf = append(buf, s...)
	}
	return string(buf)
}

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
	// AttachPromptedAt is when the user was asked to attach the thread
	// (SKE-27); zero until then. PutThreadLocal never changes it.
	AttachPromptedAt time.Time
	// Title is the redacted single-line harness title, when the harness
	// gave the session one.
	Title string
	// Prompts are the redacted typed user prompts of the session, oldest
	// first, kept locally for search and never synced (ADR 0033).
	Prompts []string
	// SourcePath is the transcript file path on this device when read,
	// used to prune prompts once a transcript is deleted.
	SourcePath string
}

// ThreadKey names a thread.
type ThreadKey struct{ Harness, Session string }

// ThreadLocals returns every thread_local row by thread.
func (ix *Index) ThreadLocals(ctx context.Context) (map[ThreadKey]ThreadLocal, error) {
	rows, err := query(ctx, ix.db, "thread local",
		threadLocalSelect, nil, scanThreadLocal)
	if err != nil {
		return nil, err
	}
	out := make(map[ThreadKey]ThreadLocal, len(rows))
	for _, l := range rows {
		out[ThreadKey{l.Harness, l.Session}] = l
	}
	return out, nil
}

const threadLocalSelect = `SELECT harness, session, touched_files_json, turn_count, source_mtime,
	coalesce(attach_prompted_at, ''), title, prompts_json, source_path FROM thread_local `

func scanThreadLocal(r *sql.Rows) (ThreadLocal, error) {
	var (
		l               ThreadLocal
		files, prompts  string
		turns           sql.NullInt64
		mtime, prompted string
	)
	if err := r.Scan(&l.Harness, &l.Session, &files, &turns, &mtime, &prompted, &l.Title, &prompts, &l.SourcePath); err != nil {
		return l, err
	}
	// A row that does not decode is treated as holding no files or prompts;
	// the next read of the transcript rewrites it.
	_ = json.Unmarshal([]byte(files), &l.Files)
	_ = json.Unmarshal([]byte(prompts), &l.Prompts)
	if turns.Valid {
		n := int(turns.Int64)
		l.Turns = &n
	}
	l.SourceMtime, _ = time.Parse(time.RFC3339Nano, mtime)
	l.AttachPromptedAt, _ = time.Parse(time.RFC3339Nano, prompted)
	return l, nil
}

// ThreadLocalOf returns the thread_local row of (harness, session); ok is
// false when there is none.
func (ix *Index) ThreadLocalOf(ctx context.Context, harness, session string) (l ThreadLocal, ok bool, err error) {
	rows, err := query(ctx, ix.db, "thread local", threadLocalSelect+`WHERE harness = ? AND session = ?`,
		[]any{harness, session}, scanThreadLocal)
	if err != nil || len(rows) == 0 {
		return ThreadLocal{}, false, err
	}
	return rows[0], true, nil
}

// MarkAttachPrompted records that the user was asked at at to attach the
// thread (harness, session), unless they already were: it reports whether
// it set attach_prompted_at, so of concurrent callers exactly one asks.
// A thread without a thread_local row gets one with nothing read yet.
func (ix *Index) MarkAttachPrompted(ctx context.Context, harness, session string, at time.Time) (bool, error) {
	res, err := ix.db.ExecContext(ctx, `INSERT INTO thread_local (harness, session, attach_prompted_at)
		VALUES (?1, ?2, ?3)
		ON CONFLICT (harness, session) DO UPDATE SET attach_prompted_at = excluded.attach_prompted_at
		WHERE thread_local.attach_prompted_at IS NULL`,
		harness, session, at.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, wrap("mark attach prompted", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, wrap("mark attach prompted", err)
	}
	return n > 0, nil
}

// PutThreadLocal records what was read from a thread's transcript,
// keeping its attach_prompted_at, and refreshes prompts_fts for the thread.
func (ix *Index) PutThreadLocal(ctx context.Context, l ThreadLocal) error {
	return ix.PutThreadLocals(ctx, []ThreadLocal{l})
}

// PutThreadLocals writes every entry of list into thread_local and
// prompts_fts in a single transaction, deleting and inserting FTS5 entries
// by thread_local.rowid in O(log N).
func (ix *Index) PutThreadLocals(ctx context.Context, list []ThreadLocal) error {
	if len(list) == 0 {
		return nil
	}
	type prepared struct {
		l          ThreadLocal
		rawFiles   string
		rawPrompts string
		turns      any
		mtime      string
		joined     string
	}
	rows := make([]prepared, 0, len(list))
	for _, l := range list {
		files := l.Files
		if files == nil {
			files = []string{}
		}
		rawFiles, err := json.Marshal(files)
		if err != nil {
			return wrap("put thread local", err)
		}
		prompts := l.Prompts
		if prompts == nil {
			prompts = []string{}
		}
		rawPrompts, err := json.Marshal(prompts)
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
		rows = append(rows, prepared{
			l: l, rawFiles: string(rawFiles), rawPrompts: string(rawPrompts),
			turns: turns, mtime: mtime, joined: joinLines(prompts),
		})
	}
	err := ix.inTx(ctx, func(tx *sql.Tx) error {
		for _, r := range rows {
			var rowid int64
			if err := tx.QueryRowContext(ctx, `INSERT INTO thread_local
					(harness, session, touched_files_json, turn_count, source_mtime, title, prompts_json, source_path)
				VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)
				ON CONFLICT (harness, session) DO UPDATE SET touched_files_json = excluded.touched_files_json,
					turn_count = excluded.turn_count, source_mtime = excluded.source_mtime,
					title = excluded.title, prompts_json = excluded.prompts_json,
					source_path = CASE WHEN excluded.source_path <> '' THEN excluded.source_path ELSE thread_local.source_path END
				RETURNING rowid`,
				r.l.Harness, r.l.Session, r.rawFiles, r.turns, r.mtime, r.l.Title, r.rawPrompts, r.l.SourcePath).Scan(&rowid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM prompts_fts WHERE rowid = ?1`, rowid); err != nil {
				return err
			}
			if r.l.Title != "" || r.joined != "" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO prompts_fts (rowid, harness, session, title, prompts) VALUES (?1, ?2, ?3, ?4, ?5)`,
					rowid, r.l.Harness, r.l.Session, r.l.Title, r.joined); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return wrap("put thread local", err)
}

// ClearThreadPrompts clears the indexed prompts of keys from thread_local
// and refreshes prompts_fts by rowid (keeping any harness title). Used to
// prune prompts whose source transcript was deleted from disk.
func (ix *Index) ClearThreadPrompts(ctx context.Context, keys []ThreadKey) error {
	if len(keys) == 0 {
		return nil
	}
	err := ix.inTx(ctx, func(tx *sql.Tx) error {
		for _, k := range keys {
			var rowid int64
			var title string
			err := tx.QueryRowContext(ctx, `UPDATE thread_local SET prompts_json = '[]'
				WHERE harness = ?1 AND session = ?2 RETURNING rowid, title`,
				k.Harness, k.Session).Scan(&rowid, &title)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM prompts_fts WHERE rowid = ?1`, rowid); err != nil {
				return err
			}
			if title != "" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO prompts_fts (rowid, harness, session, title, prompts) VALUES (?1, ?2, ?3, ?4, '')`,
					rowid, k.Harness, k.Session, title); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return wrap("clear thread prompts", err)
}

// ClearAllPrompts removes every stored prompt from thread_local and
// rebuilds prompts_fts with titles only (when [index] index_prompts = false).
func (ix *Index) ClearAllPrompts(ctx context.Context) error {
	err := ix.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE thread_local SET prompts_json = '[]' WHERE prompts_json <> '[]'`); err != nil {
			return err
		}
		return rebuildPromptsFTS(ctx, tx)
	})
	return wrap("clear all prompts", err)
}

// PromptHit is one thread matched through local prompts_fts.
type PromptHit struct {
	Harness string
	Session string
	// Score is the BM25 score; lower is a better match.
	Score float64
}

// SearchPrompts returns the threads whose local title or redacted prompts
// match text, best first, at most limit of them (DefaultSearchLimit when
// limit <= 0). When includePrompts is false, only the title column is
// searched.
func (ix *Index) SearchPrompts(ctx context.Context, text string, limit int, includePrompts bool) ([]PromptHit, error) {
	match := matchExpr(text)
	if match == "" {
		return nil, nil
	}
	if !includePrompts {
		match = "title : (" + match + ")"
	}
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	return query(ctx, ix.db, "search prompts",
		`SELECT harness, session, bm25(prompts_fts, 0.0, 0.0, 5.0, 1.0) AS score
		FROM prompts_fts WHERE prompts_fts MATCH ?1
		ORDER BY score, harness, session
		LIMIT ?2`,
		[]any{match, limit}, func(r *sql.Rows) (PromptHit, error) {
			var h PromptHit
			err := r.Scan(&h.Harness, &h.Session, &h.Score)
			return h, err
		})
}

// UnattachedThreads returns the threads triage offers: seen, not
// dismissed, not detached, and with no segment at all, so no task claims
// their usage; ordered by harness and session.
func (ix *Index) UnattachedThreads(ctx context.Context) ([]Thread, error) {
	return query(ctx, ix.db, "unattached threads", threadSelect+`WHERE t.seen_hlc <> '' AND t.dismissed = 0
		AND NOT EXISTS (SELECT 1 FROM segments g WHERE g.harness = t.harness AND g.session = t.session)
		AND NOT EXISTS (SELECT 1 FROM segment_detaches d WHERE d.harness = t.harness AND d.session = t.session)
		ORDER BY t.harness, t.session`, nil, scanThread)
}

// UnattachedThread returns the thread (harness, session) when triage
// offers it, as UnattachedThreads selects them; ok is false otherwise.
func (ix *Index) UnattachedThread(ctx context.Context, harness, session string) (t Thread, ok bool, err error) {
	threads, err := query(ctx, ix.db, "unattached thread", threadSelect+`WHERE t.harness = ?1 AND t.session = ?2
		AND t.seen_hlc <> '' AND t.dismissed = 0
		AND NOT EXISTS (SELECT 1 FROM segments g WHERE g.harness = t.harness AND g.session = t.session)
		AND NOT EXISTS (SELECT 1 FROM segment_detaches d WHERE d.harness = t.harness AND d.session = t.session)`,
		[]any{harness, session}, scanThread)
	if err != nil || len(threads) == 0 {
		return Thread{}, false, err
	}
	return threads[0], true, nil
}

// TaskThread is a thread with a segment on a task.
type TaskThread struct {
	Task string
	Thread
}

// OpenTaskThreads returns, for every open task, the seen threads with any
// effective segment on it, ordered by task, harness and session.
func (ix *Index) OpenTaskThreads(ctx context.Context) ([]TaskThread, error) {
	return query(ctx, ix.db, "open task threads",
		`SELECT k.task, t.harness, t.session, t.cwd, t.started_at, t.branch, t.path, t.repo,
			t.worktree, t.device, t.dismissed, `+threadDetachedExpr+`, coalesce(s.id, ''), coalesce(s.task, '')
		FROM (SELECT DISTINCT task, harness, session FROM effective_segments WHERE task <> '') k
		JOIN tasks o ON o.id = k.task AND o.closed = 0
		JOIN threads t ON t.harness = k.harness AND t.session = k.session AND t.seen_hlc <> ''
		LEFT JOIN thread_segments s ON s.harness = k.harness AND s.session = k.session
		ORDER BY k.task, t.harness, t.session`,
		nil, func(r *sql.Rows) (TaskThread, error) {
			var task string
			var started string
			var t Thread
			err := r.Scan(&task, &t.Harness, &t.Session, &t.Cwd, &started, &t.Branch, &t.Path, &t.Repo,
				&t.Worktree, &t.Device, &t.Dismissed, &t.Detached, &t.Segment, &t.Task)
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
