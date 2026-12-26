---
version: 0.4.0-alpha.2
---

[Docs map](../README.md) → [Configuration](../config.md) → merge

# Merge and load order

One path is one file, or one directory of top-level `*.yaml` and `*.yml` files.
A directory loads its files in filename sort order and merges them into one
tree. Subdirectories are ignored. A directory with no YAML file is an error.

A file holds exactly one YAML document. An empty file contributes nothing.

The spec allows a directory of YAML files merged into one configuration tree ([spec §2.3](../development/spec.md#23-technology-choices)); the per-block rules below are defined by this page and enforced by `internal/config`.

## Merge rules

| Value | Rule |
|---|---|
| Scalar keys under `risu:`, `defaults:`, `retention:`, `access.public_status` and `notifications` | A later file overrides a key it declares. A key the later file omits keeps the earlier value. |
| `notifications.incidents` | Merged per key. |
| `risu.cors_origins` | A later file replaces the whole list. An explicit `[]` clears it. |
| `monitors`, `groups`, `notifications.destinations`, `access.tokens`, `warnings.suppressed` | Append in file order. |
| Duplicate monitor id | Error `monitor.duplicate_id`. |
| Duplicate group id, or a group id equal to a monitor id | Error `group.duplicate_id`. |
| Duplicate token name | Error `access.duplicate_token`. |
| Duplicate destination id | Error `notification.duplicate_id`. |
| Access grants | Resolved after the whole merge, so a grant can name a resource from any file. |

## Top-level only

Merge operates on top-level blocks. Two files cannot contribute fields to one
monitor, group, token or destination. A repeated sequence item is a duplicate
error, not a merge.

A structural error in any file rejects the whole configuration.

## Load order

`risu config path` prints the resolved file list, one path per line. For a
directory it prints every `*.yaml` and `*.yml` entry in load order. See
[cli.md](../development/cli.md).

`risu config validate`, `risud -check` and `risu config show` read the files in
the same order.

Validation exit codes:

| Command | Clean | Structural error | Warnings only | Path unreadable |
|---|---|---|---|---|
| `risu config validate` | `0` | `1` | `0` (`1` with `--strict`) | `2` |
| `risud -check` | `0` | `2` | `0` | `2` |
