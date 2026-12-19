package notify

// One absolute send deadline (§9.3). The store computes it inside the writer
// transaction that charges the attempt, then returns it: the dispatcher gates on
// it, hands it to the provider (as the delivery's context deadline) and the
// reservation bases the fallback next_attempt_at on the same instant. A wait for
// the single writer therefore cannot spend the send budget before the charge
// commits, and every step after the charge consumes the allowance instead of
// extending it.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// deadlineFaultStore advances the clock between the charge transaction and the
// send (the commit and the dispatch back to the caller) and can lose one outcome
// write. Both are the gaps the absolute deadline exists to cover.
type deadlineFaultStore struct {
	Store
	clk         *clock.Fake
	postCharge  time.Duration
	failOutcome int
}

func (s *deadlineFaultStore) ReserveAttempt(ctx context.Context, jobID int64, window time.Duration, limit int, timeout, retryDelay time.Duration) (bool, time.Time, error) {
	charged, deadline, err := s.Store.ReserveAttempt(ctx, jobID, window, limit, timeout, retryDelay)
	if charged && s.postCharge > 0 {
		s.clk.Advance(s.postCharge)
	}
	return charged, deadline, err
}

func (s *deadlineFaultStore) FinishJob(ctx context.Context, id int64, o store.JobOutcome) error {
	if s.failOutcome > 0 {
		s.failOutcome--
		return errOutcomeWrite
	}
	return s.Store.FinishJob(ctx, id, o)
}

// deadlineProvider records the deadline and moves the fake clock to it, as a
// provider that runs until its context deadline does. step overrides that with a
// fixed send duration measured from the start of the send.
type deadlineProvider struct {
	clk   *clock.Fake
	step  time.Duration
	err   error
	mu    sync.Mutex
	calls []delivery
}

func (p *deadlineProvider) send(_ context.Context, req delivery) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, req)
	at := p.clk.Now()
	switch {
	case p.step > 0:
		at = at.Add(p.step)
	case req.sendDeadline.After(at):
		at = req.sendDeadline
	}
	p.clk.SetWall(at)
	return p.err
}

func (p *deadlineProvider) snapshot() []delivery {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]delivery(nil), p.calls...)
}

func (p *deadlineProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

// nextAttemptAt reads the job's raw stored fallback deadline.
func nextAttemptAt(t *testing.T, db *store.DB) string {
	t.Helper()
	var raw string
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT next_attempt_at FROM notification_jobs`).Scan(&raw); err != nil {
		t.Fatalf("read next_attempt_at: %v", err)
	}
	return raw
}

// deadlineConfig is one destination with a generous attempt budget so the rate
// limit cannot mask a scheduling decision.
func deadlineConfig(dest *config.Destination) *config.Config {
	cfg := pvConfig(dest)
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 1000
	cfg.Notifications.RateLimitWindow = time.Hour
	cfg.Notifications.MaxAttempts = 5
	cfg.Notifications.RetryDelay = dest.RetryDelay
	return cfg
}

// TestLostOutcomeCannotRetryBeforeTheSendDeadline is the reported case: the
// charge-to-send gap plus a provider that uses its whole budget with the outcome
// write lost. The retry must be due at sendDeadline + retryDelay. The provider
// is bounded by the deadline, so it cannot return later than that either.
func TestLostOutcomeCannotRetryBeforeTheSendDeadline(t *testing.T) {
	ctx := context.Background()
	const gap = 3 * time.Second
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	dest := pvDest("d1")
	dest.Timeout = 5 * time.Second
	dest.MaxAttempts = 5
	dest.RetryDelay = time.Second
	cfg := deadlineConfig(dest)

	mgr := NewManager(cfg, db, clk, discardLogger())
	prov := &deadlineProvider{clk: clk, err: errBoom}
	wrapped := &deadlineFaultStore{Store: db, clk: clk, postCharge: gap, failOutcome: 1}
	d := NewDispatcher(cfg, wrapped, clk, discardLogger())
	d.send = prov.send

	recordOneIncident(t, mgr, pvBase)

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	calls := prov.snapshot()
	if len(calls) != 1 {
		t.Fatalf("provider calls after tick 1 = %d, want 1", len(calls))
	}

	// The charge happened at pvBase; the deadline is that instant plus the send
	// budget, and the delivery carries exactly it.
	sendDeadline := pvBase.Add(dest.Timeout)
	if !calls[0].sendDeadline.Equal(sendDeadline) {
		t.Errorf("delivery deadline = %s, want the charge instant + send budget %s",
			calls[0].sendDeadline, sendDeadline)
	}

	// The outcome write is lost, so the reservation's fallback remains: the send
	// deadline plus the script cleanup allowance and the retry delay — not the
	// charge instant plus a slack. The allowance covers a script still draining
	// its inherited pipes after the deadline fired.
	fallback, err := store.ParseTime(store.FormatTimeCeil(sendDeadline.Add(scriptWaitDelay).Add(dest.RetryDelay)))
	if err != nil {
		t.Fatalf("parse fallback: %v", err)
	}
	if got, want := nextAttemptAt(t, db), store.FormatTime(fallback); got != want {
		t.Fatalf("next_attempt_at = %q, want %q (send deadline + cleanup + retry delay)", got, want)
	}

	// At the send deadline the retry delay has not elapsed.
	tickAt(t, d, sendDeadline)
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls at the send deadline = %d, want 1", got)
	}
	// At the send deadline + retry delay the job is still not due: the cleanup
	// allowance has not passed either.
	early := sendDeadline.Add(dest.RetryDelay)
	if !early.Before(fallback) {
		t.Fatalf("early %s is not before the fallback %s; the test cannot distinguish them", early, fallback)
	}
	tickAt(t, d, early)
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls at send deadline + retry delay = %d, want 1 (cleanup allowance)", got)
	}
	// At the full fallback the retry is due and runs.
	tickAt(t, d, fallback)
	if got := prov.count(); got != 2 {
		t.Errorf("provider calls at the fallback = %d, want 2", got)
	}
}

// TestQueuedOutcomeUsesCompletionPlusRetryDelay is the ordinary failure path: a
// recorded queued outcome starts the delay at the completion instant, not at the
// reservation's fallback. The provider answers 1s into its send, after a 3s
// charge-to-send gap, so the two instants differ and the outcome wins.
func TestQueuedOutcomeUsesCompletionPlusRetryDelay(t *testing.T) {
	ctx := context.Background()
	const gap = 3 * time.Second
	const sendTime = time.Second
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	dest := pvDest("d1")
	dest.Timeout = 5 * time.Second
	dest.MaxAttempts = 5
	dest.RetryDelay = time.Second
	cfg := deadlineConfig(dest)

	mgr := NewManager(cfg, db, clk, discardLogger())
	prov := &deadlineProvider{clk: clk, step: sendTime, err: errBoom}
	wrapped := &deadlineFaultStore{Store: db, clk: clk, postCharge: gap}
	d := NewDispatcher(cfg, wrapped, clk, discardLogger())
	d.send = prov.send

	recordOneIncident(t, mgr, pvBase)

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
	completion := pvBase.Add(gap).Add(sendTime)
	want := store.FormatTimeCeil(completion.Add(dest.RetryDelay))
	if got := nextAttemptAt(t, db); got != want {
		t.Errorf("next_attempt_at = %q, want the completion + retry delay %q", got, want)
	}
	// The reservation's fallback would have been later than the completion, so
	// this is the outcome's instant, not the fallback's.
	fallback := store.FormatTimeCeil(pvBase.Add(dest.Timeout).Add(scriptWaitDelay).Add(dest.RetryDelay))
	if want == fallback {
		t.Fatalf("completion and fallback are the same instant (%q); the test cannot distinguish them", want)
	}
}

// writerWaitStore models the wait for the single writer: the clock moves forward
// by wait before the charge transaction runs, as it does while a reservation
// queues behind another writer. The real store then reads the advanced clock
// inside its own transaction, so the deadline it returns starts at the charge.
type writerWaitStore struct {
	*store.DB
	clk  *clock.Fake
	wait time.Duration
	once sync.Once
}

func (s *writerWaitStore) ReserveAttempt(ctx context.Context, jobID int64, window time.Duration, limit int, timeout, retryDelay time.Duration) (bool, time.Time, error) {
	s.once.Do(func() { s.clk.Advance(s.wait) })
	return s.DB.ReserveAttempt(ctx, jobID, window, limit, timeout, retryDelay)
}

// TestWriterWaitDoesNotSpendTheSendBudget is the writer-contention regression: a
// deadline taken before the charge was spent by the wait for the single writer,
// so a send that queued for longer than its timeout was failed without
// contacting the provider even though the charge had just committed. The
// deadline now starts inside the charge, so the send runs with a full allowance.
func TestWriterWaitDoesNotSpendTheSendBudget(t *testing.T) {
	ctx := context.Background()
	const timeout = 2 * time.Second
	const wait = 3 * timeout
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	dest := pvDest("d1")
	dest.Timeout = timeout
	dest.MaxAttempts = 5
	dest.RetryDelay = time.Second
	cfg := deadlineConfig(dest)

	mgr := NewManager(cfg, db, clk, discardLogger())
	prov := &pvProvider{}
	d := NewDispatcher(cfg, &writerWaitStore{DB: db, clk: clk, wait: wait}, clk, discardLogger())
	d.send = prov.send

	recordOneIncident(t, mgr, pvBase)

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	calls := prov.snapshot()
	if len(calls) != 1 {
		t.Fatalf("provider calls = %d, want 1: the writer wait is not send time", len(calls))
	}

	// The charge happened after the wait, and the deadline starts there. Under
	// the old pre-writer deadline (pvBase + timeout) it would already be spent.
	chargedAt := pvBase.Add(wait)
	if want := chargedAt.Add(timeout); !calls[0].sendDeadline.Equal(want) {
		t.Errorf("delivery deadline = %s, want the charge instant + budget %s", calls[0].sendDeadline, want)
	}
	job := readJobSnapshot(t, db)
	if job.state != store.JobDelivered || job.attempts != 1 {
		t.Errorf("job = state %q attempts %d, want delivered/1", job.state, job.attempts)
	}
	if job.lastError != "" {
		t.Errorf("last_error = %q, want empty for a delivered job", job.lastError)
	}
}

// TestLostScriptOutcomeWaitsForCleanupBeforeRetry pins item 11 for a script: the
// provider may still be inside its WaitDelay cleanup tail after the send
// deadline, so a lost outcome write must not make the job due at deadline +
// retry delay; the reservation's fallback carries the cleanup allowance.
func TestLostScriptOutcomeWaitsForCleanupBeforeRetry(t *testing.T) {
	ctx := context.Background()
	const timeout = 5 * time.Second
	const delay = 2 * time.Second
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	dest := pvDest("script-1")
	dest.Type = config.DestinationTypeScript
	dest.Command = "sh"
	dest.Timeout = timeout
	dest.MaxAttempts = 5
	dest.RetryDelay = delay
	cfg := deadlineConfig(dest)

	mgr := NewManager(cfg, db, clk, discardLogger())
	// The provider answers at its deadline, as a script that ran to the bound
	// does; its cleanup tail is what the allowance covers.
	prov := &deadlineProvider{clk: clk, err: errBoom}
	d := NewDispatcher(cfg, &finishFailingStore{DB: db, failures: 1}, clk, discardLogger())
	d.send = prov.send

	recordOneIncident(t, mgr, pvBase)

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}

	deadline := pvBase.Add(timeout)
	fallback, err := store.ParseTime(store.FormatTimeCeil(deadline.Add(scriptWaitDelay).Add(delay)))
	if err != nil {
		t.Fatalf("parse fallback: %v", err)
	}
	if got, want := nextAttemptAt(t, db), store.FormatTime(fallback); got != want {
		t.Fatalf("next_attempt_at = %q, want deadline + cleanup + retry delay %q", got, want)
	}

	// At the old boundary (deadline + retry delay) the cleanup tail may still be
	// running, so the job must stay queued.
	early := deadline.Add(delay)
	if !early.Before(fallback) {
		t.Fatalf("early %s is not before the fallback %s; the test cannot distinguish them", early, fallback)
	}
	tickAt(t, d, early)
	if got := prov.count(); got != 1 {
		t.Errorf("provider calls at deadline + retry delay = %d, want 1 (cleanup allowance)", got)
	}

	// At the full fallback the retry is due and its outcome write succeeds.
	tickAt(t, d, fallback)
	if got := prov.count(); got != 2 {
		t.Errorf("provider calls at the fallback = %d, want 2", got)
	}
}

// TestWebhookProviderHonoursTheSendDeadline: the provider call is bounded by the
// absolute deadline, not by the destination's timeout. A 30s destination timeout
// with a 100ms deadline must return promptly and as a timeout.
func TestWebhookProviderHonoursTheSendDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer close(release)

	dest := &config.Destination{
		ID:           "hook",
		Type:         config.DestinationTypeWebhook,
		URL:          srv.URL + "/hook",
		Timeout:      30 * time.Second,
		AllowPrivate: true,
	}
	d := newWebhookDispatcher()
	start := time.Now()
	err := d.deliverWebhook(context.Background(), delivery{
		destination:  dest,
		data:         testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:      `{}`,
		sendDeadline: time.Now().Add(100 * time.Millisecond),
	})
	elapsed := time.Since(start)

	mustErr(t, err)
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %v, want a timeout", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("deliverWebhook took %s, want a prompt return at the send deadline", elapsed)
	}
}

// TestScriptProviderHonoursTheSendDeadline is the script half: the same
// absolute deadline bounds the child process even when the destination timeout
// is far larger.
func TestScriptProviderHonoursTheSendDeadline(t *testing.T) {
	dest := &config.Destination{
		ID:      "script",
		Type:    config.DestinationTypeScript,
		Command: "sh",
		Args:    []string{"-c", "sleep 30"},
		Timeout: 30 * time.Second,
	}
	d := &Dispatcher{log: discardLogger()}
	start := time.Now()
	err := d.deliverScript(context.Background(), delivery{
		destination:  dest,
		data:         testData(model.KindMonitor, "web", model.StateUp, model.StateDown),
		payload:      `{}`,
		sendDeadline: time.Now().Add(100 * time.Millisecond),
	})
	elapsed := time.Since(start)

	mustErr(t, err)
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %v, want a timeout", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("deliverScript took %s, want a prompt return at the send deadline", elapsed)
	}
}
