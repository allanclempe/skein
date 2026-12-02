# ADR 0026: Background sync after sessions end

- Status: accepted
- Date: 2026-12-01

## Context

[ADR 0025](0025-sync-command.md) gives `skein sync`, but it only runs when someone remembers to. Running `git push`/`git fetch` inline in a `Stop` hook would hold the session up for as long as the network takes, and print errors whenever the device is offline or the credentials need a prompt. `[sync] auto_sync` and `min_interval_secs` were already read and validated, with nothing behind them.

## Decision

- **Triggered by the session-end worker, after it records usage.** `Stop` and `SessionEnd` already hand the transcript to a detached worker (`skein hook <harness> <event> --worker`, [ADR 0017](0017-claude-code-live-capture.md), [ADR 0018](0018-codex-live-capture.md)). Once that worker has recorded the session's usage and summary, it starts `skein sync --background` detached, so the sync pushes the events just written. The hook itself does nothing more: its synchronous path is unchanged. The worker spawns a new process instead of syncing in-process, so the sync is bounded by its own git timeouts rather than the worker's two-minute budget and the store is closed before the network is touched. A `Stop` whose transcript cannot be found starts no worker, and so no sync; the next one will.
- **Started only when it would run.** The worker starts the sync only when `remote_url` is set, `auto_sync` is on (the default) and `sync.state` shows no sync started within `min_interval_secs` (default 30). The check reads without the lock; `--background` checks again under it.
- **One detach helper.** The process is started with `hooks.SpawnDetached`, the helper the hook already uses for its worker (`Setsid` on Unix; `DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP` on Windows; stdio on the null device). `internal/sync` does not get a second copy.
- **`skein sync --background`** never writes to stdout or stderr and always exits 0, even before `skein init` (the init guard is skipped for it) and on a panic. It skips, without touching `sync.state`, when no remote is set, when `sync.lock` is held (`gofrs/flock` non-blocking `TryLock`), or when the last attempt started within `min_interval_secs`. Otherwise it records the attempt, pushes and fetches as `skein sync` does, and records the outcome. It cannot be combined with `--push-only` or `--fetch-only`.
- **`~/.skein/sync.state`** is JSON, mode 0600, written atomically and only while `sync.lock` is held: `last_attempt_at`, `last_success_at`, and `last_error` (the error text, `""` after a success). Every sync records it, foreground ones too, so a manual `skein sync` also resets the debounce. Offline remotes, refused credentials (git never prompts), timeouts and diverged refs all land in `last_error`. A last attempt in the future (a clock set back) does not hold syncs off. The file is this device's bookkeeping, like `hook.log`: not an event, never synced, so `docs/spec/events.md` is unchanged.
- **`skein sync status`** prints the remote, its ref mode, whether auto sync is on and its interval, and from `sync.state` the last attempt, the last success and the last error.

## Consequences

- Devices stay in step without anyone running `skein sync`, at most one sync per `min_interval_secs`, and the session never waits on the network.
- Background failures are silent by design; `skein sync status` is where to look. There is no retry queue: the next session end tries again.
- No daemon, launchd or systemd unit: a device that ends no session does not sync on its own.
