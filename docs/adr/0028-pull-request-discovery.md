# ADR 0028: Discovering and refreshing GitHub pull requests

- Status: accepted
- Date: 2026-12-01

## Context

[ADR 0027](0027-derived-task-state.md) derives a task's status from `pr.linked` and `pr.refreshed`, but nothing writes `pr.refreshed`, and pull requests are linked only by hand with `skein link --pr`. The branch a session runs on is already in `thread.seen` (`repo`, `branch`), so the pull requests of a task can be found without asking anyone. Whatever finds them must stay silent offline or without credentials, never hold up a sync, and write each fact once, so the derived status, and its merge point in particular, stays the same on every device.

## Decision

- **GitHub only, GraphQL over `net/http`.** `internal/pr` defines a `Provider` interface and a GitHub client with the standard library: one POST to `https://api.github.com/graphql` (`https://<host>/api/graphql` for a GitHub Enterprise host, any host whose name contains `github`, as `skein link` names the provider) per repository and per 25 aliases, each alias a branch (`pullRequests(headRefName:)`, newest 20) or a linked pull request (`pullRequest(number:)`), with the repository's `defaultBranchRef`. Branch names travel as GraphQL variables. Each request times out after 5 seconds and a whole refresh after 30. No API SDK.
- **Tokens:** `GH_TOKEN`, else `GITHUB_TOKEN`, else `gh auth token --hostname <host>` (5 second timeout, prompts disabled), looked up once per host per run. None of them, `gh` missing or not logged in, and a 401 are `ErrNoCredentials`. skein stores no token.
- **What is asked.** The covered tasks are the open ones, every task with `--all`, or one with `--task` (closed or not). For each, the branches of the threads whose current segment is on it, from `thread.seen`'s canonical `repo` and `branch`, so discovery works on any device and after the worktree is deleted; only a thread seen without `repo` falls back to `git -C <cwd> remote get-url origin`, when that directory still exists. `main`, `master` and detached threads are not asked about; the default branch is skipped once the answer names it. Linked pull requests of the provider are asked about by number unless already folded as `merged`, the one terminal state. Nothing to ask means no token lookup and no request.
- **What is written,** in one `Store.Append` batch, decided under the store lock after `SyncLocked`, so concurrent refreshes write each fact once:
  - `pr.linked` for each pull request from a task's branch that the task has never linked. Pull requests from forks (`isCrossRepository`) are ignored, and so is a pull request already `merged` when found: a branch name reused after an old merge must not mark a new task done. Every task whose threads ran on the branch gets the link.
  - **A link the user removed is never re-linked:** discovery infers links, so, as for commit trailers ([ADR 0021](0021-commit-trailers.md)), a `(task, provider, repo, number)` that was ever linked is skipped, active or unlinked.
  - `pr.refreshed` for each pull request with an active link whose `(state, draft, title)` differs from the folded one, with `draft` only when open and the envelope naming the linked task with the smallest id. A repeated answer writes nothing, which is what keeps ADR 0027's merge point from moving past later work.
- **Rate limits.** A 403 or 429 with `X-RateLimit-Remaining: 0` or `Retry-After`, or a `RATE_LIMITED` GraphQL error, stops the refresh and records `X-RateLimit-Reset` (else `Retry-After`, else a minute) in `~/.skein/pr.state`; no request is sent before it. A repository GitHub does not show with the token is skipped; any other failure (offline, timeout, 5xx) stops the refresh. None of them is an error.
- **`~/.skein/pr.state`** is JSON, mode 0600, written atomically: `last_attempt_at` (the last refresh that asked GitHub), `rate_limited_until` and `last_error`. It is this device's bookkeeping, like `sync.state`: not an event, never synced.
- **`skein pr refresh [--task <id>] [--all] [--verbose]`** runs on demand, ignoring the TTL but not the rate limit. It prints what it linked and refreshed, or that pull requests are up to date; without credentials, offline or rate limited it prints nothing and exits 0, and `--verbose` says why and what was skipped, on stderr.
- **Sync refreshes too.** A `skein sync`, foreground or `--background` ([ADR 0026](0026-background-sync.md)), that reached its remote ends with a refresh when `pr.state` shows none within 5 minutes and no rate limit. It runs after `sync.lock` is released, prints what changed only in the foreground and not with `--quiet`, and never fails or slows the sync beyond its 30 second budget: every failure, a panic included, is dropped. A sync that fails, offline in particular, does not refresh.

## Consequences

- With a token or `gh` logged in, a task gets its pull request and moves to `in review` and `done` without `skein link`, on every device once synced, and a device that is offline or has no credentials derives the same status from the events.
- A device that ends no session and never syncs never refreshes; `skein pr refresh` is the manual way.
- A pull request opened and merged between two refreshes is never linked by discovery; `skein link --pr` links it, and the next refresh records its state.
- GitLab, Bitbucket and tracker tickets are not refreshed; `list`, `show` and the MCP tools never touch the network.
