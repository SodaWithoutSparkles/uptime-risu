---
version: 0.4.0-alpha.1
---

# Authentication

[Docs map](../README.md) → [API](../api.md) → Authentication

Every protected route needs a bearer token. Credentials are declared under `access.tokens` in the node configuration. Each credential has one role. An `admin` credential must not declare grants, and every other role needs at least one. A role is a permission preset, and a grant limits the resources the credential can see.

## Token transport

| Route | Accepted credential |
|---|---|
| Every protected route | `Authorization: Bearer <token>` |
| `GET /api/v1/events` | The header, or `?access_token=<token>` |
| `GET\|POST /api/v1/push/{id}` | The monitor's push token, not a principal |
| `GET /api/v1/status` | None (anonymous) |

The browser `EventSource` API cannot set an `Authorization` header, so the event route also accepts the query parameter. A present `Authorization` header always wins. A malformed header does not fall back to the query parameter. No response returns a secret.

## Roles

| Role | Permissions | Resource visibility |
|---|---|---|
| `admin` | All seven permissions | Every resource. Grants are forbidden on an admin token. |
| `operator` | All seven permissions | Granted resources only. |
| `viewer` | `monitor.read`, `monitor.history.read`, `group.read`, `incident.read`, `warnings.read` | Granted resources only. |
| `status-only` | `monitor.read`, `group.read` | Granted resources that are also published. Reduced projection. |

The seven permissions are `monitor.read`, `monitor.history.read`, `group.read`, `incident.read`, `incident.acknowledge`, `alert.silence` and `warnings.read`.

`operator` holds all seven. `viewer` cannot acknowledge an incident or create a silence. This table is the preset table in the implementation. [spec §11.2](../development/spec.md#112-initial-roles) states the intent of each role.

## Grants

| Grant type | Covers | Descent |
|---|---|---|
| `type: group` | The named group and every descendant | Transitive |
| `type: resource` | Exactly one monitor or group | None |

Permissions inherit downward and never upward. Access to a child does not grant access to its parent. An `admin` token must not declare grants. Every other role must declare at least one grant. See [spec §11.4](../development/spec.md#114-resource-grants).

## Failure responses

| Condition | Response |
|---|---|
| Token absent, malformed or unknown | `401`, `WWW-Authenticate: Bearer realm="risu"`, body `unauthorized` |
| Token valid, route permission missing | `403`, body `forbidden` |
| Authenticated, resource outside the grant scope | `404`, body `unknown resource` or a route-specific equivalent |
| Resource unpublished and the caller is `status-only` | `404` |

A denial never confirms that a resource exists. Listings and event streams drop invisible resources without a placeholder.

## Public status

`GET /api/v1/status` is anonymous. It never enters the permission check and returns only resources with `published: true`. The document carries `probe`, `generated_at`, `monitors` and `groups`. A monitor row carries `id`, `name` and `state`. A group row adds `children` and `withheld_children`.

When `access.public_status` is false, the route answers `404`, the same answer as an undeclared route. See [spec §12](../development/spec.md#12-static-panel).

## Push capability tokens

`GET|POST /api/v1/push/{id}` uses the push token of one monitor. The token is a capability, not a principal. The route never enters the permission checks and never resolves a bearer credential. The token is never logged, echoed or returned. See [push](push.md).

## SSE revocation

`GET /api/v1/events` revalidates the credential and re-runs the route permissions on every heartbeat, every 15 seconds. A revoked credential closes the stream without a data frame. The next reconnect receives `401` or `403`. See [spec §11.6](../development/spec.md#116-authorization-enforcement).

## See also

- [spec §11](../development/spec.md#11-authentication-and-rbac) — normative authentication and RBAC text
- [configuration](../config.md) — `access.tokens`, `access.public_status`
- [routes](routes.md) — the permission that each route requires
