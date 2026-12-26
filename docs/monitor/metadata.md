---
version: 0.4.0-alpha.2
---

# Metadata, history and scheduling

[Docs map](../README.md) → [Monitors](../monitor.md) → Metadata

`rich_metadata` records extra result values. It changes recorded metadata only. It never changes `result_class` or state. See [spec.md §5.5](../development/spec.md#55-rich-metadata).

| Type | Keys recorded |
|---|---|
| `http` | The top-level string, number and boolean keys of the response body. Requires `rich_metadata: json`. |
| `tcp` | none |
| `icmp` | `icmp_min_ms`, `icmp_avg_ms`, `icmp_max_ms`, and `icmp_mdev_ms` when reported. Requires `rich_metadata: icmp`. |
| `dns` | `dns_status`, `dns_flags`, `dns_answer_count`, `dns_answers`, `dns_server`, `dns_protocol`, and `dns_query_ms` when both timestamps exist. Requires `rich_metadata: dns`. |
| `tls` | `tls_subject`, `tls_issuer`, `tls_not_before`, `tls_not_after`, `tls_days_remaining`, `tls_serial`, `tls_dns_names` and `tls_version`. Requires `rich_metadata: tls`. |
| `script` | The top-level string, number and boolean keys of stdout. Requires `rich_metadata: json`. |
| `push` | The keys named by `push.extract` |

## Accepted values

| Value | Effect |
|---|---|
| `false`, `off`, `none`, empty | Off. This is the default. |
| `csv` | Not supported. `monitor.rich_metadata_csv_unsupported` rejects the configuration on every monitor type. |
| `json` | Records the top-level scalar keys of the HTTP response body or the script's stdout. Accepted only on `http` and `script` monitors. |
| `icmp` | Records the `icmp_*` keys. Requires `icmp_dialect`. |
| `dns` | Records the `dns_*` keys. |
| `tls` | Records the `tls_*` keys. |

Matching ignores case and surrounding space. Malformed, truncated or duplicate-key JSON records a warning and no keys. A partial extraction records a warning and keeps the values that fit. A push monitor cannot use `rich_metadata`.

## JSON contract

`rich_metadata: json` is accepted only on `http` and `script` monitors. The input is the response body, or the script's stdout, read within the existing limit (64 KiB).

- The input must be exactly one complete JSON object. Surrounding whitespace is allowed; trailing data is not.
- Top-level string, number and boolean values are copied. Nested objects and arrays are not flattened, and null is not recorded.
- A skipped null or compound value records the `metadata.json_partial` warning. The other values are still recorded.
- Malformed, truncated or duplicate-key JSON (a duplicate at any nesting depth), a non-object document, or trailing data records the `metadata.json_invalid` warning with no keys. A truncated capture is refused even when the retained prefix happens to parse. Whenever `rich_metadata: json` is set — even when body assertions are also configured — a failing status keeps its status verdict on a body-read error: a timeout or context cancellation records no `metadata.json_invalid` warning, while a non-timeout, non-cancellation body-read error records `metadata.json_invalid` without altering the verdict. For an accepted status with no body assertion (a metadata-only body read), a non-timeout, non-cancellation body-read error records `metadata.json_invalid` without altering the verdict, whereas a timeout or context cancellation fails the check.
- Numbers keep their literal text and precision. `9007199254740993` stays itself; it is never rounded through a float.
- Serialisation uses a deterministic key order.
- A key named `state`, `result`, `ok` or similar is ordinary data. Metadata never changes `result_class` or state.
- Extraction warnings are per-check and log-only, like the ICMP dialect warning. They do not appear in `/api/v1/warnings`; that endpoint holds configuration warnings.

Caps are applied before the value is stored:

| Limit | Value | On breach |
|---|---|---|
| Keys per result | 32 | The first 32 keys in sorted order are kept; `metadata.json_partial`. |
| One encoded value | 1 KiB | The value is dropped, not truncated; `metadata.json_partial`. |
| Whole encoded object | 8 KiB | Keys are considered in sorted order and dropped when the object would exceed the cap; `metadata.json_partial`. |

The engine's metadata serializer also enforces the 8 KiB total cap. The history API cap is a second guard, not a substitute: a stored row above 8 KiB would not be published at all.


## Type compatibility

The extractor must match the monitor type:

| Monitor type | Allowed `rich_metadata` |
|---|---|
| `http`, `script` | off, `json` |
| `icmp` | off, `icmp` |
| `dns` | off, `dns` |
| `tls` | off, `tls` |
| `tcp` | off |
| `push` | off; use `push.extract` |

Anything else is `monitor.rich_metadata_unsupported` and rejects the configuration. An extractor the type cannot run would silently record nothing, so the loader refuses it instead. `csv` is never allowed: it is `monitor.rich_metadata_csv_unsupported` on every type.

## History projection

Read metadata from the history projection:

```text
GET /api/v1/history?kind=monitor&resource=<id>&include=results
```

The live result stream ([spec.md §10.3](../development/spec.md#103-sse-requirements)) is not a metadata source. A `result` frame carries `at`, `result_class`, `latency_ms`, `error`, `monitor_id`, `state` and `next_check_at`, but it never carries `metadata`. Use the history projection above to read recorded metadata.

| Limit | Value |
|---|---|
| Results page, default | 50 |
| Results page, maximum | 200 |
| `include=results` requirement | `resolution=auto`, the default |
| Query window, maximum | 90 days |
| Stored metadata per result, engine cap | 8 KiB. The serializer drops keys in sorted order until the object fits. |
| Stored metadata per result, API cap | 8 KiB. An oversize stored value is omitted from the projection. |
| JSON keys per result | 32 |
| JSON value, JSON encoding | 1 KiB |
| Push keys per heartbeat | 32 |
| Push value, JSON encoding | 1 KiB |
| Push POST body | 8 KiB |

DNS metadata fits itself below 8 KiB. The builder drops `dns_answers` first. It then drops optional fields until the map fits. `dns_answer_count` always survives.

TLS metadata also stays below 8 KiB. The builder drops `tls_dns_names` first, then the other optional fields. `tls_days_remaining` and `tls_version` always survive.

## Panel

The panel shows metadata only for a push monitor. The extras column of the results table renders sorted `key=value` pairs on one line. For other monitor types the results table has no extras column.

## Scheduling impact

| Change or condition | Effect |
|---|---|
| New monitor, or a monitor newly enabled | Due immediately. Its first execution reports no scheduler lag. |
| `interval`, `timeout` or `max_age` change | Next check is `max(now, last observation + new interval)`. A never-observed monitor is due now. |
| Disabled monitor | Not scheduled. Not aged. `EXCLUDED` from parent evaluation. |
| Push monitor | Never scheduled. No `next_check_at`, no scheduler lag, no latency. |
| Missed interval | Skipped, not queued. A monitor has at most one pending execution. |
| Saturated slot | The check runs late once. The delay is visible as `next_check_at` and scheduler lag. |
| Child-process cap | `icmp`, `dns` and `script` also take a `risu.script_concurrency` slot. Default `2`. |
| All checks | Bounded by `risu.concurrency`. Default `8`. |

The scheduler sets `next_check_at` to `start + interval` when the check starts, not when it finishes. A long check does not build a catch-up queue. See [spec.md §7](../development/spec.md#7-scheduling-and-concurrency).

Related: [Common fields](common.md) · [HTTP](http.md) · [TLS](tls.md) · [TCP](tcp.md) · [ICMP](icmp.md) · [DNS](dns.md) · [Script](script.md) · [Push](push.md) · [State](state.md)
