---
version: 0.4.0-alpha.4
---

[Docs map](../README.md) → [Configuration](../config.md) → access

# Access

`access:` is optional. An absent section is fail-closed: no token authenticates
and the anonymous status route returns `404`.

Access is resolved after monitors and groups, so a grant can name a resource
declared in a later file. The normative model is
[spec §11](../development/spec.md#11-authentication-and-rbac).

## Keys

| Key | Type | Default | Required | Reload | Impact |
|---|---|---|---|---|---|
| `public_status` | boolean | `false` | Optional | Yes | Exposes the anonymous status document for published resources. |
| `public_status_cache_ttl` | duration | `30s` | Optional | Yes | In-memory cache TTL for `GET /api/v1/status/history`. Must be between `0` and `1h`; `0` disables caching. |
| `tokens` | list of mappings | `[]` | Optional | Yes | Bearer credentials. Entries append across files. |
| `tokens[].name` | string | none | Required | Yes | Stable credential identity. Must be unique. |
| `tokens[].role` | string | none | Required | Yes | `admin`, `operator`, `viewer` or `status-only`. |
| `tokens[].token` | string | none | One source | Yes | Literal secret, at least 32 characters. No leading or trailing whitespace. |
| `tokens[].token_file` | path | none | One source | Yes | File read once at load. One trailing newline is removed. Its contents must be at least 32 characters. |
| `tokens[].token_env` | string | none | One source | Yes | Environment variable read at load and trimmed. Its value must be at least 32 characters. |
| `tokens[].grants` | list of mappings | `[]` | Required for non-admin | Yes | Resource scopes. Forbidden on an `admin` token. |
| `tokens[].grants[].type` | string | none | Required | Yes | `group` or `resource`. |
| `tokens[].grants[].id` | string | none | Required | Yes | Id of a declared monitor or group. |
| `tokens[].grants[].kind` | string | none | Required for `resource` | Yes | `monitor` or `group`. Must be absent for a `group` grant. |

## Secret sources

Exactly one of `token`, `token_file` and `token_env` is required. Zero or
several sources is a structural error.

A literal `token` must not have leading or trailing whitespace. `token_file` is
read once at load and loses one trailing newline. `token_env` is read at load
and trimmed.

A missing, empty or unreadable source is a structural error. Resolved secrets
stay in memory. `risu config show` and every API response redact them. Pass
`--reveal` to `risu config show` only when the output must be captured verbatim.

A principal secret (`token`, `token_file` contents or a `token_env` value)
shorter than 32 characters is a structural error with identifier
`access.token_short`. The API is reachable from the network, so a short bearer
token is brute-forceable. The diagnostic names the principal and, for a file or
environment source, the path that was read or the variable that was consulted;
it never quotes the secret. Push tokens have the same 32-character floor
(`monitor.push_short_token`).

Access tokens and push tokens use the same three sources.

## Roles

| Role | Permissions | Resource scope |
|---|---|---|
| `admin` | `monitor.read`, `monitor.history.read`, `group.read`, `incident.read`, `incident.acknowledge`, `alert.silence`, `warnings.read` | Every monitor and group. Grants are forbidden. |
| `operator` | `monitor.read`, `monitor.history.read`, `group.read`, `incident.read`, `incident.acknowledge`, `alert.silence`, `warnings.read` | Granted resources only. |
| `viewer` | `monitor.read`, `monitor.history.read`, `group.read`, `incident.read`, `warnings.read` | Granted resources only. |
| `status-only` | `monitor.read`, `group.read` | Granted and published resources only. |

The four reserved permissions are `monitor.manage`, `group.manage`,
`access.manage` and `probe.configure`. No built-in role holds one.

## Grants

- A `group` grant covers the group and every descendant, including disabled
  members.
- A `resource` grant covers exactly one monitor or one group.
- Permissions inherit downward and never upward.
- A grant must name a declared resource of the matching kind. A monitor id in a
  `group` grant is an error.
- A non-admin token needs at least one grant. An `admin` token must have none.
- `public_status: true` exposes only resources with `published: true`.
- A duplicate token name is an error with identifier `access.duplicate_token`.
- A duplicate grant is an error with identifier `access.duplicate_grant`.

```yaml
access:
  public_status: true
  tokens:
    - name: admin
      role: admin
      token: change-me-admin-0000000000000000
    - name: status-page
      role: status-only
      token_env: RISU_STATUS_TOKEN
      grants:
        - type: group
          id: web
```
