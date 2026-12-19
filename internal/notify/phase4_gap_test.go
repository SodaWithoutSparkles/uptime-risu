package notify

// Independent Phase 4 gap-filling verification (§9.1–§9.4, §14.3). Additive
// only: these tests edit no production code and reuse the real store, Manager
// and Dispatcher; the provider seam is the only fake.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// 1. Coalescing across MORE THAN ONE destination: before CreatedAt+window
// nothing is dispatched; at the boundary every job is delivered exactly once
// per destination — the coalescing key is (destination, incident, event), so
// distinct incidents are never collapsed (D3). Later windows replay nothing.
// This is the multi-destination form of the §14.3 bound.
func TestPVGapCoalesceWindowDelayMultiDestination(t *testing.T) {
	const window = 5 * time.Second
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"), pvDest("d2"))
	cfg.Notifications.CoalesceWindow = window
	cfg.Notifications.RateLimit = 1000
	cfg.Notifications.RateLimitWindow = time.Hour

	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)

	const resources = 3
	for i := 0; i < resources; i++ {
		mgr.RecordTransition(context.Background(),
			pvTransition(model.KindMonitor, fmt.Sprintf("m%d", i), model.StateUp, model.StateDown, pvBase),
			model.ResultUnreachable, "refused")
	}
	const jobs = resources * 2

	// 1ns before the window: every job is still queued and nothing was sent.
	tickAt(t, d, pvBase.Add(window-time.Nanosecond))
	if got := prov.count(); got != 0 {
		t.Fatalf("deliveries before CreatedAt+window = %d, want 0", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'queued'`); got != jobs {
		t.Fatalf("queued before window = %d, want %d", got, jobs)
	}

	// At the boundary: one delivery per (destination, incident, event), so every
	// job — three resources times two destinations — is delivered once.
	tickAt(t, d, pvBase.Add(window))
	if got := prov.count(); got != jobs {
		t.Fatalf("deliveries at the window = %d, want one per destination and incident (%d)", got, jobs)
	}
	delivered := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'delivered'`)
	coalesced := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'coalesced'`)
	queued := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'queued'`)
	if delivered != jobs || coalesced != 0 || queued != 0 {
		t.Fatalf("states delivered=%d coalesced=%d queued=%d, want %d/0/0 (distinct incidents are distinct keys)",
			delivered, coalesced, queued, jobs)
	}

	// Later windows must not replay the jobs.
	for w := 1; w <= 4; w++ {
		tickAt(t, d, pvBase.Add(time.Duration(w)*time.Hour))
	}
	if got := prov.count(); got != jobs {
		t.Errorf("deliveries across later windows = %d, want %d (each job is delivered once)", got, jobs)
	}
}

// 2. Falsification of the pre-window assertion above: the SAME configuration
// with the delay removed (CoalesceWindow == 0, the hand-built no-window
// shortcut) delivers at the very instant the delayed test asserts zero
// deliveries. So the delay, not the test setup, is what holds the jobs.
func TestPVGapCoalesceDelayIsLoadBearing(t *testing.T) {
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"), pvDest("d2"))
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 1000
	cfg.Notifications.RateLimitWindow = time.Hour

	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)

	for i := 0; i < 3; i++ {
		mgr.RecordTransition(context.Background(),
			pvTransition(model.KindMonitor, fmt.Sprintf("m%d", i), model.StateUp, model.StateDown, pvBase),
			model.ResultUnreachable, "refused")
	}

	// With the delay removed (CoalesceWindow == 0 disables the coalescing step
	// entirely) a tick at the recording instant delivers every job immediately.
	// The delayed test asserts zero deliveries at this same instant, so its
	// assertion is load-bearing rather than vacuous.
	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.count(); got != 6 {
		t.Fatalf("deliveries with CoalesceWindow=0 = %d, want 6 (one per job); the pre-window assertion would be vacuous", got)
	}
}

// 3. Rate limit as the last line of defence, with coalescing effectively off:
// 100 same-class failures cannot exceed the configured budget, the excess is
// terminally rate_limited, and later windows replay nothing (§9.3).
func TestPVGapRateLimitStormBound(t *testing.T) {
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 3
	cfg.Notifications.RateLimitWindow = time.Hour

	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)

	const n = 100
	for i := 0; i < n; i++ {
		mgr.RecordTransition(context.Background(),
			pvTransition(model.KindMonitor, fmt.Sprintf("m%03d", i), model.StateUp, model.StateDown, pvBase),
			model.ResultUnreachable, "no route")
	}

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.count(); got != 3 {
		t.Fatalf("deliveries in one window = %d, want the rate limit 3", got)
	}
	delivered := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'delivered'`)
	limited := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'rate_limited'`)
	if delivered != 3 || limited != n-3 {
		t.Fatalf("states delivered=%d rate_limited=%d, want 3/%d", delivered, limited, n-3)
	}

	for w := 1; w <= 3; w++ {
		if err := d.Tick(context.Background(), pvBase.Add(time.Duration(w)*time.Hour)); err != nil {
			t.Fatalf("Tick(+%dh): %v", w, err)
		}
	}
	if got := prov.count(); got != 3 {
		t.Errorf("deliveries across later windows = %d, want 3 (rate_limited is terminal)", got)
	}
}

// 4. Roll-up walks the ancestor closure: an intermediate group with roll_up
// false does not stop the walk, so an open outer group with roll_up true
// suppresses the grandchild's delivery while the child incident still exists.
// A sibling outside the hierarchy still delivers.
func TestPVGapNestedRollUpAncestor(t *testing.T) {
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))

	inner := &config.Group{
		ID:      "inner",
		Enabled: true,
		RollUp:  false, // must not stop the upward walk
		Members: []config.Member{{ID: "child", Kind: model.KindMonitor, Enabled: true}},
	}
	outer := &config.Group{
		ID:      "outer",
		Enabled: true,
		RollUp:  true,
		Members: []config.Member{{ID: "inner", Kind: model.KindGroup, Enabled: true}},
	}
	cfg.Groups = []*config.Group{inner, outer}
	cfg.GroupByID = map[string]*config.Group{"inner": inner, "outer": outer}
	cfg.Notifications.Destinations[0].Resources = []string{"child", "sib"}

	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)

	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindGroup, "outer", model.StateUp, model.StateDown, pvBase), "", "")
	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindGroup, "inner", model.StateUp, model.StateDown, pvBase), "", "")
	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "child", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "refused")
	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "sib", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "refused")

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := prov.resources(); len(got) != 1 || got[0] != "sib" {
		t.Fatalf("delivered resources = %v, want [sib] (grandchild must be rolled up)", got)
	}
	states := pvJobStates(t, db)
	if strings.Join(states, ",") != store.JobRolledUp+","+store.JobDelivered {
		t.Errorf("job states = %v, want [rolled_up delivered]", states)
	}
	if _, open, err := db.OpenIncidentFor(context.Background(), model.KindMonitor, "child"); err != nil || !open {
		t.Errorf("grandchild incident missing after roll-up: open=%v err=%v", open, err)
	}
	if _, open, err := db.OpenIncidentFor(context.Background(), model.KindGroup, "outer"); err != nil || !open {
		t.Errorf("outer group incident missing: open=%v err=%v", open, err)
	}
}

// 5. Failure-period dedup is scoped to one incident: after UP resolves the
// open incident, a later DOWN opens a NEW incident with a new opened job. The
// first UP resolved exactly once.
func TestPVGapNewIncidentAfterResolve(t *testing.T) {
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	mgr := NewManager(cfg, db, clk, discardLogger())

	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "web", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "refused")
	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "web", model.StateDown, model.StateUp, pvBase.Add(time.Minute)),
		model.ResultOK, "")
	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "web", model.StateUp, model.StateDown, pvBase.Add(2*time.Minute)),
		model.ResultUnreachable, "refused again")

	if got := pvCount(t, db, `SELECT count(*) FROM incidents`); got != 2 {
		t.Fatalf("incidents = %d, want 2 failure periods", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE event = 'opened'`); got != 2 {
		t.Errorf("opened jobs = %d, want 2 (one per failure period)", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE event = 'resolved'`); got != 1 {
		t.Errorf("resolved jobs = %d, want 1", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM incidents WHERE resolved_at IS NULL`); got != 1 {
		t.Errorf("open incidents = %d, want 1 (the second failure period)", got)
	}
}

// 6. A silence's end is exclusive: at exactly until_at it no longer suppresses,
// while a sibling silence with a later end still does. Delivery is the only
// difference; both incidents exist and stay open.
func TestPVGapSilenceExpiryBoundary(t *testing.T) {
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)

	if _, err := db.CreateSilence(context.Background(), store.Silence{
		ResourceKind: model.KindMonitor, ResourceID: "early",
		CreatedAt: pvBase, Until: pvBase.Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateSilence early: %v", err)
	}
	if _, err := db.CreateSilence(context.Background(), store.Silence{
		ResourceKind: model.KindMonitor, ResourceID: "edge",
		CreatedAt: pvBase, Until: pvBase.Add(30 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateSilence edge: %v", err)
	}

	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "early", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "boom")
	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "edge", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "boom")

	// exactly until_at of "edge": suppression has ended for it.
	tickAt(t, d, pvBase.Add(30*time.Minute))
	states := pvJobStates(t, db)
	if strings.Join(states, ",") != store.JobSilenced+","+store.JobDelivered {
		t.Errorf("job states = %v, want [silenced delivered] at the exclusive boundary", states)
	}
	if got := prov.count(); got != 1 {
		t.Errorf("deliveries = %d, want 1", got)
	}
	for _, id := range []string{"early", "edge"} {
		if _, open, err := db.OpenIncidentFor(context.Background(), model.KindMonitor, id); err != nil || !open {
			t.Errorf("incident for %s missing/closed under silence: open=%v err=%v", id, open, err)
		}
	}
}
