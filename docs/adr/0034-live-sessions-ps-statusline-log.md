# ADR 0034: Live session tracking, `skein ps`, `skein statusline`, and `skein log`

- Status: accepted
- Date: 2026-12-06

## Context

Developers running several AI coding sessions in parallel across Claude Code, Codex, and linked worktrees need to see what is running where, which sessions are actively working vs blocked on a permission prompt (`needs_you`) vs idle at the prompt (`waiting`), and whether two live sessions are colliding in the same checkout. They also need ambient visibility in a statusline to catch misattribution immediately, and a quick standup rollup of recent work.

Recording turn state in SQLite on every `UserPromptSubmit` or `Notification` would open `index.db`, contend with sync write locks, and destroy the ~3 ms prompt fast path ([ADR 0017](0017-claude-code-live-capture.md)). Meanwhile, offering `claude -r` on an already-running session forks a diverging conversation.

This ADR defines the pure-Go live runtime engine (`internal/live`) and the CLI + `--json` contracts (`skein ps`, `skein statusline`, `skein log`) with zero UI dependencies so a future Mission Control TUI can build directly on them.

## Decision

- **No event-log changes.** Live session state is ephemeral, machine-local runtime state, never written to the event log or synced.
- **Atomic runtime files (`internal/live`).** Each session writes one small JSON file at `$SKEIN_RUNTIME_DIR/live/<harness>-<session>.json`, else `$XDG_RUNTIME_DIR/skein/live/...` (tmpfs on Linux, clearing automatically on reboot), else `<home>/live/...`, using temp-file + `0600` + atomic rename.
  - Each file records: `state` (`working`, `needs_you`, `waiting`, `ended`), ancestor harness `pid` + `process_start_ticks` (Linux `/proc/<pid>/stat` field 22, skipping shell wrappers like `sh`/`bash`/`zsh` to reach the harness process and preventing PID-reuse false positives; pure Go, `CGO_ENABLED=0`), `tty` (`/proc/<pid>/fd/0`), terminal/multiplexer anchors (`$TMUX_PANE`, `$KITTY_WINDOW_ID`, `$WEZTERM_PANE`, `$TERM_SESSION_ID`), `cwd`, cached `git_dir` (resolved by walking `.git` directories and worktree `gitdir:` files without spawning `git`), `branch` (direct `<git_dir>/HEAD` read), `repo`, `worktree`, `transcript_path`, cached task fields, `resolve_source`, redacted `last_prompt` (≤120 runes, redacted before truncation), `notification`, and `updated_at`.
- **Hook wiring (`internal/hooks`).**
  - `SessionStart` records `waiting` plus resolved task and git metadata.
  - `UserPromptSubmit` records `working`, redacted `last_prompt`, and refreshes `branch` from `<git_dir>/HEAD` **without opening SQLite**.
  - Claude Code's `Notification` hook (`skein hook claude notification`, installed by `skein hooks install`) records `needs_you` for `permission_prompt` / `elicitation_dialog` (and `waiting` for `idle_prompt`) **without opening SQLite**, with a 1 s budget.
  - `Stop` records `waiting` before running the nudge and spawning the detached worker; `SessionEnd` records `ended` before spawning the worker.
- **Derived live state (`live.DeriveState`).**
  - Explicit `ended` or dead PID (including start-ticks mismatch or zombie state on Linux) → `ended`.
  - `needs_you` while alive → `needs_you`.
  - Transcript modified within the last 30 s (or `working` updated within 30 s) → `working` (handles Esc interrupts where `Stop` does not fire).
  - Otherwise while alive → `waiting`.
- **Shared-checkout collision detection & live-resume safety (`task.Service.PS` / `skein ps`).**
  - Merges live runtime files with recent index threads (default last 24 h, or `--live` / `--all` / `--since`), ordered `needs_you` → `working` → `waiting` → `ended`, newest first, and grouped by `(repo, worktree, branch)`.
  - Flags `shared_checkout: true` (and `collision: true` on the group) whenever 2+ live sessions share the same worktree/cwd.
  - Live sessions **never** populate `resume_command`; they expose `focus_hint` (`tmux %7`, `kitty #4`, `pts/3 · pid 4121`) instead. Ended local sessions populate `resume_command` via `internal/resume`.
- **Fast statusline (`task.Service.StatusLine` / `skein statusline`).**
  - Reads runtime files and local SQLite **without syncing the event log** to stay under ~10 ms.
  - Accepts piped JSON stdin (Claude Code's `statusLine` payload with `session_id` and `cwd`), harness env vars, `--pane`, `--cwd`, or `--summary` (aggregate live counts). Exits 0 silently before `skein init`.
  - Renders `SKE-38 (via branch wip) · $1.20 · ⚠ shared` or `⚠ untasked · $0.42`.
- **Daily work rollup (`task.Service.Log` / `skein log`).**
  - `--since` accepts `today`, `yesterday`, durations (`24h`, `7d`), dates (`YYYY-MM-DD`), or RFC 3339 timestamps.
  - Groups active threads by task (with tickets, summaries, and spend) plus an `Untasked` list with titles and resume commands, and total spend.

## Consequences

- `skein ps --json` provides the exact read model a future Mission Control TUI consumes, while `skein ps`, `skein statusline`, and `skein log` deliver immediate daily visibility on the CLI.
- Prompt and notification hooks add a single sub-millisecond tmpfs file write and never open SQLite.
- On non-Linux Unix systems (`CGO_ENABLED=0`), PID liveness degrades to `kill(pid, 0)` without start-time verification; on Windows, live state degrades to the stale-file window.
