# Event log spec (draft v0)

Every change to skein data is an immutable event. Current state is the fold of all events from all devices.

## Envelope

```json
{
  "v": 0,
  "id": "01JDXQ5V9K2M8T3R7N4P6W1ZBC",
  "hlc": "1764324131004.00003.laptop-7f3a",
  "device": "laptop-7f3a",
  "type": "ticket.linked",
  "task": "01JDW8H2C5E9QK7M3T1V6R4XNA",
  "data": { "provider": "linear", "key": "BLA-733" }
}
```

| Field | Meaning |
|---|---|
| `v` | spec version |
| `id` | ULID, unique per event |
| `hlc` | hybrid logical clock, `<unix ms, 13 digits>.<counter, 5 digits>.<device>`; sorts lexicographically in causal order |
| `device` | id of the writing device; each device writes only its own ref |
| `type` | event type, `noun.verb` |
| `task` | task id the event applies to, when any |
| `data` | type-specific payload |

## Types

| Type | Data |
|---|---|
| `task.created` | `title` |
| `task.renamed` | `title` |
| `task.closed` / `task.reopened` | — |
| `ticket.linked` | `provider`, `key`, `url?` |
| `ticket.unlinked` | `link` (id of the `ticket.linked` event it cancels) |
| `ticket.refreshed` | `provider`, `key`, `title?`, `status?` |
| `pr.linked` | `provider`, `repo`, `number`, `url?` |
| `pr.refreshed` | `provider`, `repo`, `number`, `state` |
| `commit.linked` | `repo`, `sha` |
| `thread.seen` | `harness`, `session`, `cwd`, `branch?`, `path?`, `started_at` |
| `segment.started` | `harness`, `session` (task in envelope; ends the thread's previous segment) |
| `usage.reported` | `harness`, `session`, `segment` (id of its `segment.started` event, empty while unattached), `model`, `input`, `output`, `cache_read`, `cache_write`, `cost_usd?`, `cost_estimated`, `runtime_ms` |
| `summary.written` | `harness`, `session`, `text` |

Usage is reported per segment as cumulative totals, so a later `usage.reported` for the same session, model and segment replaces the earlier one.

## Fold rules

- **Order:** events are applied in `hlc` order; ties cannot happen because the device id is part of the clock.
- **Scalar fields** (title, closed): last writer wins.
- **Links:** an add/remove set. A link is present when its add event has no remove event pointing at it, so a concurrent add and remove never lose the add silently.
- **Usage:** latest cumulative report per (session, segment, model); totals per task are sums.
