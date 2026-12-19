package bus

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// subscriberBuffer is the per-subscriber channel capacity.
//
// It is a small constant, not a configuration knob: it bounds the memory a
// single wedged SSE client can pin in the daemon (§3.1, §3.2). A subscriber
// that drains steadily never fills it — publish is driven by check results and
// group reevaluation, not by client traffic — so the buffer only ever fills
// when a consumer has stopped reading, which is exactly the case the drop
// policy exists for. When it fills, the newest event is dropped and counted
// (see Dropped and the package doc).
const subscriberBuffer = 64

// Event is one committed state transition (§6.6).
//
// ID is transitions.id — the ONE and ONLY event ID in the system (§8.1, §10.3);
// the bus never allocates, renumbers or reorders it, and it must be monotonic
// across restarts, reloads and retention because Last-Event-ID replay depends
// on that (§6.6, §10.3).
type Event struct {
	ID         int64
	Kind       model.ResourceKind
	ResourceID string
	From, To   model.State
	At         time.Time
	Cause      model.Cause
}

// Result is one committed check result, delivered on the live-only result
// stream (§10.3).
//
// It is deliberately separate from Event: a result carries no transition id (it
// is not a position in the durable log), so it can never disturb Last-Event-ID
// replay accounting, and a dropped Result is recovered by the next snapshot
// rather than by a resync. State is the monitor's state after the result was
// adopted; NextCheckAt is the zero time for a monitor that is not scheduled
// (a push monitor, or a disabled one).
type Result struct {
	MonitorID   string
	At          time.Time
	State       model.State
	Class       model.ResultClass
	LatencyMS   int64
	Err         string
	NextCheckAt time.Time
}

// Subscriber is one live subscription: a bounded buffered channel, the flag
// that makes closing it idempotent, and the per-subscriber drop counter.
//
// closed is guarded by Bus.mu, the same mutex that guards every send on ch,
// which is what makes close-while-publishing safe without any per-subscriber
// lock of its own. The drop counter is atomic because Dropped is read without
// that mutex.
type Subscriber struct {
	ch      chan Event
	closed  bool
	dropped atomic.Int64
}

// Dropped reports the number of events this subscription alone failed to
// receive: events dropped for this subscriber because its buffer was full.
//
// It is per subscriber so one wedged stream can be told to resynchronise
// without forcing a resync on every other stream (§10.3). Publish increments it
// for the full buffer's owner only, so a subscriber that keeps up always reads
// zero even while another connection is dropping events.
func (s *Subscriber) Dropped() int64 {
	return s.dropped.Load()
}

// resultSubscriber is the result-stream counterpart of Subscriber. It is a
// distinct type so the two subscription sets can never be mixed by accident.
type resultSubscriber struct {
	ch     chan Result
	closed bool
}

// Bus fans committed transitions out to in-process subscribers (§10.3, D14).
//
// A Bus is safe for concurrent use, but the engine is the only publisher: the
// global monotonic transitions.id order only holds while a single writer
// publishes in commit order. Construct one with New; the zero Bus is not usable.
type Bus struct {
	mu     sync.Mutex
	subs   map[*Subscriber]struct{}
	closed bool

	// resultSubs is the independent result stream. It shares Bus.mu with the
	// transition set, which is what keeps close-while-publishing safe, but no
	// Publish call ever touches the other set: a result subscriber that falls
	// behind cannot cause a transition to be dropped, and vice versa.
	resultSubs map[*resultSubscriber]struct{}

	// dropped counts events Publish could not deliver: events dropped for a
	// subscriber whose buffer was full, plus events published after Close,
	// which reach nobody. It is the only observability seam the bus has, and it
	// is what lets Phase 3 detect a gap and instruct a snapshot refetch
	// (§10.3).
	dropped atomic.Int64

	// droppedResults counts results PublishResult could not deliver, for the
	// same reasons. It is counted separately because a lost result needs no
	// resync: the snapshot poll heals it, so the transition cursor must not be
	// disturbed by a result burst.
	droppedResults atomic.Int64
}

// New returns an empty bus with no subscribers.
func New() *Bus {
	return &Bus{
		subs:       make(map[*Subscriber]struct{}),
		resultSubs: make(map[*resultSubscriber]struct{}),
	}
}

// Publish delivers e to every current subscriber.
//
// It is called by the engine ONLY after the transaction that wrote the
// transition has committed successfully (§10.3) — never from inside a
// transaction and never from the store, so a rolled-back transaction produces
// no event. The bus cannot roll an event back; it relies on this call order.
//
// Publish never blocks on a subscriber: a full buffer means the event is
// dropped for that subscriber and counted. Publish after Close is a no-op that
// increments Dropped; it does not panic.
func (b *Bus) Publish(e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		b.dropped.Add(1)
		return
	}
	for s := range b.subs {
		select {
		case s.ch <- e:
		default:
			// Buffer full: the subscriber has stopped draining. Drop the
			// newest event for this subscriber only — never block the caller
			// (§3.2) — so the events it did receive are a prefix of those
			// published to it, in order. It is counted globally and against
			// this subscription: the global total is observability, the
			// per-subscriber count is what decides who must resync (§10.3).
			b.dropped.Add(1)
			s.dropped.Add(1)
		}
	}
}

// Subscribe returns the subscription handle, a channel of committed
// transitions and an idempotent unsubscribe func.
//
// The handle is how a caller reads this subscriber's own drop count with
// Subscriber.Dropped; the channel and unsubscribe func behave as before.
//
// The channel is buffered (subscriberBuffer) and closed by unsubscribe or by
// Close, so a range over it terminates. Events already buffered stay readable
// until they are drained. Calling the unsubscribe func more than once is safe
// and does nothing after the first call. Subscribe after Close returns an
// already-closed channel and a no-op unsubscribe func.
//
// The bus does not replay: a subscriber sees only events published while it was
// subscribed. Replay from transitions.id is Phase 3 and reads the durable log,
// not this package (§10.3).
func (b *Bus) Subscribe() (*Subscriber, <-chan Event, func()) {
	s := &Subscriber{ch: make(chan Event, subscriberBuffer)}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		// The bus is shut down: hand back a closed channel so a consumer's
		// range terminates instead of hanging on a subscription that can never
		// receive anything.
		s.closed = true
		close(s.ch)
	} else {
		b.subs[s] = struct{}{}
	}

	return s, s.ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()

		if s.closed {
			return
		}
		s.closed = true
		delete(b.subs, s)
		close(s.ch)
	}
}

// PublishResult delivers r to every current result subscriber.
//
// The delivery contract is Publish's: never block on a subscriber, drop the
// newest result for a full buffer and count it in DroppedResults, and treat a
// call after Close as a counted no-op. A result is published by the engine only
// after the result row is committed and the outcome was adopted — the same
// ordering rule as Publish.
//
// Results are live-only. There is no replay and no id: a client that misses one
// refetches the snapshot, and a gap here must never trigger a transition resync.
func (b *Bus) PublishResult(r Result) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		b.droppedResults.Add(1)
		return
	}
	for s := range b.resultSubs {
		select {
		case s.ch <- r:
		default:
			b.droppedResults.Add(1)
		}
	}
}

// SubscribeResults returns a channel of committed results and an idempotent
// unsubscribe func.
//
// Close semantics are Subscribe's: the channel is buffered (subscriberBuffer),
// closed by unsubscribe or by Close, buffered results stay readable after the
// close, and unsubscribing twice is safe. SubscribeResults after Close returns
// an already-closed channel and a no-op unsubscribe func. The result stream does
// not replay, so a subscriber sees only results published while it was
// subscribed.
func (b *Bus) SubscribeResults() (<-chan Result, func()) {
	s := &resultSubscriber{ch: make(chan Result, subscriberBuffer)}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		s.closed = true
		close(s.ch)
	} else {
		b.resultSubs[s] = struct{}{}
	}

	return s.ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()

		if s.closed {
			return
		}
		s.closed = true
		delete(b.resultSubs, s)
		close(s.ch)
	}
}

// Close closes every subscriber channel and clears both subscription sets. It is
// idempotent.
//
// It exists for daemon shutdown: closing the channels terminates consumers
// ranging over them, so a Phase 3 SSE handler can drain and exit. Consumers
// must not assume the bus is still usable afterwards: Publish and PublishResult
// after Close drop their value (counted in Dropped and DroppedResults
// respectively) because there are no subscribers left.
func (b *Bus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return
	}
	b.closed = true

	for s := range b.subs {
		delete(b.subs, s)
		if !s.closed {
			s.closed = true
			close(s.ch)
		}
	}
	for s := range b.resultSubs {
		delete(b.resultSubs, s)
		if !s.closed {
			s.closed = true
			close(s.ch)
		}
	}
}

// Dropped reports the total number of events Publish could not deliver: events
// dropped for a subscriber whose buffer was full, and events published after
// Close. A non-zero value means at least one subscriber missed a suffix of the
// stream and must be told to resynchronise from a snapshot (§10.3).
func (b *Bus) Dropped() int64 {
	return b.dropped.Load()
}

// DroppedResults reports the total number of results PublishResult could not
// deliver. It is counted apart from Dropped because the recovery differs: a
// lost result is healed by a snapshot poll, not by a resync, so it must not move
// the transition-stream drop marker at all.
func (b *Bus) DroppedResults() int64 {
	return b.droppedResults.Load()
}
