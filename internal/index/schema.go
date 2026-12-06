// Package index is skein's derived SQLite index: the fold of the event log
// into tables that queries read. It is never synced and can always be rebuilt
// from the log (docs/spec/events.md, ADR 0004, ADR 0005), except for its
// local tables, which hold what this device read itself and are kept
// across rebuilds (ADR 0023).
package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// FileName is the index's file in the data directory.
const FileName = "index.db"

// SchemaVersion is the version of the schema below. Bump it whenever the
// schema or the fold changes: an index of another version is rebuilt from
// the log on the next Sync rather than migrated.
const SchemaVersion = 7

// Path returns the index's path in the data directory home.
func Path(home string) string {
	return filepath.Join(home, FileName)
}

// pragmas are set on every connection. busy_timeout comes first so that the
// switch to WAL waits for other processes instead of failing.
var pragmas = []string{
	"busy_timeout(5000)",
	"journal_mode(WAL)",
	"synchronous(NORMAL)",
	"foreign_keys(OFF)",
}

// dsn is the modernc.org/sqlite data source name for path. Transactions are
// BEGIN IMMEDIATE, so two processes folding at once queue on busy_timeout
// instead of failing to upgrade a read lock.
func dsn(path string) string {
	s := path + "?_txlock=immediate"
	for _, p := range pragmas {
		s += "&_pragma=" + p
	}
	return s
}

// schema creates every table, index and view. Every CRDT field carries the
// HLC of the event that set it; link tables and their tombstones only ever
// grow; HLC strings sort in clock order, so they are compared as text.
const schema = `
CREATE TABLE meta (
	id             INTEGER PRIMARY KEY CHECK (id = 1),
	schema_version INTEGER NOT NULL,
	max_hlc        TEXT NOT NULL DEFAULT ''
);

CREATE TABLE ref_cursors (
	ref TEXT PRIMARY KEY,
	tip TEXT NOT NULL
);

CREATE TABLE tasks (
	id          TEXT PRIMARY KEY,
	title       TEXT NOT NULL DEFAULT '',
	title_hlc   TEXT NOT NULL DEFAULT '',
	closed      INTEGER NOT NULL DEFAULT 0,
	closed_hlc  TEXT NOT NULL DEFAULT '',
	created_hlc TEXT NOT NULL DEFAULT ''
);

CREATE TABLE tickets (
	provider   TEXT NOT NULL,
	key        TEXT NOT NULL,
	title      TEXT NOT NULL DEFAULT '',
	title_hlc  TEXT NOT NULL DEFAULT '',
	status     TEXT NOT NULL DEFAULT '',
	status_hlc TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (provider, key)
);

CREATE TABLE pull_requests (
	provider  TEXT NOT NULL,
	repo      TEXT NOT NULL,
	number    INTEGER NOT NULL,
	state     TEXT NOT NULL DEFAULT '',
	draft     INTEGER NOT NULL DEFAULT 0,
	state_hlc TEXT NOT NULL DEFAULT '',
	title     TEXT NOT NULL DEFAULT '',
	title_hlc TEXT NOT NULL DEFAULT '',
	head      TEXT NOT NULL DEFAULT '',
	head_hlc  TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (provider, repo, number)
);
CREATE INDEX pull_requests_repo_head ON pull_requests (repo, head);

CREATE TABLE ticket_links (
	id       TEXT PRIMARY KEY,
	task     TEXT NOT NULL,
	provider TEXT NOT NULL,
	key      TEXT NOT NULL,
	url      TEXT NOT NULL DEFAULT '',
	hlc      TEXT NOT NULL
);
CREATE INDEX ticket_links_task ON ticket_links (task);
CREATE INDEX ticket_links_ticket ON ticket_links (provider, key);

CREATE TABLE ticket_unlinks (
	id   TEXT PRIMARY KEY,
	link TEXT NOT NULL,
	task TEXT NOT NULL,
	hlc  TEXT NOT NULL
);
CREATE INDEX ticket_unlinks_link ON ticket_unlinks (link);

CREATE TABLE pr_links (
	id       TEXT PRIMARY KEY,
	task     TEXT NOT NULL,
	provider TEXT NOT NULL,
	repo     TEXT NOT NULL,
	number   INTEGER NOT NULL,
	url      TEXT NOT NULL DEFAULT '',
	hlc      TEXT NOT NULL
);
CREATE INDEX pr_links_task ON pr_links (task);
CREATE INDEX pr_links_pr ON pr_links (provider, repo, number);

CREATE TABLE pr_unlinks (
	id   TEXT PRIMARY KEY,
	link TEXT NOT NULL,
	task TEXT NOT NULL,
	hlc  TEXT NOT NULL
);
CREATE INDEX pr_unlinks_link ON pr_unlinks (link);

CREATE TABLE commit_links (
	id   TEXT PRIMARY KEY,
	task TEXT NOT NULL,
	repo TEXT NOT NULL,
	sha  TEXT NOT NULL,
	hlc  TEXT NOT NULL
);
CREATE INDEX commit_links_task ON commit_links (task);
CREATE INDEX commit_links_commit ON commit_links (repo, sha);

CREATE TABLE commit_unlinks (
	id   TEXT PRIMARY KEY,
	link TEXT NOT NULL,
	task TEXT NOT NULL,
	hlc  TEXT NOT NULL
);
CREATE INDEX commit_unlinks_link ON commit_unlinks (link);

CREATE TABLE threads (
	harness       TEXT NOT NULL,
	session       TEXT NOT NULL,
	cwd           TEXT NOT NULL DEFAULT '',
	started_at    TEXT NOT NULL DEFAULT '',
	branch        TEXT NOT NULL DEFAULT '',
	path          TEXT NOT NULL DEFAULT '',
	repo          TEXT NOT NULL DEFAULT '',
	worktree      TEXT NOT NULL DEFAULT '',
	device        TEXT NOT NULL DEFAULT '',
	seen_hlc      TEXT NOT NULL DEFAULT '',
	dismissed     INTEGER NOT NULL DEFAULT 0,
	dismissed_hlc TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (harness, session)
);
CREATE INDEX threads_branch ON threads (branch);
CREATE INDEX threads_cwd ON threads (cwd);

CREATE TABLE segments (
	id           TEXT PRIMARY KEY,
	task         TEXT NOT NULL,
	harness      TEXT NOT NULL,
	session      TEXT NOT NULL,
	retroactive  INTEGER NOT NULL DEFAULT 0,
	via          TEXT NOT NULL DEFAULT '',
	at           TEXT NOT NULL DEFAULT '',
	effective_ms INTEGER NOT NULL DEFAULT 0,
	hlc          TEXT NOT NULL
);
CREATE INDEX segments_thread ON segments (harness, session, effective_ms, hlc);
CREATE INDEX segments_task ON segments (task);

CREATE TABLE segment_detaches (
	id           TEXT PRIMARY KEY,
	harness      TEXT NOT NULL,
	session      TEXT NOT NULL,
	at           TEXT NOT NULL DEFAULT '',
	effective_ms INTEGER NOT NULL DEFAULT 0,
	hlc          TEXT NOT NULL
);
CREATE INDEX segment_detaches_thread ON segment_detaches (harness, session, effective_ms, hlc);

CREATE TABLE segment_reassignments (
	segment_id TEXT PRIMARY KEY,
	task       TEXT NOT NULL DEFAULT '',
	hlc        TEXT NOT NULL
);
CREATE INDEX segment_reassignments_task ON segment_reassignments (task);

CREATE INDEX threads_repo_branch ON threads (repo, branch);
CREATE INDEX threads_worktree ON threads (device, worktree);

-- Every (repo, branch) a thread has been seen on, with the thread.seen HLC.
-- Append-only so branch auto-demotion stays permanent after branch moves
-- while scoping each segment to the branch active when it started.
CREATE TABLE thread_branches (
	harness TEXT NOT NULL,
	session TEXT NOT NULL,
	repo    TEXT NOT NULL,
	branch  TEXT NOT NULL,
	hlc     TEXT NOT NULL,
	PRIMARY KEY (harness, session, hlc)
);
CREATE INDEX thread_branches_repo_branch ON thread_branches (repo, branch);

CREATE TABLE usage (
	harness               TEXT NOT NULL,
	session               TEXT NOT NULL,
	segment_id            TEXT NOT NULL,
	model                 TEXT NOT NULL,
	input_tokens          INTEGER NOT NULL,
	output_tokens         INTEGER NOT NULL,
	cache_read_tokens     INTEGER NOT NULL,
	cache_write_tokens    INTEGER NOT NULL,
	cache_write_1h_tokens INTEGER NOT NULL,
	runtime_ms            INTEGER NOT NULL,
	cost_usd              REAL,
	hlc                   TEXT NOT NULL,
	reported_hlc          TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (harness, session, segment_id, model)
);

CREATE TABLE summaries (
	harness TEXT NOT NULL,
	session TEXT NOT NULL,
	text    TEXT NOT NULL,
	source  TEXT NOT NULL DEFAULT '',
	hlc     TEXT NOT NULL,
	PRIMARY KEY (harness, session)
);

-- Full-text search (ADR 0006). One document per task: its title, the keys
-- and titles of its active tickets, and the summaries of the threads with a
-- segment on it. Unattached threads (no segment at all) are searched through
-- their summary alone. Both are derived from the tables above and refreshed
-- for the tasks and threads each fold touches.
CREATE VIRTUAL TABLE tasks_fts USING fts5(
	task_id UNINDEXED, title, ticket_titles, summaries,
	tokenize = 'unicode61 remove_diacritics 2'
);

CREATE VIRTUAL TABLE threads_fts USING fts5(
	harness UNINDEXED, session UNINDEXED, summary,
	tokenize = 'unicode61 remove_diacritics 2'
);

-- Links whose *.linked event has no *.unlinked event pointing at it.
CREATE VIEW active_ticket_links AS
SELECT l.* FROM ticket_links l
WHERE NOT EXISTS (SELECT 1 FROM ticket_unlinks u WHERE u.link = l.id);

CREATE VIEW active_pr_links AS
SELECT l.* FROM pr_links l
WHERE NOT EXISTS (SELECT 1 FROM pr_unlinks u WHERE u.link = l.id);

CREATE VIEW active_commit_links AS
SELECT l.* FROM commit_links l
WHERE NOT EXISTS (SELECT 1 FROM commit_unlinks u WHERE u.link = l.id);

-- Effective task of each segment after LWW segment.reassigned events.
-- task is '' when a segment was reassigned to untasked / ad-hoc.
CREATE VIEW effective_segments AS
SELECT s.id, COALESCE(r.task, s.task) AS task, s.task AS original_task,
	s.harness, s.session, s.retroactive, s.via, s.at, s.effective_ms, s.hlc,
	(r.segment_id IS NOT NULL) AS reassigned
FROM segments s
LEFT JOIN segment_reassignments r ON r.segment_id = s.id;

-- A thread's active segment: its latest segment.started by (effective_ms, hlc),
-- provided no later segment.detached ended it and its effective task is non-empty.
CREATE VIEW thread_segments AS
SELECT s.id, s.task, s.harness, s.session, s.retroactive, s.via, s.at, s.effective_ms, s.hlc, s.reassigned
FROM effective_segments s
WHERE s.task <> ''
	AND s.id = (
		SELECT x.id FROM segments x
		WHERE x.harness = s.harness AND x.session = s.session
		ORDER BY x.effective_ms DESC, x.hlc DESC LIMIT 1
	)
	AND NOT EXISTS (
		SELECT 1 FROM segment_detaches d
		WHERE d.harness = s.harness AND d.session = s.session
			AND (d.effective_ms > s.effective_ms OR (d.effective_ms = s.effective_ms AND d.hlc > s.hlc))
	);

-- Usage with the segment and effective task it counts toward. Unattached
-- usage (segment_id = '') is adopted by the thread's latest retroactive
-- segment (even if reassigned to '', so it is classified as ad-hoc rather
-- than untasked or falling back to an older retroactive segment); usage
-- rows themselves are never rewritten. Post-detach usage carries the
-- segment.detached event id as segment_id so it is never adopted by an
-- earlier retroactive segment, while a later retroactive segment (after the
-- detach in (effective_ms, hlc) order, e.g. from skein thread move or
-- skein inbox attach) does adopt it.
CREATE VIEW attributed_usage AS
SELECT u.harness, u.session, u.segment_id, u.model,
	s.id AS attributed_segment, NULLIF(s.task, '') AS task,
	(s.id IS NOT NULL AND s.task = '') AS reassigned_untasked,
	u.input_tokens, u.output_tokens, u.cache_read_tokens, u.cache_write_tokens,
	u.cache_write_1h_tokens, u.runtime_ms, u.cost_usd, u.hlc
FROM usage u
LEFT JOIN effective_segments s ON s.id = CASE
	WHEN u.segment_id = '' THEN (
		SELECT r.id FROM effective_segments r
		WHERE r.harness = u.harness AND r.session = u.session AND r.retroactive = 1
		ORDER BY r.hlc DESC LIMIT 1
	)
	WHEN EXISTS (SELECT 1 FROM segment_detaches d WHERE d.id = u.segment_id) THEN (
		SELECT r.id FROM effective_segments r
		WHERE r.harness = u.harness AND r.session = u.session AND r.retroactive = 1
			AND r.hlc > (SELECT d.hlc FROM segment_detaches d WHERE d.id = u.segment_id)
			AND (
				r.effective_ms > (SELECT d.effective_ms FROM segment_detaches d WHERE d.id = u.segment_id)
				OR (
					r.effective_ms = (SELECT d.effective_ms FROM segment_detaches d WHERE d.id = u.segment_id)
					AND r.hlc > (SELECT d.hlc FROM segment_detaches d WHERE d.id = u.segment_id)
				)
			)
		ORDER BY r.effective_ms DESC, r.hlc DESC LIMIT 1
	)
	ELSE u.segment_id
END;
`

// queryer is what *sql.DB and *sql.Tx share.
type queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// schemaVersion returns the version recorded in meta, or 0 for a database
// without one (a new file, or one skein did not create).
func schemaVersion(ctx context.Context, q queryer) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'meta'`).Scan(&n)
	if err != nil || n == 0 {
		return 0, err
	}
	var v int
	err = q.QueryRowContext(ctx, `SELECT schema_version FROM meta WHERE id = 1`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return v, err
}

// resetSchema drops every table, view and index derived from the log and
// creates the current schema, empty; the local tables (localTables) are
// kept as they are. It runs inside the caller's transaction, so readers keep
// seeing the old tables until it commits.
func resetSchema(ctx context.Context, tx *sql.Tx) error {
	// Virtual tables are dropped as tables; their shadow tables go with them.
	keep, err := json.Marshal(localTables)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT CASE type WHEN 'view' THEN 'VIEW' ELSE 'TABLE' END, name
		FROM pragma_table_list
		WHERE schema = 'main' AND type IN ('view', 'table', 'virtual') AND name NOT LIKE 'sqlite_%'
			AND name NOT IN (SELECT value FROM json_each(?))
		ORDER BY type = 'view' DESC, name`, string(keep))
	if err != nil {
		return err
	}
	var drops []string
	for rows.Next() {
		var typ, name string
		if err := rows.Scan(&typ, &name); err != nil {
			rows.Close()
			return err
		}
		drops = append(drops, fmt.Sprintf("DROP %s %q", typ, name))
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, d := range drops {
		if _, err := tx.ExecContext(ctx, d); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	if err := initLocal(ctx, tx); err != nil {
		return err
	}
	if err := rebuildPromptsFTS(ctx, tx); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO meta (id, schema_version) VALUES (1, ?)`, SchemaVersion)
	return err
}

// isCorrupt reports whether err says the file is not a usable database.
func isCorrupt(err error) bool {
	var e *sqlite.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Code() & 0xff {
	case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
		return true
	}
	return false
}

// removeFiles deletes the database at path with its WAL and shared-memory
// files. The database must be closed.
func removeFiles(path string) error {
	var errs []error
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
