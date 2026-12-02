# ADR 0004: CLI and local storage

- Status: accepted
- Date: 2026-12-01

## Context

skein is one binary used by people (CLI), by harness hooks that fire on every session start, prompt and stop (often several at once, in separate processes), and by an MCP server. All of them write events to the device's ref ([ADR 0002](0002-git-sync.md)) and read folded state. ADR 0001 rules out cgo, and hooks need a fast start.

## Decision

**CLI:** [Cobra](https://github.com/spf13/cobra) for commands, flags, help and shell completion. Commands other than `init`, `version`, `help`, `completion`, `hook` and `mcp` fail with a pointer to `skein init` until the data directory exists.

**Configuration:** TOML via [`github.com/BurntSushi/toml`](https://github.com/BurntSushi/toml) (pure Go, no dependencies). The same library reads harness config such as `~/.codex/config.toml`, read-only. One TOML library, not two.

**Data directory:** one root, `~/.skein` (mode `0700`), overridden by `SKEIN_HOME` or `--home`:

| Path | Purpose |
|---|---|
| `config.toml` (`0600`) | device id and settings |
| `store.git/` | bare repo holding the event log ([spec](../spec/events.md)) |
| `store.lock` | lock file serialising writers |
| `sync.lock` | held by the one `skein sync` running ([ADR 0025](0025-sync-command.md)) |
| `sync.state` | when the last sync started and succeeded, and its last error ([ADR 0026](0026-background-sync.md)) |
| `hlc` | persisted HLC watermark |
| `index.db` | derived SQLite index; deletable, rebuilt from the log |
| `scan-state.json` | `skein scan`'s cache of parsed inputs; local, never synced, deletable ([ADR 0011](0011-transcript-scanner.md)) |
| `prices.json` | model prices `skein prices update` fetched; local, never synced, deletable ([ADR 0014](0014-model-price-table.md)) |
| `hook.log`, `hook.log.1` | errors of hooks, which fail silently; local, never synced, deletable ([ADR 0016](0016-hook-framework.md)) |

The same single root is used on every OS; skein does not split config, data and state across XDG or platform-specific directories.

**Device identity:** `skein init` creates the data directory, the bare `store.git` (`git init --bare`) and `config.toml`, in that order, so a directory with a `config.toml` always has its repository. The device id is a lowercase DNS label (`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`): it names the device's ref and is the last part of every HLC, so it can hold no `.` or `/`. It defaults to `<short-host>-<4 hex>` (the host name up to its first `.`, normalised to the label alphabet, plus a random suffix so two machines with the same host name differ) and can be chosen with `--device`. Running `init` again is idempotent: it keeps the device id and every ref, and fails when `--device` names a different id, since changing it would orphan the device's ref.

**Event store:** native `git` plumbing on `store.git`, without a working tree (ADR 0001: reuses the user's git, credentials and SSH config). A batch is written by staging its blob in a temporary index (`read-tree`, `update-index`, `write-tree`), `commit-tree`, then a compare-and-swap `update-ref refs/skein/dev/<me> <new> <old>`. A temporary index is preferred over `git fast-import` (which writes a packfile per commit) and over nested `mktree` calls (one per directory level). Every git call runs with `GIT_DIR` set to `store.git`, the variables of any enclosing repository removed, `GIT_TERMINAL_PROMPT=0`, `core.quotepath=false`, `core.autocrlf=false` and a fixed author and committer, so it works without a git identity or global config. Reads stream blobs through one `git cat-file --batch` per ref and validate each line with the spec's lenient read rules.

**Concurrency and clock:** writers take an exclusive [`github.com/gofrs/flock`](https://github.com/gofrs/flock) lock on `store.lock`. Under the lock a writer loads the persisted `hlc` watermark, stamps its events after it, writes the commit, saves the new watermark (temporary file, then rename) and only then updates the ref, so a failure between the two leaves the watermark ahead of the log, never behind it. Events are only stamped this way, never by a free-standing in-memory clock, so HLCs are strictly increasing across short-lived processes. Reading remote events advances the watermark too.

**Index:** [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) (pure Go) at `index.db`, folded incrementally from the log as a CRDT so the result does not depend on arrival order: per-field HLCs for last-writer-wins fields, link and unlink tables (tombstones, never deleted) for add/remove sets, cumulative usage rows keyed by `(harness, session, segment, model)` with retroactive adoption of unattached usage resolved in a view. Search uses FTS5. The index is never synced and can always be rebuilt. How it is folded and rebuilt is in [ADR 0005](0005-index-fold.md).

## Consequences

- No cgo anywhere: releases stay a plain cross-compile (ADR 0003).
- skein needs a `git` binary on `PATH`. Spawning git costs a few milliseconds per call, which fits the hook budget; `go-git` stays the fallback if that changes.
- Writers queue on one lock. Batches are small, so contention is short, and no git lock error or lost commit can come from concurrent hooks.
- Losing `index.db` loses nothing; it is rebuilt from the log.
- `modernc.org/sqlite` is slower than the C library; the data per user is small enough for this not to matter.
