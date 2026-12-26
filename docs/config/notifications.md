---
version: 0.4.0-alpha.3
---

[Docs map](../README.md) → [Configuration](../config.md) → notifications

# Notifications

`notifications:` is optional. An absent section still resolves to the documented
defaults and incident rules.

## Block keys

| Key | Type | Default | Required | Reload | Impact |
|---|---|---|---|---|---|
| `coalesce_window` | duration | `10s` | Optional | Yes | Delay before the first delivery. One delivery per destination, incident and event type per window. Later jobs for the same tuple are not delivered; another incident, or the other event of the same incident, still is. Must be greater than `0`. |
| `rate_limit` | integer | `10` | Optional | Yes | Maximum delivery attempts per destination per `result_class` per window; a failed attempt counts. Must be at least `1`. |
| `rate_limit_window` | duration | `60s` | Optional | Yes | Window for `rate_limit`. Must be greater than `0`. |
| `max_attempts` | integer | `3` | Optional | Yes | Default total delivery attempts, including the first. Must be between `1` and `10`; outside that range is `notification.max_attempts_out_of_range`. |
| `retry_delay` | duration | `10s` | Optional | Yes | Default minimum delay between attempts. It is a lower bound, not a schedule: a tick must wait for a destination worker, so the next attempt can start later. Must not be negative. |
| `incidents.monitors` | boolean | `true` | Optional | Yes | A monitor `DOWN` transition opens an incident. |
| `incidents.groups` | boolean | `true` | Optional | Yes | A group `DOWN` transition opens an incident. |
| `incidents.degraded` | boolean | `false` | Optional | Yes | A group `DEGRADED` transition opens an incident. |
| `incidents.unknown` | boolean | `true` | Optional | Yes | A monitor or group `UNKNOWN` transition, including staleness, opens an incident. |
| `destinations` | list of mappings | `[]` | Optional | Yes | Delivery targets. Entries append across files. |

## Destination fields

| Key | Type | Default | Required | Reload | Impact |
|---|---|---|---|---|---|
| `destinations[].id` | string | none | Required | Yes | Stable identity for jobs and delivery outcomes. Must be unique. |
| `destinations[].type` | string | none | Required | Yes | `webhook` or `script`. |
| `destinations[].url` | string | `""` | Required for `webhook` | Yes | `http://` or `https://` URL. A Go `text/template`. |
| `destinations[].token` | string | `""` | Optional for `webhook` | Yes | Literal bearer token. Sent as `Authorization: Bearer <token>`. It has no file or environment source. |
| `destinations[].headers` | map | `{}` | Optional for `webhook` | Yes | Header values are Go `text/template` strings. Credential-named headers are redacted by `risu config show`. |
| `destinations[].body` | string | `""` | Optional for `webhook` | Yes | Go `text/template` body. Empty means the canonical JSON payload. |
| `destinations[].command` | string | `""` | Required for `script` | Yes | Executable path or `PATH` name. Never a shell line. |
| `destinations[].args` | list of strings | `[]` | Optional for `script` | Yes | Argument array. Each argument is a Go `text/template`. |
| `destinations[].timeout` | duration | `10s` | Optional | Yes | One delivery attempt. Must be greater than `0`. |
| `destinations[].max_attempts` | integer | `notifications.max_attempts` (`3`) | Optional | Yes | Total attempts for this destination. Must be between `1` and `10`; outside that range is `notification.max_attempts_out_of_range`. |
| `destinations[].retry_delay` | duration | `notifications.retry_delay` (`10s`) | Optional | Yes | Minimum delay between attempts for this destination. It is a lower bound, not a schedule: a tick must wait for a destination worker, so the next attempt can start later. Must not be negative. |
| `destinations[].resources` | list of strings | `[]` | Optional | Yes | Monitor or group ids. Empty means every resource. An unknown id is an error. |
| `destinations[].events` | list of strings | `[]` | Optional | Yes | `opened` or `resolved`. Empty means both. Any other value is an error. |
| `destinations[].allow_private` | bool | `false` | Optional for `webhook` | Yes | Permits the destination to be a private address: loopback, RFC1918, CGNAT `100.64.0.0/10`, link-local (`169.254.0.0/16`, `fe80::/10`), ULA `fc00::/7`, unspecified (`0.0.0.0`, `::`), IPv4-mapped forms of those, and other IANA special-purpose ranges that are not globally reachable. A blocked target is a failed delivery. It is a configuration error on a `script` destination. |

## Outbound source address

A webhook delivery binds the global `risu.networking.outbound_source_address`.
There is no per-destination source key: a destination inherits the global value,
and an unset global uses the route default. A destination hostname is resolved
through the bound source, so the lookup leaves from it too, and the selected
answer shares the source's family; no answer in that family fails the attempt.
The address must exist on the host at delivery time. If it does not, the attempt
fails like any other transport failure: it is retried and eventually
dead-lettered, not classified as a monitor `config_error`. See
[risu.md](risu.md) for the address syntax, the zone rules and its restart-only
status.

Script destinations run a child process and cannot bind a source address.

## Validation

A duplicate destination `id` is an error with identifier
`notification.duplicate_id`.

A malformed body or header template is a structural error. A URL without
`http://` or `https://` is a structural error.

A malformed URL template is a delivery failure, because the URL is rendered at
delivery. A missing script executable is the `exec.missing_dependency` warning,
not an error.

## Templates

`url`, each header value, `body` and each script argument are Go `text/template`
strings. The loader parses `body` and header values at load, so a syntax error
is a structural error. It renders `url`, the header values, `body` and the
arguments at delivery.

Exactly these variables are exposed. An unknown field is a rendering error, and
a rendering error is a delivery failure. The normative text is
[spec §9.2](../development/spec.md#92-notification-providers).

| Variable | Value |
|---|---|
| `.Event` | `opened` or `resolved`. |
| `.ResourceID` | Monitor or group id. |
| `.ResourceKind` | `monitor` or `group`. |
| `.ResourceName` | Display name. The id for a group. |
| `.PreviousState` | State before the transition. Empty when there is none. |
| `.NewState` | State after the transition. |
| `.At` | Transition time as a `time.Time` in UTC. |
| `.IncidentID` | Incident id as an integer. |
| `.ResultClass` | Result class of the observation. |
| `.Class` | Derived incident class: `config_error` or `target_unreachable`. |
| `.Diagnostic` | Bounded diagnostic. The checker already redacted it. |
| `.Cause` | What produced the transition: `check`, `staleness`, `deadline` or `reload`. |
| `.Probe` | Probe name, or `local` when `risu.name` is empty. |

## Canonical payload

The default webhook body, the script stdin and `RISU_EVENT_JSON` are the
canonical JSON event. It has these keys.

| Key | Value |
|---|---|
| `event` | `opened` or `resolved`. |
| `incident_id` | Integer incident id. |
| `resource.id` | Monitor or group id. |
| `resource.kind` | `monitor` or `group`. |
| `resource.name` | Display name. The id for a group. |
| `previous_state` | State before the transition. Empty when there is none. |
| `new_state` | State after the transition. |
| `at` | RFC 3339 timestamp in UTC. |
| `result_class` | Result class of the observation. |
| `class` | `config_error` or `target_unreachable`. |
| `diagnostic` | Bounded diagnostic, at most 500 bytes. |
| `cause` | `check`, `staleness`, `deadline` or `reload`. |
| `probe.id` | Probe name. |
| `probe.name` | Probe name. |

## Script delivery

- The canonical JSON event is written to stdin.
- The environment adds `RISU_EVENT_JSON` (the canonical JSON), `RISU_EVENT`,
  `RISU_RESOURCE_ID` and `RISU_INCIDENT_ID`. Only these variables are added.
  The rest of the child environment is the monitor-script allowlist: `PATH`,
  `HOME`, `TMPDIR`, `LANG` and `LC_ALL`, each inherited only when the daemon
  sets it. Nothing else from the daemon environment is passed, so an exported
  credential does not reach the script.
- Exit `0` is a successful delivery. Any other exit, a signal or a timeout is a
  failed attempt.
- Standard output and standard error are combined and bounded to 4 KiB. A
  failed attempt carries the bounded output in its error.

## Delivery rules

`coalesce_window` delays the first delivery and keeps one delivery per
destination, incident and event type per window. Within a window the first job
for a tuple is dispatched after the delay and later jobs for that tuple are
absorbed. A different incident, or the same incident's other event type, is a
different key: a `resolved` notification is therefore delivered even when the
`opened` one was coalesced in the same window. `rate_limit` counts delivery
attempts per destination per `result_class` per `rate_limit_window`: a failed
attempt consumes the budget too, so a failing destination cannot retry without
bound.

Dispatch is bounded. Each tick delivers to at most four destinations
concurrently (`dispatcherWorkers = 4`, a constant, not a configuration key);
one destination's jobs stay serialized in a single worker, so their order is
preserved. A tick waits for its dispatch to finish before the next tick
starts.

Webhook deliveries connect directly. The daemon ignores `HTTP_PROXY`,
`HTTPS_PROXY` and `NO_PROXY`, so the configured URL is the destination that is
validated and dialled.

`max_attempts` includes the first attempt. `retry_delay` is the minimum delay
between attempts, not a schedule: the next attempt cannot start before it, and
it can start later because the tick waits for a destination worker.

A delayed job is discarded as obsolete when the transition it reports is no
longer the current one: an `opened` job for an incident that has since resolved,
or a `resolved` job for a resource that has an open incident again. Either way a
retry never reports an outage that is already over, nor a recovery that a newer
outage has superseded.

Once the coalescing delay has elapsed, the dispatcher checks whether a silence
or parent incident still covers the delivery. A silence that ends during the
delay leaves the notification eligible for delivery.

While an enabled parent group has an open incident and `roll_up: true`, it
suppresses delivery for its enabled members, including descendants reached
through enabled groups.

```yaml
notifications:
  incidents:
    degraded: true
  destinations:
    - id: ops
      type: webhook
      url: https://hooks.example.com/risu
      token: change-me
      events: [opened, resolved]
      resources: [web]
```
