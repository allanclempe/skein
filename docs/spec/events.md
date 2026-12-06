# Event log spec (v0.2)

Every change to skein data is an immutable event. Current state is the fold of all events from all devices.

v0.2 extends v0.1 with segment provenance (`via?` on `segment.started`), `segment.detached`, and `segment.reassigned` ([ADR 0035](../adr/0035-branch-attribution-detach-reassign-and-cost-buckets.md)). The envelope version `v` stays `0`: v0.2 only adds types and optional fields, and readers are lenient (see [Reading and writing](#reading-and-writing)).

## Envelope

```json
{
  "v": 0,
  "id": "01JDXQ5V9K2M8T3R7N4P6W1ZBC",
  "hlc": "1764324131004.00003.laptop-7f3a",
  "device": "laptop-7f3a",
  "type": "ticket.linked",
  "task": "01JDW8H2C5E9QK7M3T1V6R4XNA",
  "data": { "provider": "linear", "key": "BLA-733" }
}
```

| Field | Meaning |
|---|---|
| `v` | envelope version, `0` |
| `id` | ULID, unique per event |
| `hlc` | hybrid logical clock, `<unix ms, 13 digits>.<counter, 5 digits>.<device>`; sorts lexicographically in causal order |
| `device` | id of the writing device, a lowercase DNS label (1 to 63 of `a-z`, `0-9`, `-`, not starting or ending with `-`); must equal the device in `hlc`; each device writes only its own ref |
| `type` | event type, `noun.verb` |
| `task` | id (ULID) of the task the event applies to; required for `task.*`, `ticket.*`, `pr.*`, `commit.*` and `segment.started`, absent otherwise |
| `data` | type-specific payload; absent for types without one |

## Types

`?` marks an optional field, omitted when empty.

| Type | Data |
|---|---|
| `task.created` | `title` |
| `task.renamed` | `title` |
| `task.closed` / `task.reopened` | — |
| `ticket.linked` | `provider` (may be `""`), `key`, `url?` |
| `ticket.unlinked` | `link` (id of the `ticket.linked` event it cancels) |
| `ticket.refreshed` | `provider`, `key`, `title?`, `status?` |
| `pr.linked` | `provider`, `repo`, `number`, `url?` |
| `pr.unlinked` | `link` (id of the `pr.linked` event it cancels) |
| `pr.refreshed` | `provider`, `repo`, `number`, `state`, `draft?`, `title?`, `head?` |
| `commit.linked` | `repo`, `sha` |
| `commit.unlinked` | `link` (id of the `commit.linked` event it cancels) |
| `thread.seen` | `harness`, `session`, `cwd`, `started_at`, `branch?`, `path?`, `repo?`, `worktree?` |
| `thread.dismissed` | `harness`, `session` |
| `thread.restored` | `harness`, `session` |
| `segment.started` | `harness`, `session`, `retroactive?`, `via?`, `at?` (task in envelope; ends the thread's previous segment) |
| `segment.detached` | `harness`, `session`, `at?` (ends the thread's current segment; marks the thread detached / acknowledged ad-hoc) |
| `segment.reassigned` | `segment` (id of the `segment.started` event), `to?` (target task ULID, or omitted/`""` for acknowledged ad-hoc) |
| `usage.reported` | `harness`, `session`, `segment`, `model`, `input`, `output`, `cache_read`, `cache_write`, `cache_write_1h?`, `runtime_ms`, `cost_usd?` |
| `summary.written` | `harness`, `session`, `text`, `source?` |

### Field formats

- **`harness`:** canonical lowercase name. Registered: `claude` (Claude Code), `codex` (Codex CLI), `agy` (Antigravity CLI). A new harness is added here before anything writes it.
- **`session`:** the harness's own session id. `(harness, session)` identifies a thread.
- **`provider`:** lowercase name of a tracker (`linear`, `jira`) or forge (`github`, `gitlab`, `bitbucket`). In `ticket.linked` it is `""` (unspecified) for a bare key no configured prefix maps to a tracker; such a link is a different ticket from the same key with a provider.
- **`key`:** the ticket's key in its tracker; Linear and Jira style keys (`BLA-733`) are written in upper case and match in any case.
- **`repo`:** `host/owner/repo` for a repository with a remote, in lowercase, without user, port, scheme or `.git` (for example `github.com/allanclempe/skein`; nested groups keep their full path), from the `origin` remote, else the first remote by name that has one, else `local:<root-sha-12>/<basename>`, where `<root-sha-12>` is the first 12 hex digits of the repository's root commit and `<basename>` the name of its top-level directory.
- **`state`** (in `pr.refreshed`): `open`, `merged` or `closed` (closed without being merged). **`draft`** is `true` only for an open pull request that is a draft; omitted, it is `false`. **`head`** is the pull request's head branch name, used as a direct branch anchor (`via: pr`) while the pull request is open ([ADR 0038](../adr/0038-backdated-segment-splits-branch-backfill-and-pr-head-anchors.md)).
- **`started_at`:** RFC 3339 timestamp in UTC (`Z` suffix), when the harness session started.
- **`cwd`**, **`path`**, **`worktree`:** absolute paths on the writing device: the session's working directory, its transcript file, and the root of the git worktree it runs in.
- **`segment`:** id of the `segment.started` event (or `segment.detached` event for post-detach ad-hoc usage) the usage belongs to, or `""` while the thread has no segment yet (unattached usage).
- **`via`** (in `segment.started`): provenance of how the segment was attributed: `explicit`, `triage`, `ticket`, `branch`, or `pr`; omitted when unknown (legacy v0.1 events).
- **`at`** (in `segment.started` and `segment.detached`): optional effective start/detach timestamp in RFC 3339 UTC (`Z` suffix), required to be `<=` the event's `hlc` wall time; omitted for live transitions ([ADR 0038](../adr/0038-backdated-segment-splits-branch-backfill-and-pr-head-anchors.md)).
- **`to`** (in `segment.reassigned`): ULID of the target task, or omitted/`""` to reassign the segment to acknowledged ad-hoc.

### Usage

`usage.reported` carries cumulative totals for one `(harness, session, segment, model)`, the usage fold key: a later report for the same key replaces the earlier one. A new segment starts a fresh baseline.

| Field | Meaning |
|---|---|
| `input` | input tokens not read from or written to the cache |
| `output` | output tokens, reasoning tokens included |
| `cache_read` | input tokens read from the cache |
| `cache_write` | input tokens written to the cache, at any TTL |
| `cache_write_1h` | the part of `cache_write` written with a 1 hour TTL; never more than `cache_write` |
| `runtime_ms` | active agent time for this segment and model, in milliseconds (time the agent spent working, not wall time the session was open) |
| `cost_usd` | cost in USD, only when the harness itself reports it for exactly this usage; absent otherwise. A session-wide harness cost (Claude Code's `cost-state`) is reported only while the thread's usage sits in one segment, and dropped from every key once it spans several ([ADR 0017](../adr/0017-claude-code-live-capture.md)) |

A writer reports a key only when its totals differ from what the log already holds for it, so rereading the same transcript writes nothing. `skein scan` and the hooks' detached workers share one writer for this, so they never disagree on a key. Hooks never write prompt text into any event, except as part of a `summary.written` text after redaction and truncation (see [Summaries](#summaries)).

### Summaries

`summary.written` is a thread's handoff summary: what the session did and left open, in a few sentences ([ADR 0020](../adr/0020-handoff-summaries.md)).

| Field | Meaning |
|---|---|
| `text` | the summary, one line; redacted of credentials before it is written, and at most `[summary] max_chars` characters (default 320) |
| `source` | who wrote it: `heuristic` (skein's offline heuristic) or `llm` (the LLM of `[summary] mode = "llm"`, [ADR 0029](../adr/0029-llm-summaries.md)); absent when unknown |

The envelope has no `task`: a summary belongs to its thread and follows it to whatever task the thread is attached to. A heuristic summary may quote the session's title or its first prompt, only redacted and truncated. A `heuristic` writer writes only when its text differs from the thread's current summary, and never replaces a summary of another source. An `llm` summary is written from the redacted digest only, its answer redacted again; it replaces no summary, a `heuristic` one, or an `llm` one older than the session's last change, and never one of unknown source.

Cost estimates are computed at read time from the current price table ([ADR 0014](../adr/0014-model-price-table.md)) and are never written into events: an estimate frozen into an immutable, synced log would stay wrong after the table is fixed. Readers price each `(task, harness, session, model)` row of usage on its own: the reported `cost_usd`, else an estimate, else unknown ([ADR 0015](../adr/0015-cost-at-read-time.md)).

## Fold rules

- **Order:** events are applied in `hlc` order; ties cannot happen because the device id is part of the clock. The result must not depend on the order in which events arrive.
- **Scalar fields** (task title, closed; ticket and PR state from `*.refreshed`): last writer wins by `hlc`, field by field. A `ticket.refreshed` that omits `title` or `status` leaves that field as it was. A pull request's fields are keyed by `(provider, repo, number)`, whatever task links it: `state` and `draft` are one field, so a `pr.refreshed` without `draft` sets it to `false`; one that omits `title` or `head` leaves that field as it was. A writer writes `pr.refreshed` only when what it reports differs from the folded pull request. Its envelope names a task with an active link to the pull request. `skein pr refresh` and `skein sync` write `pr.linked` and `pr.refreshed` from GitHub ([ADR 0028](../adr/0028-pull-request-discovery.md)).
- **Links** (tickets, PRs, commits): an add/remove set. A link is present when its `*.linked` event has no `*.unlinked` event pointing at it, so a concurrent add and remove never lose the add silently, and a removed link never comes back. The natural key of a link is `(task, provider, key)` for a ticket, `(task, provider, repo, number)` for a pull request and `(task, repo, sha)` for a commit; devices adding the same one concurrently leave several active `*.linked` events for it. A writer that removes a link writes one `*.unlinked` for every active `*.linked` event of its natural key, in one batch, and a writer does not add a link that is already active. A writer that infers links rather than being told (commit trailer scans, [ADR 0021](../adr/0021-commit-trailers.md); pull request discovery, [ADR 0028](../adr/0028-pull-request-discovery.md)) does not add a link whose natural key was ever linked, so it never brings back a removed link.
- **Threads:** `thread.seen` facts are last writer wins per `(harness, session)`. Dismissal is last writer wins between `thread.dismissed` and `thread.restored`; a dismissed thread is hidden from triage, not deleted. Triage (`skein inbox`, [ADR 0023](../adr/0023-inbox-triage.md), and its TUI, [ADR 0031](../adr/0031-inbox-tui.md)) writes them, each confirmed batch in one append, and attaches a thread with `segment.started` with `retroactive: true`, after the `task.created` of a new task in the same batch. What triage reads from transcripts on one device (edited files, turn counts) is never written into events.
- **Segments:** each `segment.started` and `segment.detached` has an effective start time (`at` when set, else its `hlc` wall time) and orders by `(effective_start, hlc)`. Each `segment.started` has an effective task: the `to` of the latest `segment.reassigned` for its `segment` id by `hlc` (which may be `""` for acknowledged ad-hoc), else the `task` in its own envelope. A thread's active segment is its greatest `segment.started` by `(effective_start, hlc)`, provided no `segment.detached` for `(harness, session)` has a greater `(effective_start, hlc)` and its effective task is non-empty; otherwise the thread has no active segment (and is detached when a `segment.detached` is greatest or its greatest segment was reassigned to `""`).
- **Usage:** latest cumulative report per `(harness, session, segment, model)`; totals per task are sums over its effective segments. `segment.reassigned` moves a segment's usage and reported `cost_usd` without rewriting `usage.reported` events or re-reading transcripts.
- **Retroactive adoption:** usage reported with `segment: ""` is unattached. When the thread has a `segment.started` with `retroactive: true` whose effective task is non-empty, its latest such segment by `hlc` adopts that usage at fold time, whatever order the events arrive in. A segment without `retroactive` adopts nothing.
- **Summaries:** last writer wins per `(harness, session)` by `hlc`.

## Derived task state

A task's status is computed when read, from the fold alone, and never written into an event ([ADR 0027](../adr/0027-derived-task-state.md)). A pull request's status is `draft` for an open draft, else its `state`. In order:

1. `done` when the task is closed (`task.closed` is the latest of `task.closed` and `task.reopened`);
2. `in review` when any pull request it has an active link to is `open`;
3. `done` when at least one is `merged`, none is `open` or `draft`, and neither its latest `task.reopened` nor its latest `segment.started` (that is non-retroactive or `via: explicit`, [ADR 0036](../adr/0036-retroactive-first-segment.md)) has an `hlc` after the latest `pr.refreshed` that set a linked pull request to `merged`;
4. `active` otherwise, a pull request linked but never refreshed included.

The derived status is for display and queries only: it never writes `task.closed`, and whether a task is open (for task resolution, [ADR 0009](../adr/0009-task-resolution.md)) still depends on `task.closed` / `task.reopened` alone.

## Storage layout

Events are stored as commits in a bare git repository (see [ADR 0002](../adr/0002-git-sync.md) and [ADR 0004](../adr/0004-cli-and-local-storage.md)).

- **Refs:** a device writes only `refs/skein/dev/<device>`. Other devices' refs are fetched into `refs/skein/remote/<device>`, forced, from `refs/skein/dev/<device>` on the remote or, in branch mode, from `refs/heads/skein/dev/<device>` ([ADR 0025](../adr/0025-sync-command.md)). Readers read `refs/skein/dev/<me>` plus every `refs/skein/remote/*` except `refs/skein/remote/<me>`.
- **Tree:** each commit adds one blob, `events/YYYY/MM/DD/<ulid>.jsonl`, holding one batch of events, one JSON envelope per line, each line ending in `\n`. `<ulid>` is the `id` of the batch's first event, and the date is the UTC date of that event's `hlc` wall time. Blobs are never modified or removed, except when a device compacts its own ref.
- **Commits:** each batch is one commit whose parent is the ref's previous tip (none for the first batch), so a device's history is linear. Author and committer are `skein <skein@localhost>`, dated by the batch's last `hlc` wall time (UTC, whole seconds); the message is `Append <n> events` (`Append 1 event` for one). Readers rely only on the tree, not on commit metadata.
- **HLC watermark:** the data directory's `hlc` file holds the latest timestamp the device has issued or observed, in the `hlc` string form. Every new event is stamped after it, under the store lock, and it is saved before the ref moves, so it is never behind the log. After reading other devices' events a reader advances it, under the same lock, to the latest `hlc` it read (skipped events included), so later local events sort after them.
- **Incremental reads:** a reader keeps, per ref, the tip it read last (its cursor). A ref whose tip equals its cursor is not read; when the cursor is an ancestor of the tip, only the blobs the commits since the cursor added are read (`git diff-tree -r --diff-filter=A <cursor> <tip>`); a ref without a cursor is read in full (`git ls-tree -r <tip>`). When the cursor is no longer an ancestor of the tip (the device compacted or rewrote its ref) or the ref is gone, the ref is reported as reset: it is read in full and an index built from earlier reads must be rebuilt. Only blobs under `events/` ending in `.jsonl` hold events; other paths are reserved and not read.

## Reading and writing

- **Writes are strict.** A writer emits only `v: 0` and the types above, with a valid envelope and a payload that has every required field in the formats above.
- **Reads are lenient.** For each line, a reader:
  - **rejects** the line when it is not a JSON object, or its `id` is not a ULID, its `hlc` does not parse, or its `device` does not match the device in `hlc`. A rejected line is corruption and is reported as an error.
  - **skips** the event, with a warning, when its `v` is newer than the reader's or its `type` is unknown. Skipped events come from newer clients and are kept in the log untouched.
  - ignores unknown fields in the envelope and in `data`, so later versions can add optional fields without bumping `v`.
- A payload is decoded into its type when folding. Fields a reader does not know are ignored; missing optional fields take their zero value.
