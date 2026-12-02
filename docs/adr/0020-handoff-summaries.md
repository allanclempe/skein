# ADR 0020: Offline handoff summaries

- Status: accepted
- Date: 2026-12-01

## Context

Resuming a task needs to know what its last session did and left open, not only its branch and tokens. `summary.written` was in the event spec from v0.1, the index folds it (last writer wins per thread), search indexes it ([ADR 0006](0006-full-text-search.md)), the `SessionStart` context shows the latest one as `last: "..."` ([ADR 0010](0010-recording-resolution.md)) and the MCP tools return it ([ADR 0019](0019-mcp-server.md)), but nothing wrote one. Summaries must be free and offline by default, and they go into a log that is synced through git, so they must never carry a credential. Hooks have so far never put prompt text into an event ([ADR 0017](0017-claude-code-live-capture.md)).

## Decision

- **A heuristic, offline, standard library only.** `[summary] mode = "heuristic"` (the default) or `"off"`. LLM summaries are a later, opt-in source (`skein summarize`, [ADR 0029](0029-llm-summaries.md)).
- **The digest is read in the usage pass.** `claude.ParseSession` and `codex.ParseSession` fill a `scanner.Digest` on the `SessionReport` while they read usage, so a transcript is parsed once for both; usage parsing is unchanged. It holds the harness's title (Claude Code's `custom-title`, else `ai-title`), the first prompt the user typed (Claude Code command wrappers, Codex's environment context and `AGENTS.md` messages are skipped), the main thread's last 8 assistant text blocks (subagents' and `<synthetic>` ones are not the session's), and the files the session edited (Claude Code's `Write`, `Edit`, `MultiEdit` and `NotebookEdit`; Codex's `apply_patch` and `patch_apply_*` events). Each text is capped at 4000 characters, the files at 64. Both parsers' `ParserVersion` goes to 2, so the next scan reads every transcript again and backfills idle sessions; the usage diff writes nothing twice.
- **The heuristic (`internal/summary`).** Texts are cleaned: code fences, tables and boilerplate lines (`Co-Authored-By:`, "Generated with Claude Code") are dropped; headings, list markers, emphasis and link targets are stripped. A text is trivial when it has fewer than 4 words, is an acknowledgement or a short question. When the last text is substantive, the summary is the last (up to 3) substantive texts, newest first, joined with ` … ` while they fit; otherwise it is the title, else the first prompt. The base names of edited files follow (` · files: a.go, b.go (+3)`) when there is room. The whole is cut to `max_chars` (default 320) at a word boundary with `…`.
- **Redaction is mandatory and comes first.** `internal/redact.Text` scrubs provider API keys (Anthropic, OpenAI, GitHub, GitLab, Slack, AWS, Google, Stripe, npm, Linear, JWTs), `Bearer` credentials, credential assignments (`password=`, `"api_key": …`, `--token …`), URL user info and PEM blocks, then any 20+ character token with a long run of mixed letters and digits, or a base64-like token of high entropy. Git SHAs (7 to 12, 40 or 64 hex), UUIDs, ULIDs, ticket keys and file paths are kept. Each part of the digest is redacted before the parts are joined and cut, and the result again, so a secret cut in half by truncation cannot slip through.
- **Prompt text, explicitly.** A summary may quote the title or the first prompt, but only after redaction and truncation to `max_chars`, and only in `summary.written`. Every other rule of ADR 0017 stands: prompts are never written into any other event, the worker's arguments or a log. Digests and summary texts are never logged either.
- **`summary.written`**: `source: "heuristic"`, and no `task` in the envelope, so a summary belongs to its thread and follows it to whatever task it is attached to later. A heuristic summary is written only when its text differs from the thread's current one, and never replaces a summary of another source (`llm`, or one with no source).
- **When.** The detached workers of `Stop` and `SessionEnd` write it in the same batch as the usage, through the scanner runner (`Runner.Summarize`), deciding on the latest log under the store lock. After `Stop`, a new summary is written only when the last one is at least a minute old (by its HLC); `SessionEnd` writes it whenever it changed. `skein scan` writes it for sessions whose files have not changed for `idle_minutes` (default 5). A summary held back (debounced, or a session still active during a scan) leaves the session's files out of the scan cache, so the next worker or scan reads them again instead of skipping them as unchanged.

## Consequences

- Every session that ends, with hooks or through a later scan, leaves a short handoff the next session sees in its context and that search finds.
- Summaries are only as good as the agent's last message; a session that ends on "Done." falls back to its title or first prompt and its files.
- Redaction errs on the side of masking: a long identifier mixing letters and digits may show as `[REDACTED]`.
- A session that stays open is re-read by every scan until it goes idle; the usage diff keeps that write-free.
- The first scan after upgrading re-parses every transcript once.
