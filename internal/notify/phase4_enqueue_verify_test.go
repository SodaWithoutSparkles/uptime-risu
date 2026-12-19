package notify

// Independent Phase 4 verification of the enqueue-time coalescing rule
// (§9.3, D28). A transition may have happened long before the Manager could
// enqueue it (a slow check), but the dispatcher must wait the full window from
// the time the job became visible, not from the observation timestamp.

import (
	"context"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// TestPVCoalesceWindowStartsAtEnqueueTime pins the exact boundary:
//
//	transition at t0, enqueue at t0+1h, window 10s
//	tick at t0+10s          → nothing (the transition time must not start the window)
//	tick at enqueue         → nothing
//	tick at enqueue+10s-1ns → nothing
//	tick at enqueue+10s     → exactly one delivery
//
// The first tick is the falsifier: with CreatedAt taken from t.At, the window
// would already be over and the job would deliver 59m50s before its calculated
// enqueue-time boundary.
func TestPVCoalesceWindowStartsAtEnqueueTime(t *testing.T) {
	const window = 10 * time.Second
	transitionAt := pvBase
	enqueuedAt := pvBase.Add(time.Hour)

	clk := clock.NewFake(enqueuedAt)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	cfg.Notifications.CoalesceWindow = window
	cfg.Notifications.RateLimit = 100
	cfg.Notifications.RateLimitWindow = time.Hour

	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)

	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "web", model.StateUp, model.StateDown, transitionAt),
		model.ResultUnreachable, "connection refused")

	// The job is durable immediately; only delivery waits.
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'queued'`); got != 1 {
		t.Fatalf("queued jobs = %d, want 1", got)
	}
	var createdAt time.Time
	if jobs, err := db.PendingJobs(context.Background(), enqueuedAt, 10); err != nil || len(jobs) != 1 {
		t.Fatalf("PendingJobs = %d, %v; want 1", len(jobs), err)
	} else {
		createdAt = jobs[0].CreatedAt
	}
	if !createdAt.Equal(enqueuedAt) {
		t.Fatalf("CreatedAt = %s, want the enqueue time %s", createdAt, enqueuedAt)
	}

	// A tick at the transition time plus the window must NOT deliver: the
	// window started at enqueue, not at the observation.
	tickAt(t, d, transitionAt.Add(window))
	if got := prov.count(); got != 0 {
		t.Fatalf("deliveries at transition+window = %d, want 0 (window must start at enqueue)", got)
	}

	// A tick at the enqueue instant also delivers nothing.
	tickAt(t, d, enqueuedAt)
	if got := prov.count(); got != 0 {
		t.Fatalf("deliveries at enqueue = %d, want 0", got)
	}

	// 1ns before the enqueue-time boundary: still nothing.
	boundary := enqueuedAt.Add(window)
	tickAt(t, d, boundary.Add(-time.Nanosecond))
	if got := prov.count(); got != 0 {
		t.Fatalf("deliveries 1ns before the boundary = %d, want 0", got)
	}

	// At the boundary the job delivers exactly once.
	tickAt(t, d, boundary)
	if got := prov.count(); got != 1 {
		t.Fatalf("deliveries at the boundary = %d, want 1", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'delivered'`); got != 1 {
		t.Errorf("delivered jobs = %d, want 1", got)
	}
	// Later ticks must not replay it.
	tickAt(t, d, boundary.Add(time.Hour))
	if got := prov.count(); got != 1 {
		t.Errorf("deliveries after a later tick = %d, want 1", got)
	}
}
