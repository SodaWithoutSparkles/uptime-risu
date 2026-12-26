---
version: 0.4.0-alpha.3
date: 2026-10-17
status: Draft
supersedes: reference/chat.md (v0.1, untracked)
---

# uptime-risu — A lightweight uptime monitoring tool

## Table of contents

- [0. Identity and artefacts](#0-identity-and-artefacts)
- [1. Overview](#1-overview)
- [2. Architecture](#2-architecture)
- [3. Resource and operational requirements](#3-resource-and-operational-requirements)
- [4. Configuration and lifecycle](#4-configuration-and-lifecycle)
- [5. Monitoring engine](#5-monitoring-engine)
- [6. Hierarchical groups and availability evaluation](#6-hierarchical-groups-and-availability-evaluation)
- [7. Scheduling and concurrency](#7-scheduling-and-concurrency)
- [8. SQLite storage and retention](#8-sqlite-storage-and-retention)
- [9. Incidents and notifications](#9-incidents-and-notifications)
- [10. REST API and SSE](#10-rest-api-and-sse)
- [11. Authentication and RBAC](#11-authentication-and-rbac)
- [12. Static panel](#12-static-panel)
- [13. Security requirements](#13-security-requirements)
- [14. Testing requirements](#14-testing-requirements)
- [15. MVP acceptance criteria](#15-mvp-acceptance-criteria)
- [16. Implementation phases](#16-implementation-phases)
- [17. Future extensions](#17-future-extensions)
- [18. Core design principles](#18-core-design-principles)
- [19. Command-line interface](#19-command-line-interface)
- [20. Companion documents](#20-companion-documents)

---

## 0. Identity and artefacts

The project is **uptime-risu**. The shipped executables are:

| Executable | Role |
|---|---|
| `risud` | The probe daemon. Long-running. Owns all monitoring state. |
| `risu` | Operator CLI. Configuration validation, live probing, status, incident actions. |
| `risuc` | Minimal read-only client. One-shot queries for scripts, CI, status bars, cron. |

`risu` and `risuc` are compiled from the same command tree. `risuc` is the read-only subset: it exposes no administrative command at all, and its output is contractually stable for machine consumption.

The daemon is self-contained: one executable, a configuration directory, a database file, and optional scripts.

---

## 1. Overview

Build a lightweight, self-hosted uptime monitoring system focused on composable service availability, low resource consumption, and separation of monitoring from presentation.

The system consists of independent probe nodes that execute checks, maintain local history, evaluate availability policies, and dispatch notifications. A static web panel connects to a single probe through an HTTP API and Server-Sent Events (SSE); the MVP is deliberately single-probe (§17), and the panel's store is structured so a second probe can be added without restructuring (§12.2).

The primary differentiator is **first-class hierarchical uptime evaluation**: monitors and groups form a directed acyclic graph — usually a tree, but a resource may be a member of several groups — and each group computes availability according to a configurable policy such as `ALL`, `ANY`, `WEIGHTED`, or `QUORUM`.

The system should remain practical on small Linux containers, with a target of approximately 100 MB RAM for a modest installation.

### 1.1 Goals

- Lightweight deployment with minimal runtime dependencies.
- Independent probes with no mandatory central server.
- Static, independently hosted web dashboard.
- Nested groups with explicit availability semantics.
- Extensible checks using native implementations and arbitrary executable scripts.
- Node-local, declarative configuration managed through SSH or configuration management.
- Efficient, tiered historical data retention.
- Webhook and script-based notifications.
- Resource-scoped access control and read-only status views.
- Straightforward backup, upgrades, and operational maintenance.
- Offline verification of configuration and live checks without side effects.

### 1.2 Non-goals

The initial release is not intended to be:

- A general-purpose metrics or observability platform.
- A distributed time-series database.
- A mandatory centralized monitoring SaaS.
- A visual configuration editor for every daemon setting.
- A workflow engine or arbitrary remote command execution service.
- A replacement for Prometheus, Grafana, or application logging systems.
- A system requiring PostgreSQL, Redis, a message broker, or a frontend runtime on each probe.

---

## 2. Architecture

### 2.1 Components

**Probe daemon (`risud`)**

A standalone executable responsible for:

- Loading and validating configuration.
- Scheduling and executing monitors.
- Persisting check results and state transitions.
- Evaluating nested group availability.
- Managing incidents and notification delivery.
- Exposing the REST API and SSE stream.
- Enforcing authentication and authorization.
- Performing retention and database maintenance.

**SQLite database**

Stores current state, recent check results, state transitions, incidents, notification jobs, and historical aggregates where applicable.

**Static web panel**

A static HTML/CSS/JavaScript application responsible for:

- Rendering monitors and nested groups.
- Displaying current health and degraded states.
- Showing incident history and uptime charts.
- Receiving live updates over SSE.
- Providing a read-only status view.
- Optionally exposing narrowly scoped operational controls.

The panel does not execute checks or own authoritative monitoring state.

**Host environment**

Provides the operating system, executable scripts, and optional utilities such as `jq`, `curl`, `bash`, and `ping`.

### 2.2 Data flow

1. The daemon loads and validates node-local configuration.
2. Persisted state is restored from the database and aged immediately, so a resource whose last observation expired while the daemon was stopped is `UNKNOWN` before the first snapshot is served (§5.4.4). A push monitor is `DOWN` with cause `deadline` instead (§5.4.4).
3. A staleness pass ages persisted observations on a monotonic clock and writes expiry transitions without executing a check (§5.4.4).
4. The scheduler executes due checks.
5. Results are persisted and monitor state is updated.
6. Affected parent groups are reevaluated.
7. State transitions and incident changes are recorded, in one transaction per transition together with the interval rows they close (§8.1).
8. Notification jobs are queued when applicable.
9. SSE clients receive authorized state changes, emitted only after the transaction commits (§10.3).
10. The panel obtains snapshots and queries historical data through REST.

The daemon must continue monitoring and delivering notifications if the dashboard is offline.

### 2.3 Technology choices

- **Implementation language:** Go.
- **Database:** SQLite, accessed through a pure-Go driver so that `risud` is a single static binary with `CGO_ENABLED=0` and cross-compiles without a C toolchain.
- **Frontend:** Static web pages. Either vite+react or vanilla JS. No server-side rendering, no Node.js runtime on the probe.
- **Live updates:** SSE.
- **Configuration:** Declarative YAML. (or multiple YAML files in a directory, merged into one configuration tree).
- **Deployment:** One executable, configuration directory, database file, and optional scripts.

These choices are implementation defaults, not requirements to introduce additional services.

### 2.4 Process boundaries

`risud` is the only process that writes state. `risu` and `risuc` are clients: they either run entirely offline against local configuration, or talk to a running daemon over HTTP. No command mutates monitoring state except the explicit operational actions in §9.1.

---

## 3. Resource and operational requirements

### 3.1 Resource target

The initial performance target is a probe limited to 100 MB RSS while monitoring approximately 100 targets at 30-second intervals.

This is a target to validate, not a guaranteed footprint.

**The target is `risud`'s own resident set size, not the container's.** Child processes spawned by script and ICMP checks — `bash`, `curl`, `jq`, `ping` — are separate processes with their own resident memory, and under a cgroup they are charged to the same limit the container is given. A configuration that meets the daemon target can still exhaust a container limit. Two budgets therefore apply and are measured separately:

| Budget | Covers | Measured by |
|---|---|---|
| Daemon RSS target (100 MB) | `risud` itself, including its SQLite page cache | Process RSS sampling |
| Subprocess budget | Concurrent check children | `memory.peak` on the cgroup, or systemd `MemoryPeak` |

Concurrency is bounded separately for the same reason. `risu.concurrency` bounds checks overall; `risu.script_concurrency` bounds the subset that spawns a child process, because that is the subset that can exhaust the container while leaving the daemon comfortably inside its own target. Both must be set low enough that peak subprocess memory fits the container limit.

The expected data volume for that workload is roughly 2 880 checks per day per monitor, or about 288 000 checks per day for 100 monitors, and about 2 million rows at a 7-day full-resolution retention. This figure is the baseline against which §14.3 benchmarks are judged.

Tests should measure:

- Idle RSS.
- RSS during concurrent checks.
- Peak cgroup memory with script checks in flight, separately from daemon RSS.
- CPU usage under normal operation and failure bursts.
- SQLite database growth.
- Scheduler behavior when checks exceed their interval.
- Recovery after process termination or host restart.
- Resource usage with 50 concurrent SSE clients.

Checks must use bounded concurrency, deadlines, response-body limits, and subprocess limits.

### 3.2 Runtime behavior

- A monitor failure must not crash the daemon.
- A malformed monitor must not prevent unrelated valid monitors from running.
- A failed configuration reload must retain the last known-good configuration.
- Database or notification errors must be logged and handled without blocking the scheduler indefinitely.
- Shutdown should stop scheduling new work, cancel or finish active checks within a bounded period, and close the database cleanly.
- **Only check execution or an ingested push report produces a monitor state observation.** Storage, scheduler, and notifier faults are logged and retried; they must never transition monitors or groups. A broken database write path must not be able to produce a mass `DOWN` event.
- **The staleness pass is the only writer of monitor state that no check or report produced** (§5.4.4). It writes the expiry transitions without executing a check — `UNKNOWN` for active-probe monitors, or `DOWN` with cause `deadline` for push monitors — and it is not a daemon fault. It must be implemented as a distinct component from the check path so that the exception stays auditable, and it must use a monotonic clock (§3.2, §5.4.4).
- **A reload re-evaluates groups and records their verdicts.** Group evaluation is not a monitor observation. When a reload changes the semantic configuration, the daemon runs one group pass and records any resulting *group* transitions with cause `reload` (§5.4.4, §6.6). A pass whose verdicts do not change writes nothing. These transitions are recorded and auditable, require no check, and never alter a monitor's state. This is the one named no-check transition writer other than the staleness pass.
- **A persisted resource is aged on boot, not on first check.** If the daemon was stopped longer than a resource's `max_age`, that resource is `UNKNOWN` in the first snapshot served after startup, whether or not its check was due. A push monitor is `DOWN` with cause `deadline` instead (§5.4.4).

---

## 4. Configuration and lifecycle

### 4.1 Configuration ownership

The node's configuration files are authoritative. Administration is primarily performed through SSH, version control, or configuration management.

The web panel must not require a configuration mutation API.

Configuration is divided conceptually into:

- Probe settings.
- Monitor definitions.
- Group definitions.
- Notification definitions and routing.
- Access-control configuration.
- Retention and storage settings.

Secrets should be provided through appropriately protected files, environment variables, or another explicitly supported secret mechanism. Secret values must not be returned by APIs or written to ordinary logs.

### 4.2 Configuration lifecycle

The daemon must:

1. Parse configuration.
2. Validate syntax and references.
3. Validate supported monitor types and policies.
4. Detect duplicate IDs and invalid group relationships.
5. Validate required executable paths and basic dependency availability where practical.
6. Construct the new runtime configuration.
7. Apply the configuration atomically only after successful validation.

A failed reload must preserve the active configuration and report actionable errors.

Reload is triggered by `SIGHUP`. The signal is debounced so that a burst of writes results in a single load. Management tools such as `systemd` must be configured not to kill the process on `SIGHUP`.

The distinction between two kinds of configuration failure is load-bearing and must be preserved in code and tests:

| Failure | Detected by | Effect |
|---|---|---|
| Structural — cycle, duplicate ID, `k` exceeds enabled members, invalid reference | Loader validation | Reload **rejected**; last-known-good retained; error logged |
| Environmental — missing executable, unwritable path, lost capability | Loader validation **and** check execution | Reload **applies**; `exec.missing_dependency` warning recorded at load; monitor transitions to `DOWN` (§5.4) at run time |

A missing executable is environmental, not structural, and this distinction is load-bearing: reporting it as an error would let one broken script path block an otherwise valid reload of every other monitor. `risu config validate` and `risud -check` must therefore report it as a suppressible warning with the stable identifier `exec.missing_dependency` (§4.3), so that `--strict` in a pre-deploy hook can act on it deliberately.

A reload must never partially apply.

**Restart-only fields.** `risu.listen`, `risu.data_dir`, `risu.concurrency`,
`risu.script_concurrency`, `risu.networking.read_timeout`,
`risu.networking.idle_timeout` and
`risu.networking.outbound_source_address` are read once, when the daemon starts.
A reload that changes one is rejected before anything is applied, and the
last-known-good configuration keeps running.

**Inbound timeouts.** The HTTP server allows a fixed 10s for request headers and
then requires the complete request, body included, within
`risu.networking.read_timeout` (10s–10m, default 30s). The lower bound is the
header budget: the read deadline covers the headers too, so a shorter read
timeout would expire before the headers could arrive. An idle keep-alive
connection is closed after `risu.networking.idle_timeout` (5s–1h, default 2m).
Neither timeout truncates an established SSE stream: SSE writes the response,
and the read deadline governs only the request that opened it.

The anonymous history route also bounds the body cleanup of a request that
declares a body to 5s and sets `Connection: close`. The daemon applies that
bound outside its mux, before routing, so a spelling the mux would redirect is
covered too. The 5s is a fresh window, capped at the connection's remaining
global read budget (`read_timeout` minus the fixed header allowance), so it
never extends the global deadline.

### 4.3 Validation feedback

Validation produces three classes of outcome.

**Errors** reject the configuration. At minimum: cycles, duplicate IDs, duplicate child membership, thresholds outside valid bounds (§5.4.2, §6.2.1), non-positive weights, an `ALL`/`ANY`/`QUORUM`/`WEIGHTED` group with no enabled children, unknown monitor types, unknown policies, and unresolvable member references.

A resolved graph with no root is not an error condition and is not listed above. It cannot occur: cycle rejection already guarantees that every connected component of a finite acyclic graph contains at least one node with in-degree zero (§6.1).

**Warnings** accept the configuration and are recorded, surfaced through `GET /api/v1/warnings`, and shown in the panel's warnings view to a principal holding `warnings.read`. Each warning has a stable identifier so it can be suppressed durably.

| Warning ID | Fires when |
|---|---|
| `stale.max_age_below_runtime` | `max_age < interval + timeout`; checks expire before completing |
| `stale.long_unknown_window` | `max_age > 24h`; long expected `UNKNOWN` windows |
| `quorum.no_redundancy_headroom` | `k` equals the enabled member count |
| `any.no_failover_headroom` | `ANY` group with only one enabled child |
| `exec.missing_dependency` | A configured executable is not present in `PATH` or is not executable (§5.2, §5.3) |
| `icmp.unknown_ping_dialect` | `ping` output cannot be parsed for the configured `rich_metadata` dialect (§5.2) |
| `push.interval_not_set` | A push monitor has no `interval` and no `defaults.interval`; the expected heartbeat cadence is unknown (§5.2) |

**Suppressed warnings** are recorded but flagged as suppressed rather than hidden. They remain visible in `risu config validate` output, the API, and the panel's warnings view (for a principal holding `warnings.read`) so that a later operator can see a known tradeoff was previously accepted.

Suppression is declared in node-local configuration:

```yaml
warnings:
  suppressed:
    - stale.long_unknown_window
```

### 4.4 Stable identities

Every monitor and group must have a stable, user-defined ID independent of its display name, URL, or position in the configuration tree.

Changing a name or moving a monitor should not automatically erase its history.

Deleting a monitor should stop future checks while retaining its history according to the configured retention policy. Historical records must remain attributable to the original ID. A removed or disabled monitor is **excluded** from its parent's evaluation; it never contributes `DOWN`.

### 4.5 Configuration schema outline

```yaml
risu:
  name: edge-1
  listen: 127.0.0.1:8080
  data_dir: /var/lib/risu
  concurrency: 16
  script_concurrency: 8      # bounds the subset that spawns children (§3.1)
  timezone: UTC
  networking:
    read_timeout: 30s        # inbound request, headers + body; 10s–10m (§4.2)
    idle_timeout: 2m         # inbound keep-alive; 5s–1h (§4.2)
    outbound_source_address: ""  # default egress address; IP literal; restart-only (§4.2, §5.2)

warnings:
  suppressed: [stale.long_unknown_window]

defaults:
  interval: 30s
  timeout: 10s
  max_age: 2m

monitors:
  - id: api
    type: http
    name: Public API
    url: https://example.com/healthz
    expect_status: [200]
    expect_body: "ok"
    rich_metadata: false

  - id: nightly-backup
    type: script
    command: /opt/risu/checks/backup-age.sh
    interval: 24h
    max_age: 48h            # operator accepts the resolution this implies (§8.3)

  - id: db-a
    type: script
    command: /opt/risu/checks/pg.sh
    args: [a]

  - id: db-b
    type: script
    command: /opt/risu/checks/pg.sh
    args: [b]

  - id: db-c
    type: script
    command: /opt/risu/checks/pg.sh
    args: [c]

  - id: cloudflare
    type: icmp
    target: 1.1.1.1
    count: 4
    rich_metadata: icmp      # extracts min/avg/max/mdev from ping output (§5.2)
    published: true          # appears in the public status view (§12.1)

groups:
  - id: db-cluster
    policy: any
    degraded_floor: 2        # below 2 of 3 replicas is DOWN, not DEGRADED (§6.2.1)
    members: [db-a, db-b, db-c]

  - id: web-stack
    policy: all
    tolerate_degraded: 0     # strict: absorbing a degraded child costs UP (§6.4)
    members: [api, db-cluster]
```

Full field reference: §5 and §6. CLI surface: `docs/development/cli.md`.

---

## 5. Monitoring engine

### 5.1 Common monitor model

Every monitor has:

- Stable ID.
- Display name.
- Type.
- Check interval.
- Execution timeout.
- Failure threshold.
- Recovery threshold.
- Enabled/disabled state.
- Type-specific configuration.
- Optional notification routing.
- Current state and last-check metadata.
- Maximum observation age (`max_age`).
- Optional outbound source address (`source_address`): an IP literal (IPv4, or IPv6 with an optional non-empty `%zone`) that overrides the global `risu.networking.outbound_source_address`. It applies to `http`, `tcp`, `tls`, `icmp` and `dns`; `script` and `push` reject it (`monitor.source_address_unsupported`).
- Publication flag (`published`, default `false`) controlling visibility in the public status view (§12.1).
- Rich metadata support `[false (default), json, icmp, dns, tls, ...]`; `csv` is not supported (§5.5).
- (Optional) Rich metadata keys, types and extraction rules per rich-metadata type.

Configuration changes do **not** reset failure or recovery counters while the monitor's identity and essential check semantics are unchanged. A change to the type, the target or request identity (HTTP `url`, `method`, `headers`, `body` and redirect policy; TCP `target`, `port` or unix socket; TLS `target`, `port` or `server_name`; DNS `target`, `record_type` or `server`; ICMP `target` or `count`; script `command` or `args`), any health assertion (HTTP `expect_status`, `expect_body` or `expect_body_regex`; TLS `min_days`; DNS `expect_rcode`, `expect_answers` or `min_answers`), the `timeout`, `allow_private` or the effective `source_address` resets the counters; the next result re-evaluates from the first observation under the new semantics. A change to `allow_private` resets them because the outbound private-address policy decides whether the probe may reach the target at all, so the change can turn a configuration error into a real observation. A change to `source_address` resets them for the same reason: a different egress address can turn a bind failure into a real observation, or the reverse. Changes to `interval`, `max_age`, `name`, `published`, `enabled`, notification routing, `rich_metadata`, the metadata-only fields — the ICMP `dialect` and the push `extract` selection, which change what is recorded as metadata but not what the check observes — or the failure and recovery thresholds preserve them. This is the definition of "essential check semantics" and must be implemented as an explicit per-monitor comparison, not inferred from the global configuration fingerprint.

Rich metadata are an optional, structured, and typed key-value store associated with a monitor. They are intended for use by custom scripts, notification templates, and the panel. The daemon does not interpret or act on rich metadata.

### 5.2 Monitor types

**Outbound source address.** `http`, `tcp`, `tls`, `icmp` and `dns` monitors accept an optional `source_address`: an IP literal (IPv4, or IPv6 with an optional non-empty `%zone`). Empty inherits `risu.networking.outbound_source_address`; when that is empty too, the kernel route default is used. The address must be specific: an unspecified address (`0.0.0.0`, `::`, or an IPv4-mapped form), a multicast address or `255.255.255.255` is rejected, because the kernel would ignore such a bind and choose the source from the route. An IPv6 `%zone` must name an existing interface — a name, or a numeric index that exists — at check time. `dig -b` cannot bind a scoped address, so a `dns` monitor rejects a zoned source at load (`monitor.source_address_zone_unsupported`), including one inherited from the global default (`risu.outbound_source_address_zone_unsupported`). HTTP, TCP and TLS set the dialer's local address; ICMP passes `-I <address>` to `ping`; DNS passes `-b <address>` to `dig`. Every bound check resolves a hostname through the source and selects an answer of the source's family (IPv4 for an IPv4 source, IPv6 for an IPv6 one); a name with no answer in that family is `unreachable` before a socket is opened or a tool is run. The address must exist on the host at check time: a bind failure (`EADDRNOTAVAIL`, or `EINVAL` from the bind syscall) is `config_error`, because no target recovery makes a missing source usable. Only the bind syscall counts: a connect error that happens to carry `EADDRNOTAVAIL` is a routing fault and is classified as one. Binding forces egress but creates no route and does not bypass the private-address policy. Webhook destinations bind the global value and resolve their hostname through it; there is no per-destination key. `script` and `push` cannot bind (`monitor.source_address_unsupported`). Device/interface binding is future work.

#### HTTP/HTTPS

The initial implementation should support:

- Configurable method and URL.
- Request headers and body where applicable.
- Connection and total execution timeouts.
- Expected status codes or inclusive `"lo-hi"` ranges.
- Redirect policy: `follow_redirects` (default `true`) and `max_redirects` (default `10`, accepted range 0–20).
- Response-body substring or regular-expression checks, compiled when the configuration loads. When both are configured, both must pass.
- Response latency measurement.
- Configurable request-body and response-body limits.

An `expect_status` entry that is reversed, out of the 100–599 bounds, missing an endpoint or non-numeric rejects the configuration with `monitor.http_expect_status_invalid`. A pattern that does not compile rejects it with `monitor.http_body_regex_invalid`; an out-of-range `max_redirects` with `monitor.http_max_redirects_out_of_range`. Exceeding the hop budget at run time is an assertion failure, not a transport failure.

A successful TCP/TLS connection or HTTP response is not sufficient if configured health assertions fail.

The HTTP monitor does not report certificate expiry. To assert certificate validity and expiry, add a separate `type: tls` monitor.

#### TLS

Perform one verified TLS handshake in process against `target:port`. The daemon uses the system root certificate store and starts no external binary. The check works for any TLS service, not only HTTPS.

**Fields.** `target` is required. It is a host name or IP literal, with no scheme, path or port. `port` defaults to `443`. `server_name` is optional and sets the SNI and verification name. It defaults to `target`. `min_days` defaults to `14`, accepts `0`–`3650`, and is the expiry threshold in days.

**Verification.** The chain must verify against the system roots. The certificate must verify for `server_name`. The check is healthy when both pass and `days_remaining` is at least `min_days`. `days_remaining` truncates toward zero, so 4.9 days reports `4`.

**Classification.**

| Outcome | `result_class` |
|---|---|
| Chain and hostname verified, and `days_remaining` is at least `min_days` | `ok` |
| Expired certificate, not-yet-valid certificate, unknown authority, hostname mismatch, unusable chain, or `days_remaining` below `min_days` | `assertion_failed` |
| TLS protocol failure: peer is not a TLS server, unsupported version, aborted handshake, or no certificate | `assertion_failed` |
| DNS failure, refused connection, reset connection, or no route | `unreachable` |
| Deadline or handshake timeout | `timeout` |
| Invalid target, port, `server_name` or `min_days`, unusable system roots, or an unbindable source address | `config_error` |
| Any other fault, or a panic | `internal_error` |

**Rich metadata.** `rich_metadata: tls` records `tls_subject`, `tls_issuer`, `tls_not_before`, `tls_not_after`, `tls_days_remaining`, `tls_serial`, `tls_dns_names` and `tls_version`. The map is bounded below 8 KiB. The builder drops `tls_dns_names` first, then the other optional fields. `tls_days_remaining` and `tls_version` always survive. The values are available from `/api/v1/history?kind=monitor&resource=<id>&include=results`. `risu history` shows availability only.

#### TCP

Attempt a connection to a specified host and port, or to a unix-domain socket, with configurable timeout.

**Addressing.** A TCP monitor declares exactly one endpoint:

| Mode | Keys | Notes |
|---|---|---|
| TCP | `target` + `port` | `target` is a host name, IPv4 literal or IPv6 literal; `port` is 1–65535 |
| Unix socket | `socket` | Filesystem path of a unix-domain socket |

`socket` is mutually exclusive with `target` and `port`. A monitor that sets a socket together with an explicit target or port is rejected, not silently resolved, and a monitor that sets neither form is rejected.

A socket path must be absolute, must not contain whitespace or NUL, must not begin with `@` (abstract sockets are not supported), and must be at most 107 bytes, the usable size of Linux's `sun_path`. These rules are checked while the configuration loads, so a path that could never be dialled is a structural error rather than a permanent `config_error` at check time.

**Classification.** A completed connection is `ok`. A missing socket file, a refused or reset connection, or a path that is not a socket is `unreachable`. A permission failure (`EACCES`/`EPERM`), an invalid path, or a source address that cannot be bound (`EADDRNOTAVAIL`, or `EINVAL` from the bind) is `config_error`. A deadline or dial timeout is `timeout`. The socket path may appear in the diagnostic; it is not secret material.

A successful connection means the check is healthy unless additional supported assertions are configured.

#### ICMP

Perform a reachability check by invoking `ping` from `PATH` with an explicit argument array. Raw-socket implementations are not used; the daemon does not require elevated privileges.

**The exit-code contract.** ICMP is not a script monitor, so §5.3 does not govern it, and `ping` cannot be classified by exit code alone: iputils `ping` and busybox `ping` both exit non-zero both when the target does not reply and when the socket could not be opened at all. The classification rule is therefore:

| Outcome | `result_class` | Detected by |
|---|---|---|
| Replies received within `count` | `ok` | Exit `0`, plus parsed reply lines |
| Completed, zero replies | `unreachable` | Non-zero exit, no permission or capability text on stderr |
| Socket could not be opened, a source address could not be bound, or `ping` absent | `config_error` | Non-zero exit **and** a permission, capability, bind or "executable file not found" diagnostic |
| Exit `0` without reply evidence | `internal_error` | Exit `0`, but no parsed reply line and no positive received count |

The daemon must match stderr for the `config_error` case rather than infer it from the exit code, and must preserve the captured stderr in the bounded diagnostic. This distinction exists for diagnostics and incident classification only; both outcomes are `DOWN` (§5.4.3).

**Dialect.** `ping` output format is not standardised across implementations. iputils prints a summary line containing `min/avg/max/mdev`; busybox prints `min/avg/max` with different spacing and no `mdev`. Any parser for `rich_metadata: icmp` must therefore declare its dialect and must not silently mis-parse the other. If the configured dialect cannot be parsed, extraction fails, `icmp.unknown_ping_dialect` is recorded, and monitor state is unaffected (§5.5). A parser that cannot tell the dialects apart is not acceptable; reading `mdev` out of a busybox line is worse than reporting nothing.

The operator must be able to discover the required capability. `risu config validate` checks for the `ping` binary and reports its absence as `exec.missing_dependency` (§4.3).

#### DNS

Resolve a name by invoking `dig` from `PATH` with an explicit argument array (§5.3). The check uses the system resolver unless `server` is set. The command is:

```
dig @<server> <target> <record_type> +yaml +time=<seconds> +tries=1
```

If `server` is empty, the daemon omits the `@` argument. `+yaml` is the structured output mode of BIND 9.18 and later. An older `dig` rejects the option, and the check reports `config_error` (§5.4.3). The daemon must not fall back to the human-readable output.

**Fields.** `target` is required. `record_type` defaults to `A`. `server` is optional and overrides the system resolver. `expect_rcode` defaults to `NOERROR`. `expect_answers` is optional. `min_answers` defaults to `1`, and a value of `0` accepts NODATA.

**The default assertion.** Without `expect_answers`, a check is healthy when the rcode is `NOERROR` and the answer section holds at least `min_answers` records. The default of `1` therefore rejects NODATA. A reply with a different rcode is `assertion_failed`.

**Expectation matching.** Each entry of `expect_answers` is compared with the record DATA field. The comparison ignores case and one trailing dot. For `A` and `AAAA` the DATA field is the address. For `MX` it is `10 mail.example.com.`. For `TXT` it is the quoted string, for example `"v=spf1 -all"`. Every listed value must occur in the answer data. Additional answers do not fail the check.

**The classification contract.** DNS is not a script monitor, so §5.3 does not govern it. The classification rule is:

| Outcome | `result_class` |
|---|---|
| Rcode, answer count, and `expect_answers` all pass | `ok` |
| `dig` absent, an unsupported `+yaml`, a spawn failure, or a source address that cannot be bound | `config_error` |
| No configured server accepts the query, or `dig` exits non-zero with no usable `MESSAGE` | `unreachable` |
| The query or the process exceeded the timeout | `timeout` |
| An rcode, count, or expected-answer mismatch | `assertion_failed` |
| The `+yaml` output cannot be parsed **and `dig` exited 0** | `internal_error` |

The daemon must preserve the bounded `dig` diagnostic for every failed result. A connection failure to the server is `unreachable`. A non-zero exit with output that cannot be parsed is `unreachable`; only a parse failure after a zero exit is `internal_error`. A reply with an unexpected rcode is `assertion_failed`, even when that rcode reports a server-side failure.

`risu config validate` checks for the `dig` binary and reports its absence as `exec.missing_dependency` (§4.3). The monitor still loads and then fails at run time with `config_error`.

**Rich metadata.** `rich_metadata: dns` records `dns_status`, `dns_flags`, `dns_answer_count`, `dns_answers` (up to 32 full records), `dns_server`, `dns_protocol` and `dns_query_ms`. The values are available from `/api/v1/history?kind=monitor&resource=<id>&include=results`. `risu history` shows availability only.

#### Script

Execute a configured program or script, allowing arbitrary host-provided tools and custom logic.

The daemon does not reimplement `jq` or attempt to provide a universal scripting language.

Scripts may implement API checks, JSON extraction, filesystem checks, application-specific diagnostics, SSH commands, or other custom health checks.

**Push.** A push monitor has no active probe. External automations report their own state by sending `GET` or `POST /api/v1/push/{monitor-id}`. Each report is one observation. The report's state is `up` (default) or `down`, taken from the POST JSON body field `state`, else the `X-Risu-State` header, else the `state` query parameter. A push monitor records extras only when asked: the `push.extract` list names the keys (from the JSON body or the query parameters) that are recorded in the observation's metadata. An absent or empty list records nothing. The list may name `*` to record all extras explicitly.

A push monitor requires a `push` block with exactly one token source (`token`, `token_file`, `token_env`), as for access tokens (§11). The token is the monitor's ingest credential and is never returned by any API. The token must be at least 32 characters long.

### 5.3 Script execution contract

The script contract is:

| Result | `result_class` | State |
|---|---|---|
| Exit code `0` | `ok` | `UP` |
| Exit code `1` | `assertion_failed` | `DOWN` |
| Any other non-zero exit code | `assertion_failed` | `DOWN` |
| Could not be started — absent, not executable, bad interpreter, spawn failure | `config_error` | `DOWN` |
| Exceeded its timeout, or terminated by the daemon | `timeout` | `DOWN` |

**Unexpected exit codes.** §5.4.3 requires a `result_class` for every result, and an exit code outside `0`/`1` is the ambiguous case: it may mean the script's own definition of unhealthy, or it may mean the script never ran. The rule is that classification follows *how the process terminated*, not what the author intended:

- A process that ran and chose its own non-zero exit is reporting a verdict. That is `assertion_failed`, whatever the code. The exit code is recorded in the bounded diagnostic so an operator can see which one.
- A process that could not be started at all is `config_error`, because there is no verdict to report.
- A process killed by the daemon is `timeout`, which is also an execution error and therefore `DOWN`.

The MVP has no per-monitor reclassification table for exit codes. An operator who needs exit `70` treated as a configuration fault rather than an assertion failure writes that distinction into the script itself; adding a configuration surface for it is deferred (§17).

Standard output provides a bounded diagnostic message. Standard error is captured separately for diagnostic purposes, subject to output limits.

Script execution requirements:

- Commands are executed using explicit executable paths and argument arrays.
- Shell behavior must be explicitly requested by invoking the desired interpreter.
- No configuration value may be interpolated into a shell command by the daemon.
- Execution has a configurable timeout.
- Output is bounded and truncated safely.
- Child processes are terminated and reaped on timeout or cancellation.
- The process environment is controlled and documented.
- Script paths and permissions are validated as far as practical.
- Scripts run under a dedicated low-privilege account where deployment permits.

Secret redaction applies to values known to the configuration — configured secrets substituted into templates, and credentials the daemon itself holds. It does not and cannot redact arbitrary content a script chooses to print. Custom scripts are trusted administrator code; a user who can modify scripts executed by the daemon must be treated as having administrative control over the probe.

### 5.4 State model

#### 5.4.1 States

| State | Meaning |
|---|---|
| `UP` | The latest accepted check succeeded. |
| `DOWN` | The latest accepted check failed, **or the check could not be executed at all**. |
| `UNKNOWN` | No trustworthy observation exists — the monitor has never completed a check, or its last result has aged past `max_age`. For a push monitor a missed heartbeat deadline is `DOWN`, not `UNKNOWN`. |
| `DEGRADED` | Group-only. The resource is available but has lost configured redundancy, or exceeds the parent's `tolerate_degraded` budget. |

Leaf monitors use only `UP`, `DOWN`, and `UNKNOWN`. A monitor has no redundancy to lose, so `DEGRADED` is never produced for a monitor. `DEGRADED` is produced only by group evaluation.

#### 5.4.2 Transitions

```
                    first check
    (no result) ─────────────────────► UP or DOWN
        │
        │                          subsequent checks
        │                              ┌──────┴──────┐
        │                              ▼             ▼
        │                          succeeded    failed / unexecutable
        │                              │             │
        │                              ▼             ▼
        │                             UP           DOWN
        │
   now − last_check > max_age
        │
        └──────────────────────────────────────────► UNKNOWN
                     next successful check
                     ─────────────────────► UP
                     next failing check
                     ─────────────────────► DOWN
```

A push monitor replaces the `UNKNOWN` expiry edge with `DOWN` (cause `deadline`); the diagram describes active-probe monitors.

For an active-probe monitor, `UNKNOWN` has exactly two causes: no result yet, and a stale result. These are the same state with two triggers, which is what makes `max_age` (§5.4.5) the single boundary between "known" and "not known". A push monitor never returns to `UNKNOWN` after its first report: a stale report is `DOWN` with cause `deadline`.

Failure and recovery thresholds apply hysteresis. A recovering monitor remains in its previous state until `recovery_threshold` consecutive successes are recorded; a failing monitor remains `UP` until `failure_threshold` consecutive failures are recorded. Groups observe monitor **state**, never raw results, so hysteresis is invisible to group evaluation.

| Setting | Default | Valid range |
|---|---|---|
| `failure_threshold` | `1` | `1`–`10` |
| `recovery_threshold` | `1` | `1`–`10` |

Both default to `1`, which is fail-loud and consistent with §5.4.3: a single failed check is reported immediately rather than smoothed away. Raising `failure_threshold` is a deliberate operator choice to damp short blips, and it is not the default. Values outside the valid range are structural errors (§4.3).

Thresholds gate **state**; they have no effect on delivery. Notification suppression is deduplication and silence (§9.1, §9.3), which operate on incidents. An operator who wants to delay a page without delaying the state transition sets a notification rule, not `failure_threshold`.

`max_age: 0` disables staleness entirely, for operators who prefer to keep the last observed state indefinitely. At boot it is not expired, though its persisted observation age is retained so enabling expiry on reload does not restart the window.

`deadline` — the transition was produced by a push monitor's missed heartbeat deadline.

#### 5.4.3 Execution errors are DOWN

An execution error — missing executable, unwritable path, lost capability, timeout, invalid configuration surfaced at run time — produces `DOWN`. This is deliberate: the system cannot distinguish "the target is broken" from "the operator broke the configuration", and in both cases the honest operational report is "this is not verifiably up".

`DOWN` is also the louder state. A `DOWN` badge is attended to; `UNKNOWN` blends into a dashboard. Failing loud is the intent.

The distinction is preserved as a **diagnostic**, not a state:

```json
{
  "id": "nightly-backup",
  "state": "DOWN",
  "result_class": "config_error",
  "error": "script /opt/risu/checks/backup-age.sh: no such file or directory",
  "latency_ms": 0,
  "checked_at": "2026-10-17T09:00:04Z"
}
```

`result_class` distinguishes at minimum:

| `result_class` | Cause |
|---|---|
| `ok` | Check completed and all assertions passed |
| `assertion_failed` | HTTP status, body match, or exit code indicates unhealthy |
| `unreachable` | Connection refused, DNS failure, no route, ICMP no reply |
| `timeout` | Check exceeded its timeout |
| `config_error` | Missing executable, bad path, invalid configuration, lost capability |
| `internal_error` | Unexpected daemon fault during the check |

`result_class` is stored with the check result, exposed by the API, and available to notification templates. It does not alter state.

#### 5.4.4 Staleness

`max_age` bounds how long an observation remains trustworthy.

- Default: `max(3 × interval, 60s)`. Push monitors default to `interval + 1h` instead (see below).
- Must exceed `interval + timeout`; a smaller value produces the `stale.max_age_below_runtime` warning. Push monitors are exempt: their `max_age` is compared against `interval` alone (see below).
- No upper bound is imposed. An operator who probes weekly is choosing a weekly resolution, and the system reports accordingly rather than inventing intermediate states (§8.3).

For push monitors, the `max_age` window is a deadline, not an uncertainty: when no report arrives within `max_age` of the last recorded report, the monitor transitions to DOWN with cause `deadline`. Before the first report the state is UNKNOWN. The default `max_age` for a push monitor is `interval + 1h`. A push monitor whose `max_age` is shorter than its `interval` is a configuration error. Because the deadline is the whole point of a push monitor, `max_age: 0` (which disables staleness elsewhere) is a configuration error for push monitors.

**The staleness pass.** Staleness is produced by a dedicated pass, not by the check path and not by a handler. It runs on a fixed short cadence, writes the expiry transitions for resources whose persisted observation has expired — `UNKNOWN` for active-probe monitors, and `DOWN` with cause `deadline` for push monitors (§5.4.4 above) — and does nothing else. These expiry transitions are the only monitor state changes the daemon writes without either a check or an ingested push report (§5.4.6, invariants 5 and 8), and §3.2 requires it to be implemented as a distinct component so that the exception to "only check execution changes monitor state" stays auditable.

**Reload re-evaluation is a group verdict, not a monitor observation.** A reload that changes the semantic configuration runs one group pass immediately and records any resulting group transitions with cause `reload` (§6.6). It does not execute a check, it writes nothing when no group verdict changes, and it never rewrites a monitor's state (§3.2, §5.4.6 invariant 8).

**Age is measured on a monotonic clock.** In-process age is elapsed time since the observation was recorded, taken from a monotonic reading. It must not be computed by subtracting a stored wall-clock timestamp from the current wall clock. A clock step — NTP correction, suspend/resume, manual change — must not make a fresh observation appear stale, nor a stale one appear fresh. Persisted timestamps remain wall-clock in UTC for reporting and retention; only the staleness decision uses monotonic elapsed time.

**Material clock steps are reported, not acted on.** To keep an adjustment visible, the daemon samples `(wall, monotonic)` on the staleness pass's cadence. When the two readings diverge by at least 2 seconds — `|Δwall − Δmono| >= 2s` — it logs a warning at `warn` level naming the direction and the measured delta, then re-baselines its sample. Reports are rate-limited to one per five minutes, measured on the monotonic axis. The warning is diagnostic only: it claims no cause, changes no monitor state, counter or transition, and is not a monitor observation. It is log-only; `GET /api/v1/warnings` reports configuration diagnostics, not runtime warnings.

**Boot.** Persisted state is restored on startup and aged immediately, before the first snapshot is served and before any check is due. A resource whose last observation is older than its `max_age` is `UNKNOWN` in the first snapshot, whether or not its check was scheduled; a push monitor is `DOWN` with cause `deadline` instead (see the push monitor deadline above). Restoring a `DOWN` monitor as `UP` because its check has not run yet would report an observation the probe did not make.

Record boot expiry at the observation timestamp plus `max_age`, bounded below by the open interval's start and the known start of the applicable configuration generation. Process expiries in deadline order, applying simultaneous expiries before reevaluating affected groups. A semantic configuration change while stopped takes effect at startup.

**Staleness opens incidents.** A transition to `UNKNOWN` caused by expiry is treated like any other transition into a non-available state: it opens an incident under the same rules as `DOWN` does (§9.1), including the `result_class` diagnostic. Silence still suppresses delivery only and never suppresses incident creation (§9.1). An operator should not be able to lose a monitor by suspending the host.

**Recovery from `UNKNOWN` bypasses hysteresis.** The first successful check after an `UNKNOWN` moves the monitor directly to `UP`, and the first failing check moves it directly to `DOWN`. Neither consumes `recovery_threshold` or `failure_threshold`. Hysteresis exists to damp flapping around a state the monitor is believed to be in; `UNKNOWN` is a state of not knowing, so there is nothing to damp around, and applying a threshold to it would extend an already unbounded `UNKNOWN` window. This makes the diagram above total over all three states rather than only over `UP` and `DOWN`.

#### 5.4.5 Disabled and removed monitors

A disabled or removed monitor is **excluded** from group evaluation. It has no state contribution, and it is never `DOWN`. Its history is retained per §8.2 and remains attributable to its original ID.

A re-enabled monitor resumes the state and hysteresis counters it retained while disabled — a change to `enabled` preserves both (§5.1) — and it is due immediately, because re-enabling makes it schedulable with no earlier slot to have missed. If its last observation is already older than `max_age`, the next staleness sweep ages it to `UNKNOWN` and clears the counters, exactly as it would for a monitor that had been enabled and silent throughout.

Removing a monitor is the correct remedy for a broken check that cannot be fixed immediately. Disabling monitors to suppress alerts is not; use silence (§9.1) for delivery suppression.

#### 5.4.6 Invariants

These are asserted directly in the unit test suite:

1. A monitor's state is one of `UP`, `DOWN`, `UNKNOWN`.
2. Only a completed check or an ingested push report changes a monitor's state, except the staleness transition and a push monitor's deadline transition, neither of which requires a check. An ingested report is an observation (§5.2), not a check. A group verdict is not a monitor state; a reload may re-evaluate groups and record group transitions with cause `reload` (§5.4.4, §6.6).
3. Execution errors produce `DOWN` (§5.4.3).
4. Daemon-internal faults never change monitor state (§3.2).
5. Only `max_age` expiry and an ingested push report produce a monitor state observation without a check execution.
6. A disabled monitor contributes nothing to its parent.
7. Rich metadata are optional and do not affect the core functionality of the system.
8. The staleness pass is the only writer of monitor state transitions that neither a check nor an ingested push report produced, and it is not reachable from a check, storage, scheduler, or notifier failure path (§3.2). A reload's immediate group re-evaluation is the one named exception: it writes recorded *group* transitions with cause `reload` and no check (§5.4.4, §6.6).
9. Staleness age is derived from monotonic elapsed time. A wall-clock step in either direction does not change any monitor's state.
10. The first check after `UNKNOWN` resolves the state without consuming a threshold counter.
11. An ICMP outcome is classified as `config_error` or `unreachable` by stderr inspection, never by exit code alone (§5.2).


### 5.5 Rich metadata

Rich metadata are optional values associated with a supported monitor type. They are intended for use by custom scripts, notification templates, and the panel. 

Usecases include:
- Extracting and storing the ping latency from an ICMP check for graphing in the panel
- Extracting and storing the TLS certificate expiration date from a TLS check (§5.2).
- With a custom script that uses ssh, extracting and storing the load averages, disk space, or other host-specific metrics.

Rich metadata are optional, and failure to extract or parse rich metadata does not affect the monitor's state. Extraction warnings are log-only today: the daemon records them in its log, and there is no dry-run or configuration-validation report of them yet. An operator corrects extraction rules from those log lines and from the recorded results.

**JSON contract (http and script).** `rich_metadata: json` parses the HTTP response body or the script's stdout, within the existing body/output limit, as exactly one JSON object. Top-level string, number and boolean values are recorded. Null and compound values are skipped, and the skip is reported as a per-check diagnostic. Malformed, truncated, duplicate-key (at any nesting depth) or trailing JSON records `metadata.json_invalid` and no keys. Whenever `rich_metadata: json` is set — even when body assertions are also configured — a failing status keeps its status verdict on a body-read error: a timeout or context cancellation records no `metadata.json_invalid` warning, while a non-timeout, non-cancellation body-read error degrades to `metadata.json_invalid` without altering the verdict. For an accepted status with no body assertion (a metadata-only body read), a non-timeout, non-cancellation body-read error degrades to `metadata.json_invalid` without altering the verdict, whereas a timeout or context cancellation fails the check. Extraction never changes the monitor's state or `result_class`; a key named `state`, `result` or `ok` is ordinary data. Numbers preserve their literal precision, and serialisation uses a deterministic key order. Caps are applied before storage: at most 32 keys, 1 KiB per encoded value, and 8 KiB for the encoded metadata object. The engine's metadata serializer also enforces the 8 KiB total cap.

**Other types.** `rich_metadata: json` on a monitor type other than `http` or `script` is `monitor.rich_metadata_unsupported`. `rich_metadata: csv` has no defined contract and is `monitor.rich_metadata_csv_unsupported` on every monitor type until one is designed.

---

## 6. Hierarchical groups and availability evaluation

### 6.1 Data model

Monitors and groups form a directed acyclic graph. A group can contain monitors and other groups, and a resource may have more than one parent: one database serving two services is an ordinary shape, not an error.

Multiple membership is allowed because the evaluator is pure (§6.5) — resolving a shared child twice costs nothing and the graph is a DAG, not a cycle. Cycles are forbidden. Invalid references, duplicate membership *within a single group*, invalid thresholds, and unreachable thresholds are rejected during configuration validation (§4.3). Membership in two different groups is never a duplicate.

Group relationships are independent of authorization relationships. An uptime group describes availability semantics; it does not grant users access to its children.

Because a resource may appear in several groups, the panel renders the graph as a tree rooted at the display root while marking resources that have additional parents, so a shared dependency is visibly shared rather than silently duplicated (§12.2).

### 6.2 Group policies

Each group defines one evaluation policy. Each child resolves to exactly one of `UP`, `DEGRADED`, `DOWN`, `UNKNOWN`, or `EXCLUDED` (disabled or removed).

Notation: `n` is the enabled child count, `u`/`g`/`d`/`x` are the counts of `UP`/`DEGRADED`/`DOWN`/`UNKNOWN` children. `EXCLUDED` children are not counted in `n` or in any of `u`/`g`/`d`/`x`.

Two thresholds govern the policies:

- A **quorum threshold** — `k` for `QUORUM`, `T` for `WEIGHTED`. At or above it the group is `UP`.
- A **degraded floor** — `f`, in the policy's own units (§6.2.1). At or above it but below the quorum threshold the group is `DEGRADED`. Below it the group is `DOWN`.

Both are absolute counts or weights. Percentages must not be accepted (§6.2).

Every policy is a total function of its thresholds and those five values. The evaluator never blocks, never queries a clock, and never waits (§6.5).

#### 6.2.1 The degraded floor

The degraded floor is the lower edge of the `DEGRADED` band. It exists because "below quorum" and "nothing is serving" are different operational situations, and reporting both as the same state is what §5.4.1's definition of `DEGRADED` cannot express.

| Policy | Quorum threshold | Default floor | Band below quorum |
|---|---|---|---|
| `ALL` | `n` (derived) | `n` (derived) | Empty — see below |
| `ANY` | `n` (derived) | `1` | `1 ≤ available < n` → `DEGRADED`; at `available == n` the `DEGRADED` count is handled by `tolerate_degraded` |
| `QUORUM` | `k` (configured) | `1` | `f ≤ available < k` → `DEGRADED` |
| `WEIGHTED` | `T` (configured) | `1` | `F ≤ weight < T` → `DEGRADED` |

For `WEIGHTED` the floor is a weight sum and is written `F`; for the other policies it is a count and is written `f`. `F` and `f` are the same setting expressed in the policy's own units, and both must satisfy `1 ≤ floor ≤ quorum threshold`.

**Setting the floor equal to the quorum threshold removes the `DEGRADED` band for `QUORUM` and `WEIGHTED`.** The policy then emits only `UP`, `UNKNOWN` and `DOWN`, and every `DEGRADED` it would have produced becomes `DOWN`. This is the strict-binary setting: quorum holds, or the group is down. `ANY` follows the same arithmetic with `n` as its quorum threshold. While `f <= available < n`, the floor produces `ANY`'s own `DEGRADED` band: `[UP, DOWN]` is `DEGRADED` at floor `1` and `DOWN` at floor `2`, regardless of the tolerance. At `f == n` that policy band is empty, because an available count below `n` is also below the floor, so the policy row is `UP` when `available == n` and `DOWN` otherwise. Setting `ANY`'s floor at `n` therefore does not make `[UP, DEGRADED]` healthy: its policy row is `UP`, and the §6.4 tolerance pass (default `0` for `ANY`) separately lowers that `UP` to `DEGRADED` when `degraded_children` exceeds the budget. The tolerance never suppresses a `DEGRADED` the floor produced; it can only lower `UP`.

```
db-cluster : ANY over [db-a, db-b, db-c]
   one UP, two DOWN            degraded_floor 1 (default) → DEGRADED
                               degraded_floor 2           → DOWN
   one UP, one DEGRADED, one DOWN
                               degraded_floor 1 or 2      → DEGRADED (tolerance default 0)
                               degraded_floor 3           → DOWN
```

**Default is permissive.** A floor of `1` is the default because the more common operational question is "is anything still serving", and answering `DOWN` for a group with one live replica of three is the interpretation that gets an operator paged at three in the morning. An operator who has decided that reduced redundancy is not availability raises the floor: for `QUORUM` and `WEIGHTED`, a floor at the quorum threshold gives `UP`/`DOWN` only; for `ANY`, raising the floor turns a below-floor available count into `DOWN`, while a generous `tolerate_degraded` is what absorbs the degradation of an all-available group (§6.4).

**What the floor does not change.** The floor governs only the `DEGRADED` band a policy emits itself from its own thresholds. `DEGRADED` can still arrive from a child (§6.4), so a group with `f == k` can still report `DEGRADED` when a child group does. The two mechanisms are independent and remain distinguishable through `degraded_children` (§6.4).

#### ALL — fail-closed

```
n == 0                    → DOWN
∃ DOWN                    → DOWN
∃ UNKNOWN                 → UNKNOWN
u + g == n                → UP         → §6.4 tolerance pass
```

Every enabled member is required. There is no separate `DEGRADED` row, and there must not be one: once `DOWN` and `UNKNOWN` are excluded, `u + g == n` holds for every remaining input, so an `otherwise` row is unreachable. A group that is neither all-available nor all-known is already `DOWN`, `UNKNOWN`, or `UP`. `ALL` produces `DEGRADED` only through the §6.4 tolerance pass, which is why the quorum row is marked as passing there.

#### ANY — every child available

```
n == 0                    → DOWN
u + g == n                → UP         → §6.4 tolerance pass
u + g >= f                → DEGRADED
u + g + x >= f            → UNKNOWN
otherwise                 → DOWN
```

`ANY` is `UP` only when **every** enabled child is available, and `DEGRADED` children count as available (§6.3). The policy's own table never turns a degraded child into a healthy one: lost redundancy is reported after the table by the §6.4 tolerance pass, whose default for `ANY` is `0`. A failover pool with one of three backends serving therefore reports `DEGRADED` rather than perfection at the default floor. Raising the floor cannot make identical children look healthier: an available count at or above the floor is `DEGRADED`, and one below it is `DOWN`, never `UP`.

The table has no collapsed branch. `degraded_floor` decides how many DOWN/UNKNOWN children the group can absorb: an available count at or above `f` is `DEGRADED`; when only the UNKNOWN children counted reach `f`, the group is `UNKNOWN`; otherwise it is `DOWN`. A floor at or above `n` simply makes the `DEGRADED` row unreachable for that input. `ANY` is not `QUORUM(k = n)` in row order: over `[UP, UNKNOWN]` at the default floor, `ANY` is `DEGRADED` (`u + g >= f`) while `QUORUM(k = 2)` is `UNKNOWN` (`u + g < k` but `u + g + x >= k`).

The `DEGRADED` row is ordered before the `UNKNOWN` row deliberately. A `DEGRADED` child is serving (§6.4), so the group is not unavailable, and the verdict does not depend on how the unknown resolves: one `DEGRADED` plus one `UNKNOWN` is `DEGRADED` whether the unknown turns out `UP` or `DOWN`. Returning `UNKNOWN` there would report the group as undecided when it is not — it is the §6.3 contradiction of using `UNKNOWN` for a settled verdict.

`ANY` does not report `DOWN` while any child is `DEGRADED` and the available count reaches the floor, because a degraded child is still serving.

The difference between `ANY` and `QUORUM(k = 1)` is deliberate: `QUORUM(k = 1)` asks only whether anything is available, while `ANY` additionally reports lost redundancy, through its tolerance default. Both follow from the table above and neither is a bug to be reconciled away.

#### QUORUM — quorum `k`, floor `f`

```
n == 0                    → DOWN
u + g >= k                → UP         → §6.4 tolerance pass
u + g + x >= k            → UNKNOWN
u + g >= f                → DEGRADED
u + g + x >= f            → UNKNOWN
otherwise                 → DOWN
```

`f` defaults to `1`. With `f == k` the last two rows are unreachable and the policy is binary.

Every `DOWN` this produces is provable: `DOWN` requires `u + g + x < f`, so promoting every unknown child to healthy still leaves the group below the floor and still `DOWN` (§6.7.2).

#### WEIGHTED — quorum `T`, floor `F`, per-child weights `w`

```
n == 0                                    → DOWN
Σw(UP) + Σw(DEGRADED) >= T                → UP         → §6.4 tolerance pass
Σw(UP) + Σw(DEGRADED) + Σw(UNKNOWN) >= T  → UNKNOWN
Σw(UP) + Σw(DEGRADED) >= F                → DEGRADED
Σw(UP) + Σw(DEGRADED) + Σw(UNKNOWN) >= F  → UNKNOWN
otherwise                                 → DOWN
```

`F` defaults to `1`. Weights are positive integers; `F` and `T` are weight sums and must satisfy `1 ≤ F ≤ T`. Both are validated against the configured child weights at load (§4.3).

For child weights `wᵢ` and available set `A` (healthy or degraded children), quorum holds when:

```
Σ_{i ∈ A} wᵢ >= T
```

`T` must be configured explicitly and validated against the configured child weights.

#### The empty group

All four tables begin with `n == 0 → DOWN`. A group with no enabled children cannot be reached through configuration validation, because a group with no enabled children is a structural error (§4.3). The row exists because the evaluator must be total over its inputs and §14.1 tests every input combination, and because the four policies would otherwise disagree: without it, `ALL` reports `UP` on an empty group while `ANY` and `QUORUM` report `DOWN`.

`DOWN` is the correct defensive answer — a group that asserts nothing available is not asserting availability — but it is not a *provable* `DOWN` in the §6.7.2 sense, because there is nothing to prove against. Invariant 2 is therefore scoped to `n ≥ 1`, and the `n == 0` row is asserted separately as a totality property of the evaluator.

#### Thresholds are absolute, never percentages

`k`, `T`, `f` and `F` are absolute counts and weights. Percentages must not be accepted.

Any percentage threshold implies a denominator, and every denominator choice — total configured, enabled, or currently known — changes meaning when a member is disabled. Under a percentage rule, disabling two of three failing members turns `1/3 up` into `1/1 up`, and the group silently recovers from `DOWN` to `UP` because an administrator disabled monitors. Absolute thresholds keep the requirement fixed, which is what §6.6 requires. The floor is absolute for the same reason: a percentage floor would shift under the operator's feet as members are disabled, which is precisely when the group's health is already changing.

### 6.3 Unknown, stale, and execution-error semantics

Unknown is not synonymous with down. The evaluator classifies each child as one of:

- **Known healthy:** `UP`, or `DEGRADED` where the parent's tolerance permits it (§6.4). `DEGRADED` children count as available for the parent's thresholds in every policy.
- **Known unavailable:** `DOWN`.
- **Indeterminate:** `UNKNOWN` — never checked, or aged past `max_age`.
- **Excluded:** disabled or removed; contributes nothing.

The five cases the v0.1 draft enumerated in its §6.3 reduce to three rules:

| Case | Resolution |
|---|---|
| Never completed a check | `UNKNOWN` |
| Latest result older than `max_age` | `UNKNOWN` |
| Missed heartbeat deadline (push monitor) | `DOWN` (cause `deadline`) |
| Disabled or removed | `EXCLUDED` |
| Configuration or execution error | `DOWN` (§5.4.3) |
| Recovering, below recovery threshold | Previous state held — invisible to groups |

A group is `UNKNOWN` only when the verdict is genuinely undecided. A group must never remain `UNKNOWN` indefinitely for reasons other than unresolved children, and unresolved children are always themselves bounded by `max_age`. There is no group-level timeout and no blocking.

### 6.4 Degraded propagation

`DEGRADED` arrives from two independent places.

**Within a group**, the policy itself produces it, in the band between the degraded floor and the quorum threshold (§6.2.1): for `ANY`, the band `f <= available < n`, or the equivalent band in `QUORUM` and `WEIGHTED`. `ANY`'s all-available row (`available == n`) is handled by the tolerance pass below.

**Across a boundary**, a parent decides how much of its children's degradation to absorb. This is `tolerate_degraded`.

```
evaluate the policy normally, with DEGRADED children counted as satisfying thresholds
if degraded_children > tolerate_degraded and result == UP:
    result = DEGRADED
```

`tolerate_degraded` is a count of children. It is monotone: it can only lower `UP` to `DEGRADED`. It never produces `UNKNOWN` or `DOWN`, so it cannot manufacture a verdict. For `ALL`, `QUORUM` and `WEIGHTED`, omitting it means unlimited — the default, in which a `DEGRADED` child counts as fully satisfied. `ANY` is the exception: an omitted `tolerate_degraded` behaves as `0`, because `ANY`'s policy row is "every enabled child is available" and this pass is what reports its children's lost redundancy (§6.2). An explicit value is honoured for every policy.

`tolerate_degraded: 0` is the strict setting.

**The floor and the tolerance are independent.** `degraded_floor` (§6.2.1) decides how the group evaluates its own children; `tolerate_degraded` decides how it absorbs its children's degradation. For `QUORUM` and `WEIGHTED`, setting the floor equal to the quorum threshold removes the `DEGRADED` band produced by the group's own policy, but it does not prevent a `DEGRADED` child from pulling the group to `DEGRADED` here. An operator who wants one of those policies to emit only `UP` and `DOWN` must set both: the floor at the quorum threshold, and a generous `tolerate_degraded`. For `ANY`, the floor produces the band while `f <= available < n`; at `f == n` that band is empty and the policy row is `UP` when every enabled child is available. The tolerance pass then separately lowers that `UP` when `degraded_children` exceeds the budget. The two verdicts stay distinguishable: tolerance can only lower `UP`, and it never suppresses a `DEGRADED` the floor produced.

Worked example — a site whose database is one of three replicas:

```
db-cluster : ANY over [db-a, db-b, db-c], one UP, two DOWN
              degraded_floor 1 (default) → DEGRADED   ← available count reaches the floor
              degraded_floor 2           → DOWN      ← one live replica is below the floor

web-stack  : ALL over [api, db-cluster]
              tolerate_degraded: 0  → DEGRADED     ← strict
              tolerate_degraded: 2  → UP           ← default (unlimited)
```

The two settings say different things and neither is inferred. `db-cluster` at floor `1` is serving and says so. `db-cluster` at floor `2` will not be called available on one replica. `web-stack` at `tolerate_degraded: 0` refuses to call the whole site healthy while a child is degraded, whatever the child decided for itself. Add a `DEGRADED` replica to `db-cluster` (`[UP, DEGRADED, DOWN]`, two available of three): the floor's own band reports `DEGRADED` at floors `1` and `2` and `DOWN` at floor `3`, and no tolerance value changes that, because the tolerance pass only lowers `UP`. Degradation is absorbed only when every enabled child is available (`[UP, DEGRADED]`), where the policy row is `UP` and `tolerate_degraded: 1` absorbs the one degraded child.

The floor default is permissive because most operators would rather absorb a degraded backend than receive a second alert for the same underlying incident. `ANY`'s tolerance default is the one deliberate exception: an unlimited default would hide lost redundancy entirely, so the group reports its children's degradation and lets the operator raise `tolerate_degraded` to absorb it. Every setting is one line of YAML away and is visible in the API afterwards (§6.4).

`DEGRADED` children always count as *available*. A degraded child can never, on its own, make a parent `DOWN`. Only `DOWN` children can.

The API always reports `degraded_children` and whether the tolerance was exceeded, regardless of the configured value. Tolerance is a presentation allowance, not a mechanism for hiding information.

### 6.5 Evaluation is pure

The group state evaluator must be a pure, deterministic function of the resolved child states and the group's own configuration. It must not access SQLite, the clock, the network, the scheduler, or HTTP handlers; it must not block, retry, or wait.

This is what makes `UNKNOWN` bounded. Because `max_age` bounds how long any child can be `UNKNOWN`, and because the evaluator is total over its inputs, a group's `UNKNOWN` is always resolved within `max_age` of the last good observation — without the evaluator ever observing time.

### 6.6 Transition history

The system must record transitions of evaluated groups, not only transitions of leaf monitors. This ensures historical group availability remains queryable after detailed check results are deleted.

Monitors and groups share **one** transition table. Two tables would leave the SSE stream (§10.3) without a single monotonic event ID across both resource kinds, which is the one property `Last-Event-ID` depends on.

```
transitions(
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    resource_kind      TEXT    NOT NULL,   -- 'monitor' | 'group'
    resource_id        TEXT    NOT NULL,
    from_state         TEXT,
    to_state           TEXT    NOT NULL,
    at                 TEXT    NOT NULL,   -- RFC 3339, UTC
    config_generation  INTEGER NOT NULL,
    cause              TEXT    NOT NULL    -- check | staleness | deadline | reload
)
```

`AUTOINCREMENT` is required, not incidental. A bare SQLite rowid is `MAX(rowid) + 1`, so it restarts from `1` once retention empties the table and then reissues IDs that clients have already seen. `Last-Event-ID` replay would silently skip or duplicate events. The event ID is `transitions.id` (§8.1, §10.3); there is no second counter anywhere in the system.

The `cause` column is what makes a stale transition attributable. A monitor that went `UNKNOWN` without a check has `cause = 'staleness'` (§5.4.4); a monitor that went `UNKNOWN` because it was never checked has `cause = 'check'` at the first result, or no row at all before it. A `push` monitor that went `DOWN` because its heartbeat `deadline` passed has `cause = 'deadline'` (§5.4.4), written by the same staleness pass. A group whose verdict changes during a reload's immediate re-evaluation is recorded with `cause = 'reload'`; that row is a group evaluation, not a monitor observation (§5.4.4).

**`config_generation` is a single global counter**, incremented once when a configuration is applied and any monitor or group changed in a way that could alter evaluation or history — the same comparison §5.1 defines as "essential check semantics". It is not per-group. Grouping history by `config_generation` (§8.3) requires one global axis; per-group counters would not be comparable across groups.

When a group policy or membership changes, historical group states are **not** recomputed. The distinction between "what was observed" and "what the current configuration would have produced" is preserved by recording observed state with the configuration generation that produced it. Historical rows are never rewritten. Counterfactual re-evaluation — reconstructing what historical state would have been under a different policy — is not implemented (§17).

### 6.7 Invariants

Asserted directly in the unit test suite:

1. The evaluator is pure: same inputs, same output, no I/O.
2. For `n ≥ 1`, every `DOWN` is **provable** — no assignment of `UNKNOWN` children to healthy would have produced a non-`DOWN` result. For `ALL` this holds vacuously, because `ALL` never emits `DOWN` while any child is `UNKNOWN`; the test must assert that vacuity explicitly rather than passing it unnoticed. For `n == 0` the `DOWN` row is asserted separately, as evaluator totality rather than provability (§6.2).
3. A `DEGRADED` child never causes a parent `DOWN`.
4. A parent is never `UNKNOWN` when `DOWN` is provable.
5. `UNKNOWN` never silently resolves to `UP`.
6. `tolerate_degraded` only lowers `UP` to `DEGRADED`; it never produces `UNKNOWN` or `DOWN`.
7. Every policy is total over the five child classifications — no input combination is undefined, including `n == 0`.
8. A group configured with `degraded_floor` equal to its quorum threshold never emits `DEGRADED` from its own policy.
9. A shared resource with multiple parents is evaluated identically for each of them.

---

## 7. Scheduling and concurrency

The scheduler must support independent intervals and timeouts per monitor.

Requirements:

- Checks must not overlap unintentionally for the same monitor.
- Slow checks must not indefinitely delay unrelated checks.
- Concurrent execution must be bounded, separately for all checks and for the subset that spawns child processes (§3.1).
- Missed intervals must not cause unbounded catch-up queues. A monitor has at most one pending execution; a missed interval is skipped, not queued, and the check runs once at the next available slot.
- A check that becomes due while an execution slot is saturated runs late, not twice. The delay must be observable, not silently absorbed.
- Scheduler delays and skipped executions must be observable through `/api/v1/state` and through logs. The snapshot exposes `next_check_at` and, for a monitor whose last execution started later than that, a scheduler lag figure.
- Check results must be associated with execution timestamps and durations.
- Retries must be bounded and must not accidentally multiply the configured monitoring load.

The initial release may use a single-process scheduler and does not require distributed scheduling or a message broker.

---

## 8. SQLite storage and retention

### 8.1 Data categories

The database should store:

- Current monitor and group state.
- Recent detailed check results.
- Durable state-transition events, shared with the SSE event stream.
- Closed state intervals per resource.
- Incident lifecycle records.
- Notification jobs and delivery attempts.
- Historical rollups, where enabled.
- Schema and migration metadata.
- A configuration generation counter.
- Rich metadata extracted from checks, where configured.

The effective configuration remains in node-local files. The database stores runtime and historical state, not a competing authoritative configuration.

**One transition log, one event ID.** Monitor and group transitions share the `transitions` table defined in §6.6, keyed by `resource_kind`. Its `id` column is `INTEGER PRIMARY KEY AUTOINCREMENT` and is the SSE event ID. There is no separate event sequence counter and no second transitions table: a second mechanism is a second thing that can be non-monotonic, and §10.3 depends on this one being monotonic across restarts, reloads and retention.

**State intervals.** `state_intervals(resource_kind, resource_id, state, start_at, end_at, config_generation)` holds one row per observed state period, closed on transition. Availability is computed by summing closed intervals (§8.3), not by counting result rows. This structure is what makes §8.3 implementable and is required, not optional.

A transition row and the interval row it closes are written **in the same transaction**. Writing them separately leaves a window in which the transition log claims a change the interval table does not reflect, which corrupts availability for exactly the period an operator is investigating.

**Event stream.** SSE events are the same rows as `transitions`, and the SSE event ID is `transitions.id`. One durable log, one retention story, replay for free (§10.3). Events are published only after their transaction commits (§10.3).

### 8.2 Tiered retention

**Hot history**

High-resolution check results, including status, latency, timestamps, and bounded diagnostics.

**Warm history**

Aggregated results, such as uptime duration, failure counts, and latency statistics over defined time buckets.

**Cold history**

Durable transition events, incident records, and selected diagnostic summaries.

Proposed initial defaults:

- Full-resolution results: 7 days.
- Reduced-resolution history: until 90 days.
- Transition and incident history: retained indefinitely by default, subject to disk limits, operator policy, and configured cold history database size limits and retention rules.
- Expired silences are deleted 30 days after they expire. `retention.silences` sets that period; `0` keeps them indefinitely.

**Transitions are the durable source of truth; intervals are derived from them.** `state_intervals` is an index over the transition log, not an independent record, and retention may prune it on the same schedule as full-resolution results. An availability query must therefore be able to answer correctly from `transitions` alone, by reconstructing interval boundaries from consecutive rows; the interval table is an optimisation, never the only copy. A rebuild procedure must exist and be tested, because it is the recovery path when the table is lost or a schema migration changes its shape.

Retention periods must be configurable. The initial implementation may simplify warm history by retaining detailed results for a configurable period and transitioning directly to durable events before implementing full rollups.

### 8.3 Availability calculations

Availability is based on observed states and their time intervals, not merely the proportion of successful check rows.

The system must account for:

- Time between observations.
- Missing and stale observations.
- State transition timestamps.
- Monitor creation and deletion.
- Policy and membership changes.
- Unknown periods.

Uptime reports must not imply exact knowledge of failure times between checks.

**Unknown periods are excluded from both numerator and denominator.** An interval during which the resource was `UNKNOWN` contributes neither uptime nor downtime. It is not silently counted as available, and it is not silently counted as an outage.

### 8.3.1 Coverage and resolution

**Every availability figure carries two qualifiers, and neither is optional.**

| Qualifier | Definition | Answers |
|---|---|---|
| `coverage` | Fraction of the queried window covered by known, non-`UNKNOWN` observations | How much of the window do we have evidence for? |
| `max_observation_gap` | The longest interval between consecutive observations in the window | What is the shortest outage we could have detected? |

```
api            (interval 30s, max_age 2m)    30d: 99.98% up · coverage 100.0%  · max gap 30s      · 86 400 observations
nightly-backup (interval 24h, max_age 48h)  30d: 99.60% up · coverage  96.7%  · max gap 24h      ·     30 observations
```

**Coverage alone is not sufficient, and the reason is specific.** `max_age` has no upper bound (§5.4.4), so an operator who probes daily may legitimately set `max_age: 48h`. That resource is then never `UNKNOWN`, its coverage is high, and nothing in the coverage figure indicates that it was checked thirty times in thirty days while `api` was checked eighty-six thousand times. Coverage measures *staleness*, which is a configuration choice; resolution measures *cadence*, which is what actually determines how much false confidence a percentage can carry. A report that shows only the first has failed at the problem it was introduced to solve.

`max_observation_gap` is the honest statement of what the number means: **an outage beginning and ending between two consecutive observations is not detectable by this resource.** For `nightly-backup` the 99.60% is computed from thirty observations spread over twenty-nine days, and no outage shorter than a day appears in it at all. That is a fact about the check, not an error in the arithmetic, and it is the operator's deliberate choice of resolution.

Both figures are returned by the history and availability query paths, stored per resource per window, and displayed next to every availability percentage (§12.1, §12.2). A response carrying an availability percentage without both qualifiers is not conformant.

The denominator of every availability figure is the covered time, and the response must return it (§8.1) so a client can verify the arithmetic rather than trust it.

### 8.4 Database maintenance

- Use prepared statements and appropriate indexes.
- Batch writes where practical.
- Bound cleanup work: deletes run in chunked transactions so cleanup is safe to rerun after interruption.
- Prevent history queries from loading unbounded datasets.
- Make retention safe to rerun after interruption.
- Document backup and restore procedures.
- Test schema migrations and interrupted upgrades.

SQLite WAL mode is used. The design must account for SQLite's single-writer behaviour: writes are funnelled through a single batching writer goroutine, and history queries run on separate read connections.

**Backup.** With WAL enabled, copying the database file alone produces a corrupt backup. Backups must use `VACUUM INTO` or the online backup API. The documented procedure must state this explicitly, and `risu` must expose it (§19.4).

---

## 9. Incidents and notifications

### 9.1 Incident lifecycle

An incident represents a monitored failure period or a group-level availability event.

The system should support:

- Incident creation when configured state-transition rules are met.
- Recovery recording.
- Incident duration.
- Acknowledgement.
- Alert suppression or silencing where authorized.
- Deduplication of repeated notifications for an ongoing incident.

Whether child-level failures and group-level degradation create separate incidents must be configurable.

**Silence invariants.** Silence suppresses delivery only:

```
silence  → skips notification delivery              ✓
         → incident is still created and recorded   ✓
         → monitor and group state are unchanged     ✓
```

Silence must never become a maintenance mode. If silence could prevent an incident from being recorded, it could hide a `DOWN`, which contradicts §5.4.3 and §18.5. The operator's remedy for a broken check is to remove the monitor (§5.4.5), not to silence the alert.

An optional `class` field distinguishes incident causes — `config_error` versus `target_unreachable`, derived from `result_class` (§5.4.3) — so notification templates can route differently. State is `DOWN` either way.

### 9.2 Notification providers

The MVP supports:

- Templated HTTP webhooks.
- Executable notification scripts.

Notification templates should expose a documented set of variables, including event type, resource ID, display name, previous state, new state, timestamp, incident ID, `result_class`, the transition cause (`check`, `staleness`, `deadline`, `reload`), and bounded diagnostics.

Templates must not expose secrets or arbitrary internal process state.

### 9.3 Delivery reliability

Notification jobs must be persisted before delivery attempts.

The dispatcher must support bounded retries, configurable retry delays, and recording of delivery outcomes. A failed notification must not block monitor scheduling.

The system must distinguish an incident being recorded from a notification successfully delivered.

**Notification storms.** Because execution errors are `DOWN` (§5.4.3), an environmental fault — a removed package, a container restart that drops `CAP_NET_RAW`, a bad `PATH` — can transition many monitors within one check interval. Incident deduplication (§9.1) is necessary but **not sufficient**: it bounds notifications to one per resource per incident, which for `N` affected monitors is still `N` notifications. That is deduplication working correctly, and it is not storm control.

Three mechanisms bound a correlated storm, and all three are required:

| Mechanism | Bound | Notes |
|---|---|---|
| **Coalescing window** | Notifications are queued, not dispatched, on transition. A short window (`notification.coalesce_window`, default 10s) absorbs every transition that follows, and one notification is dispatched per destination, incident and event type per window | Handles the common case, where `N` monitors fail within one interval. Cheap, and does not delay the incident record |
| **Per-destination rate limit** | No destination is attempted more than `notification.rate_limit` times per window; a failed attempt counts against the budget | Last line of defence; makes the bound independent of `N` |
| **Roll-up** | A `DOWN` parent group opens one group-level incident that covers its children, and child notifications are suppressed for resources inside a rolled-up incident | Configurable per group; relies on the hierarchical structure already present (§6.1) |

Coalescing delays delivery, never recording. Incidents, transitions and interval rows are written immediately; only dispatch is deferred. This preserves §9.1's silence invariants — a deferred notification is still a notification, and silence still suppresses delivery only.

Within a tick, delivery is bounded to four destinations concurrently (`dispatcherWorkers = 4`, a constant, not a configuration key), and one destination's jobs stay serialized so their order is preserved. A tick waits for its dispatch to finish before the next tick starts. A retry's `retry_delay` is therefore a lower bound, not a schedule: the next attempt also waits for the tick and for the destination's worker, so it can start later than the delay.

One absolute send deadline is read when an attempt is charged. The same instant bounds the provider call and seeds the fallback retry time, so a slow pre-send step consumes the allowance instead of extending it. An outcome write that never lands therefore cannot retry a send that may still be running: the job is not due again before `send deadline + retry_delay`.

The attempt ledger is the rate-limit evidence: one immutable row per real attempt, written in the same transaction that checks the budget. A migration from a database that predates the ledger seeds it from delivered jobs, counting the positive per-second difference between delivered rows and existing ledger rows, so an upgrade neither resets the window nor counts one delivery twice.

Silence is read when the delivery is decided, not when the job was queued. Overlapping silences are allowed; the one with the greatest `until_at` is selected, so a newer short silence cannot hide an older longer one. The clock is read again after the lookup. If the chosen silence has expired by then, the lookup is repeated once at the fresh instant, and a second expired answer counts as no silence rather than suppressing the job. A silence suppresses delivery only; the incident and the job record stay.

`result_class` (§5.4.3) is what lets an operator distinguish a configuration storm from a real outage: an incident class of `config_error` across many resources points at the node, not at the targets, and §9.1's routing can page differently for it. Rate limits are keyed on `result_class` so that a genuine target outage is never throttled away by a burst of configuration noise.

### 9.4 Notification triggers

Notifications should be driven by meaningful state transitions and configured incident rules, not by every failed check.

The initial implementation should support configurable failure thresholds, recovery behavior, and suppression of repeated notifications for the same incident.

---

## 10. REST API and SSE

### 10.1 API principles

The API is a read interface for the dashboard and a narrow operational interface for explicitly supported actions. It is not the authoritative configuration editor.

The API must use versioned routes, consistent error responses, bounded pagination, stable identifiers, and timestamps in UTC using RFC 3339.

The API is read-first, with a small set of explicitly authorized operational writes: push ingest (`GET/POST /api/v1/push/{id}`), incident acknowledgement (`POST /api/v1/incidents/{id}/acknowledge`), and silence create/delete (`POST /api/v1/alerts/silence`, `DELETE /api/v1/alerts/silences/{id}`). The acknowledgement and silence routes are authenticated as a principal and gated by `incident.acknowledge` and `alert.silence` respectively (§11.3). The push route is authenticated by the monitor's push token, not by a principal: the token is taken from the `Authorization: Bearer` header when present, else the POST JSON `auth` field, else the `auth` query parameter, and is compared in constant time. Wrong or missing token: 401. Unknown, disabled or non-push monitor: 404. Other methods: 405. An ineligible id answers 404 before the token is examined; a request that reaches a valid push monitor but is otherwise malformed answers 400. A report body is bounded to 8 KiB and, when present, must be a single JSON object: malformed or non-object JSON is 400, and the body is read only for POST. A state value that is present but is neither `up` nor `down`, case-insensitively, is 400 — including an empty value. Extras are recorded only for the keys named by `push.extract`, at most 32 keys, each value at most 1 KiB. No other route writes. A push monitor accepts up to 10 reports in a burst and then 2 reports per `interval`. A report above that rate is not an observation and answers 429 with a `Retry-After` header.

### 10.2 Initial endpoints

| Method | Endpoint | Purpose |
|---|---|---|
| GET | `/api/v1/status` | Anonymous public status view; `404` when `access.public_status` is false |
| GET | `/api/v1/state` | Authorized current-state snapshot |
| GET | `/api/v1/events` | SSE event stream |
| GET | `/api/v1/monitors` | Authorized monitor listing |
| GET | `/api/v1/monitors/{id}` | Monitor status and metadata |
| GET | `/api/v1/groups` | Authorized group listing |
| GET | `/api/v1/groups/{id}` | Group status and permitted children |
| GET | `/api/v1/history` | Bounded historical query |
| GET | `/api/v1/incidents` | Authorized incident listing |
| GET | `/api/v1/incidents/{id}` | Incident details |
| POST | `/api/v1/incidents/{id}/acknowledge` | Optional acknowledgement action |
| POST | `/api/v1/alerts/silence` | Optional scoped silence action |
| GET | `/api/v1/alerts/silences` | Silence listing |
| DELETE | `/api/v1/alerts/silences/{id}` | Silence removal |
| GET | `/api/v1/warnings` | Validation warnings, including suppressed |
| GET/POST | `/api/v1/push/{id}` | Heartbeat ingest, authenticated by the monitor's push token rather than a principal |

The final route structure may differ. The requirements are the API behavior and security boundaries, not the exact naming above.

Configuration mutation endpoints and general-purpose command execution endpoints are excluded from the MVP.

The snapshot must expose, per monitor: `type`, state, `result_class`, `last_check_at`, `next_check_at`, `interval_ms`, `max_age_ms`, `latency_ms`, a bounded error string, and a scheduler lag figure where the last execution started later than `next_check_at` implied (§7). A push monitor exposes `interval_ms` and `max_age_ms`, a null `next_check_at` and a `latency_ms` of `0`, because no probe runs. `next_check_at` is what lets the panel distinguish "checked 20 seconds ago" from "due 40 seconds ago and still not run" (§12.2). Per group: state, policy, `tolerate_degraded`, `degraded_floor`, `degraded_children`, and `config_generation`. The `probe` object names the probe, always carries the panel's overdue grace (`overdue_grace_ms`), and carries the configured external origin (`risu.public_url`) when one is set, so the panel can show a push ingest URL that an external caller can reach behind a proxy. The public URL is presentation only; the grace is presentation only too.

### 10.3 SSE requirements

- Each transition event has a stable, monotonically ordered event ID within the probe's event stream. The ID is `transitions.id`, which is `INTEGER PRIMARY KEY AUTOINCREMENT` and therefore monotonic across restarts, reloads and retention (§6.6).
- **Events are published only after their transaction commits.** A WAL writer that emits on insert can publish a transition from a transaction that later rolls back, and the client is then told about a state change that never happened. Notification to SSE subscribers is driven by commit, not by insert.
- The client can resume using `Last-Event-ID`.
- The server supports replay from the durable transition log while it is retained.
- If replay is impossible, the client is instructed to fetch a fresh snapshot.
- Events are filtered by authorization.
- The stream carries transitions by default. A client can opt in to live check results with `include=results`.
- A result frame carries `monitor_id`, `at`, `state`, `result_class`, `latency_ms`, `error` and `next_check_at`. It has no event ID, is never replayed, and does not affect `Last-Event-ID`. A lost result is repaired by the next snapshot and must not force a resync. Results are filtered by authorization, and a `status-only` principal never receives them.
- Connections are cleaned up on disconnect and periodically checked for revocation.
- Heartbeats keep idle connections alive through common proxies.

The frontend must treat snapshots as authoritative and SSE as the mechanism for subsequent updates.

Sharing one log between SSE and history (§8.1) means replay retention is exactly transition retention, and there is no third buffer to manage.

### 10.4 Network exposure

The probe should support binding to loopback and explicitly configured network interfaces.

Deployment documentation must cover reverse proxies, TLS, private networking, CORS, authentication, and exposure of administrative endpoints.

CORS is not an authentication mechanism.

### CORS

`risu.cors_origins` is an optional, reloadable allowlist of exact browser origins — `scheme://host[:port]`, normalized, with no wildcards and no path. It is empty by default, and an empty list emits no CORS headers.

For an allowlisted `Origin`, the daemon echoes that origin in `Access-Control-Allow-Origin` and adds `Vary: Origin`; an origin that is not allowlisted receives no `Access-Control-Allow-Origin`, so the browser blocks the response. `Vary: Origin` is set on every API response because the headers depend on the request origin. An `OPTIONS` request under `/api/` is answered 204 without authentication; for an allowlisted origin it advertises `Access-Control-Allow-Methods: GET, POST, DELETE, OPTIONS`, `Access-Control-Allow-Headers: Authorization, Content-Type` and `Access-Control-Max-Age: 600`. A non-allowlisted origin still receives the 204, with no CORS headers. The daemon never sends `*` and never enables credentials mode: authentication is a bearer header, not a cookie.

CORS is a transport permission, not an authorization boundary. It grants no access and relaxes neither authentication nor authorization: every request still passes the bearer-token and permission checks of §11.

---

## 11. Authentication and RBAC

### 11.1 Design

Authorization combines a role's permitted actions with explicit resource grants. A user may only perform actions that are permitted by their role and applicable to the requested resource.

The system must not rely on frontend filtering as a security boundary.

### 11.2 Initial roles

**Admin**

Full access to probe resources and administrative actions, including access-control management.

**Operator**

Read access to authorized resources, with explicitly granted incident acknowledgement, alert silencing, or other supported operational actions.

**Viewer**

Read-only access to authorized monitor status, group status, history, and incidents.

**Status-only**

Restricted access to the public-facing status representation of explicitly granted monitors or groups. No administrative or diagnostic access.

Roles are permission presets, not resource scopes.

### 11.3 Permission model

Representative permissions include:

| Permission | MVP? | Used by |
|---|---|---|
| `monitor.read` | yes | `GET /monitors`, snapshots, `risu get` |
| `monitor.history.read` | yes | `GET /history`, availability queries |
| `group.read` | yes | `GET /groups`, tree traversal |
| `warnings.read` | yes | `GET /warnings` |
| `incident.read` | yes | `GET /incidents`, incident detail |
| `incident.acknowledge` | yes | `POST /incidents/{id}/acknowledge` |
| `alert.silence` | yes | `POST /alerts/silence`, `risu silence` |
| `monitor.manage` | reserved | No endpoint in the MVP (§4.1, §17) |
| `group.manage` | reserved | No endpoint in the MVP |
| `access.manage` | reserved | No endpoint in the MVP (§11.5) |
| `probe.configure` | reserved | No endpoint in the MVP (§4.1) |

The four reserved permissions name capabilities the MVP deliberately excludes, and listing them is a statement of intent rather than a description of the system. They must not be checkable against any route, and no built-in role may hold them; a reserved permission resolving to a handler is a defect.

The MVP may implement only the permissions needed by the built-in roles, but the internal authorization model must use explicit capability checks rather than scattered role-name comparisons. The authorization interface must be defined before the API handlers are written, so that enforcement is a wiring concern rather than a retrofit (§16).

### 11.4 Resource grants

Initial grant types:

- **Group grant:** applies to the group and its descendants.
- **Direct resource grant:** applies to one monitor or group.

Permissions inherit downward, never upward. Access to a monitor does not grant access to its parent, siblings, or unrelated resources.

A resource the caller is not authorized for must not be enumerated or identified: not in listings, not in counts that reveal existence, not in error messages, and not through SSE events (§13).

A group-level status may reveal that additional dependencies exist, but must not expose their identities, names, URLs, diagnostics, or metadata. The group response includes a count of withheld children but never their identity.

### 11.5 Authentication

The architecture should support an initial local authentication mechanism and scoped API credentials. Additional authentication providers may be added later without changing the authorization model.

Credentials are defined in node-local configuration, consistent with §4.1. There is no credential-creation API in the MVP, so there is no creation response to redact. Secrets may be referenced from protected files or environment variables; resolved secret values are never returned by any API, never written to ordinary logs, and are redacted by `risu config show`.

Requirements:

- Secrets and token values are not returned by any endpoint.
- Credentials can be revoked by editing configuration and reloading.
- Tokens are restricted to explicit scopes.
- Administrative access requires explicit permission.
- Authentication and authorization failures are handled consistently.
- Public anonymous access, if enabled, uses a dedicated read-only status representation.

### 11.6 Authorization enforcement

Every API request must be authorized, including:

- Snapshots and individual resource lookups.
- Historical queries and incident details.
- Group traversal and membership queries.
- SSE event delivery and replay.
- Operational actions.
- Any future configuration endpoints.

Authorization must be rechecked for long-lived SSE connections. Revoked permissions must not remain effective indefinitely on already-established connections.

### 11.7 Configuration ownership

Access-control configuration is managed through node-local files in the initial release. A full web-based user, role, and policy editor is out of scope.

Uptime groups and authorization groups must remain separate concepts.

---

## 12. Static panel

The panel is a static build with no server-side component, and it has two hosting modes:

- **Embedded (default).** `risud` serves the same build from its own origin. API requests are same-origin under `/api/v1`, so no CORS configuration is required.
- **Remotely hosted.** The same build may be served by a separate static host, for example GitHub Pages. The panel then talks to a `risud` named at runtime by a server URL entered on the sign-in screen, and the daemon must allowlist that panel's origin in `risu.cors_origins` (§10). The bearer token stays client-side in `sessionStorage`; the server URL is kept in `localStorage`.

Security headers belong to the panel document, not the API. The daemon sets a `Content-Security-Policy` (including `frame-ancestors 'none'`), `X-Frame-Options: DENY` and `Referrer-Policy: no-referrer` on the panel's HTML shell, its SPA fallback and its static assets, and `X-Content-Type-Options: nosniff` on each served file. Responses under `/api/v1` are API responses and do not carry these headers; framing and referrer protection apply to the HTML document, which is where a clickjacking or referrer leak could matter. A remotely hosted panel is served by another host and receives these headers only if that host sets them.

### 12.1 Primary views

**Service tree**

- Nested groups and monitors.
- Resources with more than one parent are marked as shared, and rendered once per parent with an indication of the additional parents visible to the user (§6.1). A shared dependency must never be displayed as if it were a separate instance.
- Current state and degraded availability.
- Expand/collapse controls.
- Clear indication of reduced redundancy, including when a parent is absorbing a child's `DEGRADED` state via `tolerate_degraded`, and when the parent itself is below its quorum but above its degraded floor (§6.2.1).
- Search and filtering over resources visible to the user.

**Service details**

- Current state.
- Last check and latency.
- A latency plot over the recent check results. A check with no latency measurement has no point in the plot.
- Recent check history.
- `result_class` and bounded diagnostic when not `ok`.
- Rich metadata (`metadata`) when the record carries any (§5.5), bounded to 8 KiB; the group and public projections never include it.
- Incident timeline.
- Historical uptime, displayed together with both `coverage` and `max_observation_gap` (§8.3.1). Either qualifier alone is insufficient and the view must show both.

**Group details**

- Evaluation policy.
- Current aggregate state.
- Quorum threshold and degraded floor, and which one the current state was decided by.
- Child availability, subject to permissions.
- `tolerate_degraded`, `degraded_children`, and `config_generation`.
- Group-level incidents and historical availability.

**Public status view**

- Explicitly published resources only. A resource is published by setting `published: true` (§5.1); the default is `false`, so nothing is public until an operator says so.
- No internal URLs, sensitive diagnostics, credentials, or administrative metadata.
- No access to management operations.

### 12.2 Design principles

- Clean, compact, information-dense interface.
- Neutral visual styling with clear status indicators.
- No unnecessary animation or heavy frontend dependencies.
- Efficient rendering for large resource trees.
- Incremental updates from SSE rather than full-page polling.
- Explicit handling of stale data and disconnected probes: `UNKNOWN` renders as a distinct neutral state, never as success and never as failure, and `coverage` and `max_observation_gap` are displayed alongside every availability figure (§8.3.1). A monitor whose `next_check_at` has passed is shown as overdue rather than as recently checked (§7); the panel may apply a configured grace (`risu.overdue_grace`) before flagging it.
- Single-probe in the MVP (§17), with the client-side store structured so a second probe can be added without restructuring.

---

## 13. Security requirements

The security model assumes that administrators can edit configuration and execute trusted scripts on the node.

The system must nevertheless protect against accidental exposure and unauthorized API use.

Requirements:

- No unauthenticated administrative API by default.
- Explicit configuration of network exposure.
- Request and response size limits.
- Authentication and authorization on all protected endpoints.
- Secret redaction in logs and API responses, limited to values the configuration knows about (§5.3).
- Safe handling of HTTP redirects and user-configured destinations.
- Protection against server-side request forgery: every outbound connection the daemon makes, and every external-process lookup, resolves and validates the target address first — at dial time for TCP, TLS and HTTP, and as a pinned numeric address for DNS and ICMP. DNS and ICMP resolve and validate the configured server or target first and invoke `dig` or `ping` only with the pinned numeric address; when resolution fails the external tool is not run and the check is `unreachable` (or `timeout` when the bound expired) — a resolution failure is never a `config_error`. Connections are direct, with no environment proxy. A configured egress address is family-matched to the target, and a bind failure is a `config_error`. Loopback, RFC1918, CGNAT, link-local, ULA, unspecified addresses and the other IANA special-purpose ranges that are not globally reachable are denied by default, and `allow_private: true` opts a monitor or webhook destination in. Script monitors and script notification destinations are trusted administrator code and are out of scope.
- Bounded subprocess execution and output capture.
- No shell interpolation of untrusted configuration values.
- Restricted public status representations.
- No leakage of unauthorized resources through IDs, events, error messages, or history.
- CORS is a transport permission, never an authorization boundary; a preflight discloses only the header policy, never data or credentials.
- Documented permissions required by ICMP and other host-dependent checks; ICMP uses `ping` and requires no elevated privilege (§5.2).

Script checks and notification scripts are privileged integration points. Their configuration and filesystem permissions must be treated accordingly.

`risu probe` executes configured checks. It must therefore be treated as a privileged operation and is documented alongside script checks.

---

## 14. Testing requirements

The implementation must provide an injectable clock. Scheduler, staleness, retention, and threshold tests depend on it, and retrofitting one after Phase 4 is substantially more expensive than defining it in Phase 1.

### 14.1 Unit tests

- Every group policy across healthy, degraded, unknown, and stale child states, from the tables in §6.2 directly, at each policy's default floor and at `floor == quorum threshold`.
- The `n == 0` row of all four policies, asserted as evaluator totality (§6.2).
- All nine §6.7 invariants, including that invariant 2 holds vacuously for `ALL` and that a shared resource evaluates identically for each of its parents.
- `tolerate_degraded` in both directions: absorbing and strict, across all four policies.
- `degraded_floor` independence: for `QUORUM` and `WEIGHTED`, a floor at the quorum threshold removes the group's own `DEGRADED` but does not suppress a `DEGRADED` child via `tolerate_degraded`; for `ANY`, the floor produces `DEGRADED` while `f <= available < n`, at `f == n` the policy row is `UP` for an all-available group and the tolerance pass separately reports a degraded child, and a tolerance never suppresses the floor's own `DEGRADED` (§6.4).
- Nested group evaluation, including `DEGRADED` propagation through multiple levels.
- Weighted thresholds and quorum boundaries, at `F = 1`, `F = T`, and an interior value.
- Failure and recovery thresholds, including their defaults and bounds, that hysteresis is invisible to group evaluation, and that the first check after `UNKNOWN` consumes no counter.
- Staleness boundaries at exactly `max_age`.
- Monotonic-clock ageing: a wall-clock step forwards or backwards changes no monitor state (§5.4.4).
- Boot behaviour: a resource stale while the daemon was stopped is `UNKNOWN` in the first snapshot (§5.4.4).
- Execution errors producing `DOWN` (§5.4.3), including every row of the script exit-code contract and every row of the ICMP classification table, with an ICMP permission failure carrying the same exit code as an unreachable target (§5.2).
- Incident lifecycle and notification deduplication.
- Retention boundaries, including that availability is correct when `state_intervals` has been pruned and rebuilt from `transitions` (§8.2).
- Availability calculations, including `UNKNOWN` exclusion, coverage computation, and `max_observation_gap` computation (§8.3.1).
- Authorization inheritance and explicit grants.
- Configuration validation, warning classification, and reload behaviour.

### 14.2 Integration tests

- SQLite persistence and restart recovery, including that a resource stale across the restart is `UNKNOWN` on the first snapshot.
- Schema migration and backup/restore, including that a WAL backup taken via `VACUUM INTO` restores cleanly.
- SSE replay and snapshot recovery.
- Event ID monotonicity across restart **and across a retention cycle that empties the transitions table** (§6.6).
- No SSE event is published for a transaction that rolls back (§10.3).
- Notification retries.
- Script timeouts and process cleanup.
- Configuration reload during active checks.
- RBAC filtering across all API endpoints.
- Access revocation during an active SSE connection.
- A handler registered without an authorization check is rejected by the deny-by-default implementation (§16 Phase 0), asserted from Phase 1 onward so the check cannot be omitted and discovered later.
- `risu config validate` producing identical results to daemon startup validation, because it shares the loader.
- `risu probe` writing nothing to the database and constructing no notifier.
- Silence suppressing delivery without suppressing incident creation or state.

### 14.3 Resource tests

Test the daemon under a 100 MB memory limit with approximately 100 monitors running every 30 seconds, and against the ~2 million row baseline in §3.1.

Also test:

- Many simultaneous timeouts.
- Large but bounded responses.
- Slow scripts.
- High-frequency state transitions.
- Database cleanup.
- 50 concurrent SSE clients.
- Restart after an abrupt termination.
- A mass execution-error event — every script path broken at once — asserting that notifications are bounded by **destination and coalescing window, not by the number of affected monitors** (§9.3). A test asserting "one notification per resource" is asserting deduplication, not storm control, and would pass while the storm remained unbounded.

Resource benchmarks must record the test environment and workload, and must report daemon RSS and peak cgroup memory separately (§3.1).

---

## 15. MVP acceptance criteria

The MVP is considered complete when:

1. A standalone probe can run without a frontend process or external database service.
2. Configuration can be loaded, validated, and reloaded safely from local files.
3. HTTP, TCP, ICMP, and script monitors work with bounded execution.
4. Script health is determined by the documented exit-code contract.
5. Nested `ALL`, `ANY`, `WEIGHTED`, and `QUORUM` groups evaluate deterministically and totally, including at `degraded_floor` equal to the quorum threshold.
6. Unknown, stale, and execution-error states follow §5.4 and are never silently treated as healthy.
7. `DEGRADED` is produced by group evaluation only, and both `tolerate_degraded` and `degraded_floor` are configurable per group.
8. Monitor and group transitions are recorded in one table, with their configuration generation, and the SSE event ID is monotonic across restarts and retention.
9. Availability is computed from state intervals, excludes `UNKNOWN` periods, and reports both `coverage` and `max_observation_gap`.
10. Detailed check history is retained according to policy and deleted safely.
11. A static panel can retrieve a snapshot, display historical data, and receive live SSE updates.
12. Webhook and script notifications can be delivered with persistent retry handling.
13. Viewer and status-only users can access only their authorized resources.
14. Administrative APIs are not exposed without authentication.
15. The probe continues checking and notifying when the panel is unavailable.
16. `risu config validate` reports configuration problems without starting a daemon or touching the database.
17. `risu probe` executes live checks, reports the resolved tree, and provably neither writes state nor dispatches notifications.
18. Resource tests establish whether the 100 MB target is realistic for the specified workload.

---

## 16. Implementation phases

### Phase 0 — Contracts

Package layout, injectable clock, configuration loader and validator, `internal/eval` as a pure package with the §6.2 tables and the §6.2/§6.7 evaluator tests written first, and the full SQLite schema and migrations including the unified `transitions` table with `config_generation` (§6.6).

The authorization interface (§11.3) is defined here as an interface plus a **deny-by-default implementation**, not a permissive one. A permissive stub cannot fail, so every handler written during Phases 1–5 compiles and passes its own tests while being unauthorized; the missing check surfaces only in Phase 6, as a retrofit across a handler layer that has since grown. A deny-by-default stub fails closed on any handler that has not explicitly declared its required permission, which turns "did I remember to authorize this" into a test failure at the moment the handler is written. Phases 1–5 opt in explicitly per route, and Phase 6 replaces the implementation without changing a single handler.

The evaluator tests are the Phase 0 deliverable, not all of §14.1. Incident lifecycle (§14.1) and authorization inheritance (§14.1) cannot be written in Phase 0 because those subsystems do not exist until Phases 4 and 6.

### Phase 1 — Vertical slice

One HTTP monitor, one `ALL` group, the snapshot endpoint, and the state machine end to end: config load, check execution, state transition, group evaluation, persistence, snapshot. Both monitor and group transitions are written to the unified `transitions` table, and `state_intervals` rows are closed in the same transaction (§8.1), because the log is shared and retrofitting a second resource kind into it later is a data migration. No authentication, no notifications. This proves the architecture before breadth is added.

### Phase 2 — Monitor breadth and concurrency

TCP, ICMP, and script monitors, bounded concurrency and a separate subprocess cap, scheduler observability, failure and recovery thresholds, staleness including the monotonic-clock rule, and `risu probe`.

### Phase 3 — API, SSE, and panel

History queries with interval-based availability, coverage and `max_observation_gap`, SSE with replay from the transition log, the service tree, and uptime charts. The incident timeline is not in this phase; incidents do not exist until Phase 4.

### Phase 4 — Incidents and notifications

Incident lifecycle, persistent webhook and script delivery, retries, deduplication, coalescing, per-destination rate limits, acknowledgement, silence, and the incident timeline view deferred from Phase 3.

### Phase 5 — Group policy breadth

`QUORUM` and `WEIGHTED`, `degraded_floor`, `tolerate_degraded`, nested degradation propagation, and the remaining §14.1 matrix. The evaluator is pure and already tested from Phase 0, so this phase completes the matrix rather than establishing it. Durable group history is not new work here: the schema landed in Phase 0 and group transitions are written from Phase 1.

### Phase 6 — Access control

Authentication, built-in roles, resource-scoped grants, endpoint filtering, and read-only public status views. The interface is fixed in Phase 0, so this phase swaps the deny-by-default implementation for the real one; no handler changes.

### Phase 7 — Retention and operational hardening

Rollups, `state_intervals` rebuild procedure, resource benchmarks, backup and restore, packaging, and deployment documentation.

**Ordering note.** The authorization interface and the pure evaluator are defined first and implemented last, because retrofitting either onto existing handlers or a working state machine is a rewrite. The transition table is the exception: it is shared by SSE, history and group history from Phase 0, because three consumers of one log cannot each define their own schema in whichever phase they appear. Security is not Phase 1 work, but the boundary it depends on is — and that boundary fails closed.

---

## 17. Future extensions

The following are deliberately excluded from the MVP:

- Multiple probes reporting into one logical monitoring deployment.
- Cross-probe availability aggregation and regional quorum.
- Custom role and permission editors.
- Additional authentication providers.
- More notification integrations. (users who need them can implement them as scripts or webhooks)
- Advanced historical reporting and configurable rollup tiers.
- Distributed scheduling and centralized coordination.
- Optional limited monitor-management actions through the panel. This is why `monitor.manage`, `group.manage`, `access.manage` and `probe.configure` are reserved and checkable against nothing (§11.3).
- Per-monitor reclassification of script exit codes by `result_class`. The MVP classifies by how the process terminated (§5.3); an operator needing finer routing expresses it in the script.
- Counterfactual re-evaluation of history under a different group policy (§6.6).
- Structured output from script monitors, which would let a script report historical state and fill gaps between sparse probes (§8.3.1). This is not the same as rich metadata, which is reporting the current state.
- Triggering a live probe through the running daemon over the API, as a remote form of `risu probe`.
- **Outbound liveness signalling.** The probe watches its targets but nothing watches the probe: if `risud` dies, its host suspends, or the network partitions, no notification is sent, because the thing that would send it is the thing that is broken. The MVP documents the pattern rather than implementing it — an external cron or uptime service polls `risuc summary` on the probe from outside, and alerts when the poll fails or the probe does not answer. This is the dead-man's-switch arrangement, and it is the one alert path that does not depend on the monitored system. The deferred dead-man's-switch is superseded for monitors whose state is reported by external senders (push monitors); detecting a failed `risud` itself remains deferred.

---

## 18. Core design principles

1. **The probe is authoritative.** The panel is a client, not the monitoring backend.
2. **Local files are the administrative interface.** The web panel does not need to reproduce the full configuration system.
3. **Use existing Unix tools.** Custom scripts are the escape hatch for checks that do not justify a native implementation.
4. **Availability is composable.** Group policies are explicit, deterministic, and independently testable.
5. **Unknown is a real state.** Missing information must not silently become success or failure.
6. **Fail loud.** An execution error is reported as `DOWN`, not hidden as `UNKNOWN` (§5.4.3).
7. **History is tiered.** Detailed observations are temporary; transitions and incident records are durable.
8. **Authorization follows resources.** Roles define capabilities, and grants define where those capabilities apply.
9. **Security is enforced by the daemon.** Frontend filtering is only presentation.
10. **The deployment stays small.** No mandatory external database, message broker, or frontend runtime.
11. **Verifiable offline.** Configuration and live checks can be proven working without starting the daemon or sending a notification.
12. **Distributed complexity is postponed.** A single independent probe is the first complete implementation.
13. **Every number carries its confidence.** An availability figure is reported together with what resolution produced it (§8.3.1). A bare percentage is a claim the probe cannot support.

---

## 19. Command-line interface

Three executables: `risud`, `risu`, `risuc` (§0). The full reference, including flags, exit codes, and examples, is in `docs/development/cli.md`.

### 19.1 `risud` — the daemon

```
risud [-config PATH] [-listen ADDR] [-data DIR] [-log-level LEVEL] [-check] [-version]
```

`risud` is flag-driven and accepts `SIGHUP` to reload configuration (§4.2). `-check` loads and validates configuration, prints diagnostics, and exits without binding a port or opening the database for writing — a daemon-side equivalent of `risu config validate`, useful in packaging and pre-deploy hooks.

Expected to be used in conjunction with systemd or another process supervisor.

### 19.2 `risu config validate`

```
risu config validate [--config PATH] [--strict] [--format text|json]
```

Parses, resolves, and validates the full configuration without starting a daemon, opening the database, or making any network request. It reports errors, warnings, and suppressed warnings, each with a file location where one is known, and exits non-zero if any error is present. Under `--strict`, warnings are also treated as errors.

**It must execute the same loader and validator as `risud` startup.** A separate validation path would drift and be worthless; the two share `internal/config` by construction.

### 19.3 `risu probe` — live probe without side effects

```
risu probe [--config PATH] [--only GLOB] [--timeout D] [--concurrency N]
           [--no-groups] [--format text|json]
```

Executes every configured monitor check exactly once, concurrently and bounded, using real timeouts, and prints the result per monitor plus the resolved group tree evaluated from those results. This is the command an operator runs to confirm that a freshly deployed probe actually works.

Push monitors have no check and are not probed (§5.2). A bulk run skips them; a `--only` pattern that matches only push monitors is a usage error (exit `2`) that names the monitor and its ingest endpoint. In a probe run's group evaluation a push monitor has no result, so it counts as unobserved and contributes `UNKNOWN`.

Guarantees, enforced structurally rather than by a runtime flag:

- **The notification subsystem is never constructed.** A probe run cannot dispatch a notification under any circumstance.
- **The database is not opened.** No row is read or written; no state transition is recorded; failure and recovery counters are not consumed.
- **Hysteresis and staleness do not apply.** Group evaluation in a probe run uses raw check results only. The output answers "what would the tree look like right now if every monitor had just run", not "what is the current recorded state". The output labels it as a probe result.
- **No daemon is contacted and none is required.** The command runs entirely offline against local configuration and may run concurrently with a live `risud` on the same node.

Exit code is `0` when every probed monitor is `UP` (monitors are never `DEGRADED`; §5.4.1), `1` when any probed monitor is `DOWN`, and `2` on configuration or usage error, so it is usable as a deployment gate or a cron health report.

### 19.4 `risu` — operator actions

Configuration inspection (`config show`, with secrets redacted; `config path`), status and history queries, incident acknowledgement, and silence management. No command writes configuration; files remain authoritative (§4.1).

`risu backup` performs a WAL-safe backup using `VACUUM INTO` (§8.4).

### 19.5 `risuc` — minimal read-only client

One-shot status queries for scripts, CI, status bars, and cron, with stable `--format json` output. It contains no administrative command.

Because `risuc` needs only a `status-only` credential and no special daemon support, it is the intended building block for the external liveness check described in §17: cron on a separate host polls `risuc summary` and alerts when the probe stops answering. `risuc` is a client: it needs a reachable daemon and a token, and an unresolved URL or a rejected credential exits `3`. `risuc` reading `0 DOWN` proves only that the probe is alive and reports what it believes; the absence of an answer is the signal that matters.

---

## 20. Companion documents

| Document | Contents |
|---|---|
| `docs/README.md` | Documentation map: the five document groups, entry points by goal and a field lookup |
| `docs/development/cli.md` | Full CLI reference: commands, flags, exit codes, worked examples |
| `docs/development/decisions.md` | Rationale for the resolved design decisions, including §5.4 and §6 |
| `docs/deployment.md` | Operator guide: install, systemd, TLS proxy, grants, retention sizing and the dead-man's switch |
| `docs/development/benchmarks.md` | Measured §14.3 resource evidence: storage, engine and notification cost, RSS and cgroup peak |
| `docs/onboarding.md` | Guided first run: install, first configuration, tokens, startup, hosted panel and smoke checks |
| `docs/development/architecture.md` | System overview: components, data flow, transitions, reload, security, panel and operations |
| `docs/monitor.md` | Monitor reference: every monitor type and key with its default, assertions, result classes and scheduling impact. Per-topic pages in `docs/monitor/` |
| `docs/config.md` | Configuration reference: every key with its default, bounds and reload behavior. Per-topic pages in `docs/config/` |
| `docs/api.md` | HTTP API reference: routes, permissions, projections, limits, errors and worked examples. Per-topic pages in `docs/api/` |

---

## Appendix A — Change log from v0.1

| Change | Section |
|---|---|
| Resolved `UNKNOWN` semantics to two triggers: never checked, or stale | §5.4.2, §6.3 |
| Resolved staleness as a configurable `max_age` with a default and warnings | §5.4.4, §4.3 |
| Resolved `DEGRADED` as group-only, with an inherent `ANY` band and `tolerate_degraded` | §5.4.1, §6.2, §6.4 |
| Resolved execution errors to `DOWN`, with `result_class` retained as a diagnostic | §5.4.3 |
| Added normative policy evaluation tables and invariants | §6.2, §6.7 |
| Rejected percentage thresholds in favour of absolute `k` and weights | §6.2 |
| Added coverage reporting to availability | §8.3 |
| Resolved group history via `config_generation` rather than counterfactual re-evaluation | §6.6 |
| Chose a pure-Go SQLite driver | §2.3 |
| Resolved the credential-creation contradiction: file-defined credentials, no creation API | §11.5 |
| Resolved the single-probe ambiguity: single-probe in the MVP | §12.2, §17 |
| Added warning identifiers and suppression | §4.3 |
| Added `risu`, `risud`, `risuc` | §0, §19 |
| Added `risu config validate` and `risu probe` | §19.2, §19.3 |
| Added state intervals and a shared SSE/transition log | §8.1, §10.3 |
| Reordered phases around a vertical slice and an early authorization interface | §16 |
| Added `degraded_floor` as a second, independent threshold below quorum | §6.2.1, §6.4 |
| Deleted the unreachable `otherwise → DEGRADED` row from `ALL`; DEGRADED arrives only via §6.4 | §6.2 |
| Corrected `ANY`: `UP` only when every child is `UP`, and a `DEGRADED` child is ordered before an `UNKNOWN` one | §6.2 |
| Added the `n == 0` row to all four policies and scoped §6.7.2 to `n ≥ 1` | §6.2, §6.7 |
| Added `max_observation_gap` alongside coverage; coverage alone does not expose resolution | §8.3.1 |
| Merged `group_transitions` into one `transitions` table with `AUTOINCREMENT`, removed the second event counter, and required interval rows in the same transaction | §6.6, §8.1, §10.3 |
| Made `config_generation` a single global counter with a stated increment rule | §6.6 |
| Resolved staleness on boot, on a monotonic clock, as an incident-opening transition that bypasses hysteresis on recovery | §5.4.4, §3.2 |
| Added the staleness pass to the §2.2 data flow as the only no-check writer | §2.2, §5.4.6 |
| Defined defaults and bounds for `failure_threshold` and `recovery_threshold` | §5.4.2 |
| Defined the ICMP exit-code/stderr contract and the `ping` dialect requirement | §5.2 |
| Defined `result_class` for unexpected script exit codes | §5.3 |
| Added `exec.missing_dependency` and `icmp.unknown_ping_dialect` warnings; a missing executable is no longer a structural error | §4.2, §4.3 |
| Replaced deduplication-only storm handling with coalescing, per-destination rate limits, and roll-up | §9.3 |
| Allowed shared children: the hierarchy is a DAG, and "no root" is no longer an error | §6.1, §4.3 |
| Split the resource target into daemon RSS and a subprocess budget with its own concurrency cap | §3.1 |
| Reserved `monitor.manage`, `group.manage`, `access.manage`, `probe.configure` against no route | §11.3 |
| Added the `published` flag and `next_check_at` | §5.1, §10.2 |
| Made Phase 0 authorization deny-by-default | §16 |
| Documented external liveness signalling as a pattern | §17, §19.5 |