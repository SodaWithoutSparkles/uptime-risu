# Security Policy

## Scope

This policy covers the uptime-risu repository:

- `risud`, the monitoring daemon.
- `risu` and `risuc`, the command-line clients.
- The web panel embedded into the daemon binary.
- Handling of configuration files, API tokens, and token files.

Vulnerabilities in third-party dependencies should be reported upstream, but we
still want to know if a dependency issue affects uptime-risu in practice.

## Supported versions

| Version | Supported |
| ------- | --------- |
| 0.3.x   | Yes — security fixes |
| < 0.3   | No |

Only the latest patch release of a supported minor version receives fixes. If
you run a build from an older branch, reproduce the issue on 0.3.x first.

## Reporting a vulnerability

Use GitHub private vulnerability reporting: open the **Security** tab of this
repository and click **Report a vulnerability**. Do not open a public issue,
pull request, or discussion for a suspected vulnerability.

Private vulnerability reporting must be enabled by a repository maintainer in
**Settings → Security → Private vulnerability reporting**. If the button is not
available, contact a maintainer directly and ask them to enable it; do not fall
back to a public report.

What to expect:

- Acknowledgement within 7 days.
- Coordinated disclosure: we will agree a timeline with you. Please do not
  publish details before a fix is released, or before 90 days have passed,
  whichever comes first.

### Leaked secrets

If you find an exposed API token, password, or other credential, report it
privately using the same channel. Do not include the live secret in the report
text; describe where it is exposed instead. Rotate the credential immediately —
a leaked token is already compromised, and rotating it is faster than any fix we
can ship. Tokens supplied through `token_file` can be rotated by replacing the
file contents and sending `SIGHUP`; the daemon re-reads the file on reload. A
restart also works. `token_env` is read from the running process's environment,
so changing it requires a restart.

## Out of scope

The following are not treated as vulnerabilities in uptime-risu:

- Findings that require an already compromised host, account, or network
  position.
- Missing hardening flags or optional settings that the documentation already
  tells you to set.
- Denial of service caused by a self-hosted misconfiguration, such as an
  exposed instance with no authentication or a deliberately undersized host.
