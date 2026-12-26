## uptime-risu public alpha

Run a self-hosted uptime monitor with a built-in dashboard, SQLite history
and incident notifications. Try a TCP, HTTP or push monitor and let us know
how setup and recovery work on your server.

- Start with the [quick start](https://github.com/sodawithoutsparkles/uptime-risu#quick-start) and [onboarding guide](https://github.com/sodawithoutsparkles/uptime-risu/blob/main/docs/onboarding.md).
- Download `risud` and `risu` for your Linux architecture. The daemon includes the dashboard. Use `risuc` for read-only access.
- Check the downloads against `SHA256SUMS` and follow the [deployment guide](https://github.com/sodawithoutsparkles/uptime-risu/blob/main/docs/deployment.md).

Configuration, APIs and database schemas may change during alpha. Back up
your configuration and run `risu backup` before upgrading. An older binary
may require a pre-upgrade database restore. Keep independent monitoring for
critical services.

**Upgrading from before 0.4.0-alpha.3?** The ID `history` is now reserved
for the public history endpoint. Even an unpublished monitor or group with
that ID prevents startup. [Rename it and update references](https://github.com/sodawithoutsparkles/uptime-risu/blob/main/docs/deployment.md#upgrading-to-040-alpha3)
before restarting. The new ID starts its own history.

Please [report bugs](https://github.com/sodawithoutsparkles/uptime-risu/issues/new/choose)
with the version and a redacted reproduction. Report security issues
[privately](https://github.com/sodawithoutsparkles/uptime-risu/security/policy).
