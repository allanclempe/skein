# Concept

## Problem

Work with AI coding agents is scattered across harness sessions, machines, branches and worktrees. A single piece of work often spans several sessions, sometimes in different harnesses, plus one or more tracker tickets, pull requests and commits. Afterwards:

- finding the session that held some context means grepping `~/.claude/projects` or `~/.codex/sessions`;
- agents start every session without memory of earlier attempts;
- nobody knows what a task cost in tokens, money or agent time.

## Position in the market

| Tool family | Organised around | Gap skein fills |
|---|---|---|
| Session browsers (nicknisi/sessions, Codex History Viewer, CC Assist) | sessions | no task grouping, no ticket/PR links |
| Entire checkpoints | commits (locally), trails (on entire.com) | threads with no commit are lost; trails need their server and replace trackers |
| Cost per PR (LangSmith, LangWatch, Git AI) | pull requests | server/SaaS only |
| Usage counters (ccusage, codeburn) | days/sessions | no task attribution |
| Orchestrators (Conductor, Vibe Kanban, T3 Code) | workspaces | no long-term memory |

skein makes the **task** the first-class, local unit, linking many threads, tickets, PRs and commits, and adding up their cost.

## Principles

1. **Don't make developers register things.** Infer first, let the agent act second, triage in batches last. An unattached thread is a normal state.
2. **Link, don't copy.** Tickets, PRs and transcripts live elsewhere; skein stores references, metadata and short summaries.
3. **Events are the truth.** An append-only event log; SQLite is a rebuildable local index.
4. **Sync is optional and serverless.** Any git remote works; a future server is just another sync target that speaks the same events.

## Developer workflow

### Surfaces

| Surface | Role |
|---|---|
| Harness hooks (SessionStart, UserPromptSubmit, Stop) | silent capture and task resolution |
| Git hooks (`commit-msg`, `post-commit`), opt-in per repository | add a `Skein-Task:` trailer and link the commit |
| MCP server | agents find, start, link and resume tasks |
| `/skein` slash command or skill | explicit control |
| `skein` CLI | triage, reports, sync, harnesses without hooks |
| Transcript scanner | backfills anything the hooks missed |

### Session start: resolving the task

`skein resolve --cwd --branch --harness --session <id>` tries, in order:

1. the session is already linked → that task;
2. the branch or worktree is mapped to a task → that task;
3. the branch name contains a ticket key from a configured prefix → the task linked to that ticket, created if missing;
4. otherwise the thread stays unattached.

Only open tasks match, the most recently active one wins, shared branches (`main`, `master`, …) and the primary checkout never map by themselves, and ticket keys are recognised only for configured prefixes. See [ADR 0009](adr/0009-task-resolution.md).

The hook injects one line of context, for example:

```
[skein] Task "Export invoices as CSV" (1v6r4xna) · BLA-733 · PR #88 (open)
        4 earlier threads · last: "pagination done, timezone bug left" · $3.10 so far
```

It records what it finds in one locked batch, only what is missing, so calling it again writes nothing ([ADR 0010](adr/0010-recording-resolution.md)).

### Linking tickets

A task holds zero or more ticket references `{provider, key, url?, title?, status?}`; tickets and tasks are many-to-many. Links come from, most automatic first: branch names, commit messages and PR titles, keys mentioned in prompts, the agent creating a ticket through the tracker's own MCP, and manual `skein link`. A bare key is enough offline; title and status are refreshed when online and are cached for display only. skein never needs its own tracker integration: it reuses whatever the harness already has connected.

Task state comes from evidence, not the tracker: *active* (a thread is running), *in review* (a PR is open), *done* (the PR is merged, or closed by hand).

### During and after a session

- Switching task mid-session starts a new **segment**, so usage after that point counts toward the new task.
- The Stop hook records tokens per model, cost and runtime, and writes a short handoff summary.
- An unattached thread worth keeping (expensive or long) gets one question at most: attach it to the likely task?
- `skein inbox` proposes groupings for unattached threads (same branch or folder, overlapping files, time, text similarity).

### Resume

`find_tasks("invoice export timezone")` returns the task with its threads, their handoff summaries and exact resume commands (`claude -r <id>` from the right folder). For a different harness, the summary and latest handoffs are injected as context instead of converting transcripts.

## Open questions

- When a ticket-key branch has no task: create silently or ask?
- Summaries from the agent's last message (free) or a cheap model call (better)?
- Transcript sync: never, opt-in redacted, or encrypted?
- Business model of an eventual server: team rollups, multi-device convenience, hosted semantic search?
