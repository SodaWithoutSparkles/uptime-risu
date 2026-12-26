---
version: 0.4.0-alpha.3
---

# DNS monitors

[Docs map](../README.md) → [Monitors](../monitor.md) → DNS

A `dns` monitor runs one `dig` query and asserts the response. See [spec.md §5](../development/spec.md#5-monitoring-engine).

| Key | Type | Default | Required | Impact |
|---|---|---|---|---|
| `target` | string | none | yes | Name to resolve. Must not contain whitespace or start with `-` or `@`. |
| `record_type` | string | `A` | no | Query type. Starts with a letter and contains only letters and digits. Stored uppercase. |
| `server` | string | empty | no | Resolver to query. Empty uses the system resolver. Must not contain whitespace or start with `-` or `@`. |
| `expect_rcode` | string | `NOERROR` | no | Accepted response code. Letters and digits only. Stored uppercase and compared case-insensitively. |
| `expect_answers` | list<string> | empty | no | Each entry must equal one answer DATA field. Comparison ignores case and one trailing dot. |
| `min_answers` | int, `0`–`1024` | `1` | no | Minimum answer count. `0` accepts NODATA. |
| `allow_private` | bool | `false` | no | Permits the `server` to be a private address: loopback, RFC1918, CGNAT `100.64.0.0/10`, link-local (`169.254.0.0/16`, `fe80::/10`), ULA `fc00::/7`, unspecified (`0.0.0.0`, `::`), IPv4-mapped forms of those, and other IANA special-purpose ranges that are not globally reachable. It applies to `server`, not to `target`. A blocked server is `config_error`. |
| `source_address` | string | global default, else route default | no | Outbound source address, passed to `dig` as `-b <address>`. An IP literal, or IPv6 with an optional `%zone`. Overrides `risu.networking.outbound_source_address`. A hostname is `monitor.source_address_invalid`. A source that does not exist on the host is `config_error`. A `%zone` is `monitor.source_address_zone_unsupported` at load, because `dig -b` cannot bind a scope. The source also fixes the server's family: an answer of the other family is `unreachable`. |

## Example

```yaml
- id: www
  type: dns
  target: www.example.com
  record_type: A
  expect_answers: ["203.0.113.10"]
```

## The `dig` dependency

The check runs this command:

```text
dig @<server> <target> <record_type> +yaml +time=<seconds> +tries=1
```

The `@<server>` argument is omitted when `server` is empty. When `server` is set, the checker resolves and validates it first and passes only the numeric address; `dig` never receives a resolvable name, and a server that cannot be resolved is not queried at all (`unreachable`, or `timeout` when the bound expired). With `source_address` set, `-b <address>` is inserted before `-q`. A source that carries a zone is rejected at load (`monitor.source_address_zone_unsupported`, or `risu.outbound_source_address_zone_unsupported` when inherited), because `-b` cannot bind a scope. `+time=<seconds>` is `ceil(timeout)` clamped to `1`–`60`. `+yaml` is a BIND 9.18 and later feature. An older `dig` rejects the option and the result is `config_error`. The daemon does not fall back to text output.

When `dig` is absent, the loader records `exec.missing_dependency`. The check then produces `config_error` at run time.

## Expectation matching

`expect_answers` compares each entry with the record DATA field. For `MX` the DATA field is `10 mail.example.com.`. For `TXT` it is the quoted string. Extra answers do not fail the check. Comparison ignores case and one trailing dot.

## Classification

| Outcome | `result_class` |
|---|---|
| Rcode, answer count and `expect_answers` all pass | `ok` |
| Rcode, count or expected-answer mismatch | `assertion_failed` |
| No configured server accepts the query, `dig` reports `DIG_ERROR`, or a non-zero exit has no usable MESSAGE | `unreachable` |
| Deadline or killed process | `timeout` |
| Server cannot be resolved | `unreachable`, or `timeout` when the bound expired |
| Missing `dig`, unsupported `+yaml`, spawn failure, invalid configuration, or a source address that cannot be bound | `config_error` |
| Unparseable YAML or no YAML entries, when `dig` exited 0 | `internal_error` |
| A panic | `internal_error` |

A non-zero exit with output that cannot be parsed is `unreachable`. The exception is text that names an unusable option or a missing binary. That text makes the result `config_error`.

## Metadata

With `rich_metadata: dns`:

| Key | Type | Note |
|---|---|---|
| `dns_status` | string | Response code, for example `NOERROR`. |
| `dns_flags` | string | Response flags. |
| `dns_answer_count` | int | True answer count before the record caps. Always survives the size fit. |
| `dns_answers` | list<string> | First 32 records. Each record is at most 255 bytes. |
| `dns_server` | string | Answering server address. |
| `dns_protocol` | string | Transport, for example `UDP`. |
| `dns_query_ms` | int | Query to response time in milliseconds, when both timestamps exist. |

See [Metadata](metadata.md).

Related: [Common fields](common.md) · [HTTP](http.md) · [TLS](tls.md) · [TCP](tcp.md) · [ICMP](icmp.md) · [Script](script.md) · [Push](push.md) · [State](state.md) · [Metadata](metadata.md)
