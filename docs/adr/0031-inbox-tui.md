# ADR 0031: An interactive TUI for inbox triage

- Status: accepted
- Date: 2026-12-01

## Context

`skein inbox accept|dismiss` ([ADR 0023](0023-inbox-triage.md)) makes triage scriptable, but reviewing dozens of unattached threads by typing proposal IDs is slower than a keyboard-driven review, so inboxes go uncleared. ADR 0023 kept the engine free of UI code and left the TUI for later. A TUI needs more than accept and dismiss by proposal: it splits a group whose threads are not one piece of work, sends parts of it to different tasks, and must write all of that as one decision, never piece by piece, and never when the user only looked.

## Decision

- **Bubble Tea v2 and Lip Gloss v2, isolated.** The TUI is `internal/inbox/tui`, on `charm.land/bubbletea/v2` (v2.2.0) and `charm.land/lipgloss/v2` (v2.1.1), both pure Go, so `CGO_ENABLED=0` builds keep working on every release target. Only `internal/cli` imports it; `internal/inbox` and `internal/hooks` never load Bubble Tea or Lip Gloss, which a test checks with `go list -deps`. Clustering and applying stay testable without a terminal, and the hooks' code paths never touch the TUI.
- **When it opens.** `skein inbox` opens the TUI when both its standard input and output are terminals and the inbox is not empty. `--no-tui`, `--json` or a non-terminal (piped, redirected) input or output print the list as before, so scripts and the `--json` contract are unchanged.
- **One write path: `inbox.Service.Apply`.** Apply takes decisions: a listed proposal ID, optionally a subset of its threads (from a split), accept or dismiss, and for accept a target (an existing task, a new task with a title, or by default the proposal's matched task, else a new task with its proposed title). `accept` and `dismiss` now go through the same code. Apply runs in one `Store.Append`: under the lock it folds what others appended, recomputes the proposals, and refuses the whole batch, writing nothing, when an ID is no longer listed (new threads changed its group), a thread is not in its proposal, or a thread is in two decisions. Otherwise it writes, in decision order, `task.created` for each new task, `segment.started{retroactive: true}` per accepted thread and `thread.dismissed` per dismissed thread. Decisions with the same new title share one new task, as `accept --title` does for several proposals. No new event type is needed.
- **Nothing is written until `w`.** Keys change only the screen: `a`/`d` toggle accept/dismiss on the group under the cursor, `A` accepts every undecided group, `e` (or enter) expands a group into its threads, `s` splits the thread under the cursor into its own group (on a group's header, every thread), `m` fuzzy-picks an existing task (by short id, title or linked ticket key; open tasks first, then closed ones, as `--task` allows), `r` renames the new task, `ctrl+r` reloads the inbox and drops the choices. `w` sends every decision to Apply at once and exits printing what was written, as `accept`/`dismiss` print it; `q`, `esc` or `ctrl+c` quit without writing.
- **Stale proposals as in the CLI.** When Apply refuses a stale ID, the TUI stays open, says nothing was written and asks to reload with `ctrl+r`, the TUI's `run skein inbox again`. It never re-maps choices onto recomputed groups.
- **A split part keeps its proposal's target.** Split threads keep the proposal's matched task or proposed title until reassigned (`m`) or renamed (`r`); the reasons shown stay those of the whole proposal.
- **Shown:** per group its decision, ID, thread count, unclaimed cost, target with match score, grouping and match reasons; per thread its harness, session, start, branch, turns, cost and first summary line; the inbox's total unclaimed cost and how many threads the write will attach and dismiss. The view scrolls to keep the cursor visible and truncates to the terminal width.

## Consequences

- Weekly cleanup is a few keystrokes, with the same safety as the CLI: one locked batch, stale proposals refused, no write without `w`.
- The binary grows by about 2 MB (Bubble Tea, Lip Gloss and their terminal dependencies). Lip Gloss detects the color profile of standard output when the package loads, in every `skein` process: an environment read, plus a terminfo lookup when standard output is a terminal (and `tmux info` inside tmux without a truecolor `COLORTERM`). Harness hooks write to a pipe and pay only the environment read; no measurable difference showed in `skein --version` timings. The TUI itself is never started outside `skein inbox`.
- The model is tested through Bubble Tea's message-driven `Update` with a fake source, without a terminal; quitting is tested to call no Apply.
- Mouse workflows, a transcript viewer and backlog management stay out of scope.
