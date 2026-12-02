# ADR 0024: A one-time nudge to attach a substantial unattached session

- Status: accepted
- Date: 2026-12-01

## Context

`skein inbox` ([ADR 0023](0023-inbox-triage.md)) triages unattached threads in batches, but only when someone opens it. Until then a long, expensive session on `main` stays unattached for days, and by the time it is reviewed the developer may no longer remember which task it was for. Most unattached sessions are quick questions that should stay that way. The hooks of [ADR 0017](0017-claude-code-live-capture.md) and [ADR 0018](0018-codex-live-capture.md) already run on every `Stop`, but that path must stay fast: the hook returns at once and leaves the transcript to a detached worker.

## Decision

- **One non-blocking message on `Stop`.** The `Stop` handler (`Capture.Stop`, `internal/hooks/nudge.go`) first runs `Capture.Nudge`, then starts the detached worker as before. The nudge answers Claude Code with `{"systemMessage": "<line>"}`, which Claude Code shows the user. It never answers `decision: "block"`: blocking would start another model turn, cost tokens and hold the session up. It never writes to `/dev/tty` or prompts. A failed nudge is logged to `hook.log` and the worker still starts; a failed spawn still delivers the message.
- **When.** All of these must hold:
  - the harness is known to show the message (see Codex below);
  - the thread is unattached as triage sees it: seen, not dismissed (`thread.dismissed`), and with no segment at all (`Index.UnattachedThread`);
  - it was never asked before: `thread_local.attach_prompted_at` is NULL;
  - its unclaimed cost reaches `[inbox] prompt_min_cost_usd` (default `0.25`), **or** its typed prompts reach `[inbox] prompt_min_turns` (default `4`).

  Cost is priced at read time ([ADR 0015](0015-cost-at-read-time.md)) from the thread's own usage rows (`task.Service.UnclaimedThreadSpend`), leniently as every hook prices: a broken price table falls back to the built-in snapshot, and usage nothing prices does not count toward the threshold. Turns are `thread_local.turn_count`.
- **What it says.** One line: `[skein] This session is on no task (~$0.42, 6 turns). Likely "Invoice export": skein inbox attach <session> 4xna` when an open task matches, else `… Attach it: skein inbox`. The match is `inbox.Service.MatchThread`: the thread alone against the open tasks, with ADR 0023's features and its 0.45 threshold. Text weights (IDF) are computed over the thread and the open tasks only, not every unattached thread, so a borderline match can differ from what `skein inbox` proposes for the thread's group. Nothing is attached: the user runs the command or not.
- **At most once per thread, even concurrently.** `Index.MarkAttachPrompted` sets `attach_prompted_at` with a single `INSERT … ON CONFLICT DO UPDATE … WHERE attach_prompted_at IS NULL` and reports whether it changed the row; only the `Stop` that set it answers. The mark is set right before answering, after the match. Resuming the session later does not ask again.
- **`attach_prompted_at` is local UI state, not an event.** It records that this device showed a message, not a fact about the work. It is never synced, and survives `skein reindex` with the rest of `thread_local` (ADR 0023); only deleting `index.db` lets a thread be asked again. Its threshold settings are configuration, validated by `internal/config` (cost a finite number, 0 or more; turns 1 or more), and their defaults are not written into `config.toml`.
- **Fast, and one turn behind.** The nudge runs on `Stop`'s synchronous path within `NudgeBudget`, 15 ms, opening the index without syncing it and without reading the transcript. Past the budget it gives up without marking anything, so a later `Stop` asks. Cost and turns are what the previous `Stop`'s worker recorded: the detached worker now also writes the turn count and edited files it parsed into `thread_local` (as `skein inbox` would read them, `PutThreadLocal` keeping the mark). The nudge therefore lags the session by one turn: the first `Stop` of a session never nudges, and a session crossing a threshold is asked on the following `Stop`. Measured with the built binary on a fresh data directory, a nudging `Stop` hook takes 14–20 ms for the whole process (start-up, config, opening the store, index and price table, and spawning the worker); the nudge itself under 1 ms once the index is open.
- **Codex degrades silently.** The contract recorded in ADR 0018 establishes that Codex's `Stop` output must be JSON when there is any, but not that Codex shows a `systemMessage` to the user; it was not exercised. Rather than guess, Codex is never nudged: no output, and its threads are not marked as asked, so enabling it later once verified asks them normally. `Codex.Encode` drops a system message.
- **Claude Code's `systemMessage`** is a documented common output field of its hooks, shown to the user. It was not checked end to end here (that needs a logged-in Claude Code); the tests use recorded synthetic payloads.

## Consequences

- A substantial session left on no task is pointed at its likely task once, while the developer still remembers it, and quick questions are never interrupted.
- The nudge never blocks or slows a session beyond its budget, and never acts on its own.
- A thread asked on one device can be asked again on another device that runs a session with the same id, which in practice does not happen; dismissing or attaching it stops it everywhere.
- Codex users see no nudge until Codex's rendering of `systemMessage` on `Stop` is verified.
