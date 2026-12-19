package notify

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// TestRateLimitCountsFailedAttempts covers the second half of the finding: the
// per-destination budget must be consumed by attempts, not by successful
// deliveries. With rate_limit 2 and a failing provider, only two jobs are
// attempted; the rest are terminally rate_limited. Before the fix the budget
// counted delivered rows only, so all five jobs reached the provider.
func TestRateLimitCountsFailedAttempts(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	cfg.Notifications.CoalesceWindow = 0 // no window: deliver immediately
	cfg.Notifications.RateLimit = 2
	cfg.Notifications.RateLimitWindow = time.Hour
	cfg.Notifications.MaxAttempts = 5
	cfg.Notifications.RetryDelay = time.Hour

	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)
	prov.fail = func(int) error { return errors.New("notify: webhook hook returned HTTP 500") }

	const n = 5
	for i := 0; i < n; i++ {
		mgr.RecordTransition(ctx,
			pvTransition(model.KindMonitor, fmt.Sprintf("m%d", i), model.StateUp, model.StateDown, pvBase),
			model.ResultUnreachable, "connection refused")
	}

	if err := d.Tick(ctx, pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if got := prov.count(); got != 2 {
		t.Fatalf("provider attempts = %d, want the rate limit 2: a failed attempt must consume the budget", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = ?`, store.JobRateLimited); got != n-2 {
		t.Errorf("rate_limited jobs = %d, want %d", got, n-2)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = ?`, store.JobQueued); got != 2 {
		t.Errorf("queued jobs = %d, want 2 (the attempted jobs await their retry)", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = ?`, store.JobDelivered); got != 0 {
		t.Errorf("delivered jobs = %d, want 0 (the provider always fails)", got)
	}
}

// TestRateLimitBoundsRetriesOfOneJob proves the budget is per attempt, not per
// job: one failing job retried across ticks stops at rate_limit, because each
// attempt consumes a unit. The fake clock makes the retries cheap — no sleeping.
func TestRateLimitBoundsRetriesOfOneJob(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 2
	cfg.Notifications.RateLimitWindow = time.Hour
	cfg.Notifications.MaxAttempts = 5
	cfg.Notifications.RetryDelay = time.Second

	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)
	prov.fail = func(int) error { return errors.New("notify: webhook hook returned HTTP 500") }

	mgr.RecordTransition(ctx,
		pvTransition(model.KindMonitor, "m0", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "connection refused")

	// Tick 1 attempts, tick 2 retries at the retry delay (second attempt), tick 3
	// finds the budget exhausted.
	for i, now := range []time.Time{pvBase, pvBase.Add(time.Second), pvBase.Add(2 * time.Second)} {
		if err := d.Tick(ctx, now); err != nil {
			t.Fatalf("Tick %d: %v", i+1, err)
		}
	}

	if got := prov.count(); got != 2 {
		t.Fatalf("provider attempts = %d, want the rate limit 2 across retries", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = ?`, store.JobRateLimited); got != 1 {
		t.Errorf("rate_limited jobs = %d, want 1", got)
	}
	if got := pvCount(t, db, `SELECT attempts FROM notification_jobs WHERE state = ?`, store.JobRateLimited); got != 2 {
		t.Errorf("attempts on the rate-limited job = %d, want 2", got)
	}
}
