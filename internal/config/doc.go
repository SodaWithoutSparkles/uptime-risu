// Package config loads, merges, resolves and validates a node's configuration
// (§4). It is the single configuration path in the system: `risud` startup, the
// debounced SIGHUP reload and `risu config validate` all call Load, so a
// configuration that validates here is one the daemon accepts (§4.2, §19.2).
//
// # Input
//
// Load takes a file or a directory. A directory's *.yaml and *.yml files are
// read in filename order and merged into one tree: mappings deep-merge with the
// later file winning per key, and sequences append in file order (§2.3).
//
// Decoding is strict: an unknown key is a structural error, not a silent no-op
// (§4.2 step 2, "validate syntax and references").
//
// # Structural errors versus environmental warnings
//
// The distinction is load-bearing and is preserved here and in the tests
// (§4.2, §4.3):
//
//   - A structural error rejects the whole configuration: Load returns a nil
//     *Config and the last-known-good configuration stays active.
//   - An environmental warning accepts the configuration: it is recorded with
//     its stable ID, and Diagnostic.Suppressed is set when the node suppressed
//     it. Suppressed warnings are never hidden (§4.3).
//
// A missing executable is environmental by design: reporting it as an error
// would let one broken script path block the reload of every other monitor
// (§4.2).
//
// # Notifications, access control and retention
//
// The `notifications:` (Phase 4, §9) block is resolved here: destinations,
// incident rules, coalescing and rate-limit settings, with the documented
// defaults applied even when the section is absent. The `access:` (Phase 6,
// §11) block is resolved here too: bearer-token credentials with one built-in
// role each and resource grants, plus the public-status switch. Its secrets are
// resolved at load from `token`, `token_file` or `token_env` and kept in memory
// only; a credential whose secret cannot be resolved is a structural error.
// A configuration that omits `access:` is valid and fail-closed: no tokens and
// no public status. The `retention:` (Phase 7, §8) block resolves the tiered
// retention periods and the cleanup/rollup cadence, with the documented defaults
// applied when the section or a key is absent; a zero period means keep forever.
//
// Other sections the spec names but does not yet schema — storage settings
// (§4.1) — surface as unknown fields, which is the honest Phase 0 answer.
//
// # Fields the spec names but does not key
//
// The spec describes HTTP behaviours that have no configuration key anywhere in
// the document (redirect policy, request/response body limits, TLS certificate
// expiry reporting, §5.2), a per-monitor notification route (§5.1), and no YAML
// shape at all for WEIGHTED child weights (§6.2). This package does not invent
// keys for them: HTTP carries only the fields the spec spells out, there is no
// notification-routing field, and weights are read from a group-level
// `weights:` map, which is the shape the frozen API for this package assumes.
package config
