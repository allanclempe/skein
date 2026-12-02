# ADR 0019: MCP server

- Status: accepted
- Date: 2026-12-01

## Context

Agents cannot search tasks, read handoff summaries, link tickets or move their session to another task without shelling out to the CLI and parsing its output. Claude Code and Codex both start stdio MCP servers registered by the user, so a server gives them typed tools. Every write must keep the guarantees of the CLI and hooks: events through the store's locked append, after the persisted HLC watermark ([ADR 0002](0002-git-sync.md)), and decisions taken on the latest log ([ADR 0010](0010-recording-resolution.md)).

## Decision

- **`skein mcp [--debug]` on `github.com/modelcontextprotocol/go-sdk` v1.8.0**, the official Go SDK (pure Go, so `CGO_ENABLED=0` holds), over stdio.
  - Standard output carries only JSON-RPC. The transport keeps the process's stdout and `os.Stdout` is pointed at stderr while the server runs, so a stray print cannot corrupt the stream. Logs go to stderr through `slog`: warnings by default, every tool call with `--debug`.
  - The command is exempt from the init guard ([ADR 0004](0004-cli-and-local-storage.md)). Before `skein init` the server still starts, and every tool call fails with a tool error (`isError`) telling the agent to have the user run `skein init`; nothing is created on disk.
- **Six focused tools**, each with `ToolAnnotations` (`openWorldHint: false`; writes are `destructiveHint: false` as they only add events): `find_tasks`, `show_task`, `resume_thread` (read-only), `start_task`, `link_ticket` and `switch_task` (idempotent but `start_task`). Inputs and outputs are typed Go structs, so the SDK publishes input and output schemas and returns structured content. Fewer, broader tools would need mode arguments; more would crowd the agent's tool list.
- **Stateless per call.** Each call opens the data directory, runs and closes it. Reads go through the task service, which syncs the index first: an incremental read that compares each ref's tip with its cursor ([ADR 0005](0005-index-fold.md)), so another process's write is visible to the next call at the cost of one `for-each-ref` when nothing changed. Prices are loaded per call, degrading as the CLI does ([ADR 0015](0015-cost-at-read-time.md)).
- **Tasks are named by id, short id or ticket key.** A ref that matches no task id is read as a ticket key: its open task with the latest activity, else its only closed task; several closed ones are ambiguous and listed.
- **`start_task` is one locked batch.** Under the store lock it folds what others appended (`index.SyncLocked`), then reuses the open task linked to the ticket (latest activity first) unless `force_new: true`, or writes `task.created` and `ticket.linked`, and a `segment.started` when a session is given and not on the task yet. Concurrent starts for one ticket therefore create one task. A bare key takes its tracker from `[tickets] prefixes`, as the hooks do.
- **`switch_task` writes `segment.started`** the same way, under the lock after `SyncLocked`, only when the session's latest segment is on another task. It refuses closed tasks: resolution skips a session's closed task ([ADR 0009](0009-task-resolution.md)), so the switch would not hold.
- **The session id comes from the agent, failing closed.** The `SessionStart` hook ends its context line with `session:<id>` ([ADR 0017](0017-claude-code-live-capture.md)); tools take it with or without the prefix. The server cannot know which harness session called it (MCP carries no session id of the harness), so a missing id, an id skein has not seen (no `thread.seen`), or one both harnesses have without `harness`, is an error. A segment is never written for a thread skein has not recorded, as it would have no `cwd`.
- **`resume_thread`** returns `cd '<cwd>' && claude -r <id>` for Claude Code and `codex resume -C '<cwd>' <id>` for Codex, the working directory single-quoted for POSIX shells and the id quoted unless it is plain. A thread is `local` when its latest `thread.seen` came from this device; any other gets `local: false`, no command and guidance to use its summary as a handoff, since its transcript is not on this machine. Without a session it picks the task's most recent thread, preferring this device's.
- **Registration is documented, not automated** ([docs/mcp.md](../mcp.md)): `claude mcp add -s user skein -- skein mcp` and `codex mcp add skein -- skein mcp`. skein never edits the harnesses' MCP configuration.

No new event type: the tools write `task.created`, `ticket.linked` and `segment.started` as already specified.

## Consequences

- Agents recover prior work across sessions and devices, and move their session between tasks, with structured results.
- Each call costs a data directory open and an incremental sync; that is milliseconds and keeps the server free of caches that could go stale.
- An agent that loses its context line cannot switch tasks until it is given the id again; skein prefers that to attributing usage to the wrong session.
- Resume commands assume the harness CLIs are on the user's `PATH` and a POSIX shell; Windows shells are not handled.
- Out of scope: semantic search, transcript conversion between harnesses, and `skein mcp install`.
