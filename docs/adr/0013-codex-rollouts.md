# ADR 0013: Codex rollouts

- Status: accepted
- Date: 2026-12-01

## Context

Codex CLI writes one JSONL rollout per thread under `$CODEX_HOME/sessions/YYYY/MM/DD/rollout-<time>-<id>.jsonl` (default `~/.codex`) and moves it to `$CODEX_HOME/archived_sessions/` when the thread is archived. The `codex` scan source ([ADR 0011](0011-transcript-scanner.md)) turns rollouts into threads and per-model usage, and live hooks (SKE-10) need the same parse for one rollout. Each line is `{timestamp, type, payload}`, and the format makes naive counting wrong:

- Usage follows OpenAI's semantics: `input_tokens` includes `cached_input_tokens`, `output_tokens` includes `reasoning_output_tokens`. skein's `input` is input not read from or written to the cache ([spec](../spec/events.md#usage)).
- Recent versions log every response twice: a `token_usage_record` (with `response_id`, `thread_id` and the response's `usage`) and an `event_msg` `token_count` tick (the thread's running `total_token_usage` and `last_token_usage`). Older versions log only ticks, which repeat (rate-limit updates with the same total, or `info: null`).
- The model is not on usage records: `turn_context` (and before it `world_state`) names the model of the turn, and `/model` switches it mid-session.
- Subagents are threads of their own, in rollouts of their own, whose `session_meta.source` is `{"subagent": {"thread_spawn": {"parent_thread_id": …}}}`; they can be spawned on a later day than their parent.
- Opening Codex without a prompt leaves a rollout holding only `session_meta`.
- `session_meta.payload.git` (`branch`, `repository_url`) is present only when the thread ran in a git repository.
- Codex also keeps SQLite databases (`state_5.sqlite`, `thread_history_1.sqlite`); their schema is internal and the rollouts carry everything skein needs.

## Decision

- **Rollouts only.** The source walks `**/rollout-*.jsonl` under both directories and never reads Codex's SQLite. Rollouts whose first record is not a `session_meta` (the pre-`session_meta` format) are left out.
- **Grouped by session.** A rollout's identity is its first record: the thread id (`payload.id`, else `session_id`), its `session_id`, and its parent thread. A subagent belongs to its parent's session, up to the thread no other spawned; that thread's session is its `session_id`, else its id. The session's rollouts are parsed together through `WalkGroups` when any of them changed. Since the first record never changes, each rollout's identity is kept in the scan cache as a cursor (`meta:<path>`), so unchanged rollouts are not opened.
- **One rollout per thread.** When two rollouts of a group hold the same thread (a copy left in `sessions/` beside its archived self), the largest is read, so a response counts once; archiving a rollout only changes `thread.seen.path`.
- **One usage point per response.** A `token_usage_record` is a response's usage; records are deduplicated by `response_id` across the session, and those whose `thread_id` names another thread (history copied from it) are dropped. Until a rollout has its first `token_usage_record`, `token_count` ticks count instead, as the difference between successive `total_token_usage` (a tick with `info: null` or an unchanged total adds nothing; when the total goes down, a reset, the tick's `last_token_usage` counts). Once records appear, ticks only move the running total: they log the same responses.
- **Normalised tokens.** `input = max(0, input_tokens - cached_input_tokens)`, `cache_read = cached_input_tokens`, `cache_write = cache_write_input_tokens`, `output = output_tokens`. No `cache_write_1h`, and no `cost_usd`: Codex reports none, so cost is estimated at read time.
- **Model.** Usage counts toward the model of the latest `turn_context` (else of the latest `world_state`) before it. Usage logged before any model is named counts toward the rollout's first model, else `unknown`.
- **Runtime.** A turn runs from `event_msg` `task_started` to `task_complete` (or `turn_aborted`, the next `task_started`, or the rollout's last record). Its runtime is `task_complete.duration_ms` when present, else that span, and counts toward the model the turn ended on. Subagents add no runtime: they run within their parent's turns.
- **Thread facts from the main rollout.** The main rollout is the thread the session is named after (else one no thread spawned). `started_at` is the earliest `session_meta.payload.timestamp` of the group; `cwd` is the main rollout's `session_meta.cwd` (a subagent's when it has none); `branch` is `git.branch` (not `HEAD`); `repo` is `git.repository_url` normalised by `gitrepo.NormalizeRemote`. Without `git`, both stay empty: skein does not run `git`, whose current state need not be the session's. `path` is the main rollout, left empty when only subagent rollouts are found.
- **Ghosts.** A session whose rollouts hold nothing but `session_meta`, or without an absolute `cwd` or a start time, is not reported.
- **`ParseSession(ctx, rolloutPath)`** parses the rollout's session for hooks, looking for its subagents among the rollouts of its directory and, in the dated layout, of later days in the same tree.
- Standard library only.

## Consequences

- A session's totals equal the sum over its distinct responses, in either logging format and across `/model` switches and subagents.
- A forked thread that copies another's `token_count` ticks or `task_complete` events, rather than its `token_usage_record`s, counts them again; current versions log records, which carry the thread id.
- Every rollout's first line is read once per path; a scan with `--full` reads them all again.
- `ParseSession` on a subagent's rollout does not find a parent of an earlier day, so its report holds only what it found; scans see the whole tree.
- A change in Codex's format means a parser change and a new `ParserVersion`, which re-parses every rollout.
