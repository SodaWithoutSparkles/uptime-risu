---
version: 0.4.0-alpha.2
---

# Push monitors

[Docs map](../README.md) → [Monitors](../monitor.md) → Push

A push monitor has no active probe. An external system reports its own state to `GET` or `POST /api/v1/push/{id}`. See [spec.md §5](../development/spec.md#5-monitoring-engine).

`interval` is the expected heartbeat cadence, and `max_age` is the deadline. When neither the monitor nor `defaults.interval` sets an interval, the loader records `push.interval_not_set`. If no `max_age` is set, the deadline is `interval + 1h`.

`max_age` must be at least `interval`. A smaller value is an error. `max_age: 0` is also an error. When `defaults.max_age` is set, it applies to a push monitor like any other monitor.

The id must match `^[A-Za-z0-9._~-]+$` and must not be `.` or `..`. The id is the route segment in `/api/v1/push/{id}`. A bad id is `monitor.push_bad_id`.

## Keys

| Key | Type | Default | Required | Impact |
|---|---|---|---|---|
| `push.token` | string | none | one token source | Literal ingest token. |
| `push.token_file` | string | none | one token source | File that holds the token. One trailing newline is removed. |
| `push.token_env` | string | none | one token source | Environment variable that holds the token. |
| `push.extract` | list<string> | empty | no | Report keys recorded as metadata. `*` alone records all extras. |

The monitor requires exactly one of `push.token`, `push.token_file` and `push.token_env`. The resolved token must be at least 32 characters, counted as Unicode code points. A shorter token is `monitor.push_short_token`.

`allow_private` is not supported on a push monitor. Setting it to `true` is a configuration error.

The token is the only credential, and the ingest endpoint is public. A short token can be brute-forced.

A push monitor cannot use `rich_metadata`. `push.extract` is the push equivalent.

## Example

```yaml
- id: batch
  type: push
  interval: 6h
  max_age: 7h
  push:
    token_env: BATCH_TOKEN
    extract: [job, duration_s]
```

## Ingest URL

The ingest route is `/api/v1/push/{id}`. When `risu.public_url` is set, the panel shows the endpoint on that origin. Set it when a reverse proxy publishes the probe at a different origin.

```yaml
risu:
  public_url: https://status.example.com
```

For the example above, the panel shows `https://status.example.com/api/v1/push/batch`. Without `public_url`, it uses the API origin that the panel is connected to. The key changes the displayed URL only. It does not change the route or the token check.

## Ingest

| Item | Rule |
|---|---|
| Route | `GET` or `POST /api/v1/push/{id}` |
| POST body | JSON object, at most 8 KiB. A GET body is never read. |
| Token precedence | `Authorization: Bearer`, then body `auth`, then query `auth` |
| State precedence | body `state`, then `X-Risu-State`, then query `state`, then `up` |
| State values | `up` or `down`, case-insensitive. A present other value is `400`. |
| Extras source | Query parameters plus body fields, minus `auth` and `state`. The body value wins on a conflict. |
| Extract filter | Only keys named by `push.extract`, or all keys with `*` |
| Key cap | 32 keys, lowest names first |
| Value cap | 1 KiB of JSON encoding per value. An oversize value is dropped whole. |
| Success | `200` with body `OK` |
| Unknown, disabled or non-push id | `404` |
| Wrong or missing token | `401` |
| Invalid body or state | `400` |
| Above the rate cap | `429` with `Retry-After: 1`. The report is not recorded. |
| Storage fault | `503` |

A monitor accepts up to 10 reports in a burst and then 2 more per `interval`. A sender that receives `429` must wait before it retries, following `Retry-After`. A refused report consumes no token, so an immediate retry stays rate-limited until one refills. The report in the refused request is not an observation, so it changes no state and writes no history.

## Deadline and state

A heartbeat records no latency. It is stored as an ordinary observation, so thresholds and transitions work as they do for a check. An `up` report is `result_class` `ok`. A `down` report is `assertion_failed`.

The first report moves the monitor from `UNKNOWN` to `UP` or `DOWN`, with no threshold. A missing report past `max_age` writes `DOWN` with cause `deadline`. A monitor that is already `DOWN` at expiry writes no second transition. Its observation is dropped, so the sweep does not fire each second.

| Report or condition | State | Cause |
|---|---|---|
| `up` | `UP` | `check` |
| `down` | `DOWN` | `check` |
| No report past `max_age` | `DOWN` | `deadline` |
| No report yet | `UNKNOWN` | none |

Related: [Common fields](common.md) · [HTTP](http.md) · [TLS](tls.md) · [TCP](tcp.md) · [ICMP](icmp.md) · [DNS](dns.md) · [Script](script.md) · [State](state.md) · [Metadata](metadata.md)
