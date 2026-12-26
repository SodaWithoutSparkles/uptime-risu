---
version: 0.4.0-alpha.4
---

# API

[Docs map](README.md) → API

The API lives under `/api/v1`. Every protected route needs `Authorization: Bearer <token>` from `access.tokens`. The token's role sets the permissions. Its grants set the visible resources: they are forbidden on an `admin` token and required for every other role.

Timestamps are UTC, RFC 3339, with second precision. Responses are JSON unless a route states otherwise. Keys are snake_case. [spec.md](development/spec.md) §10 to §13 is normative.

## Topics

| Topic | Page |
|---|---|
| Authentication, roles, grants, revocation | [api/auth.md](api/auth.md) |
| All 21 routes and their permissions | [api/routes.md](api/routes.md) |
| Availability history | [api/history.md](api/history.md) |
| Event stream (SSE) | [api/sse.md](api/sse.md) |
| Push heartbeats | [api/push.md](api/push.md) |
| Browser origins (CORS) | [api/cors.md](api/cors.md) |
| Status codes and bounds | [api/errors.md](api/errors.md) |

## One call

```console
$ export RISU_URL=http://127.0.0.1:8080
$ export RISU_TOKEN='...'
$ curl -sS "$RISU_URL/api/v1/state" \
    -H "Authorization: Bearer $RISU_TOKEN"
```

Related: [configuration](config.md), [monitors](monitor.md).
