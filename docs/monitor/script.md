---
version: 0.4.0-alpha.4
---

# Script monitors

[Docs map](../README.md) → [Monitors](../monitor.md) → Script

A `script` monitor runs a local program. Exit `0` is healthy. See [spec.md §5](../development/spec.md#5-monitoring-engine) and [spec.md §5.3](../development/spec.md#53-script-execution-contract).

| Key | Type | Default | Required | Impact |
|---|---|---|---|---|
| `command` | string | none | yes | Executable path or name looked up in `PATH`. |
| `args` | list<string> | empty | no | Argument vector, passed verbatim with no word splitting. |

`allow_private` is not supported on a script monitor. Setting it to `true` is a configuration error.

## Example

```yaml
- id: backup-age
  type: script
  command: /opt/risu/checks/backup-age.sh
  args: ["--max-hours", "26"]
  timeout: 20s
```

## Execution contract

The daemon never uses a shell. Shell behavior requires an interpreter such as `/bin/sh` as `command`, with the script in `args`. A command that cannot start is a `config_error`, not a verdict from the script.

The child receives a small environment. Only `PATH`, `HOME`, `TMPDIR`, `LANG` and `LC_ALL` pass from the daemon. No other variable is forwarded.

The child starts in its own process group on unix. A timeout or cancellation kills the whole group. `stdout` and `stderr` are captured separately. Each stream retains 64 KiB and drops the rest. On failure, `stdout` is the diagnostic, and `stderr` is used only when `stdout` is empty.

## Dependencies and trust

A missing or non-executable command gives `exec.missing_dependency` at load. The check then produces `config_error` at run time. Custom scripts are trusted administrator code. The daemon cannot redact arbitrary text that a script prints.

## Classification

| Outcome | `result_class` |
|---|---|
| Exit `0` | `ok` |
| Exit `1` | `assertion_failed` |
| Any other non-zero exit | `assertion_failed` |
| Terminated by a signal | `assertion_failed` |
| Cannot start: absent, not executable, bad interpreter, spawn failure | `config_error` |
| Timeout, or killed by the daemon | `timeout` |
| Any other fault, or a panic | `internal_error` |

Metadata: `rich_metadata: json` records the top-level string, number and boolean keys of stdout. See [Metadata](metadata.md).

Related: [Common fields](common.md) · [HTTP](http.md) · [TLS](tls.md) · [TCP](tcp.md) · [ICMP](icmp.md) · [DNS](dns.md) · [Push](push.md) · [State](state.md) · [Metadata](metadata.md)
