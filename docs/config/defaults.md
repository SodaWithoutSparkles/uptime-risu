---
version: 0.4.0-alpha.2
---

[Docs map](../README.md) → [Configuration](../config.md) → defaults

# Defaults

`defaults:` is optional. It supplies the base values for every monitor that
does not set its own.

| Key | Type | Default | Required | Reload | Impact |
|---|---|---|---|---|---|
| `interval` | duration | `30s` | Optional | Yes | Default check cadence. Must be greater than `0`. |
| `timeout` | duration | `10s` | Optional | Yes | Default execution timeout. Must be greater than `0`. |
| `max_age` | duration | `max(3 × interval, 60s)`, which is `90s` at the default interval | Optional | Yes | Default maximum observation age. `0` disables staleness. Negative values are rejected. |

Precedence is the monitor value, then the `defaults:` value, then the built-in
value.

## `max_age` resolution

When `defaults.max_age` is omitted, each monitor derives
`max(3 × its own interval, 60s)`. This value can differ from the value derived
from the global interval.

When `defaults.max_age` is set, every monitor without its own `max_age`
inherits it. This rule includes a monitor that overrides `interval`.

For a push monitor the inherited value is constrained: its effective `max_age`
must be at least its `interval` and must not be `0`. A `defaults.max_age`
shorter than a push monitor's interval, or an inherited `0`, is a structural
error (`monitor.push_maxage_below_interval` or `monitor.push_maxage_zero`);
it is not a warning.

A push monitor without its own `max_age` and without `defaults.max_age` uses
`interval + 1h`.

`failure_threshold` and `recovery_threshold` are not part of `defaults:`. Their
built-in default is `1`.

## Reload

Resolved defaults are part of the semantic fingerprint. Monitors that inherit a
changed value are rescheduled. See [reload.md](reload.md).
