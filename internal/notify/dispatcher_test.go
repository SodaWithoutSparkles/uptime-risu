package notify

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

func newTestDispatcher(cfg *config.Config, st *fakeStore) (*Dispatcher, *fakeProvider) {
	clk := clock.NewFake(t0)
	st.clk = clk
	d := NewDispatcher(cfg, st, clk, discardLogger())
	p := &fakeProvider{}
	d.send = p.send
	return d, p
}

// TestDispatcherSilenceSuppressesDeliveryOnly covers §9.1/§14.2: an active
// silence marks the job silenced, no provider is called, and the incident is
// untouched.
func TestDispatcherSilenceSuppressesDeliveryOnly(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	st.addIncident(model.KindMonitor, "web", t0)
	seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))
	st.addSilence(model.KindMonitor, "web", t0.Add(time.Hour))

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if got := p.callCount(); got != 0 {
		t.Errorf("provider calls = %d, want 0", got)
	}
	if got := st.countJobs(store.JobSilenced); got != 1 {
		t.Errorf("silenced jobs = %d, want 1", got)
	}
	if got := st.openIncidentCount(); got != 1 {
		t.Errorf("open incidents = %d, want 1 (silence never resolves)", got)
	}
	if got := st.countJobs(store.JobDelivered) + st.countJobs(store.JobFailed); got != 0 {
		t.Errorf("delivery-side outcomes = %d, want 0", got)
	}
}

// TestDispatcherSilenceExpiryDelivers covers the exclusive until_at boundary: a
// silence that has passed no longer suppresses.
func TestDispatcherSilenceExpiryDelivers(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	st.addIncident(model.KindMonitor, "web", t0)
	seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))
	st.addSilence(model.KindMonitor, "web", t0.Add(time.Minute))

	d, p := newTestDispatcher(cfg, st)
	tickAt(t, d, t0.Add(time.Minute))
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1 after silence expiry", got)
	}
}

// groupConfig builds a config whose group "edge" contains the given monitors.
func groupConfig(rollUp bool, members ...string) *config.Config {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	ms := make([]config.Member, 0, len(members))
	for _, m := range members {
		ms = append(ms, config.Member{ID: m, Kind: model.KindMonitor, Enabled: true})
	}
	g := &config.Group{ID: "edge", Enabled: true, RollUp: rollUp, Members: ms}
	cfg.Groups = []*config.Group{g}
	cfg.GroupByID["edge"] = g
	return cfg
}

// TestDispatcherRollUpSuppressesChildNotSibling covers §9.3 roll-up: a child of
// a group with an open incident is suppressed, a resource outside the group is
// not.
func TestDispatcherRollUpSuppressesChildNotSibling(t *testing.T) {
	cfg := groupConfig(true, "web")
	st := &fakeStore{}
	st.addIncident(model.KindGroup, "edge", t0)
	seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))
	seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "sibling", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if got := st.countJobs(store.JobRolledUp); got != 1 {
		t.Errorf("rolled_up jobs = %d, want 1", got)
	}
	if got := st.countJobs(store.JobDelivered); got != 1 {
		t.Errorf("delivered jobs = %d, want 1 (the sibling)", got)
	}
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1", got)
	}
	if p.calls[0].data.ResourceID != "sibling" {
		t.Errorf("delivered resource = %q, want sibling", p.calls[0].data.ResourceID)
	}
}

// TestDispatcherRollUpDisabledDoesNotSuppress covers the per-group switch.
func TestDispatcherRollUpDisabledDoesNotSuppress(t *testing.T) {
	cfg := groupConfig(false, "web")
	st := &fakeStore{}
	st.addIncident(model.KindGroup, "edge", t0)
	seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := st.countJobs(store.JobRolledUp); got != 0 {
		t.Errorf("rolled_up jobs = %d, want 0", got)
	}
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1", got)
	}
}

func TestDispatcherDisabledGroupWithOpenIncident(t *testing.T) {
	ctx := t.Context()
	clk := clock.NewFake(t0)
	db := pvStore(t, clk)
	cfg := groupConfig(true, "web")
	cfg.Notifications.Destinations[0].Resources = []string{"web"}
	mgr := NewManager(cfg, db, clk, discardLogger())
	if err := mgr.RecordTransition(ctx, pvTransition(model.KindGroup, "edge", model.StateUp, model.StateDown, t0), "", ""); err != nil {
		t.Fatal(err)
	}

	// Disabling the parent stops its evaluations, leaving the old incident open.
	cfg.GroupByID["edge"].Enabled = false
	if err := mgr.RecordTransition(ctx, pvTransition(model.KindMonitor, "web", model.StateUp, model.StateDown, t0), model.ResultUnreachable, ""); err != nil {
		t.Fatal(err)
	}
	d, provider := pvDispatcher(t, cfg, db, clk)
	if err := d.Tick(ctx, t0); err != nil {
		t.Fatal(err)
	}
	if got := provider.resources(); len(got) != 1 || got[0] != "web" {
		t.Fatalf("delivered %v, want [web], job states %v", got, pvJobStates(t, db))
	}
	if _, open, err := db.OpenIncidentFor(ctx, model.KindGroup, "edge"); err != nil || !open {
		t.Fatalf("OpenIncidentFor(group, edge) = (open=%v, err=%v), want open incident", open, err)
	}
	if got := pvJobStates(t, db); len(got) != 1 || got[0] != store.JobDelivered {
		t.Fatalf("job states = %v, want [%s]", got, store.JobDelivered)
	}
}

// TestDispatcherDisabledIntermediateGroupDoesNotRollUp verifies that a disabled
// group between an open roll-up ancestor and a monitor breaks the roll-up path.
func TestDispatcherDisabledIntermediateGroupDoesNotRollUp(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	mid := &config.Group{
		ID:      "mid",
		Enabled: false,
		Members: []config.Member{{ID: "web", Kind: model.KindMonitor, Enabled: true}},
	}
	outer := &config.Group{
		ID:      "outer",
		Enabled: true,
		RollUp:  true,
		Members: []config.Member{{ID: "mid", Kind: model.KindGroup, Enabled: true}},
	}
	cfg.Groups = []*config.Group{outer, mid}
	cfg.GroupByID["outer"] = outer
	cfg.GroupByID["mid"] = mid

	st := &fakeStore{}
	st.addIncident(model.KindGroup, "outer", t0)
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := p.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
	if p.calls[0].data.ResourceID != "web" {
		t.Errorf("delivered resource = %q, want web", p.calls[0].data.ResourceID)
	}
	if got := jobState(t, st, job.ID); got != store.JobDelivered {
		t.Errorf("state = %q, want %q", got, store.JobDelivered)
	}
	if got := st.countJobs(store.JobRolledUp); got != 0 {
		t.Errorf("rolled_up jobs = %d, want 0", got)
	}
}

// TestDispatcherDisabledMonitorMemberDoesNotRollUp verifies that a disabled
// membership edge does not roll up a stale queued job for that monitor.
func TestDispatcherDisabledMonitorMemberDoesNotRollUp(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	edge := &config.Group{
		ID:      "edge",
		Enabled: true,
		RollUp:  true,
		Members: []config.Member{{ID: "web", Kind: model.KindMonitor, Enabled: false}},
	}
	cfg.Groups = []*config.Group{edge}
	cfg.GroupByID["edge"] = edge

	st := &fakeStore{}
	st.addIncident(model.KindGroup, "edge", t0)
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := p.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
	if p.calls[0].data.ResourceID != "web" {
		t.Errorf("delivered resource = %q, want web", p.calls[0].data.ResourceID)
	}
	if got := jobState(t, st, job.ID); got != store.JobDelivered {
		t.Errorf("state = %q, want %q", got, store.JobDelivered)
	}
	if got := st.countJobs(store.JobRolledUp); got != 0 {
		t.Errorf("rolled_up jobs = %d, want 0", got)
	}
}

type cancelOnRollUpStore struct {
	*fakeStore
	cancel            context.CancelFunc
	hasOpenCalls      int
	lastDeliveryCalls int
	reserveCalls      int
}

func (s *cancelOnRollUpStore) HasOpenIncident(ctx context.Context, kind model.ResourceKind, id string) (bool, error) {
	s.hasOpenCalls++
	s.cancel()
	return false, ctx.Err()
}

func (s *cancelOnRollUpStore) LastDelivery(ctx context.Context, key store.DeliveryKey) (time.Time, bool, error) {
	s.lastDeliveryCalls++
	return s.fakeStore.LastDelivery(ctx, key)
}

func (s *cancelOnRollUpStore) ReserveAttempt(ctx context.Context, jobID int64, window time.Duration, limit int, timeout, retryDelay time.Duration) (bool, time.Time, error) {
	s.reserveCalls++
	return s.fakeStore.ReserveAttempt(ctx, jobID, window, limit, timeout, retryDelay)
}

// TestDispatcherRollUpAbortsOnCancel verifies that a cancelled context stops
// the ancestor walk without logging a spurious error or falling through to
// LastDelivery or ReserveAttempt.
func TestDispatcherRollUpAbortsOnCancel(t *testing.T) {
	const window = time.Second
	cfg := coalesceConfig(window)
	edge := &config.Group{
		ID:      "edge",
		Enabled: true,
		RollUp:  true,
		Members: []config.Member{{ID: "web", Kind: model.KindMonitor, Enabled: true}},
	}
	backup := &config.Group{
		ID:      "backup",
		Enabled: true,
		RollUp:  true,
		Members: []config.Member{{ID: "web", Kind: model.KindMonitor, Enabled: true}},
	}
	cfg.Groups = []*config.Group{edge, backup}
	cfg.GroupByID["edge"] = edge
	cfg.GroupByID["backup"] = backup

	st := &fakeStore{}
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wrapped := &cancelOnRollUpStore{fakeStore: st, cancel: cancel}

	var logs bytes.Buffer
	clk := clock.NewFake(t0.Add(window))
	st.clk = clk
	d := NewDispatcher(cfg, wrapped, clk, slog.New(slog.NewTextHandler(&logs, nil)))
	p := &fakeProvider{}
	d.send = p.send

	if err := d.Tick(ctx, t0.Add(window)); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if wrapped.hasOpenCalls != 1 {
		t.Errorf("HasOpenIncident calls = %d, want 1 (must stop before remaining ancestors)", wrapped.hasOpenCalls)
	}
	if wrapped.lastDeliveryCalls != 0 {
		t.Errorf("LastDelivery calls = %d, want 0", wrapped.lastDeliveryCalls)
	}
	if wrapped.reserveCalls != 0 {
		t.Errorf("ReserveAttempt calls = %d, want 0", wrapped.reserveCalls)
	}
	if got := p.callCount(); got != 0 {
		t.Errorf("provider calls = %d, want 0", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobQueued {
		t.Errorf("state = %q, want %q", got, store.JobQueued)
	}
	if logs.Len() != 0 {
		t.Errorf("unexpected logs on cancelled roll-up: %s", logs.String())
	}
}

func TestDispatcherGroupRecoversDuringTick(t *testing.T) {
	ctx := t.Context()
	clk := clock.NewFake(t0)
	db := pvStore(t, clk)
	cfg := groupConfig(true, "web", "api")
	cfg.Notifications.CoalesceWindow = time.Second
	cfg.Notifications.Destinations[0].Resources = []string{"web", "other", "api"}
	mgr := NewManager(cfg, db, clk, discardLogger())
	if err := mgr.RecordTransition(ctx, pvTransition(model.KindGroup, "edge", model.StateUp, model.StateDown, t0), "", ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"web", "other", "api"} {
		tr := pvTransition(model.KindMonitor, id, model.StateUp, model.StateDown, t0)
		if err := mgr.RecordTransition(ctx, tr, model.ResultUnreachable, ""); err != nil {
			t.Fatal(err)
		}
	}

	clk.Advance(2 * time.Second)
	d, provider := pvDispatcher(t, cfg, db, clk)
	// The parent recovers while the unrelated delivery is in flight.
	provider.fail = func(n int) error {
		if n == 1 {
			return mgr.RecordTransition(ctx, pvTransition(model.KindGroup, "edge", model.StateDown, model.StateUp, clk.Now()), "", "")
		}
		return nil
	}
	if err := d.Tick(ctx, clk.Now()); err != nil {
		t.Fatal(err)
	}
	if got := provider.resources(); len(got) != 2 || got[0] != "other" || got[1] != "api" {
		t.Fatalf("delivered %v, want [other api], job states %v", got, pvJobStates(t, db))
	}
	wantStates := []string{store.JobRolledUp, store.JobDelivered, store.JobDelivered}
	if got := pvJobStates(t, db); strings.Join(got, ",") != strings.Join(wantStates, ",") {
		t.Fatalf("job states = %v, want %v", got, wantStates)
	}
}

func TestDispatcherDefersSuppressionUntilDelivery(t *testing.T) {
	ctx := t.Context()
	clk := clock.NewFake(t0)
	db := pvStore(t, clk)
	cfg := groupConfig(true, "web", "backup")
	cfg.GroupByID["edge"].Policy = model.PolicyAny
	cfg.Notifications.CoalesceWindow = 10 * time.Second
	cfg.Notifications.Destinations[0].Resources = []string{"web", "db", "cache"}
	mgr := NewManager(cfg, db, clk, discardLogger())
	d, provider := pvDispatcher(t, cfg, db, clk)
	silence := func(id string, until time.Time) {
		t.Helper()
		if _, err := db.CreateSilence(ctx, store.Silence{ResourceKind: model.KindMonitor, ResourceID: id, Until: until}); err != nil {
			t.Fatal(err)
		}
	}
	silence("db", t0.Add(5*time.Second))
	if err := mgr.RecordTransition(ctx, pvTransition(model.KindGroup, "edge", model.StateUp, model.StateDown, t0), "", ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"web", "db", "cache"} {
		if err := mgr.RecordTransition(ctx, pvTransition(model.KindMonitor, id, model.StateUp, model.StateDown, t0), model.ResultUnreachable, ""); err != nil {
			t.Fatal(err)
		}
	}
	tickAt(t, d, t0.Add(time.Second))

	// Backup recovers while web stays down. The db silence expires and a new
	// silence starts on cache, all before the first eligible delivery.
	clk.Advance(4 * time.Second)
	if err := mgr.RecordTransition(ctx, pvTransition(model.KindGroup, "edge", model.StateDown, model.StateDegraded, clk.Now()), "", ""); err != nil {
		t.Fatal(err)
	}
	silence("cache", t0.Add(time.Minute))
	tickAt(t, d, t0.Add(10*time.Second))
	if got := provider.resources(); strings.Join(got, ",") != "web,db" {
		t.Fatalf("delivered %v, want [web db], job states %v", got, pvJobStates(t, db))
	}
}

// TestDispatcherGroupWithClosedIncidentDoesNotRollUp: roll-up needs an *open*
// ancestor incident.
func TestDispatcherGroupWithClosedIncidentDoesNotRollUp(t *testing.T) {
	cfg := groupConfig(true, "web")
	st := &fakeStore{}
	st.addIncident(model.KindGroup, "edge", t0)
	// Resolve it.
	if _, err := st.ResolveIncident(context.Background(), model.KindGroup, "edge", t0.Add(time.Minute), nil); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1", got)
	}
}

// TestDispatcherCoalescingAbsorbsStorm covers §9.3/§14.3: a correlated storm is
// bounded by the coalescing window, and the excess is coalesced — never
// deferred to a later window.
func TestDispatcherCoalescingAbsorbsStorm(t *testing.T) {
	const window = 10 * time.Second
	cfg := newTestConfig()
	cfg.Notifications.CoalesceWindow = window
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}

	st := &fakeStore{}
	for i := 0; i < 100; i++ {
		seedJob(t, st, "all", "opened", model.ResultConfigError, t0,
			testData(model.KindMonitor, "m", model.StateUp, model.StateDown))
	}

	d, p := newTestDispatcher(cfg, st)

	// Before the window elapses nothing is dispatchable: the D28 delay is what
	// lets the storm accumulate so it can be coalesced.
	tickAt(t, d, t0.Add(window-time.Nanosecond))
	if got := p.callCount(); got != 0 {
		t.Errorf("provider calls before the window = %d, want 0", got)
	}
	if got := st.countJobs(store.JobQueued); got != 100 {
		t.Errorf("queued jobs before the window = %d, want 100", got)
	}

	tickAt(t, d, t0.Add(window))
	if got := st.countJobs(store.JobDelivered); got != 1 {
		t.Errorf("delivered = %d, want 1", got)
	}
	if got := st.countJobs(store.JobCoalesced); got != 99 {
		t.Errorf("coalesced = %d, want 99", got)
	}
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1", got)
	}

	// Later windows must not replay the storm: every excess job is terminal.
	tickAt(t, d, t0.Add(30*time.Second))
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls after later window = %d, want 1", got)
	}
}

type failFirstReserveStore struct {
	*fakeStore
	failOnce bool
}

func (s *failFirstReserveStore) ReserveAttempt(ctx context.Context, jobID int64, window time.Duration, limit int, timeout, retryDelay time.Duration) (bool, time.Time, error) {
	if s.failOnce {
		s.failOnce = false
		return false, time.Time{}, errBoom
	}
	return s.fakeStore.ReserveAttempt(ctx, jobID, window, limit, timeout, retryDelay)
}

// TestDispatcherReserveErrorDoesNotCoalesceSibling verifies that a transient
// ReserveAttempt error on one job leaves its sibling sharing the same
// coalescing key eligible in the same tick instead of coalescing it.
func TestDispatcherReserveErrorDoesNotCoalesceSibling(t *testing.T) {
	const window = 10 * time.Second
	cfg := coalesceConfig(window)

	st := &fakeStore{}
	job1 := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateUp, model.StateDown))
	job2 := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	clk := clock.NewFake(t0)
	st.clk = clk
	wrapped := &failFirstReserveStore{fakeStore: st, failOnce: true}
	d := NewDispatcher(cfg, wrapped, clk, discardLogger())
	p := &fakeProvider{}
	d.send = p.send

	tickAt(t, d, t0.Add(window))

	if got := p.callCount(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
	if got := jobState(t, st, job1.ID); got != store.JobQueued {
		t.Errorf("job1 state = %q, want %q", got, store.JobQueued)
	}
	if got := jobAttempts(t, st, job1.ID); got != 0 {
		t.Errorf("job1 attempts = %d, want 0", got)
	}
	if got := jobState(t, st, job2.ID); got != store.JobDelivered {
		t.Errorf("job2 state = %q, want %q", got, store.JobDelivered)
	}
	if got := jobAttempts(t, st, job2.ID); got != 1 {
		t.Errorf("job2 attempts = %d, want 1", got)
	}
	if got := st.countJobs(store.JobCoalesced); got != 0 {
		t.Errorf("coalesced jobs = %d, want 0", got)
	}
}

// TestDispatcherLaterJobInWindowIsCoalesced covers the store-side half of the
// window: a fresh job arriving inside it is absorbed too.
func TestDispatcherLaterJobInWindowIsCoalesced(t *testing.T) {
	const window = 10 * time.Second
	cfg := newTestConfig()
	cfg.Notifications.CoalesceWindow = window
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "a", model.StateUp, model.StateDown))
	// The later job lands inside the first job's window. Coalescing is keyed on
	// destination, incident and event, so it is the same incident and resource.
	seedJob(t, st, "all", "opened", model.ResultUnreachable, t0.Add(time.Second), testData(model.KindMonitor, "a", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)

	// Neither job is dispatchable before the first window elapses.
	tickAt(t, d, t0.Add(window-time.Nanosecond))
	if got := p.callCount(); got != 0 {
		t.Errorf("provider calls before the window = %d, want 0", got)
	}
	if got := st.countJobs(store.JobQueued); got != 2 {
		t.Errorf("queued jobs before the window = %d, want 2", got)
	}

	// At t0+window the first job is due. The later job has its own window, so
	// it stays queued rather than being coalesced before it is due.
	tickAt(t, d, t0.Add(window))
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls after the first window = %d, want 1", got)
	}
	if got := st.countJobs(store.JobQueued); got != 1 {
		t.Errorf("queued jobs after the first delivery = %d, want 1", got)
	}

	// Once the second job is due, the first delivery is still inside the
	// coalescing window, so the second job is absorbed.
	tickAt(t, d, t0.Add(window+time.Second))
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1 (second job coalesced)", got)
	}
	if got := st.countJobs(store.JobCoalesced); got != 1 {
		t.Errorf("coalesced = %d, want 1", got)
	}
}

// TestDispatcherRateLimitKeyedOnResultClass covers §9.3/§14.3 gate 6: a
// config_error burst cannot consume the target_unreachable bucket.
func TestDispatcherRateLimitKeyedOnResultClass(t *testing.T) {
	cfg := newTestConfig()
	// Zero means "no window" only for a hand-built config; a loaded config
	// requires a positive coalesce_window (D28). These rate-limit tests use zero
	// deliberately so coalescing does not mask the rate-limit decision.
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 1
	cfg.Notifications.RateLimitWindow = time.Minute
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}

	st := &fakeStore{}
	for _, class := range []model.ResultClass{model.ResultConfigError, model.ResultConfigError, model.ResultUnreachable, model.ResultUnreachable} {
		seedJob(t, st, "all", "opened", class, t0, testData(model.KindMonitor, "m", model.StateUp, model.StateDown))
	}

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	if got := st.countJobs(store.JobDelivered); got != 2 {
		t.Errorf("delivered = %d, want 2 (one per result_class)", got)
	}
	if got := st.countJobs(store.JobRateLimited); got != 2 {
		t.Errorf("rate_limited = %d, want 2", got)
	}
	if got := p.callCount(); got != 2 {
		t.Errorf("provider calls = %d, want 2", got)
	}
}

// TestDispatcherRetriesThenSuccess covers §9.3 bounded retries: two failures
// then success, with the attempt count recorded.
func TestDispatcherRetriesThenSuccess(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	// The incident is open, so the retry is live rather than obsolete: this test
	// is about the retry budget, not the D10.4 guard.
	st.addIncident(model.KindMonitor, "web", t0)
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	p.failCall = map[int]error{1: errBoom, 2: errBoom}

	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if got := jobState(t, st, job.ID); got != store.JobQueued {
		t.Fatalf("after attempt 1 state = %q, want queued", got)
	}
	if got := jobAttempts(t, st, job.ID); got != 1 {
		t.Fatalf("after attempt 1 attempts = %d, want 1", got)
	}
	if got := jobNext(t, st, job.ID); !got.Equal(t0.Add(10 * time.Second)) {
		t.Errorf("next_attempt_at = %s, want %s", got, t0.Add(10*time.Second))
	}

	// Not yet due.
	tickAt(t, d, t0.Add(time.Second))
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls before retry delay = %d, want 1", got)
	}

	tickAt(t, d, t0.Add(10*time.Second))
	if got := jobAttempts(t, st, job.ID); got != 2 {
		t.Errorf("after attempt 2 attempts = %d, want 2", got)
	}

	tickAt(t, d, t0.Add(20*time.Second))
	if got := jobState(t, st, job.ID); got != store.JobDelivered {
		t.Errorf("final state = %q, want delivered", got)
	}
	if got := jobAttempts(t, st, job.ID); got != 3 {
		t.Errorf("final attempts = %d, want 3", got)
	}
	if got := jobDeliveredAt(t, st, job.ID); !got.Equal(t0.Add(20 * time.Second)) {
		t.Errorf("delivered_at = %s, want %s", got, t0.Add(20*time.Second))
	}
}

// TestDispatcherObsoleteOpeningAfterResolve covers D10.4: an `opened` job left
// queued by a failed attempt is discarded once its incident has resolved. The
// retry must not tell recipients about an outage that is already over.
func TestDispatcherObsoleteOpeningAfterResolve(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	st.addIncident(model.KindMonitor, "web", t0)
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	p.failCall = map[int]error{1: errBoom}

	// The first attempt fails; the job is requeued for a later retry.
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if got := jobState(t, st, job.ID); got != store.JobQueued {
		t.Fatalf("after attempt 1 state = %q, want queued", got)
	}

	// The incident recovers before the retry is due.
	if _, err := st.ResolveIncident(context.Background(), model.KindMonitor, "web", t0.Add(time.Second), nil); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	if err := d.Tick(context.Background(), t0.Add(10*time.Second)); err != nil {
		t.Fatalf("Tick 2: %v", err)
	}
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls after resolve = %d, want 1 (no opening retry)", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobObsolete {
		t.Errorf("state after resolve = %q, want %q", got, store.JobObsolete)
	}
	if got := st.countJobs(store.JobQueued); got != 0 {
		t.Errorf("queued jobs = %d, want 0 (obsolete is terminal)", got)
	}
}

// TestDispatcherObsoleteOpeningForMissingIncident: a job whose incident row is
// gone can never become current, so it is discarded the same way.
func TestDispatcherObsoleteOpeningForMissingIncident(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	// The job points at an incident the store does not know.
	data := testData(model.KindMonitor, "web", model.StateUp, model.StateDown)
	data.Event = "opened"
	data.ResultClass = model.ResultUnreachable
	data.Class = classOf(model.ResultUnreachable)
	data.At = t0
	payload, err := encodePayload(data)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	st.addJob(store.NotificationJob{
		IncidentID:  99,
		Destination: "all",
		Event:       "opened",
		State:       store.JobQueued,
		Payload:     payload,
		CreatedAt:   t0,
		ResultClass: model.ResultUnreachable,
	})

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := p.callCount(); got != 0 {
		t.Errorf("provider calls = %d, want 0", got)
	}
	if got := st.countJobs(store.JobObsolete); got != 1 {
		t.Errorf("obsolete jobs = %d, want 1", got)
	}
}

// TestDispatcherOpeningWithoutIncidentIDUsesOldPath pins the guard's other
// edge: the store stamps an incident id into every job it writes, so a row
// without one is synthetic. It must take the ordinary delivery path, not be
// dropped for a missing id.
func TestDispatcherOpeningWithoutIncidentIDUsesOldPath(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	data := testData(model.KindMonitor, "web", model.StateUp, model.StateDown)
	data.Event = "opened"
	data.ResultClass = model.ResultUnreachable
	data.Class = classOf(model.ResultUnreachable)
	data.At = t0
	payload, err := encodePayload(data)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	job := st.addJob(store.NotificationJob{
		Destination: "all",
		Event:       "opened",
		State:       store.JobQueued,
		Payload:     payload,
		CreatedAt:   t0,
		ResultClass: model.ResultUnreachable,
	})

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobDelivered {
		t.Errorf("state = %q, want delivered", got)
	}
}

// TestDispatcherOpeningRetryStaysQueuedOnIncidentReadError: an unreliable
// incident read must not decide the job either way; it stays queued.
func TestDispatcherOpeningRetryStaysQueuedOnIncidentReadError(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	st.addIncident(model.KindMonitor, "web", t0)
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateUp, model.StateDown))
	st.incidentByIDErr = errBoom

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := p.callCount(); got != 0 {
		t.Errorf("provider calls without a reliable incident read = %d, want 0", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobQueued {
		t.Errorf("state = %q, want queued (retry next tick)", got)
	}
	if got := jobAttempts(t, st, job.ID); got != 0 {
		t.Errorf("attempts = %d, want 0", got)
	}
}

// TestDispatcherObsoleteResolvedAfterNewerOutage covers D11.4: a `resolved` job
// left queued by a failed attempt is discarded when a newer incident for the
// same resource is open. The sequence is open → failed recovery → second open:
// the old recovery must not tell recipients the resource is up while it is down
// again.
func TestDispatcherObsoleteResolvedAfterNewerOutage(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	incidentID := seedResolvedIncident(t, st, "web", t0)
	job := seedJobForIncident(t, st, "all", "resolved", incidentID, model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateDown, model.StateUp))

	d, p := newTestDispatcher(cfg, st)
	p.failCall = map[int]error{1: errBoom}

	// The first attempt fails; the recovery is requeued for a later retry.
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if got := jobState(t, st, job.ID); got != store.JobQueued {
		t.Fatalf("after attempt 1 state = %q, want queued", got)
	}

	// The resource fails again before the recovery retry is due.
	st.addIncident(model.KindMonitor, "web", t0.Add(time.Second))

	if err := d.Tick(context.Background(), t0.Add(10*time.Second)); err != nil {
		t.Fatalf("Tick 2: %v", err)
	}
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls after newer outage = %d, want 1 (no recovery retry)", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobObsolete {
		t.Errorf("state after newer outage = %q, want %q", got, store.JobObsolete)
	}
	if got := st.countJobs(store.JobQueued); got != 0 {
		t.Errorf("queued jobs = %d, want 0 (obsolete is terminal)", got)
	}
}

// TestDispatcherResolvedRetryDeliversWithoutOpenIncident pins the guard's other
// direction: a recovery retry with no current incident takes the ordinary path
// and delivers.
func TestDispatcherResolvedRetryDeliversWithoutOpenIncident(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	incidentID := seedResolvedIncident(t, st, "web", t0)
	job := seedJobForIncident(t, st, "all", "resolved", incidentID, model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateDown, model.StateUp))

	d, p := newTestDispatcher(cfg, st)
	p.failCall = map[int]error{1: errBoom}

	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if err := d.Tick(context.Background(), t0.Add(10*time.Second)); err != nil {
		t.Fatalf("Tick 2: %v", err)
	}
	if got := p.callCount(); got != 2 {
		t.Errorf("provider calls = %d, want 2 (the retry must deliver)", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobDelivered {
		t.Errorf("state = %q, want delivered", got)
	}
	if got := jobAttempts(t, st, job.ID); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
}

// TestDispatcherResolvedRetryStaysQueuedOnOpenIncidentReadError: an unreliable
// open-incident read must not decide the recovery either way; it stays queued.
func TestDispatcherResolvedRetryStaysQueuedOnOpenIncidentReadError(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	incidentID := seedResolvedIncident(t, st, "web", t0)
	job := seedJobForIncident(t, st, "all", "resolved", incidentID, model.ResultUnreachable, t0,
		testData(model.KindMonitor, "web", model.StateDown, model.StateUp))

	d, p := newTestDispatcher(cfg, st)
	p.failCall = map[int]error{1: errBoom}

	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	st.openIncidentForErr = errBoom

	if err := d.Tick(context.Background(), t0.Add(10*time.Second)); err != nil {
		t.Fatalf("Tick 2: %v", err)
	}
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls without a reliable incident read = %d, want 1", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobQueued {
		t.Errorf("state = %q, want queued (retry next tick)", got)
	}
	if got := jobAttempts(t, st, job.ID); got != 1 {
		t.Errorf("attempts = %d, want 1", got)
	}
}

// TestDispatcherResolvedWithoutIncidentIDUsesOldPath pins the guard's missing-id
// edge: the store stamps an incident id into every job it writes, so a row
// without one is synthetic and keeps the ordinary delivery path.
func TestDispatcherResolvedWithoutIncidentIDUsesOldPath(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	// An open incident for the same resource must not affect a job without an id.
	st.addIncident(model.KindMonitor, "web", t0)

	data := testData(model.KindMonitor, "web", model.StateDown, model.StateUp)
	data.Event = "resolved"
	data.ResultClass = model.ResultUnreachable
	data.Class = classOf(model.ResultUnreachable)
	data.At = t0
	payload, err := encodePayload(data)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	job := st.addJob(store.NotificationJob{
		Destination: "all",
		Event:       "resolved",
		State:       store.JobQueued,
		Payload:     payload,
		CreatedAt:   t0,
		ResultClass: model.ResultUnreachable,
	})

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobDelivered {
		t.Errorf("state = %q, want delivered", got)
	}
}

// TestDispatcherExhaustedRetriesFail covers the failure end of §9.3.
func TestDispatcherExhaustedRetriesFail(t *testing.T) {
	cfg := newTestConfig()
	dest := webhookDest("all")
	dest.MaxAttempts = 2
	cfg.Notifications.Destinations = []*config.Destination{dest}
	st := &fakeStore{}
	// The incident is open, so attempts are spent on delivery, not skipped as
	// obsolete (D10.4).
	st.addIncident(model.KindMonitor, "web", t0)
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	p.always = errBoom

	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick 1: %v", err)
	}
	if err := d.Tick(context.Background(), t0.Add(10*time.Second)); err != nil {
		t.Fatalf("Tick 2: %v", err)
	}
	if got := jobState(t, st, job.ID); got != store.JobFailed {
		t.Errorf("state = %q, want failed", got)
	}
	if got := jobAttempts(t, st, job.ID); got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
	if err := d.Tick(context.Background(), t0.Add(60*time.Second)); err != nil {
		t.Fatalf("Tick 3: %v", err)
	}
	if got := p.callCount(); got != 2 {
		t.Errorf("provider calls = %d, want 2 (no attempt after exhaustion)", got)
	}
}

// TestDispatcherDeliveryFailureNeverReturnsError covers §9.3: the loop must
// survive a broken destination.
func TestDispatcherDeliveryFailureNeverReturnsError(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	p.always = errBoom
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick returned an error for a delivery failure: %v", err)
	}
}

// TestDispatcherUnknownDestinationIsDead covers D-REL: a job whose destination
// was removed from configuration is finalized terminally as dead with an
// `unknown destination` diagnostic. There is no provider attempt and no retry,
// and a later run must not pick the job up again.
//
// The attempt count is 0 (N3): a destination removed by a reload is not a
// delivery attempt, so dead-lettering it must not consume retry budget.
func TestDispatcherUnknownDestinationIsDead(t *testing.T) {
	cfg := newTestConfig()
	st := &fakeStore{}
	job := seedJob(t, st, "gone", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := jobState(t, st, job.ID); got != "dead" {
		t.Errorf("state = %q, want dead: a removed destination is terminal, not a retryable failure", got)
	}
	if got := jobAttempts(t, st, job.ID); got != 0 {
		t.Errorf("attempts = %d, want 0: no provider is called, so dead-lettering is not an attempt (N3)", got)
	}
	if got := jobLastError(t, st, job.ID); !strings.Contains(got, "unknown destination") {
		t.Errorf("last_error = %q, want it to mention the unknown destination", got)
	}
	if got := p.callCount(); got != 0 {
		t.Errorf("provider calls = %d, want 0: an unknown destination is never contacted", got)
	}

	// One hour later the job is still dead and is not returned by PendingJobs,
	// so the dispatcher cannot spin on it.
	if err := d.Tick(context.Background(), t0.Add(time.Hour)); err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	if got := jobState(t, st, job.ID); got != "dead" {
		t.Errorf("state after a later run = %q, want dead", got)
	}
	if got := jobAttempts(t, st, job.ID); got != 0 {
		t.Errorf("attempts after a later run = %d, want 0 (no attempt, no second attempt)", got)
	}
	if got := p.callCount(); got != 0 {
		t.Errorf("provider calls after a later run = %d, want 0", got)
	}
}

// TestDispatcherFilterRecheckAfterReload covers the reload race: filters are
// applied at enqueue, but the dispatcher resolves the *current* destination by
// id. A destination that reused the id with different resources/events must not
// receive an older job it no longer covers — that would leak the excluded
// resource name and diagnostic. A job that no longer matches is terminal dead
// with a fixed diagnostic, consumes no attempt and contacts no provider.
func TestDispatcherFilterRecheckAfterReload(t *testing.T) {
	tests := []struct {
		name      string
		resources []string
		events    []string
		wantState string
		wantCalls int
		wantErr   string
	}{
		{
			name:      "resource no longer matches",
			resources: []string{"b"},
			wantState: jobDead,
			wantCalls: 0,
			wantErr:   destinationFilterDiagnostic,
		},
		{
			name:      "event no longer matches",
			events:    []string{"resolved"},
			wantState: jobDead,
			wantCalls: 0,
			wantErr:   destinationFilterDiagnostic,
		},
		{
			name:      "still matches",
			resources: []string{"a"},
			events:    []string{"opened"},
			wantState: store.JobDelivered,
			wantCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The job was enqueued while the destination was filtered to "a".
			cfg := newTestConfig()
			enqueueDest := webhookDest("hook")
			enqueueDest.Resources = []string{"a"}
			cfg.Notifications.Destinations = []*config.Destination{enqueueDest}
			st := &fakeStore{}
			job := seedJob(t, st, "hook", "opened", model.ResultUnreachable, t0,
				testData(model.KindMonitor, "a", model.StateUp, model.StateDown))

			// A reload builds a new dispatcher with the same id but another filter.
			reloaded := newTestConfig()
			dest := webhookDest("hook")
			dest.Resources = tt.resources
			dest.Events = tt.events
			reloaded.Notifications.Destinations = []*config.Destination{dest}
			d, p := newTestDispatcher(reloaded, st)

			tickAt(t, d, t0)

			if got := jobState(t, st, job.ID); got != tt.wantState {
				t.Errorf("state = %q, want %q", got, tt.wantState)
			}
			if got := p.callCount(); got != tt.wantCalls {
				t.Errorf("provider calls = %d, want %d", got, tt.wantCalls)
			}
			if tt.wantCalls == 0 {
				if got := jobAttempts(t, st, job.ID); got != 0 {
					t.Errorf("attempts = %d, want 0: a filtered job is not a delivery attempt", got)
				}
				if got := jobLastError(t, st, job.ID); got != tt.wantErr {
					t.Errorf("last_error = %q, want %q", got, tt.wantErr)
				}
			} else if got := jobAttempts(t, st, job.ID); got != 1 {
				t.Errorf("attempts = %d, want 1: a still-matching job is delivered", got)
			}
		})
	}
}

// TestDispatcherPayloadEventMismatchIsDead covers a persisted row whose payload
// event disagrees with the row event. The payload is what the provider receives,
// while routing and the destination filter were applied to the row event, so a
// disagreement could deliver an event the destination excludes. Such a job is
// terminal dead: no provider contact, no attempt charge, fixed diagnostic.
func TestDispatcherPayloadEventMismatchIsDead(t *testing.T) {
	tests := []struct {
		name         string
		rowEvent     string
		payloadEvent string
		events       []string
		wantState    string
		wantCalls    int
		legacy       bool
	}{
		{
			name:         "payload resolved, row opened",
			rowEvent:     "opened",
			payloadEvent: "resolved",
			events:       []string{"opened"},
			wantState:    jobDead,
			wantCalls:    0,
		},
		{
			name:         "payload opened, row resolved",
			rowEvent:     "resolved",
			payloadEvent: "opened",
			events:       []string{"resolved"},
			wantState:    jobDead,
			wantCalls:    0,
		},
		{
			name:         "matching event delivers",
			rowEvent:     "opened",
			payloadEvent: "opened",
			events:       []string{"opened"},
			wantState:    store.JobDelivered,
			wantCalls:    1,
		},
		{
			name:      "legacy payload uses the row event and withholds the diagnostic",
			rowEvent:  "opened",
			events:    []string{"opened"},
			wantState: store.JobDelivered,
			wantCalls: 1,
			legacy:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newTestConfig()
			dest := webhookDest("hook")
			dest.Events = tt.events
			cfg.Notifications.Destinations = []*config.Destination{dest}
			st := &fakeStore{}
			// The payload's incident id is 1, matching the seeded incident, so a
			// matching `opened` job reaches delivery instead of the obsolete path.
			st.addIncident(model.KindMonitor, "a", t0)

			data := testData(model.KindMonitor, "a", model.StateUp, model.StateDown)
			data.Event = tt.payloadEvent
			data.At = t0
			data.Diagnostic = "test diagnostic"
			payload, err := encodePayload(data)
			if err != nil {
				t.Fatalf("encodePayload: %v", err)
			}
			job := st.addJob(store.NotificationJob{
				IncidentID:       1,
				Destination:      "hook",
				Event:            tt.rowEvent,
				State:            store.JobQueued,
				Payload:          payload,
				CreatedAt:        t0,
				ResultClass:      model.ResultUnreachable,
				LegacyDiagnostic: tt.legacy,
			})

			d, p := newTestDispatcher(cfg, st)
			tickAt(t, d, t0)

			if got := jobState(t, st, job.ID); got != tt.wantState {
				t.Errorf("state = %q, want %q", got, tt.wantState)
			}
			if got := p.callCount(); got != tt.wantCalls {
				t.Errorf("provider calls = %d, want %d", got, tt.wantCalls)
			}
			if tt.wantCalls == 0 {
				if got := jobAttempts(t, st, job.ID); got != 0 {
					t.Errorf("attempts = %d, want 0: a mismatched payload is not a delivery attempt", got)
				}
				if got := jobLastError(t, st, job.ID); got != payloadEventMismatchDiagnostic {
					t.Errorf("last_error = %q, want %q", got, payloadEventMismatchDiagnostic)
				}
				return
			}
			if got := jobAttempts(t, st, job.ID); got != 1 {
				t.Errorf("attempts = %d, want 1: a matching job is delivered", got)
			}
			sent := p.calls[0]
			ev, err := decodePayload(sent.payload)
			if err != nil {
				t.Fatal(err)
			}
			wantDiagnostic := data.Diagnostic
			if tt.legacy {
				wantDiagnostic = ""
			}
			if ev.Event != tt.rowEvent || sent.data.Event != tt.rowEvent ||
				ev.Diagnostic != wantDiagnostic || sent.data.Diagnostic != wantDiagnostic {
				t.Errorf("delivery event and diagnostic: payload = %+v, template = %+v", ev, sent.data)
			}
		})
	}
}

// TestDispatcherRunCancellationDrainsByDefault covers the shutdown mode: a job
// that is due when ctx is cancelled is attempted by Run's final tick, and the
// goroutine exits.
func TestDispatcherRunCancellationDrainsByDefault(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	// The incident is open: the final drain delivers a live opening, not an
	// obsolete one.
	st.addIncident(model.KindMonitor, "web", t0)
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Run(ctx)
	}()
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	if got := p.callCount(); got != 1 {
		t.Errorf("provider calls = %d, want 1: shutdown drains a due job", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobDelivered {
		t.Errorf("state = %q, want delivered: shutdown drains a due job", got)
	}
}

// TestDispatcherRunCancellationWithoutDrainLeavesJobQueued covers the reload
// mode: with the final tick disabled the job stays queued for the replacement
// dispatcher, and the goroutine still exits promptly.
func TestDispatcherRunCancellationWithoutDrainLeavesJobQueued(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	d.SetDrainOnCancel(false)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Run(ctx)
	}()
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	if got := p.callCount(); got != 0 {
		t.Errorf("provider calls = %d, want 0: a reload must not drain under the old configuration", got)
	}
	if got := jobState(t, st, job.ID); got != store.JobQueued {
		t.Errorf("state = %q, want queued: the replacement dispatcher owns the job", got)
	}
}

// TestDispatcherLastErrorIsBoundedAndRedacted covers §9.3: last_error is
// bounded, and credentials never appear in it.
func TestDispatcherLastErrorIsBoundedAndRedacted(t *testing.T) {
	cfg := newTestConfig()
	dest := webhookDest("all")
	dest.Token = "super-secret-token"
	cfg.Notifications.Destinations = []*config.Destination{dest}
	st := &fakeStore{}
	job := seedJob(t, st, "all", "opened", model.ResultUnreachable, t0, testData(model.KindMonitor, "web", model.StateUp, model.StateDown))

	d, p := newTestDispatcher(cfg, st)
	p.always = &tokenLeakError{}

	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	errText := jobLastError(t, st, job.ID)
	if strings.Contains(errText, "super-secret-token") {
		t.Errorf("last_error leaked the token: %q", errText)
	}
	if len(errText) > maxLastError {
		t.Errorf("last_error length = %d, want <= %d", len(errText), maxLastError)
	}
}

// tokenLeakError includes a token and a huge diagnostic to exercise redaction
// and bounding.
type tokenLeakError struct{}

func (*tokenLeakError) Error() string {
	return "super-secret-token http://user:pw@example.invalid/hook " + strings.Repeat("x", 2000)
}

// TestStormBoundAtManagerAndDispatcherLevel is the §14.3 bound under D3: the
// coalescing key includes the incident, so 100 distinct config_error incidents
// are not collapsed into one delivery; the per-destination rate limit is the
// last hard bound, and the excess is terminal rather than deferred. The
// same-incident form of the bound (everything coalesced) is covered by
// TestDispatcherCoalescingAbsorbsStorm.
func TestStormBoundAtManagerAndDispatcherLevel(t *testing.T) {
	const window = 10 * time.Second
	cfg := newTestConfig()
	cfg.Notifications.CoalesceWindow = window
	cfg.Notifications.RateLimit = 5
	cfg.Notifications.RateLimitWindow = time.Minute
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}

	st := &fakeStore{}
	m := newTestManager(cfg, st, clock.NewFake(t0))
	for i := 0; i < 100; i++ {
		id := "m" + strconv.Itoa(i)
		cfg.MonitorByID[id] = &config.Monitor{ID: id, Name: id}
		m.RecordTransition(context.Background(), monitorDown(id, t0), model.ResultConfigError, "no such file")
	}

	if got := st.openIncidentCount(); got != 100 {
		t.Fatalf("open incidents = %d, want 100 (dedup is per resource)", got)
	}
	if got := len(st.jobList()); got != 100 {
		t.Fatalf("jobs = %d, want 100", got)
	}

	d, p := newTestDispatcher(cfg, st)

	// The D28 delay: nothing leaves before the window elapses, so the whole
	// storm is visible to coalescing in one pass.
	tickAt(t, d, t0.Add(window-time.Nanosecond))
	if got := p.callCount(); got != 0 {
		t.Errorf("deliveries before the window = %d, want 0", got)
	}
	if got := st.countJobs(store.JobQueued); got != 100 {
		t.Errorf("queued jobs before the window = %d, want 100", got)
	}

	tickAt(t, d, t0.Add(window))
	if got := p.callCount(); got > 5 {
		t.Errorf("deliveries = %d, want at most the rate limit (5)", got)
	}
	if got := st.countJobs(store.JobDelivered); got != 5 {
		t.Errorf("delivered = %d, want 5 (the per-destination budget)", got)
	}
	if got := st.countJobs(store.JobRateLimited); got != 95 {
		t.Errorf("rate_limited = %d, want 95 (the excess is terminal, not deferred)", got)
	}
	if got := st.countJobs(store.JobCoalesced); got != 0 {
		t.Errorf("coalesced = %d, want 0: distinct incidents are distinct coalescing keys", got)
	}
	if got := st.countJobs(store.JobQueued); got != 0 {
		t.Errorf("queued = %d, want 0: the storm must not be replayed", got)
	}

	// A later window must not replay the storm: every excess job is terminal.
	tickAt(t, d, t0.Add(30*time.Second))
	if got := p.callCount(); got != 5 {
		t.Errorf("deliveries after a later window = %d, want 5", got)
	}
}

// TestStormBoundByRateLimitWithoutCoalescing covers the last line of defence
// when coalescing is disabled.
func TestStormBoundByRateLimitWithoutCoalescing(t *testing.T) {
	cfg := newTestConfig()
	// Zero means "no window" only for a hand-built config; a loaded config
	// requires a positive coalesce_window (D28). The test disables coalescing
	// deliberately to exercise the rate limit as the only bound.
	cfg.Notifications.CoalesceWindow = 0
	cfg.Notifications.RateLimit = 5
	cfg.Notifications.RateLimitWindow = time.Minute
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}

	st := &fakeStore{}
	m := newTestManager(cfg, st, clock.NewFake(t0))
	for i := 0; i < 100; i++ {
		id := "m" + strconv.Itoa(i)
		cfg.MonitorByID[id] = &config.Monitor{ID: id, Name: id}
		m.RecordTransition(context.Background(), monitorDown(id, t0), model.ResultConfigError, "no such file")
	}

	d, p := newTestDispatcher(cfg, st)
	if err := d.Tick(context.Background(), t0); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if got := st.countJobs(store.JobDelivered); got != 5 {
		t.Errorf("delivered = %d, want 5", got)
	}
	if got := st.countJobs(store.JobRateLimited); got != 95 {
		t.Errorf("rate_limited = %d, want 95", got)
	}
	if got := p.callCount(); got != 5 {
		t.Errorf("provider calls = %d, want 5", got)
	}
}

// jobState, jobAttempts and friends read one job out of the fake store.
func findJob(t *testing.T, st *fakeStore, id int64) store.NotificationJob {
	t.Helper()
	for _, j := range st.jobList() {
		if j.ID == id {
			return j
		}
	}
	t.Fatalf("job %d not found", id)
	return store.NotificationJob{}
}

func jobState(t *testing.T, st *fakeStore, id int64) string { return findJob(t, st, id).State }
func jobAttempts(t *testing.T, st *fakeStore, id int64) int { return findJob(t, st, id).Attempts }
func jobNext(t *testing.T, st *fakeStore, id int64) time.Time {
	return findJob(t, st, id).NextAttemptAt
}
func jobLastError(t *testing.T, st *fakeStore, id int64) string {
	return findJob(t, st, id).LastError
}
func jobDeliveredAt(t *testing.T, st *fakeStore, id int64) time.Time {
	return findJob(t, st, id).DeliveredAt
}
