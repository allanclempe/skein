# ADR 0030: Global git hooks for every repository

- Status: accepted
- Date: 2026-12-01

## Context

[ADR 0022](0022-git-hooks.md) installs the `commit-msg` and `post-commit` hooks per repository, so a developer working across many clones has to opt each one in. Git reads a global `core.hooksPath` for every repository, but that setting replaces `.git/hooks/` outright: a repository's own hooks stop running unless the global hooks run them. It is also a setting other tools and people use for their own shared hooks, and it may already be set.

## Decision

- **`skein hooks install git --global`** writes POSIX `commit-msg` and `post-commit` scripts to `~/.skein/git-hooks` (always under the user's home directory, whatever `SKEIN_HOME` is) and runs `git config --global core.hooksPath ~/.skein/git-hooks` (as an absolute path). Running it again updates the scripts in place and changes nothing else. `--dry-run` reports the change without writing it.
- **Local hooks first.** Each global script runs the repository's own `<git-common-dir>/hooks/<name>` first when it is executable, with the hook's arguments, and keeps its exit status; `commit-msg` runs skein only when that hook accepted the message. Then it runs `skein hook git <name>` with output discarded and `|| true`, and exits with the local hook's status. A failing local hook still fails the commit; skein never does.
- **No double run.** When the repository's own hook is skein's per-repository hook (its `# skein-hook:` marker), that hook already chains `<name>.skein-chained` and runs skein, so the global script runs it and does not run skein again: one trailer, one `skein hook git post-commit`. Linking is idempotent anyway ([ADR 0021](0021-commit-trailers.md) writes one `commit.linked` per task and commit), and `--if-exists doNothing` keeps one trailer. A local hook carrying the global marker (a copy of the global script) is never run, so it cannot recurse.
- **Per-repository install under the global path.** With the global `core.hooksPath` pointing at `~/.skein/git-hooks`, `skein hooks install|uninstall|status git` still works on the repository's own `.git/hooks`, which the global scripts run.
- **An existing global `core.hooksPath` is never changed or chained into.** When it points anywhere else, install refuses, prints the one line to add to that directory's hooks, as ADR 0022 does for `.husky`, and changes nothing. `uninstall --global` removes skein's scripts and `~/.skein/git-hooks` (kept, with a warning, when other files are in it), and unsets the global `core.hooksPath` only while it still points there; no other setting is touched.
- **Status.** `skein hooks status git` reports the repository's hooks, when run in one, and the global hooks, with a warning when the global `core.hooksPath` does not point at them.
- **Opt-out and precedence.** `git config --local skein.trailers false` turns trailers off for one repository while its local hooks keep running; `SKEIN_NO_TRAILER=1` for one commit. A repository-local `core.hooksPath` (Husky, lefthook) takes precedence over the global one, so those repositories run their own hooks only and need ADR 0022's one-line edit; that case is out of scope here.
- `--global` applies only to git hooks; `--scope` is still refused for them.

## Consequences

- One command sets up trailers for every repository of the user, opt-in as before; bare `skein hooks install` still never touches git.
- The global hooks cost every commit a `git rev-parse` and a short-lived skein process, which does nothing before `skein init` and gives up after 5 seconds.
- Users who already manage a global hooks directory keep it and add two lines by hand.
- No new event type: the trailer and ADR 0021's `commit.linked` carry everything.
