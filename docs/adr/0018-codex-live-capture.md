# ADR 0018: Codex hooks and live capture

- Status: accepted
- Date: 2026-12-01

## Context

[ADR 0016](0016-hook-framework.md) and [ADR 0017](0017-claude-code-live-capture.md) gave Claude Code live capture. Codex sessions still had only `skein scan` ([ADR 0013](0013-codex-rollouts.md)): the agent never learns its task or session id, and `session_meta` names a branch only inside a git repository and only as of the session's start. Codex has had lifecycle hooks since the `hooks` feature became stable. Unlike Claude Code, it runs a hook only once the user has trusted it.

### The contract, and how it was checked

Everything below was checked against Codex CLI 0.162.1, installed locally, without logging in and without touching `~/.codex`:

- **Recorded end to end.** `codex exec` ran in a throwaway `CODEX_HOME`, with a local mock of the Responses API as the model provider (no credentials, no login) and `--dangerously-bypass-hook-trust`. Its hooks dumped their stdin and answered with context. The four inputs are kept as `internal/hooks/testdata/codex/*.json`, with the paths anonymised:
  - Every input has `session_id`, `transcript_path` (the rollout, `$CODEX_HOME/sessions/YYYY/MM/DD/rollout-<time>-<session id>.jsonl`), `cwd` and `hook_event_name`.
  - `SessionStart` adds `model`, `permission_mode` and `source` (`startup`).
  - `UserPromptSubmit` adds `turn_id`, `model`, `permission_mode` and `prompt`.
  - `Stop` adds `turn_id`, `model`, `permission_mode`, `stop_hook_active` and `last_assistant_message`.
  - `SessionEnd` adds only `reason` (`other`).
  - The session id is the rollout's `session_meta` `id` and `session_id`.
  - The `{"hookSpecificOutput": {"hookEventName", "additionalContext"}}` answers of `SessionStart` and `UserPromptSubmit` reached the model as developer messages; the rollout records both.
- **Trust, through `codex app-server`'s `hooks/list`,** run against throwaway homes:
  - Each hook has a key `<absolute hooks.json path>:<event>:<group index>:<hook index>`, with the event in snake case (`session_start`, `user_prompt_submit`, `stop`, `session_end`).
  - `config.toml` records trust as `[hooks.state."<key>"]` with `trusted_hash = "sha256:…"`, and `enabled = false` for a hook the user turned off.
  - With no entry for its key, a hook is `untrusted`. When the recorded hash differs from the hook's current one, it is `modified`. Either way it is skipped until reviewed.
  - Moving a hook to another index gives it a new key, so it loses its trust.
  - Project hooks (`.codex/hooks.json`) are listed only when `[projects."<dir>"] trust_level = "trusted"`.
  - `-c features.hooks=false` lists no hooks at all.
  - The `timeout` written is the `timeoutSec` Codex reports.
- **From Codex's hooks documentation:**
  - The files are `$CODEX_HOME/hooks.json`, `.codex/hooks.json` in trusted projects, and system ones.
  - `timeout` is in seconds, 600 by default; `SessionEnd` defaults to 1 second, with 3 at most.
  - Exit 0 with no output is success. Exit 2 blocks prompts and continues stops.
  - `Stop` output must be JSON when there is any.
  - `transcript_path` may be `null`.
  - `features.hooks` (old name `codex_hooks`) is on by default.
  - `SessionEnd` runs on close, archive or 30 idle minutes, never for subagents.
  - Command hooks may set `"async": true`.

**Not verified:**
- The algorithm of `trusted_hash` could not be reproduced from outside. skein therefore cannot tell a trusted hook from a modified one.
- The TUI's `/hooks` review flow and its writes to `config.toml` were not run: they need an interactive session.
- `source` values other than `startup` come from the docs.
- No input with a `null` `transcript_path` was seen; `exec` always wrote a rollout.
- Windows (`commandWindows`) was not tried.

### Differences from Claude Code

- Trust gates every non-managed hook.
- `SessionEnd` has a 3 second ceiling.
- There is no local scope.
- `transcript_path` may be null.
- `Stop` rejects plain text.
- Matchers are ignored for `UserPromptSubmit` and `Stop`.

Otherwise the settings layout, the input fields skein reads and the context output are the same as Claude Code's.

## Decision

- **`hooks.Codex` implements `Harness`.**
  - The JSON editing of ADR 0016 is moved into a `hookFile` that Claude Code and Codex share. Claude's behaviour is unchanged.
  - Hooks run `skein hook codex session-start|user-prompt|stop|session-end`, with Codex's own names accepted too.
  - The timeout is 10 seconds, and 3 for `SessionEnd`, Codex's maximum. That is still above `RunSafe`'s 1 second budget.
  - `--scope user` (the default) writes `$CODEX_HOME/hooks.json`, else `~/.codex/hooks.json`. `--scope project` writes the project's `.codex/hooks.json`. `--scope local` is an error.
- **Append, never reorder.**
  - New skein hooks go in a group of their own, after the event's existing groups, so the user's hooks keep their keys and their trust.
  - A skein hook already present is updated where it is.
  - Duplicate skein hooks are removed. That can shift later groups, which then need review again, but only where the file already held duplicates.
  - `uninstall` likewise moves up the groups after the ones it removes.
- **`config.toml` is read, never written.**
  - skein does not forge `trusted_hash` or turn hooks on. Trusting code to run is the user's call, made in Codex's `/hooks`.
  - `install` and `status` read `config.toml` with `BurntSushi/toml`. They warn when `features.hooks` (or `codex_hooks`) is false, and when a project-scope file sits in a project not marked trusted.
  - `install` reminds the user to review in `/hooks` whenever it changed the file.
  - `status` shows each installed hook as `trusted` (a `trusted_hash` is recorded for its key), `disabled` (`enabled = false`) or `review pending` (nothing recorded). Since the hash cannot be checked, a hook changed after it was trusted still shows `trusted`; Codex itself reports it as modified.
  - A `config.toml` skein cannot parse is a warning, not a failure.
  - Managed hooks, `requirements.toml` and `allow_managed_hooks_only` are not read.
- **The same `Capture` handlers.**
  - `SessionStart` resolves and records in-process and answers with the task context and `session:<id>`, so the branch is resolved live from `cwd` rather than from `session_meta`.
  - `UserPromptSubmit` suggests the tasks of ticket keys.
  - `Stop` and `SessionEnd` start the detached worker, which re-parses the session with `codex.ParseSession` through the scanner runner's diff. It uses the `codex` entries of the shared scan cache, keyed by `codex.SessionFiles`.
  - Hooks never exit non-zero and never block.
- **The transcript is looked up by session id when it is missing.**
  - When `transcript_path` is null or absent, the worker finds the rollout by name with `codex.FindRollout`: the newest `rollout-*-<session id>.jsonl` in the dated layout of `$CODEX_HOME/sessions`, then in `archived_sessions`.
  - `SessionStart` tries the same lookup, so `thread.seen` carries the path when the rollout already exists.
  - Ids holding glob or path characters are refused.
- **Bare `skein hooks install|uninstall|status` act on every harness detected** (Claude Code when its config directory exists, Codex when its home does) and report each one.
  - `install` and `uninstall` fail when none is detected and `--harness` is not given.
  - `status` then shows every harness.
  - `--json` for `install` and `uninstall` is now a list of changes, one per harness.
- **Not used:**
  - The legacy `notify` program. Codex versions without hooks rely on `skein scan`.
  - `"async": true`. It now exists in Codex too, but ADR 0016's reason holds: context must be answered first, and the detached worker covers the rest.
  - `commandWindows`. Hook commands are quoted for POSIX shells, as for Claude Code.

## Consequences

- A Codex session sees its task and session id from its first turn, and its usage lands in the log after every turn, split at task switches, as for Claude Code.
- Nothing runs until the user trusts the four hooks in Codex. `skein hooks status` shows what is still pending, and a reinstall that changes a command (a moved binary) needs another review.
- skein cannot tell a modified hook from a trusted one. If Codex's trust format changes, `status` may show stale states, but the hooks themselves are unaffected.
- Codex sessions that end without a `SessionEnd` (a crash) are still caught by the next `Stop` or by `skein scan`.
- Other harnesses with a Claude-style JSON hooks file reuse `hookFile`.
