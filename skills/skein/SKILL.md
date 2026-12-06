---
name: skein
description: Explicit control over skein task attribution for this session — switch tasks, start a new task, detach back to untasked/ad-hoc, or search past tasks and threads. Use when the user invokes /skein (switch, new, off, find) or asks to change which skein task this session counts toward.
---

# /skein

Control which **skein** task this session is attributed to, or search earlier tasks and handoff summaries.

## Finding this session's id

Look for `session:<id>` in the `[skein]` context line injected at session start (or after a mid-session branch/worktree move). Always pass that exact session id to `start_task`, `switch_task`, or `detach` — never invent or guess a session id.

## Commands

Parse the user's arguments after `/skein`:

### `/skein` (no arguments)
Report the current session's task (from the latest `[skein]` context line; if on a task, optionally call `show_task` for its tickets, PRs, and cost) and remind the user of the four actions: `switch`, `new`, `off`, `find`.

### `/skein switch <task>`
Move this session onto an existing open task (by task id, short id, or linked ticket key such as `BLA-733`):
1. If `<task>` is an id, short id, or ticket key, call MCP `switch_task(task: <task>, session: <id>)`.
2. If `<task>` is a phrase or ambiguous, call MCP `find_tasks(query: <task>)` first. If one open task clearly matches, switch to it; if several match, list them with their short ids and ask the user which one.
3. Reply in one line confirming the new task (and previous task, if any).

### `/skein new <title or ticket>`
Start a new task (or reuse the open task already linked to a ticket key) and move this session onto it:
1. If the argument looks like a ticket key (e.g. `BLA-733`, `linear:BLA-733`, or a Linear/Jira URL), pass it as `ticket` (and any remaining words as `title`) to MCP `start_task(title: ..., ticket: ..., session: <id>)`.
2. Otherwise pass the full argument as `title` to MCP `start_task(title: <arg>, session: <id>)`.
3. Reply in one line confirming the task title, short id, and whether it was created or reused.

### `/skein off`
Detach this session from its current task back to untasked / acknowledged ad-hoc:
1. Call MCP `detach(session: <id>)`.
2. Reply in one line confirming the session is detached (or already detached). Future turns and resumes stay untasked unless explicitly switched or moved onto a new ticket-key branch.

### `/skein find <query>`
Search past tasks, linked tickets, handoff summaries, and local prompts:
1. Call MCP `find_tasks(query: <query>)` (with `status: "all"` if the user asks for closed/old work).
2. Present the top matches concisely: short id, title, derived status (`active` / `in review` / `done`), tickets, and latest summary.
3. If the user asks for details or wants to resume an earlier thread, call `show_task` or `resume_thread`.

## CLI fallback (if MCP is not registered)

If the `skein` MCP tools are unavailable in this session, run the equivalent CLI commands instead:
- `switch`: `skein thread move <session> <task>` (note: `skein thread move` reassigns existing segments on the thread rather than starting a new segment; prefer MCP `switch_task` on multi-task sessions)
- `new`: `skein new "<title>"` (or `skein new "<title>" --ticket <key>`, using `<key>` as `<title>` if none was given) followed by `skein thread move <session> <short-id>`
- `off`: `skein thread detach <session>`
- `find`: `skein find "<query>"`

## Rules

- **Never switch or detach silently without user intent** — only change task attribution when the user asks (or explicitly confirms after seeing a weak `via branch ...` binding).
- **Keep replies concise** — a single confirmation line for `switch`, `new`, and `off`.
