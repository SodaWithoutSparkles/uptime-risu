---
version: 0.4.0-alpha.4
---

# ICMP monitors

[Docs map](../README.md) → [Monitors](../monitor.md) → ICMP

An `icmp` monitor sends echo requests with `ping` and reads the reply. See [spec.md §5](../development/spec.md#5-monitoring-engine).

| Key | Type | Default | Required | Impact |
|---|---|---|---|---|
| `target` | string | none | yes | Host name or address to ping. Must not start with `-`. |
| `count` | int, `1`–`20` when set | `4` | no | Number of echo requests. An omitted key leaves `0`, and the checker uses 4. Outside `1`–`20` is `monitor.icmp_count_out_of_range`. |
| `icmp_dialect` | enum | empty | required with `rich_metadata: icmp` | `iputils` or `busybox`. Selects the output parser. |
| `allow_private` | bool | `false` | no | Permits the target to be a private address: loopback, RFC1918, CGNAT `100.64.0.0/10`, link-local (`169.254.0.0/16`, `fe80::/10`), ULA `fc00::/7`, unspecified (`0.0.0.0`, `::`), IPv4-mapped forms of those, and other IANA special-purpose ranges that are not globally reachable. A blocked target is `config_error`. |
| `source_address` | string | global default, else route default | no | Outbound source address, passed to `ping` as `-I <address>`. An IP literal, or IPv6 with an optional `%zone`. Overrides `risu.networking.outbound_source_address`. A hostname is `monitor.source_address_invalid`. A source that does not exist on the host, or a `%zone` naming no interface, is `config_error`. The source also fixes the target's family: an answer of the other family is `unreachable`. |

## Example

```yaml
- id: gateway
  type: icmp
  target: 192.0.2.1
  rich_metadata: icmp
  icmp_dialect: iputils
```

## The `ping` dependency

The check runs `ping -c <count> <target>` from `PATH`. With `source_address` set it runs `ping -c <count> -I <address> <target>`. It opens no raw socket in the daemon. `ping` itself needs permission for an ICMP socket, supplied by root, a setuid binary or `CAP_NET_RAW`.

A `%zone` on `source_address` is validated against the host's interfaces before `ping` runs, so a zone that names no interface is `config_error` rather than a `ping` failure.

A `target` that starts with `-` is rejected at load time, because `ping` would read it as an option rather than as the host to probe. The checker also trims the target and rejects an empty one at run time.

When `ping` is absent, the loader records `exec.missing_dependency`. The check then produces `config_error` at run time. The loader records `icmp.unknown_ping_dialect` when `rich_metadata: icmp` has no valid dialect. In that case extraction does not run and the state does not change.

An exit code alone cannot classify the result. Both ping dialects exit non-zero for an unreachable target and for a socket that cannot be opened. The checker inspects stderr for the configuration case.

## Classification

| Outcome | `result_class` |
|---|---|
| Exit `0` with a reply line or a positive received count | `ok` |
| Exit `0` without reply evidence | `internal_error` |
| Non-zero exit with permission, capability, socket, missing-executable or bind text on stderr | `config_error` |
| Any other non-zero exit | `unreachable` |
| Deadline or killed process | `timeout` |
| Target cannot be resolved | `unreachable`, or `timeout` when the bound expired |
| Empty target, negative count or timeout, missing `ping` | `config_error` |
| A panic | `internal_error` |

## Metadata

With `rich_metadata: icmp`:

| Key | Type | Note |
|---|---|---|
| `icmp_min_ms` | number | Minimum round-trip time. |
| `icmp_avg_ms` | number | Average round-trip time. This value also becomes the recorded latency. |
| `icmp_max_ms` | number | Maximum round-trip time. |
| `icmp_mdev_ms` | number | Round-trip deviation. Present only when the dialect reports it, typically `iputils`. |

A parse failure records the `icmp.unknown_ping_dialect` warning and no keys. State and `result_class` do not change. See [Metadata](metadata.md).

Related: [Common fields](common.md) · [HTTP](http.md) · [TLS](tls.md) · [TCP](tcp.md) · [DNS](dns.md) · [Script](script.md) · [Push](push.md) · [State](state.md) · [Metadata](metadata.md)
