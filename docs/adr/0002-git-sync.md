# ADR 0002: Sync over git refs

- Status: accepted
- Date: 2026-11-28 (accepted 2026-12-01, aligned with event spec v0.1)

## Context

skein must work fully offline and sync between a user's machines (and optionally a team) without requiring a skein server. Prior art: [git-bug](https://github.com/git-bug/git-bug) (issues as operation logs in git refs) and Entire checkpoints (`refs/entire/checkpoints/…`).

## Decision

1. **Data is an append-only event log**, not a database file. The local SQLite index is derived and never synced. See [the event spec](../spec/events.md).
2. **Each device writes only its own ref**, `refs/skein/dev/<device-id>`, in a local bare repo at `~/.skein/store.git`. Pushes are therefore always fast-forward; there is no git merge step.
3. **Each commit adds one batch of events** as a new blob, `events/YYYY/MM/DD/<ulid>.jsonl` (one JSON envelope per line; `<ulid>` is the first event's id, the date the UTC date of its `hlc`). Existing blobs are never changed, so readers can read only what a commit added.
4. **Other devices' refs are fetched into `refs/skein/remote/<device-id>`.** Readers read `refs/skein/dev/<me>` plus every `refs/skein/remote/*` except `refs/skein/remote/<me>` (the pushed copy of their own ref), and fold the union of all events. Data-level conflicts are settled by the fold rules (hybrid logical clocks, last writer wins for scalar fields, add/remove sets for links).
5. **Reads are lenient.** An event from a newer client (newer `v`, unknown `type`) is skipped with a warning, not treated as corruption, so devices on different skein versions keep syncing. A malformed envelope is an error. Writes are strict.
6. **The default remote is a dedicated private data repo** (for example `me/skein-data`), because tasks span repositories and include threads with no repository. Publishing summaries into a code repository is a later opt-in.
7. **Raw transcripts are not synced by default**; events carry pointers (harness, session id, path, device) and summaries.

Sync loop, as `skein sync` runs it ([ADR 0025](0025-sync-command.md)):

```bash
git push <remote_url> refs/skein/dev/<me>:refs/skein/dev/<me>         # fast-forward only
git fetch <remote_url> '+refs/skein/dev/*:refs/skein/remote/*'        # forced: compacted refs are taken as they are
# then an incremental reindex, which advances the HLC watermark past the fetched events
```

With `ref_mode = "branch"` the remote side is the branch `refs/heads/skein/dev/<me>`, fetched with `+refs/heads/skein/dev/*:refs/skein/remote/*`.

How the local store, clock and index are built is in [ADR 0004](0004-cli-and-local-storage.md).

## Consequences

- Any git remote works, using the user's existing credentials: GitHub, GitLab, Gitea, a NAS over SSH, a bare repo in a synced folder.
- Custom refs need explicit refspecs and are invisible in hosting UIs. Hosts that restrict ref namespaces use branches `skein/dev/<device>` instead (`ref_mode = "branch"`); that is only a different remote refspec, mapped into the same `refs/skein/remote/*` locally.
- Growth is managed by batching events per sync and compacting a device's own ref (snapshot plus fresh orphan commit), which is safe because only that device writes it. Readers detect the rewrite (the old tip is no longer an ancestor) and re-read that ref in full.
- Custom refs on a **public** repository are public; `skein sync remote set` refuses a remote it finds public unless `--allow-public` (ADR 0025). Encryption of event files (age) stays an option.
- Not real time; ticket and PR status are refreshed by whichever client is online, and shared as events.
- A future server is another sync target for the same events.
