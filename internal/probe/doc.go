// Package probe implements §19.3's live probe: every configured check runs
// exactly once, concurrently and bounded, with real timeouts, and the group
// tree is evaluated from those raw results alone (D20).
//
// # Structural guarantees
//
// §19.3 requires the guarantees to hold by construction, not by a runtime flag
// that could be bypassed. Two properties make that true here:
//
//   - The package imports only config, check, eval, sched, clock and model. It
//     NEVER imports store, bus, notify or engine, so a probe run has no
//     database handle to open, no notifier to construct, and no scheduler to
//     enqueue into. A future change that added one of those imports would fail
//     a test (TestProbePackageHasNoSideEffectDependencies) rather than silently
//     break the contract.
//   - Every decision is a pure function of the raw check outcomes: no
//     hysteresis, no staleness, no recorded state, no clock reads beyond the
//     report timestamp. The output answers "what would the tree look like right
//     now if every monitor had just run", and consumers label it as a probe
//     result so it is never confused with the daemon's recorded state.
//
// Consequently a probe may run concurrently with a live risud on the same node:
// it executes the same checks but cannot read or write daemon state (§19.3).
//
// # Scope
//
// Only enabled monitors run; a disabled monitor is never probed and never
// appears as a probed result (§5.4.5). Options.Only selects by path.Match glob
// (§19.3, cli.md), a malformed pattern is reported through Report.Err rather
// than silently matching nothing, and Report.Err is the only error channel: the
// frozen signature returns a Report, so an unusable invocation produces an
// empty Report carrying the error.
package probe
