// Package stale is the staleness pass: the sole writer of no-check
// transitions (§5.4.4, §5.4.6 invariant 8, D5).
//
// Every other transition in the system is produced by a completed check
// (§3.2). This package is the single named exception: on a fixed short cadence
// it asks the engine to expire observations whose max_age has passed and write
// the resulting UNKNOWN transitions, without executing a check. It is a
// distinct component so that the exception stays auditable, and it is
// deliberately unreachable from the check, scheduler, storage and notifier
// failure paths: none of them can import this package, and this package imports
// neither the store nor the engine.
//
// Age decisions are monotonic (§5.4.6 invariant 9). Expired and the sweep
// compare clock.Mono elapsed time; they never subtract a persisted wall-clock
// timestamp from Now(). A wall-clock step, forward or backward, therefore
// cannot make a fresh observation stale nor a stale one fresh. Persisted
// timestamps remain wall-clock UTC for reporting and retention only.
//
// The one wall-clock age comparison in the system is boot aging of a persisted
// observation, whose timestamp necessarily predates this process and has no
// monotonic reading. That comparison belongs to the engine and is documented
// there; it is not part of this package.
//
// Pass owns no resource state and performs no I/O: the engine supplies the
// sweep callback, which owns the store transaction and returns the number of
// resources it transitioned. Timing goes exclusively through clock.Clock.After
// so that a Fake clock drives a test deterministically, with no time.Now,
// tickers, SQL or package-level mutable state. A Pass is usable once: Run must
// be called at most once, and it returns when ctx is canceled.
package stale
