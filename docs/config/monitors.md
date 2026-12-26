---
version: 0.4.0-alpha.3
---

[Docs map](../README.md) → [Configuration](../config.md) → monitors

# Monitors

`monitors:` is a list. Each entry has the common monitor fields and the fields
of its `type`. The common mapping, its defaults and its validation rules are in
[monitor/common.md](../monitor/common.md).

| Type | Page |
|---|---|
| `http` | [http.md](../monitor/http.md) |
| `tls` | [tls.md](../monitor/tls.md) |
| `tcp` | [tcp.md](../monitor/tcp.md) |
| `icmp` | [icmp.md](../monitor/icmp.md) |
| `dns` | [dns.md](../monitor/dns.md) |
| `script` | [script.md](../monitor/script.md) |
| `push` | [push.md](../monitor/push.md) |

Monitors from all files append in file order. Two entries with the same `id` are
an error with identifier `monitor.duplicate_id`, not an override. Two files
cannot contribute fields to one monitor.

Grants in [`access:`](access.md) are resolved after the whole merge, so a grant
can name a monitor id from any file.

The resolution order for `interval`, `timeout` and `max_age` is in
[defaults.md](defaults.md). The common model is
[spec §5.1](../development/spec.md#51-common-monitor-model).
