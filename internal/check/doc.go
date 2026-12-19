// Package check implements monitor checkers. A checker turns a monitor's
// type-specific configuration into an Outcome: whether the target is healthy
// and, when it is not, a ResultClass diagnostic per §5.4.3.
//
// The load-bearing rule (§5.4.3) is that an execution error is not a distinct
// state: a failed check is OK=false with a Class that explains why, and every
// non-ok class is reported as DOWN by the state machine. The class never
// changes state; it is a diagnostic.
//
// The package implements the six actively checked monitor types of §5.2:
// HTTP/HTTPS, TCP, ICMP (through the host's `ping`, never a raw socket), DNS
// (through the host's `dig`, never its own resolver), TLS (an in-process
// handshake against the system trust store) and script. A checker
// that cannot classify an optional part of its work reports it through
// Outcome.Warning: the warning is diagnostic and never changes OK or Class
// (§5.5).
//
// A checker is a pure function of its inputs and its context: it holds no
// package-level mutable state and is safe for concurrent use. It never takes a
// clock — the engine stamps the observation time — and it never reads more of a
// response body than it was told to (§3.1: bounded concurrency, deadlines,
// response-body limits). Deadlines are enforced twice, by the caller's context
// and by the per-request client timeout, so a check can never hang the
// scheduler.
package check
