---
version: 0.4.0-alpha.4
---

# CORS

[Docs map](../README.md) → [API](../api.md) → CORS

CORS is a transport permission, not authorization. It states which origins a browser can read. It grants no access and relaxes no check.

## Configuration

| Key | Value |
|---|---|
| `risu.cors_origins` | An optional list of exact origins: `scheme://host[:port]`, with no wildcard and no path |
| Default | Empty, which allows no cross-origin reader |
| Maximum entries | 32 |
| Maximum entry length | 512 characters after normalization |
| Rejected input | Duplicates, wildcards, paths, more than 32 entries, oversize entries |
| Reload | The list reloads on SIGHUP |

## Behavior

| Condition | Response |
|---|---|
| Request `Origin` is allowlisted | The exact origin is echoed in `Access-Control-Allow-Origin` |
| Request `Origin` is not allowlisted | No `Access-Control-Allow-Origin` |
| Every API response | `Vary: Origin` is set |
| Any origin | The server never sends `*` and never sends `Access-Control-Allow-Credentials` |
| `OPTIONS` under `/api/` | `204`, answered before authentication |
| Preflight from an allowlisted origin | Advertises the methods and headers below |
| Preflight from another origin | The same bare `204` with no CORS headers |

## Preflight

| Header | Value |
|---|---|
| `Access-Control-Allow-Methods` | `GET, POST, DELETE, OPTIONS` |
| `Access-Control-Allow-Headers` | `Authorization, Content-Type` |
| `Access-Control-Max-Age` | `600` |

A preflight carries no credentials and no application data. The middleware answers it without authentication and without routing to a handler, so no route's existence is revealed. A listed and an unlisted path receive the same status.

The real request still passes authentication and the route permission checks. Matching is exact string equality. The server never reflects an unvalidated header. See [spec §10.4](../development/spec.md#cors) and [spec §13](../development/spec.md#13-security-requirements).

## Example

```console
$ curl -i -X OPTIONS "$RISU_URL/api/v1/state" \
    -H "Origin: https://panel.example.com" \
    -H "Access-Control-Request-Method: GET"
```
