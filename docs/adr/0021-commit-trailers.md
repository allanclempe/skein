# ADR 0021: Linking commits by their Skein-Task trailers

- Status: accepted
- Date: 2026-12-01

## Context

A commit names its task with a `Skein-Task: <id>` trailer, whether a git hook added it, an agent wrote it or a person typed it, and commits arrive locally or by `git pull`. Those commits must become `commit.linked` events ([spec](../spec/events.md)) without the person registering anything, without duplicate links, and without bringing back a link someone removed with `skein unlink --commit`. Discovering trailers is separate from installing git hooks, so a repository can be backfilled with no hook at all, and an opt-in hook has a backend to call.

## Decision

- **Trailer:** `Skein-Task: <value>`, read with `git log --format='%H%x00%(trailers:key=Skein-Task,valueonly=true,unfold=true,separator=%x1f)'`, so only the commit's trailer block counts and folded values are joined. The key matches in any case, as git's trailer parsing does. A commit may carry several trailers and link to several tasks; a task to any number of commits. Each value is trimmed and cut at its first whitespace, so `Skein-Task: <id> (note)` works; repeated values count once.
- **Values:** the canonical value is the task's full 26-character ULID; a unique suffix of 4 or more characters (a short id) is accepted too, resolved with `taskid.Resolve` against the tasks in the index at the time of the scan. A value that names no task or several is skipped and reported (`skein commits scan`) or logged (the hook), never guessed. A short id that becomes ambiguous later does not change a link already written.
- **Repo:** the canonical repo id of the repository read, from `internal/gitrepo` ([ADR 0008](0008-linking-refs.md)), so every clone and device writes the same `(repo, sha)`.
- **Never resurrect an unlink:** before writing, the writer reads every `commit.linked` ever folded for the repo, including those an `commit.unlinked` cancelled. A `(task, repo, sha)` with any prior link is left alone: active means already linked, cancelled means a person unlinked it and a trailer scan must not undo that. Only `(task, repo, sha)` never linked before is written.
- **One locked batch:** the links are decided and written inside `store.Append`, after `index.SyncLocked` folds what other processes appended, so a post-commit hook and a scan running together write each link once. The batch is folded into the index straight away.
- **`skein commits scan [--repo <dir>] [--all] [--since <date>] [--json]`** reads `git log --grep='^Skein-Task:' -i` over `HEAD`, or `--all` refs, optionally `--since` (any date git reads), in the repository `--repo` names (a directory, default the current one; unlike `link --repo`, which names a repo id, a scan needs a local clone). It prints what it linked, the values it skipped, and how many pairs were already linked or left unlinked. Running it again writes nothing.
- **`skein hook git post-commit`** links `HEAD` of the repository it runs in. It lives under `skein hook`, so it is exempt from the init check and does nothing before `skein init`; it reads `HEAD`'s trailers first and returns without opening the index when there are none; it always exits 0, prints nothing and logs errors and skipped values to `hook.log`, within a 5 second budget. Any other git hook name is logged and ignored ([ADR 0022](0022-git-hooks.md) adds `commit-msg`).

## Consequences

- Backfilling a repository is one command, and works the same for pulled commits as for local ones.
- A commit unlinked from a task cannot be linked back to it by a scan or the hook; `skein link --commit` still can, as an explicit act.
- A link that a device writes concurrently with an unlink elsewhere survives (OR-set, ADR 0008), and later scans then see it as linked.
- Installing git hooks and adding trailers are out of scope here (see [ADR 0022](0022-git-hooks.md)), as is rewriting history; a rebased commit has a new SHA and is linked again by its trailer, the old SHA's link stays.
