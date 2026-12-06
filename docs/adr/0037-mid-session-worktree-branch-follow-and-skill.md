# ADR 0037: Mid-session worktree and branch following, MCP detach, and /skein skill

- Status: accepted
- Date: 2026-12-06

## Context

Developers rarely run setup commands before opening an agent session. A common workflow is:

1. Open an agent session on `main` (untasked), explore the codebase or plan the work, and then ask the agent to pick up a ticket or fix a bug.
2. Mid-session, the agent or developer enters a linked git worktree (`cwd` changes) or cuts/switches to a feature branch (`.git/HEAD` changes).
3. Later in the same session, the developer opens or merges a pull request (`in review` or `done`) and switches the checkout back to `main` (or another ignored branch) before starting unrelated work.

Previously, Skein only resolved tasks on `SessionStart` (and deferred primary-checkout branch binding on `Stop` per [ADR 0035](0035-branch-attribution-detach-reassign-and-cost-buckets.md)). Mid-session `cwd` and `.git/HEAD` moves were missed until a new session started, leaving work misattributed or unattached, and agents had no MCP tool to detach from a weak branch binding or an optional `/skein` skill for explicit control.

At the same time, the `UserPromptSubmit` hook runs on every user prompt and must stay sub-10 ms on the steady-state fast path — never opening SQLite or spawning `git` when neither `cwd` nor `.git/HEAD` changed and no ticket key appears in the prompt ([ADR 0034](0034-live-sessions-ps-statusline-log.md)).

## Decision

### 1. Fast-path mid-session move detection (`internal/live`, `internal/hooks`)

- `live.State` gains `resolved_git_dir` and `resolved_branch` (plus `pending_detach` / `pending_detach_mtime`), recording the worktree gitdir and `.git/HEAD` branch last processed by `SessionStart`, `UserPromptSubmit`, or the `Stop` worker. Comparing `git_dir` rather than raw `cwd` ensures plain subdirectory `cd` inside the same worktree stays on the zero-SQLite fast path and never overrides an explicit task switch.
- On every `UserPromptSubmit`, `updateLive` uses the cached `git_dir` (calling `live.ResolveGitDir` only when `cwd` changes) and performs one small read of `<git_dir>/HEAD` (`live.ReadHeadBranch`).
- When neither `git_dir` nor `branch` differs from `resolved_git_dir` / `resolved_branch`, no pending auto-detach re-check is triggered by a `pr.state` mtime change, and no configured ticket key appears in the prompt, `UserPromptSubmit` returns immediately without opening SQLite or spawning `git`.

### 2. Mid-session resolution rules (`internal/resolve`, `internal/hooks`)

When a mid-session `cwd` or branch move is detected on `UserPromptSubmit` or `Stop` (`resolve.Input.FollowMove = true`):

- **Untasked -> linked worktree or bound/ticket branch:** update `thread.seen`, resolve or create the task, and start a segment. Consistent with [ADR 0035](0035-branch-attribution-detach-reassign-and-cost-buckets.md) and [ADR 0036](0036-retroactive-first-segment.md), `segment.started` is retroactive **only** when the thread has never had a segment and is not explicitly detached (checked under the store lock), adopting the exploratory prefix into the task.
- **Task A -> new direct anchor (Task B):** when moving from Task A to a new direct anchor (a branch directly bound to Task B, a linked worktree on Task B, or a configured ticket key in the branch), update `thread.seen` and start a new **non-retroactive** segment on Task B, leaving Task A's prior usage intact. Moving to an unlinked/unanchored branch updates `thread.seen` and keeps Task A.
- **Detached sessions:** stay detached across resumes, compactions, `Stop`, and non-ticket branch/worktree moves. Moving a detached session onto a brand-new ticket-key branch (whose task differs from the task it detached from) starts a non-retroactive segment; returning to the task it detached from keeps it detached.

### 3. Auto-detach on `main` / ignored branches for `in review` and `done` tasks

- On `UserPromptSubmit`, when a tasked session has moved onto an ignored branch (`config.BranchIgnored` / `[resolve] ignore_branches`, excluding detached `HEAD`) and the current task's derived state is `in review` or `done` ([ADR 0027](0027-derived-task-state.md)), Skein updates `thread.seen`, writes `segment.detached`, clears the cached live task, and injects a concise 1-line hook notice:
  ```
  [skein] Detached from "<title>" (<shortID>, <state>) on <branch> (session:<id>)
  ```
- Tasks whose derived state is `active` (rebases, pulls, draft PRs) and checkouts on detached `HEAD` keep the current task.
- When the move to `main` happens during a turn (before `Stop`), the `Stop` worker keeps the current task for that finishing turn and leaves `resolved_branch` unadvanced so the next `UserPromptSubmit` performs the auto-detach and delivers the notice.

### 4. Provenance in hook context, MCP `detach`, and optional `/skein` skill

- Hook context (`SessionContext` / `SwitchContext`) appends resolution provenance (`via ticket <KEY>`, `via branch <name>`, `via worktree <name>`) and adds a conservative one-line detach hint on weak `via branch` bindings (`if this session is unrelated, call skein detach`), without instructing agents to switch tasks unprompted.
- `skein mcp` adds an idempotent `detach` tool (backed by `task.Service.DetachThread`), taking `session` (and optional `harness`).
- An optional `/skein` skill is shipped at `skills/skein/SKILL.md` (embedded in the binary) with `skein skill install|uninstall|status`, supporting `/skein switch`, `/skein new`, `/skein off`, and `/skein find`.

## Consequences

- Steady-state `UserPromptSubmit` remains sub-10 ms with zero SQLite opens and zero `git` subprocesses.
- No new event type or SQLite schema version bump is required; existing `thread.seen`, `segment.started` (`retroactive`, `via`), and `segment.detached` events carry all transitions. Because auto-detach writes `segment.detached`, after an auto-detach only a new ticket-key branch or an explicit switch/start re-attaches the session.
- Engine packages remain pure Go (`CGO_ENABLED=0`) with zero UI dependencies.
