---
version: 0.4.0-alpha.4
---

[Docs map](../README.md) → [Configuration](../config.md) → groups

# Groups

`groups:` is a list. Group evaluation is specified in
[spec §6](../development/spec.md#6-hierarchical-groups-and-availability-evaluation). Policy
rules are in [§6.2](../development/spec.md#62-group-policies).

## Keys

| Key | Type | Default | Required | Reload | Impact |
|---|---|---|---|---|---|
| `id` | string | none | Required | Yes | Stable identity. Must be unique, must not reuse a monitor id, and must not be `history`. |
| `policy` | string | none | Required | Yes | `all`, `any`, `quorum` or `weighted`. |
| `enabled` | boolean | `true` | Optional | Yes | A disabled group is excluded from its parents' evaluation. |
| `published` | boolean | `false` | Optional | Yes | Eligible for the public status view when `access.public_status` is `true`. Presentation only. |
| `roll_up` | boolean | `true` | Optional | Yes | While an enabled parent group has an open incident and `roll_up: true`, this suppresses delivery for its enabled members, including descendants reached through enabled groups. |
| `members` | list of strings | `[]` | Required | Yes | Monitor or group ids. A group needs at least one enabled member. |
| `quorum_threshold` | integer | Derived `n` for `all` and `any` | Required for `quorum` and `weighted` | Yes | `k` for `quorum`, or weight sum `T` for `weighted`. Range `1`–`n` or `1`–total weight. |
| `degraded_floor` | integer | `1` for `any`, `quorum` and `weighted`, `n` for `all` | Optional | Yes | Lower edge of the `DEGRADED` band. Range `1`–`quorum_threshold`. `all` has an empty band. |
| `tolerate_degraded` | integer | unset: unlimited, except `any` where unset means `0` | Optional | Yes | Maximum `DEGRADED` members a group absorbs before it reports `DEGRADED`. `0` is strict. Must not be negative. |
| `weights` | map of id to integer | `1` per member | Optional | Yes | Per-child weights for `weighted`. Each key must name a member. Each value must be positive. |

## Policies

| Policy | Verdict |
|---|---|
| `all` | Every enabled member must be `UP` or `DEGRADED`. The `DEGRADED` band is empty. |
| `any` | Every enabled member must be `UP` or `DEGRADED`. Lost redundancy is reported as `DEGRADED` by the tolerance pass, whose default for `any` is `0`. |
| `quorum` | At least `k` enabled members must be `UP` or `DEGRADED`. |
| `weighted` | The sum of the weights of the `UP` and `DEGRADED` members must be at least `T`. |

`quorum_threshold` is not read for `all` and `any`, because both derive the
threshold from the enabled member count.

## Degradation

`degraded_floor` is the lower edge of the `DEGRADED` band. A floor on an `all`
group is accepted and bounded, but the policy emits no `DEGRADED` of its own.

`tolerate_degraded` is independent of the floor. It can only lower `UP` to
`DEGRADED`. An omitted key means unlimited for `all`, `quorum` and `weighted`,
and `0` for `any`: an `any` group's policy row is "every enabled member is
available", so its tolerance is what reports a degraded member. An explicit
value is honoured for every policy, so `tolerate_degraded: 1` lets an `any`
group with one degraded member report `UP`, and `tolerate_degraded: 2` does the
same for `all`, `quorum` and `weighted`.

`any` has one table at every floor. Raising `degraded_floor` does not turn a
degraded member into a healthy one; it only decides how many `DOWN` or
`UNKNOWN` members the group can absorb. In particular `[UP, DEGRADED]` is
`DEGRADED` at floor `1` and at floor `2`, and `[UP, UNKNOWN]` is `DEGRADED` at
floor `1` but `UNKNOWN` at floor `2`.

## Structural errors

- A duplicate group id, a group id that equals a monitor id
  (`group.duplicate_id`), or the reserved id `history` (`config.invalid_value`).
- An unknown member reference, or a member listed twice in one group.
- A membership cycle.
- A group with no enabled members.
- An unknown policy.
- A threshold outside its bounds, or a percentage threshold.

Membership in two different groups is legal.

## Reload

A group policy, member, weight or threshold change is semantic. One group pass
runs after the reload, and observers see the new verdict. Stored history is not
rewritten.

A `published` change is presentation only and does not bump
`config_generation`. See [reload.md](reload.md).

```yaml
groups:
  - id: web
    policy: quorum
    members: [api, web-1, web-2]
    quorum_threshold: 2
    degraded_floor: 1
    tolerate_degraded: 0
```
