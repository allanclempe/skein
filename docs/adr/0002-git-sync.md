# ADR 0002: Sync over git refs

- Status: proposed
- Date: 2026-11-28

## Context

skein must work fully offline and sync between a user's machines (and optionally a team) without requiring a skein server. Prior art: [git-bug](https://github.com/git-bug/git-bug) (issues as operation logs in git refs) and Entire checkpoints (`refs/entire/checkpoints/…`).

## Decision

1. **Data is an append-only event log**, not a database file. The local SQLite index is derived and never synced. See [the event spec](../spec/events.md).
2. **Each device writes only its own ref**, `refs/skein/dev/<device-id>`, in a local bare repo at `~/.skein/store.git`. Pushes are therefore always fast-forward; there is no git merge step.
3. **Readers fetch `refs/skein/dev/*`** and fold the union of all events. Data-level conflicts are settled by the fold rules (hybrid logical clocks, last writer wins for scalar fields, add/remove sets for links).
4. **The default remote is a dedicated private data repo** (for example `me/skein-data`), because tasks span repositories and include threads with no repository. Publishing summaries into a code repository is a later opt-in.
5. **Raw transcripts are not synced by default**; events carry pointers (harness, session id, path, device) and summaries.

Sync loop:

```bash
git push origin refs/skein/dev/<me>
git fetch origin '+refs/skein/dev/*:refs/skein/remote/*'
skein reindex
```

## Consequences

- Any git remote works, using the user's existing credentials: GitHub, GitLab, Gitea, a NAS over SSH, a bare repo in a synced folder.
- Custom refs need explicit refspecs and are invisible in hosting UIs. Hosts that restrict ref namespaces need a fallback to branches `skein/dev/<device>`.
- Growth is managed by batching events per sync and compacting a device's own ref (snapshot plus fresh orphan commit), which is safe because only that device writes it.
- Custom refs on a **public** repository are public. Encryption of event files (age) stays an option.
- Not real time; ticket and PR status are refreshed by whichever client is online, and shared as events.
- A future server is another sync target for the same events.
