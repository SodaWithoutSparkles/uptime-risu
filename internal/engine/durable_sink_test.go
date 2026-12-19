package engine

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/notify"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// durableSinkYAML has one monitor and one webhook destination, so a DOWN
// transition opens one incident and one job through the real manager.
const durableSinkYAML = `
risu:
  name: engine-durable-sink

defaults:
  interval: 1h
  timeout: 1s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true

notifications:
  coalesce_window: 1ms
  destinations:
    - id: hook
      type: webhook
      url: http://127.0.0.1:1/hook
      allow_private: true
`

// durableTwoMonitorYAML has two independent monitors, used to prove a failing
// resource does not delay another.
const durableTwoMonitorYAML = `
risu:
  name: engine-durable-sink-two

defaults:
  interval: 1h
  timeout: 1s

monitors:
  - id: r
    name: r
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: s
    name: s
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true

notifications:
  coalesce_window: 1ms
  destinations:
    - id: hook
      type: webhook
      url: http://127.0.0.1:1/hook
      allow_private: true
`

var errDurableSinkDown = errors.New("test: sink unavailable")

// durableTestSink fails the transitions selected by fail, otherwise forwards to
// inner (when set) and records the delivery.
type durableTestSink struct {
	mu        sync.Mutex
	fail      func(model.Transition) bool
	inner     TransitionSink
	delivered []model.Transition
}

func (s *durableTestSink) RecordTransition(ctx context.Context, t model.Transition, class model.ResultClass, diagnostic string) error {
	s.mu.Lock()
	fail := s.fail != nil && s.fail(t)
	inner := s.inner
	s.mu.Unlock()
	if fail {
		return errDurableSinkDown
	}
	if inner != nil {
		if err := inner.RecordTransition(ctx, t, class, diagnostic); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.delivered = append(s.delivered, t)
	s.mu.Unlock()
	return nil
}

func (s *durableTestSink) setFail(f func(model.Transition) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = f
}

func (s *durableTestSink) snapshot() []model.Transition {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.Transition(nil), s.delivered...)
}

// durableHarness is one booted engine without Run, so a test drives apply and
// sweep deterministically.
type durableHarness struct {
	eng *Engine
	db  *store.DB
	cfg *config.Config
	clk *clock.Fake
}

func newDurableHarness(t *testing.T, yaml string) *durableHarness {
	t.Helper()
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg := writeConfig(t, yaml)
	eng, err := New(cfg, db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &durableHarness{eng: eng, db: db, cfg: cfg, clk: clk}
}

func (h *durableHarness) apply(t *testing.T, id string, ok bool, class model.ResultClass, diagnostic string) {
	t.Helper()
	if _, err := h.eng.applyOutcome(context.Background(), h.eng.monitors[id], h.eng.monitors[id].cfg, base, check.Outcome{
		OK:      ok,
		Class:   class,
		Latency: time.Millisecond,
		Err:     diagnostic,
	}); err != nil {
		t.Fatalf("applyOutcome(%s): %v", id, err)
	}
}

func pendingSinkRows(t *testing.T, db *store.DB) int {
	t.Helper()
	return queryInt(t, db, `SELECT COUNT(*) FROM pending_sink_transitions`)
}

// TestDurableSinkFailureIsRetriedBySweep covers acceptance 1: a failed sink call
// leaves the transition committed with a durable pending row and no incident;
// the next sweep delivers it, opens the incident and clears the row.
func TestDurableSinkFailureIsRetriedBySweep(t *testing.T) {
	h := newDurableHarness(t, durableSinkYAML)
	manager := notify.NewManager(h.cfg, h.db, h.clk, testLogger())
	sink := &durableTestSink{fail: func(model.Transition) bool { return true }, inner: manager}
	h.eng.SetTransitionSink(sink)

	h.apply(t, "web", false, model.ResultUnreachable, "connection refused")

	if n := queryInt(t, h.db, `SELECT COUNT(*) FROM transitions`); n != 1 {
		t.Fatalf("transitions = %d, want 1: the transition must commit despite the sink failure", n)
	}
	if n := pendingSinkRows(t, h.db); n != 1 {
		t.Fatalf("pending sink rows = %d, want 1: the delivery is durable", n)
	}
	if n := queryInt(t, h.db, `SELECT COUNT(*) FROM incidents`); n != 0 {
		t.Fatalf("incidents before the retry = %d, want 0", n)
	}
	if n := len(sink.snapshot()); n != 0 {
		t.Fatalf("delivered = %d before the retry, want 0", n)
	}

	sink.setFail(nil)
	h.eng.sweepStale(context.Background(), h.clk.Now())

	if n := queryInt(t, h.db, `SELECT COUNT(*) FROM incidents`); n != 1 {
		t.Errorf("incidents after the sweep = %d, want 1", n)
	}
	if n := pendingSinkRows(t, h.db); n != 0 {
		t.Errorf("pending sink rows after the sweep = %d, want 0", n)
	}
	if got := sink.snapshot(); len(got) != 1 || got[0].ToState != model.StateDown {
		t.Errorf("delivered = %+v, want the one DOWN transition", got)
	}
}

// TestDurableSinkBootDeliversPreviousProcessWork covers acceptance 2: a process
// that stops with undelivered work leaves it durable; the next process, booted
// with a working sink, delivers it once during New — one incident, one job.
func TestDurableSinkBootDeliversPreviousProcessWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open first store: %v", err)
	}
	cfg := writeConfig(t, durableSinkYAML)
	failing := &durableTestSink{fail: func(model.Transition) bool { return true }}
	eng1, err := New(cfg, db1, bus.New(), clk, testLogger(), WithTransitionSink(failing))
	if err != nil {
		t.Fatalf("New first engine: %v", err)
	}
	if _, err := eng1.applyOutcome(ctx, eng1.monitors["web"], eng1.monitors["web"].cfg, base, check.Outcome{
		OK: false, Class: model.ResultUnreachable, Latency: time.Millisecond, Err: "connection refused",
	}); err != nil {
		t.Fatalf("first engine applyOutcome: %v", err)
	}
	if n := pendingSinkRows(t, db1); n != 1 {
		t.Fatalf("pending sink rows before the restart = %d, want 1", n)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}

	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	manager := notify.NewManager(cfg, db2, clk, testLogger())
	sink := &durableTestSink{inner: manager}
	eng2, err := New(cfg, db2, bus.New(), clk, testLogger(), WithTransitionSink(sink))
	if err != nil {
		t.Fatalf("New second engine: %v", err)
	}

	if got := sink.snapshot(); len(got) != 1 || got[0].ToState != model.StateDown {
		t.Fatalf("delivered at boot = %+v, want the one pending DOWN transition", got)
	}
	if n := queryInt(t, db2, `SELECT COUNT(*) FROM incidents`); n != 1 {
		t.Errorf("incidents after boot = %d, want exactly 1", n)
	}
	if n := queryInt(t, db2, `SELECT COUNT(*) FROM notification_jobs WHERE event = 'opened'`); n != 1 {
		t.Errorf("opened jobs after boot = %d, want exactly 1", n)
	}
	if n := pendingSinkRows(t, db2); n != 0 {
		t.Errorf("pending sink rows after boot = %d, want 0", n)
	}

	// A later sweep must not replay the delivered work.
	eng2.sweepStale(ctx, clk.Now())
	if n := queryInt(t, db2, `SELECT COUNT(*) FROM incidents`); n != 1 {
		t.Errorf("incidents after a sweep = %d, want still 1", n)
	}
	if n := queryInt(t, db2, `SELECT COUNT(*) FROM notification_jobs WHERE event = 'opened'`); n != 1 {
		t.Errorf("opened jobs after a sweep = %d, want still 1", n)
	}
}

// TestDurableSinkSameResourceDeliversInIDOrder covers acceptance 3: a later UP
// transition for the same resource waits behind an undelivered DOWN, the sink
// sees id order, and one incident ends resolved.
func TestDurableSinkSameResourceDeliversInIDOrder(t *testing.T) {
	h := newDurableHarness(t, durableSinkYAML)
	manager := notify.NewManager(h.cfg, h.db, h.clk, testLogger())
	sink := &durableTestSink{fail: func(model.Transition) bool { return true }, inner: manager}
	h.eng.SetTransitionSink(sink)

	h.apply(t, "web", false, model.ResultUnreachable, "connection refused")
	h.apply(t, "web", true, model.ResultOK, "")

	if n := pendingSinkRows(t, h.db); n != 2 {
		t.Fatalf("pending sink rows = %d, want 2: the UP waits behind the DOWN", n)
	}
	if n := queryInt(t, h.db, `SELECT COUNT(*) FROM incidents`); n != 0 {
		t.Fatalf("incidents before delivery = %d, want 0", n)
	}

	sink.setFail(nil)
	h.eng.sweepStale(context.Background(), h.clk.Now())

	delivered := sink.snapshot()
	if len(delivered) != 2 {
		t.Fatalf("delivered = %+v, want DOWN then UP", delivered)
	}
	if delivered[0].ToState != model.StateDown || delivered[1].ToState != model.StateUp {
		t.Errorf("delivery order = %s then %s, want DOWN then UP (id order)",
			delivered[0].ToState, delivered[1].ToState)
	}
	if n := queryInt(t, h.db, `SELECT COUNT(*) FROM incidents`); n != 1 {
		t.Errorf("incidents = %d, want one failure period", n)
	}
	if n := queryInt(t, h.db, `SELECT COUNT(*) FROM incidents WHERE resolved_at IS NOT NULL`); n != 1 {
		t.Errorf("resolved incidents = %d, want 1", n)
	}
	if n := pendingSinkRows(t, h.db); n != 0 {
		t.Errorf("pending sink rows = %d, want 0", n)
	}
}

// TestDurableSinkFailingResourceDoesNotDelayAnother covers acceptance 4: a
// resource whose sink call fails does not hold back another resource.
func TestDurableSinkFailingResourceDoesNotDelayAnother(t *testing.T) {
	h := newDurableHarness(t, durableTwoMonitorYAML)
	sink := &durableTestSink{fail: func(t model.Transition) bool { return t.ResourceID == "r" }}
	h.eng.SetTransitionSink(sink)

	h.apply(t, "r", false, model.ResultUnreachable, "connection refused")
	h.apply(t, "s", false, model.ResultUnreachable, "connection refused")

	delivered := sink.snapshot()
	if len(delivered) != 1 || delivered[0].ResourceID != "s" {
		t.Fatalf("delivered = %+v, want only s", delivered)
	}
	rows, err := h.db.PendingSinkTransitions(context.Background())
	if err != nil {
		t.Fatalf("PendingSinkTransitions: %v", err)
	}
	if len(rows) != 1 || rows[0].Transition.ResourceID != "r" {
		t.Errorf("pending = %+v, want only r", rows)
	}

	// The failing resource recovers, and the sweep delivers it without
	// replaying s.
	sink.setFail(nil)
	h.eng.sweepStale(context.Background(), h.clk.Now())
	delivered = sink.snapshot()
	if len(delivered) != 2 || delivered[1].ResourceID != "r" {
		t.Errorf("delivered after the sweep = %+v, want s then r", delivered)
	}
}

// TestDurableSinkBootDropsOrphanedWork covers the retention edge: a pending row
// whose transition retention removed is dropped at boot with a warning, while
// the surviving work for the same resource is still delivered.
func TestDurableSinkBootDropsOrphanedWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open first store: %v", err)
	}
	cfg := writeConfig(t, durableSinkYAML)
	failing := &durableTestSink{fail: func(model.Transition) bool { return true }}
	eng1, err := New(cfg, db1, bus.New(), clk, testLogger(), WithTransitionSink(failing))
	if err != nil {
		t.Fatalf("New first engine: %v", err)
	}
	apply := func(ok bool, class model.ResultClass) {
		t.Helper()
		if _, err := eng1.applyOutcome(ctx, eng1.monitors["web"], eng1.monitors["web"].cfg, base, check.Outcome{
			OK: ok, Class: class, Latency: time.Millisecond,
		}); err != nil {
			t.Fatalf("first engine applyOutcome: %v", err)
		}
	}
	apply(false, model.ResultUnreachable)
	apply(true, model.ResultOK)
	if n := pendingSinkRows(t, db1); n != 2 {
		t.Fatalf("pending sink rows before pruning = %d, want 2", n)
	}

	// Retention keeps a resource's newest transition as its anchor, so pruning
	// with a cutoff past both rows removes the older DOWN and leaves the newer UP.
	if _, err := db1.Prune(ctx, store.PrunePolicy{TransitionsBefore: base.Add(time.Hour)}); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if n := queryInt(t, db1, `SELECT COUNT(*) FROM transitions`); n != 1 {
		t.Fatalf("transitions after Prune = %d, want 1 anchor", n)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}

	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	sink := &durableTestSink{}
	if _, err := New(cfg, db2, bus.New(), clk, testLogger(), WithTransitionSink(sink)); err != nil {
		t.Fatalf("New second engine: %v", err)
	}

	if got := sink.snapshot(); len(got) != 1 || got[0].ToState != model.StateUp {
		t.Errorf("delivered at boot = %+v, want only the surviving UP transition", got)
	}
	if n := pendingSinkRows(t, db2); n != 0 {
		t.Errorf("pending sink rows after boot = %d, want 0 (the orphan must be dropped)", n)
	}
}

// TestDurableSinkSnapshotAbsentAtWriteIsNotDelivered covers the first half of
// the sink-snapshot race deterministically: the write site's snapshot is nil, so
// no pending row is written; a sink installed during the seam call (before the
// delivery point) must not receive the transition.
func TestDurableSinkSnapshotAbsentAtWriteIsNotDelivered(t *testing.T) {
	h := newDurableHarness(t, durableSinkYAML)
	sink := &durableTestSink{}
	apply := h.eng.applyTransition
	h.eng.applyTransition = func(ctx context.Context, t model.Transition, work *store.SinkWork) (int64, error) {
		// The write site already took its snapshot before calling the seam, so
		// installing a sink here models "absent at write, installed before
		// delivery".
		h.eng.SetTransitionSink(sink)
		return apply(ctx, t, work)
	}

	h.apply(t, "web", false, model.ResultUnreachable, "connection refused")

	if n := queryInt(t, h.db, `SELECT COUNT(*) FROM transitions`); n != 1 {
		t.Fatalf("transitions = %d, want 1", n)
	}
	if n := pendingSinkRows(t, h.db); n != 0 {
		t.Errorf("pending sink rows = %d, want 0: no sink existed at the write", n)
	}
	if got := sink.snapshot(); len(got) != 0 {
		t.Errorf("delivered = %+v, want no delivery: the snapshot at write was nil", got)
	}
	h.eng.mu.Lock()
	queued := len(h.eng.pendingSink)
	h.eng.mu.Unlock()
	if queued != 0 {
		t.Errorf("queued resources = %d, want 0", queued)
	}
}

// TestDurableSinkSnapshotPresentAtWriteSurvivesRemoval covers the second half of
// the sink-snapshot race deterministically: the snapshot and pending row were
// taken when the sink was present; removing the sink before the delivery point
// queues the work (it must not be forgotten), and a later install plus sweep
// delivers it once and completes the row.
func TestDurableSinkSnapshotPresentAtWriteSurvivesRemoval(t *testing.T) {
	h := newDurableHarness(t, durableSinkYAML)
	sink := &durableTestSink{}
	h.eng.SetTransitionSink(sink)
	apply := h.eng.applyTransition
	h.eng.applyTransition = func(ctx context.Context, t model.Transition, work *store.SinkWork) (int64, error) {
		// The snapshot and the durable work were taken before this call; removing
		// the sink now models the swap racing the commit.
		h.eng.SetTransitionSink(nil)
		return apply(ctx, t, work)
	}

	h.apply(t, "web", false, model.ResultUnreachable, "connection refused")
	h.eng.applyTransition = apply

	if n := pendingSinkRows(t, h.db); n != 1 {
		t.Fatalf("pending sink rows = %d, want 1: the work was durable at the write", n)
	}
	if got := sink.snapshot(); len(got) != 0 {
		t.Fatalf("delivered = %+v, want no delivery while the sink is removed", got)
	}
	h.eng.mu.Lock()
	queued := len(h.eng.pendingSink)
	h.eng.mu.Unlock()
	if queued != 1 {
		t.Fatalf("queued resources = %d, want 1: removal must keep the work, not drop it", queued)
	}

	// The sink returns; the next sweep must deliver the held transition once.
	h.eng.SetTransitionSink(sink)
	h.eng.sweepStale(context.Background(), h.clk.Now())
	if got := sink.snapshot(); len(got) != 1 || got[0].ToState != model.StateDown {
		t.Errorf("delivered after the sink return = %+v, want the one DOWN transition", got)
	}
	if n := pendingSinkRows(t, h.db); n != 0 {
		t.Errorf("pending sink rows after delivery = %d, want 0", n)
	}
}

// TestDurableSinkNoSinkWritesNoPendingRow covers acceptance 6: without a sink
// the engine uses the plain transition write and queues nothing.
func TestDurableSinkNoSinkWritesNoPendingRow(t *testing.T) {
	h := newDurableHarness(t, durableSinkYAML)

	h.apply(t, "web", false, model.ResultUnreachable, "connection refused")

	if n := queryInt(t, h.db, `SELECT COUNT(*) FROM transitions`); n != 1 {
		t.Fatalf("transitions = %d, want 1", n)
	}
	if n := pendingSinkRows(t, h.db); n != 0 {
		t.Errorf("pending sink rows with no sink = %d, want 0", n)
	}
}
