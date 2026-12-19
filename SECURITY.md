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

During the public alpha, security fixes target the latest alpha build. Include
the affected version or commit in your report, even if you are running an older
build. There is no need to reproduce a suspected vulnerability on a live service.

## Reporting a vulnerability

Use [GitHub private vulnerability reporting](https://github.com/sodawithoutsparkles/uptime-risu/security/advisories/new)
or choose **Security → Report a vulnerability** in the repository. If reporting
is unavailable, ask a maintainer to enable it without disclosing any details.
Keep vulnerability reports out of public issues, pull requests, and discussions.

Include the affected component, the impact, and steps to reproduce with
synthetic data. Remove live credentials, private targets, and identifying
information from all examples and attachments.

We aim to acknowledge reports within 7 days. We will coordinate a disclosure
timeline with you. Please wait until a fix is released or 90 days have passed,
whichever comes first, before publishing details.

### Leaked secrets

Rotate exposed credentials immediately. Report the location of the leak
privately without copying the credential into the report. For uptime-risu
access tokens, update the literal token or token file and send `SIGHUP` to
reload. For `token_env`, update the environment and restart the daemon.
See the [deployment guide](docs/deployment.md) for rotation instructions.

## Out of scope

The following are not treated as vulnerabilities in uptime-risu:

- Findings that require an already compromised host, account, or network
  position.
- Missing hardening flags or optional settings that the documentation already
  tells you to set.
- Denial of service caused by a self-hosted misconfiguration, such as an
  exposed instance with no authentication or a deliberately undersized host.
