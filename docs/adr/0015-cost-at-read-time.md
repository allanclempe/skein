# ADR 0015: Cost, tokens and runtime at read time

- Status: accepted
- Date: 2026-12-01

## Context

The index holds each thread's cumulative usage per segment and model, with the cost the harness reported when it reported one ([spec](../spec/events.md#usage)). [ADR 0014](0014-model-price-table.md) added a price table for usage without a reported cost. People and agents need to see what a task, a thread and a model cost, the same way in `skein show`, `skein list`, `skein cost`, the context line hooks inject ([ADR 0010](0010-recording-resolution.md)) and later the MCP server. [ADR 0007](0007-task-commands-and-short-ids.md) priced whole models (a model with any reported cost kept it, even when part of its usage had none) and marked a partial cost with `+`.

## Decision

- **Priced row by row, on every read.** `index.UsageRows` sums `attributed_usage` (so retroactively adopted usage, `segment: ""`, counts toward the adopting task) per task, thread and model, split by whether the harness reported a cost. Each row is priced on its own: the reported `cost_usd`, else an estimate from the price table, else unknown. Rows are then added up per task, thread and model, so mixed reported, estimated and unknown usage sums exactly. Nothing is written: the event log never holds an estimate, and a price added to `config.toml` or fetched by `skein prices update` applies on the next read.
- **`task.Spend`** carries tokens, `runtime_ms`, `cost_usd` (reported plus estimated; `null` when no part has a cost), `reported_usd`, `estimated_usd`, and the flags `estimated` (part of the cost is an estimate) and `unknown` (part of the usage has no cost, so the real cost is higher). It replaces ADR 0007's `partial` and `total_usd`. The CLI loads the price table into `task.Service.Estimate` on every command that reads cost; `skein resolve`'s context line goes through the same `Show`.
- **One format everywhere** (`internal/format`, outside `internal/cli` because the context line and the MCP server use it too): `$3.10`; below a cent, as many decimals as the first significant digit needs, up to six (`$0.004`); `~$3.10` when part is estimated; `?` when nothing is known, never `$0.00`; `$3.10 + ?` when part is unknown. Tokens compact (`842`, `1.2k`, `84k`, `1.2M`); runtime `34s`, `12m 34s`, `2h 05m`. JSON keeps exact numbers.
- **Commands.** `show` adds the task's total cost and runtime, each thread's runtime and cost on this task, and the per-model table. `list` adds cost and runtime columns, `cost` in `--json`. `skein cost [--task <id>] [--by task|thread|model] [--since <dur>] [--json]` adds up usage per task (default; with `--task`, per thread), thread or model, most expensive first, with a total; usage no task claims is listed as unattached. `--json` always prints every breakdown. Tables are plain `text/tabwriter`.
- **`--since`** keeps usage rows whose latest report has an HLC at or after the cutoff (`90m`, `24h`, `7d`, `2w`). Usage totals are cumulative per thread, segment and model, so a total reported since then counts whole: `--since` selects recently active usage, not the spend inside the window.

## Consequences

- Fixing a price fixes every past cost at once, on every device, without rewriting events.
- Every read that shows cost loads the price table (about 20 KB of JSON) and config.toml; a corrupt `prices.json` or override makes those commands fail until it is fixed.
- `--since` overstates spend for long threads that were active before the cutoff; exact windows would need per-report deltas, which the index does not keep.
- Budgets, alerts and TUIs are left out.
