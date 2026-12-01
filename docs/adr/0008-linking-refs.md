# ADR 0008: Linking tickets, pull requests and commits

- Status: accepted
- Date: 2026-12-01

## Context

A task links to any number of tickets, pull requests and commits, and each of those to any number of tasks. Most links will be inferred later (branch names, commit trailers, PR discovery), but a person or agent must be able to add and remove them by hand, offline, from any device. Links are an add/remove set in the event log ([spec](../spec/events.md)): a `*.linked` event adds one, a `*.unlinked` event cancels one by id. Repo ids must be the same on every device, since resolution, commit scanning and PR discovery all compare them.

## Decision

- **Commands:** `skein link <task>` and `skein unlink <task>`, with typed, repeatable flags `--ticket`, `--pr` and `--commit`, plus `--url` and `--repo`. `skein new` takes the same flags and writes the task and its links in one batch. Typed flags avoid guessing whether `88` is an issue, a pull request or a short SHA.
- **Ticket refs:** `provider:key`, a bare key, or a Linear (`linear.app/<ws>/issue/KEY`) or Jira (`/browse/KEY`, `?selectedIssue=KEY`) URL. A bare key with no configured prefix mapping is stored with provider `""` (unspecified), not a placeholder; mapping prefixes to trackers is configuration's job. Linear and Jira style keys are upper-cased. Other tracker URLs need `provider:key` with `--url`.
- **PR refs:** a GitHub (`/pull/N`), GitLab (`/-/merge_requests/N`) or Bitbucket (`/pull-requests/N`) URL, `owner/repo#N` (github.com), `host/owner/repo#N`, or `#N` in the current repository. The provider comes from the host (`github`, `gitlab`, `bitbucket`); a host none of these name needs the URL form, and a repository without a remote has no pull requests.
- **Commit refs:** a full SHA, or a SHA prefix, `HEAD`, branch or tag resolved with `git rev-parse` in the current repository, or `<repo>@<sha>`. Commits are stored as full lowercase SHAs.
- **`--url`** links the ticket or pull request at that URL, or, with exactly one `--ticket` or `--pr`, records it as that one's URL. **`--repo`** replaces the current repository for `#N` and bare commits; short refs resolve only in the repository skein runs in.
- **Canonical repo ids** (`internal/gitrepo`): the `origin` remote, else the first remote by name that normalizes, as lowercase `host/owner/repo` without user, port, scheme or `.git`, nested groups kept (GitHub, GitLab and Bitbucket treat paths case-insensitively, so lowercase makes clones on different devices agree). A repository with no such remote is `local:<root-sha-12>/<basename>`, from the smallest root commit and the main worktree's directory, so linked worktrees share it.
- **Relinking is a no-op:** linking a ref the task already has active (same natural key, key in any case) writes nothing, whatever URL it carries, and is reported as unchanged.
- **Unlink cancels every live add:** devices that link the same ref concurrently leave several active `*.linked` events. Unlink writes one `*.unlinked` per active add of that natural key on that task, in one `Store.Append` batch, so the ref is gone everywhere once synced and no stale duplicate stays active. Links of other tasks are not touched. A ticket given without a provider unlinks the key from any provider. Unlinking what is not linked writes nothing and is reported as unchanged.

## Consequences

- An add that a device makes concurrently with an unlink elsewhere survives the unlink (OR-set): the person sees it again and can unlink it again. This is the intended trade-off over losing adds.
- `ticket.linked` accepts an empty provider, so `linear:BLA-733` and `BLA-733` are two tickets until a prefix mapping exists; `list --ticket BLA-733` matches both.
- Hooks, commit scanning and the MCP server reuse `internal/gitrepo` and the `task` ref parsers, so every surface writes the same repo ids.
