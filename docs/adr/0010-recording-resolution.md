# ADR 0010: Recording a session's task and the hook context

- Status: accepted
- Date: 2026-12-01

## Context

Hooks call `skein resolve` on every session start, prompt and commit ([ADR 0009](0009-task-resolution.md) decides what it finds). Several hooks can fire at once for the same branch, and other processes may have appended events just before. Recording the outcome must not create a task twice, start a segment twice or rewrite a thread that has not changed, and the hook needs a short line of context to inject.

## Decision

- **One locked batch.** `skein resolve` resolves and builds its events inside `store.Append`'s callback, under the store lock. The callback first folds into the index whatever other processes and devices appended before the lock was taken (`index.SyncLocked`, which advances the append's clock instead of taking the lock again to persist the watermark; `Append` saves the clock even for an empty batch), so it decides on the latest log. Concurrent resolves on one ticket-key branch therefore create exactly one task: the later ones find it linked to the key.
- **What is written**, in one batch, only what is missing:
  - `task.created` (the auto-create title) and `ticket.linked` (the key with its prefix's tracker) when resolution asks to create a task;
  - `thread.seen` when the thread is unknown or its `cwd` or `branch` changed, keeping its `started_at` (the first time skein saw it) and `path`;
  - `segment.started`, not retroactive, when the thread's current segment is not on the task: usage counts toward it from now on, earlier unattached usage stays unattached until triage. Amended by [ADR 0036](0036-retroactive-first-segment.md) for explicit `start_task` / `switch_task` first segments on unattached, non-detached threads.
  Without `--harness` and `--session` (a git hook) only the task is created. An unattached session gets its `thread.seen` and nothing else.
- **`--read-only`** syncs the index, resolves and writes no event; a task to create is reported as `create` with its title.
- **Output.** `--format json` (default) prints `source`, `task` (id, short id, title, tickets, pull requests, `earlier_threads`, `last_summary`, `cost_usd`), `ticket`, `create`, `repo`, `branch`, `worktree`, `recorded` and `context`. `--format context` prints only the context, nothing when unattached. Both exit `0` when unattached.
- **Context line.** At most two lines, absent fields left out:

  ```
  [skein] Task "Export invoices as CSV" (1v6r4xna) · BLA-733 · PR #88 (open)
          4 earlier threads · last: "pagination done, timezone bug left" · $3.10 so far
  ```

  Earlier threads are the task's threads other than the resolving one; the summary is the latest any of them wrote, on one line, cut at 100 characters; cost is computed at read time (harness-reported cost, plus estimates once a price table exists) and never written, with `+` when part of the usage has no cost.
- `--harness` takes only registered harnesses (`claude`, `codex`), as writes must.

## Consequences

- A resolve that changes nothing writes nothing, so hooks can call it as often as they like.
- The store lock is held while the index syncs; a large backlog of remote events slows the first resolve after a fetch, not correctness.
- Callbacks given to `store.Append` may read the store but must not call methods that take its lock.
