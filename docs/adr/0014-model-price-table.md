# ADR 0014: Model price table

- Status: accepted
- Date: 2026-12-01

## Context

Codex reports no cost, and the cost Claude Code reports can be stale ([ADR 0012](0012-claude-code-transcripts.md), [ADR 0013](0013-codex-rollouts.md)), so skein estimates spend from the tokens it stores. Estimates are made at read time and never written into events ([spec](../spec/events.md#usage)): an estimate frozen into the synced log would stay wrong after a price is fixed. The CLI, hooks and the MCP server all estimate, offline and fast, so the prices must be on disk. [LiteLLM](https://github.com/BerriAI/litellm)'s `model_prices_and_context_window.json` is the maintained public list most tools use: per-token USD prices for thousands of models and endpoints (batches, priority, regions, tiers above 200k tokens), keyed by provider-specific names.

## Decision

- **Package `internal/pricing`.** A `Price` is USD per million tokens: `input`, `output`, `cache_read`, `cache_write` (5 minute TTL) and an optional `cache_write_1h`. `Table.Estimate(model, tokens)` returns `(usd, ok)` with `usd = (input·p.input + output·p.output + cache_read·p.cache_read + (cache_write − cache_write_1h)·p.cache_write + cache_write_1h·p.cache_write_1h) / 10⁶`, the token meanings of the spec. SKE-24 plugs it into `task.Estimator`.
- **Unknown means unknown.** A model the table lacks, or 1 hour cache writes for a model without a 1 hour price, give `ok == false`: cost shows as partial, never as another model's or tier's price.
- **Three layers.** The table is built on every load from:
  1. `internal/pricing/prices.json`, a snapshot embedded with `//go:embed`;
  2. `~/.skein/prices.json`, written by `skein prices update`;
  3. `[prices."<model>"]` in `~/.skein/config.toml`.

  The newer of the two files, by their `updated_at`, wins model by model, and a model only one of them has is kept, so upgrading skein to a fresher snapshot is not shadowed by an old fetch, and a fetch adds models the snapshot lacks. Overrides win over both, field by field: a field an override leaves out keeps the table's price. A model the table lacks needs `input` and `output`; its cache prices default to `input`.
- **File format** (embedded and fetched alike): `{"source", "etag", "updated_at", "models": {"<name>": Price}}`, model names in lower case without provider prefix. A file with a negative or non-finite price is rejected.
- **Name matching.** `Lookup` tries the name in lower case, then without provider prefix (anything up to the last `/`; Bedrock's `us.anthropic.` with its `-v1:0` suffix), context or mode suffixes (`[1m]`, `:thinking`), then without a date suffix (`-20251101`, `-2025-11-01`, `@20251101`). The exact name comes first, so a dated model LiteLLM prices differently from its alias keeps its own price.
- **Conversion.** `Convert` keeps LiteLLM entries with mode `chat` or `responses` and both an input and an output price from the providers coding harnesses use: `anthropic` (`claude-*`), `openai` (`gpt-*`, `o<digit>*`, `codex*`) and `gemini` (`gemini/gemini-*`, prefix dropped), leaving out audio, search, TTS, image, realtime and live variants and fine-tunes. Per-token prices become per-million prices rounded to 10⁻⁹ USD. It reads `input_cost_per_token`, `output_cost_per_token`, `cache_read_input_token_cost`, `cache_creation_input_token_cost` and `cache_creation_input_token_cost_above_1hr`; a missing cache price is the input price, as the provider then bills cached tokens as input. Batch, priority, flex and above-200k-tokens prices are ignored. A kept model with a negative price fails the whole conversion.
- **Refresh is explicit.** Only `skein prices update` touches the network; nothing fetches in the background. The source is `--url`, else `prices_url` in `config.toml` (a mirror or proxy), else LiteLLM's raw file on GitHub. It sends the stored `ETag` as `If-None-Match` when the file came from the same URL; `304 Not Modified` leaves the file as it is. The response is capped at 64 MB, the request at 60 seconds. The file is written atomically (temporary file, then rename) with mode `0600`; a failed fetch or a rejected list leaves the previous file.
- **The snapshot** is built by `go generate ./internal/pricing` (`internal/pricing/gen`, `make prices`) with the same `Fetch` and `Convert`, and refreshed by hand when a release needs newer prices.
- **CLI.** `skein prices update [--url <url>]`, `skein prices show <model>` (the matched model, its prices and their origin) and `skein prices list [--filter <text>]`, all with `--json`.

## Consequences

- Estimates work offline from the first run and follow a price fix without rewriting any event.
- A model released after the snapshot has no price until `skein prices update` or an override; its cost shows as partial meanwhile.
- Tiered pricing above 200k tokens, batch and priority rates are not modelled; long-context sessions are underestimated.
- The embedded snapshot adds about 20 KB to the binary.
- A change in LiteLLM's format means a `Convert` change; a list it cannot read fails `prices update` and keeps the previous file.
