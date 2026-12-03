# ADR 0032: Antigravity CLI conversations and hooks

- Status: accepted
- Date: 2026-12-02

## Context

Work done in Google's Antigravity CLI (`agy`) was invisible to skein: not scanned, no task context at session start, no attribution, no resume command. skein already reads Claude Code ([ADR 0012](0012-claude-code-transcripts.md), [ADR 0017](0017-claude-code-live-capture.md)) and Codex ([ADR 0013](0013-codex-rollouts.md), [ADR 0018](0018-codex-live-capture.md)); agy is the third harness.

### What agy leaves on disk

Checked against agy 1.5.21, installed locally, on six real conversations, without running it (it needs an interactive Google login):

- `~/.gemini/antigravity-cli` is the CLI's app data directory; no variable moves it. The Antigravity IDE and app use sibling directories (`antigravity-ide`, `antigravity`).
- `brain/<conversation id>/.system_generated/logs/transcript_full.jsonl` is one JSON step per line: `step_index`, `source` (`USER_EXPLICIT`, `MODEL`, `SYSTEM`), `type` (`USER_INPUT`, `PLANNER_RESPONSE`, `GENERIC`, `SYSTEM_MESSAGE`, `ERROR_MESSAGE`), `status`, `created_at` (RFC 3339, whole seconds), `content`. `transcript.jsonl` beside it holds the same steps with tool arguments JSON-encoded twice. `logs/chunks/` splits the same bytes into 100 KB pieces.
- A `PLANNER_RESPONSE` is one model call: `model` (`gemini-4-neon-medium`, the thinking level appended), `input_tokens`, `cache_read_tokens`, `output_tokens`, `content` (the visible answer, often null), `thinking`, `tool_calls` (`name`, `args`). Its tokens equal the per-call usage in agy's protobuf databases (`conversations/<id>.db`, `gen_metadata`): `input_tokens` excludes cache reads, and `output_tokens` includes thinking. Summed over a conversation they match agy's own totals, apart from calls the databases had not recorded yet.
- A `USER_INPUT` the user typed wraps the prompt in `<USER_REQUEST>`, followed by `<ADDITIONAL_METADATA>` agy adds.
- The transcript says nothing about where the conversation ran. `conversation_summaries.db`, a SQLite database in the app data directory, has a row per conversation with `workspace_uris` (JSON list of `file://` URIs), `parent_conversation_id`, `title`, and `raw_summary`, an unpublished protocol buffer. Its field 9 is the workspace as of the conversation, `{1: URI, 2: repository root URI, 3: {1: owner/name, 2: origin URL}, 4: branch}`, and field 7 the creation time `{1: seconds, 2: nanos}`. The branch recorded differs from the repository's current one for an older conversation, so it is the conversation's, as Codex's `session_meta.git` is. `history.jsonl` lists prompts with their `workspace` and, after the first, `conversationId`.

### agy's hooks

From agy's hooks documentation (antigravity.google/docs/hooks), cross-checked with the integrations of Entire (`entireio/cli`) and Symposium, which run them:

- Hooks live in `~/.gemini/config/hooks.json` (shared by the CLI, IDE and app) and a project's `.agents/hooks.json`. Both apply. The file maps a hook name to `{"enabled"?, "<Event>": [...]}`. `SessionStart`, `PreInvocation`, `PostInvocation` and `Stop` take a list of handlers, `{"type": "command", "command", "timeout"}` (seconds, 30 by default). The tool events wrap handlers in matcher groups.
- Input is camelCase JSON on stdin: `conversationId`, `transcriptPath`, `cwd` (empty without a workspace), `workspacePaths`, `artifactDirectoryPath`, `modelName`, `lastUserInput`, `hookEventName`. `PreInvocation` adds `invocationNum`, which restarts at 0 each turn, and `initialNumSteps`; `Stop` adds `terminationReason`, `fullyIdle`, `executionNum`.
- `SessionStart` runs with the first turn of a new conversation, and never for a resumed one. `PreInvocation` runs before every model call. There is no prompt or session end event.
- `SessionStart` and `PreInvocation` may answer `{"injectSteps": [{"systemMessage": {"systemMessage": "..."}}]}`, which stays in the conversation's history. Writing nothing changes nothing; exit codes are ignored. `Stop`'s `reason` reaches the model only with `"decision": "continue"`, which restarts the agent.
- agy writes the transcript after the `Stop` hook has run.

**Not verified:** no hook was run here. Which of `transcript.jsonl` and `transcript_full.jsonl` `transcriptPath` names differs between the sources; both are handled. No subagent conversation was on disk, so subagent grouping follows `parent_conversation_id` as the schema describes it.

## Decision

- **Harness `agy`,** after the binary, registered in `docs/spec/events.md`. `event.Harnesses()` lists the registered harnesses, so error messages and lookups no longer name two.
- **Scan source `agy`** (`internal/scanner/agy`) over `~/.gemini/antigravity-cli/brain`:
  - It reads `transcript_full.jsonl`, else `transcript.jsonl`, of each conversation directory, listing them directly rather than walking each conversation's scratch files. `scanner.ParseGroups` is `WalkGroups` for sources that find their files themselves.
  - **Where it ran** comes from `conversation_summaries.db`, opened with `mode=ro` through the pure-Go driver the index already uses (no write to agy's tables; SQLite still needs the WAL's shared memory index, so when agy is not running the open creates the `-wal` and `-shm` files beside the database, as agy's own next open would): `cwd` from `raw_summary` field 9 (else `workspace_uris`), `branch` (not `HEAD`), `repo` from the origin URL through `gitrepo.NormalizeRemote`. `raw_summary` is decoded with a hand-written reader of the protocol buffer wire format that stops at anything malformed, so no protobuf dependency is added. A conversation the database lacks takes its `cwd` from the first workspace `history.jsonl` gives it, with no branch or repo. Without an absolute `cwd` it is not reported, as Codex rollouts without one are not, and, while the database lacks the conversation, its transcripts stay out of the scan cache (`scanner.ErrNotYet`), so the next scan reads it again once agy has recorded where it runs; one the database has without a workspace is cached as it is. agy's database and history never fail a scan: missing or in a shape skein does not read (NULL columns, no parent column), they add what they can. When the database exists but cannot be read (locked past the timeout, corrupt, a new schema), a scan reports what the history gives but leaves the transcripts uncached, to read them again, and the hook worker records nothing, leaving the session to a later worker or scan rather than caching it without its branch and subagents.
  - **Subagents** belong to the conversation up their `parent_conversation_id` (or the older `conversation_parents` table); a session's transcripts are parsed together when any changed.
  - **Usage:** one point per `PLANNER_RESPONSE`, once per `step_index` in a transcript, on its `model`: `input = input_tokens`, `cache_read = cache_read_tokens`, `output = output_tokens`. No cache writes, no `cost_usd`: agy reports none, so cost is estimated at read time.
  - **Runtime:** a turn runs from a prompt the user typed to the last step before the next one, on the model of its last response. Subagents add none. `started_at` is the earliest step, else the database's creation time.
  - **Digest:** the first `<USER_REQUEST>`, the number of prompts typed, the visible answers, and the files `write_file` and `edit_file` touched; the title from the database when set.
- **Prices:** `pricing.Candidates` also tries a Gemini model without the thinking level agy appends (`-minimal`, `-low`, `-medium`, `-high`), last, so `gemini-4-neon-medium` is priced as `gemini-4-neon`. It is limited to `gemini-` models: elsewhere such suffixes name models of their own (`gpt-5.1-codex-max`).
- **Hooks (`hooks.Agy`):**
  - Install writes the `skein` entry of the user's `hooks.json` (or the project's `.agents/hooks.json`; agy has no local scope) with `SessionStart`, `PreInvocation` and `Stop`, each `skein hook agy <event>` with a 10 second timeout. It keeps the entry's `enabled` and warns when it is `false`, and keeps any handler of the user's in the entry. skein's commands found under other entries are removed, so the file holds them once, and uninstall removes them all, then only the events and entries left empty.
  - `SessionStart` is session start. The first `PreInvocation` of a turn (`invocationNum` 0) is the prompt, its `lastUserInput` unwrapped from `<USER_REQUEST>`; later ones decode to no event, so they return without opening anything. `Stop` hands the transcript to the detached worker, which waits 3 seconds before reading it, since agy writes it after the hook, and finds it by conversation id when the input names none. `cwd` falls back to the first workspace path.
  - Context goes out as a system message in `injectSteps`; anything else writes nothing. agy is not nudged to attach: it would only show the nudge by restarting the agent.
- **Resume:** `cd '<cwd>' && agy --conversation <id>`.

## Consequences

- agy conversations get threads, per-model usage, runtime, cost estimates, summaries, triage and resume like the other harnesses, from `skein scan` and from hooks.
- skein reads a database agy owns and a protocol buffer whose schema is unpublished. A change to either loses the `cwd`, branch or repo of conversations: the scan then reports them only when `history.jsonl` names their workspace, and a parser change bumps `ParserVersion`. Transcripts alone still give usage.
- With no session end, the final summary comes from the last stop, debounced, or from `skein scan` once the conversation is idle.
- A resumed conversation fires no `SessionStart`: it is recorded by its next stop's worker, without task context injected.
- Turns waiting on agy's background tasks count the wait as runtime, since the task's report arrives as a step of the turn.
- Conversations of the Antigravity IDE and app, which keep brains of their own, are not read.
- No environment variable is known to name the conversation in the commands agy runs, so the git hooks ([ADR 0022](0022-git-hooks.md)) resolve an agy commit's task by its branch, or by `SKEIN_SESSION` and `SKEIN_HARNESS=agy` when set.
