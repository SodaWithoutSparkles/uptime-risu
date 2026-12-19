---
version: 0.4.0-alpha.1
---

# Push

[Docs map](../README.md) → [API](../api.md) → Push

`GET|POST /api/v1/push/{id}` records one heartbeat for one push monitor. The credential is the monitor's push token. It is not a principal and never enters the permission checks.

## Token precedence

| Order | Source |
|---|---|
| 1 | `Authorization: Bearer <token>` |
| 2 | The POST JSON body field `auth` |
| 3 | The `auth` query parameter |

A source that is present decides the result, even when its value is malformed. A present but malformed header does not fall back to the body or the query. A wrong or missing token is `401`.

## State precedence

| Order | Source |
|---|---|
| 1 | The POST JSON body field `state` |
| 2 | The `X-Risu-State` header |
| 3 | The `state` query parameter |
| 4 | The default `up` |

Absent and present-but-empty are different. Only an absent source falls through. A present value other than `up` or `down` is `400`, including an empty value. JSON null for the body field counts as absent. The comparison is case-insensitive.

## Order of checks

| Step | Check | Failure |
|---|---|---|
| 1 | Method is GET or POST | `405` with `Allow: GET, POST` |
| 2 | A push recorder exists | `503` |
| 3 | The id is a live, enabled push monitor | `404` |
| 4 | The POST body is read and decoded | `400` |
| 5 | The token matches | `401` |
| 6 | The state value is valid | `400` |
| 7 | The heartbeat is recorded | `503` |
| 8 | Success | `200` with body `OK` |

An unknown, disabled and non-push monitor is one indistinguishable `404`. This lookup runs before any token work. A store fault or interrupted/cancelled recording at step 7 is `503`. A monitor removed, disabled or retyped between steps 3 and 7 is the same `404`.

## Limits

| Item | Bound |
|---|---|
| POST body | 8 KiB. A larger body is `400`. An empty body is a bare heartbeat. |
| Body shape | One JSON object. Invalid JSON, a non-object value or trailing data is `400`. A GET body is never read. |
| Extras keys | Only the keys named by `push.extract`. The key `*` records all keys. |
| Extras count | At most 32 keys, in sorted key order, so the lowest keys win. |
| Extras value | 1 KiB of JSON. An oversize value is dropped whole. |
| Caching | `Cache-Control: no-store` on every answer, including a refusal. |

The daemon does not log or return the push token. Send it in the `Authorization` header or the POST body. The `auth` query parameter remains available for older clients, but reverse proxies and access logs can record the full request URL.

## Responses

| Status | Meaning |
|---|---|
| `200` | Heartbeat recorded. Body `OK`. |
| `400` | Invalid body, state or method-level input |
| `401` | Wrong or missing token |
| `404` | Unknown, disabled or non-push monitor |
| `405` | Method other than GET or POST |
| `429` | Above the monitor's rate cap. Header `Retry-After: 1`. Body `rate limited`. |
| `503` | No push recorder, the store write failed, or recording was interrupted or cancelled |

## Examples

```console
$ export PUSH_TOKEN='...'
$ curl -fsS -X POST "$RISU_URL/api/v1/push/backup-heartbeat" \
    -H "Authorization: Bearer $PUSH_TOKEN" \
    -H "Content-Type: application/json" \
    -d '{"state": "up", "job": "nightly"}'
OK
```

A GET heartbeat needs no body. The default state is `up` and the header can override it.

```console
$ curl -fsS "$RISU_URL/api/v1/push/backup-heartbeat" \
    -H "Authorization: Bearer $PUSH_TOKEN" \
    -H 'X-Risu-State: down'
OK
```
