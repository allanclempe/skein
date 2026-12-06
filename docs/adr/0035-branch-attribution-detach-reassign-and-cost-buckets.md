# ADR 0035: Hardened branch attribution, detach/reassign events, and three-bucket cost reconciliation

- Status: accepted
- Date: 2026-12-06

## Context

Branch-based task resolution ([ADR 0009](0009-task-resolution.md)) makes sessions zero-friction, but real-world workflows expose four failure modes:

1. **Transitive hijack:** a session inferred `via: branch` onto task A can later bind another session on the same branch even after the original direct session moved away.
2. **Working branches (`wip`, `dev`, `sandbox`):** a reusable branch eventually carries two unrelated tasks, after which guessing by branch silently hijacks future sessions.
3. **Finished branches:** a task whose pull request is merged (`done`) is still open until closed ([ADR 0027](0027-derived-task-state.md)), so starting a new session on that branch binds to finished work.
4. **Primary-checkout inertia:** developers often start a new session in the primary checkout while still sitting on yesterday's feature branch before switching branches. Eagerly binding `via: branch` on `SessionStart` locks the session to the wrong task before the first turn even finishes.

Meanwhile, there was no way to detach a misattributed or ad-hoc session without re-binding on resume/compaction, no cross-device way to move a misattributed segment's usage without re-parsing transcripts (losing harness-reported `cost_usd`), and `skein cost` lumped untasked work and intentionally ad-hoc work together.

## Decision

### Event log v0.2 (`v: 0`, backward-compatible)

- **`segment.started`** gains optional `via?`: `explicit`, `triage`, `ticket`, `branch`, or `pr` (omitted on legacy v0.1 events).
- **`segment.detached`** (`harness`, `session`; no `task` in envelope): ends the thread's current segment and marks it detached (acknowledged ad-hoc). Transcript partitioning (`scanner`) treats `segment.detached` as a boundary returning subsequent usage to `segment: ""`.
- **`segment.reassigned`** (`segment`, `to?`; no `task` in envelope): LWW table (`segment_reassignments`, keyed by `segment_id`) overriding a segment's effective task to `to` (a task ULID) or `""` (acknowledged ad-hoc). `usage.reported` rows and harness `cost_usd` stay untouched, so reassignment works across devices without needing transcripts.

### Hardened branch attribution (`internal/index`, `internal/resolve`, `internal/hooks`)

1. **Direct segments only:** `LatestOpenTaskByBranch` binds only from direct segments (`via` in `explicit`, `triage`, `ticket`, `pr`, explicitly reassigned segments, or legacy empty `via`) — never transitively from `via: branch`.
2. **Permanent auto-demotion:** any `(repo, branch)` with 2+ distinct effective tasks across its history is permanently demoted to shared and never binds by branch. Fixing a misattribution with `segment.reassigned` updates effective tasks, so correcting a mistaken segment restores a single-task branch.
3. **No branch binding to `done` tasks:** `LatestOpenTaskByBranch` skips tasks whose derived state is `done` (both manually closed and PR-merged).
4. **Deferred primary-checkout `via: branch` binding:** `SessionStart` sets `DeferPrimaryBranch: true`. In a primary checkout (`!Git.Linked`), a pure `FromBranch` match is deferred until `Stop` (falling through so an explicit ticket key in the branch still binds eagerly `via: ticket`). Linked worktrees remain eager on `SessionStart`. On `Stop` (`hooks.Capture.Work`), an unattached, non-detached session resolves with `Retroactive: true`, binding `via: branch` and adopting turn-1 usage if it is still on that branch.
5. **Detached sessions stay untasked:** resolution step 1 inspects `SessionState`; when the thread's latest state is detached (a `segment.detached` after its latest `segment.started`, or its latest segment reassigned to `""`), step 1 stops and returns `Unattached` rather than falling through to branch, worktree, or ticket.

### CLI & three-bucket cost reconciliation (`internal/task`, `internal/cli`)

- **`skein thread detach <session>`** writes `segment.detached` (idempotent; `--json` supported).
- **`skein thread move <session> <task>`** (and `--untasked`, `--segment <id>`, `--json`) reassigns existing segments via `segment.reassigned` (preserving `cost_usd`), detaching when `--untasked` and starting a retroactive explicit segment when moving an unattached/detached thread onto a task.
- **`skein cost`** classifies every usage row into three mutually exclusive, collectively exhaustive buckets that reconcile to 100% of total usage:
  1. **tasks** — usage claimed by a task (`task != ""`);
  2. **untasked** — unclaimed, unacknowledged usage grouped by `(repo, branch)`;
  3. **ad-hoc** — acknowledged ad-hoc usage (dismissed threads, detached threads, and segments reassigned to `""`).

## Consequences

- SQLite index schema version bumps to 6 (`effective_segments` view, `segment_detaches`, `segment_reassignments`, and `thread_branches` tables, `via` column on `segments`); existing indexes rebuild automatically on next sync.
- `skein ps` and `skein statusline` respect `Detached` so detached live sessions do not display stale cached tasks.
- Engine packages remain pure Go (`CGO_ENABLED=0`) with zero UI dependencies.
