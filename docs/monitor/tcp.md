---
version: 0.4.0-alpha.4
---

# TCP monitors

[Docs map](../README.md) → [Monitors](../monitor.md) → TCP

A `tcp` monitor opens one connection. A completed connection is the whole assertion. The check closes the connection at once and reads no byte and writes no byte. See [spec.md §5](../development/spec.md#5-monitoring-engine).

| Key | Type | Default | Required | Impact |
|---|---|---|---|---|
| `target` | string | none | yes, in TCP mode | Host name, IPv4 literal or IPv6 literal. Brackets around IPv6 are accepted. |
| `port` | int, `1`–`65535` | none | yes, in TCP mode | Destination port. |
| `socket` | string | none | yes, in socket mode | Absolute filesystem path of a unix-domain socket. |
| `allow_private` | bool | `false` | no | Permits the target to be a private address: loopback, RFC1918, CGNAT `100.64.0.0/10`, link-local (`169.254.0.0/16`, `fe80::/10`), ULA `fc00::/7`, unspecified (`0.0.0.0`, `::`), IPv4-mapped forms of those, and other IANA special-purpose ranges that are not globally reachable. A blocked target is `config_error`. Socket mode ignores it. |
| `source_address` | string | global default, else route default | no | Outbound source address to bind. An IP literal, or IPv6 with an optional `%zone`. Overrides `risu.networking.outbound_source_address`. A hostname is `monitor.source_address_invalid`. A source that does not exist on the host is `config_error`. The source also fixes the target's family: an answer of the other family is `unreachable`. Socket mode ignores it. |

## Examples

```yaml
- id: postgres
  type: tcp
  target: db.internal
  port: 5432
  interval: 15s
```

```yaml
- id: docker
  type: tcp
  socket: /var/run/docker.sock
```

## Addressing modes

Set `target` and `port`, or set `socket`. The two modes are exclusive. A socket with an explicit target or port is an error. A monitor with neither mode is an error.

A socket path must be absolute, at most 107 bytes, and free of whitespace and NUL. A path that starts with `@` is rejected, because abstract sockets are not supported. These rules are load errors.

The daemon user needs permission to connect to the socket. Membership in the group that owns the socket is the usual way to grant it. For `/var/run/docker.sock` the group is usually `docker`.

## Classification

| Outcome | `result_class` |
|---|---|
| Connection completed | `ok` |
| DNS failure, refused or reset connection, no route, missing socket file, path that is not a socket | `unreachable` |
| Deadline or dial timeout | `timeout` |
| Empty or unparsable target, invalid port, invalid socket path, socket permission or argument error, or a source address that cannot be bound | `config_error` |
| Any other fault, or a panic | `internal_error` |

For a unix socket, the dial errno decides the class:

| Unix socket dial errno | `result_class` |
|---|---|
| `EACCES`, `EPERM`, `EINVAL`, `ENOTDIR`, `ELOOP` | `config_error` |
| `ENOENT`, `ECONNREFUSED`, `ECONNRESET`, `ENOTSOCK` | `unreachable` |
| Deadline | `timeout` |

Any other errno uses the network-level classifier. Metadata: none. See [Metadata](metadata.md).

Related: [Common fields](common.md) · [HTTP](http.md) · [TLS](tls.md) · [ICMP](icmp.md) · [DNS](dns.md) · [Script](script.md) · [Push](push.md) · [State](state.md) · [Metadata](metadata.md)
