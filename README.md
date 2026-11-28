# skein

> A skein is a loosely coiled bundle of threads.

`skein` keeps the threads of AI coding harnesses (Claude Code, Codex, OpenCode, Cursor…) bundled into **tasks**, so you and your agents can find old work, resume it, and see what it cost.

- **Offline first.** Everything lives on your machine. Sync is optional and works through any git remote you already have, with no server required.
- **Not a tracker.** A task *links* to tracker tickets (Linear, Jira, GitHub Issues), pull requests and commits; it never replaces them.
- **Memory for agents.** An MCP server lets agents search past tasks and threads, read their handoff summaries, and resume sessions.
- **Costs included.** Tokens per model, cost (reported or estimated), and agent runtime, added up per task.

> Status: early design. Nothing usable yet. See [docs/concept.md](docs/concept.md).

## The model in one picture

```
Task ──< TicketRef      (linear:BLA-733, jira:OPS-12, github:#88 …)
  │──< PullRequest
  │──< Commit           (linked by a `Skein-Task:` commit trailer)
  └──< Thread           (one harness session: claude, codex, …)
         └──< Segment   (the part of a thread spent on one task; carries usage and cost)
```

## Docs

- [Concept and developer workflow](docs/concept.md)
- [ADR 0001: Go as the implementation language](docs/adr/0001-language-go.md)
- [ADR 0002: Sync over git refs](docs/adr/0002-git-sync.md)
- [Event log spec (draft)](docs/spec/events.md)

## Development

Requires Go 1.27+.

```bash
make build   # builds ./bin/skein
make test
make lint    # go vet
```
