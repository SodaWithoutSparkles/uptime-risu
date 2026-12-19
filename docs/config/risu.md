---
version: 0.4.0-alpha.1
---

[Docs map](../README.md) → [Configuration](../config.md) → risu

# The `risu:` block

The `risu:` block is optional. `concurrency`, `script_concurrency`,
`overdue_grace` and the two `networking` timeouts have built-in defaults. The
other keys have no built-in default, because a default listen address or data
directory can override a deployment choice.

| Key | Type | Default | Required | Reload | Impact |
|---|---|---|---|---|---|
| `name` | string | `""` | Optional | Yes | Probe display name. Used by the state view and notification templates. An empty name reports as `local`. Presentation only. |
| `listen` | string | `""` | Optional | No | Bind address, `host:port`. The host may be empty (`:8080`). The port must be numeric and in `1`–`65535`; `0` is also accepted and asks the kernel for an ephemeral port. A value that `net.SplitHostPort` rejects, or a port outside `0`–`65535`, is `risu.listen_invalid`. `-listen` wins. With neither set, `risud` uses `127.0.0.1:8080`. |
| `data_dir` | string | `""` | Optional | No | Directory for `risu backup` and `risu db`. The precedence is in the notes below. If the path exists it must be a directory; if it does not, its parent must exist and be a directory. Either the path or its parent must have the owner write bit. Otherwise the loader records `config.data_dir_unwritable` as a **warning** and the configuration still loads. |
| `concurrency` | integer | `8` | Optional | No | Maximum checks in flight. Must be between `1` and `64`; outside that range is `risu.concurrency_out_of_range`. |
| `script_concurrency` | integer | `2` | Optional | No | Maximum checks in flight that spawn a child process. Must be greater than `0`. |
| `timezone` | string | `""` | Optional | Yes | Stored and rendered by `risu config show`. The value must be one `time.LoadLocation` accepts (an IANA zone such as `UTC` or `Asia/Hong_Kong`); an unknown zone is `risu.timezone_invalid` and the configuration is rejected. This build does not use it to reschedule checks. |
| `cors_origins` | list of strings | `[]` | Optional | Yes | Exact browser origins allowed to call the API cross-origin. An empty list sends no CORS headers. |
| `public_url` | string | `""` | Optional | Yes | Externally reachable origin, advertised as `probe.public_url` in `/state` and `/status`. The panel uses it for the push ingest URL. An origin only: scheme, host and optional port. No path, query, fragment or userinfo. At most 512 bytes. Presentation only. |
| `overdue_grace` | duration | `5s` | Optional | Yes | How long past `next_check_at` the panel waits before flagging a monitor overdue. `0` disables the grace. At most `1h`. Advertised as `probe.overdue_grace_ms`. Presentation only. |
| `networking.read_timeout` | duration | `30s` | Optional | No | Deadline for one inbound request, headers and body. Must be between `10s` and `10m`; outside that range is `risu.read_timeout_out_of_range`. |
| `networking.idle_timeout` | duration | `2m` | Optional | No | How long an idle keep-alive connection stays open between requests. Must be between `5s` and `1h`; outside that range is `risu.idle_timeout_out_of_range`. |
| `networking.outbound_source_address` | string | `""` | Optional | No | Default source address every outbound check and webhook delivery binds. An IP literal: IPv4, or IPv6 with an optional non-empty `%zone`. `""` uses the route default. A hostname, malformed literal, unspecified, multicast or limited-broadcast address is `risu.outbound_source_address_invalid`. A zoned value a `dns` monitor would inherit is `risu.outbound_source_address_zone_unsupported`. |

## Networking

```yaml
risu:
  networking:
    read_timeout: 30s   # inbound request (headers + body); default 30s
    idle_timeout: 2m    # inbound keep-alive; default 2m
    outbound_source_address: ""   # default egress for checks and webhooks
```

The `networking` block sets the two inbound HTTP server timeouts and the
outbound source-address default. An absent block, or `networking: {}`, resolves
to the defaults.

`read_timeout` bounds one request from its first byte to its last body byte, so
a client that stalls mid-body cannot hold a handler open. It must be between
`10s` and `10m`. The lower bound is not arbitrary: the server's
`ReadHeaderTimeout` is fixed at `10s`, and the read deadline covers the headers
too, so a shorter read timeout would expire before the headers could arrive. A
value outside the range is `risu.read_timeout_out_of_range`.

`idle_timeout` is how long a kept-alive connection may sit idle between
requests. It must be between `5s` and `1h`; outside that range is
`risu.idle_timeout_out_of_range`.

A value that is not a duration is `config.invalid_value`. An unknown key under
`networking` is still an unknown-field error.

Both timeouts are configured once, when the HTTP server is built. They do not
affect outbound checks, and they do not close an established SSE stream: an SSE
response is written, not read, and the connection is not idle while the handler
is running.

### Outbound source address

`outbound_source_address` is the default source address for every outbound
connection the daemon makes: `http`, `tcp`, `tls`, `icmp` and `dns` checks, and
every webhook delivery. A monitor can override it with its own `source_address`;
there is no per-destination key for webhooks, so they always inherit this value.

The value must be an IP literal — an IPv4 address, or an IPv6 address with an
optional `%zone` such as `fe80::1%eth0`. A zone must be non-empty and free of
`%`, whitespace and `/`. A hostname is rejected: a source is a local address,
not a name to resolve. An unspecified address (`0.0.0.0`, `::`, or an
IPv4-mapped form) is rejected too: binding it is a wildcard bind, so the route
would choose the source and the configured value would be silently ignored.
Multicast addresses and the limited broadcast address `255.255.255.255` are
rejected for the same reason: Linux clears the transmit source for such a bind.
`""` (the default) uses the kernel's route default. A bad value is
`risu.outbound_source_address_invalid`, and the diagnostic never echoes your
input.

A `%zone` must name an existing interface when the check runs: an interface
name such as `eth0`, or a numeric interface index. A zone that names neither is
`config_error`. `dig -b` cannot bind a scoped address, so a zoned global source
is rejected at load with `risu.outbound_source_address_zone_unsupported` when
any `dns` monitor would inherit it.

If every nameserver in the host's `/etc/resolv.conf` is a loopback address —
for example systemd-resolved's `127.0.0.53` stub — a configured non-loopback
source address cannot resolve names: the stub discards queries that arrive from
a non-loopback source, so hostname checks and webhook deliveries may time out.
When at least one effective source is not a loopback address, global or
per-monitor, the loader records `networking.source_binding_loopback_resolver` as
an environmental **warning** and the configuration still loads. Loopback sources
are unaffected: the stub answers those. Configure a non-loopback resolver or
remove the binding. Like `config.data_dir_unwritable`, this identifier describes
the host, so it is not accepted in `warnings.suppressed`.

The source fixes the address family. A hostname the check must resolve — a
target, or a DNS monitor's `server` — is resolved through the bound source, and
the selected answer shares the source's family: an IPv4 source uses the IPv4
answer, an IPv6 source the IPv6 answer. If no answer has that family the check
is `unreachable`, before a socket, `ping` or `dig` is used.

Limits:

- The address must exist on the host when the check runs. If it does not, the
  bind fails and the check is `config_error`, not `unreachable`. Only a failure
  of the bind itself counts: a connect error that carries the same errno is a
  routing fault and is classified as such.
- Binding forces egress from that address. It does not create a route, add an
  address to an interface, or change the destination policy.
- `script` and `push` monitors cannot bind a source. Setting `source_address` on
  one is a configuration error.
- Binding a device/interface name instead of an address is future work.

`outbound_source_address` is restart-only. A reload that changes it is rejected
and the last-known-good configuration keeps running.

## Restart and reload

`listen`, `data_dir`, `concurrency`, `script_concurrency`,
`networking.read_timeout`, `networking.idle_timeout` and
`networking.outbound_source_address` are restart-only. A reload that changes one
is rejected, and the last-known-good configuration keeps running. See
[reload.md](reload.md).

`name`, `timezone`, `cors_origins`, `public_url` and `overdue_grace` are
reloadable. A `name`, `public_url` or `overdue_grace` change is presentation
only and does not bump `config_generation`. The next snapshot carries the new
`public_url` and `overdue_grace_ms`.

`concurrency` bounds all checks at once. A larger `script_concurrency` is
accepted and is unreachable.

## Data directory

`risu backup` and `risu db` use `--data`, then `$RISU_DATA`, then
`risu.data_dir`, then `/var/lib/risu`. `risud` itself uses `-data`, then
`$RISU_DATA`, then `/var/lib/risu`. See [cli.md](../development/cli.md).

## CORS origins

`cors_origins` uses exact origins, not patterns. Normalization lowercases the
scheme and host, removes a default port (`:80` for `http`, `:443` for `https`)
and strips a trailing slash.

Wildcards, user information, paths, queries and fragments are rejected. The
list holds at most 32 origins after normalization. Each raw entry and each
normalized origin is at most 512 bytes. Two spellings of the same origin are a
duplicate-entry error.

An empty list sends no CORS headers. CORS is a transport permission, not
authentication.

## Public URL

`public_url` tells the panel which origin external callers use to reach this
probe. The panel shows it in the push ingest URL for a push monitor. It is also a
field of the `probe` object in `/state` and `/status`.

The value is an origin: scheme, host and optional port. Normalization is the
same as for `cors_origins`: the scheme and host are lowercased, a default port
is removed, and a trailing slash is stripped. A path, query, fragment, user
information or wildcard is an error. The raw value and the normalized origin are
each at most 512 bytes.

An empty value means that no public URL is configured, and the snapshot omits
the field. The panel then uses its own API origin for the push URL.

`public_url` is not a redirect and not an access control. It only changes the
displayed URL.

## Overdue grace

`overdue_grace` is how long past `next_check_at` the panel waits before it
flags a monitor as overdue. The default `5s` absorbs scheduling jitter, so a
check that starts a moment late is not reported as missed.

The grace suppresses the flag only. The panel still reports the true lateness
(`now - next_check_at`), so a monitor flagged after the grace shows the full
delay, not the delay minus the grace. `0` disables the grace: a monitor is
overdue as soon as `next_check_at` has passed.

A value above `1h` is rejected. The grace is presentation only: it never
changes a check, a state transition, a fingerprint or `config_generation`.
