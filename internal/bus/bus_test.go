package bus

import (
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// recv reads one event, failing the test rather than hanging forever.
func recv(t *testing.T, ch <-chan Event) (Event, bool) {
	t.Helper()
	select {
	case e, ok := <-ch:
		return e, ok
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for an event")
		return Event{}, false
	}
}

// TestPublishDeliversEventsVerbatimInOrder: a subscriber receives the exact
// events that were published, in publish order, with transitions.id passed
// through untouched — the bus never allocates or renumbers an ID (§6.6,
// §10.3). The IDs are deliberately non-contiguous: other rows share the
// transitions table, and gaps are not the bus's business.
func TestPublishDeliversEventsVerbatimInOrder(t *testing.T) {
	b := New()
	defer b.Close()

	_, ch, unsub := b.Subscribe()
	defer unsub()

	at := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	want := []Event{
		{ID: 7, Kind: model.KindMonitor, ResourceID: "web", From: model.StateUnknown, To: model.StateUp, At: at, Cause: model.CauseCheck},
		{ID: 8, Kind: model.KindGroup, ResourceID: "edge", From: model.StateUp, To: model.StateDegraded, At: at.Add(time.Second), Cause: model.CauseCheck},
		{ID: 12, Kind: model.KindMonitor, ResourceID: "web", From: model.StateUp, To: model.StateUnknown, At: at.Add(2 * time.Second), Cause: model.CauseStaleness},
	}

	for _, e := range want {
		b.Publish(e)
	}
	for i, w := range want {
		got, ok := recv(t, ch)
		if !ok {
			t.Fatalf("event %d: channel closed early", i)
		}
		if got != w {
			t.Fatalf("event %d = %+v, want %+v", i, got, w)
		}
	}
	if got := b.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0", got)
	}
}

// recvResult reads one result, failing the test rather than hanging forever.
func recvResult(t *testing.T, ch <-chan Result) (Result, bool) {
	t.Helper()
	select {
	case r, ok := <-ch:
		return r, ok
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a result")
		return Result{}, false
	}
}

// TestResultStreamIsIndependentOfTransitions pins the two-stream contract: a
// result reaches result subscribers only, a transition reaches transition
// subscribers only, and neither stream renumbers, reorders or drops the other.
func TestResultStreamIsIndependentOfTransitions(t *testing.T) {
	b := New()
	defer b.Close()

	_, events, unsubEvents := b.Subscribe()
	defer unsubEvents()
	results, unsubResults := b.SubscribeResults()
	defer unsubResults()

	at := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	want := Result{
		MonitorID:   "web",
		At:          at,
		State:       model.StateUp,
		Class:       model.ResultOK,
		LatencyMS:   42,
		Err:         "",
		NextCheckAt: at.Add(30 * time.Second),
	}
	b.PublishResult(want)
	b.Publish(Event{ID: 9, Kind: model.KindMonitor, ResourceID: "web", To: model.StateUp, At: at, Cause: model.CauseCheck})

	if got, ok := recvResult(t, results); !ok || got != want {
		t.Fatalf("result = %+v ok=%v, want %+v", got, ok, want)
	}
	if got, ok := recv(t, events); !ok || got.ID != 9 {
		t.Fatalf("event = %+v ok=%v, want ID 9", got, ok)
	}

	// Neither stream feeds the other.
	select {
	case r := <-results:
		t.Fatalf("result subscriber received an extra result: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case e := <-events:
		t.Fatalf("transition subscriber received an extra event: %+v", e)
	case <-time.After(50 * time.Millisecond):
	}
	if got := b.Dropped(); got != 0 {
		t.Errorf("Dropped() = %d, want 0", got)
	}
	if got := b.DroppedResults(); got != 0 {
		t.Errorf("DroppedResults() = %d, want 0", got)
	}
}

// TestResultDropIsCountedSeparately is the recovery distinction: a stalled
// result subscriber loses its suffix and the loss is counted in
// DroppedResults, while the transition drop marker — which drives resync — does
// not move at all.
func TestResultDropIsCountedSeparately(t *testing.T) {
	b := New()
	defer b.Close()

	// Deliberately never drained.
	_, unsub := b.SubscribeResults()
	defer unsub()

	total := subscriberBuffer * 2
	for i := 0; i < total; i++ {
		b.PublishResult(Result{MonitorID: "web", LatencyMS: int64(i)})
	}

	if got, want := b.DroppedResults(), int64(total-subscriberBuffer); got != want {
		t.Errorf("DroppedResults() = %d, want %d", got, want)
	}
	if got := b.Dropped(); got != 0 {
		t.Errorf("Dropped() = %d, want 0: a result drop must not look like a transition gap", got)
	}
}

// TestResultSubscribeCloseSemantics matches the transition stream: unsubscribe
// closes the channel and keeps the buffered tail readable, is idempotent, and a
// subscription taken after Close is already closed.
func TestResultSubscribeCloseSemantics(t *testing.T) {
	b := New()

	results, unsub := b.SubscribeResults()
	b.PublishResult(Result{MonitorID: "web", LatencyMS: 1})
	b.PublishResult(Result{MonitorID: "web", LatencyMS: 2})

	unsub()
	for _, want := range []int64{1, 2} {
		if got, ok := recvResult(t, results); !ok || got.LatencyMS != want {
			t.Fatalf("got %+v ok=%v, want latency %d", got, ok, want)
		}
	}
	if _, ok := <-results; ok {
		t.Fatal("result channel still open after unsubscribe drained")
	}
	unsub() // idempotent: must not panic, must not close twice

	if got := b.DroppedResults(); got != 0 {
		t.Errorf("DroppedResults() = %d, want 0", got)
	}

	b.Close()
	if _, ok := <-results; ok {
		t.Fatal("result channel reopened after Close")
	}

	after := b.DroppedResults()
	b.PublishResult(Result{MonitorID: "web"})
	if got, want := b.DroppedResults(), after+1; got != want {
		t.Errorf("DroppedResults() = %d, want %d after publishing to a closed bus", got, want)
	}

	late, unsubLate := b.SubscribeResults()
	if _, ok := <-late; ok {
		t.Fatal("SubscribeResults after Close must return an already-closed channel")
	}
	unsubLate()
	unsubLate()
}

// TestEveryResultSubscriberReceivesEveryResult: the result stream fans out with
// its own subscription set.
func TestEveryResultSubscriberReceivesEveryResult(t *testing.T) {
	b := New()
	defer b.Close()

	const subscribers = 3
	chans := make([]<-chan Result, 0, subscribers)
	for i := 0; i < subscribers; i++ {
		ch, unsub := b.SubscribeResults()
		defer unsub()
		chans = append(chans, ch)
	}

	const results = 10
	for i := 0; i < results; i++ {
		b.PublishResult(Result{MonitorID: "web", LatencyMS: int64(i + 1)})
	}
	for s, ch := range chans {
		for i := 0; i < results; i++ {
			got, ok := recvResult(t, ch)
			if !ok || got.LatencyMS != int64(i+1) {
				t.Fatalf("subscriber %d result %d = %+v ok=%v", s, i, got, ok)
			}
		}
	}
}

// TestPublishOrderMatchesTransitionIDOrder: a single writer publishing in
// commit order reaches every subscriber in monotonic transitions.id order
// (§10.3). The stream is drained between batches so the bounded buffer is
// never the reason an event goes missing.
func TestPublishOrderMatchesTransitionIDOrder(t *testing.T) {
	b := New()
	defer b.Close()

	_, ch, unsub := b.Subscribe()
	defer unsub()

	const n = 1000
	id := func(i int) int64 { return int64(i*3) + 41 } // gapped, like the real log
	for start := 0; start < n; start += subscriberBuffer {
		end := min(start+subscriberBuffer, n)
		for i := start; i < end; i++ {
			b.Publish(Event{ID: id(i), Kind: model.KindMonitor, ResourceID: "web", To: model.StateUp, At: time.Now(), Cause: model.CauseCheck})
		}
		for i := start; i < end; i++ {
			got, ok := recv(t, ch)
			if !ok {
				t.Fatalf("channel closed at %d", i)
			}
			if got.ID != id(i) {
				t.Fatalf("event %d has ID %d, want %d (renumbered?)", i, got.ID, id(i))
			}
		}
	}
	if got := b.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0", got)
	}
}

// TestEverySubscriberReceivesEveryEvent: the bus fans out, it does not compete.
func TestEverySubscriberReceivesEveryEvent(t *testing.T) {
	b := New()
	defer b.Close()

	const subscribers = 5
	chans := make([]<-chan Event, 0, subscribers)
	for i := 0; i < subscribers; i++ {
		_, ch, unsub := b.Subscribe()
		defer unsub()
		chans = append(chans, ch)
	}

	const events = 50
	for i := 0; i < events; i++ {
		b.Publish(Event{ID: int64(i + 1), Kind: model.KindMonitor, ResourceID: "web", To: model.StateDown, At: time.Now(), Cause: model.CauseCheck})
	}
	for s, ch := range chans {
		for i := 0; i < events; i++ {
			got, ok := recv(t, ch)
			if !ok {
				t.Fatalf("subscriber %d: channel closed at event %d", s, i)
			}
			if got.ID != int64(i+1) {
				t.Fatalf("subscriber %d: event %d has ID %d, want %d", s, i, got.ID, i+1)
			}
		}
	}
	if got := b.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0", got)
	}
}

// TestUnsubscribeClosesChannelAndIsIdempotent: unsubscribing closes the channel
// so a range terminates, the unsubscribe func may be called again without
// panicking, and the rest of the bus is unaffected.
func TestUnsubscribeClosesChannelAndIsIdempotent(t *testing.T) {
	b := New()
	defer b.Close()

	_, ch, unsub := b.Subscribe()
	b.Publish(Event{ID: 1})
	if got, ok := recv(t, ch); !ok || got.ID != 1 {
		t.Fatalf("got %+v ok=%v, want ID 1", got, ok)
	}

	ranged := make(chan int, 1)
	go func() {
		n := 0
		for range ch {
			n++
		}
		ranged <- n
	}()

	unsub()
	select {
	case n := <-ranged:
		if n != 0 {
			t.Fatalf("range saw %d events after unsubscribe, want 0", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("range over the channel did not terminate after unsubscribe")
	}

	unsub() // idempotent: must not panic, must not close twice
	unsub()

	_, other, unsubOther := b.Subscribe()
	defer unsubOther()
	b.Publish(Event{ID: 2})
	if got, ok := recv(t, other); !ok || got.ID != 2 {
		t.Fatalf("remaining subscriber got %+v ok=%v, want ID 2", got, ok)
	}
}

// TestUnsubscribeLeavesBufferedEventsReadable documents the close semantics:
// events already buffered are still readable, then the channel reports closed —
// a ranging consumer drains and terminates, it does not lose the tail.
func TestUnsubscribeLeavesBufferedEventsReadable(t *testing.T) {
	b := New()
	defer b.Close()

	_, ch, unsub := b.Subscribe()
	b.Publish(Event{ID: 1})
	b.Publish(Event{ID: 2})
	unsub()

	for _, want := range []int64{1, 2} {
		got, ok := recv(t, ch)
		if !ok || got.ID != want {
			t.Fatalf("got %+v ok=%v, want ID %d", got, ok, want)
		}
	}
	if _, ok := <-ch; ok {
		t.Fatal("channel still open after unsubscribe drained")
	}
}

// TestStalledSubscriberDoesNotBlockPublish is the §3.2 / §10.3 guarantee: a
// subscriber that never drains must not stall the publisher and must lose only
// its own suffix of the stream, counted in Dropped. The companion test below
// asserts the other subscribers are unaffected.
func TestStalledSubscriberDoesNotBlockPublish(t *testing.T) {
	b := New()
	defer b.Close()

	_, stalled, unsubStalled := b.Subscribe()
	defer unsubStalled()

	total := subscriberBuffer * 3
	published := make(chan struct{})
	go func() {
		defer close(published)
		for i := 0; i < total; i++ {
			b.Publish(Event{ID: int64(i + 1), Kind: model.KindMonitor, ResourceID: "web", To: model.StateUp, At: time.Now(), Cause: model.CauseCheck})
		}
	}()
	select {
	case <-published:
	case <-time.After(5 * time.Second):
		t.Fatal("Publish blocked on a stalled subscriber (§3.2)")
	}

	// The stalled subscriber kept exactly its buffer, in order: the events it
	// received are a prefix of what was published to it.
	var stalledIDs []int64
	draining := true
	for draining {
		select {
		case e := <-stalled:
			stalledIDs = append(stalledIDs, e.ID)
		default:
			draining = false
		}
	}
	if len(stalledIDs) != subscriberBuffer {
		t.Fatalf("stalled subscriber buffered %d events, want %d", len(stalledIDs), subscriberBuffer)
	}
	for i, id := range stalledIDs {
		if id != int64(i+1) {
			t.Fatalf("stalled subscriber event %d has ID %d, want %d", i, id, i+1)
		}
	}
	if got, want := b.Dropped(), int64(total-subscriberBuffer); got != want {
		t.Fatalf("Dropped() = %d, want %d", got, want)
	}
}

// TestSlowSubscriberKeepsUpWhenDrained is the deterministic companion of the
// stalled-subscriber test: the draining subscriber must receive every event, in
// order, while a stalled subscriber loses exactly its overflow.
func TestSlowSubscriberKeepsUpWhenDrained(t *testing.T) {
	b := New()
	defer b.Close()

	// The stalled subscriber's channel is deliberately never read: it fills and
	// then drops, which is the point of this test.
	_, _, unsubStalled := b.Subscribe()
	defer unsubStalled()
	_, active, unsubActive := b.Subscribe()
	defer unsubActive()

	total := subscriberBuffer * 3
	// Publish and drain in buffer-sized chunks so the healthy subscriber can
	// never be the one that overflows: only the stalled subscriber drops.
	for start := 0; start < total; start += subscriberBuffer {
		end := min(start+subscriberBuffer, total)
		for i := start; i < end; i++ {
			b.Publish(Event{ID: int64(i + 1), Kind: model.KindMonitor, ResourceID: "web", To: model.StateUp, At: time.Now(), Cause: model.CauseCheck})
		}
		for i := start; i < end; i++ {
			got, ok := recv(t, active)
			if !ok {
				t.Fatalf("active subscriber: channel closed at event %d", i)
			}
			if got.ID != int64(i+1) {
				t.Fatalf("active subscriber: event %d has ID %d, want %d", i, got.ID, i+1)
			}
		}
	}

	if got, want := b.Dropped(), int64(total-subscriberBuffer); got != want {
		t.Fatalf("Dropped() = %d, want %d (only the stalled subscriber's overflow)", got, want)
	}
}

// drainEvents consumes ch in the background and reports each delivered event on
// received, so a test can synchronise publishing with a subscriber that must
// keep up and therefore must never drop.
func drainEvents(ch <-chan Event) <-chan struct{} {
	received := make(chan struct{}, 4096)
	go func() {
		for range ch {
			received <- struct{}{}
		}
		close(received)
	}()
	return received
}

// waitReceived waits for n deliveries, failing the test rather than hanging.
func waitReceived(t *testing.T, received <-chan struct{}, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case _, ok := <-received:
			if !ok {
				t.Fatalf("drained subscriber was closed with %d of %d events outstanding", i, n)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out after %d of %d events", i, n)
		}
	}
}

// TestSubscriberDroppedCountsPerSubscriber pins the per-subscriber counter the
// SSE resync policy needs (§10.3): a subscriber that never drains loses exactly
// the events beyond its buffer and reports them on its own handle, while a
// subscriber that keeps up reports zero even though events were dropped for
// somebody else.
//
// subscriberBuffer is in-package, so the exact count is asserted rather than
// merely "non-zero": the drop policy is "the newest event past the buffer", and
// an off-by-one there changes which suffix a client must refetch.
func TestSubscriberDroppedCountsPerSubscriber(t *testing.T) {
	b := New()
	defer b.Close()

	// A is deliberately never drained: it fills, then drops.
	wedged, _, unsubWedged := b.Subscribe()
	defer unsubWedged()

	// B is drained in a goroutine until its channel closes.
	live, ch, unsubLive := b.Subscribe()
	defer unsubLive()
	received := drainEvents(ch)

	const total = subscriberBuffer*2 + 10
	// Publish and drain in buffer-sized chunks so B can never be the one that
	// overflows: only A is allowed to drop.
	for start := 0; start < total; start += subscriberBuffer {
		end := min(start+subscriberBuffer, total)
		for i := start; i < end; i++ {
			b.Publish(Event{ID: int64(i + 1), Kind: model.KindMonitor, ResourceID: "web", To: model.StateUp, At: time.Now(), Cause: model.CauseCheck})
		}
		waitReceived(t, received, end-start)
	}

	if got, want := wedged.Dropped(), int64(total-subscriberBuffer); got != want {
		t.Errorf("wedged Subscriber.Dropped() = %d, want %d (published %d, buffered %d)", got, want, total, subscriberBuffer)
	}
	if got := live.Dropped(); got != 0 {
		t.Errorf("drained Subscriber.Dropped() = %d, want 0: it received every event", got)
	}

	// A second publish past the buffer keeps counting against A only: the
	// counter is cumulative, not a one-shot flag.
	before := wedged.Dropped()
	b.Publish(Event{ID: int64(total + 1), Kind: model.KindMonitor, ResourceID: "web", To: model.StateUp, At: time.Now(), Cause: model.CauseCheck})
	waitReceived(t, received, 1)
	if got, want := wedged.Dropped(), before+1; got != want {
		t.Errorf("wedged Subscriber.Dropped() = %d, want %d after one more publish", got, want)
	}
	if got := live.Dropped(); got != 0 {
		t.Errorf("drained Subscriber.Dropped() = %d, want 0 after the extra publish", got)
	}
}

// TestSubscriberDroppedIsIndependent: with several wedged subscribers, each
// one's overflow is counted against itself and the draining subscriber's counter
// stays at zero. The counters are per subscription, never a shared total.
func TestSubscriberDroppedIsIndependent(t *testing.T) {
	b := New()
	defer b.Close()

	wedgedA, _, unsubA := b.Subscribe()
	defer unsubA()
	wedgedB, _, unsubB := b.Subscribe()
	defer unsubB()

	live, ch, unsubLive := b.Subscribe()
	defer unsubLive()
	received := drainEvents(ch)

	const total = subscriberBuffer * 2
	for start := 0; start < total; start += subscriberBuffer {
		end := min(start+subscriberBuffer, total)
		for i := start; i < end; i++ {
			b.Publish(Event{ID: int64(i + 1), Kind: model.KindMonitor, ResourceID: "web", To: model.StateUp, At: time.Now(), Cause: model.CauseCheck})
		}
		waitReceived(t, received, end-start)
	}

	want := int64(total - subscriberBuffer)
	if got := wedgedA.Dropped(); got != want {
		t.Errorf("wedged A Subscriber.Dropped() = %d, want %d", got, want)
	}
	if got := wedgedB.Dropped(); got != want {
		t.Errorf("wedged B Subscriber.Dropped() = %d, want %d", got, want)
	}
	if got := live.Dropped(); got != 0 {
		t.Errorf("drained Subscriber.Dropped() = %d, want 0: one wedged client must not taint another's counter", got)
	}
	if wedgedA.Dropped() != wedgedB.Dropped() {
		t.Errorf("wedged counters differ: A=%d B=%d; both saw the same overflow", wedgedA.Dropped(), wedgedB.Dropped())
	}
}

// TestCloseClosesAllChannelsAndIsIdempotent: Close terminates every subscriber,
// is idempotent, and Publish afterwards is a counted no-op rather than a panic.
func TestCloseClosesAllChannelsAndIsIdempotent(t *testing.T) {
	b := New()

	_, first, unsubFirst := b.Subscribe()
	_, second, unsubSecond := b.Subscribe()
	b.Publish(Event{ID: 1})

	b.Close()
	b.Close() // idempotent

	for i, ch := range []<-chan Event{first, second} {
		got, ok := recv(t, ch)
		if !ok || got.ID != 1 {
			t.Fatalf("subscriber %d: got %+v ok=%v, want the pre-Close event", i, got, ok)
		}
		if _, ok := <-ch; ok {
			t.Fatalf("subscriber %d: channel not closed by Close", i)
		}
	}

	// Unsubscribing after Close must not panic and must not close twice.
	unsubFirst()
	unsubSecond()

	before := b.Dropped()
	b.Publish(Event{ID: 2})
	if got, want := b.Dropped(), before+1; got != want {
		t.Fatalf("Dropped() = %d, want %d after publishing to a closed bus", got, want)
	}

	// Subscribe after Close yields a closed channel and a no-op unsubscribe.
	_, late, unsubLate := b.Subscribe()
	if _, ok := <-late; ok {
		t.Fatal("Subscribe after Close must return an already-closed channel")
	}
	unsubLate()
	unsubLate()
	n := 0
	for range late {
		n++
	}
	if n != 0 {
		t.Fatalf("late subscriber saw %d events, want 0", n)
	}
}

// TestNoDeliveryWithoutPublish: the bus cannot invent an event. Nothing is
// delivered unless Publish is called, and the bus is not a log — a subscriber
// added after a publish does not receive it (§10.3 replay reads the store).
func TestNoDeliveryWithoutPublish(t *testing.T) {
	b := New()
	defer b.Close()

	_, ch, unsub := b.Subscribe()
	defer unsub()

	select {
	case e := <-ch:
		t.Fatalf("bus invented an event without Publish: %+v", e)
	case <-time.After(50 * time.Millisecond):
	}
	if got := b.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0", got)
	}

	b.Publish(Event{ID: 1})
	if got, ok := recv(t, ch); !ok || got.ID != 1 {
		t.Fatalf("got %+v ok=%v, want ID 1", got, ok)
	}

	_, late, unsubLate := b.Subscribe()
	defer unsubLate()
	select {
	case e := <-late:
		t.Fatalf("bus replayed an earlier event to a new subscriber: %+v", e)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestConcurrentPublishSubscribeUnsubscribeClose exercises every entry point
// from many goroutines at once. Run with -race: it must be race-free, panic-free
// and never deadlock, including Publish racing with Close.
func TestConcurrentPublishSubscribeUnsubscribeClose(t *testing.T) {
	b := New()
	const workers = 8
	var wg sync.WaitGroup
	stop := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				b.Publish(Event{ID: int64(n), Kind: model.KindMonitor, ResourceID: "web", From: model.StateUp, To: model.StateDown, At: time.Now(), Cause: model.CauseCheck})
				b.PublishResult(Result{MonitorID: "web", State: model.StateUp, Class: model.ResultOK})
			}
		}()
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, ch, unsub := b.Subscribe()
				for j := 0; j < 4; j++ {
					select {
					case <-ch:
					default:
					}
				}
				unsub()
				unsub() // idempotent, racing with Close
				for range ch {
				}

				rch, runsub := b.SubscribeResults()
				for j := 0; j < 4; j++ {
					select {
					case <-rch:
					default:
					}
				}
				runsub()
				runsub()
				for range rch {
				}
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			b.Close() // idempotent, racing with Publish and Subscribe
			b.Publish(Event{ID: -1})
			b.PublishResult(Result{MonitorID: "web"})
			_ = b.Dropped()
			_ = b.DroppedResults()
		}
	}()

	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()

	b.Close()
	b.Publish(Event{ID: 1})
}
