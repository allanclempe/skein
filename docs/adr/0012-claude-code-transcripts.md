# ADR 0012: Claude Code transcripts

- Status: accepted
- Date: 2026-12-01

## Context

Claude Code writes one JSONL transcript per session under `$CLAUDE_CONFIG_DIR/projects/<encoded cwd>/<session>.jsonl` (default `~/.claude/projects`). The `claude` scan source ([ADR 0011](0011-transcript-scanner.md)) turns it into a thread and per-model usage, and live hooks (SKE-25) need the same parse for one transcript. The format makes naive counting wrong:

- An API call is written as one `assistant` record per content block, each repeating the call's `message.usage`, and earlier blocks can carry partial usage: summing records overcounts 2x to 6x.
- Subagents write their own files, `<session>/subagents/agent-*.jsonl` (older versions: `agent-*.jsonl` beside the transcript), with the parent's `sessionId`.
- A forked or resumed session starts with copies of the original session's records, under the original `sessionId`.
- Compaction (`system` `compact_boundary`, then an `isCompactSummary` user record) may copy earlier records again.
- `cost-state` records snapshot the harness's own cumulative cost per model, without a timestamp; calls after the last snapshot are not in it.
- Lines can be many megabytes (tool results, images); the last line of a live transcript can be half written.

## Decision

- **Grouped files.** A session is its transcript plus its agent files; the scanner's `WalkGroups` parses them together when any of them changed, so a report is always the whole session. A legacy `agent-*.jsonl` joins the session its first `sessionId` names. `ParseSession(ctx, transcriptPath)` parses the same group for hooks.
- **Streaming.** Lines are read with `bufio.Reader.ReadBytes('\n')` (no line limit) and decoded into a struct holding only metadata and usage; content is skipped, except whether a user record carries a `tool_result`. A line that is not JSON (a truncated tail) is skipped.
- **One usage point per call.** `assistant` records are deduplicated by `message.id`, else `requestId`, else `uuid`, across the session's files; the last record wins. Records without a model or with `<synthetic>` count nothing. `input`, `output`, `cache_read`, `cache_write` come from `input_tokens`, `output_tokens`, `cache_read_input_tokens`, `cache_creation_input_tokens`, and `cache_write_1h` from `cache_creation.ephemeral_1h_input_tokens` when present.
- **Forks and ghosts.** Records whose `sessionId` is not the file's session (the transcript's name, or the parent's for agent files) are dropped. A session without `user` or `assistant` records, an absolute `cwd` or a timestamp is not reported.
- **Thread facts from records.** `started_at` is the earliest kept timestamp; `cwd` is the latest non-empty `cwd` of the main transcript (of the agent files when it has none), never decoded from directory names; `branch` is the latest non-empty `gitBranch` other than `HEAD`, the same way.
- **Runtime.** A turn is a prompt (a `user` record that is not a tool result, `isMeta` or compaction summary) and the calls up to the next one, in the main transcript. Its runtime is its `system` `turn_duration` `durationMs` when present, else the span from the prompt to its last call, and is added to that last call, so to its model. Subagent calls roll into the parent's models and add no runtime: they run within the parent's turn.
- **Harness cost only when current.** The latest `cost-state` of the main transcript gives `cost_usd` for a model only when `hasUnknownModelCost` is false and no call of that model follows it (in the transcript, or in an agent file with a later timestamp than the snapshot's last preceding record). The model's cost then sits on its last call, so with segments it counts toward the segment of the model's latest call. Otherwise the cost is left out and estimated at read time.
- Standard library only.

## Consequences

- A session's totals equal the sum over its distinct API calls, whatever the block, fork, compaction or subagent layout.
- A growing subagent re-parses its whole session. Fine at today's sizes, as in ADR 0011.
- `cost-state` covers calls the transcript does not show (side calls such as titles), so its tokens can exceed the transcript's; skein keeps the transcript's tokens and the harness's cost. A model with cost but no call in the transcript gets no usage report.
- With several segments, the harness cost of a model lands in its latest one; per-segment costs need estimates.
- A change in Claude Code's format means a parser change and a new `ParserVersion`, which re-parses every transcript.
