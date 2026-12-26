---
version: 0.4.0-alpha.2
date: 2026-10-17
status: Draft
spec: docs/development/spec.md
---

# uptime-risu — CLI reference

Normative requirements: `docs/development/spec.md` §19. This document is the detailed reference.

Docs map: [docs/README.md](../README.md).

## Contents

- [Executables](#executables)
- [Configuration discovery](#configuration-discovery)
- [Exit codes](#exit-codes)
- [Authentication and authorization](#authentication-and-authorization)
- [`risud`](#risud)
- [`risu config validate`](#risu-config-validate)
- [`risu probe`](#risu-probe)
- [`risu` — remaining commands](#risu--remaining-commands)
- [`risuc`](#risuc)
- [Connecting to a daemon](#connecting-to-a-daemon)

---

## Executables

| Executable | Purpose | Writes state? |
|---|---|---|
| `risud` | Probe daemon. Owns all monitoring state. | Yes — the only process that does |
| `risu` | Operator CLI. Validation, live probing, status, incident actions. | Only the explicit operational actions |
| `risuc` | Minimal read-only client. One-shot queries for scripts and CI. | Never |

`risu` and `risuc` share a command tree. `risuc` is the read-only subset: it contains no administrative command, and its output is contractually stable for machine consumption.

---

## Configuration discovery

Commands that read configuration resolve it in this order, first match wins:

1. `--config PATH`
2. `$RISU_CONFIG`
3. `$PWD/risu.yaml`, `$PWD/risu.yml`
4. `/etc/risu/risu.yaml`

Daemon state lives under `--data`, defaulting to `$RISU_DATA` then `/var/lib/risu`. `risu backup` and `risu db` additionally consult `risu.data_dir` when `--data` is omitted; the daemon itself selects its runtime directory from the flag, the environment, and the built-in default.

---

## Exit codes

Stable across all three executables.

| Code | Meaning |
|---|---|
| `0` | Success |
| `1` | Runtime failure — a check failed, or a resource is `DOWN` |
| `2` | Usage or configuration error |
| `3` | Authentication, authorization, or network error |

`risu config validate` and `risu probe` are the two commands intended for use as deployment gates and cron health reports, because their exit codes are unambiguous.

A daemon-querying command maps HTTP status to exit 3 and prints exactly one diagnostic line to stderr:

| Response | Diagnostic |
|---|---|
| 401 | `authentication required (--token, $RISU_TOKEN or client.toml)` |
| 403 | `forbidden: token lacks the required permission` |
| transport, timeout, malformed response | the transport error |

The response body is never printed: it is daemon-controlled text. See [Authentication and authorization](#authentication-and-authorization).

---

## Authentication and authorization

The API is bearer-token authenticated. A token's secret authenticates the caller; its `role` and `grants` decide what the caller may see and do. There is no user database and no password login.

### The `access:` block

All server-side credentials are declared under `access:`:

```yaml
access:
  # Anonymous GET /api/v1/status. Default false: the route is 404.
  public_status: false

  tokens:
    - name: alice                 # stable identity; unique
      role: admin                 # admin | operator | viewer | status-only
      token: a-long-random-secret-0123456789abcdef # one of the three secret sources

    - name: dashboard
      role: status-only
      token_file: /etc/risu/tokens/dashboard
      grants:
        - type: group             # the group and every descendant
          id: web

    - name: ci
      role: viewer
      token_env: RISU_CI_TOKEN
      grants:
        - type: resource          # exactly one monitor or group
          kind: monitor
          id: api
```

Each token declares **exactly one** secret source:

| Source | Behaviour |
|---|---|
| `token:` | Literal value. Leading or trailing whitespace is rejected. |
| `token_file:` | Read once at load; one trailing newline is removed. The path is not a secret. |
| `token_env:` | Read from the daemon's process environment at load and trimmed. The variable name is not a secret. |

A missing, unreadable, empty, or multiply-declared source is a structural error: the configuration is rejected. That is deliberate — a credential that could never authenticate must not look healthy.

### Roles

A role is a permission preset. It does not by itself decide which resources the caller can see; grants do.

| Role | Permissions | Resource scope |
|---|---|---|
| `admin` | All seven implemented permissions | Every monitor and group. Grants are forbidden. |
| `operator` | All seven implemented permissions | Granted resources only. At least one grant required. |
| `viewer` | Read monitors, history, groups, incidents and warnings | Granted resources only. At least one grant required. |
| `status-only` | Read monitor and group state | Granted resources only, and only resources marked `published`. At least one grant required. |

The seven implemented permissions are `monitor.read`, `monitor.history.read`, `group.read`, `incident.read`, `incident.acknowledge`, `alert.silence` and `warnings.read`.

### Grants

There are two grant types:

```yaml
grants:
  - type: group        # the named group and all of its descendants
    id: web
  - type: resource     # exactly the named resource, with no descent
    kind: monitor      # monitor | group
    id: api
```

A group grant must not set `kind`. A resource grant requires `kind` and `id`. An undeclared resource, a duplicate grant, a grant on an admin token, or a non-admin token with no grants is a structural error.

### Token rotation

Change the token's source and reload the daemon:

1. Replace the secret: write a new `token:` value, replace the contents of the `token_file:`, or update the environment variable.
2. Run `risu config validate`.
3. Send `SIGHUP` for a `token:` or `token_file:` change; restart the daemon to pick up a changed `token_env:` environment.

The new resolver is installed atomically and applies to the next request. `token_file:` is re-read on reload; `token_env:` is read from the running process's environment, so changing the unit's environment requires a restart. The daemon's reload is debounced (500 ms), and it rejects `risu.listen`, `risu.data_dir`, `risu.concurrency`, `risu.script_concurrency`, `risu.networking.read_timeout`, `risu.networking.idle_timeout` and `risu.networking.outbound_source_address` changes as restart-only.

Rotation does not evict an already-open SSE stream: the stream revalidates and refreshes its scope on each heartbeat (15 s), keyed by the credential name rather than the secret. A *removed* credential, or one whose role or grants no longer permit the route, closes the stream at the next heartbeat, and the reconnect receives 401/403.

### Client token resolution

`risu` and `risuc` resolve the daemon URL and token in this order, first match wins:

1. `--url URL` and `--token TOKEN`
2. `$RISU_URL` and `$RISU_TOKEN`
3. `~/.config/risu/client.toml`

A saved token is used only when the selected URL has the same scheme, host and
effective port as the URL in `client.toml`. An environment token is bound to
`RISU_URL` when set, or to the URL in `client.toml` when available. To
authenticate when overriding the configured origin, pass `--token` for that
origin.

A missing URL exits 3 with a diagnostic naming all three sources.

---

## `risud`

```
risud [flags]
```

| Flag | Default | Description |
|---|---|---|
| `-config PATH` | see above | Configuration file |
| `-listen ADDR` | `risu.listen` | Bind address |
| `-data DIR` | `/var/lib/risu` | Database and state directory |
| `-log-level LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `-check` | off | Validate configuration, print diagnostics, exit |
| `-version` | — | Print full version and build information, then exit |

`risud` is flag-driven and takes no subcommands. It reloads configuration on `SIGHUP`, debounced so a burst of writes triggers one load.

Under a service manager, `SIGHUP` must be configured as non-fatal. `systemd`:

```ini
ExecReload=/bin/kill -HUP $MAINPID
KillSignal=SIGTERM
```

`-check` loads and validates configuration, prints the same diagnostics as `risu config validate`, and exits. It binds no port and opens no database for writing. Use it in packaging and pre-deploy hooks.

```console
$ risud -check
risu: configuration /etc/risu/risu.yaml: 0 errors, 5 warnings, 1 warning suppressed
  warning  monitors[3] (nag): exec.missing_dependency (not found in PATH: /opt/risu/checks/nag.sh)
  warning  monitors[7] (icmp-edge): exec.missing_dependency (not found in PATH: ping)
  warning  groups[1] (db-cluster): quorum.no_redundancy_headroom
  warning  monitors[5] (nightly-backup): stale.long_unknown_window
  warning  monitors[6] (weekly-audit): stale.long_unknown_window [suppressed]
$ echo $?
0
```

A missing executable is a **warning, not an error**, and the exit code reflects that. It is an environmental fault, not a structural one: the configuration is well-formed and the rest of it is valid, so it applies and the affected monitor goes `DOWN` with `result_class: config_error` (§4.2, §5.4.3). Reporting it as an error would let one broken script path block a legitimate reload of every other monitor. Use `--strict` to make it fail a pre-deploy hook anyway.

---

## `risu config validate`

```
risu config validate [flags]
```

Parses, resolves, and validates the complete configuration. Starts no daemon, opens no database, makes no network request, and sends no notification.

| Flag | Description |
|---|---|
| `--config PATH` | Configuration file |
| `--strict` | Treat warnings as errors |
| `--format text\|json` | Output format (default `text`) |

Each diagnostic carries a stable identifier and, where known, a file location. Errors reject the configuration; warnings accept it and are recorded (§19 of the spec, §4.3).

**This command runs the same loader and validator as `risud` startup.** It shares `internal/config` by construction — there is no second validation path that could drift. A configuration that validates here is a configuration the daemon will accept, and vice versa.

```console
$ risu config validate
risu: 47 monitors, 9 groups, 3 notification routes
  error   groups[2] (edge): members: unknown member "edge-typo": no monitor or group declares that id. An unresolvable reference is a structural error (§4.3)
  error   groups[4] (quorum-a): quorum_threshold: quorum_threshold 5 is outside the valid range 1..3 for 3 enabled members (§4.2, §6.2)
  warning monitors[2] (slow): stale.max_age_below_runtime (max_age 30s is below interval 30s + timeout 10s, so a check can expire before it completes (§5.4.4))
  warning monitors[7] (icmp-edge): exec.missing_dependency (not found in PATH: ping)
  warning groups[0] (db-cluster): any.no_failover_headroom (an any group with a single enabled member has no failover: its degradation band is unreachable and it reports UP only when that member is UP (§6.2))
  warning monitors[11] (weekly-audit): stale.long_unknown_window (max_age 48h exceeds 24h: the monitor stays UNKNOWN for long expected windows, and an outage shorter than its interval is not detectable (§5.4.4, §8.3.1)) [suppressed]
$ echo $?
1
```

```console
$ risu config validate --strict
$ echo $?
1   # warnings now count
```

JSON output is stable and intended for CI:

```console
$ risu config validate --format json
{
  "valid": false,
  "counts": { "monitors": 47, "groups": 9, "routes": 3 },
  "errors": [
    {
      "id": "group.unknown_member",
      "path": "groups[2].members",
      "message": "unknown monitor \"edge-typo\"",
      "file": "/etc/risu/risu.yaml",
      "line": 42
    }
  ],
  "warnings": [
    { "id": "stale.max_age_below_runtime", "resource": "slow", "suppressed": false },
    { "id": "exec.missing_dependency", "resource": "icmp-edge", "suppressed": false },
    { "id": "stale.long_unknown_window", "resource": "weekly-audit", "suppressed": true }
  ]
}
```

An `errors` entry carries `id`, `path` and `message`, plus `file` and `line` (1-based) when the loader pinned the finding to a source location; both are omitted when it could not. A finding with no resolved configuration path — an unknown field, for example — has an empty `path`, so `file` and `line` are how CI distinguishes two such findings in different files. A `warnings` entry carries `id`, `resource` and `suppressed`.

`exec.missing_dependency` is a warning with a stable ID rather than an ad-hoc probe result, so it can be suppressed durably once the operator has decided the dependency is legitimately absent — a node that does not run ICMP checks at all, for instance.

Suppressed warnings are still reported, flagged. A warning an operator chose to accept stays visible to the next operator rather than disappearing silently.

---

## `risu probe`

```
risu probe [flags]
```

Executes every configured monitor check exactly once, concurrently and bounded, with real timeouts, then prints each result and the resolved group tree evaluated from those results. Push monitors have no check and are not probed (see below).

This is the command that confirms a freshly deployed probe actually works — before any daemon is started and before any notification could fire.

| Flag | Default | Description |
|---|---|---|
| `--config PATH` | see above | Configuration file |
| `--only GLOB` | all | Probe only monitors whose ID matches |
| `--timeout D` | monitor's own | Override every check timeout |
| `--concurrency N` | `risu.concurrency` | Maximum concurrent checks |
| `--no-groups` | off | Skip group evaluation |
| `--format text\|json` | `text` | Output format |

### Guarantees

- **No notifications are possible.** The notification subsystem is never constructed. This is enforced structurally in code — the notifier does not exist in a probe run — not by a runtime flag that could be bypassed.
- **No database access.** No row is read or written, no state transition is recorded, no failure or recovery counter is consumed.
- **No hysteresis, no staleness.** Group evaluation uses raw check results. The output answers *"what would the tree look like right now if every monitor had just run"*, not *"what is the currently recorded state"*. Output is labelled as a probe result so the two are never confused.
- **No daemon is contacted, and none is required.** The command runs entirely offline against local configuration, and may run concurrently with a live `risud` on the same node. It executes the same check scripts the daemon does, which is the point — but it cannot interfere with daemon state.

### Push monitors

A push monitor has no check: it reports its own state to
`GET/POST /api/v1/push/{id}` (§5.2). `risu probe` therefore skips push monitors.
A bulk run probes only the monitors that have checks, and an `--only` selection
that mixes push monitors with checks probes the ones that have checks and
succeeds. An `--only` pattern that matches a push monitor and nothing else is a
usage error (exit `2`) naming the ingest endpoint, rather than an empty report
that would look like a broken glob:

```console
$ risu probe --only beat
risu: push monitor "beat" has no check to probe: it reports its own state to /api/v1/push/beat
$ echo $?
2
```

Because a probe never observes a push monitor, a group that contains one
evaluates it as `UNKNOWN` in the probe tree, exactly like a monitor excluded by
`--only`.

### Exit code

| Situation | Code |
|---|---|
| Every probed monitor `UP` | `0` |
| Any probed monitor `DOWN` | `1` |
| Configuration or usage error | `2` |

`DEGRADED` is group-only (§5.4.1): no monitor can be `DEGRADED`, and a group's
verdict does not change the exit code.

### Examples

```console
$ risu probe --only 'db-*'
risu: probing 3 of 47 monitors (concurrency 16)
risu: probe result — evaluated from raw checks, not recorded state

  ID              STATE      CLASS               LATENCY   DETAIL
  db-a            UP         ok                  12ms
  db-b            UP         ok                  11ms
  db-c            DOWN       unreachable          10ms     connection refused 10.0.0.9:5432

  db-cluster      DEGRADED   any                                     1 of 3 UP · floor 1, quorum 3

$ risu probe --only 'db-*' --config strict-cluster.yaml
risu: probing 3 of 47 monitors (concurrency 16)
risu: probe result — evaluated from raw checks, not recorded state

  ID              STATE      CLASS               LATENCY   DETAIL
  db-a            UP         ok                  12ms
  db-b            UP         ok                  11ms
  db-c            DOWN       unreachable          10ms     connection refused 10.0.0.9:5432

  db-cluster      DOWN       any                                     1 of 3 UP · floor 2, quorum 3

$ echo $?
1
```

The same three results produce `DEGRADED` or `DOWN` depending only on the group's `degraded_floor` (§6.2.1). A probe run shows the floor and quorum next to the verdict, because a group reporting `DEGRADED` with no threshold shown is not actionable.

A broken environment surfaces immediately, before the daemon is ever started. The probing line and probe-result label are omitted from these abbreviated excerpts:

```console
$ risu probe --only nightly-backup
  ID                STATE  CLASS         DETAIL
  nightly-backup    DOWN   config_error  script /opt/risu/checks/backup-age.sh: no such file or directory

$ risu probe --only icmp-*
  ID       STATE  CLASS          DETAIL
  icmp-1   DOWN   config_error   exec: "ping": executable file not found in $PATH

$ risu probe --only icmp-hostile
  ID           STATE  CLASS          DETAIL
  icmp-hostile DOWN   config_error   ping: socket: Operation not permitted

$ risu probe --only icmp-silent
  ID           STATE  CLASS         LATENCY  DETAIL
  icmp-silent  DOWN   unreachable     4 × 1s  0 replies from 10.0.0.9

$ risu probe --only api
  ID   STATE  CLASS  LATENCY  DETAIL
  api  UP     ok      84ms
$ echo $?
0
```

Note that `icmp-hostile` and `icmp-silent` are both `DOWN` but are told apart by `CLASS`. Both `ping` invocations exit non-zero for an unreachable target and for a socket that could not be opened, so the classification is made from stderr, never from the exit code (§5.2). `risu probe` reports the classification problem that `risu config validate` warns about beforehand — which is the point of running both.

`risu probe` as a deployment gate:

```console
$ risu config validate --strict && risu probe --format json > probe.json
$ echo $?
0
```

---

## `risu` — remaining commands

Configuration inspection and operational actions. No command writes configuration; node-local files remain authoritative.

| Command | Description |
|---|---|
| `risu config show` | Render the fully resolved configuration, with secrets redacted unless `--reveal` |
| `risu config path` | Print the configuration file(s) in use, one per line |
| `risu status` | Current state summary, tree or flat |
| `risu get ID` | Single monitor or group detail |
| `risu history ID` | Bounded historical query, with `coverage` and `max_observation_gap` (§8.3.1) |
| `risu incidents` | Incident list |
| `risu incidents show ID` | Incident detail |
| `risu incidents ack ID` | Acknowledge an incident |
| `risu silence` | Manage alert silences |
| `risu backup --output PATH` | WAL-safe backup via `VACUUM INTO` |
| `risu db rebuild-intervals` | Rebuild `state_intervals` from the transition log |
| `risu version` | Full version and build information |

`risu version` and `risud -version` print the same build stamp:

```
v{version.txt}[ - {short-commit}[-dirty]][ [nightly]]
```

`version.txt` at the repository root is the source of the version; the release workflow is its sole writer, so do not hand-edit it. Plain `go build` and `go test` use the default version baked into `internal/cli` and omit the commit. `-dirty` marks a build from a modified working tree and appears only when a commit is stamped; `[nightly]` marks a nightly build.

`risu config path` prints the resolved file list and nothing else. A single file prints one path; a configuration directory prints every `*.yaml`/`*.yml` entry in load order, which is sorted:

```console
$ risu config path --config /etc/risu
/etc/risu/10-probe.yaml
/etc/risu/20-monitors.yaml
/etc/risu/30-groups.yaml
```

```
risu config show [--config PATH] [--reveal]
```

| Flag | Default | Description |
|---|---|---|
| `--config PATH` | discovery order | Configuration file or directory |
| `--reveal` | off | Print secrets to stdout verbatim |

`risu config show` prints the fully resolved document as one YAML document, including defaults that the file omitted and empty values that resolve to zero. It is built from an explicit view, not by marshalling the internal configuration, so a new internal field cannot appear before it is deliberately added.

Without `--reveal`, these values print as `<redacted>`:

- a literal access token (`token:`); a `token_file:` path or `token_env:` variable name is preserved because neither is a secret, and the resolved secret is not printed;
- a literal push token; a push `token_file:`/`token_env:` source is preserved the same way;
- an HTTP monitor `body`, `expect_body` and `expect_body_regex`;
- every script monitor argument;
- a webhook destination `body` and every script destination argument;
- a webhook destination `url`, which is withheld whole: it prints as `<redacted>`, because a provider webhook secret may live in the host, the path or the query. `--reveal` prints the configured URL verbatim;
- the values of an HTTP monitor URL's query parameters whose name contains `token`, `key`, `secret`, `auth`, `pass`, `sig` or `code`; the parameter name and every other parameter stay readable;
- a non-empty fragment in an HTTP monitor URL, which prints as `#<redacted>`: an OAuth-style `#access_token=…` is a credential, and a fragment has no parseable parameter names to test;
- the password in an HTTP monitor URL's userinfo;
- all HTTP monitor and webhook header values, with the names preserved.

Monitor URLs keep these URL rules; only notification destination URLs are withheld whole.

`--reveal` prints all of the above verbatim, and prints the resolved secret of a `token_file:` or `token_env:` access or push token in `token` alongside its source. It is meant for moving a resolved configuration between trusted systems; the output can be captured by shell history and logs, so use it deliberately.

```console
$ risu config show
risu:
  name: edge-1
  listen: 127.0.0.1:8080
  data_dir: /var/lib/risu
  concurrency: 16
  script_concurrency: 8
  timezone: UTC
  overdue_grace: 5s
  networking:
    read_timeout: 30s
    idle_timeout: 2m0s
    outbound_source_address: 10.8.0.2
defaults:
  interval: 30s
  timeout: 10s
  max_age: 1m30s
monitors:
  - id: api
    type: http
    name: api
    enabled: true
    published: false
    interval: 30s
    timeout: 10s
    max_age: 1m30s
    failure_threshold: 1
    recovery_threshold: 1
    rich_metadata: ""
    source_address: 10.8.0.2
    url: https://example.com/healthz
# ... groups and notifications omitted ...
access:
  public_status: false
  tokens:
    - name: dashboard
      role: status-only
      source: file
      token_file: /etc/risu/tokens/dashboard
      grants:
        - type: group
          id: web
```

A `type: http` monitor URL keeps its shape: the userinfo password is replaced (`https://user:<redacted>@host/...`), credential-named query values are replaced (`?access_token=<redacted>&page=2`), and a non-empty fragment becomes `#<redacted>`. `code` is credential-named too, because Azure Functions puts its access key in `?code=`. A webhook destination URL is different: without `--reveal` it prints as `<redacted>` — not its origin — because the unique secret may be in the host, path or query, and `--reveal` prints it verbatim — see the `config show` list above. Header names are displayed and their values require `--reveal`. Values a script produces at run time cannot be redacted — see §5.3.

For a `type: tls` monitor, the same view prints `target`, `port`, `server_name` and `min_days` in addition to the common fields. For a `type: dns` monitor, the same view prints `target`, `record_type`, `server`, `expect_rcode`, `expect_answers` and `min_answers` in addition to the common fields. For a `type: tcp` monitor, it prints `target` and `port` in TCP mode, or `socket` in unix-socket mode.

`source_address` is rendered on every monitor whose effective value is non-empty, including the value inherited from `risu.networking.outbound_source_address`. It is omitted when the monitor uses the route default, and it never appears on a `script` or `push` monitor. `risu.networking.outbound_source_address` is always rendered, as `""` when unset.

`risu backup` exists because copying a WAL-mode database file alone produces a corrupt backup. Copying `risu.db` with `cp` is not a backup.

```console
$ risu backup --output /var/backups/risu-$(date +%F).db --data /var/lib/risu
risu: backup written (12.4 MiB, 47 monitors, 8214501 check rows)
```

`--output` is required and the file must not already exist; the command refuses to overwrite. `--data DIR` is optional: it resolves as `--data`, then `$RISU_DATA`, then the configuration's `risu.data_dir`, then `/var/lib/risu`. The daemon may keep running; the backup is taken through a read-only connection.

`risu db rebuild-intervals [--data DIR] [--config PATH]` reconstructs the derived `state_intervals` table from the durable transition log. It refuses to create a missing database, is per-resource transactional and resumable, and prints:

```console
$ risu db rebuild-intervals --data /var/lib/risu
risu: rebuilt 18240 intervals across 47 resources
```

Stop the daemon before running it; the command opens the database read-write. `risud` writes `<data>/risud.lock` (JSON: `pid`, `started_at`) after it binds its listener. The rebuild checks that lock first: a live PID makes it exit 1 with `risud is running (pid N); stop it before rebuilding intervals`, and a stale lock from a crashed daemon is removed so the rebuild proceeds. See `docs/deployment.md` for the full backup and restore procedure.

---

## `risuc`

Minimal read-only client for scripts, CI, status bars, and cron. One-shot by default; no administrative command exists.

| Command | Description |
|---|---|
| `risuc status` | Current state summary |
| `risuc status --tree` | Nested group tree |
| `risuc get ID` | Single resource detail |
| `risuc uptime ID` | Availability with `coverage` and `max_observation_gap` |
| `risuc summary` | One-line counts, e.g. `47 monitors: 45 UP, 0 DEGRADED, 1 DOWN, 1 UNKNOWN` |
| `risuc watch` | Follow state at an interval |

`--format json` output is contractually stable. `text` output is for humans and may change; `json` may not, within a major version.

```console
$ risuc summary
47 monitors: 45 UP, 0 DEGRADED, 1 DOWN, 1 UNKNOWN

$ risuc uptime nightly-backup --from 2026-09-17T00:00:00Z --to 2026-10-17T00:00:00Z
nightly-backup  99.60% up over 30d · coverage 96.7% · max gap 24h · 30 observations · covered 2506464s
# an outage shorter than 24h between checks is not detectable by this check

$ risuc uptime api
api  99.98% up over 24h · coverage 100.0% · max gap 30s · 86400 observations · covered 86400s

$ risuc uptime db-cluster --from 2026-09-17T00:00:00Z --to 2026-10-17T00:00:00Z --format json
{
  "resource": { "id": "db-cluster", "kind": "group" },
  "window": { "from": "2026-09-17T00:00:00Z", "to": "2026-10-17T00:00:00Z" },
  "resolution": "intervals",
  "availability": 0.9874,
  "covered_seconds": 2506464,
  "coverage": 0.967,
  "max_observation_gap_seconds": 86400,
  "observations": 30,
  "config_generation": 7,
  "downsampled": false,
  "interval_bucket_seconds": 0,
  "intervals": [
    { "state": "UP", "from": "2026-09-17T00:00:00Z", "to": "2026-09-18T00:00:00Z" }
  ]
}

$ risuc status --format json | jq '.monitors[] | select(.state != "UP")'
{
  "id": "db-c",
  "state": "DOWN",
  "result_class": "unreachable",
  "latency_ms": 10,
  "error": "connection refused 10.0.0.9:5432",
  "last_check_at": "2026-10-17T09:00:04Z",
  "next_check_at": "2026-10-17T09:00:34Z"
}
```

`--from` and `--to` are RFC 3339 timestamps; without them the API's 24-hour default window is used. The text form always ends with the covered-time denominator, so the numbers can be checked rather than trusted.

Every availability figure carries both qualifiers. `coverage` says how much of the window has evidence; `max_observation_gap` says the shortest outage this check could have seen. Reporting the first without the second is the failure §8.3.1 was written to prevent — `nightly-backup` has high coverage precisely *because* `max_age: 48h` keeps it out of `UNKNOWN`, and that says nothing about it having been checked thirty times rather than eighty-six thousand.

`risuc summary` is the intended single-line integration point:

```bash
risuc summary | grep -q ", 0 DOWN" || notify
```

### Watching the watcher

`risuc` is also the building block for the external liveness check (§17). It needs a credential, but only a `status-only` one: no administrative access and no special daemon support. Cron on a *different* host can therefore alert when the probe stops answering — which is the one failure `risud` can never report about itself:

```bash
# on an external host, every 5 minutes
risuc --url https://risu.edge-1.internal --token "$RISU_STATUS_TOKEN" summary \
  || notify "probe edge-1 is not responding"
```

The signal is the absence of an answer, not the content of one. `0 DOWN` only proves the probe is alive and believes itself healthy.

---

## Connecting to a daemon

`risu` and `risuc` resolve the daemon URL and credentials in the order given in [Authentication and authorization](#authentication-and-authorization): command-line flags, environment, then `client.toml`.

```toml
# ~/.config/risu/client.toml
url  = "https://risu.edge-1.internal"
token = "rt_..."
```

A `status-only` token is enough for `risuc status`, `get`, `summary` and `watch`, which read the snapshot; `risuc uptime` also needs `monitor.history.read`, so use a `viewer` or `operator` token for history queries. The daemon enforces the token's role and grants, and a status-only token only sees resources that are also published.

Commands that only need local configuration — `config validate`, `config show`, `config path`, `probe` — never contact a daemon and ignore the URL entirely. This is deliberate: validation must work on a node where the daemon is not running, or is running badly, which is exactly when it is needed.
