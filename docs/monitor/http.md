---
version: 0.4.0-alpha.4
---

# HTTP monitors

[Docs map](../README.md) → [Monitors](../monitor.md) → HTTP

An `http` monitor sends one request and asserts the response. See [spec.md §5](../development/spec.md#5-monitoring-engine).

| Key | Type | Default | Required | Impact |
|---|---|---|---|---|
| `method` | string | `GET` | no | Request method. Must be a non-empty RFC 7230 token (``^[A-Za-z!#$%&'*+.^_`|~-]+$``); lowercase is valid. Anything else is `monitor.http_method_invalid` at load. |
| `url` | string | none | yes | Absolute URL with an `http` or `https` scheme and a host. At load the scheme and host are checked: `ftp://…`, `https://` and other malformed URLs are `monitor.http_url_invalid`. |
| `headers` | map<string,string> | empty | no | Request headers. `Host` overrides the virtual host (`Request.Host`) while the URL selects the connection target and TLS SNI; an empty `Host: ""` is ignored and falls back to the URL host. Same-origin redirects preserve the `Host` override. Redirects always strip `Referer`, and 301, 302 and 303 redirects also drop `Content-Type`, `Content-Encoding`, `Content-Language` and `Content-Location`. Configuring any headers blocks cross-origin redirects. Configuration rejects invalid non-empty `Host` values and duplicate header names regardless of case. |
| `body` | string | empty | no | Request body. Empty sends no body. |
| `expect_status` | list<int \| string> | empty | no | Accepted status codes. Each entry is an integer (`200`) or an inclusive `"lo-hi"` range (`"200-299"`); endpoints must be 100–599 and `lo <= hi`. Empty accepts any 2xx. A malformed entry is `monitor.http_expect_status_invalid` at load. |
| `expect_body` | string | empty | no | Case-sensitive substring for the response body. Empty disables the assertion. |
| `expect_body_regex` | string | empty | no | RE2 regular expression the response body must match. Compiled at load; a malformed pattern is `monitor.http_body_regex_invalid`. When `expect_body` is also set, both assertions must pass. |
| `follow_redirects` | bool | `true` | no | Follow 3xx responses. When `false`, the 3xx is the final response and `expect_status` decides. Each hop is subject to the same `allow_private` policy as the first request. |
| `max_redirects` | int | `10` | no | Redirect hop budget, 0–20. Exceeding it is `assertion_failed` with a `redirect limit` diagnostic. `0` refuses the first redirect. Values outside 0–20 are `monitor.http_max_redirects_out_of_range` at load. |
| `allow_private` | bool | `false` | no | Permits the target to be a private address: loopback, RFC1918, CGNAT `100.64.0.0/10`, link-local (`169.254.0.0/16`, `fe80::/10`), ULA `fc00::/7`, unspecified (`0.0.0.0`, `::`), IPv4-mapped forms of those, and other IANA special-purpose ranges that are not globally reachable. A blocked target is `config_error`. |
| `source_address` | string | global default, else route default | no | Outbound source address to bind. An IP literal, or IPv6 with an optional `%zone`. Overrides `risu.networking.outbound_source_address`. A hostname is `monitor.source_address_invalid`. A source that does not exist on the host is `config_error`. The source also fixes the target's family: an answer of the other family is `unreachable`. |

## Example

```yaml
- id: api
  type: http
  url: https://api.example.com/health
  expect_status: [200, "204-299"]
  expect_body: '"status":"ok"'
  expect_body_regex: '"status"\s*:\s*"ok"'
  follow_redirects: true
  max_redirects: 5
```

## Classification

| Outcome | `result_class` |
|---|---|
| Every assertion passed | `ok` |
| Status not accepted, body lacks the substring, body does not match the regular expression, or the redirect limit was exceeded | `assertion_failed` |
| DNS failure, refused connection, no route, TLS handshake or certificate failure | `unreachable` |
| Deadline or client timeout | `timeout` |
| Empty or invalid URL, unsupported scheme, missing host, invalid method, negative timeout, or a source address that cannot be bound | `config_error` |
| Any other fault, or a panic | `internal_error` |

## Notes

- The response body is read only when `expect_body`, `expect_body_regex` or `rich_metadata: json` is set. The read stops at 64 KiB. An assertion that the bounded prefix does not satisfy is `assertion_failed`. When both assertions are set, both must pass. Whenever `rich_metadata: json` is set — even when body assertions are also configured — a failing status keeps its status verdict on a body-read error: a timeout or context cancellation records no `metadata.json_invalid` warning, while a non-timeout, non-cancellation body-read error sets `metadata.json_invalid` without altering the verdict. For an accepted status with no body assertion (a metadata-only body read), a non-timeout, non-cancellation body-read error sets `metadata.json_invalid` without altering the verdict, whereas a timeout or context cancellation fails the check.
- Redirects are governed by `follow_redirects` and `max_redirects`. With `follow_redirects: false` the first 3xx response is final and its status is what `expect_status` sees. With following enabled, a chain longer than `max_redirects` is `assertion_failed` with a diagnostic containing `redirect limit`; the diagnostic never echoes a body assertion's pattern. Each redirect hop is subject to the same `allow_private` policy as the first request.
- Connections are direct: the daemon ignores `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`, so the configured URL is the destination that is validated and dialled.
- There are no TLS configuration keys. A TLS handshake or certificate failure is `unreachable`. To assert certificate validity and expiry, use a [`tls`](tls.md) monitor.
- Metadata: `rich_metadata: json` records the top-level string, number and boolean keys of the response body. See [Metadata](metadata.md).

Related: [Common fields](common.md) · [TLS](tls.md) · [TCP](tcp.md) · [ICMP](icmp.md) · [DNS](dns.md) · [Script](script.md) · [Push](push.md) · [State](state.md) · [Metadata](metadata.md)
