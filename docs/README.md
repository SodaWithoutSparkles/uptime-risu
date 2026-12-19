---
version: 0.4.0-alpha.1
---

# uptime-risu documentation

This directory holds the documentation for risu. The documents fall into five groups:

- **Guide** — tasks for an operator.
- **Monitor** — one page per monitor type and the shared monitor rules.
- **Configuration** — one page per configuration area.
- **API** — the HTTP surface, one topic per page.
- **Development** — how the system works, why it works that way, and the normative requirements.

## Start here

| Goal | Read |
|---|---|
| Run risu for the first time | [onboarding.md](onboarding.md) |
| Deploy and operate a real install | [deployment.md](deployment.md) |
| Set a configuration key | [config.md](config.md), then [monitor.md](monitor.md) |
| Use the CLI | [cli.md](development/cli.md) |
| Understand the internals | [architecture.md](development/architecture.md) |
| Read the normative behavior | [spec.md](development/spec.md) |
| Call the HTTP API | [api.md](api.md) |

## Tree

```text
docs/
├── README.md                  This map.
├── onboarding.md              Guided first run: install, first configuration, tokens, smoke checks.
├── deployment.md              Operator guide: install, systemd, TLS proxy, grants, retention, dead-man's switch.
├── monitor.md                 Monitor reference: shared keys, defaults, assertions, result classes, scheduling.
├── monitor/
│   ├── common.md              Shared monitor fields and the check lifecycle.
│   ├── http.md                HTTP and HTTPS monitor type.
│   ├── tls.md                 TLS certificate monitor type.
│   ├── tcp.md                 TCP monitor type.
│   ├── icmp.md                ICMP monitor type.
│   ├── dns.md                 DNS monitor type.
│   ├── script.md              Script monitor type and its sandbox.
│   ├── push.md                Push monitor type and heartbeat ingest.
│   ├── state.md               State mapping, staleness and `max_age`.
│   └── metadata.md            Result metadata and its bounds.
├── config.md                  Configuration reference: keys, defaults, bounds, merge and reload.
├── config/
│   ├── risu.md                Top-level `risu` keys.
│   ├── defaults.md            Default values and inherited settings.
│   ├── retention.md           Retention windows for transitions, results and rollups.
│   ├── warnings.md            Validation warnings and suppression.
│   ├── notifications.md       Notification channels and routing.
│   ├── access.md              `access.tokens`, roles, grants and public status.
│   ├── groups.md              Group policy, weights and thresholds.
│   ├── monitors.md            Monitor configuration keys.
│   ├── merge.md               File merge order and override rules.
│   └── reload.md              Reload classes and SIGHUP behavior.
├── api.md                     HTTP API index: auth model, topics and one call.
├── api/
│   ├── auth.md                Bearer tokens, roles, grants, revocation.
│   ├── routes.md              All routes, permissions and projections.
│   ├── history.md             Availability query: parameters, response and limits.
│   ├── sse.md                 Event stream: resume, replay, heartbeats, filtering.
│   ├── push.md                Heartbeat ingest: token and state precedence, check order.
│   ├── cors.md                Browser origins and preflight behavior.
│   └── errors.md              Status codes and bounds.
└── development/
    ├── architecture.md        System overview: components, data flow, transitions, reload, security, panel.
    ├── cli.md                 Full CLI reference: commands, flags, exit codes, worked examples.
    ├── decisions.md           Rationale for the resolved design decisions.
    ├── benchmarks.md          Measured resource evidence for storage, engine and notification cost.
    └── spec.md                Normative requirements. Outranks every other document.
```

## Field lookup

| I need… | File |
|---|---|
| To install risu and see it run | [onboarding.md](onboarding.md) |
| A systemd unit or a TLS reverse proxy | [deployment.md](deployment.md) |
| The meaning of a configuration key | [config.md](config.md) |
| The order in which configuration files merge | [config/merge.md](config/merge.md) |
| What a reload can change | [config/reload.md](config/reload.md) |
| A monitor type, field or default | [monitor.md](monitor.md) |
| A route, permission or status code | [api/routes.md](api/routes.md), [api/auth.md](api/auth.md), [api/errors.md](api/errors.md) |
| The shape of a history query | [api/history.md](api/history.md) |
| To stream events or send a heartbeat | [api/sse.md](api/sse.md), [api/push.md](api/push.md) |
| A command, flag or exit code | [cli.md](development/cli.md) |
| The components and their data flow | [architecture.md](development/architecture.md) |
| The reason behind a design choice | [decisions.md](development/decisions.md) |
| Measured CPU, memory or storage cost | [benchmarks.md](development/benchmarks.md) |
| The requirement for a behavior | [spec.md](development/spec.md) |

## Source of truth

- **Versions** come from `version.txt` and the release workflow. Do not copy a
  version number from prose.
- **Normative behavior** comes from [spec.md](development/spec.md). If another document
  disagrees with the spec, the spec wins.
- **Everything else** comes from the code. If a document states a behavior that
  the code does not implement, the code is correct and the document needs a fix.
- **Measured numbers** come from [benchmarks.md](development/benchmarks.md). They describe one
  machine and one build. Do not treat them as a guarantee.
