package index

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/store"
)

// Index is the SQLite index at one path. Queries may run concurrently, but
// Sync and Rebuild must not run concurrently with other calls on the same
// Index (they may replace a corrupt file). Several processes may sync the
// same file: every fold rule is idempotent and commutative, so folding an
// event twice or out of order changes nothing.
type Index struct {
	path string
	db   *sql.DB
}

// SyncResult is what one Sync or Rebuild folded.
type SyncResult struct {
	// Events is how many events were read and folded.
	Events int
	// Warnings are the events the read skipped because a newer client
	// wrote them.
	Warnings []store.Warning
	// Rejected are events of known types that could not be folded: a
	// payload that does not decode, or a missing task or thread key.
	Rejected []error
	// Rebuilt reports whether the index was rebuilt from the whole log:
	// asked for, or because its schema was another version, a ref was
	// rewritten or removed, or the file was corrupt.
	Rebuilt bool
	// Reset lists the refs whose rewrite or removal caused a rebuild.
	Reset []string
}

// Open opens the index at path, creating it when it does not exist. A file
// that is not a usable SQLite database is replaced by an empty index; the
// next Sync fills it. An index of another schema version is left as it is
// until Sync rebuilds it.
func Open(ctx context.Context, path string) (*Index, error) {
	ix, err := open(ctx, path)
	if isCorrupt(err) {
		if err = removeFiles(path); err == nil {
			ix, err = open(ctx, path)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("index: open %s: %w", path, err)
	}
	return ix, nil
}

func open(ctx context.Context, path string) (*Index, error) {
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, err
	}
	ix := &Index{path: path, db: db}
	if err := ix.init(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return ix, nil
}

// init creates the schema in a database that has none, and the local
// tables in one that lacks them (an index of an earlier version).
func (ix *Index) init(ctx context.Context) error {
	v, err := schemaVersion(ctx, ix.db)
	if err != nil {
		return err
	}
	if v != 0 {
		ready, err := localSchemaReady(ctx, ix.db)
		if err != nil {
			return err
		}
		if ready {
			return nil
		}
		return ix.inTx(ctx, func(tx *sql.Tx) error {
			if err := initLocal(ctx, tx); err != nil {
				return err
			}
			return rebuildPromptsFTS(ctx, tx)
		})
	}
	return ix.inTx(ctx, func(tx *sql.Tx) error {
		// Another process may have created it while this one waited.
		if v, err := schemaVersion(ctx, tx); err != nil || v != 0 {
			return err
		}
		return resetSchema(ctx, tx)
	})
}

// Close closes the database.
func (ix *Index) Close() error {
	return ix.db.Close()
}

// Sync folds the events added to s since the last Sync. It rebuilds the
// index from the whole log instead when the index has another schema
// version, when the read reports a ref as reset (rewritten, compacted or
// removed, so events may have gone), or when the file turns out to be
// corrupt. It then advances the store's HLC watermark past what it read.
func (ix *Index) Sync(ctx context.Context, s *store.Store) (SyncResult, error) {
	return ix.syncWith(ctx, s, s.ObserveHLC)
}

// SyncLocked is Sync for a caller that holds the store lock: inside a
// store.Append callback, with its clock. It folds what other processes and
// devices appended before the lock was taken, so the callback decides on
// the latest log, and advances clock, not the persisted watermark (which
// would take the lock again), past what it read; Append persists the
// clock when it returns.
func (ix *Index) SyncLocked(ctx context.Context, s *store.Store, clock *hlc.Clock) (SyncResult, error) {
	return ix.syncWith(ctx, s, func(_ context.Context, ts hlc.Timestamp) error {
		clock.Observe(ts)
		return nil
	})
}

// observer advances an HLC watermark past the latest HLC a read saw.
type observer func(ctx context.Context, ts hlc.Timestamp) error

func (ix *Index) syncWith(ctx context.Context, s *store.Store, obs observer) (SyncResult, error) {
	res, err := ix.sync(ctx, s, obs)
	if isCorrupt(err) {
		return ix.recover(ctx, s, obs)
	}
	return res, wrap("sync", err)
}

func (ix *Index) sync(ctx context.Context, s *store.Store, obs observer) (SyncResult, error) {
	v, err := schemaVersion(ctx, ix.db)
	if err != nil {
		return SyncResult{}, err
	}
	if v != SchemaVersion {
		return ix.rebuild(ctx, s, nil, obs)
	}
	cursors, err := ix.cursors(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	read, err := s.ReadSince(ctx, cursors)
	if err != nil {
		return SyncResult{}, err
	}
	if len(read.ResetRefs) > 0 {
		return ix.rebuild(ctx, s, read.ResetRefs, obs)
	}
	var out SyncResult
	err = ix.inTx(ctx, func(tx *sql.Tx) error {
		out, err = commitRead(ctx, tx, read, false)
		return err
	})
	if err != nil {
		return SyncResult{}, err
	}
	return out, observe(ctx, obs, read)
}

// Rebuild folds the whole log into the index again. It replaces the tables
// in place, in one transaction, so concurrent readers see either the old
// index or the new one and no file is renamed over an open database (which
// Windows forbids). A corrupt file is deleted and recreated first.
func (ix *Index) Rebuild(ctx context.Context, s *store.Store) (SyncResult, error) {
	obs := s.ObserveHLC
	res, err := ix.rebuild(ctx, s, nil, obs)
	if isCorrupt(err) {
		return ix.recover(ctx, s, obs)
	}
	return res, wrap("rebuild", err)
}

func (ix *Index) rebuild(ctx context.Context, s *store.Store, reset []string, obs observer) (SyncResult, error) {
	read, err := s.ReadAll(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	var out SyncResult
	err = ix.inTx(ctx, func(tx *sql.Tx) error {
		if err := resetSchema(ctx, tx); err != nil {
			return err
		}
		out, err = commitRead(ctx, tx, read, true)
		return err
	})
	if err != nil {
		return SyncResult{}, err
	}
	out.Rebuilt, out.Reset = true, reset
	return out, observe(ctx, obs, read)
}

// recover replaces a corrupt database file with a new one and rebuilds it.
func (ix *Index) recover(ctx context.Context, s *store.Store, obs observer) (SyncResult, error) {
	if err := ix.db.Close(); err != nil && !isCorrupt(err) {
		return SyncResult{}, wrap("recover", err)
	}
	if err := removeFiles(ix.path); err != nil {
		return SyncResult{}, wrap("recover", err)
	}
	fresh, err := open(ctx, ix.path)
	if err != nil {
		return SyncResult{}, wrap("recover", err)
	}
	ix.db = fresh.db
	res, err := ix.rebuild(ctx, s, nil, obs)
	return res, wrap("recover", err)
}

func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("index: %s: %w", op, err)
}

// observe advances the HLC watermark obs keeps to the latest HLC read.
func observe(ctx context.Context, obs observer, read store.ReadResult) error {
	if read.MaxHLC == (hlc.Timestamp{}) {
		return nil
	}
	return obs(ctx, read.MaxHLC)
}

// inTx runs fn in a transaction, committing when it returns nil.
func (ix *Index) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

// cursors returns the ref tips the index has folded up to.
func (ix *Index) cursors(ctx context.Context) (map[string]string, error) {
	rows, err := ix.db.QueryContext(ctx, `SELECT ref, tip FROM ref_cursors`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cursors := map[string]string{}
	for rows.Next() {
		var ref, tip string
		if err := rows.Scan(&ref, &tip); err != nil {
			return nil, err
		}
		cursors[ref] = tip
	}
	return cursors, rows.Err()
}

// commitRead folds a read's events and records its cursors and latest HLC.
// full is true when the read is the whole log folded into empty tables.
func commitRead(ctx context.Context, tx *sql.Tx, read store.ReadResult, full bool) (SyncResult, error) {
	rejected, err := fold(ctx, tx, read.Events, full)
	if err != nil {
		return SyncResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM ref_cursors`); err != nil {
		return SyncResult{}, err
	}
	for ref, tip := range read.Cursors {
		if _, err := tx.ExecContext(ctx, `INSERT INTO ref_cursors (ref, tip) VALUES (?, ?)`, ref, tip); err != nil {
			return SyncResult{}, err
		}
	}
	if read.MaxHLC != (hlc.Timestamp{}) {
		if _, err := tx.ExecContext(ctx, `UPDATE meta SET max_hlc = max(max_hlc, ?) WHERE id = 1`, read.MaxHLC.String()); err != nil {
			return SyncResult{}, err
		}
	}
	return SyncResult{Events: len(read.Events), Warnings: read.Warnings, Rejected: rejected}, nil
}

// fold applies events in any order. Every rule is order-independent and
// idempotent (docs/spec/events.md, Fold rules):
//
//   - last-writer-wins fields are written only when the event's HLC is later
//     than the HLC stored with the field;
//   - links and unlinks are inserted by event id and never deleted, and a
//     link is active while no unlink points at it;
//   - segments are kept whole; a thread's segment and the adoption of
//     unattached usage are resolved in views.
//
// An event that cannot be folded is returned among the rejected errors; it
// does not stop the fold.
//
// The search tables are then brought up to date in the same transaction:
// with full (the whole log folded into empty tables) they are populated in
// bulk; otherwise only the documents of the tasks and threads the events
// touched are rewritten.
func fold(ctx context.Context, tx *sql.Tx, events []event.Event, full bool) (rejected []error, err error) {
	f := folder{ctx: ctx, tx: tx, stmts: map[string]*sql.Stmt{}, dirty: newDirtySet()}
	defer f.close()
	if err := f.applyAll(events, &rejected); err != nil {
		return nil, err
	}
	if full {
		err = populateSearch(ctx, tx)
	} else {
		err = f.refreshSearch()
	}
	if err != nil {
		return nil, fmt.Errorf("refresh search: %w", err)
	}
	return rejected, nil
}

func (f *folder) applyAll(events []event.Event, rejected *[]error) error {
	for _, e := range events {
		ferr := f.apply(e)
		var rej rejectError
		switch {
		case errors.As(ferr, &rej):
			*rejected = append(*rejected, fmt.Errorf("event %s (%s): %w", e.ID, e.Type, rej.err))
		case ferr != nil:
			return fmt.Errorf("fold event %s (%s): %w", e.ID, e.Type, ferr)
		}
	}
	return nil
}

// rejectError marks an event that cannot be folded, as opposed to a
// database failure.
type rejectError struct{ err error }

func (r rejectError) Error() string { return r.err.Error() }

func reject(format string, args ...any) error {
	return rejectError{fmt.Errorf(format, args...)}
}

// decode decodes e's payload, rejecting the event when it does not decode.
func decode[T event.Payload](e event.Event) (T, error) {
	p, err := event.DecodeData[T](e)
	if err != nil {
		return p, rejectError{err}
	}
	return p, nil
}

type folder struct {
	ctx   context.Context
	tx    *sql.Tx
	stmts map[string]*sql.Stmt
	dirty dirtySet
}

func (f *folder) close() {
	for _, s := range f.stmts {
		s.Close()
	}
}

// exec runs query with args, preparing it once per fold.
func (f *folder) exec(query string, args ...any) error {
	s, ok := f.stmts[query]
	if !ok {
		var err error
		if s, err = f.tx.PrepareContext(f.ctx, query); err != nil {
			return err
		}
		f.stmts[query] = s
	}
	_, err := s.ExecContext(f.ctx, args...)
	return err
}

const (
	upsertTaskTitle = `INSERT INTO tasks (id, title, title_hlc) VALUES (?1, ?2, ?3)
		ON CONFLICT (id) DO UPDATE SET title = excluded.title, title_hlc = excluded.title_hlc
		WHERE excluded.title_hlc > tasks.title_hlc`
	upsertTaskCreated = `INSERT INTO tasks (id, created_hlc) VALUES (?1, ?2)
		ON CONFLICT (id) DO UPDATE SET created_hlc = excluded.created_hlc
		WHERE tasks.created_hlc = '' OR excluded.created_hlc < tasks.created_hlc`
	upsertTaskClosed = `INSERT INTO tasks (id, closed, closed_hlc) VALUES (?1, ?2, ?3)
		ON CONFLICT (id) DO UPDATE SET closed = excluded.closed, closed_hlc = excluded.closed_hlc
		WHERE excluded.closed_hlc > tasks.closed_hlc`
	upsertTicketTitle = `INSERT INTO tickets (provider, key, title, title_hlc) VALUES (?1, ?2, ?3, ?4)
		ON CONFLICT (provider, key) DO UPDATE SET title = excluded.title, title_hlc = excluded.title_hlc
		WHERE excluded.title_hlc > tickets.title_hlc`
	upsertTicketStatus = `INSERT INTO tickets (provider, key, status, status_hlc) VALUES (?1, ?2, ?3, ?4)
		ON CONFLICT (provider, key) DO UPDATE SET status = excluded.status, status_hlc = excluded.status_hlc
		WHERE excluded.status_hlc > tickets.status_hlc`
	upsertPRState = `INSERT INTO pull_requests (provider, repo, number, state, draft, state_hlc) VALUES (?1, ?2, ?3, ?4, ?5, ?6)
		ON CONFLICT (provider, repo, number) DO UPDATE SET
			state = excluded.state, draft = excluded.draft, state_hlc = excluded.state_hlc
		WHERE excluded.state_hlc > pull_requests.state_hlc`
	upsertPRTitle = `INSERT INTO pull_requests (provider, repo, number, title, title_hlc) VALUES (?1, ?2, ?3, ?4, ?5)
		ON CONFLICT (provider, repo, number) DO UPDATE SET title = excluded.title, title_hlc = excluded.title_hlc
		WHERE excluded.title_hlc > pull_requests.title_hlc`
	upsertPRHead = `INSERT INTO pull_requests (provider, repo, number, head, head_hlc) VALUES (?1, ?2, ?3, ?4, ?5)
		ON CONFLICT (provider, repo, number) DO UPDATE SET head = excluded.head, head_hlc = excluded.head_hlc
		WHERE excluded.head_hlc > pull_requests.head_hlc`
	insertTicketLink   = `INSERT OR IGNORE INTO ticket_links (id, task, provider, key, url, hlc) VALUES (?, ?, ?, ?, ?, ?)`
	insertTicketUnlink = `INSERT OR IGNORE INTO ticket_unlinks (id, link, task, hlc) VALUES (?, ?, ?, ?)`
	insertPRLink       = `INSERT OR IGNORE INTO pr_links (id, task, provider, repo, number, url, hlc) VALUES (?, ?, ?, ?, ?, ?, ?)`
	insertPRUnlink     = `INSERT OR IGNORE INTO pr_unlinks (id, link, task, hlc) VALUES (?, ?, ?, ?)`
	insertCommitLink   = `INSERT OR IGNORE INTO commit_links (id, task, repo, sha, hlc) VALUES (?, ?, ?, ?, ?)`
	insertCommitUnlink = `INSERT OR IGNORE INTO commit_unlinks (id, link, task, hlc) VALUES (?, ?, ?, ?)`
	upsertThreadSeen   = `INSERT INTO threads (harness, session, cwd, started_at, branch, path, repo, worktree, device, seen_hlc)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10)
		ON CONFLICT (harness, session) DO UPDATE SET
			cwd = excluded.cwd, started_at = excluded.started_at, branch = excluded.branch,
			path = excluded.path, repo = excluded.repo, worktree = excluded.worktree,
			device = excluded.device, seen_hlc = excluded.seen_hlc
		WHERE excluded.seen_hlc > threads.seen_hlc`
	upsertThreadDismissed = `INSERT INTO threads (harness, session, dismissed, dismissed_hlc) VALUES (?1, ?2, ?3, ?4)
		ON CONFLICT (harness, session) DO UPDATE SET dismissed = excluded.dismissed, dismissed_hlc = excluded.dismissed_hlc
		WHERE excluded.dismissed_hlc > threads.dismissed_hlc`
	insertThreadBranch        = `INSERT OR IGNORE INTO thread_branches (harness, session, repo, branch, hlc) VALUES (?, ?, ?, ?, ?)`
	insertSegment             = `INSERT OR IGNORE INTO segments (id, task, harness, session, retroactive, via, at, effective_ms, hlc) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	insertSegmentDetach       = `INSERT OR IGNORE INTO segment_detaches (id, harness, session, at, effective_ms, hlc) VALUES (?, ?, ?, ?, ?, ?)`
	upsertSegmentReassignment = `INSERT INTO segment_reassignments (segment_id, task, hlc) VALUES (?1, ?2, ?3)
		ON CONFLICT (segment_id) DO UPDATE SET task = excluded.task, hlc = excluded.hlc
		WHERE excluded.hlc > segment_reassignments.hlc`
	upsertUsage = `INSERT INTO usage (harness, session, segment_id, model, input_tokens, output_tokens,
			cache_read_tokens, cache_write_tokens, cache_write_1h_tokens, runtime_ms, cost_usd, hlc, reported_hlc)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?12)
		ON CONFLICT (harness, session, segment_id, model) DO UPDATE SET
			hlc = CASE
				WHEN usage.input_tokens = excluded.input_tokens
					AND usage.output_tokens = excluded.output_tokens
					AND usage.cache_read_tokens = excluded.cache_read_tokens
					AND usage.cache_write_tokens = excluded.cache_write_tokens
					AND usage.cache_write_1h_tokens = excluded.cache_write_1h_tokens
					AND usage.runtime_ms = excluded.runtime_ms
					AND usage.cost_usd IS excluded.cost_usd
				THEN min(usage.hlc, excluded.hlc)
				WHEN excluded.reported_hlc > usage.reported_hlc THEN excluded.hlc
				ELSE usage.hlc
			END,
			input_tokens = CASE WHEN excluded.reported_hlc > usage.reported_hlc THEN excluded.input_tokens ELSE usage.input_tokens END,
			output_tokens = CASE WHEN excluded.reported_hlc > usage.reported_hlc THEN excluded.output_tokens ELSE usage.output_tokens END,
			cache_read_tokens = CASE WHEN excluded.reported_hlc > usage.reported_hlc THEN excluded.cache_read_tokens ELSE usage.cache_read_tokens END,
			cache_write_tokens = CASE WHEN excluded.reported_hlc > usage.reported_hlc THEN excluded.cache_write_tokens ELSE usage.cache_write_tokens END,
			cache_write_1h_tokens = CASE WHEN excluded.reported_hlc > usage.reported_hlc THEN excluded.cache_write_1h_tokens ELSE usage.cache_write_1h_tokens END,
			runtime_ms = CASE WHEN excluded.reported_hlc > usage.reported_hlc THEN excluded.runtime_ms ELSE usage.runtime_ms END,
			cost_usd = CASE WHEN excluded.reported_hlc > usage.reported_hlc THEN excluded.cost_usd ELSE usage.cost_usd END,
			reported_hlc = max(usage.reported_hlc, excluded.reported_hlc)
		WHERE excluded.reported_hlc > usage.reported_hlc
			OR (
				usage.input_tokens = excluded.input_tokens
				AND usage.output_tokens = excluded.output_tokens
				AND usage.cache_read_tokens = excluded.cache_read_tokens
				AND usage.cache_write_tokens = excluded.cache_write_tokens
				AND usage.cache_write_1h_tokens = excluded.cache_write_1h_tokens
				AND usage.runtime_ms = excluded.runtime_ms
				AND usage.cost_usd IS excluded.cost_usd
				AND excluded.hlc < usage.hlc
			)`
	upsertSummary = `INSERT INTO summaries (harness, session, text, source, hlc) VALUES (?1, ?2, ?3, ?4, ?5)
		ON CONFLICT (harness, session) DO UPDATE SET text = excluded.text, source = excluded.source, hlc = excluded.hlc
		WHERE excluded.hlc > summaries.hlc`
)

// apply folds one event.
func (f *folder) apply(e event.Event) error {
	if e.Task == "" && needsTask(e.Type) {
		return reject("missing task")
	}
	switch e.Type {
	case event.TaskCreated:
		p, err := decode[event.TaskCreatedData](e)
		if err != nil {
			return err
		}
		f.dirty.tasks[e.Task] = true
		if err := f.exec(upsertTaskTitle, e.Task, p.Title, e.HLC); err != nil {
			return err
		}
		return f.exec(upsertTaskCreated, e.Task, e.HLC)
	case event.TaskRenamed:
		p, err := decode[event.TaskRenamedData](e)
		if err != nil {
			return err
		}
		f.dirty.tasks[e.Task] = true
		return f.exec(upsertTaskTitle, e.Task, p.Title, e.HLC)
	case event.TaskClosed:
		return f.exec(upsertTaskClosed, e.Task, 1, e.HLC)
	case event.TaskReopened:
		return f.exec(upsertTaskClosed, e.Task, 0, e.HLC)

	case event.TicketLinked:
		p, err := decode[event.TicketLinkedData](e)
		if err != nil {
			return err
		}
		f.dirty.tasks[e.Task] = true
		return f.exec(insertTicketLink, e.ID, e.Task, p.Provider, p.Key, p.URL, e.HLC)
	case event.TicketUnlinked:
		p, err := decode[event.TicketUnlinkedData](e)
		if err != nil {
			return err
		}
		if p.Link == "" {
			return reject("missing link")
		}
		f.dirty.tasks[e.Task] = true
		f.dirty.ticketLinks[p.Link] = true
		return f.exec(insertTicketUnlink, e.ID, p.Link, e.Task, e.HLC)
	case event.TicketRefreshed:
		p, err := decode[event.TicketRefreshedData](e)
		if err != nil {
			return err
		}
		// Per-field last writer wins: an omitted field was not reported
		// and leaves the field as it was.
		if p.Title != "" {
			f.dirty.tickets[ticketKey{p.Provider, p.Key}] = true
			if err := f.exec(upsertTicketTitle, p.Provider, p.Key, p.Title, e.HLC); err != nil {
				return err
			}
		}
		if p.Status != "" {
			return f.exec(upsertTicketStatus, p.Provider, p.Key, p.Status, e.HLC)
		}
		return nil

	case event.PRLinked:
		p, err := decode[event.PRLinkedData](e)
		if err != nil {
			return err
		}
		return f.exec(insertPRLink, e.ID, e.Task, p.Provider, p.Repo, p.Number, p.URL, e.HLC)
	case event.PRUnlinked:
		p, err := decode[event.PRUnlinkedData](e)
		if err != nil {
			return err
		}
		if p.Link == "" {
			return reject("missing link")
		}
		return f.exec(insertPRUnlink, e.ID, p.Link, e.Task, e.HLC)
	case event.PRRefreshed:
		p, err := decode[event.PRRefreshedData](e)
		if err != nil {
			return err
		}
		// Per-field last writer wins: state and draft are one field (a
		// draft is an open pull request); an omitted title or head leaves it.
		if p.Title != "" {
			if err := f.exec(upsertPRTitle, p.Provider, p.Repo, p.Number, p.Title, e.HLC); err != nil {
				return err
			}
		}
		if p.Head != "" {
			if err := f.exec(upsertPRHead, p.Provider, p.Repo, p.Number, p.Head, e.HLC); err != nil {
				return err
			}
		}
		if p.State != "" {
			return f.exec(upsertPRState, p.Provider, p.Repo, p.Number, p.State, p.Draft && p.State == event.PROpen, e.HLC)
		}
		return nil

	case event.CommitLinked:
		p, err := decode[event.CommitLinkedData](e)
		if err != nil {
			return err
		}
		return f.exec(insertCommitLink, e.ID, e.Task, p.Repo, p.SHA, e.HLC)
	case event.CommitUnlinked:
		p, err := decode[event.CommitUnlinkedData](e)
		if err != nil {
			return err
		}
		if p.Link == "" {
			return reject("missing link")
		}
		return f.exec(insertCommitUnlink, e.ID, p.Link, e.Task, e.HLC)

	case event.ThreadSeen:
		p, err := decode[event.ThreadSeenData](e)
		if err != nil {
			return err
		}
		if err := checkThread(p.Harness, p.Session); err != nil {
			return err
		}
		started := ""
		if !p.StartedAt.IsZero() {
			started = p.StartedAt.UTC().Format(time.RFC3339Nano)
		}
		if p.Repo != "" && p.Branch != "" {
			if err := f.exec(insertThreadBranch, p.Harness, p.Session, p.Repo, p.Branch, e.HLC); err != nil {
				return err
			}
		}
		return f.exec(upsertThreadSeen, p.Harness, p.Session, p.Cwd, started, p.Branch, p.Path, p.Repo, p.Worktree, e.Device, e.HLC)
	case event.ThreadDismissed:
		p, err := decode[event.ThreadDismissedData](e)
		if err != nil {
			return err
		}
		if err := checkThread(p.Harness, p.Session); err != nil {
			return err
		}
		return f.exec(upsertThreadDismissed, p.Harness, p.Session, 1, e.HLC)
	case event.ThreadRestored:
		p, err := decode[event.ThreadRestoredData](e)
		if err != nil {
			return err
		}
		if err := checkThread(p.Harness, p.Session); err != nil {
			return err
		}
		return f.exec(upsertThreadDismissed, p.Harness, p.Session, 0, e.HLC)

	case event.SegmentStarted:
		p, err := decode[event.SegmentStartedData](e)
		if err != nil {
			return err
		}
		if err := checkThread(p.Harness, p.Session); err != nil {
			return err
		}
		atStr, effMs := effectiveStart(e, p.At)
		f.dirty.tasks[e.Task] = true
		f.dirty.threads[threadKey{p.Harness, p.Session}] = true
		return f.exec(insertSegment, e.ID, e.Task, p.Harness, p.Session, p.Retroactive, p.Via, atStr, effMs, e.HLC)
	case event.SegmentDetached:
		p, err := decode[event.SegmentDetachedData](e)
		if err != nil {
			return err
		}
		if err := checkThread(p.Harness, p.Session); err != nil {
			return err
		}
		atStr, effMs := effectiveStart(e, p.At)
		f.dirty.threads[threadKey{p.Harness, p.Session}] = true
		return f.exec(insertSegmentDetach, e.ID, p.Harness, p.Session, atStr, effMs, e.HLC)
	case event.SegmentReassigned:
		p, err := decode[event.SegmentReassignedData](e)
		if err != nil {
			return err
		}
		if p.Segment == "" {
			return reject("missing segment")
		}
		var prevTask string
		if err := f.tx.QueryRowContext(f.ctx, `SELECT task FROM segment_reassignments WHERE segment_id = ?`, p.Segment).Scan(&prevTask); err == nil && prevTask != "" {
			f.dirty.tasks[prevTask] = true
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if p.To != "" {
			f.dirty.tasks[p.To] = true
		}
		f.dirty.segments[p.Segment] = true
		return f.exec(upsertSegmentReassignment, p.Segment, p.To, e.HLC)
	case event.UsageReported:
		p, err := decode[event.UsageReportedData](e)
		if err != nil {
			return err
		}
		if err := checkThread(p.Harness, p.Session); err != nil {
			return err
		}
		return f.exec(upsertUsage, p.Harness, p.Session, p.Segment, p.Model, p.Input, p.Output,
			p.CacheRead, p.CacheWrite, p.CacheWrite1h, p.RuntimeMs, p.CostUSD, e.HLC)
	case event.SummaryWritten:
		p, err := decode[event.SummaryWrittenData](e)
		if err != nil {
			return err
		}
		if err := checkThread(p.Harness, p.Session); err != nil {
			return err
		}
		f.dirty.threads[threadKey{p.Harness, p.Session}] = true
		return f.exec(upsertSummary, p.Harness, p.Session, p.Text, p.Source, e.HLC)
	}
	// Reads skip unknown types, so this is a type added to event without a
	// fold rule.
	return reject("no fold rule for type %q", e.Type)
}

// needsTask reports whether events of type t carry a task in the envelope.
func needsTask(t event.Type) bool {
	switch t {
	case event.ThreadSeen, event.ThreadDismissed, event.ThreadRestored,
		event.SegmentDetached, event.SegmentReassigned,
		event.UsageReported, event.SummaryWritten:
		return false
	}
	return true
}

func checkThread(harness, session string) error {
	if harness == "" || session == "" {
		return reject("missing harness or session")
	}
	return nil
}

// effectiveStart computes the stored RFC 3339 UTC `at` string (empty when not
// backdated) and effective Unix millisecond timestamp for a segment.started or
// segment.detached event.
func effectiveStart(e event.Event, at *time.Time) (atStr string, effectiveMs int64) {
	if at != nil && !at.IsZero() {
		u := at.UTC()
		return u.Format(time.RFC3339Nano), u.UnixMilli()
	}
	if ts, err := hlc.Parse(e.HLC); err == nil {
		return "", ts.WallMs
	}
	return "", 0
}

type ticketKey struct{ provider, key string }

type threadKey struct{ harness, session string }

// dirtySet records what a fold touched, to rewrite only those search
// documents.
type dirtySet struct {
	// tasks whose title, ticket links or segments changed.
	tasks map[string]bool
	// tickets whose title changed: every task linked to them is dirty.
	tickets map[ticketKey]bool
	// ticketLinks are the links unlinked: their task is dirty, whatever
	// task the unlink event names.
	ticketLinks map[string]bool
	// threads whose summary or segments changed: the tasks they have a
	// segment on are dirty, and so is their unattached-thread document.
	threads map[threadKey]bool
	// segments reassigned: their original task, new task and thread are dirty.
	segments map[string]bool
}

func newDirtySet() dirtySet {
	return dirtySet{
		tasks:       map[string]bool{},
		tickets:     map[ticketKey]bool{},
		ticketLinks: map[string]bool{},
		threads:     map[threadKey]bool{},
		segments:    map[string]bool{},
	}
}

// Search documents (ADR 0006). taskDocs selects the document of every task
// in the tasks table: its title; the key and title of each active ticket,
// one per line, ordered by provider and key; and the summary of each thread
// with a segment on the task, one per line, ordered by harness and session.
// The order is fixed so that the document only depends on the folded state.
const (
	taskDocs = `INSERT INTO tasks_fts (task_id, title, ticket_titles, summaries)
		SELECT t.id, t.title,
			coalesce((SELECT group_concat(k.text, char(10) ORDER BY k.provider, k.key) FROM (
				SELECT DISTINCT l.provider, l.key, trim(l.key || ' ' || coalesce(tk.title, '')) AS text
				FROM active_ticket_links l
				LEFT JOIN tickets tk ON tk.provider = l.provider AND tk.key = l.key
				WHERE l.task = t.id) k), ''),
			coalesce((SELECT group_concat(s.text, char(10) ORDER BY s.harness, s.session) FROM summaries s
				WHERE EXISTS (SELECT 1 FROM effective_segments g
					WHERE g.task = t.id AND g.harness = s.harness AND g.session = s.session)), '')
		FROM tasks t `
	// threadDocs selects the summary of every thread without an effective task segment.
	threadDocs = `INSERT INTO threads_fts (harness, session, summary)
		SELECT s.harness, s.session, s.text FROM summaries s
		WHERE NOT EXISTS (SELECT 1 FROM effective_segments g WHERE g.harness = s.harness AND g.session = s.session AND g.task <> '') `

	// ?1 is a JSON array of task ids.
	inTaskList    = `(SELECT value FROM json_each(?1))`
	deleteTaskDoc = `DELETE FROM tasks_fts WHERE task_id IN ` + inTaskList
	insertTaskDoc = taskDocs + `WHERE t.id IN ` + inTaskList + ` ORDER BY t.id`
	// ?1 is a JSON array of [harness, session] pairs.
	inThreadList    = `(SELECT value ->> 0, value ->> 1 FROM json_each(?1))`
	deleteThreadDoc = `DELETE FROM threads_fts WHERE (harness, session) IN ` + inThreadList
	insertThreadDoc = threadDocs + `AND (s.harness, s.session) IN ` + inThreadList + ` ORDER BY s.harness, s.session`
)

// populateSearch writes every search document. The tables are empty: the
// fold that precedes it started from a reset schema.
func populateSearch(ctx context.Context, tx *sql.Tx) error {
	for _, q := range []string{
		taskDocs + `ORDER BY t.id`,
		threadDocs + `ORDER BY s.harness, s.session`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// refreshSearch rewrites the search documents of what the fold touched.
func (f *folder) refreshSearch() error {
	d := f.dirty
	tasks := maps.Clone(d.tasks)
	add := func(query string, args ...any) error {
		rows, err := f.tx.QueryContext(f.ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			tasks[id] = true
		}
		return rows.Err()
	}
	for k := range d.tickets {
		if err := add(`SELECT DISTINCT task FROM ticket_links WHERE provider = ? AND key = ?`, k.provider, k.key); err != nil {
			return err
		}
	}
	for link := range d.ticketLinks {
		if err := add(`SELECT task FROM ticket_links WHERE id = ?`, link); err != nil {
			return err
		}
	}
	for segID := range d.segments {
		var origTask, effTask, harness, session string
		err := f.tx.QueryRowContext(f.ctx,
			`SELECT original_task, task, harness, session FROM effective_segments WHERE id = ?`, segID).
			Scan(&origTask, &effTask, &harness, &session)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if origTask != "" {
			tasks[origTask] = true
		}
		if effTask != "" {
			tasks[effTask] = true
		}
		d.threads[threadKey{harness, session}] = true
	}
	for k := range d.threads {
		if err := add(`SELECT DISTINCT task FROM effective_segments WHERE harness = ? AND session = ? AND task <> ''`, k.harness, k.session); err != nil {
			return err
		}
	}

	if len(tasks) > 0 {
		ids := slices.Sorted(maps.Keys(tasks))
		list, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		if err := f.exec(deleteTaskDoc, string(list)); err != nil {
			return err
		}
		if err := f.exec(insertTaskDoc, string(list)); err != nil {
			return err
		}
	}
	if len(d.threads) > 0 {
		pairs := make([][2]string, 0, len(d.threads))
		for k := range d.threads {
			pairs = append(pairs, [2]string{k.harness, k.session})
		}
		slices.SortFunc(pairs, func(a, b [2]string) int {
			return cmp.Or(strings.Compare(a[0], b[0]), strings.Compare(a[1], b[1]))
		})
		list, err := json.Marshal(pairs)
		if err != nil {
			return err
		}
		if err := f.exec(deleteThreadDoc, string(list)); err != nil {
			return err
		}
		if err := f.exec(insertThreadDoc, string(list)); err != nil {
			return err
		}
	}
	return nil
}
