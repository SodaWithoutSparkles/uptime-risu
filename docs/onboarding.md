---
version: 0.4.0-alpha.4
---

# uptime-risu alpha onboarding

risu is an uptime monitor for one host. One `risud` process runs the checks, keeps state in SQLite, and serves the API and panel. The `risu` CLI validates the configuration, probes targets, and takes backups.

You can run risu in two ways. Download a release binary, or build it locally.

Docs map: [docs/README.md](README.md).

---

## 1. Install

### Option A — download a release binary

Choose an alpha tag from [GitHub Releases](https://github.com/sodawithoutsparkles/uptime-risu/releases).
The commands below use `v0.4.0-alpha.2` on Linux `amd64`. Substitute
your chosen tag and use `arm64` for 64-bit ARM. Verify that all three files
report `OK` before running them.

```console
$ mkdir -p ~/risu/bin
$ cd ~/risu/bin
$ tag=v0.4.0-alpha.2
$ arch=amd64
$ url="https://github.com/sodawithoutsparkles/uptime-risu/releases/download/$tag"
$ curl -fLO "$url/SHA256SUMS"
$ for tool in risud risu risuc; do curl -fLO "$url/$tool-linux-$arch" || break; done
$ sha256sum --check --ignore-missing SHA256SUMS
$ for tool in risud risu risuc; do install -m 0755 "$tool-linux-$arch" "$tool"; done
```

### Option B — build locally

```console
$ git clone https://github.com/sodawithoutsparkles/uptime-risu.git
$ cd uptime-risu
$ bun install --frozen-lockfile --cwd panel
$ make panel
$ make build
  build bin/risud
  build bin/risu
  build bin/risuc
$ mkdir -p ~/risu/bin
$ cp bin/risud bin/risu bin/risuc ~/risu/bin/
```

`make panel` uses Bun 1.3.14 or later to generate the files embedded in `risud`.
`make build` uses `go` from `PATH` and falls back to `/usr/local/go/bin/go`.

### Version stamp

`risud` and `risu` print one stamp:

```text
v{version.txt} - {short-commit}[-dirty][ [nightly]]
```

```console
$ ~/risu/bin/risud -version
risud v0.4.0-alpha.2 - 1a2b3c4
$ ~/risu/bin/risu version
risu v0.4.0-alpha.2 - 1a2b3c4
```

A plain `go build` has no commit stamp. It prints `v0.4.0-alpha.2` only.

---

## 2. First configuration

Create one working directory. Run every command from this directory.

```console
$ mkdir -p ~/risu/data ~/risu/backups
$ cd ~/risu
```

Create `risu.yaml` with permissions `0600`. Replace each sample token below with
a different random value before starting the daemon. Run `openssl rand -hex 32`
once per token and save the values privately.

```yaml
risu:
  name: alpha-probe
  listen: 127.0.0.1:8080
  data_dir: ./data

defaults:
  interval: 60s
  timeout: 10s

monitors:
  - id: example-web
    type: http
    name: Example site
    url: https://example.com
    expect_status: [200]
    interval: 60s
    timeout: 10s
    failure_threshold: 2
    recovery_threshold: 1
    published: true

  - id: hosts-file
    type: script
    name: Hosts file readable
    command: /bin/sh
    args: ["-c", "test -r /etc/hosts"]
    interval: 5m

  - id: backup-heartbeat
    type: push
    name: Nightly backup
    interval: 5m
    max_age: 10m
    push:
      token: 0123456789abcdef0123456789abcdef
      extract: [host, msg]

groups:
  - id: web
    policy: all
    published: true
    members: [example-web, hosts-file]

access:
  public_status: false
  tokens:
    - name: admin
      role: admin
      token: change-me-admin-0000000000000000

    - name: dashboard
      role: viewer
      token: change-me-dashboard-0000000000000000
      grants:
        - type: group
          id: web
        - type: resource
          kind: monitor
          id: backup-heartbeat

    - name: deadman
      role: status-only
      token: change-me-deadman-0000000000000000
      grants:
        - type: group
          id: web
```

Make sure that the file is valid before you start the daemon.

```console
$ ./bin/risu config validate --config ./risu.yaml
risu: 3 monitors, 1 group, 0 notification routes
```

The command exits `0` for a valid file. It exits `1` for a structural error. It exits `2` when it cannot read the file or a flag is wrong.

`risu config show` prints the resolved configuration. It redacts every secret.

```console
$ ./bin/risu config show --config ./risu.yaml
```

```yaml
access:
  public_status: false
  tokens:
    - name: admin
      role: admin
      source: literal
      token: <redacted>
```

### Defaults that matter

- `defaults.interval` and `defaults.timeout` apply to every monitor that does not set its own.
- `max_age` defaults to `max(3 × interval, 60s)`. A 60s interval gives 3m. An active probe with no observation for longer than `max_age` becomes `UNKNOWN`.
- `failure_threshold: 2` keeps the monitor `UP` until two checks fail in a row. `recovery_threshold: 1` returns it to `UP` after one good check.
- `published: true` lets a `status-only` token see the resource. The anonymous status view also includes it when `access.public_status` is true.
- The `web` group uses `all`. It is `DOWN` when one member is `DOWN`. It is `UNKNOWN` when one member is `UNKNOWN`.
- A `push` monitor has no active check. `risu probe` skips it, and a group that contains it shows `UNKNOWN` in a probe.
- A push monitor needs `max_age` greater than or equal to `interval`. If you omit `max_age`, the default is `interval + 1h`.

### Monitor a unix socket

A `tcp` monitor can check a unix-domain socket instead of a host and port. Set `socket` and omit `target` and `port`: the two forms are mutually exclusive.

```yaml
  - id: docker-sock
    type: tcp
    name: Docker daemon
    socket: /var/run/docker.sock
    interval: 30s
    timeout: 5s
```

The path must be absolute, must not contain whitespace, and must be at most 107 bytes. Abstract sockets (a leading `@`) are not supported.

The daemon must be allowed to connect to the socket. `risud` runs as its own user, so add that user to the socket's group and restart the daemon. For Docker that is usually the `docker` group:

```console
$ sudo usermod -aG docker risu
$ sudo systemctl restart risud
```

A missing or refused socket is `unreachable`. A permission failure is `config_error`, so `risu probe` tells you that the daemon is not allowed in rather than reporting the service as simply down.

### Send a heartbeat

The push endpoint is `GET|POST /api/v1/push/{id}`. Use the monitor `id` and the `push.token` value, not an access token.

```console
$ read -rs -p "Push token: " PUSH_TOKEN
$ curl -fsS -H "Authorization: Bearer $PUSH_TOKEN" \
    http://127.0.0.1:8080/api/v1/push/backup-heartbeat
OK
```

Report a failure with a POST body. The `state` field accepts `up` or `down`.

```console
$ curl -fsS -X POST -H "Authorization: Bearer $PUSH_TOKEN" \
    -H 'Content-Type: application/json' \
    -d '{"state":"down","msg":"disk full"}' \
    http://127.0.0.1:8080/api/v1/push/backup-heartbeat
OK
```

The token can also go in the POST field `auth` or the query parameter `auth`. A header always wins. The token must be at least 32 characters.

If a reverse proxy publishes the probe at another origin, set `risu.public_url` to that origin. The panel then shows that origin in the push endpoint.

### Split the configuration across files (config.d)

You can split one configuration into several files and point `--config` at a directory. Keep the daemon settings, access tokens, monitors and groups in separate files. A diff then shows one area at a time, and the file that changed is easy to find.

The repository has a complete example. It runs an ICMP check, a DNS check and a TLS check. The ICMP check needs the host's `ping` binary. The DNS check needs the host's `dig` binary from BIND 9.18 or later. The TLS check needs no external binary. Run these commands from the repository root:

```console
$ ./bin/risu config validate --config ./examples/config.d
$ ./bin/risu config path --config ./examples/config.d
$ ./bin/risud --config ./examples/config.d -data ./data
```

`config path` prints the files in load order. `config validate` checks the merged result. `risud` accepts the same directory path.

The DNS check uses `dig` with `+yaml`, so the host needs `dig` from BIND 9.18 or later. A short monitor entry looks like this:

```yaml
  - id: example-dns
    type: dns
    name: Example A record
    target: example.com
    record_type: A
    expect_answers: ["1.2.3.4"]   # every value must appear in the answer data
    interval: 60s
    timeout: 5s
```

`expect_answers` is optional. Without it, the reply must have rcode `NOERROR` and at least one answer. Set `min_answers: 0` to accept an empty answer section.

The TLS check completes a verified handshake in the daemon process:

```yaml
  - id: example-tls
    type: tls
    name: Example site certificate
    target: example.com
    port: 443
    min_days: 7
    interval: 6h
```

The chain and the host name must verify with the system roots. A certificate with fewer than `min_days` days left is a failed assertion, and the monitor state becomes `DOWN`. `server_name` overrides the verification name when it differs from `target`.

Files load in plain filename sort order, so use number prefixes (`00-`, `10-`, ...). Only top-level `*.yaml` and `*.yml` files in the directory are read. Subdirectories are ignored, and there is no recursion. A directory with no YAML file is an error.

The merge rules are:

- A scalar key in `risu:`, `defaults:`, `retention:`, `access.public_status`, `access.public_status_cache_ttl` or `notifications` is overridden per key by a later file. A key that the later file omits keeps the earlier value.
- Sequence entries append in file order: monitors, groups, notification destinations, access tokens and `warnings.suppressed`. `risu.cors_origins` is one list under a scalar key, so a later file replaces it as a whole.
- Duplicate monitor ids, group ids and token names are errors, not overrides, including a duplicate inside one file. A duplicate monitor or group id gives the first declaration as `file:line`; a duplicate token name gives the location of the second token (`access.duplicate_token`).
- Grants are resolved after the whole merge. A token in `10-access.yaml` can grant a monitor or group declared in a later file.

In `examples/config.d/10-access.yaml` the grant names the `web` group, which is declared in `30-groups.yaml`:

```yaml
    - name: dashboard
      role: viewer
      token: change-me-dashboard-0123456789abcdef0123456789
      grants:
        - type: group
          id: web
```

A single file still works: `--config ./risu.yaml` behaves as before. When `--config` is omitted, the discovery order is unchanged: `$RISU_CONFIG`, `./risu.yaml`, `./risu.yml`, then `/etc/risu/risu.yaml`.

---

## 3. Tokens and roles

Each token has exactly one secret source.

```yaml
access:
  tokens:
    - name: ops
      role: admin
      token: change-me-literal-0000000000000000

    - name: panel
      role: viewer
      token_file: /etc/risu/tokens/panel
      grants:
        - type: group
          id: web

    - name: ci
      role: status-only
      token_env: RISU_CI_TOKEN
      grants:
        - type: resource
          kind: monitor
          id: example-web
```

- `token:` is a literal value. It must not have leading or trailing spaces.
- `token_file:` is read at load. One trailing newline is removed.
- `token_env:` is read from the environment of the process that loads the file.

A missing, empty, or unreadable source rejects the whole configuration. `risu config validate` also needs the variable to be set in your shell. Every principal secret (`token`, `token_file` contents or a `token_env` value) must be at least 32 characters: a shorter one is rejected with `access.token_short`.

The four roles are permission presets:

| Role | Permissions | Scope |
|---|---|---|
| `admin` | All seven implemented permissions | Every resource. Grants are forbidden. |
| `operator` | All seven implemented permissions | Granted resources only. |
| `viewer` | Monitor, history, group, incident, and warning reads | Granted resources only. |
| `status-only` | Monitor and group state reads | Granted, published resources only. |

A non-admin token needs at least one grant. A `group` grant covers the group and every descendant. A `resource` grant covers exactly one monitor or group.

Use one `admin` token for operations and one `viewer` token for the panel. Keep the `admin` token out of the browser. Use `status-only` for external checks that only need the current state.

---

## 4. Start the daemon

Run the daemon in the foreground.

```console
$ ./bin/risud -config ./risu.yaml -data ./data -log-level info
```

The `-data` flag must match `risu.data_dir`. The daemon does not read `risu.data_dir` for its runtime directory. It uses `-data`, then `$RISU_DATA`, then `/var/lib/risu`.

The daemon logs the listen address after startup:

```text
level=INFO msg=listening address=127.0.0.1:8080 config=/home/you/risu/risu.yaml data=./data
```

Open the panel at `http://127.0.0.1:8080/`. Enter the `viewer` token on the sign-in form. Leave the **probe URL** field empty for the embedded panel.

---

## 5. Hosted panel

The optional workflow `.github/workflows/panel-deploy.yml` publishes the panel to GitHub Pages when configured in [deployment](deployment.md#hosted-panel). One static build can talk to any daemon.

1. Open the published Pages URL.
2. Enter the daemon URL in the **probe URL** field. Use the full origin, for example `https://status.example.com`.
3. Enter a `viewer` token.
4. Add the Pages origin to the daemon configuration.

Add this key to the existing `risu:` block:

```yaml
risu:
  cors_origins:
    - https://yourname.github.io
```

An origin is exactly scheme plus host plus optional port. It has no path, no wildcard, and no trailing slash. For a project page under `https://yourname.github.io/uptime-risu/`, the origin is still `https://yourname.github.io`.

Reload the configuration after the change.

```console
$ kill -HUP <PID>
```

`risu.cors_origins` reloads on SIGHUP. `risu.listen`, `risu.data_dir`, `risu.concurrency`, `risu.script_concurrency`, `risu.networking.read_timeout`, `risu.networking.idle_timeout`, and `risu.networking.outbound_source_address` need a restart.

CORS is not authentication. The browser can read the response, but every request still needs a bearer token.

If the Pages site uses HTTPS, the daemon URL must also use HTTPS. A browser blocks an HTTP request from an HTTPS page (mixed content).

---

## 6. Operations

### Dry run

```console
$ ./bin/risu probe --config ./risu.yaml
risu: probing 2 of 3 monitors (concurrency 8)
risu: probe result — evaluated from raw checks, not recorded state

  ID              STATE      CLASS               LATENCY   DETAIL
  example-web     UP         ok                  246ms
  hosts-file      UP         ok                  1ms

  web             UP         all                           2 of 2 UP · floor 2, quorum 2
```

`risu probe` opens no database and sends no notification. It exits `1` when a probed monitor is `DOWN`.

### Read the state

Point the CLI at the daemon once, then reuse the environment.

```console
$ export RISU_URL=http://127.0.0.1:8080
$ export RISU_TOKEN=change-me-dashboard-0000000000000000
$ ./bin/risu status
$ ./bin/risu status --tree
```

The same data is available over the API.

```console
$ curl -fsS -H "Authorization: Bearer $RISU_TOKEN" "$RISU_URL/api/v1/monitors"
$ curl -fsS -H "Authorization: Bearer $RISU_TOKEN" "$RISU_URL/api/v1/groups"
$ curl -fsS -H "Authorization: Bearer $RISU_TOKEN" "$RISU_URL/api/v1/warnings"
```

`GET /api/v1/warnings` returns the warnings of the active configuration, including suppressed ones. `risu config validate` prints them, and the daemon prints them at startup when it rejects the configuration. A successful SIGHUP reload applies warnings but does not print them. The panel's warnings view shows them to a principal holding `warnings.read`.

### Reload

After you change a reloadable field, send SIGHUP to the daemon.

```console
$ kill -HUP <PID>
```

Under systemd, run `systemctl reload risud`. A structural error rejects the reload and keeps the last good configuration. A change to a restart-only field logs `reload rejected: restart required: ...`.

### Log level

```console
$ ./bin/risud -config ./risu.yaml -data ./data -log-level debug
```

The values are `debug`, `info`, `warn`, and `error`. The default is `info`.

### Backup

Stop the daemon only for a restore. A backup can run while the daemon is live.

```console
$ ./bin/risu backup --output ./backups/first.db --data ./data
risu: backup written (88.0 KiB, 3 monitors, 4 check rows)
```

`risu backup` uses SQLite `VACUUM INTO` and makes sure that the copy is valid. It refuses to overwrite an existing file. Do not copy `risu.db` with `cp` while WAL mode is active.

---

## 7. Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| The panel cannot reach the daemon | The browser origin is not in `cors_origins`, or it does not match exactly | Add the exact origin: scheme, host, and port. Send SIGHUP. |
| The panel fails only from the hosted page | Mixed content: an HTTPS page calls an HTTP daemon | Put the daemon behind HTTPS. Enter the HTTPS URL in the **probe URL** field. |
| A remote browser times out | A firewall blocks the port | Allow the proxy port. Do not open the loopback port. |
| `risu status` prints `authentication required` (exit `3`) | The token is missing, wrong, or not loaded | Pass `--token`, set `RISU_TOKEN`, or fix `~/.config/risu/client.toml`. Reload after a token change. |
| `risu status` prints `forbidden` (exit `3`) | The role or grant does not cover the resource | Use a token with a grant for that resource. |
| `risu config validate` exits `1` | A structural error | Read the path and stable identifier in the output. Fix that field. Use `--strict` to fail on warnings. |
| A push monitor stays `UNKNOWN` | No valid heartbeat reached the daemon | Use the exact URL `/api/v1/push/<id>`, the monitor `push` token, and GET or POST. |
| A push heartbeat returns `404` | The id is unknown, disabled, or not type `push` | Match the monitor `id` exactly. A push id must be one URL-safe segment. |
| A group is `DOWN` | The `all` policy with one member `DOWN` | Read the member rows. Fix the failed member, or change the policy. `roll_up: true` (default) opens one group incident and suppresses child alerts. |
| `risud` exits with `address already in use` | Another process owns the port | Stop that process, or start with `-listen 127.0.0.1:8081`. |

---

## 8. Smoke checklist

- [ ] `risu config validate --config ./risu.yaml` exits `0`.
- [ ] `risu probe --config ./risu.yaml` reports `example-web` and `hosts-file` as `UP`.
- [ ] `risud` starts and logs `msg=listening`.
- [ ] `curl -fsS http://127.0.0.1:8080/` returns the panel HTML.
- [ ] `risu status` shows the `web` group as `UP`.
- [ ] A bare GET heartbeat returns `OK`, and `backup-heartbeat` becomes `UP`.
- [ ] `GET /api/v1/warnings` returns only warnings that you accept.
- [ ] `risu backup` writes a file and reports `backup written`.

For more depth, read `docs/development/cli.md` for the command surface, `docs/deployment.md` for systemd, TLS, and retention, and `docs/development/spec.md` for the normative behavior.
