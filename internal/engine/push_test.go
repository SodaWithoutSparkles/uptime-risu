package engine

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/maintenance"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// pushToken is a valid ingest credential (>= MinPushTokenLength) for the engine
// fixtures. The engine never reads it; Phase 3 owns the ingest route.
const pushToken = "push-token-0123456789abcdef0123456789"

// pushYAML is one push monitor with an explicit deadline. The interval is
// shorter than max_age in every fixture, as configuration validation requires
// for push.
func pushYAML(maxAge, thresholds string) string {
	return `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: beat
    type: push
    max_age: ` + maxAge + `
` + thresholds + `
    push:
      token: ` + pushToken + `
`
}

// pushResult is the subset of a results row these tests assert on (§8.2).
type pushResult struct {
	latencyMS int64
	class     string
	ok        bool
	err       sql.NullString
	metadata  sql.NullString
}

func lastPushResult(t *testing.T, db *store.DB, id string) pushResult {
	t.Helper()
	var r pushResult
	var ok int
	err := db.ReadDB().QueryRowContext(context.Background(), `
		SELECT latency_ms, result_class, ok, error, metadata
		  FROM results
		 WHERE monitor_id = ?
		 ORDER BY id DESC
		 LIMIT 1`, id).Scan(&r.latencyMS, &r.class, &ok, &r.err, &r.metadata)
	if err != nil {
		t.Fatalf("query last result for %s: %v", id, err)
	}
	r.ok = ok != 0
	return r
}

// TestPushHeartbeatIsAnOrdinaryObservation covers §5.2 and §5.4.2: an inbound
// heartbeat runs through the same apply path as a probe result, so hysteresis
// and the check transition apply unchanged. A reported failure is a failed
// assertion with no synthetic diagnostic and no latency, and a later successful
// heartbeat recovers.
func TestPushHeartbeatIsAnOrdinaryObservation(t *testing.T) {
	eng := newSweepHarness(t, pushYAML("30s", "    failure_threshold: 2"))
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	accepted, err := eng.RecordPush(ctx, "beat", true, map[string]any{"msg": "ok"}, clk.Now())
	if err != nil || !accepted {
		t.Fatalf("RecordPush(up) = %v, %v, want true, nil", accepted, err)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateUp {
		t.Fatalf("state after an up heartbeat = %s, want UP", got)
	}
	rows := transitionsOf(t, eng.st, model.KindMonitor, "beat")
	if len(rows) != 1 {
		t.Fatalf("transitions = %d, want 1: %+v", len(rows), rows)
	}
	if rows[0].from.Valid || rows[0].to != string(model.StateUp) || rows[0].cause != string(model.CauseCheck) {
		t.Errorf("transition = %q → %s cause %s, want (none) → UP/check",
			rows[0].from.String, rows[0].to, rows[0].cause)
	}

	res := lastPushResult(t, eng.st, "beat")
	if res.class != string(model.ResultOK) || !res.ok {
		t.Errorf("up result = class %q ok %v, want ok/true", res.class, res.ok)
	}
	if res.latencyMS != 0 {
		t.Errorf("up result latency = %d, want 0: push never records latency", res.latencyMS)
	}
	if res.err.Valid {
		t.Errorf("up result error = %q, want NULL", res.err.String)
	}
	if !res.metadata.Valid || res.metadata.String != `{"msg":"ok"}` {
		t.Errorf("up result metadata = %v, want the report's extras", res.metadata)
	}

	// failure_threshold: 2 — one reported failure holds UP.
	if accepted, err := eng.RecordPush(ctx, "beat", false, nil, clk.Now()); err != nil || !accepted {
		t.Fatalf("RecordPush(down) = %v, %v, want true, nil", accepted, err)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateUp {
		t.Errorf("state after one down heartbeat = %s, want UP: failure_threshold must hold it", got)
	}
	if n := len(transitionsOf(t, eng.st, model.KindMonitor, "beat")); n != 1 {
		t.Errorf("transitions after a held failure = %d, want 1", n)
	}

	// The second consecutive failure crosses the threshold.
	if accepted, err := eng.RecordPush(ctx, "beat", false, nil, clk.Now()); err != nil || !accepted {
		t.Fatalf("RecordPush(down) = %v, %v, want true, nil", accepted, err)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateDown {
		t.Errorf("state after two down heartbeats = %s, want DOWN", got)
	}
	rows = transitionsOf(t, eng.st, model.KindMonitor, "beat")
	if len(rows) != 2 || rows[1].from.String != string(model.StateUp) ||
		rows[1].to != string(model.StateDown) || rows[1].cause != string(model.CauseCheck) {
		t.Errorf("transitions = %+v, want a second UP → DOWN/check row", rows)
	}
	res = lastPushResult(t, eng.st, "beat")
	if res.class != string(model.ResultAssertionFailed) || res.ok {
		t.Errorf("down result = class %q ok %v, want assertion_failed/false", res.class, res.ok)
	}
	if res.err.Valid {
		t.Errorf("down result error = %q, want NULL: a reported failure carries no synthetic text", res.err.String)
	}
	if res.latencyMS != 0 {
		t.Errorf("down result latency = %d, want 0", res.latencyMS)
	}

	// One up heartbeat recovers immediately (recovery_threshold defaults to 1).
	if accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now()); err != nil || !accepted {
		t.Fatalf("RecordPush(up) = %v, %v, want true, nil", accepted, err)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateUp {
		t.Errorf("state after recovery heartbeat = %s, want UP", got)
	}
	rows = transitionsOf(t, eng.st, model.KindMonitor, "beat")
	if len(rows) != 3 || rows[2].from.String != string(model.StateDown) || rows[2].to != string(model.StateUp) {
		t.Errorf("transitions = %+v, want a third DOWN → UP row", rows)
	}
}

// TestRecordPushRejectsUnknownDisabledAndNonPush covers §5.2/§5.4.5: only an
// enabled push monitor accepts a heartbeat, and the three refusals are
// indistinguishable (false, nil). None writes a result or a transition.
func TestRecordPushRejectsUnknownDisabledAndNonPush(t *testing.T) {
	eng := newSweepHarness(t, `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: web
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: beat
    type: push
    push:
      token: `+pushToken+`
  - id: off
    type: push
    enabled: false
    push:
      token: `+pushToken+`
`)
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	for _, id := range []string{"missing", "web", "off"} {
		accepted, err := eng.RecordPush(ctx, id, true, nil, clk.Now())
		if accepted || err != nil {
			t.Errorf("RecordPush(%q) = %v, %v, want false, nil", id, accepted, err)
		}
	}

	if got := queryInt(t, eng.st, `SELECT COUNT(*) FROM results`); got != 0 {
		t.Errorf("results = %d, want 0: a refused heartbeat writes nothing", got)
	}
	if got := queryInt(t, eng.st, `SELECT COUNT(*) FROM transitions`); got != 0 {
		t.Errorf("transitions = %d, want 0: a refused heartbeat writes nothing", got)
	}
}

// TestPushDeadlineExpiresDown covers §5.4.4: max_age is a deadline, not an
// uncertainty, so expiry writes DOWN/cause deadline once — bypassing hysteresis
// and staying quiet afterwards — and the group roll-up is reused unchanged. A
// heartbeat after the expiry recovers the monitor.
func TestPushDeadlineExpiresDown(t *testing.T) {
	eng := newSweepHarness(t, `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: beat
    type: push
    max_age: 30s
    push:
      token: `+pushToken+`

groups:
  - id: g
    policy: all
    members: [beat]
`)
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	if accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now()); err != nil || !accepted {
		t.Fatalf("RecordPush(up) = %v, %v, want true, nil", accepted, err)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateUp {
		t.Fatalf("state after heartbeat = %s, want UP", got)
	}

	// The boundary is exclusive: elapsed == max_age is not expired.
	clk.Advance(30 * time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("sweep at elapsed == max_age = %d, want 0", n)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateUp {
		t.Fatalf("state at the boundary = %s, want UP", got)
	}

	clk.Advance(time.Nanosecond)
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("sweep past the deadline = %d, want 1", n)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateDown {
		t.Errorf("state after the deadline = %s, want DOWN", got)
	}
	rows := transitionsOf(t, eng.st, model.KindMonitor, "beat")
	if len(rows) != 2 {
		t.Fatalf("monitor transitions = %d, want 2 (heartbeat UP + deadline DOWN): %+v", len(rows), rows)
	}
	last := rows[1]
	if last.from.String != string(model.StateUp) || last.to != string(model.StateDown) ||
		last.cause != string(model.CauseDeadline) {
		t.Errorf("deadline transition = %q → %s cause %s, want UP → DOWN/deadline",
			last.from.String, last.to, last.cause)
	}

	// The group is an ordinary parent: it rolls up to DOWN and is attributable
	// to the same deadline.
	groupRows := transitionsOf(t, eng.st, model.KindGroup, "g")
	if len(groupRows) != 2 {
		t.Fatalf("group transitions = %d, want 2 (heartbeat UP + deadline DOWN): %+v", len(groupRows), groupRows)
	}
	if g := groupRows[1]; g.from.String != string(model.StateUp) || g.to != string(model.StateDown) ||
		g.cause != string(model.CauseDeadline) {
		t.Errorf("group deadline transition = %q → %s cause %s, want UP → DOWN/deadline",
			g.from.String, g.to, g.cause)
	}

	// No repeat: observed is cleared, so a much later sweep writes nothing.
	clk.Advance(time.Hour)
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Errorf("sweep after the deadline = %d, want 0: expiry fires once", n)
	}
	if n := len(transitionsOf(t, eng.st, model.KindMonitor, "beat")); n != 2 {
		t.Errorf("monitor transitions after a further sweep = %d, want 2", n)
	}

	// A heartbeat after the expiry recovers through the ordinary apply path.
	if accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now()); err != nil || !accepted {
		t.Fatalf("RecordPush(up after expiry) = %v, %v, want true, nil", accepted, err)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateUp {
		t.Errorf("state after recovery = %s, want UP", got)
	}
	rows = transitionsOf(t, eng.st, model.KindMonitor, "beat")
	if len(rows) != 3 || rows[2].from.String != string(model.StateDown) || rows[2].to != string(model.StateUp) {
		t.Errorf("recovery transition = %+v, want DOWN → UP", rows[2:])
	}
}

// TestPushDeadlineDoesNotRepeatDownTransition covers §5.4.4: the deadline only
// fires on an actual state change. A push monitor that is already DOWN when its
// window passes has nothing to transition: no duplicate row, no SSE event, and
// no reopened interval. It still drops the observation, so the sweep does not
// fire every tick, and a later heartbeat recovers.
func TestPushDeadlineDoesNotRepeatDownTransition(t *testing.T) {
	eng := newSweepHarness(t, pushYAML("30s", ""))
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()
	_, events, unsub := eng.bus.Subscribe()
	t.Cleanup(unsub)

	if accepted, err := eng.RecordPush(ctx, "beat", false, nil, clk.Now()); err != nil || !accepted {
		t.Fatalf("RecordPush(down) = %v, %v, want true, nil", accepted, err)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateDown {
		t.Fatalf("state after a down heartbeat = %s, want DOWN", got)
	}
	if ev := receiveEvent(t, events); ev.To != model.StateDown {
		t.Fatalf("heartbeat event = %+v, want the DOWN transition", ev)
	}

	rows := transitionsOf(t, eng.st, model.KindMonitor, "beat")
	if len(rows) != 1 {
		t.Fatalf("transitions after the down heartbeat = %d, want 1: %+v", len(rows), rows)
	}
	intervals := intervalsOf(t, eng.st, model.KindMonitor, "beat")
	if len(intervals) != 1 || intervals[0].state != string(model.StateDown) || intervals[0].end.Valid {
		t.Fatalf("intervals after the down heartbeat = %+v, want one open DOWN interval", intervals)
	}

	clk.Advance(31 * time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Errorf("sweep past the deadline while already DOWN = %d, want 0: there is no state change", n)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateDown {
		t.Errorf("state after the deadline = %s, want DOWN", got)
	}
	if eng.monitors["beat"].observed {
		t.Errorf("observed after the deadline = true, want false: the expired observation must be dropped")
	}
	if rows := transitionsOf(t, eng.st, model.KindMonitor, "beat"); len(rows) != 1 {
		t.Errorf("transitions after the deadline = %d, want 1 (the heartbeat's only): %+v", len(rows), rows)
	}
	assertNoEvent(t, events)
	intervals = intervalsOf(t, eng.st, model.KindMonitor, "beat")
	if len(intervals) != 1 || intervals[0].state != string(model.StateDown) || intervals[0].end.Valid {
		t.Errorf("intervals after the deadline = %+v, want the same single open DOWN interval (no reopen)", intervals)
	}

	// The observation was dropped, so later sweeps stay quiet.
	clk.Advance(time.Hour)
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Errorf("sweep after the deadline = %d, want 0: expiry fires once", n)
	}

	// A later up heartbeat still recovers through the ordinary apply path.
	if accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now()); err != nil || !accepted {
		t.Fatalf("RecordPush(up) = %v, %v, want true, nil", accepted, err)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateUp {
		t.Errorf("state after recovery = %s, want UP", got)
	}
	rows = transitionsOf(t, eng.st, model.KindMonitor, "beat")
	if len(rows) != 2 || rows[1].from.String != string(model.StateDown) || rows[1].to != string(model.StateUp) {
		t.Errorf("transitions after recovery = %+v, want a single DOWN → UP row", rows)
	}
}

// TestRecordPushZeroAtUsesClock covers the receive-time contract: a zero at is
// replaced with the engine clock, never persisted as year 1. A year-1 row would
// make boot aging treat the observation as fresh.
func TestRecordPushZeroAtUsesClock(t *testing.T) {
	eng := newSweepHarness(t, pushYAML("30s", ""))
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	// Move the clock off its origin so the fallback is distinguishable from a
	// zero-value timestamp.
	clk.Advance(42 * time.Second)

	if accepted, err := eng.RecordPush(ctx, "beat", true, nil, time.Time{}); err != nil || !accepted {
		t.Fatalf("RecordPush(zero at) = %v, %v, want true, nil", accepted, err)
	}

	var at string
	if err := eng.st.ReadDB().QueryRowContext(ctx,
		`SELECT at FROM results WHERE monitor_id = 'beat' ORDER BY id DESC LIMIT 1`).Scan(&at); err != nil {
		t.Fatalf("query result at: %v", err)
	}
	if want := store.FormatTime(clk.Now()); at != want {
		t.Errorf("stored result at = %q, want the engine clock %q", at, want)
	}
	if !eng.monitors["beat"].lastAt.Equal(clk.Now()) {
		t.Errorf("monitor last observation at = %s, want the engine clock %s",
			eng.monitors["beat"].lastAt, clk.Now())
	}
}

// TestBootAgingPushMonitorExpiresDown covers §5.4.4 "Boot": a restored push
// observation older than max_age becomes DOWN with cause deadline in the first
// snapshot, while a fresh one stays UP and keeps its residual age on the
// monotonic axis.
func TestBootAgingPushMonitorExpiresDown(t *testing.T) {
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	seedUp := func(id string, at time.Time) {
		t.Helper()
		if _, err := db.ApplyTransition(ctx, model.Transition{
			ResourceKind: model.KindMonitor, ResourceID: id,
			ToState: model.StateUp, At: at, ConfigGeneration: 1, Cause: model.CauseCheck,
		}); err != nil {
			t.Fatalf("seed %s transition: %v", id, err)
		}
		if err := db.RecordCheck(ctx, store.CheckResult{
			MonitorID: id, At: at, Class: model.ResultOK, OK: true,
		}); err != nil {
			t.Fatalf("seed %s result: %v", id, err)
		}
	}
	seedUp("old", base.Add(-10*time.Minute))
	seedUp("fresh", base.Add(-5*time.Second))

	eng, err := New(writeConfig(t, `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: old
    type: push
    max_age: 30s
    push:
      token: `+pushToken+`
  - id: fresh
    type: push
    max_age: 30s
    push:
      token: `+pushToken+`
`), db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	snap, err := eng.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if got := monitorView(t, snap, "old").State; got != model.StateDown {
		t.Errorf("old state in the first snapshot = %s, want DOWN: a missed deadline is not UNKNOWN", got)
	}
	if got := monitorView(t, snap, "fresh").State; got != model.StateUp {
		t.Errorf("fresh state in the first snapshot = %s, want UP", got)
	}

	rows := transitionsOf(t, db, model.KindMonitor, "old")
	if len(rows) != 2 {
		t.Fatalf("old transitions = %d, want 2 (seeded UP + boot deadline): %+v", len(rows), rows)
	}
	if boot := rows[1]; boot.from.String != string(model.StateUp) || boot.to != string(model.StateDown) ||
		boot.cause != string(model.CauseDeadline) {
		t.Errorf("boot transition = %q → %s cause %s, want UP → DOWN/deadline",
			boot.from.String, boot.to, boot.cause)
	}

	// The fresh monitor keeps the residual: 5s of its 30s window has elapsed,
	// so it expires after 25 more monotonic seconds, not 30.
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("sweep immediately after boot = %d, want 0", n)
	}
	clk.Advance(25 * time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("sweep at elapsed == max_age from boot = %d, want 0", n)
	}
	clk.Advance(time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("sweep after the residual expired = %d, want 1", n)
	}
	if got := eng.monitors["fresh"].ms.State; got != model.StateDown {
		t.Errorf("fresh state after the residual expired = %s, want DOWN", got)
	}
	rows = transitionsOf(t, db, model.KindMonitor, "fresh")
	if last := rows[len(rows)-1]; last.to != string(model.StateDown) || last.cause != string(model.CauseDeadline) {
		t.Errorf("fresh deadline transition = %s cause %s, want DOWN/deadline", last.to, last.cause)
	}
}

// disabledPushYAML is one push monitor that is disabled at boot; enabledPushYAML
// is the same monitor after a reload enables it.
const disabledPushYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: beat
    type: push
    enabled: false
    max_age: 30s
    push:
      token: ` + pushToken + `
`

const enabledPushYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: beat
    type: push
    enabled: true
    max_age: 30s
    push:
      token: ` + pushToken + `
`

// seedPushUp records one UP observation for a push monitor at the given time.
func seedPushUp(t *testing.T, db *store.DB, id string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := db.ApplyTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor, ResourceID: id,
		ToState: model.StateUp, At: at, ConfigGeneration: 1, Cause: model.CauseCheck,
	}); err != nil {
		t.Fatalf("seed %s transition: %v", id, err)
	}
	if err := db.RecordCheck(ctx, store.CheckResult{
		MonitorID: id, At: at, Class: model.ResultOK, OK: true,
	}); err != nil {
		t.Fatalf("seed %s result: %v", id, err)
	}
}

// TestBootAgingKeepsDisabledPushObservationAge covers §5.4.5 and §5.4.4 "Boot"
// finding 3: a push monitor disabled at boot is never expired and stays
// EXCLUDED, but the age of its restored observation is kept. When a reload
// enables it, the first sweep enforces the deadline the observation was already
// past.
func TestBootAgingKeepsDisabledPushObservationAge(t *testing.T) {
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	seedPushUp(t, db, "beat", base.Add(-10*time.Minute))

	eng, err := New(writeConfig(t, disabledPushYAML), db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sink := &recordingSink{}
	eng.SetTransitionSink(sink)

	// Boot: EXCLUDED, no transition, but the observation's age is on the books.
	snap, err := eng.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if got := monitorView(t, snap, "beat").State; got != model.StateExcluded {
		t.Errorf("disabled monitor state = %s, want EXCLUDED", got)
	}
	if !eng.monitors["beat"].observed {
		t.Errorf("disabled monitor observed = false, want the restored observation to be kept")
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateUp {
		t.Errorf("disabled monitor state = %s, want its restored UP", got)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM transitions`); n != 1 {
		t.Errorf("transitions after boot = %d, want the single seeded row: a disabled monitor is never expired", n)
	}

	// Enabling it lets the first sweep enforce the deadline immediately.
	if _, err := eng.Reconfigure(ctx, writeConfig(t, enabledPushYAML)); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("sweep after enable = %d, want 1", n)
	}
	rows := transitionsOf(t, db, model.KindMonitor, "beat")
	if len(rows) != 2 {
		t.Fatalf("transitions after enable = %d, want 2 (seeded UP + deadline): %+v", len(rows), rows)
	}
	if last := rows[1]; last.from.String != string(model.StateUp) || last.to != string(model.StateDown) ||
		last.cause != string(model.CauseDeadline) {
		t.Errorf("deadline transition = %q → %s cause %s, want UP → DOWN/deadline",
			last.from.String, last.to, last.cause)
	}
	calls := sink.snapshot()
	if len(calls) != 1 || calls[0].t.ResourceID != "beat" ||
		calls[0].t.ToState != model.StateDown || calls[0].t.Cause != model.CauseDeadline {
		t.Errorf("sink calls = %+v, want one DOWN/deadline for beat", calls)
	}
}

// TestBootAgingDisabledPushDeadlineCountsFromObservation covers the other half:
// an observation younger than max_age at boot keeps its residual age, so after
// the enable the deadline is measured from the observation, not from the enable.
func TestBootAgingDisabledPushDeadlineCountsFromObservation(t *testing.T) {
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	seedPushUp(t, db, "beat", base.Add(-5*time.Second))

	eng, err := New(writeConfig(t, disabledPushYAML), db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := eng.Reconfigure(ctx, writeConfig(t, enabledPushYAML)); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}

	// 25s after the enable is 30s after the observation: exactly max_age, which
	// is not stale. 30s after the enable would still be fresh.
	clk.Advance(25 * time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("sweep at elapsed == max_age from the observation = %d, want 0", n)
	}
	clk.Advance(time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("sweep after the deadline from the observation = %d, want 1", n)
	}
	rows := transitionsOf(t, db, model.KindMonitor, "beat")
	if last := rows[len(rows)-1]; last.to != string(model.StateDown) || last.cause != string(model.CauseDeadline) {
		t.Errorf("deadline transition = %s cause %s, want DOWN/deadline", last.to, last.cause)
	}
}

func TestPushRestartAfterResultRetention(t *testing.T) {
	ctx := t.Context()
	eng, db, clk, _ := newReconfigureEngine(t, pushYAML("25h", "    interval: 24h"))
	cleanup := maintenance.New(db, clk, func() maintenance.Policy {
		return maintenance.Policy{Results: 12 * time.Hour}
	}, nil)
	for _, elapsed := range []time.Duration{24 * time.Hour, 18 * time.Hour} {
		if accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now()); !accepted || err != nil {
			t.Fatalf("RecordPush = %v, %v", accepted, err)
		}
		clk.Advance(elapsed)
		if rep, err := cleanup.Cycle(ctx); err != nil || rep.Pruned.Results != 1 {
			t.Fatalf("cleanup pruned %d results, want 1: %v", rep.Pruned.Results, err)
		}
	}

	restarted, err := New(eng.cfg, db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	beat := monitorView(t, p5Snapshot(t, restarted), "beat")
	if beat.State != model.StateUp || !beat.LastCheckAt.Equal(clk.Now().Add(-18*time.Hour)) {
		t.Fatalf("after cleanup and restart = %s, last check %v, want UP with an 18h-old heartbeat", beat.State, beat.LastCheckAt)
	}
	clk.Advance(7*time.Hour + time.Second)
	if n := restarted.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("expirations after the original deadline = %d, want 1", n)
	}
}

func TestPushRestartKeepsOnlyRecoveryAfterDeadline(t *testing.T) {
	eng, db, clk, _ := newReconfigureEngine(t, pushYAML("30s", "    recovery_threshold: 3"))
	ctx := t.Context()
	report := func(ok bool) {
		t.Helper()
		if accepted, err := eng.RecordPush(ctx, "beat", ok, nil, clk.Now()); !accepted || err != nil {
			t.Fatalf("RecordPush(%v) = %v, %v", ok, accepted, err)
		}
		clk.Advance(5 * time.Second)
	}
	report(false)
	report(true)
	clk.Advance(30 * time.Second)
	eng.sweepStale(ctx, clk.Now()) // The missed deadline resets recovery while already DOWN.
	report(true)

	var err error
	eng, err = New(eng.cfg, db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	report(true)
	if got := eng.monitors["beat"].ms.State; got != model.StateDown {
		t.Errorf("two successes after deadline = %s, want DOWN", got)
	}
	report(true)
	if got := eng.monitors["beat"].ms.State; got != model.StateUp {
		t.Errorf("three successes after deadline = %s, want UP", got)
	}
}

// TestRecordPushReportsAFailedWrite pins the acknowledgement contract: a
// heartbeat whose observation row could not be written is not accepted. The
// sender must keep retrying, because a dead-man's switch that is told "OK" for a
// dropped heartbeat would see the monitor go DOWN with no report ever recorded.
func TestRecordPushReportsAFailedWrite(t *testing.T) {
	eng := newSweepHarness(t, pushYAML("30s", ""))
	clk := eng.clk.(*clock.Fake)

	// A closed store is the simplest durable-write fault: RecordCheck cannot
	// commit, which is exactly the condition the ingest route must not answer
	// 200 for.
	if err := eng.st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	eng.mu.Lock()
	before := eng.monitors["beat"].ms.State
	eng.mu.Unlock()

	accepted, err := eng.RecordPush(context.Background(), "beat", true, map[string]any{"msg": "ok"}, clk.Now())
	if err == nil {
		t.Fatalf("RecordPush on a closed store = %v, nil; want an error so the sender retries", accepted)
	}
	if accepted {
		t.Errorf("RecordPush on a closed store = true, %v; want false: nothing was recorded", err)
	}
	eng.mu.Lock()
	state := eng.monitors["beat"].ms.State
	eng.mu.Unlock()
	if state != before {
		t.Errorf("monitor state = %q, want the unchanged %q: a failed write must not move it", state, before)
	}
}

func TestRecordPushCancelledBeforeTransition(t *testing.T) {
	t.Run("unobserved to UP", func(t *testing.T) {
		eng := newSweepHarness(t, pushYAML("30s", ""))
		_, events, unsub := eng.bus.Subscribe()
		t.Cleanup(unsub)
		m := eng.monitors["beat"]
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		eng.beforeApplyTransition = cancel
		accepted, err := eng.RecordPush(ctx, "beat", true, nil, base)
		if accepted || !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled push = (%v, %v), want false and context cancellation", accepted, err)
		}
		if !lastPushResult(t, eng.st, "beat").ok || m.ms.State != "" {
			t.Fatal("expected a historical result without a live transition")
		}
		if m.observed || m.observedMono != (clock.Mono{}) || m.lastClass != "" || !m.lastAt.IsZero() ||
			m.latencyMS != 0 || m.errText != "" {
			t.Errorf("unobserved diagnostic state changed on cancel: observed=%t mono=%v lastClass=%q lastAt=%s latency=%d err=%q",
				m.observed, m.observedMono, m.lastClass, m.lastAt, m.latencyMS, m.errText)
		}
		assertNoEvent(t, events)
		eng.beforeApplyTransition = nil
		if ok, err := eng.RecordPush(t.Context(), "beat", true, nil, base); err != nil || !ok {
			t.Fatalf("retry = (%v, %v)", ok, err)
		}
		if rows := transitionsOf(t, eng.st, model.KindMonitor, "beat"); len(rows) != 1 || rows[0].to != string(model.StateUp) {
			t.Fatalf("transitions after retry = %+v, want one UP", rows)
		}
	})

	cases := []struct {
		name      string
		primeOK   bool
		wantState model.State
		cancelOK  bool
	}{
		{name: "UP to DOWN", primeOK: true, wantState: model.StateUp, cancelOK: false},
		{name: "DOWN to UP", primeOK: false, wantState: model.StateDown, cancelOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newSweepHarness(t, pushYAML("30s", ""))
			clk := eng.clk.(*clock.Fake)
			if ok, err := eng.RecordPush(t.Context(), "beat", tc.primeOK, nil, clk.Now()); err != nil || !ok {
				t.Fatalf("prime RecordPush = (%v, %v), want (true, nil)", ok, err)
			}
			m := eng.monitors["beat"]
			eng.mu.Lock()
			m.latencyMS = 42
			m.errText = "prior error"
			beforeState := m.ms.State
			beforeObserved := m.observed
			beforeMono := m.observedMono
			beforeClass := m.lastClass
			beforeLastAt := m.lastAt
			beforeLatency := m.latencyMS
			beforeErr := m.errText
			eng.mu.Unlock()
			if beforeState != tc.wantState {
				t.Fatalf("primed state = %s, want %s", beforeState, tc.wantState)
			}

			clk.Advance(10 * time.Second)
			_, events, unsub := eng.bus.Subscribe()
			t.Cleanup(unsub)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			eng.beforeApplyTransition = cancel
			accepted, err := eng.RecordPush(ctx, "beat", tc.cancelOK, nil, clk.Now())
			if accepted || !errors.Is(err, context.Canceled) {
				t.Errorf("cancelled push = (%v, %v), want (false, context.Canceled)", accepted, err)
			}
			if got := lastPushResult(t, eng.st, "beat").ok; got != tc.cancelOK {
				t.Errorf("recorded result ok = %t, want %t", got, tc.cancelOK)
			}
			eng.mu.Lock()
			gotState := m.ms.State
			gotObserved := m.observed
			gotMono := m.observedMono
			gotClass := m.lastClass
			gotLastAt := m.lastAt
			gotLatency := m.latencyMS
			gotErr := m.errText
			eng.mu.Unlock()
			if gotState != beforeState || gotObserved != beforeObserved || gotMono != beforeMono ||
				gotClass != beforeClass || !gotLastAt.Equal(beforeLastAt) ||
				gotLatency != beforeLatency || gotErr != beforeErr {
				t.Errorf("cancelled push mutated monitor state: got (state=%s observed=%t mono=%v class=%q lastAt=%s latency=%d err=%q), want (state=%s observed=%t mono=%v class=%q lastAt=%s latency=%d err=%q)",
					gotState, gotObserved, gotMono, gotClass, gotLastAt, gotLatency, gotErr,
					beforeState, beforeObserved, beforeMono, beforeClass, beforeLastAt, beforeLatency, beforeErr)
			}
			if rows := transitionsOf(t, eng.st, model.KindMonitor, "beat"); len(rows) != 1 || rows[0].to != string(tc.wantState) {
				t.Errorf("transitions after cancelled push = %+v, want only the priming %s transition", rows, tc.wantState)
			}
			assertNoEvent(t, events)
		})
	}
}

// TestPushHeartbeatRateLimit covers the §10.1 admission cap: a fresh monitor
// accepts its ten-token burst, the next heartbeat is refused with
// ErrPushRateLimited and changes nothing, and one interval later the bucket has
// refilled exactly two tokens. The fixture's interval is 5s (pushYAML's
// defaults), so the refill is two reports per interval.
func TestPushHeartbeatRateLimit(t *testing.T) {
	eng := newSweepHarness(t, pushYAML("30s", ""))
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	for i := 0; i < pushBurst; i++ {
		accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now())
		if err != nil || !accepted {
			t.Fatalf("RecordPush #%d = %v, %v, want true, nil", i+1, accepted, err)
		}
	}
	if got := queryInt(t, eng.st, `SELECT COUNT(*) FROM results`); got != pushBurst {
		t.Fatalf("results after the burst = %d, want %d", got, pushBurst)
	}

	// Snapshot everything a refused report must leave untouched.
	eng.mu.Lock()
	m := eng.monitors["beat"]
	beforeState, beforeObserved, beforeLastAt := m.ms.State, m.observed, m.lastAt
	eng.mu.Unlock()
	beforeResults := queryInt(t, eng.st, `SELECT COUNT(*) FROM results`)
	beforeTransitions := len(transitionsOf(t, eng.st, model.KindMonitor, "beat"))
	beforeIntervals := len(intervalsOf(t, eng.st, model.KindMonitor, "beat"))

	// Step the clock a little so the refusal is distinguishable from the burst
	// it followed. One millisecond is far below a token (the interval is 5s),
	// so the report is still over the cap.
	clk.Advance(time.Millisecond)
	accepted, err := eng.RecordPush(ctx, "beat", false, nil, clk.Now())
	if accepted || !errors.Is(err, ErrPushRateLimited) {
		t.Fatalf("RecordPush #%d = %v, %v, want false, ErrPushRateLimited", pushBurst+1, accepted, err)
	}
	eng.mu.Lock()
	state, observed, lastAt := m.ms.State, m.observed, m.lastAt
	eng.mu.Unlock()
	if state != beforeState || observed != beforeObserved || !lastAt.Equal(beforeLastAt) {
		t.Errorf("refused heartbeat moved monitor bookkeeping: state %s→%s observed %v→%v lastAt %s→%s",
			beforeState, state, beforeObserved, observed, beforeLastAt, lastAt)
	}
	if got := queryInt(t, eng.st, `SELECT COUNT(*) FROM results`); got != beforeResults {
		t.Errorf("results after a refused heartbeat = %d, want %d", got, beforeResults)
	}
	if got := len(transitionsOf(t, eng.st, model.KindMonitor, "beat")); got != beforeTransitions {
		t.Errorf("transitions after a refused heartbeat = %d, want %d", got, beforeTransitions)
	}
	if got := len(intervalsOf(t, eng.st, model.KindMonitor, "beat")); got != beforeIntervals {
		t.Errorf("state intervals after a refused heartbeat = %d, want %d", got, beforeIntervals)
	}

	// One interval of monotonic time refills exactly two tokens.
	clk.Advance(5 * time.Second)
	for i := 0; i < pushRefillPerInterval; i++ {
		accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now())
		if err != nil || !accepted {
			t.Fatalf("RecordPush after refill #%d = %v, %v, want true, nil", i+1, accepted, err)
		}
	}
	if accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now()); accepted || !errors.Is(err, ErrPushRateLimited) {
		t.Errorf("RecordPush beyond the refill = %v, %v, want false, ErrPushRateLimited", accepted, err)
	}
	if got, want := queryInt(t, eng.st, `SELECT COUNT(*) FROM results`), pushBurst+pushRefillPerInterval; got != want {
		t.Errorf("results after the refill = %d, want %d", got, want)
	}
}

// TestReconfigureRefillsPushBucket covers the reload half of §10.1 admission:
// an applied reload refills the bucket even when it reuses and mutates the same
// *config.Monitor pointer. Pointer identity could not detect that case, so
// rebuildRuns resets the bucket explicitly.
func TestReconfigureRefillsPushBucket(t *testing.T) {
	eng := newSweepHarness(t, pushYAML("30s", ""))
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	for i := 0; i < pushBurst; i++ {
		if accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now()); err != nil || !accepted {
			t.Fatalf("RecordPush #%d = %v, %v, want true, nil", i+1, accepted, err)
		}
	}
	if accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now()); accepted || !errors.Is(err, ErrPushRateLimited) {
		t.Fatalf("RecordPush beyond the burst = %v, %v, want false, ErrPushRateLimited", accepted, err)
	}

	// Presentation-only reload: the shallow copy reuses the monitor pointer and
	// only the probe name differs, so Reconfigure applies and rebuilds the runs
	// without bumping the generation.
	next := *eng.cfg
	next.Risu.Name += "-reloaded"
	if next.Monitors[0] != eng.cfg.Monitors[0] {
		t.Fatal("test setup: the shallow copy did not reuse the monitor pointer")
	}
	applied, err := eng.Reconfigure(ctx, &next)
	if err != nil || !applied {
		t.Fatalf("Reconfigure = %v, %v, want true, nil", applied, err)
	}

	for i := 0; i < pushBurst; i++ {
		if accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now()); err != nil || !accepted {
			t.Fatalf("RecordPush after reload #%d = %v, %v, want true, nil", i+1, accepted, err)
		}
	}
}
