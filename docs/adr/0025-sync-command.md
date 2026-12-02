# ADR 0025: Syncing through one git remote

- Status: accepted
- Date: 2026-12-01

## Context

[ADR 0002](0002-git-sync.md) settles that devices sync by pushing their own ref to a git remote and fetching the others'. It leaves open how the remote is configured, what to do on hosts that refuse custom refs, how credentials and failures are handled when nobody is at a terminal, and how a user is kept from pushing their work history to a public repository by mistake.

## Decision

- **One remote, in `config.toml`.** `[sync] remote_url` names the remote, any URL git accepts (SSH, https, `file://`, a path). v1 has one sync remote, referred to as `origin`; skein passes the URL to `git push`/`git fetch` directly instead of writing a `remote.origin` section into `store.git/config`, so `config.toml` is the only place it lives. `skein sync remote set <url>`, `show` and `remove` manage it; defaults are not written.
- **Two ref modes.** The local ref is always `refs/skein/dev/<me>`; only where it goes on the remote changes:

  | `ref_mode` | push (fast-forward only) | fetch (forced) |
  |---|---|---|
  | `custom` (default) | `refs/skein/dev/<me>:refs/skein/dev/<me>` | `+refs/skein/dev/*:refs/skein/remote/*` |
  | `branch` | `refs/skein/dev/<me>:refs/heads/skein/dev/<me>` | `+refs/heads/skein/dev/*:refs/skein/remote/*` |

  Custom refs stay out of hosting UIs; branch mode is for hosts that accept only branches and tags. There is no auto-detection: when a push in custom mode is refused for the ref itself (`[remote rejected]`, `funny refname`, a `deny` or `hidden ref` message), the error names `skein sync remote set <url> --ref-mode branch` and the branch it would push to.
- **Push fast-forward only, fetch forced.** Only this device writes its ref, so a non-fast-forward push means another device uses the same id or the data directory was recreated; it fails with that explanation and nothing is forced. The fetch is forced into `refs/skein/remote/*` so a ref its device compacted or rewrote is taken as it is; the read then reports it as reset and the index rebuilds (ADR 0005). Fetches do not prune: a ref deleted on the remote stays in the local store, since its events may exist nowhere else. The pushed copy of the device's own ref is fetched into `refs/skein/remote/<me>`, which readers ignore.
- **`skein sync`** pushes, fetches, then folds the new events into the index with the incremental `index.Sync`, which also advances the HLC watermark (`Store.ObserveHLC`) past the newest fetched event, so later local events sort after every device's. `--push-only` skips the fetch and the reindex, `--fetch-only` the push, `--quiet` prints only warnings and errors. A device with no events yet pushes nothing.
- **Never prompts, never hangs.** Every git call that may reach the remote runs on `store.git` with the isolated environment of ADR 0004 plus `GIT_TERMINAL_PROMPT=0`, `SSH_ASKPASS_REQUIRE=never`, `GCM_INTERACTIVE=never` and `-c credential.interactive=never`, and is killed after 30 seconds. The user's own credentials, SSH keys and credential helpers still apply when they can answer without asking.
- **One sync at a time.** A sync holds `~/.skein/sync.lock` (`gofrs/flock`, non-blocking `TryLock`) and fails with "another skein sync is running" when it is held. It is separate from `store.lock`, so local writers are not held up by the network.
- **Public repositories are refused.** `remote set` sends an unauthenticated `GET https://<host>/<path>.git/info/refs?service=git-upload-pack` (10 s timeout, no credentials, userinfo dropped) for https URLs on any host and for SSH URLs on github.com, gitlab.com and bitbucket.org, which serve the same path over https. 200 means public: the URL is refused unless `--allow-public`, and allowed with a warning. 401, 403 and 404 mean private. A network error or any other status is unknown, and the output says it could not check and asks the user to make sure it is private. Local paths, `file://` and SSH to other hosts are not probed.
- **A dedicated data repository is expected.** `remote set` lists the remote (`git ls-remote`) and warns when it has refs outside `refs/skein/` and `refs/heads/skein/`. A remote that cannot be listed (offline, no credentials yet) is still set, with a warning.
- **Background sync is configuration only here.** `auto_sync` (default true) and `min_interval_secs` (default 30) are read and validated; [ADR 0026](0026-background-sync.md) runs a sync in the background after sessions end.

## Consequences

- Two devices converge on the same index by running `skein sync` on each, with any git host and no server.
- A host that rejects custom refs needs one `remote set --ref-mode branch`; the branches then show in its UI.
- A device id reused on two machines is detected at push time instead of silently overwriting history.
- A user can still sync to a public repository, but only by saying so.
