# ADR 0038: Backdated turn-level segment splits, historical branch backfill, and PR head anchors

- Status: accepted
- Date: 2026-12-06

## Context

Three gaps remained in thread attribution and cost partitioning after [ADR 0035](0035-branch-attribution-detach-reassign-and-cost-buckets.md) and [ADR 0037](0037-mid-session-worktree-branch-follow-and-skill.md):

1. **No turn-level retroactive splitting.** When a developer works on two distinct tasks inside one long session without switching at the exact boundary, `partition` splits usage strictly at each `segment.started` / `segment.detached` event's HLC wall time. A segment written after the fact could not be placed at an earlier turn boundary, and `skein thread move` only reassigns whole segments.
2. **Stale scan cache on retroactive splits.** `scan-state.json` cached only `(size, mtime_ns, parser_version)` per transcript file. When a backdated split was created locally or synced from another device without modifying the transcript file on disk, `skein scan` skipped the unchanged file and never re-partitioned its usage. Remote devices also had no visibility into whether a backdated split was still awaiting re-partitioning on the owning device.
3. **Missing historical branch backfill and PR head anchors.** Claude Code transcripts record `gitBranch` on every entry, but `skein scan` only kept the final branch, losing mid-session branch moves in sessions scanned offline or without hooks. Meanwhile, `internal/pr` already fetched GitHub `headRefName` during `skein pr refresh`, but did not record it in `pr.refreshed`, so branches with an open linked PR could not bind directly (`via: pr`) without a ticket key in the branch name.

## Decision

### 1. Optional `at?` on `segment.started` and `segment.detached` (`internal/event`, `internal/index`)

- `segment.started` and `segment.detached` gain an optional `at` field (RFC 3339 UTC timestamp), keeping envelope version `v: 0` backward-compatible via lenient reads.
- Write validation (`event.Event.ValidateWrite`) requires `at`, when present, to be non-zero, UTC, and `<=` the event's HLC wall time (`at.UnixMilli() <= hlc.WallMs`).
- The SQLite index bumps `SchemaVersion` from `6` to `7` (triggering a clean rebuild from the event log). Both `segments` and `segment_detaches` store `at` (empty when omitted) and `effective_ms` (`at` in Unix milliseconds when set, else the event HLC's wall time).
- Active segment selection (`thread_segments`), detach checks, and boundary timelines (`ThreadSegmentBoundaries`) order by `(effective_ms, hlc)` instead of `hlc` alone. Inserting a backdated segment in the middle of a session therefore never hijacks a later active segment, and ties at the same `effective_ms` break deterministically by highest HLC.
- Derived task state (`internal/index/state.go`) compares backdated segments (`at <> ''`) against PR merge HLCs using their `effective_ms` rather than their write-time HLC, so backdating historical work before a PR merge does not spuriously reopen a `done` task.
- Usage partitioning (`internal/scanner.partition`) splits transcript `UsagePoint`s by each boundary's `effective_ms` (falling back to HLC wall time). Because `usage.reported` folds LWW per `(harness, session, segment, model)` and `scanner.Runner` emits zeroed reports for keys that lose all usage (and drops session-wide `cost_usd` once usage spans multiple segments), re-partitioning shrinks or zeroes earlier segments cleanly without mutating past events.

### 2. `segments_hash` cache fingerprint and `split_pending` status (`internal/index`, `internal/scanner`, `internal/hooks`, `internal/task`, `internal/cli`)

- `index.SegmentsHash` computes a deterministic 16-hex-character SHA-256 fingerprint of a thread's ordered `(id, effective_ms, hlc)` boundaries.
- `scanner.FileState` in `scan-state.json` stores `segments_hash` and `session` alongside `(size, mtime_ns, parser_version)`. Both `skein scan` and hook workers (`internal/hooks/segment_usage.go`) compare `segments_hash` against the current index before skipping an unchanged transcript file, automatically triggering re-partitioning whenever a local or cross-device split arrives.
- A thread's `split_pending` status is derived purely from the event log: `true` when the thread has recorded usage and its latest backdated boundary (`at <> ''`) has an HLC newer than its latest `usage.reported` HLC. It is surfaced in `skein thread split`, `skein thread turns`, and `skein show` (both `--json` and human text).
- After `skein sync` fetches new events from other devices, it best-effort re-partitions any local threads on this device marked `split_pending` and updates `scan-state.json`.

### 3. Turn inspection and splitting (`skein thread turns`, `skein thread split`)

- Both `internal/scanner/claude` and `internal/scanner/codex` populate redacted, single-line `Turns` (`number`, `at`, `branch`, `prompt`) on `SessionReport` in memory (never written to the event log).
- `skein thread turns <session>` reads the local transcript, annotates each turn with its current segment/task attribution, and prints a table (or JSON with `--json`).
- `skein thread split <session> --at <turn|rfc3339> [<task> | --untasked]` writes a backdated explicit `segment.started` (non-retroactive) or `segment.detached` with `at`. Turn numbers (`1`-based) resolve against the local transcript; RFC 3339 timestamps work for both local and remote threads. When the transcript is readable locally, `split` immediately re-partitions usage (`repartitioned: true`, `split_pending: false`); for remote threads, it reports `split_pending: true`.

### 4. Historical branch backfill from Claude Code transcripts (`internal/scanner/claude`, `internal/scanner`)

- `internal/scanner/claude` (bumping `ParserVersion` to `4`) records a `BranchTimeline` of consecutive `gitBranch` transitions with their first-seen UTC timestamps.
- During `skein scan`, when a transcript contains a mid-session branch change (`len(BranchTimeline) >= 2`) and the thread is not explicitly detached, `scanner.Runner` resolves each non-ignored branch against direct anchors (open PR head `via: pr`, configured ticket key `via: ticket` with optional auto-create, or directly bound branch `via: branch`), writes idempotent backdated `segment.started` events (skipping timestamps already covered by the same task or an existing boundary), and partitions usage across them in the same batch.

### 5. PR head branch anchors (`pr.refreshed` `head?`, `internal/pr`, `internal/index`, `internal/resolve`)

- `pr.refreshed` gains an optional `head` field (the pull request's head branch name), folded per-field LWW into `pull_requests(head, head_hlc)`. `internal/pr.Refresher` populates `head` from GitHub's `headRefName`.
- `index.Index.LatestOpenTaskByPRHead(repo, branch)` finds the most recently active open, non-done task with an active link to an open pull request whose `head` matches `branch`.
- `resolve.Resolver` checks `LatestOpenTaskByPRHead` as a direct anchor (`Source: FromPR`, `via: pr`) ahead of generic `via: branch` inference. Like ticket-key anchors, PR head anchors bind eagerly even in a primary checkout on `SessionStart` (`DeferPrimaryBranch: true`), trigger mid-session switches on `FollowMove: true`, and do not display a weak-binding detach hint.

## Consequences

- Event log envelope version remains `v: 0`; older clients ignore `at` and `head` cleanly.
- SQLite `SchemaVersion` advances to `7`; existing indexes rebuild automatically on the next sync.
- Engine packages remain pure Go (`CGO_ENABLED=0`) with zero TUI dependencies.
