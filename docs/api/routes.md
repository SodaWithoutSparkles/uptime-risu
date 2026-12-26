---
version: 0.4.0-alpha.4
---

# Routes

[Docs map](../README.md) → [API](../api.md) → Routes

## Route table

| Method | Path | Permission(s) | Notes |
|---|---|---|---|
| `GET` | `/api/v1/status` | None (anonymous) | Public view. Published resources only. `404` when `access.public_status` is false. |
| `GET` | `/api/v1/status/history` | None (anonymous) | Cached bulk public intervals. See [history](history.md#bulk-public-variant). |
| `GET` | `/api/v1/status/{id}` | None (anonymous) | Public detail of one published resource. See [Public resource detail](#public-resource-detail). |
| `GET` | `/api/v1/status/{id}/history` | None (anonymous) | Public availability. See [history](history.md#anonymous-public-variant). |
| `GET` | `/api/v1/status/{id}/incidents` | None (anonymous) | Public incident listing. `limit` defaults to 50 and is capped at 200. |
| `GET` | `/api/v1/state` | `monitor.read` + `group.read` | Snapshot of monitors and groups. Reduced for `status-only`. |
| `GET` | `/api/v1/monitors` | `monitor.read` | Listing. Scope-filtered. |
| `GET` | `/api/v1/monitors/{id}` | `monitor.read` | One monitor. `404` when absent or invisible. |
| `GET` | `/api/v1/groups` | `group.read` | Listing. Withheld children are counted, never named. |
| `GET` | `/api/v1/groups/{id}` | `group.read` | One group. `404` when absent or invisible. |
| `GET` | `/api/v1/history` | `monitor.read` + `monitor.history.read` + `group.read` | Bounded availability query. See [history](history.md). |
| `GET` | `/api/v1/incidents` | `incident.read` | Bounded, filtered listing, newest opened first. |
| `GET` | `/api/v1/incidents/{id}` | `incident.read` | One incident. `404` when absent or invisible. |
| `POST` | `/api/v1/incidents/{id}/acknowledge` | `incident.read` + `incident.acknowledge` | Idempotent. Returns the updated incident. |
| `GET` | `/api/v1/alerts/silences` | `alert.silence` | Silence listing. |
| `POST` | `/api/v1/alerts/silence` | `alert.silence` | Create one silence. Returns `201`. |
| `DELETE` | `/api/v1/alerts/silences/{id}` | `alert.silence` | Delete one silence. Returns `204`. |
| `GET` | `/api/v1/warnings` | `warnings.read` | Active configuration warnings, suppressed ones included. |
| `GET` | `/api/v1/events` | `monitor.read` + `group.read` | SSE stream. `?include=results` adds live `result` frames. See [SSE](sse.md). |
| `GET` | `/api/v1/push/{id}` | Push token | Heartbeat ingest. Not a principal. See [push](push.md). |
| `POST` | `/api/v1/push/{id}` | Push token | Heartbeat ingest with an optional JSON body. |

Every declared permission must be granted. A caller that holds only one of two required permissions receives `403`. The route gate is the floor. Each handler then filters the response to the caller's grants.

## Visibility

| Condition | Answer |
|---|---|
| Resource absent | `404` |
| Resource outside the caller's grants | `404` |
| Resource unpublished and the caller is `status-only` | `404` |
| Child outside the caller's grants | Dropped from the group's `children` and counted in `withheld_children` |

An invisible resource is indistinguishable from an absent one. Listings and event streams drop invisible resources without a placeholder.

`GET /api/v1/monitors` and `GET /api/v1/groups` wrap their rows in `{"monitors": [...]}` and `{"groups": [...]}`. The `{id}` routes return one bare object. The snapshot document carries `probe`, `generated_at`, `monitors` and `groups`. Its arrays are always present and empty rather than null. The `probe` object carries `id`, `name` and `overdue_grace_ms`, and `public_url` when `risu.public_url` is set. `overdue_grace_ms` is always present; it is the panel's overdue grace in milliseconds (`0` disables the grace). Both the full document and the public status document carry all of these fields.

## Projections

| Object | Caller | Fields |
|---|---|---|
| Monitor | `admin`, `operator`, `viewer` | `id`, `name`, `state`, `result_class`, `last_check_at`, `next_check_at`, `latency_ms`, `error`, `scheduler_lag_ms`, `enabled`, `published`, `type`, `interval_ms`, `max_age_ms` |
| Monitor | `status-only` | `id`, `name`, `state`, `published`, `enabled` |
| Group | `admin`, `operator`, `viewer` | `id`, `name`, `state`, `policy`, `published`, `tolerate_degraded`, `degraded_floor`, `degraded_children`, `quorum_threshold`, `up_children`, `down_children`, `unknown_children`, `config_generation`, `children`, `withheld_children`, `weights`, `available_weight`, `unknown_weight`, `total_weight`, `weights_complete` |
| Group | `status-only` | `id`, `name`, `state`, `published`, `children`, `withheld_children` |

The reduced projection omits diagnostics, timings, policy values and weights. It contains published resources only.

`last_check_at` is null when the monitor was never checked. `next_check_at` is null when the monitor is not scheduled. The `error` string is capped at 200 bytes. A push monitor has a null `next_check_at` and a `latency_ms` of `0`, because no probe runs.

`tolerate_degraded` is null when the operator did not configure a budget. For
`all`, `quorum` and `weighted` null means unlimited; for `any` it behaves as
`0` (§6.4), because the policy's `UP` row already requires every member to be
available. An explicit `0` is the strict setting. `available_weight`, `unknown_weight` and `total_weight` are null when a child is withheld. `weights_complete` is false in that case.

### Public status document

| Object | Fields |
|---|---|
| Document | `probe`, `generated_at`, `monitors`, `groups` |
| Probe | `id`, `name`, `overdue_grace_ms`, and `public_url` when configured |
| Monitor | `id`, `name`, `state` |
| Group | `id`, `name`, `state`, `children`, `withheld_children` |

### Public resource detail

`GET /api/v1/status/history` returns cached availability intervals for published resources in one call. See [history](history.md#bulk-public-variant). It intentionally includes `interval_ms` for published monitors so status pages can size bars, while `GET /api/v1/status` and `GET /api/v1/status/{id}/history` omit scheduling fields. Because this route sits beside `/api/v1/status/{id}`, the resource id `history` is reserved.

`GET /api/v1/status/{id}`, `GET /api/v1/status/{id}/history` and `GET /api/v1/status/{id}/incidents` expose one published resource. They are anonymous and outside the permission system. No token is needed, and a token that is invalid, status-only or holds no permissions changes nothing.

These routes answer `404` when `access.public_status` is false, when the id is unknown, or when the resource is unpublished; unknown and unpublished are the same answer, so a caller cannot use them to enumerate resources. A provider/snapshot failure or a missing history or incidents dependency is `503`, and these routes never answer `401` or `403`.

The id is resolved against the snapshot. A monitor id wins a collision with a group id.

```json
{"resource": {"kind": "monitor", "id": "web", "name": "web", "state": "UP", "published": true}}
```

A group adds its published children and counts the rest:

```json
{
  "resource": {"kind": "group", "id": "site", "name": "site", "state": "DEGRADED", "published": true},
  "children": [
    {"kind": "monitor", "id": "web", "name": "web", "state": "UP", "published": true}
  ],
  "withheld_children": 2
}
```

`children` and `withheld_children` are present for a group only. A monitor carries neither key. `children` is `[]` when every child is withheld. `resource.published` is always `true`, because reaching the document means the resource is published.

`GET /api/v1/status/{id}/history` returns the [history](history.md#anonymous-public-variant) document without `config_generation`, with a reduced `results` array.

`GET /api/v1/status/{id}/incidents?limit=50` returns the resource's own incidents in every state, newest opened first:

```json
{"incidents": [{"id": 12, "state": "resolved", "opened_at": "2026-11-10T09:00:00Z", "resolved_at": "2026-11-10T09:04:12Z", "duration_s": 252}]}
```

`state` is `open` or `resolved`. `resolved_at` is null while the incident is open, and `duration_s` then measures to the request time. A public incident carries no `error`, `metadata`, `result_class`, `class`, `cause`, `acknowledged_at` or `resource`: free-text errors can contain internal addresses and tokens. A group's listing is the group's own rows only. It never aggregates the group's children.

## Warnings

`GET /api/v1/warnings` returns the warnings of the active configuration, including suppressed ones:

```json
{
  "warnings": [
    {
      "id": "exec.missing_dependency",
      "severity": "warning",
      "resource": "web",
      "path": "monitors[0].command",
      "message": "a required executable was not found or cannot be executed",
      "suppressed": false,
      "file": "20-monitors.yaml",
      "line": 12
    }
  ]
}
```

`severity` is `error` or `warning`. `resource`, `file` and `line` are omitted when empty or zero. The array is `[]`, never null. The route is gated by `warnings.read` and is not scope-filtered, because a warning describes the node configuration and not a resource.

## Route details

| Route | Detail |
|---|---|
| `GET /api/v1/incidents` | Accepts `resource`, `kind`, `state`, `from`, `to` and `limit`. `state` is `open` or `resolved`. `limit` defaults to 100 and is capped at 1,000. |
| Incident document | `id`, `resource`, `opened_at`, `resolved_at`, `acknowledged_at`, `result_class`, `class`, `cause`, `duration_seconds`, `open` |
| `POST /api/v1/alerts/silence` | Takes `resource`, `kind`, `until`, `duration`, `reason`. Exactly one of `until` and `duration` is required. |
| Silence document | `id`, `resource`, `created_at`, `until`, `reason`, `active`. `until` is exclusive. |

An open incident measures `duration_seconds` to the current time. Acknowledging keeps the first acknowledgement time. A silence needs a future RFC 3339 `until`, or a positive Go duration of at most 90 days. A `duration` is added to the exact current time, and the server rounds any fractional deadline up to the next whole second (as it does for fractional RFC 3339 `until` values) so the silence cannot end early; `until - created_at` is therefore up to `duration + 1s` for whole-second durations and strictly less than `duration + 2s` for durations with fractional seconds. Deadlines that round past `9999-12-31T23:59:59Z` return `400`. Its `reason` is at most 200 bytes and can be empty. An invisible resource is `404`. A visible id that no configured resource has is `400`. An absent silence and a silence over an invisible resource are both `404`, and neither is deleted.

`GET /api/v1/alerts/silences` accepts `active` and `limit`. `active` defaults to `true`. A malformed `active` is `400`. An expired silence is deleted after the period set by `retention.silences`, which defaults to 30 days; `0` keeps it indefinitely.
