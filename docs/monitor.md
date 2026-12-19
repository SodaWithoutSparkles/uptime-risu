---
version: 0.4.0-alpha.1
---

# Monitors

[Docs map](README.md) → Monitors

A monitor is one configured check. Its `id` is the stable identity that history, group membership and incidents use. A monitor has one `type`.

| Need | Type | Page |
|---|---|---|
| HTTP or HTTPS endpoint health | `http` | [HTTP](monitor/http.md) |
| TLS certificate validity and expiry | `tls` | [TLS](monitor/tls.md) |
| Open TCP port | `tcp` | [TCP](monitor/tcp.md) |
| Open unix-domain socket | `tcp` | [TCP](monitor/tcp.md) |
| Host reachability by echo | `icmp` | [ICMP](monitor/icmp.md) |
| DNS records | `dns` | [DNS](monitor/dns.md) |
| Local program decides health | `script` | [Script](monitor/script.md) |
| External system reports its own state | `push` | [Push](monitor/push.md) |

## Shared pages

| Topic | Page |
|---|---|
| Common fields, defaults and precedence | [Common fields](monitor/common.md) |
| Thresholds, `UNKNOWN`, staleness and boot aging | [State](monitor/state.md) |
| Metadata, history and scheduling | [Metadata](monitor/metadata.md) |

`docs/development/spec.md` §5 and §7 are normative. If this page and the code disagree, the code wins.

## Minimal example

```yaml
monitors:
  - id: api
    type: http
    url: https://api.example.com/health
```
