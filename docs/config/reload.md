---
version: 0.4.0-alpha.2
---

[Docs map](../README.md) → [Configuration](../config.md) → reload

# Reload

`SIGHUP` triggers a reload. Reload is debounced by 500 ms, so a burst of writes
yields one load.

A reload rejects the whole configuration when it contains a structural error, or
when it changes a restart-only value. On a rejection the last-known-good
configuration keeps running, and no part of the new configuration applies.

## Reloadable and restart-only

| Value | Reload | Effect |
|---|---|---|
| `risu.name` | Yes | Presentation only. No generation bump. |
| `risu.timezone` | Yes | Stored and rendered. This build does not reschedule checks. |
| `risu.cors_origins` | Yes | Applied on the next request. |
| `risu.public_url` | Yes | Presentation only. The next snapshot carries it. No generation bump. |
| `risu.overdue_grace` | Yes | Presentation only. The next snapshot carries it as `probe.overdue_grace_ms`. No generation bump. |
| `defaults.*` | Yes | Semantic. Monitors that inherit a changed value are rescheduled. |
| `warnings.suppressed` | Yes | Applies to the new load result. |
| `notifications.*` | Yes | Manager and dispatcher are rebuilt. |
| `access.*` | Yes | Authorization resolver is rebuilt and the bulk public history cache is cleared. |
| `retention.*` | Yes | Read at the next maintenance cycle. |
| `monitors[]` | Yes | Semantic, except `name` and `published`. |
| `groups[]` | Yes | Semantic, except `published`. |
| Add or remove a monitor or group | Yes | Semantic. |
| `risu.listen` | No | Bind address. A change is rejected. |
| `risu.data_dir` | No | Directory for `risu backup` and `risu db`; the daemon does not use it for its runtime directory. A change is rejected. |
| `risu.concurrency` | No | Check-pool size. A change is rejected. |
| `risu.script_concurrency` | No | Subprocess-pool size. A change is rejected. |
| `risu.networking.read_timeout` | No | Inbound request deadline. A change is rejected. |
| `risu.networking.idle_timeout` | No | Inbound keep-alive deadline. A change is rejected. |
| `risu.networking.outbound_source_address` | No | Default egress address for checks and webhooks. Running dialers cannot be rebound. A change is rejected. |

## Fingerprints

The semantic fingerprint is a SHA-256 digest of the resolved `defaults:`,
monitor and group fields that can alter evaluation or history.

The presentation fingerprint adds `risu.name`, every monitor `name` and
`published`, and every group `published`. `access:`, `notifications:`,
`retention:`, `warnings:` and the rest of `risu:` are in neither digest.
`risu.public_url` and `risu.overdue_grace` are two of those values: a change
applies without a generation bump.

## `config_generation`

A generation bump is one increment of the global `config_generation` counter. It
occurs when the semantic fingerprint changes. The new generation and fingerprint
are persisted together before the runtime swap.

New transitions and state intervals carry the new generation. Stored history is
never rewritten.

A presentation-only change applies without a bump. A change to access,
notifications, retention or warnings also applies without a bump.

## What a reload does

- Applies the new configuration after validation.
- Keeps runtime state for unchanged ids. Failure and recovery counters survive
  too, unless the change alters the check's semantics; see
  [Counters](#counters) below.
- Runs one group pass after a group policy, member, weight or threshold change.
- Schedules a new enabled active monitor immediately. A push monitor is never
  scheduled.
- Rebuilds the notification manager and dispatcher. Queued jobs stay durable.
- Rebuilds the authorization resolver. The next request and the next SSE
  heartbeat use it.
- Applies the new CORS list on the next request.
- Reads the new retention policy at the next maintenance cycle.

## What a reload does not do

- It does not restart the process.
- It does not change the listen socket, data directory, concurrency pools or
  inbound timeouts. A change to one of these values is rejected.
- It does not rewrite stored history.
- It does not bump `config_generation` for a presentation-only, access,
  notification, retention or warning change.

## Counters

Failure and recovery counters are the hysteresis state of one observation
stream. A reload preserves them across changes that do not alter what the check
observes: `interval`, `max_age`, `name`, `published`, `enabled`,
`rich_metadata`, notification routing, the failure and recovery thresholds, and
the metadata-only fields — the ICMP `icmp_dialect` and the push `extract`
selection. Both select what rich metadata is recorded; push health comes from
the state in the report, and the dialect only tells the metadata parser how to
read the ping output.

The counters are cleared when the check's own semantics change: the monitor
`type`, the `timeout`, `allow_private`, the effective `source_address`, any
target or request field, or any health assertion. Clearing is all the reload
does. The monitor's current state is not rewritten and no transition is written;
the next result is the first observation of the new check and steps the state
machine from the state the monitor holds.

## What changes when I change X

| Change | Effect | Reload | Generation |
|---|---|---|---|
| `risu.name` | New name in the state view and the next notification payload. | Yes | No bump |
| `risu.timezone` | Stored and rendered; checks are not rescheduled. | Yes | No bump |
| `risu.listen` | New bind address after a restart. | Rejected | No bump |
| `risu.data_dir` | New directory for `risu backup` and `risu db`. The daemon does not use it for its runtime directory; it uses `-data`, then `$RISU_DATA`, then `/var/lib/risu`. | Rejected | No bump |
| `risu.concurrency` or `risu.script_concurrency` | New pool sizes after a restart. | Rejected | No bump |
| `risu.networking.read_timeout` or `risu.networking.idle_timeout` | New inbound HTTP timeouts after a restart. | Rejected | No bump |
| `risu.networking.outbound_source_address` | New default egress address for checks and webhook deliveries after a restart. | Rejected | No bump |
| `risu.cors_origins` | The next request uses the new allowlist. | Yes | No bump |
| `risu.public_url` | The next snapshot carries the new `probe.public_url`, so the panel's push URL changes. No check changes. | Yes | No bump |
| `risu.overdue_grace` | The next snapshot carries the new `probe.overdue_grace_ms`. The panel changes when it flags a monitor overdue; no check or recorded state changes. | Yes | No bump |
| `defaults.interval` | Monitors that inherit the value are rescheduled from the last observation. Hysteresis counters survive. | Yes | Semantic bump |
| A monitor `interval` or `max_age` | The monitor is rescheduled to `max(now, last observation + new interval)`, or is due now when it was never observed. Hysteresis counters survive. | Yes | Semantic bump |
| A monitor `timeout` | The monitor is rescheduled. Hysteresis counters are cleared: a response that passes at 2 s and fails at 9 s is a different check. | Yes | Semantic bump |
| A monitor `type`, target or request field | The check observes something else, so the failure and recovery counters are cleared. The current state is not rewritten; the next result re-evaluates from the first observation. If the change makes the monitor schedulable (for example `push` to `http`), it is due immediately with no startup lag. Waiting for a superseded in-flight check to drain clears prior lag and suppresses lag when the monitor becomes newly schedulable or when the replacement slot is already due, whereas a future rescheduled slot that elapses during drain still reports lag. Request fields are HTTP `url`/`method`/`headers`/`body`/redirects, TCP `target`/`port`/`socket`, TLS `target`/`port`/`server_name`, DNS `target`/`record_type`/`server`, ICMP `target`/`count`, and script `command`/`args`. | Yes | Semantic bump |
| A monitor `allow_private` | The private-address policy decides whether the probe may reach the target at all, so the counters are cleared: the change can turn a `config_error` into a real observation. The current state is not rewritten. | Yes | Semantic bump |
| A monitor `source_address` (or the global default it inherits) | The egress address decides whether the bind succeeds and which target family is reachable, so the counters are cleared: the change can turn a `config_error` or an `unreachable` into a real observation, or the reverse. The current state is not rewritten. | Yes | Semantic bump |
| A monitor assertion (`expect_status`, `expect_body`, `expect_body_regex`, `min_days`, DNS assertions) | The health contract changed, so the counters are cleared. The current state is not rewritten. | Yes | Semantic bump |
| A monitor's ICMP `icmp_dialect` or push `extract` | Metadata selection only: it changes which values are recorded, not what the check observes, so the hysteresis counters survive. | Yes | Semantic bump |
| A monitor `failure_threshold` or `recovery_threshold` | The new thresholds apply from the next result. Runtime state and counters survive an unchanged id. | Yes | Semantic bump |
| A monitor `name` or `published` | A name change appears in the snapshot and the next notification payload. A `published` change alters eligibility for the public status view. No check changes. | Yes | No bump |
| A monitor `enabled: false` | The monitor leaves the schedule and contributes nothing to parents. History stays. | Yes | Semantic bump |
| A monitor `enabled: true` | An active monitor that becomes enabled (like any transition from non-schedulable to schedulable) is due immediately with no startup lag; waiting for a superseded in-flight check to drain is not reported as scheduler lag. | Yes | Semantic bump |
| Add a monitor | A new enabled active monitor is due immediately. A push monitor is never scheduled. | Yes | Semantic bump |
| Remove a monitor | It leaves the schedule. History stays under its id. | Yes | Semantic bump |
| Add or remove a group | The group graph changes, so the semantic fingerprint changes. | Yes | Semantic bump |
| A group policy, member, weight or threshold | One group pass runs after the reload. Observers see the new verdict. History is not rewritten. | Yes | Semantic bump |
| A group `published` | Eligibility for the public status view and `status-only` visibility change. | Yes | No bump |
| `access.*` | The resolver is rebuilt and the bulk public history cache is cleared. The next request and the next SSE heartbeat use the new settings. | Yes | No bump |
| `notifications.*` | The manager and dispatcher are rebuilt. Queued jobs stay durable. | Yes | No bump |
| `retention.*` except `rollup_bucket` | The next maintenance cycle prunes by the new period. | Yes | No bump |
| `rollup_bucket` | The next cycle clears the warm tier and rebuilds it at the new width. | Yes | No bump |
| `warnings.suppressed` | Matching warnings are flagged as suppressed in the new load result. | Yes | No bump |
