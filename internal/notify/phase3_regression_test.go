package notify

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// Phase 3 regression tests (agent/2026-11-13_qa-findings/phase3_action-plan.md
// §3c, §3d, N3).
//
// These drive the dispatcher through Tick only, so they assert observable
// behaviour rather than the shape of the store seam: whether a job is delivered
// or coalesced is read back from the job rows.

// seedJobForIncident writes one queued job for a specific incident. seedJob
// (fakes_test.go) pins IncidentID to 1, which cannot express the correlated
// multi-incident cases §3c is about.
func seedJobForIncident(t *testing.T, fs *fakeStore, destination, event string, incidentID int64, class model.ResultClass, at time.Time, data TemplateData) store.NotificationJob {
	t.Helper()
	data.Event = event
	data.IncidentID = incidentID
	data.ResultClass = class
	data.Class = classOf(class)
	data.At = at
	payload, err := encodePayload(data)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	return fs.addJob(store.NotificationJob{
		IncidentID:  incidentID,
		Destination: destination,
		Event:       event,
		State:       store.JobQueued,
		Payload:     payload,
		CreatedAt:   at,
		ResultClass: class,
	})
}

// seedResolvedIncident seeds a monitor incident that is already closed and
// returns its durable id.
func seedResolvedIncident(t *testing.T, fs *fakeStore, id string, at time.Time) int64 {
	t.Helper()
	fs.addIncident(model.KindMonitor, id, at)
	list := fs.incidentList()
	if len(list) == 0 {
		t.Fatal("seedResolvedIncident: no incident was recorded")
	}
	incidentID := list[len(list)-1].ID
	if _, err := fs.ResolveIncident(context.Background(), model.KindMonitor, id, at, nil); err != nil {
		t.Fatalf("resolve incident %s: %v", id, err)
	}
	return incidentID
}

// coalesceConfig is one destination with a coalescing window and a rate budget
// wide enough not to mask the coalescing decision.
func coalesceConfig(window time.Duration) *config.Config {
	cfg := newTestConfig()
	cfg.Notifications.CoalesceWindow = window
	cfg.Notifications.RateLimit = 1000
	cfg.Notifications.RateLimitWindow = time.Minute
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	return cfg
}

// TestCoalescingDeliversEveryIncidentResolution is §3c's headline case: two
// unrelated incidents resolving inside one window, one destination. Both
// resolutions are distinct events and must both be delivered; the window is
// keyed per incident, not per destination.
func TestCoalescingDeliversEveryIncidentResolution(t *testing.T) {
	const window = 10 * time.Second
	cfg := coalesceConfig(window)

	st := &fakeStore{}
	incidentA := seedResolvedIncident(t, st, "web", t0)
	incidentB := seedResolvedIncident(t, st, "api", t0)
	seedJobForIncident(t, st, "all", "resolved", incidentA, model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateDown, model.StateUp))
	seedJobForIncident(t, st, "all", "resolved", incidentB, model.ResultUnreachable, t0,
		testData(model.KindMonitor, "api", model.StateDown, model.StateUp))

	d, p := newTestDispatcher(cfg, st)
	tickAt(t, d, t0.Add(window))

	if got := st.countJobs(store.JobDelivered); got != 2 {
		t.Errorf("delivered = %d, want 2 (one per incident): an unrelated incident's resolution must not be absorbed", got)
	}
	if got := st.countJobs(store.JobCoalesced); got != 0 {
		t.Errorf("coalesced = %d, want 0: the coalescing key includes the incident id", got)
	}
	if got := p.callCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2", got)
	}
	seen := map[int64]bool{}
	for _, call := range p.calls {
		seen[call.data.IncidentID] = true
	}
	if !seen[incidentA] || !seen[incidentB] {
		t.Errorf("delivered incident ids = %v, want both %d and %d", seen, incidentA, incidentB)
	}
}

// TestCoalescingDedupesSameIncidentEvent keeps the storm bound: a duplicate of
// the same (incident, event) inside the window still collapses to one delivery.
func TestCoalescingDedupesSameIncidentEvent(t *testing.T) {
	const window = 10 * time.Second
	cfg := coalesceConfig(window)

	st := &fakeStore{}
	incidentID := seedResolvedIncident(t, st, "web", t0)
	seedJobForIncident(t, st, "all", "resolved", incidentID, model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateDown, model.StateUp))
	seedJobForIncident(t, st, "all", "resolved", incidentID, model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateDown, model.StateUp))

	d, p := newTestDispatcher(cfg, st)
	tickAt(t, d, t0.Add(window))

	if got := st.countJobs(store.JobDelivered); got != 1 {
		t.Errorf("delivered = %d, want 1: a repeated identical event is coalesced", got)
	}
	if got := st.countJobs(store.JobCoalesced); got != 1 {
		t.Errorf("coalesced = %d, want 1: the duplicate must stay terminal", got)
	}
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1", got)
	}
}

// TestCoalescingSeparatesEventTypes: the same incident's opened and resolved
// events are different transitions and both deliver.
func TestCoalescingSeparatesEventTypes(t *testing.T) {
	const window = 10 * time.Second
	cfg := coalesceConfig(window)

	st := &fakeStore{}
	st.addIncident(model.KindMonitor, "web", t0)
	list := st.incidentList()
	incidentID := list[len(list)-1].ID
	seedJobForIncident(t, st, "all", "opened", incidentID, model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateUp, model.StateDown))
	seedJobForIncident(t, st, "all", "resolved", incidentID, model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateDown, model.StateUp))

	d, p := newTestDispatcher(cfg, st)
	tickAt(t, d, t0.Add(window))

	if got := st.countJobs(store.JobDelivered); got != 2 {
		t.Errorf("delivered = %d, want 2: opened and resolved are distinct events", got)
	}
	if got := st.countJobs(store.JobCoalesced); got != 0 {
		t.Errorf("coalesced = %d, want 0", got)
	}
	events := make([]string, 0, p.callCount())
	for _, call := range p.calls {
		events = append(events, call.data.Event)
	}
	if len(events) != 2 || events[0] != "opened" || events[1] != "resolved" {
		t.Errorf("delivered events = %v, want [opened resolved]", events)
	}
}

// TestCoalescingWindowIsPerIncident covers the durable half of the key: the
// window follows (destination, incident, event), so a second incident inside
// another incident's window is unaffected while a repeat of the first is still
// absorbed.
func TestCoalescingWindowIsPerIncident(t *testing.T) {
	const window = 10 * time.Second
	cfg := coalesceConfig(window)

	st := &fakeStore{}
	incidentA := seedResolvedIncident(t, st, "web", t0)
	incidentB := seedResolvedIncident(t, st, "api", t0.Add(time.Second))
	seedJobForIncident(t, st, "all", "resolved", incidentA, model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateDown, model.StateUp))
	// Inside A's coalescing window, but a different incident.
	seedJobForIncident(t, st, "all", "resolved", incidentB, model.ResultUnreachable, t0.Add(time.Second),
		testData(model.KindMonitor, "api", model.StateDown, model.StateUp))
	// A duplicate of A, also inside A's window.
	seedJobForIncident(t, st, "all", "resolved", incidentA, model.ResultUnreachable, t0.Add(time.Second),
		testData(model.KindMonitor, "web", model.StateDown, model.StateUp))

	d, p := newTestDispatcher(cfg, st)

	tickAt(t, d, t0.Add(window))
	if got := st.countJobs(store.JobDelivered); got != 1 {
		t.Fatalf("delivered after tick 1 = %d, want 1 (incident A)", got)
	}

	// B's own window has elapsed; A's duplicate is still inside A's window.
	tickAt(t, d, t0.Add(window+time.Second))
	if got := st.countJobs(store.JobDelivered); got != 2 {
		t.Errorf("delivered = %d, want 2: incident B must deliver inside incident A's window", got)
	}
	if got := st.countJobs(store.JobCoalesced); got != 1 {
		t.Errorf("coalesced = %d, want 1: a repeat of incident A's event is absorbed", got)
	}
	if got := p.callCount(); got != 2 {
		t.Fatalf("provider calls = %d, want 2", got)
	}
	if p.calls[0].data.IncidentID != incidentA || p.calls[1].data.IncidentID != incidentB {
		t.Errorf("delivery order = [%d %d], want [%d %d] (oldest first)",
			p.calls[0].data.IncidentID, p.calls[1].data.IncidentID, incidentA, incidentB)
	}
}

// TestSlowDestinationDoesNotStallOthers is §3d: a destination whose provider
// blocks for its whole timeout must not delay a fast destination's queue. The
// fast destination's jobs must both be delivered well before the slow
// destination's first attempt returns, and in order.
func TestSlowDestinationDoesNotStallOthers(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.CoalesceWindow = 0 // no D28 delay: deliver in this tick
	slow := webhookDest("slow")
	slow.Timeout = 500 * time.Millisecond
	slow.MaxAttempts = 1
	fast := webhookDest("fast")
	fast.Timeout = 500 * time.Millisecond
	cfg.Notifications.Destinations = []*config.Destination{slow, fast}
	cfg.Notifications.RateLimit = 1000

	st := &fakeStore{}
	seedJob(t, st, "slow", "resolved", model.ResultUnreachable, t0,
		testData(model.KindMonitor, "slow", model.StateDown, model.StateUp))
	seedJob(t, st, "fast", "resolved", model.ResultUnreachable, t0,
		testData(model.KindMonitor, "fast-one", model.StateDown, model.StateUp))
	seedJob(t, st, "fast", "resolved", model.ResultUnreachable, t0,
		testData(model.KindMonitor, "fast-two", model.StateDown, model.StateUp))

	d, _ := newTestDispatcher(cfg, st)

	var (
		mu          sync.Mutex
		fastTimes   []time.Time
		fastIDs     []string
		slowDone    time.Time
		slowStarted time.Time
	)
	d.send = func(_ context.Context, req delivery) error {
		switch req.destination.ID {
		case "slow":
			mu.Lock()
			slowStarted = time.Now()
			mu.Unlock()
			// Blocks for the full per-destination timeout, as a hung provider
			// would until the HTTP client gives up.
			time.Sleep(req.destination.Timeout)
			mu.Lock()
			slowDone = time.Now()
			mu.Unlock()
			return errBoom
		case "fast":
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			fastTimes = append(fastTimes, time.Now())
			fastIDs = append(fastIDs, req.data.ResourceID)
			mu.Unlock()
			return nil
		default:
			return nil
		}
	}

	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(fastIDs) != 2 {
		t.Fatalf("fast deliveries = %d, want 2 (destination B must not be stalled)", len(fastIDs))
	}
	if fastIDs[0] != "fast-one" || fastIDs[1] != "fast-two" {
		t.Errorf("fast delivery order = %v, want [fast-one fast-two] (oldest first, per-destination serial)", fastIDs)
	}
	if slowDone.IsZero() {
		t.Fatal("slow destination was never attempted: its job must still complete/fail as today")
	}
	if slowDone.Sub(slowStarted) < 400*time.Millisecond {
		t.Errorf("slow attempt lasted %s, want ~%s", slowDone.Sub(slowStarted), slow.Timeout)
	}
	if last := fastTimes[len(fastTimes)-1]; !last.Before(slowDone.Add(-100 * time.Millisecond)) {
		t.Errorf("last fast delivery at +%s, slow attempt finished at +%s: fast destination was stalled behind slow",
			last.Sub(slowStarted), slowDone.Sub(slowStarted))
	}

	// A's job must reach a terminal outcome as today: one attempt, then failed
	// because its retry budget is exhausted.
	for _, j := range st.jobList() {
		if j.Destination != "slow" {
			continue
		}
		if j.State != store.JobFailed {
			t.Errorf("slow job state = %q, want failed after its only attempt", j.State)
		}
		if j.Attempts != 1 {
			t.Errorf("slow job attempts = %d, want 1", j.Attempts)
		}
	}
}

// TestTickProcessesDestinationsConcurrentlyBounded asserts that a tick runs
// work for several destinations at once. The plan (§3d) specifies a fixed pool
// of 4; the pool size is not exported, so the upper bound is asserted against
// that documented constant and the lower bound (>=2) is the behaviour that
// matters. If the implementation ever exposes the pool size, tighten this test.
func TestTickProcessesDestinationsConcurrentlyBounded(t *testing.T) {
	const destinations = 8
	// plan §3d: constant worker pool across destinations.
	const poolSize = 4

	cfg := newTestConfig()
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 1000
	cfg.Notifications.RateLimitWindow = time.Minute
	dests := make([]*config.Destination, 0, destinations)
	for i := 0; i < destinations; i++ {
		dests = append(dests, webhookDest("d"+strconv.Itoa(i)))
	}
	cfg.Notifications.Destinations = dests

	st := &fakeStore{}
	for i, dest := range dests {
		seedJob(t, st, dest.ID, "resolved", model.ResultUnreachable, t0,
			testData(model.KindMonitor, "m"+strconv.Itoa(i), model.StateDown, model.StateUp))
	}

	d, _ := newTestDispatcher(cfg, st)

	var (
		mu          sync.Mutex
		inflight    int
		maxInflight int
	)
	started := make(chan string, destinations)
	release := make(chan struct{})
	d.send = func(_ context.Context, req delivery) error {
		mu.Lock()
		inflight++
		if inflight > maxInflight {
			maxInflight = inflight
		}
		mu.Unlock()

		started <- req.destination.ID
		<-release

		mu.Lock()
		inflight--
		mu.Unlock()
		return nil
	}

	done := make(chan error, 1)
	go func() { done <- d.Tick(context.Background(), t0) }()

	// Wait for the first dispatch, then count how many destinations get work
	// while the first batch is still blocked.
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("Tick returned before any delivery started: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("no delivery started: Tick is not dispatching")
	}
	observed := 1
	for {
		select {
		case <-started:
			observed++
		case <-time.After(200 * time.Millisecond):
			goto collected
		}
	}
collected:

	mu.Lock()
	peak := maxInflight
	mu.Unlock()

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if peak < 2 {
		t.Errorf("peak concurrent destinations = %d, want >= 2: one slow destination must not serialize the tick", peak)
	}
	if peak > poolSize {
		t.Errorf("peak concurrent destinations = %d, want <= %d (bounded worker pool, §3d)", peak, poolSize)
	}
	if observed > poolSize {
		t.Errorf("destinations started while the first batch was blocked = %d, want <= %d (bounded pool)", observed, poolSize)
	}
	if got := st.countJobs(store.JobDelivered); got != destinations {
		t.Errorf("delivered = %d, want %d", got, destinations)
	}
}

// TestReloadDeadLetteredJobRecordsZeroAttempts covers N3: a destination removed
// by a reload makes its queued job permanently undeliverable. That is not a
// delivery attempt, so attempts stays 0.
func TestReloadDeadLetteredJobRecordsZeroAttempts(t *testing.T) {
	// A reload left this destination out of the configuration.
	cfg := newTestConfig()
	st := &fakeStore{}
	job := seedJob(t, st, "removed-by-reload", "resolved", model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateDown, model.StateUp))

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if got := jobState(t, st, job.ID); got != jobDead {
		t.Fatalf("state = %q, want %q: a removed destination is terminal", got, jobDead)
	}
	if got := jobAttempts(t, st, job.ID); got != 0 {
		t.Errorf("attempts = %d, want 0: no provider was contacted, so no delivery attempt happened", got)
	}
	if got := p.callCount(); got != 0 {
		t.Errorf("provider calls = %d, want 0", got)
	}
	if got := jobLastError(t, st, job.ID); got == "" {
		t.Error("last_error is empty, want the unknown-destination diagnostic")
	}
}

// TestConcurrentTicksDeliverOnce pins that Tick is serialized: two callers on
// the same pending job must produce exactly one delivery. The first Tick is held
// inside the provider while the second starts; if Tick is not serialized, the
// second also reads the still-queued job and sends it again.
func TestConcurrentTicksDeliverOnce(t *testing.T) {
	cfg := coalesceConfig(0) // no coalescing window: deliver in this tick
	cfg.Notifications.RateLimit = 1000

	st := &fakeStore{}
	seedJob(t, st, "all", "resolved", model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateDown, model.StateUp))

	prov := &pvProvider{}
	firstSend := make(chan struct{})
	secondSend := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	d := NewDispatcher(cfg, st, clock.Real(), discardLogger())
	d.send = func(ctx context.Context, req delivery) error {
		switch calls.Add(1) {
		case 1:
			close(firstSend)
		case 2:
			close(secondSend)
		}
		<-release
		return prov.send(ctx, req)
	}

	errs := make(chan error, 2)
	go func() { errs <- d.Tick(context.Background(), t0) }()

	select {
	case <-firstSend:
	case err := <-errs:
		t.Fatalf("first Tick returned before delivering: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("first Tick never started a delivery")
	}

	go func() { errs <- d.Tick(context.Background(), t0) }()

	// Without the tick mutex the second caller reaches the provider. With it,
	// the second caller blocks on the mutex and this select times out; either
	// way the release below lets both finish.
	select {
	case <-secondSend:
		t.Log("second Tick reached the provider while the first was in flight")
	case <-time.After(250 * time.Millisecond):
	}
	close(release)

	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("Tick: %v", err)
		}
	}

	if got := prov.count(); got != 1 {
		t.Errorf("provider calls = %d, want exactly 1: concurrent ticks must not double-send", got)
	}
	if got := st.countJobs(store.JobDelivered); got != 1 {
		t.Errorf("delivered jobs = %d, want 1", got)
	}
}

// TestRealStoreCoalescesRepeatedJobsPerIncident is the durable coalescing
// regression: it uses a real *store.DB rather than the in-memory fake, so
// LastDelivery, the delivered_at timestamps and the jobs' persisted incident ids
// are the production path. A second identical (destination, incident, event) job
// that becomes due inside the window is coalesced by the durable last-delivery
// record, while a second incident still delivers.
func TestRealStoreCoalescesRepeatedJobsPerIncident(t *testing.T) {
	const window = 10 * time.Second
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("all"))
	cfg.Notifications.CoalesceWindow = window

	job := func(resource string, at time.Time) store.NotificationJob {
		data := testData(model.KindMonitor, resource, model.StateDown, model.StateUp)
		data.Event = "resolved"
		data.IncidentID = 1 // the store stamps the real incident id
		data.ResultClass = model.ResultUnreachable
		data.Class = classOf(model.ResultUnreachable)
		data.At = at
		payload, err := encodePayload(data)
		if err != nil {
			t.Fatalf("encodePayload(%s): %v", resource, err)
		}
		return store.NotificationJob{
			Destination: "all",
			Event:       "resolved",
			State:       store.JobQueued,
			Payload:     payload,
			CreatedAt:   at,
			ResultClass: model.ResultUnreachable,
		}
	}
	openIncident := func(resource string, jobs ...store.NotificationJob) int64 {
		id, err := db.OpenIncident(ctx, store.Incident{
			ResourceKind: model.KindMonitor,
			ResourceID:   resource,
			OpenedAt:     pvBase,
			ResultClass:  model.ResultUnreachable,
		}, jobs)
		if err != nil {
			t.Fatalf("OpenIncident(%s): %v", resource, err)
		}
		return id
	}

	// The duplicate of A is queued 2s after the first, so it becomes due inside
	// the first delivery's window but after the first tick.
	incidentA := openIncident("web", job("web", pvBase), job("web", pvBase.Add(2*time.Second)))
	incidentB := openIncident("api", job("api", pvBase))
	if incidentA == incidentB {
		t.Fatalf("seeded incidents share id %d", incidentA)
	}

	d, prov := pvDispatcher(t, cfg, db, clk)
	tickAt(t, d, pvBase.Add(window))
	if got := pvJobStates(t, db); strings.Join(got, ",") !=
		strings.Join([]string{store.JobDelivered, store.JobQueued, store.JobDelivered}, ",") {
		t.Fatalf("states after tick 1 = %v, want [delivered queued delivered]", got)
	}

	// The duplicate is now due; the real LastDelivery row for A's window is what
	// coalesces it.
	tickAt(t, d, pvBase.Add(window+2*time.Second))

	want := []string{store.JobDelivered, store.JobCoalesced, store.JobDelivered}
	if got := pvJobStates(t, db); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("job states = %v, want %v (A delivered once, its duplicate coalesced, B delivered)", got, want)
	}
	if got := prov.count(); got != 2 {
		t.Errorf("provider calls = %d, want 2 (one per incident)", got)
	}
	if got := prov.resources(); strings.Join(got, ",") != "web,api" {
		t.Errorf("delivered resources = %v, want [web api] (oldest first)", got)
	}
}
