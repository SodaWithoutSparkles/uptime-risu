package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/state"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// The whole scheduler is driven by the injected clock (D23): the fake clock
// never advances on its own, so a test advances it deliberately and every
// execution timestamp is exactly predictable.
var (
	base     = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	interval = 30 * time.Second
)

// monitorYAML is a configuration with one HTTP monitor and no group, so a
// monitor transition is the only transition a check can produce. The URL is
// substituted with the test's target; both thresholds are 1, which is fail-loud
// (§5.4.2), so one check decides the state.
const monitorYAML = `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: %s
    allow_private: true
`

// groupYAML adds one ALL group over the monitor, so one check can produce both
// resource kinds in the unified transitions table (§6.6, §16 Phase 1).
const groupYAML = `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: %s
    allow_private: true

groups:
  - id: edge
    policy: all
    members: [web]
`

func testLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// captureHandler is a slog.Handler that keeps every record it receives, so a
// test can assert on which level the engine logged at without a sink or files.
type captureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r)
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

// count returns how many records were logged at exactly level.
func (h *captureHandler) count(level slog.Level) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level == level {
			n++
		}
	}
	return n
}

// writeConfig loads a configuration the way the daemon does, so the tests run
// against the real loader rather than a hand-built struct (§19.2).
func writeConfig(t *testing.T, yaml string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	cfg, diags := config.Load(path, config.Options{})
	for _, d := range diags.Errors {
		t.Errorf("fixture configuration error: %s: %s", d.Path, d.Message)
	}
	if cfg == nil {
		t.Fatalf("fixture configuration did not load: %+v", diags)
	}
	return cfg
}

// harness runs one engine against a temporary database and a fresh bus.
type harness struct {
	t   *testing.T
	cfg *config.Config
	clk *clock.Fake
	db  *store.DB
	eng *Engine

	cancel context.CancelFunc
	done   chan struct{}
	runErr chan error
}

func newHarness(t *testing.T, yaml string) *harness {
	return newHarnessWith(t, yaml, nil)
}

// newHarnessWith boots an engine and starts Run. tweak runs between New and Run,
// which is the only window in which a test may replace the store seam without
// racing a check.
func newHarnessWith(t *testing.T, yaml string, tweak func(*Engine)) *harness {
	t.Helper()

	clk := clock.NewFake(base)
	dir := t.TempDir()
	db, err := store.OpenWithClock(filepath.Join(dir, "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	b := bus.New()
	eng, err := New(writeConfig(t, yaml), db, b, clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if tweak != nil {
		tweak(eng)
	}

	h := &harness{
		t:      t,
		cfg:    eng.cfg,
		clk:    clk,
		db:     db,
		eng:    eng,
		done:   make(chan struct{}),
		runErr: make(chan error, 1),
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() {
		defer close(h.done)
		h.runErr <- eng.Run(ctx)
	}()

	t.Cleanup(func() {
		h.stop()
		if err := db.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return h
}

// stop cancels the engine and waits for Run to drain and return.
func (h *harness) stop() {
	h.t.Helper()
	h.cancel()
	select {
	case <-h.done:
		select {
		case err := <-h.runErr:
			if err != nil {
				h.t.Errorf("Run returned %v, want nil on cancellation", err)
			}
		default:
		}
	case <-time.After(5 * time.Second):
		h.t.Error("engine did not stop within 5s of cancellation")
	}
}

func (h *harness) monitorState(id string) model.State {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.eng.monitors[id].ms.State
}

func (h *harness) monitorCounters(id string) state.MonitorState {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.eng.monitors[id].ms
}

func (h *harness) groupState(id string) model.State {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.eng.groups[id].state
}

func (h *harness) isRunning(id string) bool {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.eng.monitors[id].running
}

func (h *harness) nextCheckAt(id string) time.Time {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.eng.monitors[id].next
}

func (h *harness) snapshot() Snapshot {
	h.t.Helper()
	snap, err := h.eng.Snapshot(context.Background())
	if err != nil {
		h.t.Fatalf("Snapshot: %v", err)
	}
	return snap
}

// Subscribe before Run can publish the first check's transition.
func newEventHarness(t *testing.T, yaml string, tweak func(*Engine)) (*harness, <-chan bus.Event) {
	t.Helper()
	var events <-chan bus.Event
	h := newHarnessWith(t, yaml, func(e *Engine) {
		_, ch, unsub := e.bus.Subscribe()
		t.Cleanup(unsub)
		events = ch
		if tweak != nil {
			tweak(e)
		}
	})
	return h, events
}

// poll reports whether cond becomes true within d.
func poll(cond func() bool, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return cond()
}

func (h *harness) resultCount() int {
	return queryInt(h.t, h.db, `SELECT COUNT(*) FROM results`)
}

// tickUntil advances the fake clock past the monitor's due slot until cond
// holds, so the execution the test waits for has provably started later than
// the slot the snapshot advertised.
//
// Retrying is a property of clock.Fake (D23), not of the engine: After counts
// from the instant it is called, so a timer registered after the clock has
// already moved past its deadline waits a full interval again. A test cannot
// observe that registration, so it keeps moving the clock until the execution
// it wants has run; every assertion about such an execution is written against
// the slot the snapshot later reports rather than against a fixed instant.
func (h *harness) tickUntil(cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		next := h.nextCheckAt("web")
		advance := next.Sub(h.clk.Now()) + interval
		if advance <= 0 {
			// The engine may register the timer for this slot only after the
			// clock has already passed it (tickUntil runs concurrently with the
			// loop's finish/wake path). A zero or negative advance would leave
			// the clock where it is and never fire that timer, so keep moving.
			advance = interval
		}
		h.clk.Advance(advance)
		if poll(cond, 250*time.Millisecond) {
			return
		}
	}
	h.t.Fatalf("timed out advancing the clock; stderr snapshot: %+v", h.snapshot())
}

// waitFor polls a condition that the engine satisfies asynchronously.
func (h *harness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	// 15s, not 5s: a package run executes many packages in parallel, and a real
	// check against an httptest server can be scheduled late under that load.
	// The bound only delays a genuine failure, it never hides one.
	if !poll(cond, 15*time.Second) {
		h.t.Fatalf("timed out waiting for %s", what)
	}
}

func monitorView(t *testing.T, snap Snapshot, id string) MonitorView {
	t.Helper()
	for _, m := range snap.Monitors {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("monitor %q is not in the snapshot", id)
	return MonitorView{}
}

func groupView(t *testing.T, snap Snapshot, id string) GroupView {
	t.Helper()
	for _, g := range snap.Groups {
		if g.ID == id {
			return g
		}
	}
	t.Fatalf("group %q is not in the snapshot", id)
	return GroupView{}
}

func queryInt(t *testing.T, db *store.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.ReadDB().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}

// transitionRow is one row of the unified transitions table (§6.6).
type transitionRow struct {
	id         int64
	kind       string
	resourceID string
	from       sql.NullString
	to         string
	at         string
	cause      string
	generation int64
}

func transitionsOf(t *testing.T, db *store.DB, kind model.ResourceKind, id string) []transitionRow {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(), `
		SELECT id, resource_kind, resource_id, from_state, to_state, at, cause, config_generation
		  FROM transitions
		 WHERE resource_kind = ? AND resource_id = ?
		 ORDER BY id`, string(kind), id)
	if err != nil {
		t.Fatalf("query transitions: %v", err)
	}
	defer rows.Close()

	var out []transitionRow
	for rows.Next() {
		var r transitionRow
		if err := rows.Scan(&r.id, &r.kind, &r.resourceID, &r.from, &r.to, &r.at, &r.cause, &r.generation); err != nil {
			t.Fatalf("scan transition row: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read transitions: %v", err)
	}
	return out
}

// intervalRow is one row of state_intervals (§8.1).
type intervalRow struct {
	state      string
	start, end sql.NullString
	generation int64
}

func intervalsOf(t *testing.T, db *store.DB, kind model.ResourceKind, id string) []intervalRow {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(), `
		SELECT state, start_at, end_at, config_generation
		  FROM state_intervals
		 WHERE resource_kind = ? AND resource_id = ?
		 ORDER BY id`, string(kind), id)
	if err != nil {
		t.Fatalf("query state_intervals: %v", err)
	}
	defer rows.Close()

	var out []intervalRow
	for rows.Next() {
		var r intervalRow
		if err := rows.Scan(&r.state, &r.start, &r.end, &r.generation); err != nil {
			t.Fatalf("scan interval row: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read state_intervals: %v", err)
	}
	return out
}

func receiveEvent(t *testing.T, ch <-chan bus.Event) bus.Event {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no bus event arrived")
		return bus.Event{}
	}
}

func assertNoEvent(t *testing.T, ch <-chan bus.Event) {
	t.Helper()
	select {
	case e := <-ch:
		t.Fatalf("unexpected bus event %+v: nothing may be published when the write did not commit (§10.3)", e)
	case <-time.After(50 * time.Millisecond):
	}
}

// flakyTarget is an httptest server whose health a test flips. It reports each
// request on a buffered channel, so a test can wait for an execution to have
// been served before asserting on what the engine did with its result.
type flakyTarget struct {
	server  *httptest.Server
	healthy atomic.Bool
	served  chan struct{}
}

func newFlakyTarget(t *testing.T, healthy bool) *flakyTarget {
	t.Helper()
	f := &flakyTarget{served: make(chan struct{}, 8)}
	f.healthy.Store(healthy)
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case f.served <- struct{}{}:
		default:
		}
		if f.healthy.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(f.server.Close)
	return f
}

// TestFailedCheckWritesOneTransitionAndClosesInterval is the §14.2 slice: a
// monitor whose state changes on a failed check writes one monitor transition
// and closes the interval row it leaves, atomically, and the snapshot reflects
// the new state afterwards.
func TestFailedCheckWritesOneTransitionAndClosesInterval(t *testing.T) {
	target := newFlakyTarget(t, true)
	h := newHarness(t, fmt.Sprintf(monitorYAML, target.server.URL))

	// First check: the target answers, so the monitor is observed as UP and
	// its first transition has no predecessor (§5.4.4).
	h.waitFor("the first check to be recorded", func() bool {
		return h.monitorState("web") == model.StateUp
	})

	rows := transitionsOf(t, h.db, model.KindMonitor, "web")
	if len(rows) != 1 {
		t.Fatalf("got %d monitor transitions after the first check, want 1: %+v", len(rows), rows)
	}
	if rows[0].from.Valid {
		t.Errorf("from_state = %q, want NULL: the first observation has no predecessor (§6.6)", rows[0].from.String)
	}
	if rows[0].to != string(model.StateUp) || rows[0].cause != string(model.CauseCheck) {
		t.Errorf("first transition = %s cause %s, want UP/check", rows[0].to, rows[0].cause)
	}

	// Second check: the target fails, so UP → DOWN.
	target.healthy.Store(false)
	h.tickUntil(func() bool { return h.monitorState("web") == model.StateDown })

	rows = transitionsOf(t, h.db, model.KindMonitor, "web")
	if len(rows) != 2 {
		t.Fatalf("got %d monitor transitions, want 2: %+v", len(rows), rows)
	}
	last := rows[1]
	if last.from.String != string(model.StateUp) || last.to != string(model.StateDown) {
		t.Errorf("transition = %s → %s, want UP → DOWN", last.from.String, last.to)
	}

	// The interval row that described UP is closed at the transition's own
	// instant, in the same transaction (§8.1), and exactly one interval is open
	// afterwards. The two rows carry the observation time: a reader can never
	// see the log claim a change the interval table does not reflect.
	intervals := intervalsOf(t, h.db, model.KindMonitor, "web")
	if len(intervals) != 2 {
		t.Fatalf("got %d interval rows, want 2: %+v", len(intervals), intervals)
	}
	if intervals[0].state != string(model.StateUp) || intervals[0].end.String != last.at {
		t.Errorf("closed interval = %+v, want the UP interval closed at %s", intervals[0], last.at)
	}
	if intervals[1].state != string(model.StateDown) || intervals[1].start.String != last.at || intervals[1].end.Valid {
		t.Errorf("open interval = %+v, want DOWN opened at %s and still open", intervals[1], last.at)
	}

	// The snapshot reports what was persisted, including the same execution
	// timestamp the transition and the interval boundary carry.
	view := monitorView(t, h.snapshot(), "web")
	if view.State != model.StateDown {
		t.Errorf("snapshot state = %s, want DOWN", view.State)
	}
	if view.ResultClass != model.ResultAssertionFailed {
		t.Errorf("snapshot result_class = %s, want %s", view.ResultClass, model.ResultAssertionFailed)
	}
	if got := store.FormatTime(view.LastCheckAt); got != last.at {
		t.Errorf("snapshot last_check_at = %s, want the observation time %s", got, last.at)
	}
}

// TestGroupTransitionUsesTheUnifiedTable covers §6.6 and §16 Phase 1: a group
// transition is written to the same table as a monitor transition, tagged with
// its own resource_kind, and both kinds are present after one incident.
func TestGroupTransitionUsesTheUnifiedTable(t *testing.T) {
	target := newFlakyTarget(t, true)
	h := newHarness(t, fmt.Sprintf(groupYAML, target.server.URL))

	// A healthy monitor flips the ALL group to UP.
	h.waitFor("the group to be UP", func() bool {
		return h.groupState("edge") == model.StateUp
	})

	groupRows := transitionsOf(t, h.db, model.KindGroup, "edge")
	if len(groupRows) != 1 {
		t.Fatalf("got %d group transitions, want 1: %+v", len(groupRows), groupRows)
	}
	if groupRows[0].from.Valid || groupRows[0].to != string(model.StateUp) {
		t.Errorf("group transition = %q → %s, want (none) → UP", groupRows[0].from.String, groupRows[0].to)
	}
	if got := queryInt(t, h.db, `SELECT COUNT(*) FROM transitions WHERE resource_kind = ?`, string(model.KindMonitor)); got != 1 {
		t.Errorf("monitor transitions = %d, want 1", got)
	}

	// The child's failure flips the group: one DOWN group transition, in the
	// same one table, in the same pass (§2.2 step 6).
	target.healthy.Store(false)
	h.tickUntil(func() bool { return h.groupState("edge") == model.StateDown })

	groupRows = transitionsOf(t, h.db, model.KindGroup, "edge")
	if len(groupRows) != 2 {
		t.Fatalf("got %d group transitions, want 2: %+v", len(groupRows), groupRows)
	}
	if last := groupRows[1]; last.from.String != string(model.StateUp) || last.to != string(model.StateDown) {
		t.Errorf("group transition = %q → %s, want UP → DOWN", last.from.String, last.to)
	}
	// The group's transition carries the child's observation time: a parent
	// evaluated from a check's result belongs to that same observation (§6.6).
	monitorRows := transitionsOf(t, h.db, model.KindMonitor, "web")
	if got, want := groupRows[1].at, monitorRows[len(monitorRows)-1].at; got != want {
		t.Errorf("group transition at = %s, want the child's observation time %s", got, want)
	}

	// Both resource kinds live in one table, which is what keeps the SSE event
	// id monotonic across monitors and groups (§6.6).
	kinds := queryInt(t, h.db, `SELECT COUNT(DISTINCT resource_kind) FROM transitions`)
	if kinds != 2 {
		t.Errorf("transitions contains %d resource kinds, want 2", kinds)
	}

	// The group's interval rows follow the same rule as the monitor's.
	intervals := intervalsOf(t, h.db, model.KindGroup, "edge")
	if len(intervals) != 2 {
		t.Fatalf("got %d group interval rows, want 2: %+v", len(intervals), intervals)
	}
	if intervals[0].state != string(model.StateUp) || intervals[0].end.String != groupRows[1].at {
		t.Errorf("closed group interval = %+v, want UP closed at %s", intervals[0], groupRows[1].at)
	}

	view := groupView(t, h.snapshot(), "edge")
	if view.State != model.StateDown {
		t.Errorf("snapshot group state = %s, want DOWN", view.State)
	}
	if view.Policy != model.PolicyAll || view.ConfigGeneration != 1 {
		t.Errorf("snapshot group = %+v, want policy all and config_generation 1", view)
	}
}

// TestBootRestoresStateAndCounters covers the boot path of §2.2 step 2 and
// §5.4.4 "Boot": a monitor mid-hysteresis resumes with the counters it had, so
// the threshold is not restarted, and boot writes no transition.
func TestBootRestoresStateAndCounters(t *testing.T) {
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	// Pre-seed the store: the monitor is DOWN, and two of the three successes
	// its recovery threshold needs have already been recorded. The timestamps
	// are recent so the persisted observation is well inside the default
	// max_age (§5.4.4): this test is about counter restore, not about boot
	// aging, which has its own test.
	transitionedAt := base.Add(-10 * time.Minute)
	cfg := writeConfigFile(t, "testdata/phase1.yaml")
	// The generation is current and its boundary predates the interval, so the
	// counters below are what boot must re-derive (D11.2).
	if err := db.SetConfigStateStarted(ctx, 1, cfg.Fingerprint(), transitionedAt, 0); err != nil {
		t.Fatalf("seed config state: %v", err)
	}
	if _, err := db.ApplyTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor, ResourceID: "web",
		ToState: model.StateDown, At: transitionedAt, ConfigGeneration: 1, Cause: model.CauseCheck,
	}); err != nil {
		t.Fatalf("seed transition: %v", err)
	}
	results := []struct {
		offset time.Duration
		ok     bool
	}{
		{-50 * time.Second, false},
		{-30 * time.Second, true},
		{-20 * time.Second, true},
	}
	for _, r := range results {
		class := model.ResultAssertionFailed
		if r.ok {
			class = model.ResultOK
		}
		if err := db.RecordCheck(ctx, store.CheckResult{
			MonitorID: "web", At: base.Add(r.offset), Class: class, OK: r.ok,
			ConfigGeneration: 1,
		}); err != nil {
			t.Fatalf("seed result: %v", err)
		}
	}

	// The fixture's recovery threshold is 3, so two successes in a row are not
	// yet enough to leave DOWN.
	eng, err := New(cfg, db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	got := eng.monitors["web"].ms
	if got.State != model.StateDown {
		t.Errorf("restored state = %q, want DOWN", got.State)
	}
	if got.ConsecutiveOK != 2 {
		t.Errorf("restored ConsecutiveOK = %d, want 2: the counters are re-derived from the newest results (§5.4.2)", got.ConsecutiveOK)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM transitions`); n != 1 {
		t.Errorf("transitions after boot = %d, want 1: boot is not an observation and writes no transition", n)
	}

	// The restored counter is load-bearing: one more success reaches the
	// recovery threshold only because the two earlier ones were restored.
	eng.applyOutcome(ctx, eng.monitors["web"], eng.monitors["web"].cfg, base, check.Outcome{
		OK: true, Class: model.ResultOK, Latency: 5 * time.Millisecond,
	})
	if got := eng.monitors["web"].ms.State; got != model.StateUp {
		t.Errorf("state after the third success = %q, want UP", got)
	}
	rows := transitionsOf(t, db, model.KindMonitor, "web")
	if len(rows) != 2 {
		t.Fatalf("transitions = %d, want 2: %+v", len(rows), rows)
	}
	if last := rows[1]; last.from.String != string(model.StateDown) || last.to != string(model.StateUp) {
		t.Errorf("recovery transition = %q → %s, want DOWN → UP", last.from.String, last.to)
	}

	snap, err := eng.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if view := monitorView(t, snap, "web"); view.State != model.StateUp || view.ResultClass != model.ResultOK {
		t.Errorf("snapshot = %+v, want UP/ok", view)
	}
}

// writeConfigFile loads a fixture from disk, the way the daemon does.
func writeConfigFile(t *testing.T, path string) *config.Config {
	t.Helper()
	cfg, diags := config.Load(path, config.Options{})
	for _, d := range diags.Errors {
		t.Errorf("fixture %s: %s: %s", path, d.Path, d.Message)
	}
	if cfg == nil {
		t.Fatalf("fixture %s did not load: %+v", path, diags)
	}
	return cfg
}

// TestBootMonitorStateDerivesCounters pins the boot derivation itself, including
// the UNKNOWN case, where §5.4.4 bypasses hysteresis so no counter is restored.
func TestBootMonitorStateDerivesCounters(t *testing.T) {
	th := state.Thresholds{Failure: 3, Recovery: 2}

	results := func(oks ...bool) []store.CheckResult {
		out := make([]store.CheckResult, 0, len(oks))
		for _, ok := range oks {
			out = append(out, store.CheckResult{OK: ok})
		}
		return out
	}

	for _, tc := range []struct {
		name   string
		state  model.State
		newest []store.CheckResult
		want   state.MonitorState
	}{
		{"up with two trailing failures", model.StateUp, results(false, false, true), state.MonitorState{State: model.StateUp, ConsecutiveFail: 2}},
		{"up with a fresh success", model.StateUp, results(true, true), state.MonitorState{State: model.StateUp}},
		{"up with a run beyond the threshold", model.StateUp, results(false, false, false, false), state.MonitorState{State: model.StateUp, ConsecutiveFail: 3}},
		{"down with one success", model.StateDown, results(true, false), state.MonitorState{State: model.StateDown, ConsecutiveOK: 1}},
		{"down with no results", model.StateDown, nil, state.MonitorState{State: model.StateDown}},
		{"unknown derives no counter", model.StateUnknown, results(true, false), state.MonitorState{State: model.StateUnknown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := bootMonitorState(tc.state, tc.newest, th); got != tc.want {
				t.Errorf("bootMonitorState(%s, %d results) = %+v, want %+v", tc.state, len(tc.newest), got, tc.want)
			}
		})
	}
}

// TestShutdownDropsTheInFlightResult covers §3.2: a check still in flight when
// the daemon stops is neither recorded nor stepped, so a shutdown can never
// look like a mass timeout or DOWN.
func TestShutdownDropsTheInFlightResult(t *testing.T) {
	entered := make(chan struct{})
	var once sync.Once
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		// The check is in flight until the daemon cancels it.
		<-r.Context().Done()
	}))
	t.Cleanup(target.Close)

	h := newHarness(t, fmt.Sprintf(monitorYAML, target.URL))

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the check never reached the target")
	}

	h.stop()

	if n := queryInt(t, h.db, `SELECT COUNT(*) FROM results`); n != 0 {
		t.Errorf("results = %d, want 0: a check cancelled by shutdown is not an observation", n)
	}
	if n := queryInt(t, h.db, `SELECT COUNT(*) FROM transitions`); n != 0 {
		t.Errorf("transitions = %d, want 0: shutdown must never look like DOWN", n)
	}
	if got := h.monitorState("web"); got != "" {
		t.Errorf("state = %q, want the monitor to remain unobserved", got)
	}
}

// TestStorageFaultNeverChangesState covers §3.2 and §5.4.6 invariant 4 for both
// writes on the path: a result that cannot be recorded is not stepped, and a
// transition that cannot be committed is not adopted. Neither publishes.
func TestStorageFaultNeverChangesState(t *testing.T) {
	t.Run("result write fails", func(t *testing.T) {
		target := newFlakyTarget(t, true)
		h, events := newEventHarness(t, fmt.Sprintf(monitorYAML, target.server.URL), func(e *Engine) {
			if err := e.st.Close(); err != nil {
				t.Fatalf("close store: %v", err)
			}
		})

		<-target.served
		h.waitFor("the execution slot to be released", func() bool { return !h.isRunning("web") })

		if got := h.monitorState("web"); got != "" {
			t.Errorf("state = %q, want the monitor to stay unobserved: a storage fault must not transition it", got)
		}
		if got := monitorView(t, h.snapshot(), "web").State; got != model.StateUnknown {
			t.Errorf("snapshot state = %s, want UNKNOWN", got)
		}
		assertNoEvent(t, events)
	})

	t.Run("transition write fails", func(t *testing.T) {
		target := newFlakyTarget(t, false)
		boom := errors.New("boom")
		var calls atomic.Int64
		h, events := newEventHarness(t, fmt.Sprintf(monitorYAML, target.server.URL), func(e *Engine) {
			e.applyTransition = func(context.Context, model.Transition, *store.SinkWork) (int64, error) {
				calls.Add(1)
				return 0, boom
			}
		})
		<-target.served
		h.waitFor("the execution slot to be released", func() bool { return !h.isRunning("web") })

		if calls.Load() != 1 {
			t.Fatalf("applyTransition calls = %d, want 1", calls.Load())
		}
		// The check was a genuine observation, so the result is recorded; the
		// state change is not adopted because it could not be committed.
		if n := queryInt(t, h.db, `SELECT COUNT(*) FROM results`); n != 1 {
			t.Errorf("results = %d, want 1", n)
		}
		if n := queryInt(t, h.db, `SELECT COUNT(*) FROM transitions`); n != 0 {
			t.Errorf("transitions = %d, want 0", n)
		}
		if got := h.monitorState("web"); got != "" {
			t.Errorf("state = %q, want the previous state: nothing may change when the write did not commit", got)
		}
		assertNoEvent(t, events)
	})
}

// TestBusEventIsACommittedTransition covers §10.3: an event is published only
// after the transaction that wrote it committed, so its id names a durable row.
func TestBusEventIsACommittedTransition(t *testing.T) {
	target := newFlakyTarget(t, true)
	h, events := newEventHarness(t, fmt.Sprintf(monitorYAML, target.server.URL), nil)

	event := receiveEvent(t, events)
	if event.Kind != model.KindMonitor || event.ResourceID != "web" {
		t.Fatalf("event = %+v, want a monitor event for web", event)
	}
	if event.To != model.StateUp || event.From != "" {
		t.Errorf("event = %q → %q, want (none) → UP", event.From, event.To)
	}
	if event.Cause != model.CauseCheck {
		t.Errorf("event cause = %q, want check", event.Cause)
	}
	if event.ID <= 0 {
		t.Fatalf("event id = %d, want the committed transitions.id", event.ID)
	}

	rows := transitionsOf(t, h.db, model.KindMonitor, "web")
	if len(rows) != 1 {
		t.Fatalf("committed transitions = %d, want 1", len(rows))
	}
	if rows[0].id != event.ID || rows[0].to != string(event.To) {
		t.Errorf("committed row = %+v, want id %d and to %s", rows[0], event.ID, event.To)
	}
}

// TestFailedGroupTransitionIsRetriedByTheNextRecordedCheck covers §3.2 and
// §6.6: a group transition whose write fails is not left unapplied just because
// the monitor's own state never changes again. The next completed check of a
// descendant reruns the ancestor pass, and the retry converges the group state
// and writes exactly the one missing row.
func TestFailedGroupTransitionIsRetriedByTheNextRecordedCheck(t *testing.T) {
	target := newFlakyTarget(t, true)
	boom := errors.New("boom")
	var groupAttempts atomic.Int64

	h := newHarnessWith(t, fmt.Sprintf(groupYAML, target.server.URL), func(e *Engine) {
		apply := e.applyTransition
		e.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
			if tr.ResourceKind == model.KindGroup && groupAttempts.Add(1) == 1 {
				return 0, boom
			}
			return apply(ctx, tr, work)
		}
	})

	// The first check moves the monitor UP; its transition commits, but the
	// group transition write fails, so the group keeps its previous (unobserved)
	// state and writes nothing.
	h.waitFor("the first group transition attempt", func() bool {
		return groupAttempts.Load() >= 1 && h.monitorState("web") == model.StateUp
	})
	// The boot evaluation already reports the verdict its restored children
	// imply (UNKNOWN here), but that is not an observed transition. The failed
	// write therefore leaves the group at its previous state and writes nothing.
	if got := h.groupState("edge"); got != model.StateUnknown {
		t.Fatalf("group state = %q, want the previous UNKNOWN state after a failed write", got)
	}
	if got := len(transitionsOf(t, h.db, model.KindGroup, "edge")); got != 0 {
		t.Fatalf("group transitions after the failed write = %d, want 0", got)
	}

	// The next check completes with the monitor's state UNCHANGED (it is still
	// UP). That must still run the group pass, and the retry must commit the
	// transition the fault dropped.
	h.tickUntil(func() bool { return h.groupState("edge") == model.StateUp })

	groupRows := transitionsOf(t, h.db, model.KindGroup, "edge")
	if len(groupRows) != 1 {
		t.Fatalf("group transitions after the retry = %d, want 1: %+v", len(groupRows), groupRows)
	}
	if groupRows[0].from.Valid || groupRows[0].to != string(model.StateUp) {
		t.Errorf("group retry transition = %q → %s, want (none) → UP", groupRows[0].from.String, groupRows[0].to)
	}
	// The monitor never moved after its first transition, so the retry must not
	// have written another one.
	if got := len(transitionsOf(t, h.db, model.KindMonitor, "web")); got != 1 {
		t.Errorf("monitor transitions = %d, want 1: the retry is a group pass, not a second monitor change", got)
	}
	view := groupView(t, h.snapshot(), "edge")
	if view.State != model.StateUp || view.DegradedChildren != 0 {
		t.Errorf("snapshot group = %+v, want UP with no degraded children", view)
	}
	if got := groupAttempts.Load(); got != 2 {
		t.Errorf("group transition attempts = %d, want 2: one fault and one retry", got)
	}
}

// TestDueCheckWhilePreviousInFlightIsNotQueued covers §7: a monitor has at most
// one pending execution. Two intervals pass while its first execution is still
// in flight; the missed slots are skipped, and completing the execution starts
// exactly one late check — not one per missed interval and never two at once.
func TestDueCheckWhilePreviousInFlightIsNotQueued(t *testing.T) {
	var active, maxActive atomic.Int32
	entered := make(chan struct{}, 4)
	release := make(chan struct{})

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		for {
			old := maxActive.Load()
			if n <= old || maxActive.CompareAndSwap(old, n) {
				break
			}
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	h := newHarness(t, fmt.Sprintf(monitorYAML, target.URL))

	// The boot execution starts immediately and stays in flight.
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first check never reached the target")
	}

	// Two intervals pass while that execution is still running.
	h.clk.Advance(interval)
	h.clk.Advance(interval)

	// Neither missed slot may start an execution: the monitor is still running.
	time.Sleep(150 * time.Millisecond)
	select {
	case <-entered:
		t.Fatal("a second execution started while the first was still in flight")
	default:
	}
	if got := active.Load(); got != 1 {
		t.Fatalf("concurrent executions = %d, want 1", got)
	}

	close(release)

	// The finished execution releases the slot and one late execution runs.
	h.waitFor("the late execution to be recorded", func() bool { return h.resultCount() >= 2 })
	// The two missed intervals are skipped, not queued: no third execution.
	time.Sleep(200 * time.Millisecond)
	if got := h.resultCount(); got != 2 {
		t.Errorf("results = %d, want 2: missed intervals are skipped, not queued (§7)", got)
	}
	if got := maxActive.Load(); got != 1 {
		t.Errorf("peak concurrent executions = %d, want 1", got)
	}
	if got := h.nextCheckAt("web"); !got.Equal(base.Add(3 * interval)) {
		// The late execution started at base+2·interval, so its next slot is one
		// interval later; the two skipped slots did not accumulate.
		t.Errorf("next_check_at = %s, want %s", got, base.Add(3*interval))
	}
}

// TestSchedulerLagIsObservable covers §7 and §10.2: a check that becomes due
// while the clock moves past its slot runs late — once, not twice — and the
// snapshot reports both next_check_at and how late the execution started.
func TestSchedulerLagIsObservable(t *testing.T) {
	target := newFlakyTarget(t, true)
	h := newHarness(t, fmt.Sprintf(monitorYAML, target.server.URL))

	h.waitFor("the first check", func() bool { return h.monitorState("web") == model.StateUp })
	first := h.nextCheckAt("web")
	if want := base.Add(interval); !first.Equal(want) {
		t.Fatalf("next_check_at = %s, want %s (one interval after the first execution)", first, want)
	}

	// Move the clock past the monitor's slot and let the execution run.
	h.tickUntil(func() bool { return h.resultCount() >= 2 })

	view := monitorView(t, h.snapshot(), "web")
	if view.SchedulerLag <= 0 {
		t.Errorf("scheduler_lag = %s, want a positive figure: the execution started after its slot", view.SchedulerLag)
	}
	// §7 defines the lag as "the last execution started later than next_check_at
	// implied", and next_check_at as one interval after that start; the two must
	// therefore agree with the slot the monitor missed.
	startedAt := view.NextCheckAt.Add(-interval)
	if want := startedAt.Sub(first); view.SchedulerLag != want {
		t.Errorf("scheduler_lag = %s, want %s (start %s − slot %s)", view.SchedulerLag, want, startedAt, first)
	}
	if !startedAt.After(first) {
		t.Errorf("the second execution started at %s, want later than its slot %s", startedAt, first)
	}

	// A missed interval is skipped, not queued: exactly one extra execution
	// happened, not two (§7 "no unbounded catch-up queues").
	if n := h.resultCount(); n != 2 {
		t.Errorf("results = %d, want 2: a skipped interval is not executed twice", n)
	}
}

// TestFailingCheckDoesNotStopTheLoop covers §3.2: a monitor failure must not
// crash the daemon, and the schedule keeps running afterwards.
// monitorNoStaleYAML is monitorYAML with staleness effectively disabled for the
// duration of a test. Advancing the fake clock far enough to reach the third
// check would otherwise expire the observation at max_age and add staleness
// transitions, which is not what a test about repeated check failures is
// measuring.
const monitorNoStaleYAML = `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s
  max_age: 1h

monitors:
  - id: web
    name: web
    type: http
    url: %s
    allow_private: true
`

func TestFailingCheckDoesNotStopTheLoop(t *testing.T) {
	target := newFlakyTarget(t, false)
	h := newHarness(t, fmt.Sprintf(monitorNoStaleYAML, target.server.URL))

	h.waitFor("the first failed check", func() bool { return h.monitorState("web") == model.StateDown })
	h.tickUntil(func() bool { return h.resultCount() >= 2 })
	h.tickUntil(func() bool { return h.resultCount() >= 3 })

	select {
	case err := <-h.runErr:
		t.Fatalf("Run returned %v: a failing check must not stop the scheduler", err)
	default:
	}
	rows := transitionsOf(t, h.db, model.KindMonitor, "web")
	if len(rows) != 1 {
		t.Errorf("transitions = %d, want 1: repeated failures do not repeat a transition", len(rows))
	}
}

// TestShutdownBetweenRecordingAndTransition covers §3.2 closing the window
// between runCheck's shutdown check and the transition write: a SIGTERM that
// lands after the observation was recorded but before the state change is
// adopted keeps the result row (a historical fact) and skips the transition
// (a state change), publishing nothing.
func TestShutdownBetweenRecordingAndTransition(t *testing.T) {
	t.Run("cancelled before the transition", func(t *testing.T) {
		// A failing target, so the skipped transition would have been
		// (none) → DOWN — exactly the mass-DOWN §3.2 forbids.
		target := newFlakyTarget(t, false)

		atTransition := make(chan struct{})
		release := make(chan struct{})
		var attempts atomic.Int64
		h, events := newEventHarness(t, fmt.Sprintf(monitorYAML, target.server.URL), func(e *Engine) {
			apply := e.applyTransition
			e.applyTransition = func(ctx context.Context, t model.Transition, work *store.SinkWork) (int64, error) {
				attempts.Add(1)
				return apply(ctx, t, work)
			}
			e.beforeApplyTransition = func() {
				close(atTransition)
				<-release
			}
		})
		select {
		case <-atTransition:
		case <-time.After(5 * time.Second):
			t.Fatal("the check never reached the transition window")
		}
		// The cancel lands in the exact window the fix closes: the result is
		// recorded, the transition has not been attempted yet.
		h.cancel()
		close(release)
		h.stop()

		if n := h.resultCount(); n != 1 {
			t.Errorf("results = %d, want 1: a completed observation is kept", n)
		}
		if got := attempts.Load(); got != 0 {
			t.Errorf("applyTransition calls = %d, want 0: the transition must not even be attempted after shutdown", got)
		}
		if n := queryInt(t, h.db, `SELECT COUNT(*) FROM transitions`); n != 0 {
			t.Errorf("transitions = %d, want 0: shutdown must not adopt a state change", n)
		}
		if got := h.monitorState("web"); got != "" {
			t.Errorf("state = %q, want the monitor to remain unobserved", got)
		}
		assertNoEvent(t, events)
	})

	t.Run("normal path still writes exactly one transition", func(t *testing.T) {
		target := newFlakyTarget(t, false)
		h := newHarness(t, fmt.Sprintf(monitorYAML, target.server.URL))

		h.waitFor("the first check to be recorded", func() bool {
			return h.monitorState("web") == model.StateDown
		})
		if n := queryInt(t, h.db, `SELECT COUNT(*) FROM transitions`); n != 1 {
			t.Errorf("transitions = %d, want 1: the shutdown guard must not change the normal path", n)
		}
	})
}

// TestLatenessLogIsProportional covers §7: the delay stays fully observable —
// the snapshot keeps the exact next_check_at and lag — while the log level is
// proportional to it, so sub-second jitter does not drown real saturation.
func TestLatenessLogIsProportional(t *testing.T) {
	t.Run("microsecond lateness logs at DEBUG, not WARN", func(t *testing.T) {
		target := newFlakyTarget(t, true)
		cap := &captureHandler{}
		h := newHarnessWith(t, fmt.Sprintf(monitorYAML, target.server.URL), func(e *Engine) {
			e.log = slog.New(cap)
		})

		h.waitFor("the first check", func() bool { return h.monitorState("web") == model.StateUp })
		first := h.nextCheckAt("web")
		// Wait until the scheduler registers the timer for first; advancing
		// between nextWake and clk.After would schedule the timer past the jump.
		h.waitFor("the next check timer", func() bool {
			return !h.isRunning("web") && h.clk.HasTimerAt(first)
		})

		// Nudge the clock a few microseconds past the slot: ordinary jitter.
		const tiny = 5 * time.Microsecond
		h.clk.Advance(interval + tiny)
		h.waitFor("the late check", func() bool { return h.resultCount() >= 2 })

		if n := cap.count(slog.LevelWarn); n != 0 {
			t.Errorf("WARN records = %d, want 0: microsecond lateness is jitter, not saturation", n)
		}
		if n := cap.count(slog.LevelDebug); n == 0 {
			t.Errorf("DEBUG records = 0, want the delay to still be logged")
		}

		// The log-level logic must not alter what the snapshot reports.
		view := monitorView(t, h.snapshot(), "web")
		if view.SchedulerLag != tiny {
			t.Errorf("scheduler_lag = %s, want %s: the threshold must not change the recorded lag", view.SchedulerLag, tiny)
		}
		if want := first.Add(interval + tiny); !view.NextCheckAt.Equal(want) {
			t.Errorf("next_check_at = %s, want %s", view.NextCheckAt, want)
		}
	})

	t.Run("lateness beyond the threshold logs at WARN", func(t *testing.T) {
		target := newFlakyTarget(t, true)
		cap := &captureHandler{}
		h := newHarnessWith(t, fmt.Sprintf(monitorYAML, target.server.URL), func(e *Engine) {
			e.log = slog.New(cap)
		})

		h.waitFor("the first check", func() bool { return h.monitorState("web") == model.StateUp })
		first := h.nextCheckAt("web")
		h.waitFor("the next check timer", func() bool {
			return !h.isRunning("web") && h.clk.HasTimerAt(first)
		})

		// interval/4 = 7.5s for the 30s fixture interval; 8s is past it.
		const late = 8 * time.Second
		h.clk.Advance(interval + late)
		h.waitFor("the late check", func() bool { return h.resultCount() >= 2 })

		if n := cap.count(slog.LevelWarn); n == 0 {
			t.Errorf("WARN records = 0, want the saturation-sized delay to be shouted")
		}
		view := monitorView(t, h.snapshot(), "web")
		if view.SchedulerLag != late {
			t.Errorf("scheduler_lag = %s, want %s", view.SchedulerLag, late)
		}
		if want := first.Add(interval + late); !view.NextCheckAt.Equal(want) {
			t.Errorf("next_check_at = %s, want %s", view.NextCheckAt, want)
		}
	})
}

// TestNestedGroupSeesItsChildsNewState covers §6.1, §2.2 step 6 and invariant 9
// on the shape Phase 1 defers to Phase 5: a group nested in another group, and a
// monitor that is a child of both. One check must reevaluate every affected
// ancestor once, in child-before-parent order.
func TestNestedGroupSeesItsChildsNewState(t *testing.T) {
	target := newFlakyTarget(t, true)
	h := newHarness(t, fmt.Sprintf(`
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: %s
    allow_private: true

groups:
  - id: site
    policy: all
    members: [stack, web]

  - id: stack
    policy: all
    members: [web]
`, target.server.URL))

	h.waitFor("both groups to be UP", func() bool {
		return h.groupState("stack") == model.StateUp && h.groupState("site") == model.StateUp
	})

	// The child group's transition is committed before its parent's, in the
	// same pass, so the parent evaluated the child's new state rather than its
	// previous one (§6.6, child-before-parent).
	stack := transitionsOf(t, h.db, model.KindGroup, "stack")
	site := transitionsOf(t, h.db, model.KindGroup, "site")
	if len(stack) != 1 || len(site) != 1 {
		t.Fatalf("transitions = stack %d site %d, want 1 each: %+v %+v", len(stack), len(site), stack, site)
	}
	if stack[0].id >= site[0].id {
		t.Errorf("stack transition id %d >= site transition id %d: the child must be committed first", stack[0].id, site[0].id)
	}
	if site[0].to != string(model.StateUp) || site[0].from.Valid {
		t.Errorf("site transition = %q → %s, want (none) → UP", site[0].from.String, site[0].to)
	}
	view := groupView(t, h.snapshot(), "site")
	if len(view.Children) != 2 || view.Children[0] != "stack" || view.Children[1] != "web" {
		t.Errorf("site children = %v, want the configured order [stack web]", view.Children)
	}

	// The shared monitor fails once; both ancestors must follow in one pass.
	target.healthy.Store(false)
	h.tickUntil(func() bool {
		return h.groupState("stack") == model.StateDown && h.groupState("site") == model.StateDown
	})

	if got := len(transitionsOf(t, h.db, model.KindGroup, "stack")); got != 2 {
		t.Errorf("stack transitions = %d, want 2: a shared child is evaluated once per pass, not once per parent", got)
	}
	if got := len(transitionsOf(t, h.db, model.KindGroup, "site")); got != 2 {
		t.Errorf("site transitions = %d, want 2", got)
	}
}
