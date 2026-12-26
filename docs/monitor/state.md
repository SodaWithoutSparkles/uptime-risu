---
version: 0.4.0-alpha.4
---

# Monitor state

[Docs map](../README.md) → [Monitors](../monitor.md) → State

Thresholds and staleness decide the monitor state. See [spec.md §5.4](../development/spec.md#54-state-model).

| Current state | Consecutive results | Next state |
|---|---|---|
| `UP` | fewer than `failure_threshold` failures | `UP`, held |
| `UP` | `failure_threshold` failures | `DOWN` |
| `DOWN` | fewer than `recovery_threshold` successes | `DOWN`, held |
| `DOWN` | `recovery_threshold` successes | `UP` |
| `UNKNOWN` or no result | first success | `UP` |
| `UNKNOWN` or no result | first failure | `DOWN` |

A result of the opposite kind resets the counter it does not increment. Groups observe state, never raw results, so hysteresis is invisible to group evaluation. Thresholds gate state only. They do not delay delivery.

## `UNKNOWN`

`UNKNOWN` means no trustworthy observation. It covers two cases: the monitor has never completed a check, and its last observation is older than `max_age`. A restored `DOWN` monitor is aged like a restored `UP` monitor. It is not reset to `UP` before its first check.

## Staleness

- The default for an active probe is `max(3 × interval, 60s)`.
- The default for a push monitor is `interval + 1h`.
- The stale condition is `elapsed > max_age`.
- Runtime age uses the monotonic clock, with a 1 second sweep.
- An expired active probe becomes `UNKNOWN` with cause `staleness`.
- An expired push monitor becomes `DOWN` with cause `deadline`.
- The warning `stale.max_age_below_runtime` applies to an active probe with `0 < max_age < interval + timeout`.
- The warning `stale.long_unknown_window` applies when `max_age > 24h`.
- `max_age: 0` disables staleness on an active probe.

## Overdue grace

The panel flags a scheduled check as overdue only after
`next_check_at + risu.overdue_grace`. The default grace is `5s`, and `0`
disables it. The grace is presentation only: it delays the flag, not the check
or any state transition. The panel still reports the true lateness
(`now - next_check_at`), so a flagged monitor shows the full delay.

## Boot aging

At startup the daemon ages every restored observation before the first snapshot. An observation older than `max_age` transitions during boot. An active probe becomes `UNKNOWN` with cause `staleness`. A push monitor becomes `DOWN` with cause `deadline`.

For an unchanged configuration, the transition is recorded at the last
observation plus `max_age`. For example, if a probe was last seen `UP` at
12:00 with a two-minute limit and restarts at 13:00, the time from 12:02
until its next result is `UNKNOWN` and excluded from coverage. Expiries
with the same deadline are applied together before evaluating groups.

The daemon cannot reconstruct the previous policy after a semantic
configuration change while stopped. In that case, the new policy applies
from startup and the earlier interval retains its recorded state.

These boot transitions reach the incident and notification path, so a restart can send a notification. A restored observation that is not expired keeps its residual age. Its expiry window does not restart. A monitor with `max_age: 0` is not expired at boot, but keeps its persisted observation age so enabling expiry on reload does not restart the window.

See [architecture.md §4](../development/architecture.md#4-state-transitions-and-time).

## Disabled monitors

A disabled monitor is not scheduled and is never expired. It reports `EXCLUDED` and adds nothing to a group. It keeps the age of its last observation at boot, so its deadline is enforced after it is enabled.

Related: [Common fields](common.md) · [HTTP](http.md) · [TLS](tls.md) · [TCP](tcp.md) · [ICMP](icmp.md) · [DNS](dns.md) · [Script](script.md) · [Push](push.md) · [Metadata](metadata.md)
