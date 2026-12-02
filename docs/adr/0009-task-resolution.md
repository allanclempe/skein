# ADR 0009: Resolving a session's task

- Status: accepted
- Date: 2026-12-01

## Context

Hooks fire on every session start and prompt, and skein must say which task a session works on without asking ([concept](../concept.md#session-start-resolving-the-task): infer first). The answer must be fast, deterministic and conservative: a shared branch such as `main` or the primary checkout of a repository carries many unrelated lines of work, and a word like `macos-15` is not a ticket. Hooks and the MCP server share the rule, and recording its outcome (segments, created tasks) must happen under the store lock so concurrent hooks do not create the same task twice.

## Decision

- **Pure resolver** (`internal/resolve`): `Resolver.Resolve` reads the index (through a small read-only interface `*index.Index` implements) and git (`gitrepo.Inspect`), and writes nothing. Its caller records the outcome, inside a `store.Append` callback when it must not race other writers ([ADR 0010](0010-recording-resolution.md)).
- **Strict order**, first match wins:
  1. **Session:** the task of the thread's latest `segment.started`.
  2. **Branch or worktree:** the current task (latest segment) of any thread whose `thread.seen` has the same `repo` and `branch`, or, in a linked worktree only, the same `worktree` on this device. Worktree paths are device-local. The primary checkout never maps by path, since whatever branch is checked out shares it; a linked worktree (`git-dir` differs from `git-common-dir`) stands for one line of work. When both match, the later activity wins.
  3. **Ticket key:** the first key in the branch name with a configured prefix, by the boundary-anchored pattern `(?i)(?:^|[/_\-\s])(<prefixes>)-([0-9]+)(?:$|[/_\-\s.])`, upper-cased. Its open task with the latest activity, matching links of the prefix's tracker and links of the bare key without a provider. With none, and `[resolve] auto_create` on (the default), the result asks to create a task titled with the key and the humanized rest of the branch (`feat/bla-733-export-csv` → `BLA-733: export csv`), or the bare key.
  4. **Unattached** otherwise.
- **Open tasks only.** A closed task never matches; a session whose segment is on a closed task falls through to the next step.
- **Latest activity wins** among several candidates: the latest HLC of a task's own events, its ticket, PR and commit links, its segments and the usage reported for them, computed at read time.
- **Ignored branches** (`[resolve] ignore_branches`, default `main`, `master`, `develop`, `trunk`, `HEAD`) map neither by branch nor by ticket key; a linked worktree on one still maps by path.
- **Configured prefixes required.** Only keys whose prefix is in `[tickets] prefixes` (prefix → tracker) are detected; with none configured, step 3 never matches.

```toml
[tickets]
prefixes = { BLA = "linear", OPS = "jira" }

[resolve]
auto_create = true
ignore_branches = ["main", "master", "develop", "trunk", "HEAD"]
```

## Consequences

- No text-similarity guessing at resolution time; that stays with triage (`skein inbox`).
- A thread's branch is its latest `thread.seen`, so a thread that moved to another branch stops mapping its old one.
- The index gains no event data, only lookups and indexes (schema version 3); activity is not stored, so late events change it without a rebuild.
