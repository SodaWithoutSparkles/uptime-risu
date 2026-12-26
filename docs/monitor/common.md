---
version: 0.4.0-alpha.3
---

# Common monitor fields

[Docs map](../README.md) → [Monitors](../monitor.md) → Common fields

These keys apply to every monitor. The `http`, `tls`, `tcp`, `icmp`, `dns` and `script` keys are siblings of `type`. Only `push` has a nested `push:` block. See [spec.md §5](../development/spec.md#5-monitoring-engine).

| Key | Type | Default | Required | Impact |
|---|---|---|---|---|
| `id` | string | none | yes | Stable identity for history, membership, API paths and incidents. Must be unique among monitors. `history` is reserved (`config.invalid_value`). |
| `name` | string | the `id` | no | Display only. A change applies without a new config generation. |
| `type` | enum | none | yes | Selects the check block. One of `http`, `tls`, `tcp`, `icmp`, `dns`, `script`, `push`. |
| `enabled` | bool | `true` | no | A disabled monitor is not scheduled, is never aged, and reports `EXCLUDED`. It adds nothing to a group. |
| `published` | bool | `false` | no | Display only. Includes the monitor in the anonymous public status view. A change applies without a new config generation. |
| `interval` | duration | `defaults.interval`, else `30s` | no | Check cadence. For a push monitor, the expected heartbeat cadence. Must be between `1s` and `24h`; outside that range is `monitor.interval_out_of_range`. |
| `timeout` | duration | `defaults.timeout`, else `10s` | no | Bound for one execution. A check that exceeds it is `timeout`. Must be between `1ms` and `1h`; outside that range is `monitor.timeout_out_of_range`. For an active check it must not exceed `interval` (`monitor.timeout_exceeds_interval`). |
| `max_age` | duration | `defaults.max_age`, else `max(3 × interval, 60s)`. Push: `interval + 1h` | no | Staleness window. For a push monitor, the heartbeat deadline. `0` disables staleness on an active probe. |
| `failure_threshold` | int, `1`–`10` | `1` | no | Consecutive failed checks before `UP` becomes `DOWN`. |
| `recovery_threshold` | int, `1`–`10` | `1` | no | Consecutive successful checks before `DOWN` becomes `UP`. |
| `rich_metadata` | enum | `false` | no | Records extra result metadata. `false`, `off`, `none` and empty mean off. Matching ignores case and surrounding space. `json` is accepted only on `http` and `script` monitors and records the top-level scalar keys of the body or stdout; `icmp`, `dns` and `tls` are accepted only on their matching type. `csv` is rejected on every type with `monitor.rich_metadata_csv_unsupported`. A push monitor requires an off value. |
| `source_address` | string | `risu.networking.outbound_source_address`, else route default | no | Outbound source address to bind for this monitor. An IP literal: IPv4, or IPv6 with an optional non-empty `%zone` such as `fe80::1%eth0`. It overrides the global default. A hostname or malformed literal is `monitor.source_address_invalid`. Accepted on `http`, `tcp`, `tls`, `icmp` and `dns`; on `script` and `push` it is `monitor.source_address_unsupported`. Changing it resets the failure and recovery counters. |

## Duration syntax

A duration is a bare integer in seconds, or a Go duration string such as `30s`, `5m` or `48h`. A negative duration is an error. An interval or timeout of zero is an error.

An active check must fit inside its own schedule: `timeout` greater than
`interval` is a structural error, `monitor.timeout_exceeds_interval`. A push
monitor has no check, so the ordering rule does not apply to it.

## Default resolution

The order for `interval`, `timeout` and `max_age` is:

1. the key on the monitor,
2. the matching key under `defaults:`,
3. the built-in fallback.

An omitted `max_age` has one extra rule. When `defaults.max_age` is configured, every monitor without its own `max_age` uses it, even when the monitor overrides `interval`. When `defaults.max_age` is absent, the monitor derives `max_age` from its own effective interval. A push monitor derives `interval + 1h`.

## Staleness

| Item | Rule |
|---|---|
| Stale condition | elapsed time > `max_age` |
| Equality | `elapsed == max_age` is not stale |
| Runtime age source | monotonic clock, with a 1 second sweep |
| `max_age: 0`, active probe | staleness disabled |
| `max_age: 0`, push | configuration error |

At boot the daemon compares the stored wall time once, because a persisted observation has no monotonic reading. See [State](state.md) and [architecture.md §4](../development/architecture.md#4-state-transitions-and-time).

## Outbound connections

The `http`, `tls`, `tcp`, `dns` and `icmp` checks and every webhook destination connect directly. The daemon ignores `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`: the address in the configuration is the destination that is validated and dialled. TCP, TLS and HTTP are checked at dial time, after name resolution; DNS and ICMP resolve the configured server or target once, validate every answer, and pass the pinned numeric address to `dig` or `ping`. The external tool never receives a name. If resolution fails, the external tool is not run and the check is `unreachable`, or `timeout` when the bound expired; a resolution failure is never `config_error`. A private address is denied unless the monitor or destination sets `allow_private: true`. `script` and `push` monitors do not support `allow_private`; setting it is a configuration error.

### Source address

`source_address` binds the socket the check dials from. It is an IP literal:
IPv4, or IPv6 with an optional non-empty `%zone`. A hostname is rejected. An
unspecified address (`0.0.0.0`, `::`, or an IPv4-mapped form) is rejected too:
it is a wildcard bind, so the route would choose the source. The monitor's value
overrides `risu.networking.outbound_source_address`; an omitted or empty value
inherits the global default, and an unset global uses the route default.

The source fixes the target's address family. A hostname the check must resolve
— the target, or a DNS monitor's `server` — is looked up through the bound
source, and the check uses an answer of the source's family. When no answer has
that family the check is `unreachable`, before a socket, `ping` or `dig` runs.
An IPv6 `%zone` must name an existing interface at check time; an unknown zone
is `config_error`. A `dns` monitor rejects a zoned source at load, because
`dig -b` cannot bind a scope.

The address must exist on the host at check time. If it does not, binding fails
and the check is `config_error` for `http`, `tcp`, `tls`, `icmp` and `dns` — the
fault is the configuration, not an unreachable target. Binding forces egress but
does not create a route or add the address to an interface. `script` and `push`
monitors cannot bind, and declaring the key on one is
`monitor.source_address_unsupported`. Device/interface binding is future work.

`http`, `tcp` and `tls` set the dialer's local address; `icmp` passes
`-I <address>` to `ping`; `dns` passes `-b <address>` to `dig`. Webhook
deliveries inherit the global default; there is no per-destination key.

## Multiple files

| Item | Rule |
|---|---|
| `monitors:` entries | Append in load order across files. |
| One monitor across two files | Not merged. Each entry is one monitor. |
| Duplicate monitor id | Error `monitor.duplicate_id`. |
| `defaults:` keys | A later file overrides a key that it declares. An omitted key keeps the earlier value. |
| Grants | Resolve against the merged configuration, so a grant can name an id from any file. |
| Diagnostic path | `monitors[i]` uses the merged order. |

Related: [HTTP](http.md) · [TLS](tls.md) · [TCP](tcp.md) · [ICMP](icmp.md) · [DNS](dns.md) · [Script](script.md) · [Push](push.md) · [State](state.md) · [Metadata](metadata.md)
