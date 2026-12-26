# uptime-risu

Self-hosted uptime monitoring for a small Linux server. One daemon runs your
checks, stores history in SQLite, sends alerts, and serves a live dashboard.
You can see how long a service was available **and how much of that time
you actually observed**.

[Quick start](#quick-start) · [Alpha builds](https://github.com/sodawithoutsparkles/uptime-risu/releases) · [Documentation](docs/README.md) · [Report a bug](https://github.com/sodawithoutsparkles/uptime-risu/issues/new/choose)

> [!WARNING]
> **Public alpha.** Configuration, database schemas, and APIs may change.
> [Back up your database](docs/deployment.md#backup-and-restore) before
> upgrading and keep independent monitoring for critical services.

![The embedded dashboard shows two outages, 24-hour coverage, and recent latency for a checkout service.](docs/images/monitor.png)

*The screenshots use a local demo with synthetic service history.*

## What you can monitor

- **Services and scheduled jobs.** Check HTTP responses, TCP connections,
  TLS certificates, DNS answers, ICMP reachability, and local scripts.
  Send a [heartbeat](docs/monitor/push.md) from a backup job to catch a missed run.
- **Groups of dependencies.** Combine checks with `all`, `any`, quorum, or
  weighted policies. The dashboard explains which rule determined the verdict.
- **Incidents.** Deliver alerts and recoveries through webhooks or scripts.
  [Roll up child alerts](docs/config/notifications.md) during a parent incident
  or set a silence for planned maintenance.
- **Public status.** Publish selected resources on an optional status page.
  Control dashboard and API access with [scoped tokens](docs/config/access.md).

<details>
<summary>See why a three-region API reports degraded service</summary>

This group requires three healthy regions for full availability. Two remain
online, so the group meets its degraded floor while North is down.

![The API group shows East and West up, North down, and a degraded verdict with two of three members available.](docs/images/group.png)

</details>

## Quick start

On Linux, download `risud-linux-amd64` or `risud-linux-arm64` from
[Releases](https://github.com/sodawithoutsparkles/uptime-risu/releases).
Rename it to `risud` and run `chmod +x risud`. The dashboard is embedded.

<details>
<summary>Build from source instead</summary>

From the repository root, use Go 1.27.5 or later, Bun 1.3.14 or later, and Make.

```sh
bun install --frozen-lockfile --cwd panel
make panel
make build
cd bin
```

</details>

From the directory containing `risud`, run this local demo with Bash and
OpenSSL. It creates a private temporary directory and checks the dashboard
every 30 seconds. All traffic stays on loopback.

```bash
(
  set -eu
  umask 077
  demo=$(mktemp -d)
  openssl rand -hex 32 > "$demo/token"
  cat > "$demo/risu.yaml" <<YAML
risu:
  name: local-demo
  listen: 127.0.0.1:8080
monitors:
  - id: dashboard
    type: http
    url: http://127.0.0.1:8080/
    allow_private: true
    follow_redirects: false
    interval: 30s
access:
  tokens:
    - name: local
      role: admin
      token_file: "$demo/token"
YAML
  printf 'Demo directory: %s\nSign-in token: ' "$demo"
  cat "$demo/token"
  ./risud -config "$demo/risu.yaml" -data "$demo/data"
)
```

Open [127.0.0.1:8080](http://127.0.0.1:8080/), leave the probe URL blank,
and paste the sign-in token from your terminal. Keep the token private.
Select **dashboard** to see the first checks. Press Ctrl+C to stop the demo.

For a persistent setup, [add your own monitors](docs/onboarding.md#2-first-configuration),
[install a systemd service](docs/deployment.md#systemd-unit), and
[configure TLS](docs/deployment.md#reverse-proxy-and-tls) before exposing the
dashboard remotely. A self-check cannot alert you if the host itself stops.
Run a [dead-man's switch](docs/deployment.md#dead-mans-switch) on another host.

## Resource use

In a 5½-minute test on a 1-vCPU Linux VPS with 1.5 GB RAM, the daemon peaked
at **25.8 MiB of resident memory**. It ran 11 TCP checks every five minutes
and accepted one push monitor's heartbeats. This short run covered two
scheduled rounds and a restart. For larger workloads and the effects of
retention, see the [benchmark methodology](docs/development/benchmarks.md).

## Tools and documentation

| Tool | Purpose |
| --- | --- |
| `risud` | Run the probe, dashboard, and [HTTP API](docs/api.md) with live events. |
| `risu` | Validate YAML, run one-off checks, manage incidents, and take backups. |
| `risuc` | Query status, availability, and coverage from scripts or cron. |

[Configuration](docs/config.md) · [Monitor types](docs/monitor.md) · [Group policies](docs/config/groups.md) · [CLI reference](docs/development/cli.md) · [Specification](docs/development/spec.md)

## Feedback and credits

[Contributions](CONTRIBUTING.md) and alpha test reports are welcome.
Report suspected vulnerabilities privately using the [security policy](SECURITY.md).

Built by the [uptime-risu contributors](CONTRIBUTORS.md) and licensed under
[Apache 2.0](LICENSE). See [NOTICE](NOTICE) for the authors’ attribution request.
