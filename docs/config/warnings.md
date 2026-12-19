---
version: 0.4.0-alpha.1
---

[Docs map](../README.md) → [Configuration](../config.md) → warnings

# Warnings

`warnings:` is optional. `suppressed` lists warning identifiers that the loader
flags as suppressed.

| Key | Type | Default | Required | Reload | Impact |
|---|---|---|---|---|---|
| `suppressed` | list of warning identifiers | `[]` | Optional | Yes | Flags matching warnings as suppressed. Suppression never hides a warning. |

`suppressed` appends across files in load order. A repeated identifier is kept
once. An identifier that is not a known warning is a structural error with
identifier `config.suppression_unknown_id`.

A suppressed warning stays in the load result and in every output, with its
suppressed flag set.

## Warning identifiers

| Warning ID | Fires when |
|---|---|
| `stale.max_age_below_runtime` | An active probe has `max_age > 0` and `max_age < interval + timeout`. |
| `stale.long_unknown_window` | `max_age > 24h`. |
| `quorum.no_redundancy_headroom` | The configured quorum threshold equals the enabled member count or the total enabled weight. |
| `any.no_failover_headroom` | An `any` group has one enabled member. |
| `exec.missing_dependency` | A configured executable is absent from `PATH` or is not executable. |
| `icmp.unknown_ping_dialect` | A monitor sets `rich_metadata: icmp`, and its dialect is unknown or `ping` is absent. |
| `push.interval_not_set` | A push monitor sets no `interval`, and `defaults.interval` is not set. |

## Reload

The new suppression set applies to the new load result. `warnings:` is in
neither fingerprint and does not bump `config_generation`. See
[reload.md](reload.md).
