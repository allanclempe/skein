# ADR 0007: Task commands and short ids

- Status: accepted
- Date: 2026-12-01

## Context

Tasks are skein's primary unit. People create, find, inspect, rename, close and reopen them from the CLI, and hooks, task resolution and the MCP server will do the same. A task's id is a 26-character ULID ([spec](../spec/events.md)): right for events and sync, too long to type. Every surface needs the same rules for writing task events and for turning what a person typed into a task.

## Decision

- **One task service** (`internal/task`) for every surface: `Create`, `List`, `Show`, `Rename`, `Close`, `Reopen` and `Resolve`. It writes only through the store's locked `Append` (stamped after the persisted HLC watermark, so safe across processes) and then syncs the index (write-through), so a change shows up in the next query of any process. Reads sync the index first, so they see what other processes and devices appended.
- **Bare verbs act on tasks:** `skein new` (alias `create`), `list` (`ls`), `show`, `rename`, `close`, `reopen`, flat on the root. Other nouns get their own command with verbs below it; `thread` and `inbox` are reserved for them.
- **Short id:** the last 8 characters of the ULID, lowercased, with no prefix (`1v6r4xna`, like a git short SHA). They come from the ULID's random part, so two tasks rarely share them; when they do, each colliding short id is widened one character at a time until no other task ends with it. Short ids are computed at read time over every task in the index and never stored; events and `--json` carry the full id (`id`) next to it (`short_id`).
- **Resolving an id:** a full ULID, or a suffix of at least 4 characters, in either case. A suffix that several tasks end with is an error that lists them, never a guess.
- **Idempotent changes:** `close` on a closed task, `reopen` on an open one and `rename` to the current title write nothing and succeed; `--json` reports `changed`.
- **`list`** shows open tasks, newest first; `--all` adds closed ones, `--closed` shows only them, `--ticket` keeps tasks linked to a ticket key (`BLA-733`, or `linear:BLA-733` for one tracker), `-q` runs the index's full-text search ([ADR 0006](0006-full-text-search.md)) and orders by relevance, `--limit` caps the count.
- **Output:** aligned columns (`text/tabwriter`) for people, `--json` for scripts and agents. A value skein does not have prints as `—`.
- **Cost in `show`:** tokens, runtime and harness-reported `cost_usd` per model and in total, from the index. A cost with usage lacking one is marked `+` (the real cost is higher) and flagged `partial` in JSON. Read-time estimates from a price table plug in through `task.Estimator`, which prices only models without a reported cost; it is unset until a price table exists. Estimates are never written into events. Superseded by [ADR 0015](0015-cost-at-read-time.md), which prices usage row by row and marks estimates `~` and unknown cost `?`.

## Consequences

- Hooks and the MCP server reuse the service and get the same id rules and event writes as the CLI.
- A short id can grow when a later task collides with it; a suffix typed earlier then still resolves as long as it is unique, and the full id never changes.
- Every read syncs the index first. Sync is incremental, so this costs one ref listing when nothing changed.
