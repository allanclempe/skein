# ADR 0033: Unified search, local prompt indexing, resume commands, and ignore-branch globs

- Status: accepted
- Date: 2026-12-06

## Context

`Index.Search` ([ADR 0006](0006-full-text-search.md)) already searches both `tasks_fts` and unattached threads in `threads_fts`, but `task.Service.List` discarded thread hits because `skein list` lists tasks only. Unattached sessions — quick fixes, investigations, or work started on `main` or a working branch — were therefore invisible until reviewed in `skein inbox` ([ADR 0023](0023-inbox-triage.md)), even though developers mainly want a fast way to find and jump back into a session without creating tasks behind the scenes.

In addition:
- Resume shell commands lived only inside `internal/mcpserver/resume.go` ([ADR 0019](0019-mcp-server.md)) and were not shown by CLI commands such as `skein show`.
- Searching only handoff summaries misses exact phrases a developer remembers typing mid-session.
- `[resolve] ignore_branches` matched only exact branch names, making it awkward to ignore families of personal working branches such as `wip*` or `*/working`.

This ADR covers the pure-Go engine and CLI contracts first (with `--json`), keeping them free of UI dependencies so a future interactive Mission Control TUI can build directly on top of them, as [ADR 0031](0031-inbox-tui.md) built on [ADR 0023](0023-inbox-triage.md).

## Decision

- **No event-log changes.** Every new capability uses existing folded events plus device-local index tables (`thread_local` and a derived `prompts_fts`), keeping `docs/spec/events.md` at v0.1 and never writing user prompts to git-synced events.
- **Shared resume package (`internal/resume`).** Extract `Command`, `LocalCommand` and `ShellQuote` from `internal/mcpserver` into `internal/resume`. `task.Thread` now carries `Title`, `Local` and `ResumeCommand` (computed at read time when `device == store.Device()` and `cwd != ""`). `skein show` prints each local thread's `resume:` command while keeping thread header columns aligned.
- **Computed thread titles (`task.ThreadTitle`).** Computed at read time without adding a new noun or event: harness title from `thread_local.title` (Claude `customTitle`/`aiTitle`), else the first sentence or clause of `summary.written` (stripping trailing ` · files: ...`), else the first redacted typed prompt, else a non-ignored branch name, else `Work in <dir>`.
- **Local redacted prompt index (`thread_local` + `prompts_fts`).**
  - `scanner.Digest` records distinct consecutive typed user prompts (`Prompts`, capped at 64 prompts of at most 500 runes each, preserving index 0 plus the newest prompts in long sessions). `claude.ParserVersion` and `codex.ParserVersion` bump to 3 so the next `skein scan` populates local metadata once without emitting duplicate events.
  - `scanner.BuildThreadLocal` redacts harness titles and prompts through `internal/redact` and collapses whitespace before writing to `thread_local (..., title, prompts_json, source_path)`. Hook workers (`internal/hooks`), `skein scan` (`internal/scanner`), and `skein inbox` (`internal/inbox`) share this builder.
  - `prompts_fts (harness UNINDEXED, session UNINDEXED, title, prompts)` is a local FTS5 table derived from `thread_local` and keyed by `thread_local.rowid` for O(log N) updates (weighted 5.0 for title, 1.0 for prompts, using ADR 0006's safe `matchExpr`). Because `thread_local` stays the sole `localTables` entry, `resetSchema` and local schema migrations drop/create and repopulate `prompts_fts` from `thread_local` inside the transaction, avoiding FTS5 shadow-table fragility across `skein reindex`. `Index.Open` verifies local schema readiness read-only before taking a write transaction.
  - **Opt-out and pruning.** `[index] index_prompts` defaults to `true`. When `false`, prompts are neither stored nor queried, and `skein scan` clears any previously stored prompts (`ClearAllPrompts`). When `true`, `skein scan` clears prompts for any thread whose `source_path` transcript file no longer exists on disk (`PruneDeletedPrompts`), so local search never outlives a deleted transcript.
- **Unified search engine (`task.Service.Search`) and `skein find`.**
  - Searches `tasks_fts`, `threads_fts` and `prompts_fts` together (or browses recent work newest-first when no query is given), merging raw weighted BM25 scores consistently with [ADR 0006](0006-full-text-search.md) (task title 10, ticket/harness title 5, summary/prompt 1). Per-table IDF differences (N tasks vs M threads) are an accepted tradeoff to preserve that surface hierarchy rather than flattening it with per-source normalization; explicit surface-tier ranking can replace it later if real indexes skew noticeably.
  - Default scope (`all`) returns ranked `task` hits (rolling prompt/title matches on attached threads up into their task and promoting matched threads first with a `matched_prompt` snippet) alongside unattached `thread` hits — zero duplicates.
  - `--threads` (`-t`) returns every matching thread flat (attached and unattached, including threads on closed tasks and ticket-key matches like `BLA-733`) with its parent task badge, computed title, cost, matched prompt snippet, and resume command. `--tasks`, `--unattached` (`-u`), `--all`, `--closed`, `--dismissed`, `--harness`, `--repo`, `--branch` (exact or glob), `-n/--limit`, and `--json` filter and format results.
  - `task.Service.List` with `-q` (used by `skein list -q` and MCP `find_tasks`) also includes tasks matched via their threads' local prompts.
- **Glob support in `[resolve] ignore_branches` (`config.MatchBranch`).** Patterns match `/`-separated segments with `path.Match` (`*`, `?`, `[...]`), plus full `**` segments (leading/interior matching zero or more segments, trailing `/**` matching one or more segments, bare `**` matching any non-empty branch). Patterns are validated on config load and used consistently by `internal/resolve`, `internal/inbox`, and `internal/task`.

## Consequences

- Ad-hoc sessions left untasked remain immediately findable by title, summary, or what the developer asked, and resumable with one copy-paste command — without creating throwaway tasks.
- `skein find --json` and `skein find --threads --json` provide stable, pure-Go read contracts for a future Mission Control TUI without coupling UI code into `internal/task` or `internal/index`.
- `index.db` holds redacted local prompts by default (matching transcripts already on disk); `index.db` stays local and unsynced, and users who want zero prompt retention can set `[index] index_prompts = false`.
- Remote threads degrade cleanly to their synced handoff summary, branch, and working directory, with `local: false` and no resume command.
