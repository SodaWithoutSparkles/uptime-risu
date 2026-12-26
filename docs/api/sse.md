---
version: 0.4.0-alpha.2
---

# Events (SSE)

[Docs map](../README.md) → [API](../api.md) → Events (SSE)

`GET /api/v1/events` returns `text/event-stream`. It needs `monitor.read` and `group.read`.

## Authentication

| Source | Behavior |
|---|---|
| `Authorization: Bearer <token>` | Always wins when present |
| `?access_token=<token>` | Accepted on this route only, for browser `EventSource` clients |

A malformed header does not fall back to the query parameter. A credential that is revoked during the stream is rechecked on the next heartbeat.

The panel uses the header: it reads the stream with `fetch`, so the bearer token never appears in a URL or in a proxy access log. `?access_token=` remains only for third-party `EventSource` clients, which cannot set request headers. The panel also binds its stored token to the daemon origin it was entered for and does not send it to a different origin.

## Events

| Event | Payload |
|---|---|
| `transition` | `id`, `resource_kind`, `resource_id`, `from_state`, `to_state`, `at`, `cause` |
| `result` | `monitor_id`, `at`, `state`, `result_class`, `latency_ms`, `error`, `next_check_at`. Opt-in, see below. |
| `resync` | `reason`, currently `replay_unavailable`, and optional `reset_cursor` |

The SSE `id:` line carries the transition id only. The payload repeats it, so a client can deduplicate. A `result` frame has no `id:` line.

```text
id: 42
event: transition
data: {"id":42,"resource_kind":"monitor","resource_id":"web","from_state":"UP","to_state":"DOWN","at":"2026-11-02T10:00:00Z","cause":"check"}

```

## Live results (`include=results`)

`GET /api/v1/events?include=results` adds live `result` frames to the transition stream. Without the parameter, the stream carries transitions only. An unknown `include` value is ignored.

| Key | Meaning |
|---|---|
| `monitor_id` | The monitor that produced the result |
| `at` | Observation time, RFC 3339 UTC |
| `state` | The monitor state after the result |
| `result_class` | The result class of the check |
| `latency_ms` | The measured latency. `0` when the check has no measurement. |
| `error` | The bounded diagnostic, at most 200 bytes. Empty when there is none. |
| `next_check_at` | The next scheduled check, or empty for an unscheduled monitor (push, disabled) |

```text
event: result
data: {"monitor_id":"web","at":"2026-11-02T10:00:05Z","state":"UP","result_class":"ok","latency_ms":42,"error":"","next_check_at":"2026-11-02T10:01:05Z"}
```

The transition stream remains the authority for state changes. A result frame reports the state that the result left behind, but a client must not count it as a transition.

### Live-only behavior

- Results are live only. A client receives the results published after the stream opens.
- The server never replays a result. `Last-Event-ID` does not affect them.
- A result frame has no `id:` line and no event id. The cursor remains the last transition id.
- A dropped result does not produce `resync`, and it does not move the transition drop counter. A full result buffer cannot disturb transition replay. The next snapshot poll repairs the gap.
- Results are scope-filtered. A result for a monitor outside the caller's grants is not delivered.
- A `status-only` principal never receives result frames, even when it sends `include=results`.

## Resume and replay

| Rule | Behavior |
|---|---|
| Cursor | Send `Last-Event-ID: <id>` or `?last_event_id=<id>`. The header wins. |
| Bad cursor | The value must be a non-negative integer, or the route answers `400`. |
| Order | The server subscribes to the live stream first, then replays from the durable transition log. |
| Batch size | Replay runs in batches of 1,000 rows. |
| Replay cap | A replay above 20,000 rows is abandoned. The client receives `resync` and must refetch the snapshot. |
| Retention gap | Retention that removed the gap also produces `resync`. The `resync` frame has no `id:` line. |
| Cursor above the head | A cursor above the highest transition id ever issued, for example after a restore from an older backup, produces `resync` with `reset_cursor: true`. Clear the old cursor immediately and refetch the snapshot. The next live transition can have a lower id. Keep the cursor for all other resyncs. |
| Bus overflow | A bus overflow also produces `resync`. |
| Absent dependency | An absent bus or transition reader is `503`. |

## Heartbeats

A heartbeat comment (`: heartbeat`) is sent every 15 seconds. Each heartbeat revalidates the credential and re-runs the route permissions. A revoked credential closes the stream without a data frame. The next reconnect receives `401` or `403`.

## Filtering

Replay, the live transition stream and the result stream are all scope-filtered. An event for a resource outside the caller's grants is not delivered. A skipped transition does not advance the cursor. A skipped result is dropped without a trace, because it has no cursor.

The client must treat snapshots as authoritative. SSE carries changes after the snapshot. See [spec §10.3](../development/spec.md#103-sse-requirements) and [spec §11.6](../development/spec.md#116-authorization-enforcement).

## Example

```console
$ curl -sS -N "$RISU_URL/api/v1/events" \
    -H "Authorization: Bearer $RISU_TOKEN" \
    -H "Last-Event-ID: 41"
```
