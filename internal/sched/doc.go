// Package sched owns admission control for check execution.
//
// The scheduling loop itself — per-monitor intervals, due-time selection, lag
// accounting and the rule that a missed interval is skipped rather than queued
// (§7) — lives in internal/engine. This package is the one piece of that
// policy that must be shared by every execution path: the two-cap concurrency
// limiter.
//
// # Two caps, measured separately
//
// §3.1 splits the resource target in two. The 100 MB target is risud's own
// resident set; child processes spawned by script, ICMP and DNS checks (bash,
// curl, jq, ping, dig) are charged to the container cgroup, not to that target. A
// configuration that keeps the daemon comfortably inside its RSS budget can
// still exhaust the container limit, so concurrency is bounded separately for
// the same reason:
//
//   - risu.concurrency bounds every check in flight;
//   - risu.script_concurrency bounds the subset that spawns a child process.
//
// The second cap does NOT reserve slots out of the first. Subprocess checks
// draw from both budgets: a subprocess acquisition consumes one global slot
// and one subprocess slot, while an HTTP or TCP check consumes only a global
// slot. Reserving capacity for children would leave global slots idle whenever
// no script or ICMP check is running, and §3.1's concern is peak subprocess
// memory, not a guarantee that children can always run. A non-subprocess check
// may therefore occupy a slot a subprocess check would have used; that is
// intended, and the caller's due-time selection decides which check runs late
// (§7).
//
// # Semantics
//
// TryAcquire is non-blocking: it admits or refuses immediately, so the caller
// can pick the next due monitor instead of parking a goroutine on a saturated
// slot. Missed intervals are skipped by the scheduler, never queued here
// (§7). The limiter starts no goroutines, uses no channels and has no clock; it
// is a pair of counters under one mutex. A refused acquisition is not an error
// and has no side effect.
//
// Occupancy is reported by InUse for observability and tests. Admission is
// independent of check type: the caller states whether the check spawns a
// child, because only it knows (ICMP, DNS and script do; HTTP, TCP and TLS do
// not).
package sched
