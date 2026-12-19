// Package bus is the in-process publish seam between the monitoring engine and
// the SSE source (§10.3, D14).
//
// Phase 1 has no HTTP and no SSE: this package is only the bus that Phase 3's
// SSE source will subscribe to, plus the policy that keeps a stalled SSE client
// from stalling monitoring.
//
// # Commit-driven, never insert-driven
//
// Publish is called by the engine ONLY after the transaction that wrote the
// transition row has committed successfully (§10.3). It must never be called
// from inside a transaction, and never from the store: "A WAL writer that emits
// on insert can publish a transition from a transaction that later rolls back,
// and the client is then told about a state change that never happened." The
// bus knows nothing about transactions and cannot roll an event back, so
// rollback leakage is excluded by construction — the ordering is
//
//	engine: ApplyTransition(...) returns id  →  bus.Publish(Event{ID: id, ...})
//
// and nothing else. §10.3, §8.1 (the event stream is the same rows as
// transitions), D14.
//
// # One event ID, and the bus does not own it
//
// Event.ID is transitions.id, the ONE and ONLY event ID in the system (§6.6,
// §8.1, §10.3). Monitors and groups share one transitions table precisely so
// that this single column is monotonic across restarts, reloads and retention.
// The bus therefore never allocates, derives, renumbers or sorts an ID: it
// carries whatever the committing transaction wrote, untouched. There is no
// second counter anywhere in this package, and Publish does not reorder events.
// With the engine's single writer goroutine (Phase 1 is one writer, §7), the
// order in which events reach a subscriber is exactly ascending transitions.id
// order.
//
// # A stalled subscriber must not stall monitoring
//
// §3.2: "Database or notification errors must be logged and handled without
// blocking the scheduler indefinitely" and "Only check execution produces a
// state change. Storage, scheduler, and notifier faults are logged and
// retried; they must never transition monitors or groups" (§5.4.6 invariant 4).
// The bus is on the notifier side of that line, so it can never exert back
// pressure on Publish.
//
// Every subscriber gets a bounded buffered channel (subscriberBuffer). Publish
// performs a non-blocking send and, when that buffer is full, DROPS the event
// for that subscriber only and increments a counter (Dropped). The alternatives
// were rejected:
//
//   - blocking Publish would let one wedged SSE client stop the engine — the
//     exact failure §3.2 forbids, and worse: the engine would stall before
//     publishing to healthy clients;
//   - an unbounded per-subscriber buffer (or a per-subscriber dispatcher
//     goroutine, which needs one to be unbounded) converts a dead client into
//     unbounded memory growth in the monitoring daemon;
//   - dropping the subscriber's channel and disconnecting it would be a
//     connection-management decision, which belongs to the SSE layer in Phase 3
//     (§10.3 "Connections are cleaned up on disconnect"), not to the bus.
//
// The NEWEST event is dropped, so what a subscriber has received is always a
// prefix of what was published to it: it never misses an event in the middle
// and never sees one out of publish order. It can miss a suffix, so a consumer
// that cares about contiguity (Phase 3's SSE) must treat the loss as a gap.
// §10.3 already defines the recovery: "If replay is impossible, the client is
// instructed to fetch a fresh snapshot." Dropped is the observable signal that
// a gap exists; the frontend treats snapshots as authoritative (§10.3).
//
// No goroutine is created per Publish — or per subscriber. Publish is a short
// critical section holding one mutex; a subscriber that has stopped draining
// holds no lock at all.
//
// # Semantics
//
//   - Per-subscriber FIFO: a subscriber receives events in publish order.
//   - Subscribe returns the subscription handle, a receive-only channel and an
//     idempotent unsubscribe func. The handle reports this subscriber's own
//     drop count with Subscriber.Dropped. Unsubscribing closes the channel, so
//     a range over it terminates; events already buffered remain readable
//     before the close is observed.
//   - Close closes every subscriber channel and is idempotent. Publish after
//     Close does not panic and does not block: it is delivered to nobody and
//     counted as dropped.
//   - Subscribe after Close returns an already-closed channel with an
//     idempotent no-op unsubscribe func.
//   - The bus is not a log and does not replay: a subscriber only ever sees
//     events published while it was subscribed. Durable replay from
//     transitions.id is Phase 3 and reads the store, not this package (§10.3).
//   - There is no package-level bus instance and no global state; the daemon
//     constructs exactly one with New.
package bus
