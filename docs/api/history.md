---
version: 0.4.0-alpha.2
---

# History

[Docs map](../README.md) → [API](../api.md) → History

`GET /api/v1/history` returns availability for one monitor or group over a bounded window. It needs `monitor.read`, `monitor.history.read` and `group.read`.

## Parameters

| Parameter | Required | Default | Accepted values |
|---|---|---|---|
| `kind` | Yes | — | `monitor`, `group` |
| `resource` | Yes | — | A configured resource id |
| `from` | No | `to` minus 24 hours | RFC 3339 timestamp |
| `to` | No | Now, truncated to the second | RFC 3339 timestamp |
| `resolution` | No | `auto` | `auto`, `hourly` |
| `include` | No | None | `results`, for a monitor with `resolution=auto` |
| `limit` | No | `50` | `1` to `200`. Values above `200` are clamped. A malformed value uses the default. |

The window must be longer than zero and at most 90 days. `from` must be before `to`. An unknown or invisible resource is `404`.

## Resolution

| Value | Source | Response carries |
|---|---|---|
| `auto` | State intervals reconstructed from the transition log | `resolution: "intervals"` and `intervals` |
| `hourly` | Warm rollup tier | `resolution: "hourly"` and `buckets` |

`include=results` with `resolution=hourly` is `400`.

## Response

| Field | Meaning |
|---|---|
| `resource` | The queried `id` and `kind` |
| `window` | The resolved `from` and `to` |
| `resolution` | The evidence used: `intervals` or `hourly` |
| `availability` | Null when `covered_seconds` is zero |
| `covered_seconds` | Time with a known state |
| `coverage` | The covered fraction of the window |
| `max_observation_gap_seconds` | The largest gap between observations |
| `observations` | The number of observations |
| `config_generation` | The configuration generation used |
| `downsampled` | Whether the intervals were reduced |
| `interval_bucket_seconds` | The interval bucket width |
| `intervals` | The state intervals, for `resolution=auto` |
| `bucket_seconds` | The rollup bucket width, for `resolution=hourly` |
| `buckets` | The rollup buckets, for `resolution=hourly` |

`UNKNOWN` time is excluded from both the numerator and the denominator. An unavailable figure is null, never zero.

## `include=results`

`include=results` adds a `results` array for a monitor. Each result carries `at`, `ok`, `result_class`, `latency_ms`, `error` and optional `metadata`.

The metadata is the stored JSON object. It is omitted when absent, invalid, or larger than 8 KiB. A truncated object is never published. The array is oldest first. An empty result set is `[]`, not a missing key.

For a group with `resolution=auto`, the `results` value is ignored, because group evaluations are not stored as results. A group's observations are its transition timestamps.

The same check data is live on [`GET /api/v1/events?include=results`](sse.md). The live frame shares `at`, `result_class`, `latency_ms` and `error`. It adds `monitor_id`, `state` and `next_check_at`, and it omits `ok` and `metadata`. Read metadata from this projection. The live frame never carries it.

## Limits

| Bound | Value | On breach |
|---|---|---|
| Transitions in one window | 20,000 | `422` |
| Observations in one window | 300,000 | `422` |
| Rollup buckets in one window | 2,000 | `422` |
| Results page | 200 | Clamped |
| Window length | 90 days | `400` |

The `422` body is:

```json
{"error": {"type": "window_too_large", "message": "..."}}
```

The message is bounded and contains no caller input. A window that hits a cap is refused, never truncated. A truncated window produces a false availability figure. Narrow the window and retry.

An hourly window must tile the stored rollup grid. A window that does not align is `400`. An empty warm tier is `200` with `buckets: []`, `bucket_seconds: 0` and null availability.

For `resolution=hourly`, `max_observation_gap_seconds` counts gaps between consecutive observations, including across bucket boundaries and empty buckets. A bucket with fewer than two observations reports its width in that bucket's `max_gap_seconds`, not directly as the window summary. Only observed (`observations > 0`) buckets missing either the stored first or last observation time (or with intra-bucket or cross-bucket inverted observation timestamps) break cross-bucket gap measurement rather than inventing a cross-bucket span; empty buckets do not break adjacency. A bucket with `observations >= 2` keeps its intra-bucket `max_gap_seconds` in the summary even when missing boundary times or when timestamps are inverted, and a single-observation bucket adjacent to such a break folds its bucket width (or larger stored `max_gap_seconds`) into `max_observation_gap_seconds` when another gap was measured. If the window has buckets but no gap in the window is measurable, the summary reports the full window length.

## Anonymous public variant

`GET /api/v1/status/{id}/history` answers the same question for one published resource without a token. The window rules, the fetch caps and the `422` body are identical to `GET /api/v1/history`. Only the request surface and the projection differ.

| Aspect | `GET /api/v1/history` | `GET /api/v1/status/{id}/history` |
|---|---|---|
| `kind` | Query parameter | Resolved from the id |
| `config_generation` | Present | Absent |
| `include` | Optional | Not accepted |
| `results` | Only with `include=results` | Always present for a monitor, absent for a group |
| Result fields | `at`, `ok`, `result_class`, `latency_ms`, `error`, `metadata` | `at`, `ok`, `latency_ms` |
| Results page | `limit`, default 50, capped at 200 | Fixed 200 |

The public result array keeps only the timestamp, the outcome and the latency. The error text, result class and metadata are dropped, because they can carry internal addresses and tokens.

An unpublished or unknown resource, or a disabled public view, is `404`. A missing history store is `503`. The public route never answers `401`.

## Bulk public variant

`GET /api/v1/status/history?window=24h` returns availability intervals for all published resources in one anonymous, TTL-cached response. It requires `access.public_status: true` (`404` when disabled) and rejects a request body (`400`).

| Parameter | Default | Accepted values |
|---|---|---|
| `window` | `24h` | `1h`, `6h`, `24h`, `7d`, `30d` (other values return `400`) |

The response carries `window` (`from`, `to`), `cache_ttl_seconds`, and `items` keyed by published resource id. Each item carries `resource`, `availability`, `covered_seconds`, `coverage`, `downsampled`, `interval_bucket_seconds`, and `intervals`. A monitor item also carries `interval_ms` (omitted when zero): it is intentionally exposed on this public route so status pages can size bars. If a resource hits the 20,000-transition cap, its item sets `truncated: true` with `intervals: []` instead of returning `422`. The response omits `results`, `config_generation`, error text, and metadata.

Caching uses `access.public_status_cache_ttl` (default `30s`, maximum `1h`). Cached responses send `Cache-Control: public, max-age=<remaining>`. Setting `public_status_cache_ttl: 0` disables caching and sends `Cache-Control: no-store`. Concurrent misses for the same window are coalesced, and the shared build runs on a detached, bounded context so a disconnected caller does not fail waiters. A config reload clears the cache immediately.

If more than 200 resources are published, the route returns `422` with error type `too_many_resources`. It shares the concurrent anonymous history limit (`503` with error type `history_capacity` and `Retry-After: 5`).

## Example

```console
$ curl -sS "$RISU_URL/api/v1/history?kind=monitor&resource=web&from=2026-11-01T00:00:00Z&to=2026-11-02T00:00:00Z" \
    -H "Authorization: Bearer $RISU_TOKEN"
```
