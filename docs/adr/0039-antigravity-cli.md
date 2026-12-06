# ADR 0039: Full Antigravity CLI (agy) support

- Status: accepted
- Date: 2026-12-06

## Context

Work done in Google's Antigravity CLI (`agy`) needs the same end-to-end support in skein as Claude Code ([ADR 0012](0012-claude-code-transcripts.md), [ADR 0017](0017-claude-code-live-capture.md)) and Codex ([ADR 0013](0013-codex-rollouts.md), [ADR 0018](0018-codex-live-capture.md)), including the capabilities introduced in [ADR 0033](0033-unified-search-and-resume.md)–[ADR 0038](0038-backdated-segment-splits-branch-backfill-and-pr-head-anchors.md): local prompt indexing, live session tracking (`skein ps`, `skein statusline`, `skein log`), mid-session worktree and branch following, `/skein` skill installation, safe resume commands, three-bucket cost reconciliation, and turn-level segment splits.

### What agy leaves on disk

- `~/.gemini/antigravity-cli` is the CLI's app data directory; Antigravity IDE (`antigravity-ide`) and desktop app (`antigravity`) use sibling directories and are out of scope.
- `brain/<conversation id>/.system_generated/logs/transcript_full.jsonl` (falling back to `transcript.jsonl`) stores one JSON step per line (`step_index`, `source`, `type`, `status`, `created_at`, `content`, plus `model`, `input_tokens`, `cache_read_tokens`, `output_tokens`, `tool_calls` on `PLANNER_RESPONSE`). `input_tokens` excludes cache reads and `output_tokens` includes thinking tokens.
- User prompts in `USER_INPUT` (`source: "USER_EXPLICIT"`) wrap the typed request in `<USER_REQUEST>…</USER_REQUEST>` followed by `<ADDITIONAL_METADATA>`.
- `conversation_summaries.db` (SQLite, opened read-only with `mode=ro&_pragma=busy_timeout(2000)`) holds `workspace_uris`, `parent_conversation_id` (or the older `conversation_parents` table), `title`, and `raw_summary` (an unpublished protobuf whose field 7 is creation time and field 9 holds workspace URI, repository origin URL, and branch). `history.jsonl` serves as a workspace fallback.

### agy's hooks and skills

- Hooks live in `~/.gemini/config/hooks.json` (user scope) and `.agents/hooks.json` (project scope; no local scope), keyed by hook name (`{"skein": {"SessionStart": [...], "PreInvocation": [...], "Stop": [...]}}`).
- Antigravity CLI supports `SessionStart`, `PreToolUse`, `PostToolUse`, `PreInvocation`, `PostInvocation`, and `Stop` — there is no `SessionEnd` or `Notification` event.
- Inputs are camelCase JSON on stdin (`conversationId`, `transcriptPath`, `cwd`, `workspacePaths`, `hookEventName`, `lastUserInput`, `invocationNum`).
- `SessionStart` and `PreInvocation` accept `{"injectSteps": [{"systemMessage": {"systemMessage": "..."}}]}` on stdout; writing nothing leaves execution untouched. `Stop` writes nothing (its `reason` is only read when `"decision": "continue"` restarts the loop).
- agy flushes the transcript after the `Stop` hook exits.
- Skills live in `~/.gemini/config/skills/<name>/SKILL.md` (user scope) and `.agents/skills/<name>/SKILL.md` (project scope).

## Decision

- **Harness `agy`:** registered in `docs/spec/events.md` and `event.Harnesses()`, used everywhere harnesses are enumerated (`task.Service.SessionThreads`, `ResolveThread`, `resolve.Recorder`, MCP tools, CLI flags).
- **Scan source `agy` (`internal/scanner/agy`):**
  - Lists `brain/<id>/.system_generated/logs/transcript_full.jsonl` (else `transcript.jsonl`) directly using `scanner.ParseGroups`, grouping subagents under their root `parent_conversation_id` (or `conversation_parents`).
  - Reads `cwd`, `branch` (excluding `"HEAD"`), `repo` (via `gitrepo.NormalizeRemote`), `title`, and creation time from `conversation_summaries.db` (read-only, hand-decoded protobuf wire format, never failing a scan on missing/NULL/corrupt DB) with `history.jsonl` workspace fallback. Unplaced or unreadable-DB sessions return `scanner.ErrNotYet` so they stay out of the scan cache and are re-read on the next scan.
  - Records per-model `UsagePoint`s (deduplicated per `step_index` once tokens appear; no cache writes or `cost_usd`), main-thread turn runtime, `Digest` (with redacted `Prompts` via `AddPrompt` for `skein find` local prompt search), and `Turns` (`Number`, `At`, redacted `Prompt`, and `Branch` for `skein thread turns` and `skein thread split`).
  - `ParseTranscript` provides a lenient parse for inbox triage when `conversation_summaries.db` is unreadable.
- **Gemini thinking-level pricing:** `pricing.Candidates` strips agy's trailing `-minimal`, `-low`, `-medium`, or `-high` suffix only for `gemini-*` models, after date stripping, so `gemini-4-neon-medium` prices as `gemini-4-neon` without affecting other vendors' models (e.g. `gpt-5.1-codex-max`).
- **Resume command:** `cd '<cwd>' && agy --conversation <session>` in `internal/resume`, offered in `skein find`, `skein log`, `resume_thread` MCP tool, and `skein ps --all` for ended sessions only (never while live).
- **Hooks (`hooks.Agy`) and live sessions:**
  - `skein hooks install/uninstall/status` manages the `"skein"` entry in `~/.gemini/config/hooks.json` or `.agents/hooks.json` with `SessionStart`, `PreInvocation`, and `Stop` (10s timeout), preserving `"enabled"` (warning when `false`) and any user handlers.
  - `SessionStart` resolves and records the thread, writes live runtime state (`waiting`), and outputs `injectSteps`.
  - `PreInvocation` with `invocationNum == 0` (or absent) normalizes to `EventPrompt` (unwrapping `<USER_REQUEST>`), updates live state (`working`, `LastPrompt`, `cwd`/`.git/HEAD`) with zero SQLite opens on the fast path, and participates in mid-session worktree/branch following and auto-detach ([ADR 0037](0037-mid-session-worktree-branch-follow-and-skill.md)), returning notices in `injectSteps`. Subsequent calls in the same turn (`invocationNum > 0`) normalize to `EventHeartbeat`, refreshing `StateWorking` and `UpdatedAt` in `internal/live` with zero SQLite opens so multi-step turns longer than 30s stay `working`.
  - `Stop` updates live state to `waiting` and spawns the detached worker, which waits 3 seconds (`settle`) for agy to flush the transcript before running `followStopMove` and `RecordUsage`. Because agy has no `SessionEnd` hook, live state transitions to `ended` automatically once the ancestor `agy` PID exits (`live.IsAlive`).
- **Statusline, git hooks & skill:**
  - `skein statusline` and `skein hook git commit-msg` also check `AGY_CONVERSATION_ID` (and `statusline` accepts camelCase `conversationId` in piped JSON), and `skein statusline --summary` includes live `agy` sessions.
  - `skein skill install/uninstall/status` supports `agy` at `~/.gemini/config/skills/skein/SKILL.md` (user) and `.agents/skills/skein/SKILL.md` (project).

## Consequences

- Antigravity CLI conversations have full parity across `skein scan`, hooks, `skein ps`, `skein statusline`, `skein find` (including local prompt search), `skein log`, `skein cost` (three buckets with Gemini thinking-level pricing), `skein inbox`, `skein thread turns/split/detach/move`, `/skein` skill, and MCP tools.
- Opening `conversation_summaries.db` with `mode=ro` on a WAL database when agy is not running may create `-wal`/`-shm` sidecar files, matching agy's own next open.
- Because `conversation_summaries.db` and `raw_summary` are unpublished upstream formats, a future upstream schema change requires a parser update and a `ParserVersion` bump.
- Antigravity IDE and desktop app conversations remain out of scope.
