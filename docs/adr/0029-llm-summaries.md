# ADR 0029: Optional LLM handoff summaries and `skein summarize`

- Status: accepted
- Date: 2026-12-01

## Context

The offline heuristic of [ADR 0020](0020-handoff-summaries.md) is free but only as good as the session's last message: a messy session that ends on "Done." hands off its title and files. A cheap LLM writes a much better note ("pagination done, timezone bug left"), but it costs money, needs a network and an API key, and sends what a session said to a third party. Skein must stay offline and free unless the user asks otherwise, and a credential must never leave the machine or enter the synced log. Sessions summarized before, or by the heuristic, should be upgradable on demand.

## Decision

- **Opt-in by config only.** `[summary] mode = "llm"` enables it; `heuristic` stays the default. An `ANTHROPIC_API_KEY` or `OPENAI_API_KEY` in the environment never enables it on its own. `skein summarize --mode llm` is the one other explicit way, for one run.
- **Settings.** `provider` is `anthropic` (default; Messages API, `POST <base_url>/v1/messages`), `openai` (Chat Completions, `POST <base_url>/chat/completions`) or `openai-compat` (the same API at a `base_url` of your choice: Ollama, OpenRouter, a gateway; `base_url` and `model` required). `model` defaults to `claude-haiku-5-5` for Anthropic and `gpt-6-luna` for OpenAI, both cheap current models. `base_url` must be http(s) without user info. `api_key_env` names the environment variable the key is read from at each call (default `ANTHROPIC_API_KEY` or `OPENAI_API_KEY`; none for `openai-compat`, so a local server needs no key). The key is never written to `config.toml`: `config.Load` refuses a `[summary]` `api_key`/`token` entry, and `api_key_env` must be a variable name.
- **Standard library HTTP, no SDK.** `internal/summary/llm.go` speaks both APIs over `net/http`, which keeps the build pure Go and supports local servers. Skein never shells out to `claude -p` or `codex exec`: that would fire skein's own hooks recursively and leave ghost transcripts that the scanner would pick up as sessions.
- **What is sent.** Only the digest of ADR 0020 after redaction: the cleaned title or first prompt, the latest substantive assistant texts and the base names of edited files, at most 6 KB, redacted part by part and as a whole. The answer is made one line, cut to `max_chars`, and redacted again before it becomes `summary.written` with `source: "llm"`. Each call has an 8 second timeout.
- **When.** The LLM is asked on `SessionEnd`, by `skein scan` for sessions idle for `idle_minutes`, and by `skein summarize`; never on the mid-session `Stop`, which writes the heuristic summary as before. The LLM is called before the store lock is taken (`Runner.Prepare`), so a slow API never holds other writers back, and never on a `--dry-run`. An LLM summary is written over no summary, a heuristic one, or an LLM one older than the session's last file change; an up-to-date LLM summary is left alone, so a rescan spends nothing. In LLM mode, a `Stop` whose session still needs its LLM summary leaves the transcript out of the scan cache, so the `SessionEnd` that follows reads it even with no new turn.
- **Failure is silent.** Offline, no key, an HTTP error (auth, rate limit, overload), an unreadable or empty answer, or the timeout: the heuristic decides as in ADR 0020 (and so never replaces an LLM's summary). The reason goes to `hook.log` with the provider and HTTP status only, never the digest, the answer or the response body; `skein summarize` also prints it.
- **`skein summarize [<session-id> | --missing] [--mode heuristic|llm]`.** Reads the transcripts of one session, or of every session the index knows, and writes the summaries that are missing or out of date, in one batch, and nothing else (no `thread.seen` or `usage.reported`). A heuristic summary is upgraded with `--mode llm`; a session up to date is skipped, so running it again writes nothing. Sessions whose transcript is gone are counted and skipped.

## Consequences

- With `mode = "llm"`, every ended session costs one small LLM call, and its digest goes to the configured provider, redacted.
- A failed call leaves the heuristic summary; `skein summarize --missing --mode llm` upgrades those later. Hooks and scans do not retry on their own, so a bad key does not keep failing in the background.
- A resumed session's LLM summary is not refreshed mid-session (the heuristic never replaces it) until it ends again.
- Staleness compares the summary's HLC with file modification times; clocks far apart across devices may make a summary look fresh or stale by that skew.
