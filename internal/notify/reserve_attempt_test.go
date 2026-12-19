package notify

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// finishFailingStore injects one failed outcome write while delegating every
// other operation to the real database. The attempt ledger lives in the real
// store, so it is what proves the charge happened before egress.
type finishFailingStore struct {
	*store.DB
	failures int
}

var errOutcomeWrite = errors.New("test: outcome write failed")

func (s *finishFailingStore) FinishJob(ctx context.Context, id int64, o store.JobOutcome) error {
	if s.failures > 0 {
		s.failures--
		return errOutcomeWrite
	}
	return s.DB.FinishJob(ctx, id, o)
}

// chargeGateDB advances the clock on the incident read that precedes the
// charge, modelling time passing between the tick's start and the reservation:
// the attempt must carry the clock read at the charge, not the tick label.
type chargeGateDB struct {
	*store.DB
	clk   *clock.Fake
	shift time.Duration
	once  bool
}

func (s *chargeGateDB) IncidentByID(ctx context.Context, id int64) (*store.Incident, error) {
	in, err := s.DB.IncidentByID(ctx, id)
	if !s.once {
		s.once = true
		s.clk.Advance(s.shift)
	}
	return in, err
}

// TestAttemptReservedBeforeSendSurvivesOutcomeFailure is the regression for
// charging after egress: the provider receives the request, the outcome write
// fails, but the attempt is already durable. With rate_limit 1 the retry tick
// must therefore refuse to send again.
func TestAttemptReservedBeforeSendSurvivesOutcomeFailure(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	dest := pvDest("d1")
	cfg := pvConfig(dest)
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 1
	cfg.Notifications.RateLimitWindow = time.Hour
	cfg.Notifications.MaxAttempts = 5
	cfg.Notifications.RetryDelay = time.Second

	mgr := NewManager(cfg, db, clk, discardLogger())
	prov := &pvProvider{}
	wrapped := &finishFailingStore{DB: db, failures: 1}
	d := NewDispatcher(cfg, wrapped, clk, discardLogger())
	d.send = prov.send

	mgr.RecordTransition(ctx,
		pvTransition(model.KindMonitor, "m0", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "connection refused")
	var jobID int64
	if err := db.ReadDB().QueryRowContext(ctx, `SELECT id FROM notification_jobs`).Scan(&jobID); err != nil {
		t.Fatalf("read job id: %v", err)
	}

	// Tick 1: the send succeeds, the outcome write fails.
	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls after tick 1 = %d, want 1", got)
	}
	// The attempt was charged before the send, so it survives the failed write.
	if got := pvCount(t, db, `SELECT count(*) FROM notification_attempts`); got != 1 {
		t.Fatalf("recorded attempts after a failed outcome write = %d, want 1", got)
	}
	// The job itself is unchanged by the lost outcome except for its attempt
	// count: the reservation advanced it in the same transaction as the event.
	if got := pvCount(t, db,
		`SELECT count(*) FROM notification_jobs WHERE id = ? AND state = 'queued' AND attempts = 1`, jobID); got != 1 {
		t.Errorf("job after the failed outcome write is not queued with attempts 1")
	}

	// Tick 2, at the fallback (send deadline + cleanup allowance + retry delay):
	// the budget is full, so the retry is suppressed rather than sent.
	fallback := pvBase.Add(dest.Timeout).Add(scriptWaitDelay).Add(dest.RetryDelay)
	tickAt(t, d, fallback)
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls after tick 2 = %d, want 1: the charged attempt must bound the retry", got)
	}
	if got := pvCount(t, db,
		`SELECT count(*) FROM notification_jobs WHERE id = ? AND state = ?`, jobID, store.JobRateLimited); got != 1 {
		t.Errorf("job after tick 2 is not rate_limited")
	}
}

// TestAttemptReservationUsesSendTimeClock asserts the charge carries the clock
// read at the charge point, not the tick's start time.
func TestAttemptReservationUsesSendTimeClock(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	real := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 10
	cfg.Notifications.RateLimitWindow = time.Hour

	mgr := NewManager(cfg, real, clk, discardLogger())
	prov := &pvProvider{}
	gated := &chargeGateDB{DB: real, clk: clk, shift: 7 * time.Second}
	d := NewDispatcher(cfg, gated, clk, discardLogger())
	d.send = prov.send

	mgr.RecordTransition(ctx,
		pvTransition(model.KindMonitor, "m0", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "connection refused")

	// The tick's now is pvBase; the gate moves the clock to pvBase+7s before the
	// reservation, so a tick-start timestamp would be visible as a mismatch.
	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}

	var at string
	if err := real.ReadDB().QueryRowContext(ctx,
		`SELECT at FROM notification_attempts`).Scan(&at); err != nil {
		t.Fatalf("read attempt timestamp: %v", err)
	}
	if want := store.FormatTime(pvBase.Add(7 * time.Second)); at != want {
		t.Errorf("attempt timestamp = %q, want the send-time clock %q (not the tick start)", at, want)
	}
}

// reserveFailingStore refuses every reservation.
type reserveFailingStore struct{ *store.DB }

var errReserve = errors.New("test: reservation failed")

func (s *reserveFailingStore) ReserveAttempt(context.Context, int64, time.Duration, int, time.Duration, time.Duration) (bool, time.Time, error) {
	return false, time.Time{}, errReserve
}

// TestFailedReservationDoesNotSend: an attempt that cannot be charged is not
// delivered, so the budget can never be exceeded by an unrecorded send.
func TestFailedReservationDoesNotSend(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 10
	cfg.Notifications.RateLimitWindow = time.Hour

	mgr := NewManager(cfg, db, clk, discardLogger())
	prov := &pvProvider{}
	d := NewDispatcher(cfg, &reserveFailingStore{DB: db}, clk, discardLogger())
	d.send = prov.send

	mgr.RecordTransition(ctx,
		pvTransition(model.KindMonitor, "m0", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "connection refused")

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.count(); got != 0 {
		t.Fatalf("provider calls = %d, want 0 when the reservation fails", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_attempts`); got != 0 {
		t.Errorf("attempts = %d, want 0", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'queued'`); got != 1 {
		t.Errorf("job is not still queued for a later tick")
	}
	// A reservation that failed changes nothing: the job's attempt counter is
	// incremented in the same transaction as the event, so neither landed.
	if got := pvCount(t, db, `SELECT attempts FROM notification_jobs`); got != 0 {
		t.Errorf("attempts after a failed reservation = %d, want 0", got)
	}
}

// TestLostOutcomeWriteLeavesTheFallbackDeadline covers the lost-outcome hole: the
// reservation writes sendDeadline+retryDelay as next_attempt_at, so the next
// tick cannot resend immediately. The deadline is rounded up, so a tick at the
// fractional boundary is still early.
func TestLostOutcomeWriteLeavesTheFallbackDeadline(t *testing.T) {
	ctx := context.Background()
	const delay = 1500 * time.Millisecond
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
	prov := &pvProvider{}
	d := NewDispatcher(cfg, &finishFailingStore{DB: db, failures: 1}, clk, discardLogger())
	d.send = prov.send

	mgr.RecordTransition(ctx,
		pvTransition(model.KindMonitor, "m0", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "connection refused")

	// Tick 1 sends and the outcome write is lost.
	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls after tick 1 = %d, want 1", got)
	}

	// The fallback is ceil(send deadline + cleanup allowance + retry delay): the
	// charge happened at pvBase, so the send deadline is pvBase + the
	// destination timeout, and the script may still be in its cleanup tail.
	deadline := pvBase.Add(dest.Timeout).Add(scriptWaitDelay).Add(delay)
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
		t.Fatalf("next_attempt_at = %q, want the rounded fallback %q", raw, want)
	}
	if fallback.Before(deadline) {
		t.Fatalf("fallback %s is earlier than sendDeadline + cleanup + delay", fallback)
	}

	// A tick at the delay instant is still before the stored deadline.
	tickAt(t, d, pvBase.Add(delay))
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls before the fallback deadline = %d, want 1", got)
	}
	// Even a tick at the deadline plus the retry delay is early: the cleanup
	// allowance has not passed.
	tickAt(t, d, pvBase.Add(dest.Timeout).Add(delay))
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls at deadline + delay = %d, want 1 (cleanup allowance)", got)
	}

	// At the deadline the retry runs and its own outcome write succeeds.
	tickAt(t, d, fallback)
	if got := prov.count(); got != 2 {
		t.Errorf("provider calls at the fallback deadline = %d, want 2", got)
	}
}

// attemptsSinceSpy records any legacy standalone budget read.
type attemptsSinceSpy struct {
	*store.DB
	calls int
}

func (s *attemptsSinceSpy) AttemptsSince(context.Context, string, model.ResultClass, time.Time) (int, error) {
	s.calls++
	return 0, errors.New("test: AttemptsSince must not be queried")
}

// TestDispatcherDoesNotQueryAttemptsSeparately pins the charge/budget design:
// the dispatcher has no separate budget read, so a failure injected there cannot
// block a delivery and the count can never be stale.
func TestDispatcherDoesNotQueryAttemptsSeparately(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 10
	cfg.Notifications.RateLimitWindow = time.Hour

	mgr := NewManager(cfg, db, clk, discardLogger())
	prov := &pvProvider{}
	spy := &attemptsSinceSpy{DB: db}
	d := NewDispatcher(cfg, spy, clk, discardLogger())
	d.send = prov.send

	mgr.RecordTransition(ctx,
		pvTransition(model.KindMonitor, "m0", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "connection refused")

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if spy.calls != 0 {
		t.Errorf("AttemptsSince calls = %d, want 0: the budget is checked in ReserveAttempt", spy.calls)
	}
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_attempts`); got != 1 {
		t.Errorf("attempts = %d, want 1", got)
	}
}
