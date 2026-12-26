# Split configuration example

This directory is one working configuration split into four files. Point the
CLI or the daemon at the directory instead of at a single file:

```console
$ ./bin/risu config validate --config ./examples/config.d
$ ./bin/risud --config ./examples/config.d -data ./data
```

## What the example checks

- `example-web` fetches `https://example.com` and asserts the body contains
  `Example Domain`, so one probe covers DNS, TCP, TLS and HTTP.
- `example-tls` completes a verified TLS handshake with `example.com:443`. The
  chain and the name must verify with the system roots, and the certificate must
  have at least 7 days left. It needs no external binary. The `tls_*` metadata
  is returned the same way as the ICMP stats.
- `cloudflare-icmp` pings `1.1.1.1` four times. With iputils-style `ping` the
  extracted min/avg/max/mdev are stored on each check result and returned by
  `GET /api/v1/history?kind=monitor&resource=cloudflare-icmp&include=results`;
  `risu history` shows availability only. The dialect must match the host:
  busybox hosts need `icmp_dialect: busybox`, because a declared `iputils`
  dialect yields no stats from busybox output.
- `cloudflare-tcp` opens a TCP connection to `1.1.1.1:443`; a completed
  connection is the whole assertion. `example-dns` resolves `example.com` to an
  `A` record through the system resolver. It needs `dig` from BIND 9.18 or later,
  because the check uses `+yaml`. The extracted dig fields are returned the same
  way as the ICMP stats. `backup-heartbeat` waits for a push heartbeat, and
  `hosts-file` runs a safe `/bin/sh` script.

## Load order

Only top-level `*.yaml` and `*.yml` files are read. Subdirectories are ignored,
and there is no recursion. Files load in plain filename sort order, which is
why they carry number prefixes (`00-`, `10-`, ...). Add a new file with a
number that puts it in the order you want.

## Merge rules

- Scalar keys under `risu:`, `defaults:`, `retention:`, `access.public_status`,
  `access.public_status_cache_ttl` and `notifications` are overridden per key by a later file. A key the later
  file omits keeps the earlier value.
- Sequences append in file order: `monitors`, `groups`, notification
  destinations, access tokens and `warnings.suppressed`.
- `risu.cors_origins` is a sequence under a scalar key, so a later file
  replaces the whole list. An explicit `[]` clears it.
- Duplicate monitor ids, group ids and token names are errors, not overrides,
  including a duplicate inside one file. A duplicate monitor or group id
  reports the first declaration as `file:line`. A duplicate token name reports
  the location of the second token (`access.duplicate_token`).
- Access grants are resolved after the whole merge. A token in `10-access.yaml`
  may grant a monitor declared in `20-monitors.yaml`.

## Check the result

```console
$ ./bin/risu config path --config ./examples/config.d      # files in load order
$ ./bin/risu config validate --config ./examples/config.d  # validate the merge
$ ./bin/risu config show --config ./examples/config.d      # resolved config, secrets redacted
```

The three access tokens are fake `change-me-...` placeholders. The push token
in `20-monitors.yaml` is a fixed test value. Replace both before you run the
daemon.
