---
version: 0.4.0-alpha.4
---

# uptime-risu — Architecture

This document is a system overview for a new contributor or operator. `docs/development/spec.md` is normative. If
this document and the spec disagree, the spec wins.

Docs map: [docs/README.md](../README.md).

## 1. Purpose and shape

uptime-risu is a single-node uptime monitor. One `risud` process owns all monitoring state. It loads
node-local YAML, runs probes and stores results in SQLite. It also evaluates nested groups, records
incidents, sends notifications, and serves a REST API with an SSE stream. The static panel is embedded
in the same binary. `risu` and `risuc` are clients. They read configuration offline or call a running
daemon over HTTP.

The shape is deliberately small:

- One SQLite writer, a separate read-only pool, and one transition log. Its `id` is the only event ID.
- One loader for the daemon, the CLI and reload, and one pure group evaluator.
- One binary for the daemon and the panel. Node is not needed at run time.

## 2. Component map

```mermaid
flowchart LR
  subgraph Input
    CFG["configuration loader<br/>internal/config"]
    CLIS["risud, risu, risuc<br/>internal/cli"]
  end
  subgraph Runtime
    ENG["engine<br/>scheduler and apply"]
    EVAL["eval<br/>pure group policy"]
    STALE["stale<br/>expiry pass"]
    ST["store<br/>single writer"]
    BUS["bus<br/>post-commit publish"]
    NTF["notify<br/>incidents and delivery"]
    API["api<br/>REST and SSE"]
    AZ["authz<br/>deny-by-default router"]
    MAINT["maintenance<br/>rollups and retention"]
  end
  MUX["daemon handler<br/>internal/cli"]
  PANEL["panel<br/>embedded static build"]

  CFG --> ENG
  CLIS --> CFG
  ENG --> EVAL
  ENG --> ST
  ST --> ENG
  ENG --> BUS
  STALE --> ENG
  MAINT --> ST
  ENG --> NTF
  NTF --> ST
  BUS --> API
  API --> AZ
  MUX --> API
  MUX --> PANEL
```

`internal/engine` owns the scheduler, state machine, group pass, push ingest and reload. `internal/eval`
is pure. `internal/stale` is the runtime expiry pass, and staleness is the only writer of expiry
transitions. Reload can also write transitions through its group pass. `internal/store` holds one
batching writer and a read pool. `internal/notify` turns committed transitions into jobs.

The store never publishes. The API never writes monitor or group state directly. The panel never decides
access.

## 3. Data flow

```mermaid
sequenceDiagram
  participant S as Scheduler
  participant E as Engine
  participant DB as SQLite store
  participant B as Bus
  participant N as Notify manager
  participant D as Dispatcher
  participant P as Panel or SSE client

  S->>E: start a due probe
  E->>DB: RecordCheck (result row)
  E->>E: state.Step and hysteresis
  E->>DB: ApplyTransition (transition and interval, one transaction)
  DB-->>E: transitions.id
  E->>B: Publish committed event
  B-->>P: SSE event
  E->>E: reevaluate ancestors, child before parent
  E->>N: RecordTransition after the group pass
  N->>DB: open or resolve incident, queue jobs
  D->>DB: claim due jobs
  D->>D: silence, roll-up, coalesce, rate limit
  D-->>D: webhook or script delivery
```

1. The scheduler admits a probe at its due time and records that start instant.
2. `RecordCheck` writes the observation row. It changes no state.
3. The engine steps the monitor state machine. Thresholds gate state changes.
4. `ApplyTransition` writes the transition and the matching interval rows in one
   transaction. It returns the new `transitions.id`.
5. Only after the commit, the engine publishes a bus event with that ID.
6. The engine reevaluates every ancestor group, child before parent. A group
   transition is committed and published in the same pass.
7. The transition sink opens or resolves incidents and queues jobs, after the group pass, so a parent
   incident exists before a child job.
8. The dispatcher applies silence, roll-up, coalescing and rate limits, then delivers.

### Why publish after commit

The bus cannot roll an event back. If the engine published on insert, a later rollback can tell every
SSE client about a state change that never happened. Publishing after commit keeps the stream, the
snapshot and the transition log consistent. It also makes `Last-Event-ID` replay exact.

A slow subscriber does not block the writer. The bus drops the newest event for a full subscriber. The
drop counter makes the API send `resync`, and the client refetches the snapshot.

## 4. State, transitions and time

All state changes for monitors and groups share one table. Each row carries `transitions.id`, the
resource kind and ID, the previous and new state, the transition time (`at`, which is the observation
time for check and expiry transitions and the reload time for a reload transition), the configuration
generation and the cause. The normative schema is in [`docs/development/spec.md`](spec.md) §6.6.

`AUTOINCREMENT` is required. A plain rowid can be reused after retention empties the table, and a reused ID breaks
replay. The ID is never allocated anywhere else. History and SSE read the same rows, and incidents use the same
transitions.

The transition and its interval rows are one transaction. A reader can never see a transition that the
interval table does not reflect. Retention can remove old rows, but it records a replay floor. A cursor
below that floor receives `resync`, not a silent gap.

### Monotonic clock

The daemon keeps two time axes. Wall time is UTC and is used for stored timestamps, reporting and
retention. Monotonic time is in-process and is the only input to an age decision. An age decision is
elapsed time from the observation, not a subtraction of two wall timestamps. A clock step cannot make a
fresh observation stale or a stale observation fresh. Boot is the one exception: a persisted
observation has no monotonic reading, so boot aging uses its stored wall time once.

### `next_check_at`

`next_check_at` is the next scheduled start instant. The scheduler sets it to `start + interval` when a
probe starts, not when it finishes. A late monitor skips the missed interval instead of building a
queue. The value is null for a push monitor and for a monitor with no schedule. The snapshot also
carries scheduler lag, so "not due yet" and "due and not running" are separate.

### Push monitors

A push monitor has no active probe. It receives heartbeats at `GET|POST /api/v1/push/{id}`. `interval` is
the expected cadence and `max_age` is a deadline, not an uncertainty window. A missing heartbeat past
the deadline writes `DOWN` with cause `deadline`. The staleness pass does this on its sweep, and boot
aging does it for a deadline that passed while the daemon was stopped. Expiry fires only on a state
change.

A reported `down` is `assertion_failed`. Extras from `push.extract` are metadata, never state. A push
monitor is never scheduled, so its `next_check_at` is null.

## 5. Configuration and reload

### One loader

`config.Load` is the only loader. `risud`, the `risu config` commands, `risu probe` and the reload supervisor all call it. This is
decision D19. A pre-deploy validation and a running daemon cannot disagree about what the file means.

`Load` returns a resolved configuration or diagnostics. Resolution applies defaults, resolves
references, computes durations and builds the ID indexes. A structural failure returns no
configuration. An environmental failure, such as a missing script executable or a missing `dig`
binary, is a warning. The configuration still loads, and the monitor fails at run time with `config_error`.

### Fingerprints and generations

The resolved configuration has two fingerprints.

- The semantic fingerprint covers everything that can change evaluation or history. It includes
  monitors, groups, policy, thresholds, membership and rich metadata.
- The presentation fingerprint adds displayed fields: `risu.name`, each monitor `name`, and the
  `published` flags.

Access, notifications, retention, suppressed warnings and the rest of the `risu` block are outside both
fingerprints. Each has its own swap path. A change there still applies, but it does not move `config_generation`.

`config_generation` is one global counter. It moves once when an applied reload changes the semantic fingerprint. The
new generation and semantic fingerprint are persisted together before the runtime swaps. A store failure
leaves the old runtime fully intact. A restart under a semantically changed configuration moves the
counter once and runs the same group pass, so a group whose verdict changed while the daemon was stopped
is recorded with cause `reload`.

### Reload path

SIGHUP opens a 500 ms debounce window. A burst produces one load. The reload is serialized and never
partial.

```mermaid
flowchart TD
  H["SIGHUP"] --> D["Debounce 500 ms"]
  D --> L["config.Load"]
  L --> V{"Structural errors?"}
  V -- Yes --> R["Reject and keep last-known-good"]
  V -- No --> N{"Restart-only field changed?"}
  N -- Yes --> R
  N -- No --> F{"Semantic fingerprint changed?"}
  F -- Yes --> G["Bump generation, persist, swap, run group pass"]
  F -- No --> P{"Presentation changed?"}
  P -- Yes --> Q["Swap presentation, keep generation"]
  P -- No --> Z["Adopt warnings, change nothing else"]
```

The runtime applies a reload in a fixed order. It installs the new notification manager as the sink and
stops the old dispatcher without its final drain, so the new one owns the queue. It calls
`Engine.Reconfigure`, which persists the generation, swaps the graph and preserves unchanged IDs. It
rebuilds the authz resolver when access, semantic or presentation content changed, swaps the API
configuration and public-status flag, and starts the new dispatcher. If `Reconfigure` fails, the old
sink and dispatcher are restored.

### Restart-only and reloadable fields

`risu.listen`, `risu.concurrency`, `risu.script_concurrency`, `risu.networking.read_timeout` and `risu.networking.idle_timeout` are restart-only: each is read once at startup, because the HTTP server and the check pools are built once. `risu.data_dir` is not read by the daemon at all: it locates the database for `risu backup` and `risu db`, while `risud` chooses its own directory from `-data`, then `$RISU_DATA`, then the built-in `/var/lib/risu`. A reload that changes any of them is rejected; changing `risu.data_dir` only affects the next `risu backup` or `risu db` invocation.

Every other field is reloadable, including monitors, groups, `notifications:`, `access:`, `retention:`, `warnings:`, `risu.name` and `risu.cors_origins`.

`risu.cors_origins` is read on every request. Retention is read once per maintenance cycle. A token
rotation affects new requests. An open SSE stream is revalidated by credential name, so removal or a
permission change applies at the next heartbeat, but a rotated secret does not close the stream.

## 6. Security model

Authorization is deny by default. Every protected route registers through `authz.Router` and declares the
permissions it needs. A route with no declared permission cannot be registered. The request must pass
authentication before it reaches the router.

Two routes sit outside the router. `GET /api/v1/status` is the anonymous public status view, and it returns 404 when
public status is disabled. `GET|POST /api/v1/push/{id}` authenticates a monitor capability token, not a principal. Both are
registered on the outer mux, never in `register()`.

The API implements seven permissions: `monitor.read`, `monitor.history.read`, `group.read`, `incident.read`, `incident.acknowledge`, `alert.silence` and `warnings.read`. Four more are reserved: `monitor.manage`,
`group.manage`, `access.manage` and `probe.configure`. A reserved permission must never resolve to a route or a role. Registration panics if
it does.

Roles are permission presets, not resource scopes.

| Role | Permission preset | Resource scope |
|---|---|---|
| `admin` | All seven | Every resource, no grants needed |
| `operator` | All seven | Granted resources only |
| `viewer` | Five read permissions | Granted resources only |
| `status-only` | `monitor.read`, `group.read` | Granted and published resources only |

Grants supply the resource scope for non-admin roles. A `type: group` grant descends through the whole group DAG.
A `type: resource` grant covers exactly one monitor or group and does not descend. Access never travels upward.

A request for a resource outside the caller's scope returns 404, not 403. The response must not reveal
that the resource exists. Listings and SSE events drop unauthorized resources. A visible group reports
its visible children and a count of withheld children.

The public status view exposes only resources with `published: true`. It shows identity, name and state,
plus published children and a withheld count for groups. It excludes URLs, diagnostics and metadata.

A push token is a capability for one monitor. The daemon compares SHA-256 digests in constant time. An
unknown, disabled or non-push ID returns 404 before the token is examined, so a 401 means the ID exists
and the token is wrong. Tokens are at least 32 characters. They never appear in payloads, logs,
fingerprints or `risu config show`.

CORS is transport policy only. `risu.cors_origins` names exact browser origins that can read a
cross-origin response. It grants no access. Every protected API request still passes authentication and
authorization. Preflights bypass authentication, the public status route is anonymous, and push ingest
uses a capability token. An SSE connection revalidates its credential on every heartbeat, so revocation
takes effect within one heartbeat.

## 7. Panel

Vite builds the React panel into `panel/dist` before Go compiles the daemon.
`//go:embed all:dist` includes those files in `risud`. GitHub Releases also
carry the generated files as a standalone archive.

- **Embedded, the default.** `risud` serves the build from its own origin. API calls use the
  relative base `/api/v1`, so CORS is not needed.
- **Remote host.** The same build can run on a separate static host. The operator enters a daemon
  URL at sign-in. The URL is stored in `localStorage["risu.apiBase"]`. The bearer token stays in
  sessionStorage.

The stored URL is untrusted, so the client accepts only a bare HTTP or HTTPS origin and otherwise falls
back to the same-origin default.

The panel is not a security boundary. The server decides what a principal can see. A 401 shows the
public view. An `/api/` path never falls through to `index.html`, so a missing endpoint cannot become
an HTML 200.

## 8. Operational surfaces

### Commands

| Binary | Commands |
|---|---|
| `risud` | `-config`, `-listen`, `-data`, `-log-level`, `-check`, `-version` |
| `risu` | `config validate`, `config show`, `config path`, `probe`, `status`, `get`, `history`, `incidents`, `silence`, `backup`, `db rebuild-intervals`, `version` |
| `risuc` | `status`, `get`, `uptime`, `summary`, `watch` |

`risu config validate` and `risud -check` use the same loader. `--strict` turns warnings into a
non-zero exit code. `risu probe` runs checks without writing state and skips push monitors.

### HTTP surfaces

| Route | Purpose |
|---|---|
| `GET /api/v1/state` | Authorized current snapshot |
| `GET /api/v1/events` | SSE stream, resumable with `Last-Event-ID` |
| `GET /api/v1/monitors`, `GET /api/v1/monitors/{id}` | Authorized listing and detail |
| `GET /api/v1/groups`, `GET /api/v1/groups/{id}` | Authorized listing and detail |
| `GET /api/v1/history` | Bounded availability query |
| `GET /api/v1/incidents`, `GET /api/v1/incidents/{id}`, `POST /api/v1/incidents/{id}/acknowledge` | Incident read and action |
| `POST /api/v1/alerts/silence`, `GET /api/v1/alerts/silences`, `DELETE /api/v1/alerts/silences/{id}` | Silence management |
| `GET /api/v1/warnings` | Warning diagnostics of the applied configuration |
| `GET /api/v1/status` | Anonymous public status, when enabled |
| `GET\|POST /api/v1/push/{id}` | Heartbeat ingest, authenticated by the monitor's push token |

There is no separate health endpoint. Use `risuc summary` from a second host for an external liveness
check. A timeout or a missing answer is the signal.

### Backup and recovery

`risu backup --output PATH` uses `VACUUM INTO` on a read-only connection. It refuses to overwrite an
existing file and verifies `integrity_check`. A copy of `risu.db` alone in WAL mode can be corrupt. To
restore, stop the daemon, replace `risu.db`, and remove stale `-wal` and `-shm` files.
The idempotent `risu db rebuild-intervals` rebuilds `state_intervals` from the transition log.

### Retention and rollups

Maintenance runs in-process on its own goroutine. It catches warm rollups up to the last closed bucket,
then prunes expired rows. Every step is idempotent and chunked. A failure stops the cycle before pruning
and retries on the next tick. Open intervals are never deleted.

The default retention is 7 days for results and intervals, 90 days for rollups, and indefinite for
transitions and incidents. Cleanup runs hourly with one-hour rollup buckets. Pruning preserves a replay
floor, so an SSE client is told to resynchronize instead of seeing a silent gap.

## 9. Where to read more

The normative behavior is in [`docs/development/spec.md`](spec.md). Start with §2 for components and data flow,
§5.4 for the state model, and §6 for group policy. Then read §8 for storage and retention, and §9 to
§11 for incidents, the API and access control.

Companion documents:

- [`docs/development/cli.md`](cli.md) for commands, flags and exit codes.
- [`docs/deployment.md`](../deployment.md) for systemd, TLS, proxies and sizing.
- [`docs/development/decisions.md`](decisions.md) for the rationale behind the design.
- [`docs/development/benchmarks.md`](benchmarks.md) for measured resource evidence.
- [`docs/onboarding.md`](../onboarding.md) for the guided first run.

The test layout is the executable contract:

- [`internal/engine/engine_test.go`](../../internal/engine/engine_test.go) for the state machine.
- [`internal/store/write_test.go`](../../internal/store/write_test.go) for transition atomicity.
- [`internal/cli/push_daemon_test.go`](../../internal/cli/push_daemon_test.go) for the push path.
- [`internal/phase7verify/`](../../internal/phase7verify/) for independent verification.
