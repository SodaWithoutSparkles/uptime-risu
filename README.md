# uptime-risu

A lightweight, self-hosted uptime monitor for one host. `risud` runs the checks,
stores state in SQLite, evaluates hierarchical groups, sends notifications, and
serves the API and a static panel. `risu` is the operator CLI; `risuc` is the
read-only client for scripts and cron.

## Documentation

- [Documentation map](docs/README.md) — entry points by goal.
- [Onboarding](docs/onboarding.md) — guided first run.
- [Deployment](docs/deployment.md) — systemd, reverse proxy, retention, backup.
- [Configuration](docs/config.md) and [monitors](docs/monitor.md) — every key and type.
- [CLI reference](docs/development/cli.md) — commands, flags, exit codes.
- [HTTP API](docs/api.md) — routes, permissions, projections.
- [Specification](docs/development/spec.md) — normative behavior.

## Install

Release builds are static Linux binaries for `amd64` and `arm64`. To build from
source:

```console
$ npm ci --prefix panel
$ make panel
$ make build
  build bin/risud
  build bin/risu
  build bin/risuc
```

Build the panel with Node.js 24 before compiling Go from a fresh checkout.
GitHub Releases include it in `risud` and as a standalone `risu-panel.tar.gz`.

## Quick start

Create a configuration file; [onboarding §2](docs/onboarding.md#2-first-configuration)
has a complete example. Then validate it and start the daemon:

```console
$ ./bin/risu config validate --config ./risu.yaml
$ ./bin/risud -config ./risu.yaml -data ./data -log-level info
```

Open the panel at `http://127.0.0.1:8080/` and sign in with a configured token.
The daemon binds loopback by default; put a TLS reverse proxy in front of it for
remote access ([deployment](docs/deployment.md#reverse-proxy-and-tls)).

## CLI

```console
$ ./bin/risuc summary                 # one-line counts
$ ./bin/risuc status --tree           # nested group tree
$ ./bin/risuc uptime ID               # availability and coverage
$ ./bin/risu probe --only 'web-*'     # live checks without side effects
$ ./bin/risu backup --output /var/backups/risu.db
```

`risu` and `risuc` read a daemon URL and token from `--url`/`--token`,
`$RISU_URL`/`$RISU_TOKEN`, then `~/.config/risu/client.toml`.
See the [CLI reference](docs/development/cli.md).

## API

The daemon serves `GET /api/v1/state`, SSE at `GET /api/v1/events`, history and
incident routes, and the anonymous public-status route. Push monitors ingest
heartbeats at `GET/POST /api/v1/push/{id}`. See [API](docs/api.md).

## Security

Report vulnerabilities through GitHub private vulnerability reporting; see
[SECURITY.md](SECURITY.md).

## License

uptime-risu is licensed under the [Apache License 2.0](LICENSE). See
[NOTICE](NOTICE) for the authors’ attribution request.
