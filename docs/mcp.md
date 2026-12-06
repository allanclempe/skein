# MCP server

`skein mcp` runs skein's [MCP](https://modelcontextprotocol.io) server over stdio. It lets an agent search past tasks and threads, read their handoff summaries, start or switch tasks, link tickets and get the command that resumes a thread, without shelling out to the CLI. Design decisions: [ADR 0019](adr/0019-mcp-server.md).

## Registering it

skein does not register itself; run one of these once (user scope, so every project sees it):

```bash
claude mcp add -s user skein -- skein mcp
codex mcp add skein -- skein mcp
```

For Antigravity CLI (`agy`), add `skein` (`"command": "skein", "args": ["mcp"]`) to `~/.gemini/config/mcp_config.json` (or `.agents/mcp_config.json`).

When `skein` is not on the `PATH` the harness starts servers with, give its absolute path instead (`-- /home/me/.local/bin/skein mcp`). Add `--home <dir>` after `mcp` to use a data directory other than `$SKEIN_HOME` or `~/.skein`, and `--debug` to log every tool call to stderr.

Standard output carries only JSON-RPC. Logs go to standard error: warnings by default, every call with `--debug`.

The server starts even before `skein init`. Until then, every tool call fails with a message telling the agent to ask the user to run `skein init`.

## The session id

`start_task`, `switch_task` and `detach` act on *this* session, so they need its id. skein's `SessionStart` hook (and mid-session branch/worktree follow notices on `UserPromptSubmit`, [ADR 0037](adr/0037-mid-session-worktree-branch-follow-and-skill.md)) gives it to the agent after the task's context lines, or in the line for a session without a task:

```
[skein] Task "BLA-733: export csv" (1v6r4xna) · BLA-733 · PR #88 (open) · via ticket BLA-733
        4 earlier threads · last: "pagination done, timezone bug left" · ~$3.10 so far
        session:0c1d2e3f-…

[skein] No task for this session yet (session:0c1d2e3f-…)
```

Pass it as `session` (`session:<id>` or the bare id). A session skein has not seen, a missing id, or an id two harnesses share without `harness`, is an error: the tools never guess which session to move.

## Tools

Every tool reads the latest log: each call folds what other processes and devices appended since the index was last synced, so a task created by `skein new` or a hook in another terminal shows up on the next call. Tasks are named by their full id, a short id (any unique suffix of 4 or more characters) or a linked ticket key (`BLA-733`, `linear:BLA-733`; the open task with the latest activity, else the only closed one).

| Tool | Annotations | What it does |
|---|---|---|
| `find_tasks` | read-only | Full-text search (`query`) over task titles, linked ticket keys and titles, thread summaries, and local redacted prompts and harness titles (unless `[index] index_prompts = false`), best match first; without a query, the newest tasks. `status` is `open` (default), `closed` or `all`; `ticket` keeps tasks linked to a key; `limit` defaults to 10. Each task comes with its `state` (`open` or `closed`), its derived `status` (`active`, `in review` or `done`, [ADR 0027](adr/0027-derived-task-state.md)), its tickets and its 3 most recent threads, with their summaries. |
| `show_task` | read-only | One task: its `state` and derived `status`, tickets, pull requests with their `status` (`open`, `draft`, `merged` or `closed`, as last refreshed), commits, tokens and cost per model, and every thread with its computed `title`, handoff summary, cost, `local` flag and `resume_command` (when local). |
| `start_task` | additive | Creates a task titled `title` (or after the `ticket`'s key), linked to `ticket` (`ticket_url` adds its URL), and moves `session` onto it, in one batch (retroactively claiming earlier unattached usage when the session has never had a segment and is not detached, [ADR 0036](adr/0036-retroactive-first-segment.md)). With a ticket, an open task already linked to it is reused (`created: false`) unless `force_new: true`. |
| `link_ticket` | additive, idempotent | Links `ticket` to `task`; linking it again does nothing. A bare key takes its tracker from `[tickets] prefixes`. |
| `switch_task` | additive, idempotent | Moves `session` onto the open `task` with a `segment.started` (retroactive when the session has never had a segment and is not detached, [ADR 0036](adr/0036-retroactive-first-segment.md)), so its usage counts toward it; returns the `previous` task. Already on it: nothing is written. |
| `detach` | additive, idempotent | Detaches `session` from its current task with a `segment.detached` ([ADR 0035](adr/0035-branch-attribution-detach-reassign-and-cost-buckets.md), [ADR 0037](adr/0037-mid-session-worktree-branch-follow-and-skill.md)), keeping it untasked (acknowledged ad-hoc) across resumes and compaction; returns the `previous` task. Already detached: nothing is written. |
| `resume_thread` | read-only | For `session` (or the most recent thread of `task`, one on this device first): `local: true` and a shell `command` when the thread ran on this device, `local: false` with handoff guidance when it ran on another. |

Resume commands quote the working directory for POSIX shells:

```
cd '/home/me/app' && claude -r 0c1d2e3f-…
codex resume -C '/home/me/app' 019a…
cd '/home/me/app' && agy --conversation 019a…
```

They are meant to be run in a terminal, not inside the agent's own session. A thread from another device cannot be resumed here, as its transcript stays on that device; its summary, and those of the task's other threads from `show_task`, are the handoff.

## Out of scope

No semantic search, no transcript conversion between harnesses, and no `skein mcp install`: registration stays the one command above.
