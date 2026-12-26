---
version: 0.4.0-alpha.4
---

[Docs map](README.md) → Configuration

# Configuration

`risud`, `risu config validate` and `risu config show` read the same YAML
configuration. The path is one file, or a directory of top-level `*.yaml` and
`*.yml` files. A directory loads its files in filename sort order and merges
them into one tree. Subdirectories are ignored, and a directory with no YAML
file is an error.

Decoding is strict. An unknown key is a structural error with identifier
`config.unknown_field`, not a silent no-op. A file holds exactly one YAML document, and an empty file contributes nothing.

Durations are Go duration strings such as `30s`, `5m` or `48h`. A bare integer
is seconds, so `max_age: 0` disables staleness. Counts and weights are absolute integers, never percentages.

A structural error rejects the whole configuration. `Load` returns no
configuration, and a reload keeps the last-known-good configuration.
Environmental findings are warnings: the configuration applies, each warning
has a stable identifier, and a suppressed warning stays visible. See
[spec §4.2](development/spec.md#42-configuration-lifecycle) and [§4.3](development/spec.md#43-validation-feedback).

| Block | Contents |
|---|---|
| [`risu:`](config/risu.md) | Probe name, listen address, data directory, concurrency, timezone, CORS and inbound timeouts. |
| [`defaults:`](config/defaults.md) | Base interval, timeout and `max_age` for monitors. |
| [`retention:`](config/retention.md) | How long results, intervals, rollups, transitions and incidents are kept. |
| [`warnings:`](config/warnings.md) | Warning identifiers that the loader flags as suppressed. |
| [`notifications:`](config/notifications.md) | Destinations, rate limits, coalescing and incident triggers. |
| [`access:`](config/access.md) | Public status, bearer tokens, roles and grants. |
| [`monitors:`](config/monitors.md) | The checks that run. |
| [`groups:`](config/groups.md) | Availability policies over monitors and groups. |

Loading, merge rules and validation exit codes are in [merge.md](config/merge.md). Reload behavior is in [reload.md](config/reload.md).

```yaml
monitors:
  - id: api
    type: http
```

A working split example is in [`examples/config.d`](../examples/config.d).
