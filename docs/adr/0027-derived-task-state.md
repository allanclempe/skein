# ADR 0027: Task state derived from pull requests and lifecycle events

- Status: accepted
- Date: 2026-12-01

## Context

A task is open or closed only when someone runs `skein close` / `skein reopen`. What actually happened to the work, a pull request opened for review or merged, is already in the log as `pr.linked` and `pr.refreshed`, but `pr.refreshed` carried no draft flag or title, and nothing turned it into a status people can read. The status must come from the log alone, so every synced device computes the same answer offline, without a tracker or forge integration.

## Decision

- **`pr.refreshed` gains `draft?` and `title?`.** `state` is `open`, `merged` or `closed` (closed unmerged), checked on write; `draft: true` is allowed only with `open`. The fold keeps one row per pull request, keyed by `(provider, repo, number)`, with per-field last writer wins by `hlc`: `state` and `draft` are one field (a draft is a kind of open pull request, and an omitted `draft` means not a draft, so a pull request marked ready for review loses the flag), `title` is its own field and an omitted title leaves it. Out-of-order refreshes from several devices converge. The index schema version is bumped, so existing indexes rebuild from the log.
- **A pull request's status** is `draft` for an open draft, else its `state` (`open`, `merged`, `closed`); empty until refreshed.
- **One pure function decides a task's status**, `index.DeriveTaskState`, from the task's closed flag, the statuses of its actively linked pull requests with the `hlc` that set each, its latest `task.reopened` and its latest non-retroactive `segment.started`:
  1. closed (`task.closed` latest) → `done`;
  2. any `open` pull request → `in review`;
  3. at least one `merged`, none `open` or `draft`, and no `task.reopened` or `segment.started` after the latest merge (the `hlc` of the `pr.refreshed` that set `merged`) → `done`;
  4. otherwise `active`. Drafts, closed-unmerged pull requests, and linked pull requests never refreshed leave a task `active`.
- **Derived, never written.** `done` never writes `task.closed`; the status is computed on every read from SQLite, and reads never touch the network. Because it is a function of the fold, a newer `segment.started` (a stacked pull request, follow-up work) flips a merged task back to `active` on every device with no event written for it.
- **Retroactive segments do not count as new work.** `segment.started` with `retroactive: true` (inbox triage, [ADR 0023](0023-inbox-triage.md)) attaches threads that already ran; attaching them after a merge leaves the task `done`.
- **Display and queries only; resolution is unchanged.** The resolver ([ADR 0009](0009-task-resolution.md)) and every "open task" check still go by `task.closed` / `task.reopened` alone. A merged task stays open, so sessions on its branch keep resolving to it and a follow-up session on it flips it back to `active`; closing it remains a person's decision.
- **Surfaces.** `skein list` shows a `STATUS` column next to `STATE` and filters with `--state active|in-review|done` (which includes closed tasks unless `--closed` is given, since a closed task is `done`); `skein show` prints `Status:` and each pull request's status and title. The JSON of `list`, `show` and the MCP `find_tasks` / `show_task` tools carry the task's `status` and each pull request's `state`, `draft`, `title` and `status`. The MCP `find_tasks` filter `status` keeps its meaning (`open`, `closed`, `all`); it has no derived-state filter yet.

## Consequences

- Task status is deterministic and identical across devices given the same events, and costs nothing to keep: no new event type and no write on read.
- Nothing writes `pr.refreshed` yet; until a forge integration or a manual command does, tasks are `in review` or `done` only from events another tool or device wrote. Writers write it only when what they report changed, so a repeated `merged` refresh does not move the merge point past later work.
- A merged task that nobody closes stays in `skein list` (as `done`) and in resolution; `skein list --state active` hides it.
