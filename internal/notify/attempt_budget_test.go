package notify

// Regressions for the max_attempts escape: the reservation advances the job's
// own attempt counter in the same transaction that charges the destination
// budget. A lost outcome write therefore cannot leave the job queued at the old
// count, and a row an older release left queued over budget is finished failed
// before any provider call.

import (
	"context"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// recordOneIncident writes one down transition, creating a durable job.
func recordOneIncident(t *testing.T, mgr *Manager, at time.Time) {
	t.Helper()
	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "m0", model.StateUp, model.StateDown, at),
		model.ResultUnreachable, "connection refused")
}

// TestOutcomeWriteFailureCannotExceedMaxAttempts is the escape from the review:
// with max_attempts 1 the provider receives the request once, the outcome write
// is lost, and the next tick must not send again. The reservation already
// advanced the job's attempts, so the pre-send guard finishes it failed.
func TestOutcomeWriteFailureCannotExceedMaxAttempts(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	dest := pvDest("d1")
	dest.MaxAttempts = 1
	cfg := pvConfig(dest)
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 1000
	cfg.Notifications.RateLimitWindow = time.Hour
	cfg.Notifications.MaxAttempts = 1
	cfg.Notifications.RetryDelay = time.Second

	mgr := NewManager(cfg, db, clk, discardLogger())
	prov := &pvProvider{}
	wrapped := &finishFailingStore{DB: db, failures: 1}
	d := NewDispatcher(cfg, wrapped, clk, discardLogger())
	d.send = prov.send

	recordOneIncident(t, mgr, pvBase)

	// Tick 1: the provider receives the notification; the outcome write fails.
	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls after tick 1 = %d, want 1", got)
	}

	// Tick 2: at the fallback (send deadline + cleanup allowance + retry delay)
	// the reserved attempt is the whole budget, so nothing is sent.
	fallback := pvBase.Add(dest.Timeout).Add(scriptWaitDelay).Add(dest.RetryDelay)
	tickAt(t, d, fallback)
	if got := prov.count(); got != 1 {
		t.Fatalf("provider calls after the lost outcome = %d, want 1: max_attempts 1 forbids a second send", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = ?`, store.JobFailed); got != 1 {
		t.Errorf("failed jobs = %d, want 1 (the over-budget job is terminal)", got)
	}
	if got := pvCount(t, db, `SELECT attempts FROM notification_jobs`); got != 1 {
		t.Errorf("job attempts = %d, want 1 (the reserved attempt)", got)
	}
	if got := pvCount(t, db,
		`SELECT count(*) FROM notification_jobs WHERE last_error IS NOT NULL`); got != 1 {
		t.Errorf("over-budget job has no diagnostic")
	}
}

// TestOverBudgetQueuedJobFailsWithoutSending covers rows the old behaviour left
// queued at or above the budget: the guard must finish them failed with a fixed
// diagnostic instead of sending one more time.
func TestOverBudgetQueuedJobFailsWithoutSending(t *testing.T) {
	cfg := newTestConfig()
	dest := webhookDest("all")
	dest.MaxAttempts = 2
	cfg.Notifications.Destinations = []*config.Destination{dest}
	st := &fakeStore{}
	st.addIncident(model.KindMonitor, "web", t0)
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateUp, model.StateDown))
	st.setJobAttempts(job.ID, 2)

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := p.callCount(); got != 0 {
		t.Fatalf("provider calls = %d, want 0: the retry budget is already spent", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobFailed {
		t.Errorf("state = %q, want %q", got, store.JobFailed)
	}
	if got := jobAttempts(t, st, job.ID); got != 2 {
		t.Errorf("attempts = %d, want 2 unchanged", got)
	}
	if got := jobLastError(t, st, job.ID); got != "attempt budget exhausted" {
		t.Errorf("last_error = %q, want the fixed diagnostic %q", got, "attempt budget exhausted")
	}
}

// TestRetriesStopAtMaxAttempts pins the ordinary retry path: two failures with
// max_attempts 2 make exactly two provider calls, and the second is terminal.
func TestRetriesStopAtMaxAttempts(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	dest := pvDest("d1")
	dest.MaxAttempts = 2
	cfg := pvConfig(dest)
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 1000
	cfg.Notifications.RateLimitWindow = time.Hour
	cfg.Notifications.MaxAttempts = 2
	cfg.Notifications.RetryDelay = time.Second

	mgr := NewManager(cfg, db, clk, discardLogger())
	prov := &pvProvider{}
	prov.fail = func(int) error { return errBoom }
	d := NewDispatcher(cfg, db, clk, discardLogger())
	d.send = prov.send

	recordOneIncident(t, mgr, pvBase)

	for i := 0; i < 3; i++ {
		if err := d.Tick(ctx, pvBase.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("Tick %d: %v", i+1, err)
		}
	}
	if got := prov.count(); got != 2 {
		t.Fatalf("provider calls = %d, want max_attempts 2", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = ?`, store.JobFailed); got != 1 {
		t.Errorf("failed jobs = %d, want 1", got)
	}
	if got := pvCount(t, db, `SELECT attempts FROM notification_jobs`); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
}
