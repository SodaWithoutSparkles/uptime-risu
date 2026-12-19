---
version: 0.4.0-alpha.1
---

[Docs map](../README.md) → [Configuration](../config.md) → retention

# Retention

`retention:` is optional. Every key has a default, so the daemon always has a
retention policy.

| Key | Type | Default | Required | Reload | Impact |
|---|---|---|---|---|---|
| `results` | duration | `168h` (7 days) | Optional | Yes | Retention of high-resolution check results. `0` keeps them forever. |
| `intervals` | duration | `168h` (7 days) | Optional | Yes | Retention of the derived interval cache. `0` keeps it forever. Open intervals are never deleted. |
| `rollups` | duration | `2160h` (90 days) | Optional | Yes | Retention of the warm rollup tier, hourly by default. `0` keeps it forever. |
| `transitions` | duration | `0` | Optional | Yes | Retention of the durable transition log. `0` keeps it forever. |
| `incidents` | duration | `0` | Optional | Yes | Retention of incident records. `0` keeps them forever. |
| `silences` | duration | `720h` (30 days) | Optional | Yes | Retention of expired silences. `0` keeps them forever. |
| `cleanup_interval` | duration | `1h` | Optional | Yes | Delay from the end of one cleanup pass to the start of the next. Must be greater than `0`. Shortened to the shorter of `rollup_bucket` and `cleanup_interval` while catching up; the new value applies after the current cycle. |
| `rollup_bucket` | duration | `1h` | Optional | Yes | Width of one warm rollup bucket. Must be greater than `0` and a whole number of minutes. |

`results`, `intervals`, `rollups`, `transitions`, `incidents` and `silences`
accept `0` or a positive duration. A negative value is an error.
`cleanup_interval` and `rollup_bucket` must be greater than `0`.

## Operational impact

When a check result expires, cleanup keeps the latest accepted check time for
that monitor. This lets a restart honor a heartbeat deadline or `max_age` that
outlasts the raw history. The timestamp carries no diagnostics or metadata.
Cleanup cannot recover times already pruned by an older version.

Cleanup rolls warm buckets before it prunes rows. A result that is about to be
deleted has already contributed to availability. If a pass reaches its work
limit with closed buckets still waiting, the next pass starts after the shorter
of `rollup_bucket` and `cleanup_interval`. Normal `cleanup_interval` applies once the
backlog clears or after a failed pass. The wait is measured from the end of one pass to the start of the next.

A change to `rollup_bucket` is a rebuild. The next cycle clears the warm tier
and reseeds it at the new width.

`rollup_bucket` can exceed `rollups`. Every bucket in the retained window is
then incomplete, and the warm tier has nothing to roll up.

A reload reads the new policy at the next maintenance cycle. `retention:` is in
neither fingerprint and does not bump `config_generation`. See
[reload.md](reload.md).

Retention behavior is specified in
[spec §8](../development/spec.md#8-sqlite-storage-and-retention).
