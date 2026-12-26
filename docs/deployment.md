---
version: 0.4.0-alpha.3
date: 2026-10-20
status: Draft
spec: docs/development/spec.md
---

# Deploying uptime-risu

This is the operator guide for a single-probe installation: one `risud` process
on one host, a reverse proxy for TLS, and the `risu` CLI for operator actions.
The normative requirements are in `docs/development/spec.md`; the CLI surface is in
`docs/development/cli.md`.

Docs map: [docs/README.md](README.md).

A deployment has four moving parts:

| Part | What it is |
|---|---|
| `risud` | The daemon. Owns the SQLite database, runs checks, serves the API and panel. |
| `risu` | Operator CLI. Validation, live probing, backup, database recovery, incident actions. |
| `risuc` | Read-only client for scripts, CI and the external liveness check. |
| `risu.yaml` | The node-local configuration. It is authoritative; no API edits it. |

## Build and install

Build the panel with Bun 1.3.14 or later, then compile the local binaries:

```console
$ bun install --frozen-lockfile --cwd panel
$ make panel
$ make build
  build bin/risud
  build bin/risu
  build bin/risuc
```

The Go build embeds the generated `panel/dist` in `risud`. Run `make panel`
again when the panel source changes.

Install the binaries and the configuration. Create the service account first if it does not exist; `StateDirectory` below uses the same name. Author `risu.yaml` first: [onboarding §2](onboarding.md#2-first-configuration) has a complete single-file example, and [`examples/config.d`](../examples/config.d) is a working split example. Then install it:

```console
# useradd --system --home-dir /var/lib/risu --shell /usr/sbin/nologin risu
# install -m 0755 bin/risud bin/risu bin/risuc /usr/local/bin/
# install -d -m 0755 /etc/risu
# install -m 0640 -o root -g risu risu.yaml /etc/risu/risu.yaml
```

Cross-compiled release binaries are produced by `make cross`; they are written
to `bin/` as `<name>-linux-amd64` and `<name>-linux-arm64`. They are static
(`CGO_ENABLED=0`) and need no libc or SQLite library on the target.

## Upgrading to 0.4.0-alpha.3

The public history endpoint reserves the exact ID `history`. Startup and
reload reject a monitor or group with that ID, even if disabled or unpublished.
Display names are unaffected.

1. Save the old binaries and configuration and [back up the database](#backup-and-restore).
2. If a resource uses `id: history`, choose a unique ID such as `history-service`.
   Update group members, weights, access grants and any clients or push URLs
   that use the old ID. The new ID starts a separate history. Keep the backup
   if you need records associated with the old ID.
3. Run the new CLI against the edited configuration before restarting the service.
   For example, run `./risu config validate --config /etc/risu/risu.yaml`
   with the same environment and file access as the daemon.

To roll back after startup, stop the daemon and restore the previous binaries,
configuration and pre-upgrade database together.

## Paths, ports and exposure

| Item | Value |
|---|---|
| Configuration | `--config`, then `$RISU_CONFIG`, then `$PWD/risu.yaml`, `$PWD/risu.yml`, `/etc/risu/risu.yaml` |
| Default bind address | `127.0.0.1:8080` (`risu.listen`, overridden by `-listen`) |
| Data directory | `-data`, then `$RISU_DATA`, then `/var/lib/risu` |
| Database | `<data>/risu.db` (SQLite, WAL mode) |
| Daemon lock | `<data>/risud.lock` (JSON `pid` and `started_at`; written after a successful bind) |
| Anonymous status route | `GET /api/v1/status` |
| Push heartbeat ingest | `GET/POST /api/v1/push/{id}`, authenticated by the monitor's push token rather than a bearer principal |
| Authenticated API | `/api/v1/...` |

**Bind loopback by default.** `risud` binds `127.0.0.1:8080` when neither
`-listen` nor `risu.listen` changes it. Keep that default and expose the service
only through the reverse proxy. The API and panel do not implement TLS, and a
directly exposed port bypasses the certificate, the access log and any proxy
policy you rely on.

The daemon's data directory is selected by `-data`, then `$RISU_DATA`, then the
built-in `/var/lib/risu`. Set `-data` explicitly in the unit below. Note that
`risu.data_dir` in the configuration is not consulted by the daemon for its
runtime directory; `risu backup` and `risu db` do consult it when `--data` is
omitted. Keeping the unit flag and the configuration value identical avoids
surprises.

### Firewall

Allow only the reverse proxy's TLS port from untrusted networks. Deny the
daemon's bind port. For example, with the proxy on the same host:

```console
# ufw default deny incoming
# ufw allow 22/tcp
# ufw allow 443/tcp
# ufw enable
```

Do not open `8080/tcp` in the host firewall. If `risud` is deliberately bound to
a non-loopback interface, that firewall rule is the only thing between the
unauthenticated public status route and the network — and the rest of the API
still relies on bearer tokens, not on network position.

The probe needs outbound access to the targets it checks: HTTP(S), TCP, ICMP, DNS, or
the destinations your script monitors use. It also needs outbound access to
notification destinations if you configure webhooks or commands. That outbound
work requires no inbound port. Push monitors are the exception: their heartbeats
arrive at `GET/POST /api/v1/push/{id}`, so the API must be reachable by whatever
sends them — normally through the same reverse proxy. The security posture does
not change: the daemon still binds loopback by default, the proxy remains the
only listener exposed to untrusted networks, and the daemon still terminates no
TLS itself. Each heartbeat is authenticated by that monitor's push token, not by
a bearer principal.

## systemd unit

`StateDirectory=risu` creates `/var/lib/risu` with the service user as owner, so
the daemon's default and `-data` agree. `KillSignal=SIGTERM` matches the
daemon's clean shutdown path; `ExecReload` delivers the configuration reload
signal.

```ini
[Unit]
Description=uptime-risu probe daemon
Documentation=https://github.com/sodawithoutsparkles/uptime-risu/blob/main/docs/deployment.md
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=risu
Group=risu
ExecStart=/usr/local/bin/risud -config /etc/risu/risu.yaml -data /var/lib/risu -log-level info
ExecReload=/bin/kill -HUP $MAINPID
KillSignal=SIGTERM
TimeoutStopSec=15
Restart=on-failure
RestartSec=5s
StateDirectory=risu
StateDirectoryMode=0750
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
```

```console
# systemctl daemon-reload
# systemctl enable --now risud
# systemctl reload risud       # SIGHUP: reload the configuration
# journalctl -u risud -f
```

`TimeoutStopSec` must exceed the daemon's five-second HTTP drain. `LimitNOFILE`
matters because every in-flight check and every open SSE connection consumes a
file descriptor; 65536 is a safe small-host value.

If script or ICMP monitors run the host's `ping` as the `risu` user and it
cannot open a raw socket, grant the capability to the executable or the unit
(`AmbientCapabilities=CAP_NET_RAW`) rather than running the daemon as root.
DNS monitors run the host's `dig` from BIND 9.18 or later. `dig` needs no
elevated privilege. Check `risu probe` after deployment. A permission failure is
reported as `config_error`, not silently treated as an outage.

### Reloading

`SIGHUP` is debounced (500 ms): a burst of writes causes one load. The reload:

- re-reads the discovered configuration through the same loader as
  `risu config validate`;
- rejects a structurally invalid configuration and keeps the last-known-good one
  running;
- accepts a configuration that has only warnings, including
  `exec.missing_dependency`;
- rejects a change to a restart-only field, logging
  `reload rejected: restart required: ...`.

The restart-only fields are `risu.listen`, `risu.data_dir`,
`risu.concurrency`, `risu.script_concurrency`, `risu.networking.read_timeout`,
`risu.networking.idle_timeout` and `risu.networking.outbound_source_address`.
Everything else — monitors, groups, thresholds, `retention:`, `notifications:`,
`access:` and `risu.cors_origins` — applies on reload. A retention change
(including `cleanup_interval` and `rollup_bucket`) takes effect at the next
maintenance cycle.

Use `risu config validate --strict` before reloading in a deploy hook, and
`systemctl restart risud` after changing a restart-only field.

## Reverse proxy and TLS

Terminate TLS at the proxy and forward plain HTTP to the loopback listener. When
the panel is served by the daemon itself, requests are same-origin and CORS
needs no configuration. CORS is optional and is only needed when the panel is
hosted somewhere else — for example GitHub Pages or another static host.
Allowlist each such origin exactly in `risu.cors_origins`:

```yaml
risu:
  cors_origins:
    - https://example.github.io   # scheme://host[:port] — no wildcards, no path
```

An empty list (the default) sends no CORS headers, so a browser allows only
same-origin requests. `cors_origins` is reloadable with `SIGHUP`; it is not in
the restart-required list. Preflight (`OPTIONS` under `/api/`) is answered
204 without authentication by design: for an allowlisted origin it advertises
only the method and header policy (`GET, POST, DELETE, OPTIONS` and
`Authorization, Content-Type`), and the browser blocks an origin that is not
allowlisted. **CORS is not authentication**: it grants no access and does not
replace bearer tokens. Every request still passes the daemon's authentication
and authorization.

An nginx example:

```nginx
server {
    listen 443 ssl;
    http2 on;
    server_name status.example.com;

    ssl_certificate     /etc/letsencrypt/live/status.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/status.example.com/privkey.pem;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        # SSE: forward events as they are written.
        proxy_buffering off;
        proxy_cache off;
        proxy_read_timeout 1h;
    }
}

server {
    listen 80;
    server_name status.example.com;
    return 301 https://$host$request_uri;
}
```

The daemon already sends `X-Accel-Buffering: no` on the event stream; keeping
`proxy_buffering off` on the location is still the safe nginx configuration.
Do not set a short `proxy_read_timeout` below the SSE heartbeat (15 s) or idle
streams will be disconnected.

The panel's own event stream is a `fetch` request, so it sends the bearer token
in `Authorization: Bearer` and puts only the non-secret `last_event_id` cursor
in the query. Its URL therefore carries no reusable credential, and the default
nginx `$request` access log records none. The daemon still accepts
`?access_token=` on this route for third-party `EventSource` clients; those
clients, not the panel, put a credential in the URL. The panel also binds its
stored token to the daemon origin it was entered for, so a token saved for one
server is never sent to another after the server selection changes. If you log
request headers yourself, exclude `Authorization`.

**Query-string tokens.** The push route accepts the token as `?auth=`, and the
events route accepts it as `?access_token=`. Most reverse proxies log the full
query string, so a token in a URL reaches the access log. If the client can send
a header, use `Authorization: Bearer` instead. If it cannot, exclude the `auth`
and `access_token` parameters from the proxy access log.

The proxy may add authentication in front of the panel if you want one; the
daemon's own `access:` tokens remain required for the API regardless.

### Hosted panel

To host the standalone panel, select GitHub Actions as the Pages source
and run `panel-deploy.yml` manually from `main`. For automatic deployment
when a push to `main` changes `panel/`, set the repository Actions variable
`DEPLOY_PAGES` to `true`. The embedded panel needs no Pages configuration.

Open the published page, then enter the daemon's URL (for
example `https://status.example.com`) and the bearer token on the sign-in
screen. If the daemon is unreachable or the origin is not allowlisted, the same
form still renders so the URL can be corrected. The URL is remembered in
`localStorage`; the token stays in `sessionStorage` for that tab. Allowlist the
Pages origin in `risu.cors_origins` as shown above. The embedded panel served by
the daemon itself is unaffected.

## Credentials

Authentication is bearer-token based. Authorization is a role preset plus
resource grants. There is no user database and no password login.

The whole server-side credential configuration lives in the `access:` block:

```yaml
access:
  # Anonymous GET /api/v1/status. Default false: the route is 404.
  public_status: false

  tokens:
    - name: alice                 # stable identity, unique
      role: admin                 # admin | operator | viewer | status-only
      token: a-long-random-secret-0123456789abcdef # literal secret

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
| `token:` | Literal value in the configuration. Reject leading/trailing whitespace. |
| `token_file:` | Read once at load; one trailing newline is removed. The path is not a secret. |
| `token_env:` | Read from the daemon's environment at load and trimmed. The variable name is not a secret. |

A missing, unreadable, empty or multiply-declared source is a **structural
error**: the configuration is rejected and a reload does not apply it. That is
deliberate — a credential that can never authenticate must not look healthy.

### Roles

Roles are permission presets; they do not by themselves decide which resources
a caller can see.

| Role | Permissions | Resource scope |
|---|---|---|
| `admin` | All seven implemented permissions | Every monitor and group. Grants are forbidden. |
| `operator` | All seven implemented permissions | Granted resources only. At least one grant required. |
| `viewer` | Read monitors, history, groups, incidents and warnings | Granted resources only. At least one grant required. |
| `status-only` | Read monitor and group state | Granted resources only, and only resources marked `published`. At least one grant required. |

The seven implemented permissions are `monitor.read`, `monitor.history.read`,
`group.read`, `incident.read`, `incident.acknowledge`, `alert.silence` and
`warnings.read`.

### Grants

There are two grant types, and they are not synonyms:

```yaml
grants:
  - type: group        # the named group and all of its descendants
    id: web
  - type: resource     # exactly the one named resource, no descent
    kind: monitor      # monitor | group
    id: api
```

A group grant must not set `kind`. A resource grant requires `kind` and `id`.
A grant naming an undeclared resource, a duplicate grant, a grant on an admin
token, or a non-admin token with no grants is a structural error.

Use `status-only` for status boards and the external liveness check, and keep
`admin` tokens for operators. A viewer can read incidents but cannot
acknowledge them or manage silences.

### Token rotation

Rotate a token by changing its source and reloading:

1. Replace the secret: write a new `token:` value, replace the contents of the
   `token_file:`, or update the environment variable.
2. Run `risu config validate` (it resolves the new secret).
3. Run `systemctl reload risud` (SIGHUP) for a `token:` or `token_file:`
   change; restart the daemon to pick up a changed `token_env:` environment.

The new resolver is installed atomically and applies to the next request. A
`token_file:` is re-read on reload, which makes it the easiest source to rotate
without touching the configuration file. `token_env:` is read from the running
process's environment, so changing the unit's environment requires a restart,
not a reload. A literal `token:` requires editing the configuration (and the
file's permissions) before the reload.

**Rotation does not evict an already-open SSE stream.** The event stream
revalidates the caller and refreshes its scope on each heartbeat (15 s), keyed
by the credential name, not by the secret. A rotated secret therefore leaves an
existing connection open; new connections must use the new secret. If the
credential is *removed*, or its role/grants no longer permit the route, the
stream is closed at the next heartbeat and the client's reconnect receives
401/403. Plan a rotation window wider than one heartbeat if you need the old
stream to end promptly.

### Client-side credentials

`risu` and `risuc` resolve the daemon URL and token in this order, first match
wins:

1. `--url URL` and `--token TOKEN`
2. `$RISU_URL` and `$RISU_TOKEN`
3. `~/.config/risu/client.toml`:

```toml
url  = "https://status.example.com"
token = "a-read-only-token"
```

A token saved in `client.toml` is bound to that file's URL origin. A token from
`RISU_TOKEN` is bound to `RISU_URL` or, when unset, the URL in `client.toml` if
available. If an override changes the daemon's scheme, host or effective port,
pass `--token` for the new origin.

A missing URL exits 3. A 401 prints
`authentication required (--token, $RISU_TOKEN or client.toml)`; a 403 prints
`forbidden: token lacks the required permission`. Both exit 3. Transport,
timeout and malformed-response failures also exit 3. HTTP error diagnostics
use the numeric status and its standard description.

## Retention, rollups and disk sizing

Retention is a daemon policy, not a cron job. The maintenance loop runs
in-process on its own goroutine, through the store's single writer, so cleanup
never blocks a check. The defaults are:

```yaml
retention:
  results: 168h          # 7 days, high-resolution check rows
  intervals: 168h        # 7 days, derived state_intervals
  rollups: 2160h         # 90 days, warm hourly tier
  transitions: 0         # keep forever
  incidents: 0           # keep forever
  cleanup_interval: 1h   # one cleanup pass per hour
  rollup_bucket: 1h      # one rollup row per closed hour
```

Durations use Go syntax (`h`, `m`, `s`); `d` is not accepted. A zero period means
"keep forever" for `results`, `intervals`, `rollups`, `transitions` and
`incidents`. `cleanup_interval` and `rollup_bucket` must be positive, and
`rollup_bucket` must be a whole number of minutes. `rollup_bucket` may exceed
`rollups`; that simply produces no complete bucket in the retained window.

Sizing guidance:

- The spec's baseline is about 100 monitors at 30-second intervals, or roughly
  288,000 checks per day, and about 2 million result rows at the default 7-day
  retention. Plan for that baseline plus the WAL, indexes and the warm tier.
- Transitions and incidents are retained indefinitely by default. They grow with
  state changes, not with check frequency, but a flapping target can grow them
  quickly. Set `retention.transitions` and `retention.incidents` to a finite
  period if unbounded cold history is not acceptable.
- A modest installation should start with at least 1–2 GiB free for the data
  directory and be measured after the first week. Use `du -sh /var/lib/risu` and
  the file size of `risu.db`; the number that matters is your growth rate, not a
  fixed recommendation. Leave free space for `VACUUM INTO` backups, which
  need roughly one database's worth of space at the destination.

Rollups are derived from the recorded transitions (plus observations for the
gap figures) and are rebuilt automatically by the maintenance pass for closed
buckets. Source retention follows that catch-up: `results` and `transitions`
rows are not pruned until the warm tier has rolled past them, so while a
backlog is being worked off they can outlive their configured period by up to
the unrolled span (on a fresh database, at least the two seed buckets).
`risu db rebuild-intervals` is the operator's recovery path when
`state_intervals` is lost or a migration changes its shape.

## Backup and restore

Copying `risu.db` with `cp` is **not** a backup while WAL mode is in use.
`risu backup` uses SQLite's `VACUUM INTO` against a read-only connection, which
reads committed pages including those still in the WAL and writes one complete
output file.

The daemon may keep running during a backup: the backup opens the source
read-only and does not change it. The output file must not already exist;
`risu backup` refuses to overwrite it and creates the output itself, owner-only
(`0600`) from the moment of its creation. A failed backup removes it, so a
failed run leaves no output file behind.

```console
$ risu backup --output /var/backups/risu-$(date +%F).db --data /var/lib/risu
risu: backup written (12.4 MiB, 47 monitors, 8214501 check rows)
```

`--data DIR` is optional: the command resolves it as `--data`, then
`$RISU_DATA`, then the discovered configuration's `risu.data_dir`, then
`/var/lib/risu`. The command verifies the copy with `PRAGMA integrity_check` and
reports the monitor and row counts before declaring success.

### Restore

Restore replaces the whole database. Stop the daemon first, replace `risu.db`,
and remove the stale WAL and shared-memory files:

```console
# systemctl stop risud
# install -o risu -g risu -m 0640 /var/backups/risu-2026-10-20.db /var/lib/risu/risu.db
# rm -f /var/lib/risu/risu.db-wal /var/lib/risu/risu.db-shm
# systemctl start risud
```

Leaving a stale `-wal` or `-shm` next to a restored database can make SQLite
apply a WAL that does not belong to it. Remove both. Then verify with
`risu config validate` (configuration unchanged) and `risuc status`, or with
`risu status` using a read token.

### Recovering intervals

If `state_intervals` is missing, corrupted, or rebuilt differently by a schema
migration, reconstruct it from the transition log:

```console
# systemctl stop risud
# risu db rebuild-intervals --data /var/lib/risu
risu: rebuilt 18240 intervals across 47 resources
# systemctl start risud
```

`risu db` resolves the database the same way as `risu backup` and refuses to
create an empty database at a path where none exists. The rebuild is per-resource
transactional and resumable: an interrupted run leaves completed resources
correct and the rest untouched, so it is safe to rerun. Stop the daemon before
running it — the command opens the database read-write.

`risud` writes `<data>/risud.lock` after it binds its listener and removes it on
a clean shutdown. `risu db rebuild-intervals` checks that lock first: a live PID
makes it exit 1 with `risud is running (pid N); stop it before rebuilding
intervals`, and a stale lock left by a crashed daemon is removed so the rebuild
proceeds. A second `risud` on the same data directory also refuses, with
`risud is already running (pid N) for this data directory`.

Transitions are the durable source of truth; intervals are derived. A rebuild is
therefore always possible from the retained transition history. If transition
retention has pruned the history you need, no rebuild can recover it.

## The 100 MB expectation

The memory target is **`risud`'s own RSS** — including its SQLite page cache —
for roughly 100 monitors at 30-second intervals. It is not the container total.
Script and ICMP checks spawn child processes (`bash`, `curl`, `jq`, `ping`) whose
combined resident memory is charged to the container's cgroup, not visible in
daemon RSS, and bounded separately by `risu.script_concurrency`. DNS checks spawn
`dig` in the same way.

The resource-test report is `docs/development/benchmarks.md`. It records the test
environment, workload, wall time, daemon RSS and peak cgroup memory as separate
numbers; judge a deployment against both, not against the 100 MB figure alone.
If the report is not present in a source tree, treat the target as a design
expectation rather than a measured result.

## Dead-man's switch

Nothing inside `risud` can report that `risud` is dead. If the daemon exits, its
host suspends, or the network partitions, the component that would send the
alert is the component that is broken. The pattern (§17, D29) is an **external**
check that polls the probe from another host and alerts when the answer is
missing.

Use a `status-only` token scoped to the published resources. The signal is the
absence of a successful answer, not the content of the summary: `0 DOWN` only
proves the probe is alive and believes itself healthy.

```bash
#!/bin/sh
# /usr/local/bin/risu-deadman.sh — run on a host that is not the probe.
set -eu

if ! /usr/local/bin/risuc \
        --url https://status.example.com \
        --token "$RISU_STATUS_TOKEN" \
        summary > /dev/null; then
    # Replace with your paging or chat integration.
    printf '%s\n' "uptime-risu probe at status.example.com did not answer" \
        | mail -s "probe down" oncall@example.com
fi
```

```cron
# every five minutes, from a different host
*/5 * * * * RISU_STATUS_TOKEN=... /usr/local/bin/risu-deadman.sh
```

Keep the token in a root-readable environment file or secret store, not in the
crontab. A five-minute interval detects a dead probe well inside a typical
on-call response window; make the external check's own failure path alert too,
or a broken cron host becomes a silent outage.

If `access.public_status: true` is acceptable, an even smaller check can poll the
anonymous route without any token:

```bash
curl -fsS https://status.example.com/api/v1/status > /dev/null \
  || printf '%s\n' "probe did not answer" | mail -s "probe down" oncall@example.com
```

The public route still needs TLS and the proxy; it is anonymous only in the
sense that it requires no bearer token.

## Public status view

`access.public_status` defaults to `false`. When false, `GET /api/v1/status` is
**404** — the route does not exist, exactly like an undeclared route. When true,
it is anonymous and returns a deliberately narrow document:

- monitors and groups marked `published: true` only;
- identity (`id`, `name`) and state, plus a group's published children and a
  `withheld_children` count;
- no result class, timestamps, latency, diagnostics, incidents or configuration.

```yaml
access:
  public_status: true
  tokens:
    # Keep at least one token for the panel and the CLI even when the
    # anonymous view is on.
    - name: dashboard
      role: status-only
      token_file: /etc/risu/tokens/dashboard
      grants:
        - type: group
          id: web
```

When `public_status: true`, the daemon also serves anonymous detail routes
(`/api/v1/status/{id}`, `/api/v1/status/{id}/history`,
`/api/v1/status/{id}/incidents`) and the TTL-cached bulk interval route
(`GET /api/v1/status/history`, controlled by `access.public_status_cache_ttl`,
default `30s`). The bulk route intentionally includes `interval_ms` for published
monitors so status pages can size bars; `GET /api/v1/status` and
`GET /api/v1/status/{id}/history` omit scheduling fields. See
[routes](api/routes.md) and [history](api/history.md).

The public view is opt-in per resource as well as globally: a resource that is
not `published` is withheld even when `public_status` is true. Marking a monitor
published is a disclosure decision; review the resource names before enabling
the view.

## Versions, releases and binaries

Every binary carries one version stamp:

```text
v{version.txt} - {short-commit}[-dirty][ [nightly]]
```

`risu version` and `risud -version` print it. A plain `go build` has no commit
stamped in and prints the bare version; `make build` and `make cross` stamp the
commit, `-dirty` when the tree was modified, and ` [nightly]` when built with
`NIGHTLY_BUILD=1`.

Before promoting a release, run `python3 scripts/bump_version.py <version>` to
update `version.txt`, `panel/package.json`, the default
`internal/cli/cli.go` version, and the `version:` line of existing front matter
under `docs/**/*.md` (files without front matter are left alone), then commit
the bump. Do not hand-edit `version.txt`: the release workflow verifies that
all targets match it.

### Promoting a release

Start feature branches from `dev` and target `dev` with pull requests.
Update the version with `scripts/bump_version.py` when ready to ship, then
promote `dev` to `main`. Use a merge commit or a fast-forward to preserve the
commits used for release notes, and keep `main` as the default branch.

After push CI succeeds, the release workflow checks that the tested commit
is still the tip of `main`, verifies that `version.txt` matches every version
file, creates an annotated tag for the new version (`alpha`, `beta`, `rc`, or
stable), and publishes a GitHub release without pushing commits back to `main`.
Alpha, beta, and release-candidate tags publish as prereleases; stable tags
publish as the latest release. Release notes come from `git-cliff` (skipped for
`*-alpha.1`), with `scripts/alpha-notes.md` prepended for alpha tags. A
repeated run on the same tagged commit does nothing, and a version behind an
existing release tag is rejected. Merge `main` back into `dev` after each
promotion to keep version metadata in sync.

Each GitHub prerelease includes static Linux binaries for `amd64` and
`arm64`, `LICENSE`, `NOTICE`, `THIRD_PARTY_NOTICES.txt` and `SHA256SUMS`.
Download your binaries, notices, license and checksum file into a fresh directory, then run
`sha256sum --check --ignore-missing SHA256SUMS` and confirm that every
downloaded file reports `OK`. The dashboard ships inside `risud` and as
`risu-panel.tar.gz` for separate static hosting.

Nightly builds use `dev`. The workflow `.github/workflows/nightly.yml` runs at 03:00 UTC
and uploads artifacts named `risu-nightly-<run>` whose version stamp ends in
` [nightly]`. They are not tagged and not released.

Build locally with `make build` (host arch), `make cross` (linux `amd64` and
`arm64`) or `NIGHTLY_BUILD=1 make build`.

## Post-deploy checklist

```console
# configuration is valid before the daemon starts
$ risu config validate --strict

# the probe can reach its targets from this host, with no daemon running
$ risu probe

# the daemon is serving and the panel loads through the proxy
$ curl -fsS https://status.example.com/ > /dev/null

# credentials behave: 401 without a token, 200 for a scoped one
$ risu --url https://status.example.com status
$ risu --url https://status.example.com --token "$RISU_READ_TOKEN" status

# a backup can be taken while the daemon runs
$ risu backup --output /var/backups/risu-first.db

# the external liveness check answers from another host
$ risuc --url https://status.example.com --token "$RISU_STATUS_TOKEN" summary
```
