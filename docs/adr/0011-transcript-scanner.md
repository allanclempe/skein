# ADR 0011: Transcript scanner

- Status: accepted
- Date: 2026-12-01

## Context

Hooks miss sessions: a harness without hooks, hooks installed late, a crash before `Stop`. Harnesses leave transcripts on disk, so `skein scan` can backfill threads and usage from them. Each harness (Claude Code, Codex, later OpenCode and Cursor) needs its own parser, but skipping unchanged inputs, placing usage in segments and writing nothing twice should be done once. Usage is cumulative per `(harness, session, segment, model)` ([spec](../spec/events.md#usage)), and segments come from hooks and triage, not from transcripts.

## Decision

- **Sources only parse.** A `Source` (`internal/scanner`) has a `Name`, its `DefaultRoots` and a `Scan` that reports whole sessions: the thread's facts and every usage point (one per model call, an increment with its time and model, a cost only when the harness reports one). File sources use `WalkFiles`, which skips unchanged files and marks parsed ones. Sources register in a registry `skein scan` selects from with `--source`; it starts empty, and a scan with no source says so and exits `0`.
- **Cache of parsed inputs.** `~/.skein/scan-state.json` holds, per source, each parsed file's `{size, mtime_ns, parser_version}` and opaque string cursors for sources that are not files. A file with the same size, modification time and parser version is skipped; a changed one is re-parsed from byte 0 (byte offsets are a later optimisation). The cache is written atomically (temporary file, rename), only after the batch is in the log, is never synced, and can be deleted at any time: it only saves parsing. `--full` ignores it.
- **Semantic diff, one batch.** Inside `store.Append`, after `index.SyncLocked` (as [ADR 0010](0010-recording-resolution.md)), the runner compares each session with the index and writes, in one batch, only what differs:
  - `thread.seen` when the thread is unknown or a fact changed; the transcript's facts are laid over the index's (a hook's `repo` or `worktree` are kept when the transcript has none), and `started_at` is the earlier of the two;
  - `usage.reported` for each `(segment, model)` whose totals differ from the folded row, cost included.
  So a rerun, a deleted cache or `--full` over the same transcripts writes no event and no commit.
- **Partitioning by time.** A usage point belongs to the thread's latest `segment.started` whose HLC wall time is at or before the point, and to segment `""` before the first one; retroactive adoption of `""` stays a fold-time rule. A key the index holds that the transcript no longer fills (a segment arrived after the usage was first reported, moving it) is reported as zero, so the thread's totals never count the same calls twice and an earlier `""` total never conflicts with the segments' totals.
- **No cost estimates.** The scanner copies costs harnesses report and never estimates one; estimates are read-time only.
- `--dry-run` decides on the synced index and writes neither events nor the cache.

## Consequences

- A new harness is a parser and a registration; the runner does the rest.
- A changed transcript is parsed whole again. Fine at today's sizes; offsets can come later behind the same parser version field.
- Partitioning relies on transcript timestamps and HLC wall times being on comparable clocks; sessions are local to a device, so they are.
- Zero reports for emptied keys are rare (a segment recorded after usage it now precedes) and keep totals exact.
