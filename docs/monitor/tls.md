---
version: 0.4.0-alpha.3
---

# TLS monitors

[Docs map](../README.md) → [Monitors](../monitor.md) → TLS

A `tls` monitor completes one verified TLS handshake and asserts the certificate. The daemon uses the system root certificates and starts no external binary. The check works for any TLS service, not only HTTPS. See [spec.md §5](../development/spec.md#5-monitoring-engine).

| Key | Type | Default | Required | Impact |
|---|---|---|---|---|
| `target` | string | none | yes | Host name or IP literal. No scheme, path or port. |
| `port` | int, `1`–`65535` | `443` | no | Destination port. |
| `server_name` | string | the `target` | no | SNI and verification name. It is sent verbatim and is not resolved. |
| `min_days` | int, `0`–`3650` | `14` | no | Minimum days to expiry. A lower value fails the assertion. |
| `allow_private` | bool | `false` | no | Permits the target to be a private address: loopback, RFC1918, CGNAT `100.64.0.0/10`, link-local (`169.254.0.0/16`, `fe80::/10`), ULA `fc00::/7`, unspecified (`0.0.0.0`, `::`), IPv4-mapped forms of those, and other IANA special-purpose ranges that are not globally reachable. A blocked target is `config_error`. |
| `source_address` | string | global default, else route default | no | Outbound source address to bind. An IP literal, or IPv6 with an optional `%zone`. Overrides `risu.networking.outbound_source_address`. A hostname is `monitor.source_address_invalid`. A source that does not exist on the host is `config_error`. The source also fixes the target's family: an answer of the other family is `unreachable`. |

## Example

```yaml
- id: tls-api
  type: tls
  name: API certificate
  target: api.example.com
  port: 443
  min_days: 14
  interval: 6h
  timeout: 10s
  rich_metadata: tls
```

## Verification rule

The handshake must verify the chain against the system roots. The certificate must also verify for `server_name`. The check is healthy when both pass and the certificate has at least `min_days` days left.

A certificate with an expiry below `min_days` is a failed assertion, not a warning. `days_remaining` truncates toward zero, so 4.9 days reports `4`. Set `min_days: 0` to accept any certificate that the chain verification accepts.

## Classification

| Outcome | `result_class` |
|---|---|
| Chain and hostname verified, and `days_remaining` is at least `min_days` | `ok` |
| Expired certificate, not-yet-valid certificate, unknown authority, hostname mismatch, unusable chain, or `days_remaining` below `min_days` | `assertion_failed` |
| TLS protocol failure: peer is not a TLS server, unsupported version, aborted handshake, or no certificate | `assertion_failed` |
| DNS failure, refused connection, reset connection, or no route | `unreachable` |
| Deadline or handshake timeout | `timeout` |
| Invalid target, port, `server_name` or `min_days`, unusable system roots, or a source address that cannot be bound | `config_error` |
| Any other fault, or a panic | `internal_error` |

## Metadata

With `rich_metadata: tls`:

| Key | Type | Note |
|---|---|---|
| `tls_subject` | string | Subject distinguished name of the leaf certificate. At most 255 bytes. |
| `tls_issuer` | string | Issuer distinguished name. At most 255 bytes. |
| `tls_not_before` | string | Start of the validity period, in RFC 3339 format. |
| `tls_not_after` | string | End of the validity period, in RFC 3339 format. |
| `tls_days_remaining` | int | Whole days to `tls_not_after`, truncated toward zero. |
| `tls_serial` | string | Serial number as lowercase hex. At most 128 bytes. |
| `tls_dns_names` | list<string> | First 32 DNS subject alternative names. Each name is at most 255 bytes. |
| `tls_version` | string | Negotiated protocol version, for example `TLS 1.3`. |

The map stays below 8 KiB. The builder drops `tls_dns_names` first, then `tls_serial`, `tls_subject`, `tls_issuer`, `tls_not_before` and `tls_not_after`. `tls_days_remaining` and `tls_version` always survive. Metadata is recorded when the handshake completes, including when only the `min_days` assertion fails. See [Metadata](metadata.md).

## Dependency

None. The daemon performs the handshake in its own process with the Go TLS stack. The host needs no `openssl` binary, and the check needs no extra privilege.

## Use cases

- HTTPS endpoints, without an HTTP request.
- SMTP submission on `465` (implicit TLS).
- MQTT over TLS on `8883`.
- PostgreSQL or MySQL through a TLS-terminating proxy.
- Any TCP service that starts a TLS handshake on connect.

Related: [Common fields](common.md) · [HTTP](http.md) · [TCP](tcp.md) · [ICMP](icmp.md) · [DNS](dns.md) · [Script](script.md) · [Push](push.md) · [State](state.md) · [Metadata](metadata.md)
