# ADR 0036: Retroactive first segment on explicit start and switch

- Status: accepted
- Date: 2026-12-06

## Context

Under [ADR 0010](0010-recording-resolution.md), a `segment.started` event written outside triage is not retroactive: usage counts toward the task from that point on, and earlier unattached usage (`segment: ""`) stays unattached until triage.

In practice, an agent often starts a session without a task (for example, on `main` or before choosing a ticket), explores the codebase or discusses the plan for several turns, and then calls `start_task` or `switch_task` (via MCP or `task.Service.Start` / `task.Service.Switch`). Because that first `segment.started` was not retroactive, everything the session spent before calling `start_task` or `switch_task` stayed unattached (`segment: ""`). Worse, once the thread has a segment, `skein inbox` no longer lists it ([ADR 0023](0023-inbox-triage.md) restricts the inbox to threads that have never had a segment), leaving that earlier cost permanently orphaned in the untasked bucket.

## Decision

When `task.Service.Start` or `task.Service.Switch` moves a thread onto a task (`via: explicit`):

1. **First segment on an unattached, non-detached thread is retroactive.** If the thread has never had a segment (`len(ThreadSegments) == 0`) and is not explicitly detached (`!SessionState.Detached`), emit `segment.started` with `retroactive: true` and `via: explicit`. At fold time, `attributed_usage` adopts the thread's earlier unattached (`segment: ""`) usage into that segment, just as `skein inbox` acceptance does.
2. **Subsequent switches stay non-retroactive.** If the thread already has at least one segment (whether currently on another task, or previously on a task whose segment was reassigned), emit `segment.started` with `retroactive: false` and `via: explicit`. Earlier tasks keep their usage, and any pre-existing orphaned `""` usage on past multi-segment threads is left untouched.
3. **Explicitly detached threads stay non-retroactive.** If the thread was explicitly detached via `segment.detached` ([ADR 0035](0035-branch-attribution-detach-reassign-and-cost-buckets.md)), emit `segment.started` with `retroactive: false` and `via: explicit`, so intentionally detached ad-hoc work is not pulled into the next task.

This amends the "not retroactive" rule of [ADR 0010](0010-recording-resolution.md) for explicit `start_task` / `switch_task` first segments only. Fold rules, `attributed_usage`, and the event log schema are unchanged.

## Consequences

- Starting or switching an untasked session onto its first task no longer orphans its pre-task exploration cost; `skein show` and `skein cost` attribute the full session cost to the task.
- Switching between tasks or re-attaching after an explicit `segment.detached` continues to draw a clean boundary at the switch point.
- No schema version bump or new event type is required; `segment.started` already supports `retroactive: true` and `via: explicit`.
