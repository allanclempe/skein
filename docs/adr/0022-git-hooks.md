# ADR 0022: Opt-in git hooks that add Skein-Task trailers

- Status: accepted
- Date: 2026-12-01

## Context

[ADR 0021](0021-commit-trailers.md) links a commit to the tasks its `Skein-Task` trailers name, but someone still has to write the trailer and set up the `post-commit` hook. Commits made in an agent session or on a task's branch should carry the trailer and be linked as they are made, without ever aborting a commit, clobbering a repository's own hooks, or creating tasks from commits. Hooks change how a repository behaves for everyone committing in it, so they must be a per-repository choice.

## Decision

- **Hooks:** `commit-msg` adds the trailer and `post-commit` links the commit (ADR 0021). `commit-msg`, not `prepare-commit-msg`: it sees the message the person actually wrote (after the editor, after `-m`, `-F` or `--amend`), so it can tell an empty message from a real one, and it runs for every commit that runs hooks. `git commit --no-verify` skips both.
- **`skein hook git commit-msg <file>`** leaves the message alone, in this order, when `SKEIN_NO_TRAILER=1`; `git config --bool --get skein.trailers` is `false`; any of `MERGE_HEAD`, `rebase-merge`, `rebase-apply`, `CHERRY_PICK_HEAD` or `REVERT_HEAD` exists at `git rev-parse --git-path` (their messages are not the person's own); or the message is empty after `git stripspace --strip-comments`, with the `git commit -v` diff below the scissors line cut off first, so git still aborts an empty commit. Only then does it open the data directory. The task is `SKEIN_TASK` (a full id or unique short id; one naming no task or several is logged) else the read-only resolution of ADR 0009 (`Recorder.Peek`, as `skein resolve --read-only`) for the session in the environment (`SKEIN_SESSION` with `SKEIN_HARNESS`, else `CLAUDE_CODE_SESSION_ID` as `claude`, else `CODEX_THREAD_ID` as `codex`), the repository's branch and linked worktree. A resolution that would create a task for a ticket key counts as none: a commit never creates a task and records nothing but the trailer. The trailer is added with `git interpret-trailers --in-place --if-exists doNothing --trailer "Skein-Task: <ULID>"`, always the full 26-character id, so a message that already names a task (an `--amend`, a person's choice) is kept. Like every `skein hook`, it exits 0, prints nothing, logs to `hook.log`, does nothing before `skein init` and gives up after 5 seconds.
- **Installer:** `skein hooks install|uninstall|status --harness git`, with the harness also accepted as an argument (`skein hooks install git`) for every harness. `git` is not a harness that `Detect` finds: bare `skein hooks install` never sets up git hooks, and `--scope` is refused for it. It works on the repository the command runs in, writing `commit-msg` and `post-commit` into `git rev-parse --git-path hooks`, which is shared by the repository's linked worktrees.
- **Scripts:** POSIX `#!/bin/sh`, marked by a `# skein-hook: <command>` line that install updates in place and uninstall recognizes. Each runs `<name>.skein-chained` first when it is executable, keeps its exit status, runs skein with output discarded and `|| true` (for `commit-msg` only when the chained hook accepted the message), and exits with the chained status. A missing binary, a missing data directory or a failing skein never fails a commit; a chained hook's failure still does, as it did before.
- **Chaining:** an existing hook that is not skein's is renamed to `<name>.skein-chained` on install and renamed back on uninstall. When both exist and neither is skein's, install refuses rather than guess. Uninstall removes only skein's scripts.
- **Tracked hook directories:** when `core.hooksPath` points outside the git directory (`.husky`, a shared hooks directory), the hooks are the project's, versioned or shared, so install refuses and prints the one line to add to each hook; status warns. A global `core.hooksPath` installer came later, in [ADR 0030](0030-global-git-hooks.md).
- **Opt-out:** `git config --local skein.trailers false` per repository, `SKEIN_NO_TRAILER=1` per commit; uninstall removes the hooks altogether.

## Consequences

- Commits in an agent session or on a task's branch are linked as they are made, with no data written at `commit-msg` time; `post-commit` writes the `commit.linked` event.
- Unresolved commits, merges, rebases, cherry-picks and reverts are left exactly as git makes them. A rebase keeps the trailers commits already carry, and ADR 0021 links the new SHAs.
- Repositories using Husky or another `core.hooksPath` need a one-line manual edit.
- No new event type: the trailer is the commit's own data and the link is ADR 0021's `commit.linked`.
