# ADR 0005: Folding the event log into the index

- Status: accepted
- Date: 2026-12-01

## Context

Every query, cost rollup and lookup reads `index.db`, the SQLite index of the event log ([ADR 0004](0004-cli-and-local-storage.md)). Events from other devices arrive late and in any order, a ref can be rewritten under the index, several processes (hooks, CLI, MCP server) may sync at once, and on Windows an open database file cannot be renamed over.

## Decision

- **Pure-Go SQLite** ([`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite)), opened with `journal_mode=WAL`, `busy_timeout=5000`, `synchronous=NORMAL`, `foreign_keys=OFF` and `BEGIN IMMEDIATE` transactions, so concurrent syncs queue instead of failing.
- **Order-independent, idempotent fold.** Every rule of the [spec](../spec/events.md#fold-rules) is a CRDT write: each last-writer-wins field stores the HLC that set it and is overwritten only by a later one; links and unlinks are inserted by event id into separate tables and never deleted, and a link is active while no unlink points at it; segments are kept whole. Folding an event twice, or events in any order or batching, gives the same tables, so events need no sorting and two processes folding the same events cannot disagree.
- **Per-field refreshes.** `ticket.refreshed` writes `title` and `status` independently, each with its own HLC; a field the event omits was not reported and is left as it was.
- **Retroactive adoption in a view.** `usage` rows hold the latest cumulative report per `(harness, session, segment, model)` and are never rewritten. The `attributed_usage` view binds `segment_id = ''` to the thread's latest `retroactive` segment by HLC, so a late segment or late usage changes the attribution without touching usage rows.
- **Incremental sync with rebuilds.** `Sync` keeps the store's read cursors in `ref_cursors` and folds only what `ReadSince` returns, in one transaction with the new cursors. It rebuilds from the whole log when the read reports a reset ref (rewritten, compacted or removed: events may have gone, which a grow-only fold cannot undo), and when `meta.schema_version` differs from the binary's: the schema is never migrated, it is rebuilt.
- **In-place rebuild.** `Rebuild` drops and recreates every table and folds the whole log in one transaction on the open database, rather than building a new file and renaming it: readers keep the old snapshot until it commits, and nothing is renamed over an open file. A file SQLite reports as corrupt or not a database is the exception: it is closed, deleted with its `-wal` and `-shm` files, and rebuilt.
- After a sync, the store's HLC watermark is advanced to the latest HLC read.

## Consequences

- Late or duplicated events never need a rebuild; only rewritten refs and schema changes do.
- Link tables and tombstones only grow; they stay small next to usage.
- Changing the schema or a fold rule only needs a `SchemaVersion` bump.
- Full-text search (FTS5) lives in the same index and is refreshed by the same fold ([ADR 0006](0006-full-text-search.md)).
