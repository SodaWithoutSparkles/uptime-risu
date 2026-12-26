---
version: 0.4.0-alpha.2
---

# Errors and limits

[Docs map](../README.md) → [API](../api.md) → Errors and limits

## Status codes

| Status | Meaning |
|---|---|
| `200` | Success |
| `201` | Silence created |
| `204` | Silence deleted, or a CORS preflight |
| `400` | Malformed input: parameter, body, timestamp or id |
| `401` | Token absent, malformed or unknown |
| `403` | Token valid, route permission missing |
| `404` | Unknown route, invisible resource, unpublished resource, or disabled public status |
| `405` | Method not allowed for the path |
| `422` | History window too large to summarize, or bulk public history resource limit exceeded |
| `500` | Internal fault during acknowledge, silence create or delete, or stream setup |
| `503` | The dependency behind the route is absent, or a store read failed |

Error bodies are short and bounded. They contain fixed server text, never caller input and never internal detail.

## Bounds

| Item | Bound |
|---|---|
| Monitor `error` string | 200 bytes |
| History result metadata | 8 KiB, dropped when larger |
| History window | 90 days |
| History results page | 200 |
| History transitions per window | 20,000 |
| History observations per window | 300,000 |
| History rollup buckets per window | 2,000 |
| Bulk public history resources | 200 (`422 too_many_resources`) |
| Bulk public history windows | `1h`, `6h`, `24h`, `7d`, `30d` |
| Incident listing `limit` | Default 100, maximum 1,000 |
| Silence listing `limit` | Default 100, maximum 1,000 |
| Silence `reason` | 200 bytes |
| Silence duration | 90 days |
| Silence request body | 8 KiB |
| Push request body | 8 KiB |
| Push extras | 32 keys, 1 KiB per value |

A malformed incident or silence `limit` is `400`. A malformed history `limit` uses the default, because the bound is a property of the response.

## Related

- [history](history.md) — the `422` body and the window caps
- [push](push.md) — the push check order
- [auth](auth.md) — the `401`, `403` and `404` rules
