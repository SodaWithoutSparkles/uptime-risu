package notify

// Regressions for the stale tick clock: Tick passes the instant it selected the
// batch with, but a tick can spend minutes delivering. Every decision and every
// persisted timestamp must use the clock read at the point of the decision, and a
// slow send must not make the retry delay start in the past.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// slowProvider advances the fake clock during the send, as a provider that takes
// time to answer does, and records the call.
type slowProvider struct {
	clk   *clock.Fake
	step  time.Duration
	err   error
	mu    sync.Mutex
	calls int
}

func (p *slowProvider) send(context.Context, delivery) error {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	p.clk.Advance(p.step)
	return p.err
}

func (p *slowProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// slowReadMode selects which store read moves the clock.
type slowReadMode int

const (
	slowReadSilence slowReadMode = iota
	slowReadLastDelivery
	slowReadRollUp
)

// slowReadStore delegates to the wrapped Store and advances the fake clock once,
// during the selected read. That models a store call that outlasts a silence or
// the coalescing window: the clock moves between the dispatcher's sample and its
// decision.
type slowReadStore struct {
	Store
	clk  *clock.Fake
	mode slowReadMode
	step time.Duration
	once bool
}

func (s *slowReadStore) advance() {
	if s.once {
		return
	}
	s.once = true
	s.clk.Advance(s.step)
}

func (s *slowReadStore) ActiveSilence(ctx context.Context, kind model.ResourceKind, id string, at time.Time) (*store.Silence, bool, error) {
	sil, ok, err := s.Store.ActiveSilence(ctx, kind, id, at)
	if s.mode == slowReadSilence {
		s.advance()
	}
	return sil, ok, err
}

func (s *slowReadStore) LastDelivery(ctx context.Context, key store.DeliveryKey) (time.Time, bool, error) {
	last, ok, err := s.Store.LastDelivery(ctx, key)
	if s.mode == slowReadLastDelivery {
		s.advance()
	}
	return last, ok, err
}

func (s *slowReadStore) OpenIncidentFor(ctx context.Context, kind model.ResourceKind, id string) (*store.Incident, bool, error) {
	in, ok, err := s.Store.OpenIncidentFor(ctx, kind, id)
	if s.mode == slowReadRollUp {
		s.advance()
	}
	return in, ok, err
}

func (s *slowReadStore) HasOpenIncident(ctx context.Context, kind model.ResourceKind, id string) (bool, error) {
	open, err := s.Store.HasOpenIncident(ctx, kind, id)
	if s.mode == slowReadRollUp {
		s.advance()
	}
	return open, err
}

// TestExpiredSilenceDoesNotSilence: the silence check must decide on the clock
// read after the lookup. A read that outlasts the silence must not terminally
// silence the job.
func TestExpiredSilenceDoesNotSilence(t *testing.T) {
	clk := clock.NewFake(pvBase)
	st := &fakeStore{clk: clk}
	seedJob(t, st, "all", "opened", model.ResultUnreachable, pvBase,
		testData(model.KindMonitor, "m0", model.StateUp, model.StateDown))
	st.addSilence(model.KindMonitor, "m0", pvBase.Add(30*time.Second))

	cfg := coalesceConfig(0)
	slow := &slowReadStore{Store: st, clk: clk, mode: slowReadSilence, step: 31 * time.Second}
	prov := &fakeProvider{}
	d := NewDispatcher(cfg, slow, clk, discardLogger())
	d.send = prov.send

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1: the silence expired during the read", got)
	}
	if got := st.countJobs(store.JobSilenced); got != 0 {
		t.Errorf("silenced jobs = %d, want 0", got)
	}
	if got := st.countJobs(store.JobDelivered); got != 1 {
		t.Errorf("delivered jobs = %d, want 1", got)
	}
}

// TestLiveSilenceStillSilences: a silence that is still live after the read
// suppresses delivery as before.
func TestLiveSilenceStillSilences(t *testing.T) {
	clk := clock.NewFake(pvBase)
	st := &fakeStore{clk: clk}
	seedJob(t, st, "all", "opened", model.ResultUnreachable, pvBase,
		testData(model.KindMonitor, "m0", model.StateUp, model.StateDown))
	st.addSilence(model.KindMonitor, "m0", pvBase.Add(30*time.Second))

	cfg := coalesceConfig(0)
	slow := &slowReadStore{Store: st, clk: clk, mode: slowReadSilence, step: 10 * time.Second}
	prov := &fakeProvider{}
	d := NewDispatcher(cfg, slow, clk, discardLogger())
	d.send = prov.send

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.callCount(); got != 0 {
		t.Errorf("provider calls = %d, want 0 under a live silence", got)
	}
	if got := st.countJobs(store.JobSilenced); got != 1 {
		t.Errorf("silenced jobs = %d, want 1", got)
	}
}

// TestSlowLastDeliveryDoesNotCoalesce: the coalescing window is measured from the
// clock read after LastDelivery. A slow read that carries the job out of the
// window must deliver rather than absorb it.
func TestSlowLastDeliveryDoesNotCoalesce(t *testing.T) {
	const window = 10 * time.Second
	clk := clock.NewFake(pvBase)
	st := &fakeStore{clk: clk}
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, pvBase,
		testData(model.KindMonitor, "m0", model.StateUp, model.StateDown))
	// The same key delivered at pvBase; the slow read moves past its window.
	st.addJob(store.NotificationJob{
		IncidentID:  job.IncidentID,
		Destination: "all",
		Event:       "opened",
		State:       store.JobDelivered,
		CreatedAt:   pvBase,
		DeliveredAt: pvBase,
		ResultClass: model.ResultUnreachable,
	})

	cfg := coalesceConfig(window)
	slow := &slowReadStore{Store: st, clk: clk, mode: slowReadLastDelivery, step: 11 * time.Second}
	prov := &fakeProvider{}
	d := NewDispatcher(cfg, slow, clk, discardLogger())
	d.send = prov.send

	// The job's own enqueue window has elapsed, so the tick reaches LastDelivery.
	tickAt(t, d, pvBase.Add(window))
	if got := prov.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1: the previous delivery left the window during the read", got)
	}
	if got := st.countJobs(store.JobCoalesced); got != 0 {
		t.Errorf("coalesced jobs = %d, want 0", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobDelivered {
		t.Errorf("job state = %q, want delivered", got)
	}
}

// TestSlowRollUpDoesNotHoldEligibleJob: the coalescing gate must read the clock
// after the roll-up walk. A walk that outlasts the enqueue window must not leave
// an eligible job queued for another tick.
func TestSlowRollUpDoesNotHoldEligibleJob(t *testing.T) {
	const window = 10 * time.Second
	clk := clock.NewFake(pvBase)
	st := &fakeStore{clk: clk}
	seedJob(t, st, "all", "opened", model.ResultUnreachable, pvBase,
		testData(model.KindMonitor, "m0", model.StateUp, model.StateDown))

	// Roll-up is enabled, but no group incident exists: the walk reads the group
	// state and then lets the job through.
	cfg := groupConfig(true, "m0")
	cfg.Notifications.CoalesceWindow = window
	cfg.Notifications.RateLimit = 1000
	cfg.Notifications.RateLimitWindow = time.Minute

	slow := &slowReadStore{Store: st, clk: clk, mode: slowReadRollUp, step: 11 * time.Second}
	prov := &fakeProvider{}
	d := NewDispatcher(cfg, slow, clk, discardLogger())
	d.send = prov.send

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1: the roll-up read carried the job past its enqueue window", got)
	}
	if got := st.countJobs(store.JobDelivered); got != 1 {
		t.Errorf("delivered jobs = %d, want 1", got)
	}
}

// TestDeliveredAtIsTheCompletionClock: delivered_at is when the provider
// answered, not when the tick started.
func TestDeliveredAtIsTheCompletionClock(t *testing.T) {
	const sendTime = 5 * time.Second
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 1000
	cfg.Notifications.RateLimitWindow = time.Hour

	mgr := NewManager(cfg, db, clk, discardLogger())
	prov := &slowProvider{clk: clk, step: sendTime}
	d := NewDispatcher(cfg, db, clk, discardLogger())
	d.send = prov.send

	recordOneIncident(t, mgr, pvBase)

	// The tick label is pvBase; the send completes sendTime later.
	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}

	var deliveredAt string
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT delivered_at FROM notification_jobs`).Scan(&deliveredAt); err != nil {
		t.Fatalf("read delivered_at: %v", err)
	}
	if want := store.FormatTime(pvBase.Add(sendTime)); deliveredAt != want {
		t.Errorf("delivered_at = %q, want the completion time %q (not the tick label)", deliveredAt, want)
	}
}

// TestSlowSendFallbackCoversSendTimeout: the reservation's fallback deadline
// must cover the maximum send duration. A send that outlasts retry_delay and then
// loses its outcome write must not be due the moment the provider returns.
func TestSlowSendFallbackCoversSendTimeout(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	dest := pvDest("d1")
	dest.Timeout = 30 * time.Second
	dest.MaxAttempts = 5
	dest.RetryDelay = time.Second
	cfg := pvConfig(dest)
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 1000
	cfg.Notifications.RateLimitWindow = time.Hour
	cfg.Notifications.MaxAttempts = 5
	cfg.Notifications.RetryDelay = time.Second

	mgr := NewManager(cfg, db, clk, discardLogger())
	// The send lasts longer than retry_delay and its outcome write is lost.
	prov := &slowProvider{clk: clk, step: 2 * time.Second}
	d := NewDispatcher(cfg, &finishFailingStore{DB: db, failures: 1}, clk, discardLogger())
	d.send = prov.send

	recordOneIncident(t, mgr, pvBase)

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls after tick 1 = %d, want 1", got)
	}

	// The fallback is the absolute send deadline (computed at the charge, here
	// pvBase) plus the cleanup allowance and the retry delay.
	deadline := pvBase.Add(dest.Timeout).Add(scriptWaitDelay).Add(dest.RetryDelay)
	fallback, err := store.ParseTime(store.FormatTimeCeil(deadline))
	if err != nil {
		t.Fatalf("parse fallback: %v", err)
	}
	var raw string
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT next_attempt_at FROM notification_jobs`).Scan(&raw); err != nil {
		t.Fatalf("read next_attempt_at: %v", err)
	}
	if want := store.FormatTime(fallback); raw != want {
		t.Fatalf("next_attempt_at = %q, want %q (send deadline + cleanup + retry delay)", raw, want)
	}

	// The send already consumed 2s, past at+retry_delay; the fallback still holds.
	tickAt(t, d, pvBase.Add(2*time.Second))
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls before the fallback = %d, want 1", got)
	}

	// At the fallback the retry runs.
	tickAt(t, d, fallback)
	if got := prov.count(); got != 2 {
		t.Errorf("provider calls at the fallback = %d, want 2", got)
	}
}

// TestRetryDelayStartsAtCompletionClock: the retry deadline is measured from the
// moment the send finished, so a slow send does not schedule an already-elapsed
// retry.
func TestRetryDelayStartsAtCompletionClock(t *testing.T) {
	const (
		sendTime = 5 * time.Second
		delay    = time.Minute
	)
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	dest := pvDest("d1")
	dest.MaxAttempts = 5
	dest.RetryDelay = delay
	cfg := pvConfig(dest)
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 1000
	cfg.Notifications.RateLimitWindow = time.Hour
	cfg.Notifications.MaxAttempts = 5
	cfg.Notifications.RetryDelay = delay

	mgr := NewManager(cfg, db, clk, discardLogger())
	prov := &slowProvider{clk: clk, step: sendTime, err: errBoom}
	d := NewDispatcher(cfg, db, clk, discardLogger())
	d.send = prov.send

	recordOneIncident(t, mgr, pvBase)

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}

	var next string
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT next_attempt_at FROM notification_jobs`).Scan(&next); err != nil {
		t.Fatalf("read next_attempt_at: %v", err)
	}
	want := store.FormatTime(pvBase.Add(sendTime).Add(delay))
	if next != want {
		t.Fatalf("next_attempt_at = %q, want %q (completion + retry delay)", next, want)
	}

	// A tick one delay after the label — before the completion-based deadline —
	// must not retry.
	if err := d.Tick(ctx, pvBase.Add(delay)); err != nil {
		t.Fatalf("early Tick: %v", err)
	}
	if got := prov.count(); got != 1 {
		t.Errorf("provider calls before the completion-based deadline = %d, want 1", got)
	}

	// At the deadline the retry runs.
	tickAt(t, d, pvBase.Add(sendTime).Add(delay))
	if got := prov.count(); got != 2 {
		t.Errorf("provider calls at the deadline = %d, want 2", got)
	}
}
