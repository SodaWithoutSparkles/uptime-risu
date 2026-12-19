package notify

// Independent Phase 4 verification (§9.1–§9.4, §14.3) written against the REAL
// store plus the real Manager and Dispatcher. The provider is the only seam:
// every suppression, persistence and budget decision runs the production code.
//
// This file is additive; it never edits production code or other tests.

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

var pvBase = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

// pvStore opens a real database with an injected clock.
func pvStore(t *testing.T, clk clock.Clock) *store.DB {
	t.Helper()
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// pvCount runs a scalar count query through the read pool.
func pvCount(t *testing.T, db *store.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.ReadDB().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return n
}

// pvDest is a webhook destination; the URL is a placeholder because the
// provider seam is replaced in these tests.
func pvDest(id string) *config.Destination {
	return &config.Destination{
		ID:          id,
		Type:        config.DestinationTypeWebhook,
		URL:         "http://example.invalid/hook",
		Timeout:     time.Second,
		MaxAttempts: 3,
		RetryDelay:  time.Second,
	}
}

func pvConfig(dests ...*config.Destination) *config.Config {
	return &config.Config{
		Risu:        config.Risu{Name: "probe-1"},
		MonitorByID: map[string]*config.Monitor{},
		GroupByID:   map[string]*config.Group{},
		Notifications: &config.Notifications{
			// Zero is a hand-built-config shortcut for "no window"; a loaded
			// config requires a positive coalesce_window (D28). Tests that do
			// not opt into coalescing therefore deliver immediately.
			CoalesceWindow:  0,
			RateLimit:       1000,
			RateLimitWindow: time.Hour,
			MaxAttempts:     3,
			RetryDelay:      time.Second,
			Incidents: config.IncidentRules{
				Monitors: true,
				Groups:   true,
				Unknown:  true,
			},
			Destinations: dests,
		},
	}
}

// pvProvider is the fake delivery seam. fail(n) is consulted for the n-th
// (1-based) call and its non-nil result is the delivery error.
type pvProvider struct {
	mu    sync.Mutex
	calls []delivery
	fail  func(n int) error
}

func (p *pvProvider) send(_ context.Context, req delivery) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, req)
	if p.fail != nil {
		return p.fail(len(p.calls))
	}
	return nil
}

func (p *pvProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *pvProvider) resources() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.calls))
	for _, c := range p.calls {
		out = append(out, c.data.ResourceID)
	}
	return out
}

func pvDispatcher(t *testing.T, cfg *config.Config, db *store.DB, clk clock.Clock) (*Dispatcher, *pvProvider) {
	t.Helper()
	prov := &pvProvider{}
	d := NewDispatcher(cfg, db, clk, discardLogger())
	d.send = prov.send
	return d, prov
}

func pvTransition(kind model.ResourceKind, id string, from, to model.State, at time.Time) model.Transition {
	return model.Transition{
		ResourceKind: kind,
		ResourceID:   id,
		FromState:    from,
		ToState:      to,
		At:           at,
		Cause:        model.CauseCheck,
	}
}

// pvJobStates returns notification_jobs.state in id order.
func pvJobStates(t *testing.T, db *store.DB) []string {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(),
		`SELECT state FROM notification_jobs ORDER BY id`)
	if err != nil {
		t.Fatalf("query job states: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan job state: %v", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate job states: %v", err)
	}
	return out
}

// 1. Storm bound (§14.3) under D3. 100 failing resources are 100 distinct
// incidents, so coalescing — keyed per incident — does not collapse them; the
// per-destination rate limit does. Exactly one delivery, the rest terminal
// rate_limited, and no later window replays them. (The same-incident storm is
// covered separately; see TestPVGapCoalesceWindowDelayMultiDestination.)
func TestPVStormBoundRealStore(t *testing.T) {
	const window = 5 * time.Second
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	cfg.Notifications.CoalesceWindow = window
	cfg.Notifications.RateLimit = 1
	cfg.Notifications.RateLimitWindow = time.Hour

	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)

	const n = 100
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("m%03d", i)
		mgr.RecordTransition(context.Background(),
			pvTransition(model.KindMonitor, id, model.StateUp, model.StateDown, pvBase),
			model.ResultUnreachable, "connection refused")
	}

	if got := pvCount(t, db, `SELECT count(*) FROM incidents WHERE resolved_at IS NULL`); got != n {
		t.Fatalf("open incidents = %d, want %d", got, n)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'queued'`); got != n {
		t.Fatalf("queued jobs = %d, want %d", got, n)
	}

	// Pre-window: the D28 delay holds every job, so nothing is delivered and the
	// storm is still intact for the coalescing pass.
	tickAt(t, d, pvBase.Add(window-time.Nanosecond))
	if got := prov.count(); got != 0 {
		t.Fatalf("deliveries before the window = %d, want 0", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'queued'`); got != n {
		t.Fatalf("queued jobs before the window = %d, want %d", got, n)
	}

	tickAt(t, d, pvBase.Add(window))
	if got := prov.count(); got != 1 {
		t.Fatalf("deliveries in the first window = %d, want exactly 1", got)
	}

	// Several later windows: nothing may be replayed/retried from the storm.
	for w := 1; w <= 5; w++ {
		tickAt(t, d, pvBase.Add(time.Duration(w)*time.Hour))
	}
	if got := prov.count(); got != 1 {
		t.Errorf("total deliveries across later windows = %d, want 1 (the storm must not replay)", got)
	}

	delivered := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'delivered'`)
	limited := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'rate_limited'`)
	coalesced := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'coalesced'`)
	queued := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE state = 'queued'`)
	if delivered != 1 || limited != n-1 || coalesced != 0 || queued != 0 {
		t.Errorf("job states: delivered=%d rate_limited=%d coalesced=%d queued=%d, want 1/%d/0/0",
			delivered, limited, coalesced, queued, n-1)
	}
}

// 2. The rate limit is keyed on result_class: a config_error burst cannot spend
// the target_unreachable budget.
func TestPVRateLimitKeyedOnResultClass(t *testing.T) {
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	// Hand-built-config shortcut for "no window" (loaded configs require a
	// positive coalesce_window, D28): keep the rate limit as the only bound.
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 1
	cfg.Notifications.RateLimitWindow = time.Hour

	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)

	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "bad-config", model.StateUp, model.StateDown, pvBase),
		model.ResultConfigError, "missing executable")
	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("tick 1: %v", err)
	}

	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "bad-config-2", model.StateUp, model.StateDown, pvBase),
		model.ResultConfigError, "missing executable")
	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("tick 2: %v", err)
	}

	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "unreachable", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "no route to host")
	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("tick 3: %v", err)
	}

	got := pvJobStates(t, db)
	want := []string{store.JobDelivered, store.JobRateLimited, store.JobDelivered}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("job states = %v, want %v (unreachable must not be throttled by config_error)", got, want)
	}
	if prov.count() != 2 {
		t.Errorf("deliveries = %d, want 2", prov.count())
	}
}

// 3. A silence suppresses delivery only: the incident opens and stays open, the
// job records `silenced`, the store's state tables are untouched, and after the
// silence expires the next job delivers.
func TestPVSilenceInvariantRealStore(t *testing.T) {
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)

	if _, err := db.CreateSilence(context.Background(), store.Silence{
		ResourceKind: model.KindMonitor,
		ResourceID:   "web",
		CreatedAt:    pvBase,
		Until:        pvBase.Add(time.Hour),
		Reason:       "maintenance",
	}); err != nil {
		t.Fatalf("CreateSilence: %v", err)
	}

	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "web", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "boom")

	if _, open, err := db.OpenIncidentFor(context.Background(), model.KindMonitor, "web"); err != nil || !open {
		t.Fatalf("incident not opened under an active silence: open=%v err=%v", open, err)
	}

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("Tick under silence: %v", err)
	}
	if got := prov.count(); got != 0 {
		t.Fatalf("deliveries under an active silence = %d, want 0", got)
	}
	if got := pvJobStates(t, db); len(got) != 1 || got[0] != store.JobSilenced {
		t.Fatalf("job states under silence = %v, want [silenced]", got)
	}

	// The incident must still exist and be open; notify must not have written
	// any transition or interval (§9.1 "silence suppresses delivery only").
	if _, open, err := db.OpenIncidentFor(context.Background(), model.KindMonitor, "web"); err != nil || !open {
		t.Errorf("incident no longer open after silencing: open=%v err=%v", open, err)
	}
	if n := pvCount(t, db, `SELECT count(*) FROM transitions`); n != 0 {
		t.Errorf("transitions written by notify = %d, want 0", n)
	}
	if n := pvCount(t, db, `SELECT count(*) FROM state_intervals`); n != 0 {
		t.Errorf("state_intervals written by notify = %d, want 0", n)
	}

	// After the silence expires a new job (the resolve) is delivered.
	resolveAt := pvBase.Add(2 * time.Hour)
	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "web", model.StateDown, model.StateUp, resolveAt),
		model.ResultOK, "")
	tickAt(t, d, resolveAt)
	if got := prov.count(); got != 1 {
		t.Fatalf("deliveries after silence expiry = %d, want 1", got)
	}
	states := pvJobStates(t, db)
	if len(states) != 2 || states[1] != store.JobDelivered {
		t.Errorf("job states = %v, want the resolved job delivered", states)
	}
	inc, err := db.IncidentByID(context.Background(), 1)
	if err != nil {
		t.Fatalf("IncidentByID: %v", err)
	}
	if inc.ResolvedAt.IsZero() {
		t.Errorf("incident not resolved after UP transition")
	}
}

// 4. Dedup: repeated DOWN transitions yield one open incident and one opened
// job per destination; UP resolves it exactly once.
func TestPVDedupRealStore(t *testing.T) {
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"), pvDest("d2"))
	mgr := NewManager(cfg, db, clk, discardLogger())

	for i := 0; i < 3; i++ {
		mgr.RecordTransition(context.Background(),
			pvTransition(model.KindMonitor, "web", model.StateUp, model.StateDown, pvBase.Add(time.Duration(i)*time.Minute)),
			model.ResultUnreachable, "refused")
	}
	if got := pvCount(t, db, `SELECT count(*) FROM incidents`); got != 1 {
		t.Errorf("incidents = %d, want 1 after repeated DOWN", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE event = 'opened'`); got != 2 {
		t.Errorf("opened jobs = %d, want one per destination (2)", got)
	}

	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "web", model.StateDown, model.StateUp, pvBase.Add(time.Hour)),
		model.ResultOK, "")
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE event = 'resolved'`); got != 2 {
		t.Errorf("resolved jobs = %d, want one per destination (2)", got)
	}
	// A second UP must not resolve anything again.
	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "web", model.StateDown, model.StateUp, pvBase.Add(2*time.Hour)),
		model.ResultOK, "")
	if got := pvCount(t, db, `SELECT count(*) FROM notification_jobs WHERE event = 'resolved'`); got != 2 {
		t.Errorf("resolved jobs after a duplicate UP = %d, want 2", got)
	}
	if got := pvCount(t, db, `SELECT count(*) FROM incidents WHERE resolved_at IS NULL`); got != 0 {
		t.Errorf("open incidents after resolve = %d, want 0", got)
	}
}

// 5a. A destination failing twice then succeeding is delivered with attempts=3.
func TestPVRetriesThenSuccessRealStore(t *testing.T) {
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	cfg.Notifications.MaxAttempts = 3
	cfg.Notifications.RetryDelay = time.Second
	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)
	prov.fail = func(n int) error {
		if n <= 2 {
			return fmt.Errorf("attempt %d refused", n)
		}
		return nil
	}

	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "web", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "refused")

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if err := d.Tick(context.Background(), pvBase.Add(time.Second)); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	if err := d.Tick(context.Background(), pvBase.Add(2*time.Second)); err != nil {
		t.Fatalf("tick 3: %v", err)
	}
	if got := pvJobStates(t, db); len(got) != 1 || got[0] != store.JobDelivered {
		t.Fatalf("job states = %v, want [delivered]", got)
	}
	var attempts int
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT attempts FROM notification_jobs`).Scan(&attempts); err != nil {
		t.Fatalf("read attempts: %v", err)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3", attempts)
	}
	if prov.count() != 3 {
		t.Errorf("delivery attempts = %d, want 3", prov.count())
	}
}

// 5b. A permanently failing destination ends `failed` after max_attempts, Tick
// returns no delivery error, and a healthy sibling is still delivered.
func TestPVRetriesExhaustAndDoNotBlockRealStore(t *testing.T) {
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("bad"), pvDest("good"))
	cfg.Notifications.MaxAttempts = 2
	cfg.Notifications.RetryDelay = time.Second
	for _, dest := range cfg.Notifications.Destinations {
		dest.MaxAttempts = 2
		dest.RetryDelay = time.Second
	}
	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)
	// The bad destination is distinguished by its id in the delivery.
	prov.fail = func(n int) error {
		d := prov.calls[n-1].destination
		if d != nil && d.ID == "bad" {
			return fmt.Errorf("bad destination down")
		}
		return nil
	}

	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindMonitor, "web", model.StateUp, model.StateDown, pvBase),
		model.ResultUnreachable, "refused")

	if err := d.Tick(context.Background(), pvBase); err != nil {
		t.Fatalf("tick 1 returned a delivery error: %v", err)
	}
	if err := d.Tick(context.Background(), pvBase.Add(time.Second)); err != nil {
		t.Fatalf("tick 2 returned a delivery error: %v", err)
	}

	states := pvJobStates(t, db)
	want := []string{store.JobFailed, store.JobDelivered}
	if strings.Join(states, ",") != strings.Join(want, ",") {
		t.Errorf("job states = %v, want %v (bad exhausted, good delivered)", states, want)
	}
	// The good destination delivered on the first tick even though the bad one
	// was failing: delivery failure never blocks scheduling.
	deliveredGood := 0
	for _, c := range prov.calls {
		if c.destination != nil && c.destination.ID == "good" {
			deliveredGood++
		}
	}
	if deliveredGood != 1 {
		t.Errorf("good deliveries = %d, want 1", deliveredGood)
	}
}

// 6. Roll-up: a child of an open roll_up group is `rolled_up` (no delivery)
// while a sibling outside the group delivers; the child incident still exists.
func TestPVRollUpRealStore(t *testing.T) {
	clk := clock.NewFake(pvBase)
	db := pvStore(t, clk)
	cfg := pvConfig(pvDest("d1"))
	g := &config.Group{
		ID:      "g1",
		Enabled: true,
		RollUp:  true,
		Members: []config.Member{{ID: "child", Kind: model.KindMonitor, Enabled: true}},
	}
	cfg.Groups = []*config.Group{g}
	cfg.GroupByID = map[string]*config.Group{"g1": g}
	cfg.Notifications.Destinations[0].Resources = []string{"child", "sib"}

	mgr := NewManager(cfg, db, clk, discardLogger())
	d, prov := pvDispatcher(t, cfg, db, clk)

	// Open the group incident (its own job is filtered out by Resources).
	mgr.RecordTransition(context.Background(),
		pvTransition(model.KindGroup, "g1", model.StateUp, model.StateDown, pvBase),
		"", "")
	// Child inside the group, and a sibling outside it.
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
		t.Fatalf("delivered resources = %v, want [sib] (child must be rolled up)", got)
	}
	states := pvJobStates(t, db)
	if len(states) != 2 || states[0] != store.JobRolledUp || states[1] != store.JobDelivered {
		t.Errorf("job states = %v, want [rolled_up delivered]", states)
	}
	if _, open, err := db.OpenIncidentFor(context.Background(), model.KindMonitor, "child"); err != nil || !open {
		t.Errorf("child incident missing after roll-up: open=%v err=%v", open, err)
	}
}
