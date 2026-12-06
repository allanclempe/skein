# skein

> A skein is a loosely coiled bundle of threads.

`skein` keeps the threads of AI coding harnesses (Claude Code, Codex, OpenCode, Cursor…) bundled into **tasks**, so you and your agents can find old work, resume it, and see what it cost.

- **Offline first.** Everything lives on your machine. Sync is optional and works through any git remote you already have, with no server required.
- **Not a tracker.** A task *links* to tracker tickets (Linear, Jira, GitHub Issues), pull requests and commits; it never replaces them.
- **Memory for agents.** An MCP server lets agents search past tasks and threads, read their handoff summaries, and resume sessions.
- **Costs included.** Tokens per model, cost (reported or estimated), and agent runtime, added up per task.

> Status: early design. Nothing usable yet. See [docs/concept.md](docs/concept.md).

## Install

Releases publish binaries for macOS, Linux and Windows on `amd64` and `arm64`.

On macOS or Linux, the install script downloads the latest release, checks its SHA-256 checksum and installs `skein` into `~/.local/bin`:

```bash
curl -fsSL https://raw.githubusercontent.com/allanclempe/skein/main/scripts/install.sh | sh
```

Set `SKEIN_VERSION` (e.g. `v0.1.0`) to pin a release and `SKEIN_INSTALL_DIR` to install elsewhere:

```bash
curl -fsSL https://raw.githubusercontent.com/allanclempe/skein/main/scripts/install.sh | SKEIN_VERSION=v0.1.0 SKEIN_INSTALL_DIR=/usr/local/bin sh
```

With Go 1.27+ (any OS):

```bash
go install github.com/allanclempe/skein/cmd/skein@latest
```

On Windows without Go, download `skein_windows_<arch>.zip` from the [releases page](https://github.com/allanclempe/skein/releases) and put `skein.exe` on your `PATH`.

Check the install with `skein version`.

Then set up this machine once:

```bash
skein init                 # creates ~/.skein (or $SKEIN_HOME) with a generated device id
skein init --device laptop # or pick the device id yourself
```

Work with tasks:

```bash
skein new Export invoices as CSV   # prints the task's short id, e.g. 1v6r4xna
skein list                          # open tasks, newest first, with status, cost and runtime (--all, --closed, --state in-review, --ticket BLA-733, -q "invoice timezone", --limit 10)
skein find invoice timezone         # search tasks, unattached threads and local prompts, with resume commands (--threads, --tasks, --unattached, --harness, --repo, --branch)
skein ps                            # live and recent sessions grouped by repo/worktree/branch with state, focus anchor or resume command, and shared-checkout warnings (--live, --all, --since 7d)
skein statusline                    # fast (<10 ms) one-line readout for Claude Code statusLine, tmux or shell prompts (--summary for live counts)
skein log --since yesterday         # standup-style rollup grouped by task plus untasked sessions
skein show 1v6r4xna                 # status, tickets, PRs and their status, commits, threads with resume commands, tokens, runtime and cost per model and thread
skein cost                          # tokens, runtime and cost reconciled in three buckets: tasks, untasked (by repo/branch), and ad-hoc (--by thread|model, --task 4xna, --since 7d)
skein thread detach <session>       # detach a session back to acknowledged ad-hoc (stays untasked across resumes)
skein thread move <session> 4xna    # reassign a session's segments to another task (--untasked for ad-hoc, --segment <id> for one segment)
skein thread turns <session>        # list a local session's turns with UTC timestamps and current task attribution
skein thread split <session> --at 3 4xna  # backdate a segment split at a 1-based turn or RFC 3339 timestamp (--untasked for ad-hoc)
skein rename 4xna CSV invoice export
skein close 1v6r4xna                # and skein reopen 1v6r4xna
skein link 4xna --ticket linear:BLA-733 --pr '#88' --commit HEAD
skein unlink 4xna --pr '#88'
skein new Timezone fix --ticket BLA-740  # create and link at once
```

Each task has a status derived from its lifecycle events and its pull requests' last refreshed status (`pr.refreshed`): `done` when closed, or when a linked pull request is merged, none is open or a draft, and no session has started work on it since; `in review` while a linked pull request is open and not a draft; `active` otherwise. It is computed from the local index on every read, never written as an event, and never closes a task: a merged task stays open, and hooks and `skein resolve` still treat it as open, until `skein close` ([ADR 0027](docs/adr/0027-derived-task-state.md)).

Pull requests on GitHub are found and kept up to date on their own:

```bash
skein pr refresh            # link the pull requests of task branches, refresh linked ones
skein pr refresh --task 4xna --verbose   # one task; --all includes closed tasks
```

`skein pr refresh` asks GitHub's GraphQL API about the branches the open tasks' threads ran on (skipping `main`, `master` and the default branch) and the pull requests linked to them, links each pull request newly found (`pr.linked`), and records a `pr.refreshed` only when its state, draft flag or title changed, so every device derives the same status from the synced events, offline. A pull request already merged or closed when found is linked only if it was opened once the task's work on that branch had started, so an old pull request of a reused branch name is left out; one you unlinked is never linked again. The token is `GH_TOKEN`, else `GITHUB_TOKEN`, else `gh auth token`; without one, offline, or while GitHub's rate limit holds, it prints nothing and exits 0. A `skein sync` that reaches its remote, in the foreground or the background, ends with a refresh at most once every 5 minutes (`~/.skein/pr.state`), and a refresh never fails the sync ([ADR 0028](docs/adr/0028-pull-request-discovery.md)).

Triage the threads no task claims in batches:

```bash
skein inbox                          # proposals: threads likely to be one piece of work, the open task they match, why, and their cost
skein inbox accept p5a9b3393         # attach to the matched task, or to a new task with the proposed title
skein inbox accept p5a9b3393 --task 4xna      # or --title "Invoice export"
skein inbox dismiss pfc37edc5 p0c1d2e3f       # hide them on every device; skein inbox restore <session> brings one back
skein inbox attach <session> 4xna    # attach one thread to a task
```

On a terminal, `skein inbox` opens an interactive triage: `a`/`d` accept or dismiss the group under the cursor, `A` accepts every undecided group, `e` expands a group into its threads, `s` splits a thread into its own group, `m` fuzzy-picks an existing task, `r` renames the new task, `w` writes every decision in one batch and `q` quits without writing anything. A proposal that changed since it was listed refuses the whole write; `ctrl+r` reloads. `--no-tui`, `--json` or a piped output print the list instead ([ADR 0031](docs/adr/0031-inbox-tui.md)).

Threads are grouped by a shared feature branch, the files they edited, similar summaries, the same repository and close start times; a proposal's ID is made from its threads, so it never names a different group after new threads arrive. Attaching counts the usage the threads reported before they had a task toward it ([ADR 0023](docs/adr/0023-inbox-triage.md)).

With the hooks installed, a Claude Code session that is on no task is asked once, when it stops, to attach itself: once its cost reaches $0.25 or it has 4 prompts, Claude Code shows `[skein] This session is on no task (~$0.42, 6 turns). Likely "Invoice export": skein inbox attach <session> 4xna` (or `skein inbox` when no open task matches). It never blocks the session, attaches nothing itself, and lags one turn behind, since it reads what the previous stop recorded. Codex sessions are not asked ([ADR 0024](docs/adr/0024-attach-nudge.md)):

```toml
[inbox]
prompt_min_cost_usd = 0.25   # ask once the session's unattached cost reaches this
prompt_min_turns = 4         # or once it has this many prompts
```

`--ticket` takes `provider:key`, a bare key or a Linear or Jira issue URL; `--pr` a pull request URL, `owner/repo#N` or `#N`; `--commit` a SHA, `HEAD`, a branch or `<repo>@<sha>`. `#N` and bare commits refer to the git repository you run in, or to `--repo`.

A task is named by its full id or any unique suffix of 4 or more characters. Every command takes `--json`.

Task resolution, which the harness hooks use, finds a session's task by itself: its own segment, else the branch or linked worktree it runs in, else a ticket key in the branch name. Ticket keys are only recognised for prefixes configured in `~/.skein/config.toml`:

```toml
[tickets]
prefixes = { BLA = "linear", OPS = "jira" }

[resolve]
auto_create = true   # create "BLA-733: export csv" for feat/bla-733-export-csv when no task has the key
ignore_branches = ["main", "master", "develop", "trunk", "HEAD"]   # supports globs like "wip*", "*/working", "dev/**"

[index]
index_prompts = true # index redacted local prompts for `skein find` (never synced; pruned when transcripts are deleted)
```

Hooks run `skein resolve --harness claude --session <id>` (`--cwd` and `--branch` default to where it runs). It records the outcome once, creating the ticket's task when needed, and prints JSON with a context line, or the line alone with `--format context`:

```
[skein] Task "BLA-733: export csv" (1v6r4xna) · BLA-733 · PR #88 (open)
        1 earlier thread · last: "pagination done" · ~$3.10 so far
```

`--read-only` resolves without writing anything.

`skein scan` backfills sessions the hooks missed from the transcripts harnesses leave on disk: threads they never saw, usage totals that changed and the handoff summaries of idle sessions, in one batch. Files unchanged since the last scan are skipped (`~/.skein/scan-state.json`, a local cache); `--full` re-parses everything, `--source` and `--path` narrow what is read, `--dry-run` writes nothing. Running it again records nothing new. Sources: `claude` reads Claude Code sessions from `$CLAUDE_CONFIG_DIR/projects` (default `~/.claude/projects`), subagents included, with per-model tokens, active runtime and the cost Claude Code itself reports when it is current ([ADR 0012](docs/adr/0012-claude-code-transcripts.md)). `codex` reads Codex sessions from `$CODEX_HOME/sessions` and `$CODEX_HOME/archived_sessions` (default `~/.codex`), subagents included, with per-model tokens (input net of cached input) and active runtime; Codex reports no cost, so it is estimated at read time ([ADR 0013](docs/adr/0013-codex-rollouts.md)). `agy` reads Antigravity CLI conversations from `~/.gemini/antigravity-cli/brain` (with workspace, branch, repo and parent links from `conversation_summaries.db` and `history.jsonl` fallback), subagents, prompts and turns included, pricing Gemini thinking-level suffixes at read time ([ADR 0039](docs/adr/0039-antigravity-cli.md)).

Where a harness reports no cost, skein estimates it at read time from a price table in USD per million tokens ([ADR 0014](docs/adr/0014-model-price-table.md)): a snapshot of [LiteLLM](https://github.com/BerriAI/litellm)'s prices built into skein, the newer `~/.skein/prices.json` that `skein prices update` fetched, and overrides in `config.toml` over both. Nothing is fetched in the background. `skein prices show <model>` shows the price used for a model as harnesses name it (`claude-opus-5-5[1m]`, `openai/gpt-6-luna`), `skein prices list --filter <text>` lists the table. Models the table lacks are left unpriced, never guessed.

Costs are priced when shown, never stored ([ADR 0015](docs/adr/0015-cost-at-read-time.md)): `$3.10` is what the harness reported, `~$3.10` includes an estimate, `?` is usage no price covers (never `$0.00`), and `$3.10 + ?` means part of it is unpriced. A price added to `config.toml` or fetched by `skein prices update` shows up on the next `skein show` or `skein cost`. `skein cost --json` prints every breakdown per task, thread and model with exact tokens, `runtime_ms`, `cost_usd` and the `estimated` and `unknown` flags.

```toml
prices_url = "https://mirror.example.com/litellm.json"   # top-level key: the source of `skein prices update`

[prices."claude-opus-5-5"]   # USD per million tokens; fields left out keep the table's price
input = 4
output = 20
cache_read = 0.2
cache_write = 5
cache_write_1h = 8
```

`skein hooks install` sets up every harness installed for this user (Claude Code when `~/.claude` exists, Codex when `~/.codex` does, Antigravity CLI when `~/.gemini/antigravity-cli` does) to run skein's hooks on session start, prompt submit, stop and session end; `--harness claude|codex|agy` picks one. Claude Code's go in `~/.claude/settings.json` (`$CLAUDE_CONFIG_DIR` when set), or with `--scope project|local` in the project's `.claude/settings.json` or `.claude/settings.local.json`. Codex's go in `~/.codex/hooks.json` (`$CODEX_HOME` when set), or with `--scope project` in the project's `.codex/hooks.json`. Antigravity CLI's go in `~/.gemini/config/hooks.json` or `.agents/hooks.json` under the `"skein"` entry (`SessionStart`, `PreInvocation`, `Stop`; [ADR 0039](docs/adr/0039-antigravity-cli.md)). It keeps every other setting and hook, appends its own groups after the existing ones and updates them in place when run again, and `skein hooks uninstall` removes only them; `skein hooks status` shows what is installed, `--dry-run` writes nothing. Hooks run bare `skein` when it is on `PATH`, else this executable's path (`--binary` to choose). A hook never fails the session: it always exits 0, prints nothing on error, logs to `~/.skein/hook.log`, and does nothing before `skein init` ([ADR 0016](docs/adr/0016-hook-framework.md)).

Codex runs a hook only once you trust it: after installing, open `/hooks` in Codex and trust skein's four hooks (again after any change to them). skein never edits Codex's `config.toml`; it reads it to warn, in `install` and `status`, when `features.hooks = false`, when a project is not trusted, and to show each hook as trusted, disabled or review pending ([ADR 0018](docs/adr/0018-codex-live-capture.md)).

What the hooks capture, the same for Claude Code and Codex ([ADR 0017](docs/adr/0017-claude-code-live-capture.md), [ADR 0018](docs/adr/0018-codex-live-capture.md)):

- **session start** records the thread and resolves its task in-process, as `skein resolve` does (resume and compact add nothing twice), and gives the agent the task's context line with resolution provenance (`via ticket ...`, `via branch ...`, `via worktree ...`) and its session id, `session:<id>`, or `[skein] No task for this session yet (session:<id>)`.
- **prompt submit** checks cached `.git/HEAD` and `cwd` without spawning `git`, and scans the prompt for configured ticket keys in memory; when nothing moved and no key is present it returns at once without opening SQLite. On a mid-session worktree or branch move it updates `thread.seen`, attaches an untasked session retroactively (when it has never had a segment and is not detached), switches to a new direct anchor non-retroactively, or auto-detaches an `in review` / `done` task sitting on `main` or an ignored branch (keeping `active` tasks and detached `HEAD`), with a concise `[skein]` notice ([ADR 0037](docs/adr/0037-mid-session-worktree-branch-follow-and-skill.md)). For a ticket key in the prompt it suggests the key's task when the session is on another one; prompts are never stored or logged.
- **stop** may ask once to attach a substantial session that is on no task (see triage above), then, with **session end**, hands the transcript to a detached worker and returns at once (for Codex, the worker finds the rollout by session id when the hook is given no transcript path). The worker follows any deferred primary-checkout binding or mid-turn branch/worktree move before recording usage, re-reads the transcript when its size or modification time changed (sharing `scan-state.json` with `skein scan`), splits the usage at the thread's task switches, writes `usage.reported` for the totals that changed and keeps the turn count the next stop reads.
- **handoff summaries:** the same worker writes a short summary of the session (`summary.written`), offline and free: its last substantive answers, else its title or first prompt, and the files it edited, at most 320 characters, with API keys, tokens, passwords, URL credentials and private keys replaced by `[REDACTED]`. After stop it is refreshed at most once a minute; session end writes the final one. The next session on the task sees it as `last: "..."`, and `skein list -q` and the MCP tools search it. `skein scan` backfills summaries for sessions idle for 5 minutes, and never replaces a summary an LLM wrote ([ADR 0020](docs/adr/0020-handoff-summaries.md)):

```toml
[summary]
mode = "heuristic"   # or "llm" (below), or "off"
max_chars = 320
idle_minutes = 5     # how long a session must be idle before skein scan summarizes it
```

For better notes on messy sessions, opt into a cheap LLM with `mode = "llm"` ([ADR 0029](docs/adr/0029-llm-summaries.md)). Only that setting enables it: an API key in your environment never does. The LLM is asked when a session ends, by `skein scan` for idle sessions and by `skein summarize`, never after each turn; it is sent only the redacted digest (at most 6 KB, 8 second timeout), and its answer is redacted again. When it fails (offline, no key, rate limit, timeout) the heuristic writes the summary and the reason goes to `hook.log`. The key is read from the environment variable `api_key_env` names and never stored in `config.toml`:

```toml
[summary]
mode = "llm"
provider = "anthropic"            # or "openai", or "openai-compat" for Ollama, OpenRouter or a gateway
# model = "claude-haiku-5-5"      # default; "gpt-6-luna" for openai
# base_url = "http://localhost:11434/v1"   # required for openai-compat
# api_key_env = "ANTHROPIC_API_KEY"        # default; OPENAI_API_KEY for openai, none for openai-compat
```

`skein summarize <session-id>` writes or upgrades one session's summary from its transcript, and `skein summarize --missing` every session whose summary is missing or out of date, skipping those up to date; `--mode heuristic|llm` overrides the configured mode for the run.

`skein mcp` is an MCP server for agents: they find tasks, read their threads' handoff summaries, start a task, switch their session to one, detach back to untasked/ad-hoc, link tickets and get the command that resumes a thread. Register it once with `claude mcp add -s user skein -- skein mcp` or `codex mcp add skein -- skein mcp`; see [docs/mcp.md](docs/mcp.md) and [ADR 0019](docs/adr/0019-mcp-server.md).

`skein skill install` installs the optional `/skein` agent skill (`skills/skein/SKILL.md`) into Claude Code (`~/.claude/skills/skein/SKILL.md`), Codex (`~/.codex/skills/skein/SKILL.md`) and Antigravity CLI (`~/.gemini/config/skills/skein/SKILL.md`, or `--scope project` into `.claude/skills/skein`, `.codex/skills/skein`, `.agents/skills/skein`), giving explicit `/skein switch`, `/skein new`, `/skein off` and `/skein find` control inside a session (`skein skill status`, `skein skill uninstall`; [ADR 0037](docs/adr/0037-mid-session-worktree-branch-follow-and-skill.md), [ADR 0039](docs/adr/0039-antigravity-cli.md)).

Commits link to tasks by a `Skein-Task: <task id>` trailer (the full id, or a unique short id; several trailers link a commit to several tasks). `skein commits scan` links the commits of the current repository's history that carry one (`--all` for every branch, `--since 2026-11-01`, `--repo <dir>`); running it again writes nothing, and a commit you unlinked with `skein unlink --commit` is never linked again. `skein hook git post-commit` does the same for the commit just made, silently and always exiting 0, for a `.git/hooks/post-commit` you set up ([ADR 0021](docs/adr/0021-commit-trailers.md)).

`skein hooks install git` (or `--harness git`) opts the repository you are in into git hooks; bare `skein hooks install` never sets them up. Its `commit-msg` hook adds `Skein-Task: <task id>` to each commit whose task is known: `SKEIN_TASK`, else the task of the agent session committing (`CLAUDE_CODE_SESSION_ID`, `CODEX_THREAD_ID`, or `SKEIN_SESSION` with `SKEIN_HARNESS`), its branch or its linked worktree, looked up without recording anything, so a commit never creates a task. Its `post-commit` hook links the commit. Merges, rebases, cherry-picks, reverts, messages that already carry the trailer and empty messages are left alone; `git config --local skein.trailers false` turns it off for the repository and `SKEIN_NO_TRAILER=1` for one commit. The hooks are POSIX `sh` scripts in the repository's git hooks directory that never fail a commit; a hook already there is kept as `<name>.skein-chained` and run first with its exit code kept, and `skein hooks uninstall git` puts it back. Hooks under `core.hooksPath` (such as `.husky`) are not touched: install prints the line to add to them ([ADR 0022](docs/adr/0022-git-hooks.md)).

`skein hooks install git --global` sets up every repository at once: it writes the hooks to `~/.skein/git-hooks` and points the global `core.hooksPath` there. They run each repository's own `.git/hooks` hook first, keeping its exit code, and skip skein when that hook is skein's per-repository one, so a commit never gets two trailers or two links. `git config --local skein.trailers false` still opts a repository out while its own hooks keep running. A global `core.hooksPath` already set elsewhere is left alone (install prints the line to add), a repository's own `core.hooksPath` (Husky, lefthook) still wins over the global one, and `skein hooks uninstall git --global` removes the directory and unsets `core.hooksPath` only while it points there ([ADR 0030](docs/adr/0030-global-git-hooks.md)).

Sync between your machines through a private git repository you create for it (for example `me/skein-data`), with the credentials git already uses ([ADR 0002](docs/adr/0002-git-sync.md), [ADR 0025](docs/adr/0025-sync-command.md)):

```bash
skein sync remote set git@github.com:me/skein-data.git   # --ref-mode branch for hosts that accept only branches
skein sync                                               # push this device's events, fetch the others', update the index
skein sync remote show                                   # and skein sync remote remove
skein sync status                                        # the last sync, the last success and the last error
```

`skein sync` pushes `refs/skein/dev/<device>` (fast-forward only) and fetches every device's ref into `refs/skein/remote/*`; `--push-only`, `--fetch-only` and `--quiet` narrow it. git never prompts and each call times out after 30 seconds. `remote set` refuses a repository that answers an anonymous clone (public) unless `--allow-public`, says when it could not tell, and warns when the remote holds branches that are not skein's. When a host refuses the custom refs, the error says to switch to `--ref-mode branch`, which pushes branches `skein/dev/<device>` instead.

Once a remote is set, every session end syncs on its own: after the hook's detached worker has recorded the session's usage, it starts `skein sync --background`, which prints nothing, always exits 0, runs at most once per `min_interval_secs`, and skips while another sync runs. Its outcome, an offline remote or refused credentials included, goes to `~/.skein/sync.state`, which `skein sync status` shows. Set `auto_sync = false` to sync only by hand ([ADR 0026](docs/adr/0026-background-sync.md)).

```toml
[sync]
remote_url = "git@github.com:me/skein-data.git"
ref_mode = "custom"      # or "branch"
auto_sync = true         # sync in the background after sessions end
min_interval_secs = 30   # at most one background sync per 30 seconds
```

`skein reindex` rebuilds the local index (`~/.skein/index.db`) from the event log, for instance after deleting it.

## The model in one picture

```
Task ──< TicketRef      (linear:BLA-733, jira:OPS-12, github:#88 …)
  │──< PullRequest
  │──< Commit           (linked by a `Skein-Task:` commit trailer)
  └──< Thread           (one harness session: claude, codex, agy, …)
         └──< Segment   (the part of a thread spent on one task; carries usage and cost)
```

## Docs

- [Concept and developer workflow](docs/concept.md)
- [ADR 0001: Go as the implementation language](docs/adr/0001-language-go.md)
- [ADR 0002: Sync over git refs](docs/adr/0002-git-sync.md)
- [ADR 0003: Releases and install paths](docs/adr/0003-releases.md)
- [ADR 0004: CLI and local storage](docs/adr/0004-cli-and-local-storage.md)
- [ADR 0005: Folding the event log into the index](docs/adr/0005-index-fold.md)
- [ADR 0006: Full-text search in the index](docs/adr/0006-full-text-search.md)
- [ADR 0007: Task commands and short ids](docs/adr/0007-task-commands-and-short-ids.md)
- [ADR 0008: Linking tickets, pull requests and commits](docs/adr/0008-linking-refs.md)
- [ADR 0009: Resolving a session's task](docs/adr/0009-task-resolution.md)
- [ADR 0010: Recording a session's task and the hook context](docs/adr/0010-recording-resolution.md)
- [ADR 0011: Transcript scanner](docs/adr/0011-transcript-scanner.md)
- [ADR 0012: Claude Code transcripts](docs/adr/0012-claude-code-transcripts.md)
- [ADR 0013: Codex rollouts](docs/adr/0013-codex-rollouts.md)
- [ADR 0014: Model price table](docs/adr/0014-model-price-table.md)
- [ADR 0015: Cost, tokens and runtime at read time](docs/adr/0015-cost-at-read-time.md)
- [ADR 0016: Hook framework and the Claude Code installer](docs/adr/0016-hook-framework.md)
- [ADR 0017: Claude Code live capture](docs/adr/0017-claude-code-live-capture.md)
- [ADR 0018: Codex hooks and live capture](docs/adr/0018-codex-live-capture.md)
- [ADR 0019: MCP server](docs/adr/0019-mcp-server.md)
- [ADR 0020: Offline handoff summaries](docs/adr/0020-handoff-summaries.md)
- [ADR 0021: Linking commits by their Skein-Task trailers](docs/adr/0021-commit-trailers.md)
- [ADR 0022: Opt-in git hooks that add Skein-Task trailers](docs/adr/0022-git-hooks.md)
- [ADR 0023: Triaging unattached threads in batches](docs/adr/0023-inbox-triage.md)
- [ADR 0024: A one-time nudge to attach a substantial unattached session](docs/adr/0024-attach-nudge.md)
- [ADR 0025: Syncing through one git remote](docs/adr/0025-sync-command.md)
- [ADR 0026: Background sync after sessions end](docs/adr/0026-background-sync.md)
- [ADR 0027: Task state derived from pull requests and lifecycle events](docs/adr/0027-derived-task-state.md)
- [ADR 0028: Discovering and refreshing GitHub pull requests](docs/adr/0028-pull-request-discovery.md)
- [ADR 0029: Optional LLM handoff summaries and `skein summarize`](docs/adr/0029-llm-summaries.md)
- [ADR 0030: Global git hooks for every repository](docs/adr/0030-global-git-hooks.md)
- [ADR 0031: An interactive TUI for inbox triage](docs/adr/0031-inbox-tui.md)
- [ADR 0033: Unified search, local prompt indexing, resume commands, and ignore-branch globs](docs/adr/0033-unified-search-and-resume.md)
- [ADR 0034: Live session tracking, `skein ps`, `skein statusline`, and `skein log`](docs/adr/0034-live-sessions-ps-statusline-log.md)
- [ADR 0035: Hardened branch attribution, detach/reassign events, and three-bucket cost reconciliation](docs/adr/0035-branch-attribution-detach-reassign-and-cost-buckets.md)
- [ADR 0036: Retroactive first segment on explicit start and switch](docs/adr/0036-retroactive-first-segment.md)
- [ADR 0037: Mid-session worktree and branch following, MCP detach, and `/skein` skill](docs/adr/0037-mid-session-worktree-branch-follow-and-skill.md)
- [ADR 0038: Backdated turn-level segment splits, historical branch backfill, and PR head anchors](docs/adr/0038-backdated-segment-splits-branch-backfill-and-pr-head-anchors.md)
- [ADR 0039: Full Antigravity CLI (agy) support](docs/adr/0039-antigravity-cli.md)
- [MCP server](docs/mcp.md)
- [Event log spec (v0.2)](docs/spec/events.md)

## Development

Requires Go 1.27+.

```bash
make build   # builds ./bin/skein
make test
make lint    # go vet
make prices  # refresh the embedded price snapshot from LiteLLM
```

Releases are cut by pushing a `v*` tag; see [ADR 0003](docs/adr/0003-releases.md). Check the GoReleaser config locally with `goreleaser check` and `goreleaser release --snapshot --clean`.

## License

[MIT](LICENSE)
