package engine

import (
	"context"
	"fmt"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// This file is the engine's half of finding 1: delivering a committed
// transition to the sink durably. The store writes a pending_sink_transitions
// row in the same transaction as the transition (ApplyTransitionWithSinkWork).
// After the commit and the publish, recordTransition hands the transition to
// this queue.
//
// The queue is per resource and in id order. The incident manager looks up the
// open incident by resource, so a transition that arrives out of order can open
// or resolve the wrong incident; a resource's newer transitions therefore wait
// behind its undelivered head. Different resources are independent. The durable
// row is deleted only after the sink accepts the transition, so a crash, a
// failed delete or a failed sink call all leave the work to be retried: the
// engine delivers at least once, and the manager's id-order safety makes a
// repeat harmless.

// sinkResource identifies one resource's delivery queue.
type sinkResource struct {
	kind model.ResourceKind
	id   string
}

// pendingSinkTransition is one committed transition that still owes the sink a
// delivery. The delivery target is resolved at delivery time, not stored here:
// a reload can replace the manager, and the current one is the sink that must
// receive the work. A nil queue entry never exists — the at-write snapshot alone
// decides whether the transition is queued.
type pendingSinkTransition struct {
	id         int64
	t          model.Transition
	class      model.ResultClass
	diagnostic string
}

// sinkWork returns the durable work a transition write must carry, or nil when
// ref — the sink snapshot taken at the write — is nil. A nil result makes the
// store write through ApplyTransition, which writes no pending row: work for a
// sink that does not exist would never be delivered.
//
// ref is passed in rather than read here so the call site takes ONE snapshot and
// uses it both for this decision and for the later queueing decision in
// recordTransition. Re-loading the sink between those two points is the race
// this file exists to prevent.
func sinkWork(ref *sinkRef, class model.ResultClass, diagnostic string) *store.SinkWork {
	if ref == nil {
		return nil
	}
	return &store.SinkWork{ResultClass: class, Diagnostic: diagnostic}
}

// enqueueSink appends one committed transition to its resource's queue and
// attempts delivery. The caller holds e.mu.
//
// Appending before delivering is what holds a newer transition back when the
// resource still has undelivered work: deliverSink always starts at the head, so
// the new entry cannot overtake it. When the queue was empty the new transition
// is the head and is delivered immediately.
func (e *Engine) enqueueSink(ctx context.Context, key sinkResource, item pendingSinkTransition) {
	e.pendingSink[key] = append(e.pendingSink[key], item)
	e.deliverSink(ctx, key)
}

// deliverSink delivers one resource's queue from the head, in id order, until it
// is empty or an item fails. The caller holds e.mu.
//
// A sink error keeps the item and everything behind it for the next sweep. A
// failed delete after a successful sink call also keeps the item in memory: the
// durable row still exists, so a later boot retries it. The sink is called again
// in that case, which is safe because the queue preserves id order and the
// manager is idempotent for a repeated transition.
func (e *Engine) deliverSink(ctx context.Context, key sinkResource) {
	for {
		queue := e.pendingSink[key]
		if len(queue) == 0 {
			delete(e.pendingSink, key)
			return
		}
		item := queue[0]

		// The delivery target is the sink installed NOW. The at-write snapshot
		// decided that this transition must be queued; it does not pin the
		// target. A reload can install the manager built from the new
		// configuration, and a removed sink means "hold the work", not "drop it":
		// returning here without deleting the entry keeps a present-at-write
		// transition alive after a concurrent SetTransitionSink(nil), and the
		// next sweep, boot or sink install retries it.
		ref := e.sink.Load()
		if ref == nil || ref.sink == nil {
			return
		}

		if err := ref.sink.RecordTransition(ctx, item.t, item.class, item.diagnostic); err != nil {
			e.warnSinkFailure(key, item, "transition sink delivery failed; work kept for retry", err)
			return
		}
		if err := e.st.CompleteSinkTransition(ctx, item.id); err != nil {
			e.warnSinkFailure(key, item, "could not clear durable sink work; work kept in memory and retried", err)
			return
		}

		e.pendingSink[key] = queue[1:]
		if len(e.pendingSink[key]) == 0 {
			delete(e.pendingSink, key)
			return
		}
	}
}

// warnSinkFailure logs a delivery failure once per resource per warningLogInterval,
// so a sink that fails on every one-second sweep does not bury the log with
// identical lines. The limiter key is namespaced so it cannot collide with a
// monitor warning. The caller holds e.mu.
func (e *Engine) warnSinkFailure(key sinkResource, item pendingSinkTransition, msg string, err error) {
	if !e.warnLimiter.allow(e.clk.Monotonic(), "sink:"+string(key.kind)+"/"+key.id, msg) {
		return
	}
	e.log.Warn(msg,
		"kind", key.kind, "id", key.id, "transition", item.id, "error", err)
}

// retryPendingSink retries every resource's undelivered work, lowest id first.
// The caller holds e.mu.
//
// A failure stops only the failing resource's retry: deliverSink returns on the
// first failed item, and the loop moves on to the next resource. Cancellation is
// re-checked before each resource, so a stopping daemon does not keep attempting
// sink calls.
func (e *Engine) retryPendingSink(ctx context.Context) {
	if len(e.pendingSink) == 0 {
		return
	}
	keys := make([]sinkResource, 0, len(e.pendingSink))
	for key := range e.pendingSink {
		keys = append(keys, key)
	}
	for _, key := range keys {
		if ctx.Err() != nil {
			return
		}
		e.deliverSink(ctx, key)
	}
}

// loadPendingSink loads the durable work a previous process left behind and
// delivers it once. It is called at boot before ageAtBoot writes any transition,
// so the sink sees the older ids first (see the call site).
//
// An entry whose transitions row retention removed has nothing left to deliver:
// it is deleted and logged. A read failure is returned to the caller and stops
// boot, like the pending-group load.
func (e *Engine) loadPendingSink(ctx context.Context) error {
	pending, err := e.st.PendingSinkTransitions(ctx)
	if err != nil {
		return fmt.Errorf("engine: load pending sink transitions: %w", err)
	}
	if len(pending) == 0 {
		return nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	for _, p := range pending {
		key := sinkResource{kind: p.Transition.ResourceKind, id: p.Transition.ResourceID}
		if p.Missing {
			e.log.Warn("pending sink transition is gone; dropping the durable work",
				"transition", p.ID, "kind", key.kind, "id", key.id)
			if err := e.st.CompleteSinkTransition(ctx, p.ID); err != nil {
				e.log.Error("could not drop orphaned pending sink work",
					"transition", p.ID, "error", err)
			}
			continue
		}
		e.pendingSink[key] = append(e.pendingSink[key], pendingSinkTransition{
			id:         p.ID,
			t:          p.Transition,
			class:      p.ResultClass,
			diagnostic: p.Diagnostic,
		}) // delivery target resolves the current sink in deliverSink
	}

	for key := range e.pendingSink {
		e.deliverSink(ctx, key)
	}
	return nil
}
