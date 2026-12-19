package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// phase10YAML is the slow-check fixture: one HTTP monitor with staleness
// enabled and an ALL group over it, so a check that completes after the
// staleness pass exercises both resource kinds.
func phase10YAML(url string) string {
	return fmt.Sprintf(`
risu:
  name: engine-test

defaults:
  interval: 10s
  timeout: 5s
  max_age: 30s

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
`, url)
}

// TestSlowCheckAfterStalenessKeepsHistoryMonotonic covers D10.3 (#3).
//
// A check that started at base+10s completes after the staleness pass already
// committed UNKNOWN at base+31s; its completion then wants to commit UP at
// base+10s, which is before the interval that is already open. The transition is
// clamped to the open interval's start while the result row keeps the execution
// time, so the durable log is non-decreasing and no interval ends before it
// starts.
//
// The two observations are applied directly and the engine is never Run: the
// ordering here is the repro's ordering, not a scheduling race. runCheck is the
// only piece simulated, and applyOutcome is the path a completed check reaches.
func TestSlowCheckAfterStalenessKeepsHistoryMonotonic(t *testing.T) {
	eng := newSweepHarness(t, phase10YAML("http://127.0.0.1:1/health"))
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	// The check at base succeeds: the monitor and its group resolve UP.
	web := eng.monitors["web"]
	if _, err := eng.applyOutcome(ctx, web, web.cfg, base, check.Outcome{
		OK: true, Class: model.ResultOK, Latency: time.Millisecond,
	}); err != nil {
		t.Fatalf("first outcome: %v", err)
	}
	if got := eng.monitors["web"].ms.State; got != model.StateUp {
		t.Fatalf("monitor state after the first outcome = %s, want UP", got)
	}
	if got := eng.groups["edge"].state; got != model.StateUp {
		t.Fatalf("group state after the first outcome = %s, want UP", got)
	}

	// The observation ages past max_age while the slow check is in flight: the
	// staleness pass commits UP → UNKNOWN at base+31s.
	clk.Advance(31 * time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("sweep = %d, want 1 (the expired observation)", n)
	}
	if got := eng.monitors["web"].ms.State; got != model.StateUnknown {
		t.Fatalf("monitor state after the sweep = %s, want UNKNOWN", got)
	}
	if got := eng.groups["edge"].state; got != model.StateUnknown {
		t.Fatalf("group state after the sweep = %s, want UNKNOWN", got)
	}

	// The slow check completes with the execution time it was admitted at,
	// base+10s, which is before the UNKNOWN transition.
	slowAt := base.Add(interval)
	if _, err := eng.applyOutcome(ctx, web, web.cfg, slowAt, check.Outcome{
		OK: true, Class: model.ResultOK, Latency: time.Millisecond,
	}); err != nil {
		t.Fatalf("slow outcome: %v", err)
	}
	if got := eng.monitors["web"].ms.State; got != model.StateUp {
		t.Fatalf("monitor state after the slow outcome = %s, want UP", got)
	}
	if got := eng.groups["edge"].state; got != model.StateUp {
		t.Fatalf("group state after the slow outcome = %s, want UP", got)
	}

	// The result row keeps the execution time; only the transition is clamped.
	wantKept := store.FormatTime(slowAt)
	times := resultTimes(t, eng.st, "web")
	if len(times) != 2 || times[0] != store.FormatTime(base) || times[1] != wantKept {
		t.Errorf("result times = %v, want [%s %s] (a result keeps its execution time)",
			times, store.FormatTime(base), wantKept)
	}

	monitorRows := assertMonotonicTimeline(t, eng.st, model.KindMonitor, "web")
	if len(monitorRows) != 3 {
		t.Fatalf("monitor transitions = %d, want 3 (UP, UNKNOWN, UP): %+v", len(monitorRows), monitorRows)
	}
	if monitorRows[1].to != string(model.StateUnknown) || monitorRows[2].to != string(model.StateUp) {
		t.Fatalf("monitor transitions = %+v, want UP, UNKNOWN, UP", monitorRows)
	}
	// The UNKNOWN is dated at the sweep's wall time and the late UP is clamped
	// to that same open interval start.
	if want := store.FormatTime(base.Add(31 * time.Second)); monitorRows[1].at != want {
		t.Errorf("staleness transition at = %s, want %s", monitorRows[1].at, want)
	}
	if monitorRows[2].at != monitorRows[1].at {
		t.Errorf("the late transition at = %s, want the open interval's start %s",
			monitorRows[2].at, monitorRows[1].at)
	}

	groupRows := assertMonotonicTimeline(t, eng.st, model.KindGroup, "edge")
	if len(groupRows) != 3 {
		t.Fatalf("group transitions = %d, want 3 (UP, UNKNOWN, UP): %+v", len(groupRows), groupRows)
	}
	if groupRows[2].at != groupRows[1].at {
		t.Errorf("the late group transition at = %s, want the open interval's start %s",
			groupRows[2].at, groupRows[1].at)
	}
}

// TestGroupTransitionIsClampedToItsIntervalStart covers the group half of
// D10.3: a group whose open interval started later than the observation that
// moves it must take the interval start as its transition time, never an earlier
// instant that would close the interval before it opened.
func TestGroupTransitionIsClampedToItsIntervalStart(t *testing.T) {
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	monitorStart := base.Add(-10 * time.Minute)
	groupStart := base.Add(-1 * time.Minute)
	for _, seed := range []struct {
		kind model.ResourceKind
		id   string
		at   time.Time
	}{
		{model.KindMonitor, "web", monitorStart},
		{model.KindGroup, "edge", groupStart},
	} {
		if _, err := db.ApplyTransition(ctx, model.Transition{
			ResourceKind: seed.kind, ResourceID: seed.id,
			ToState: model.StateUp, At: seed.at, ConfigGeneration: 1, Cause: model.CauseCheck,
		}); err != nil {
			t.Fatalf("seed %s %s: %v", seed.kind, seed.id, err)
		}
	}

	cfg := writeConfig(t, phase10YAML("http://127.0.0.1:1/health"))
	cfg.Monitors[0].MaxAge = 0
	eng, err := New(cfg, db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := eng.groups["edge"]; got.state != model.StateUp || !got.intervalStart.Equal(groupStart) {
		t.Fatalf("restored group state/interval = %s/%s, want UP/%s", got.state, got.intervalStart, groupStart)
	}

	// A check that started before the group's last transition: the monitor
	// moves at base-5m (after its own interval start), so the group must move
	// too — but at the group's interval start, not before it.
	at := base.Add(-5 * time.Minute)
	if _, err := eng.applyOutcome(ctx, eng.monitors["web"], eng.monitors["web"].cfg, at, check.Outcome{
		OK: false, Class: model.ResultAssertionFailed, Latency: time.Millisecond, Err: "boom",
	}); err != nil {
		t.Fatalf("applyOutcome: %v", err)
	}

	monitorRows := transitionsOf(t, db, model.KindMonitor, "web")
	last := monitorRows[len(monitorRows)-1]
	if last.to != string(model.StateDown) {
		t.Fatalf("monitor transition = %+v, want DOWN", last)
	}
	if got, _ := store.ParseTime(last.at); !got.Equal(at) {
		t.Errorf("monitor transition at = %s, want its execution time %s (it is after the interval start)",
			got, at)
	}

	groupRows := assertMonotonicTimeline(t, db, model.KindGroup, "edge")
	if len(groupRows) != 2 {
		t.Fatalf("group transitions = %d, want 2 (seed UP, clamped DOWN): %+v", len(groupRows), groupRows)
	}
	lastGroup := groupRows[1]
	if lastGroup.to != string(model.StateDown) {
		t.Fatalf("group transition = %+v, want DOWN", lastGroup)
	}
	if got, _ := store.ParseTime(lastGroup.at); !got.Equal(groupStart) {
		t.Errorf("group transition at = %s, want the open interval's start %s", got, groupStart)
	}
}

// phase10PushGroupYAML is a push monitor with a deadline in an ALL group, so one
// expired heartbeat moves both a monitor and a group.
const phase10PushGroupYAML = `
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
      token: ` + pushToken + `

groups:
  - id: edge
    policy: all
    members: [beat]
`

// TestFailedGroupTransitionIsRetriedByTheNextSweep covers D10.5 (#5): a group
// transition whose write failed during an expiry is remembered and retried by
// the next staleness sweep. Nothing else happens between the two sweeps — in
// particular no child check — so the sweep's retry is the only thing that can
// converge the parent.
func TestFailedGroupTransitionIsRetriedByTheNextSweep(t *testing.T) {
	eng := newSweepHarness(t, phase10PushGroupYAML)
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	// One heartbeat resolves the monitor and the group UP at base.
	if _, err := eng.applyOutcome(ctx, eng.monitors["beat"], eng.monitors["beat"].cfg, base, check.Outcome{
		OK: true, Class: model.ResultOK, Latency: time.Millisecond,
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if got := eng.groups["edge"].state; got != model.StateUp {
		t.Fatalf("group state after the heartbeat = %s, want UP", got)
	}

	boom := errors.New("boom")
	apply := eng.applyTransition
	var groupAttempts atomic.Int64
	eng.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
		if tr.ResourceKind == model.KindGroup && groupAttempts.Add(1) == 1 {
			return 0, boom
		}
		return apply(ctx, tr, work)
	}

	// The deadline passes. The monitor's DOWN commits; the group's write fails
	// and no child check will follow to retry it.
	clk.Advance(31 * time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("first sweep = %d, want the expired heartbeat (1)", n)
	}
	if got := eng.monitors["beat"].ms.State; got != model.StateDown {
		t.Fatalf("monitor state after expiry = %s, want DOWN", got)
	}
	if got := eng.groups["edge"].state; got != model.StateUp {
		t.Fatalf("group state after the failed write = %s, want the previous UP", got)
	}
	if cause, ok := eng.pendingGroups["edge"]; !ok || cause != model.CauseDeadline {
		t.Fatalf("pendingGroups = %v, want edge recorded with cause deadline", eng.pendingGroups)
	}
	if rows := transitionsOf(t, eng.st, model.KindGroup, "edge"); len(rows) != 1 {
		t.Fatalf("group transitions after the failed write = %d, want 1 (the heartbeat's UP): %+v", len(rows), rows)
	}

	// The next sweep must retry the recorded group without any check.
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("second sweep = %d, want 0: no monitor expired again", n)
	}
	if got := eng.groups["edge"].state; got != model.StateDown {
		t.Fatalf("group state after the retry = %s, want DOWN", got)
	}
	if len(eng.pendingGroups) != 0 {
		t.Errorf("pendingGroups after the retry = %v, want empty", eng.pendingGroups)
	}
	rows := transitionsOf(t, eng.st, model.KindGroup, "edge")
	if len(rows) != 2 {
		t.Fatalf("group transitions after the retry = %d, want 2: %+v", len(rows), rows)
	}
	last := rows[1]
	if last.from.String != string(model.StateUp) || last.to != string(model.StateDown) ||
		last.cause != string(model.CauseDeadline) {
		t.Errorf("retried group transition = %+v, want UP → DOWN cause deadline", last)
	}
}

// phase10BootYAML is the boot fixture for D10.6: staleness disabled so the
// restored state survives boot aging, and a failure threshold high enough that
// the restored counter is visible.
func phase10BootYAML(url, thresholds string) string {
	return fmt.Sprintf(`
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s
  max_age: 0

monitors:
  - id: web
    name: web
    type: http
    url: %s
    allow_private: true
%s
`, url, thresholds)
}

// TestBootSemanticChangeResetsCounters covers D10.6 (#6): the persisted open
// interval was opened under generation 1, but the configuration changed while
// the process was stopped, so boot resolves generation 2. The old URL's failure
// streak is not evidence about the new configuration: the state is kept and the
// counters start at zero.
func TestBootSemanticChangeResetsCounters(t *testing.T) {
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	// The store remembers generation 1 under a different semantic fingerprint.
	if err := db.SetConfigState(ctx, 1, "fingerprint-of-the-old-configuration"); err != nil {
		t.Fatalf("seed config state: %v", err)
	}
	if _, err := db.ApplyTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor, ResourceID: "web",
		ToState: model.StateUp, At: base.Add(-10 * time.Minute), ConfigGeneration: 1, Cause: model.CauseCheck,
	}); err != nil {
		t.Fatalf("seed transition: %v", err)
	}
	for _, offset := range []time.Duration{-50 * time.Second, -40 * time.Second} {
		if err := db.RecordCheck(ctx, store.CheckResult{
			MonitorID: "web", At: base.Add(offset), Class: model.ResultAssertionFailed,
			ConfigGeneration: 1,
		}); err != nil {
			t.Fatalf("seed result: %v", err)
		}
	}

	eng, err := New(writeConfig(t, phase10BootYAML("http://127.0.0.1:1/health-v2", "")),
		db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if eng.configGeneration != 2 {
		t.Fatalf("config generation = %d, want 2: the fingerprint changed while stopped", eng.configGeneration)
	}
	got := eng.monitors["web"].ms
	if got.State != model.StateUp {
		t.Errorf("restored state = %q, want the persisted UP", got.State)
	}
	if got.ConsecutiveFail != 0 {
		t.Errorf("restored ConsecutiveFail = %d, want 0: a semantic change is a counter reset", got.ConsecutiveFail)
	}
}

// TestBootCountersIgnoreResultsBeforeIntervalStart covers the other half of
// D10.6: same generation, so the counters are re-derived — but only from the
// results observed at or after the open interval's start. A result from the
// previous interval is not evidence about this one, while the boundary
// observation itself is.
func TestBootCountersIgnoreResultsBeforeIntervalStart(t *testing.T) {
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	cfg := writeConfig(t, phase10BootYAML("http://127.0.0.1:1/health", "    failure_threshold: 10"))
	start := base.Add(-5 * time.Minute)
	// The generation boundary predates the interval, so the only filter here is
	// the interval start (D11.2).
	if err := db.SetConfigStateStarted(ctx, 1, cfg.Fingerprint(), start, 0); err != nil {
		t.Fatalf("seed config state: %v", err)
	}

	if _, err := db.ApplyTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor, ResourceID: "web",
		ToState: model.StateUp, At: start, ConfigGeneration: 1, Cause: model.CauseCheck,
	}); err != nil {
		t.Fatalf("seed transition: %v", err)
	}
	for _, offset := range []time.Duration{-time.Minute, -30 * time.Second, 0, 4 * time.Minute} {
		if err := db.RecordCheck(ctx, store.CheckResult{
			MonitorID: "web", At: start.Add(offset), Class: model.ResultAssertionFailed,
			ConfigGeneration: 1,
		}); err != nil {
			t.Fatalf("seed result: %v", err)
		}
	}

	eng, err := New(cfg, db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if eng.configGeneration != 1 {
		t.Fatalf("config generation = %d, want 1: the fingerprint is unchanged", eng.configGeneration)
	}
	got := eng.monitors["web"].ms
	if got.State != model.StateUp {
		t.Errorf("restored state = %q, want UP", got.State)
	}
	// Two of the four seeded failures are at/after start (offsets 0 and +4m);
	// the two older ones belong to the previous interval.
	if got.ConsecutiveFail != 2 {
		t.Errorf("restored ConsecutiveFail = %d, want 2 (results before interval start are not counted)", got.ConsecutiveFail)
	}
}

// TestRestartKeepsFailuresRecordedAfterReload covers D11.2: a semantic reload
// bumps the generation and stamps its start, but the open interval is older.
// The failure recorded after the reload is valid evidence for the new
// configuration, so a restart must count it again — the old generation's
// results, by contrast, stay excluded.
func TestRestartKeepsFailuresRecordedAfterReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	// Generation 1 was produced by a different configuration, ten minutes ago.
	// The monitor's open UP interval started with it. Its watermark is 0 because
	// no result existed yet; boot replaces both halves with the gen-2 boundary.
	if err := db1.SetConfigStateStarted(ctx, 1, "fingerprint-of-the-old-configuration",
		base.Add(-10*time.Minute), 0); err != nil {
		t.Fatalf("seed config state: %v", err)
	}
	if _, err := db1.ApplyTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor, ResourceID: "web",
		ToState: model.StateUp, At: base.Add(-10 * time.Minute), ConfigGeneration: 1, Cause: model.CauseCheck,
	}); err != nil {
		t.Fatalf("seed transition: %v", err)
	}
	for _, offset := range []time.Duration{-50 * time.Second, -40 * time.Second} {
		if err := db1.RecordCheck(ctx, store.CheckResult{
			MonitorID: "web", At: base.Add(offset), Class: model.ResultAssertionFailed,
			ConfigGeneration: 1,
		}); err != nil {
			t.Fatalf("seed old-generation result: %v", err)
		}
	}

	// Boot under the new configuration bumps to generation 2 and stamps its
	// start at this boot. The two old-generation failures are before that
	// boundary, so they must not establish a counter.
	cfg := writeConfig(t, phase10BootYAML("http://127.0.0.1:1/health-v2", "    failure_threshold: 2"))
	eng1, err := New(cfg, db1, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if eng1.configGeneration != 2 {
		t.Fatalf("config generation = %d, want 2: the fingerprint changed while stopped", eng1.configGeneration)
	}
	if got := eng1.monitors["web"].ms.ConsecutiveFail; got != 0 {
		t.Fatalf("restored ConsecutiveFail = %d, want 0: old-generation results are excluded", got)
	}

	// One failure after the boundary: still below the threshold, so the monitor
	// stays UP with the counter at one. Its result row is what a restart
	// re-derives from.
	if _, err := eng1.applyOutcome(ctx, eng1.monitors["web"], eng1.monitors["web"].cfg, base.Add(time.Second), check.Outcome{
		OK: false, Class: model.ResultAssertionFailed, Latency: time.Millisecond, Err: "boom",
	}); err != nil {
		t.Fatalf("applyOutcome: %v", err)
	}
	if got := eng1.monitors["web"].ms; got.State != model.StateUp || got.ConsecutiveFail != 1 {
		t.Fatalf("state after one failure = %+v, want UP with ConsecutiveFail 1", got)
	}

	// Restart under the same configuration: no bump, and the boundary survives.
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}
	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	eng2, err := New(cfg, db2, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}
	if eng2.configGeneration != 2 {
		t.Fatalf("config generation after restart = %d, want 2", eng2.configGeneration)
	}
	got := eng2.monitors["web"].ms
	if got.State != model.StateUp {
		t.Fatalf("restored state = %q, want UP", got.State)
	}
	if got.ConsecutiveFail != 1 {
		t.Fatalf("restored ConsecutiveFail = %d, want 1: the failure recorded after the reload survives", got.ConsecutiveFail)
	}

	// The second failure reaches the threshold and moves the monitor DOWN.
	if _, err := eng2.applyOutcome(ctx, eng2.monitors["web"], eng2.monitors["web"].cfg, base.Add(2*time.Second), check.Outcome{
		OK: false, Class: model.ResultAssertionFailed, Latency: time.Millisecond, Err: "boom",
	}); err != nil {
		t.Fatalf("second failure: %v", err)
	}
	if got := eng2.monitors["web"].ms.State; got != model.StateDown {
		t.Fatalf("state after the second failure = %s, want DOWN", got)
	}
	rows := transitionsOf(t, db2, model.KindMonitor, "web")
	last := rows[len(rows)-1]
	if len(rows) != 2 || last.from.String != string(model.StateUp) || last.to != string(model.StateDown) {
		t.Errorf("transitions = %+v, want the seeded UP then UP → DOWN", rows)
	}
}

// TestRestartKeepsFailureRecordedAfterSemanticReload is the runtime half of
// D11.2 and the original repro: reload the URL (a semantic generation bump),
// record one failure against threshold 2, restart — the failure is still valid
// evidence for the new configuration and must survive, while the results
// recorded under the previous generation stay excluded.
func TestRestartKeepsFailureRecordedAfterSemanticReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg1 := writeConfig(t, phase10BootYAML("http://127.0.0.1:1/health", "    failure_threshold: 2"))
	eng1, err := New(cfg1, db1, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := eng1.applyOutcome(ctx, eng1.monitors["web"], eng1.monitors["web"].cfg, base, check.Outcome{
		OK: true, Class: model.ResultOK, Latency: time.Millisecond,
	}); err != nil {
		t.Fatalf("initial success: %v", err)
	}
	if got := eng1.monitors["web"].ms.State; got != model.StateUp {
		t.Fatalf("state after the success = %s, want UP", got)
	}

	// Two failures belong to the configuration about to be replaced. They are
	// result rows only — this test is about what a restart re-derives, not about
	// what the old process had adopted.
	for _, offset := range []time.Duration{time.Second, 2 * time.Second} {
		if err := db1.RecordCheck(ctx, store.CheckResult{
			MonitorID: "web", At: base.Add(offset), Class: model.ResultAssertionFailed,
			ConfigGeneration: 1,
		}); err != nil {
			t.Fatalf("record old-generation failure: %v", err)
		}
	}

	// A semantic reload at base+10s bumps the generation and stamps its start.
	clk.Advance(10 * time.Second)
	cfg2 := writeConfig(t, phase10BootYAML("http://127.0.0.1:1/health-v2", "    failure_threshold: 2"))
	applied, err := eng1.Reconfigure(ctx, cfg2)
	if err != nil || !applied {
		t.Fatalf("Reconfigure = (%t, %v), want applied", applied, err)
	}
	if eng1.configGeneration != 2 {
		t.Fatalf("config generation after the reload = %d, want 2", eng1.configGeneration)
	}

	// One failure recorded after the reload: still below the threshold.
	if _, err := eng1.applyOutcome(ctx, eng1.monitors["web"], eng1.monitors["web"].cfg, base.Add(11*time.Second), check.Outcome{
		OK: false, Class: model.ResultAssertionFailed, Latency: time.Millisecond, Err: "boom",
	}); err != nil {
		t.Fatalf("post-reload failure: %v", err)
	}
	if got := eng1.monitors["web"].ms.ConsecutiveFail; got != 1 {
		t.Fatalf("ConsecutiveFail after the reload = %d, want 1", got)
	}

	// Restart under the same configuration: the reload's boundary survives.
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}
	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	eng2, err := New(cfg2, db2, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}
	got := eng2.monitors["web"].ms
	if got.State != model.StateUp {
		t.Fatalf("restored state = %q, want UP", got.State)
	}
	if got.ConsecutiveFail != 1 {
		t.Fatalf("restored ConsecutiveFail = %d, want 1: the post-reload failure survives and the pre-reload ones do not", got.ConsecutiveFail)
	}

	// The next failure moves the monitor DOWN, so the restored counter is
	// load-bearing rather than merely displayed.
	if _, err := eng2.applyOutcome(ctx, eng2.monitors["web"], eng2.monitors["web"].cfg, base.Add(12*time.Second), check.Outcome{
		OK: false, Class: model.ResultAssertionFailed, Latency: time.Millisecond, Err: "boom",
	}); err != nil {
		t.Fatalf("second post-reload failure: %v", err)
	}
	if got := eng2.monitors["web"].ms.State; got != model.StateDown {
		t.Errorf("state after the second post-reload failure = %s, want DOWN", got)
	}
}

// TestReloadWatermarkExcludesSameSecondResult covers the second half of D11.2:
// results.at has second precision, so a failure recorded just before a reload
// compares equal to the new boundary's timestamp. The generation's result-id
// watermark is what proves the row belongs to the previous configuration.
func TestReloadWatermarkExcludesSameSecondResult(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg1 := writeConfig(t, phase10BootYAML("http://127.0.0.1:1/health", "    failure_threshold: 2"))
	eng1, err := New(cfg1, db1, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// The UP interval opens at base (the first result row).
	if _, err := eng1.applyOutcome(ctx, eng1.monitors["web"], eng1.monitors["web"].cfg, base, check.Outcome{
		OK: true, Class: model.ResultOK, Latency: time.Millisecond,
	}); err != nil {
		t.Fatalf("initial success: %v", err)
	}

	// A failure observed just before the reload, in the same wall second. The
	// result row is all that check leaves behind.
	if err := db1.RecordCheck(ctx, store.CheckResult{
		MonitorID: "web", At: base, Class: model.ResultAssertionFailed,
		ConfigGeneration: 1,
	}); err != nil {
		t.Fatalf("record pre-reload failure: %v", err)
	}
	watermark, err := db1.MaxResultID(ctx)
	if err != nil {
		t.Fatalf("MaxResultID: %v", err)
	}

	// The reload happens in the same second: the timestamp boundary equals the
	// old failure's at, so only the watermark can separate them.
	cfg2 := writeConfig(t, phase10BootYAML("http://127.0.0.1:1/health-v2", "    failure_threshold: 2"))
	applied, err := eng1.Reconfigure(ctx, cfg2)
	if err != nil || !applied {
		t.Fatalf("Reconfigure = (%t, %v), want applied", applied, err)
	}
	if got := eng1.generationResultID; got != watermark {
		t.Fatalf("generation result watermark = %d, want %d (the pre-reload row)", got, watermark)
	}

	// Restart at the same second: the pre-reload failure is not evidence for the
	// new configuration, even though its timestamp equals the boundary.
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}
	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	eng2, err := New(cfg2, db2, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}
	got := eng2.monitors["web"].ms
	if got.State != model.StateUp {
		t.Fatalf("restored state = %q, want UP", got.State)
	}
	if got.ConsecutiveFail != 0 {
		t.Fatalf("restored ConsecutiveFail = %d, want 0: the same-second pre-reload failure is excluded by the watermark", got.ConsecutiveFail)
	}

	// A failure recorded after the reload, still in the same second, has a
	// greater id and is valid evidence.
	if _, err := eng2.applyOutcome(ctx, eng2.monitors["web"], eng2.monitors["web"].cfg, base, check.Outcome{
		OK: false, Class: model.ResultAssertionFailed, Latency: time.Millisecond, Err: "boom",
	}); err != nil {
		t.Fatalf("post-reload failure: %v", err)
	}
	if got := eng2.monitors["web"].ms.ConsecutiveFail; got != 1 {
		t.Fatalf("ConsecutiveFail after the post-reload failure = %d, want 1", got)
	}

	// Restart once more: only the post-reload row survives the boundary.
	if err := db2.Close(); err != nil {
		t.Fatalf("close second store: %v", err)
	}
	db3, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store again: %v", err)
	}
	t.Cleanup(func() { _ = db3.Close() })
	eng3, err := New(cfg2, db3, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New after second restart: %v", err)
	}
	if got := eng3.monitors["web"].ms; got.State != model.StateUp || got.ConsecutiveFail != 1 {
		t.Errorf("restored state after the second restart = %+v, want UP with ConsecutiveFail 1", got)
	}
}

// phase10RetryGroupsYAML has two independent groups over two unobserved
// monitors, so a retry set can hold two entries with distinct causes while the
// ordinary staleness scan has nothing to expire.
const phase10RetryGroupsYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s
  max_age: 0

monitors:
  - id: a
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: b
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true

groups:
  - id: ga
    policy: all
    members: [a]
  - id: gb
    policy: all
    members: [b]
`

// TestPendingGroupRetryStopsOnCancellation covers the shutdown edge of D10.5: a
// cancellation that lands inside the retry loop (a group write returning
// context.Canceled) must stop before the next entry, must not attempt its write,
// and must leave it pending — with its cause — for the next sweep.
func TestPendingGroupRetryStopsOnCancellation(t *testing.T) {
	eng := newSweepHarness(t, phase10RetryGroupsYAML)
	clk := eng.clk.(*clock.Fake)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Both groups are made to differ from their evaluation (the children are
	// unobserved, so both evaluate UNKNOWN) and both are pending with distinct
	// causes, so the retry visits two entries.
	eng.mu.Lock()
	eng.groups["ga"].state = model.StateUp
	eng.groups["gb"].state = model.StateUp
	eng.pendingGroups = map[string]model.Cause{
		"ga": model.CauseStaleness,
		"gb": model.CauseDeadline,
	}
	eng.mu.Unlock()

	apply := eng.applyTransition
	var attempts atomic.Int64
	attempted := ""
	eng.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
		if tr.ResourceKind == model.KindGroup && attempts.Add(1) == 1 {
			// The first retried write is in flight when shutdown lands.
			attempted = tr.ResourceID
			cancel()
		}
		return apply(ctx, tr, work)
	}

	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("sweep = %d, want 0: no monitor is stale", n)
	}

	if attempts.Load() != 1 {
		t.Fatalf("group transition attempts = %d, want 1: cancellation must stop before the second entry",
			attempts.Load())
	}
	other, cause := "gb", model.CauseDeadline
	if attempted == "gb" {
		other, cause = "ga", model.CauseStaleness
	}
	if got, ok := eng.pendingGroups[other]; !ok || got != cause {
		t.Errorf("pendingGroups = %v, want the unprocessed %s preserved with cause %s",
			eng.pendingGroups, other, cause)
	}
	if rows := transitionsOf(t, eng.st, model.KindGroup, other); len(rows) != 0 {
		t.Errorf("group %s transitions = %d, want 0: no write may be attempted after cancellation",
			other, len(rows))
	}
	if got := eng.groups[other].state; got != model.StateUp {
		t.Errorf("group %s state = %s, want its previous UP", other, got)
	}
}

// TestFailedGroupEvaluationPersistsAndClearsOnRetry covers the durable half of
// D11.3: a group transition whose write fails is recorded in the store as well
// as in memory, and a successful retry clears both copies. Nothing restarts
// here — the row is only ever a restart guarantee.
func TestFailedGroupEvaluationPersistsAndClearsOnRetry(t *testing.T) {
	eng := newSweepHarness(t, phase10PushGroupYAML)
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	if _, err := eng.applyOutcome(ctx, eng.monitors["beat"], eng.monitors["beat"].cfg, base, check.Outcome{
		OK: true, Class: model.ResultOK, Latency: time.Millisecond,
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	if got := eng.groups["edge"].state; got != model.StateUp {
		t.Fatalf("group state after the heartbeat = %s, want UP", got)
	}

	boom := errors.New("boom")
	apply := eng.applyTransition
	eng.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
		if tr.ResourceKind == model.KindGroup {
			return 0, boom
		}
		return apply(ctx, tr, work)
	}

	clk.Advance(31 * time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("first sweep = %d, want the expired heartbeat (1)", n)
	}
	if cause, ok := eng.pendingGroups["edge"]; !ok || cause != model.CauseDeadline {
		t.Fatalf("pendingGroups = %v, want edge recorded with cause deadline", eng.pendingGroups)
	}
	pending, err := eng.st.PendingGroups(ctx)
	if err != nil {
		t.Fatalf("PendingGroups: %v", err)
	}
	if !reflect.DeepEqual(pending, map[string]model.Cause{"edge": model.CauseDeadline}) {
		t.Fatalf("stored pending groups = %v, want edge/deadline", pending)
	}

	// The retry commits the transition; both the memory map and the durable row
	// clear, so a later restart has no repair left to make.
	eng.applyTransition = apply
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("second sweep = %d, want 0: no monitor expired again", n)
	}
	if got := eng.groups["edge"].state; got != model.StateDown {
		t.Fatalf("group state after the retry = %s, want DOWN", got)
	}
	if len(eng.pendingGroups) != 0 {
		t.Errorf("pendingGroups after the retry = %v, want empty", eng.pendingGroups)
	}
	if pending, err := eng.st.PendingGroups(ctx); err != nil || len(pending) != 0 {
		t.Errorf("stored pending groups after the retry = (%v, %v), want empty", pending, err)
	}
}

func TestBootRetriesFirstGroupTransition(t *testing.T) {
	eng := newSweepHarness(t, phase10PushGroupYAML+`
  - id: region
    policy: all
    members: [edge]
`)
	apply := eng.applyTransition
	eng.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
		if tr.ResourceID == "edge" {
			return 0, errors.New("first group write failed")
		}
		return apply(ctx, tr, work)
	}
	ctx := t.Context()
	if ok, err := eng.RecordPush(ctx, "beat", false, nil, base); !ok || err != nil {
		t.Fatalf("RecordPush = (%v, %v)", ok, err)
	}
	if pending, err := eng.st.PendingGroups(ctx); err != nil || pending["edge"] != model.CauseCheck {
		t.Fatalf("pending groups = (%v, %v), want edge/check", pending, err)
	}

	sink := &recordingSink{}
	if _, err := New(eng.cfg, eng.st, bus.New(), eng.clk, testLogger(), WithTransitionSink(sink)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"edge", "region"} {
		rows := transitionsOf(t, eng.st, model.KindGroup, id)
		if len(rows) != 1 || rows[0].from.Valid || rows[0].to != string(model.StateDown) || rows[0].cause != string(model.CauseCheck) {
			t.Errorf("%s transitions = %+v, want first DOWN from check", id, rows)
		}
	}
	if calls := sink.snapshot(); len(calls) != 2 || calls[0].t.ResourceID != "region" || calls[1].t.ResourceID != "edge" {
		t.Errorf("sink calls = %+v, want region then edge", calls)
	}
	if pending, err := eng.st.PendingGroups(ctx); err != nil || len(pending) != 0 {
		t.Errorf("pending groups after repair = (%v, %v), want empty", pending, err)
	}
}

func TestBootRetryFailureKeepsUnobservedPendingGroupUnknown(t *testing.T) {
	eng := newSweepHarness(t, phase10PushGroupYAML)
	apply := eng.applyTransition
	eng.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
		if tr.ResourceID == "edge" {
			return 0, errors.New("first group write failed")
		}
		return apply(ctx, tr, work)
	}
	ctx := t.Context()
	if ok, err := eng.RecordPush(ctx, "beat", false, nil, base); !ok || err != nil {
		t.Fatalf("RecordPush = (%v, %v)", ok, err)
	}
	if pending, err := eng.st.PendingGroups(ctx); err != nil || pending["edge"] != model.CauseCheck {
		t.Fatalf("pending groups = (%v, %v), want edge/check", pending, err)
	}

	var origApply func(context.Context, model.Transition, *store.SinkWork) (int64, error)
	restarted, err := New(eng.cfg, eng.st, bus.New(), eng.clk, testLogger(), func(e *Engine) {
		origApply = e.applyTransition
		e.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
			if tr.ResourceID == "edge" {
				return 0, errors.New("boot retry failed")
			}
			return origApply(ctx, tr, work)
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	snap, err := restarted.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	edge := groupView(t, snap, "edge")
	if edge.State != model.StateUnknown {
		t.Errorf("edge state = %s, want UNKNOWN", edge.State)
	}
	if edge.AvailableWeight != 0 || edge.UnknownWeight != 0 || edge.TotalWeight != 0 {
		t.Errorf("edge weights = %d/%d/%d, want 0/0/0 (no evaluation adopted, not DOWN 0/0/1)",
			edge.AvailableWeight, edge.UnknownWeight, edge.TotalWeight)
	}
	if rows := transitionsOf(t, eng.st, model.KindGroup, "edge"); len(rows) != 0 {
		t.Errorf("edge transitions after failed boot retry = %+v, want none", rows)
	}
	if got := restarted.pendingGroups["edge"]; got != model.CauseCheck {
		t.Errorf("in-memory pendingGroups[edge] = %q, want check", got)
	}
	if pending, err := eng.st.PendingGroups(ctx); err != nil || pending["edge"] != model.CauseCheck {
		t.Errorf("stored pending groups after failed boot retry = (%v, %v), want edge/check", pending, err)
	}

	// Clearing the fault lets the next staleness sweep commit the pending row.
	restarted.mu.Lock()
	restarted.applyTransition = origApply
	restarted.mu.Unlock()
	if n := restarted.sweepStale(ctx, eng.clk.Now()); n != 0 {
		t.Fatalf("sweepStale = %d, want 0", n)
	}
	rows := transitionsOf(t, eng.st, model.KindGroup, "edge")
	if len(rows) != 1 || rows[0].from.Valid || rows[0].to != string(model.StateDown) || rows[0].cause != string(model.CauseCheck) {
		t.Errorf("edge transitions after sweep retry = %+v, want first DOWN from check", rows)
	}
	if pending, err := eng.st.PendingGroups(ctx); err != nil || len(pending) != 0 {
		t.Errorf("stored pending groups after sweep retry = (%v, %v), want empty", pending, err)
	}
	snap, err = restarted.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot after sweep retry: %v", err)
	}
	edge = groupView(t, snap, "edge")
	if edge.State != model.StateDown || edge.AvailableWeight != 0 || edge.UnknownWeight != 0 || edge.TotalWeight != 1 {
		t.Errorf("edge after sweep retry = %s %d/%d/%d, want DOWN 0/0/1",
			edge.State, edge.AvailableWeight, edge.UnknownWeight, edge.TotalWeight)
	}
}

func TestBootPendingFirstTransitionPreservesCauseOnConfigChange(t *testing.T) {
	changedYAML := `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: beat
    type: push
    max_age: 60s
    push:
      token: ` + pushToken + `

groups:
  - id: edge
    policy: all
    members: [beat]
`
	t.Run("commit", func(t *testing.T) {
		eng := newSweepHarness(t, phase10PushGroupYAML)
		apply := eng.applyTransition
		eng.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
			if tr.ResourceID == "edge" {
				return 0, errors.New("first group write failed")
			}
			return apply(ctx, tr, work)
		}
		ctx := t.Context()
		if ok, err := eng.RecordPush(ctx, "beat", false, nil, base); !ok || err != nil {
			t.Fatalf("RecordPush = (%v, %v)", ok, err)
		}

		restarted, err := New(writeConfig(t, changedYAML), eng.st, bus.New(), eng.clk, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		if restarted.configGeneration != 2 {
			t.Fatalf("config generation = %d, want 2", restarted.configGeneration)
		}
		rows := transitionsOf(t, eng.st, model.KindGroup, "edge")
		if len(rows) != 1 || rows[0].from.Valid || rows[0].to != string(model.StateDown) || rows[0].cause != string(model.CauseCheck) {
			t.Errorf("edge transitions = %+v, want first DOWN from check (not reload)", rows)
		}
		if pending, err := eng.st.PendingGroups(ctx); err != nil || len(pending) != 0 {
			t.Errorf("stored pending groups = (%v, %v), want empty", pending, err)
		}
	})

	t.Run("retry_fails", func(t *testing.T) {
		eng := newSweepHarness(t, phase10PushGroupYAML)
		apply := eng.applyTransition
		eng.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
			if tr.ResourceID == "edge" {
				return 0, errors.New("first group write failed")
			}
			return apply(ctx, tr, work)
		}
		ctx := t.Context()
		if ok, err := eng.RecordPush(ctx, "beat", false, nil, base); !ok || err != nil {
			t.Fatalf("RecordPush = (%v, %v)", ok, err)
		}

		restarted, err := New(writeConfig(t, changedYAML), eng.st, bus.New(), eng.clk, testLogger(), func(e *Engine) {
			origApply := e.applyTransition
			e.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
				if tr.ResourceID == "edge" {
					return 0, errors.New("boot retry failed")
				}
				return origApply(ctx, tr, work)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		if restarted.configGeneration != 2 {
			t.Fatalf("config generation = %d, want 2", restarted.configGeneration)
		}
		if rows := transitionsOf(t, eng.st, model.KindGroup, "edge"); len(rows) != 0 {
			t.Errorf("edge transitions = %+v, want none", rows)
		}
		if got := restarted.pendingGroups["edge"]; got != model.CauseCheck {
			t.Errorf("in-memory pendingGroups[edge] = %q, want check (not reload)", got)
		}
		if pending, err := eng.st.PendingGroups(ctx); err != nil || pending["edge"] != model.CauseCheck {
			t.Errorf("stored pending groups = (%v, %v), want edge/check (not reload)", pending, err)
		}
		snap, err := restarted.Snapshot(ctx)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		edge := groupView(t, snap, "edge")
		if edge.State != model.StateUnknown || edge.AvailableWeight != 0 || edge.UnknownWeight != 0 || edge.TotalWeight != 0 {
			t.Errorf("edge snapshot = %s %d/%d/%d, want UNKNOWN 0/0/0",
				edge.State, edge.AvailableWeight, edge.UnknownWeight, edge.TotalWeight)
		}
	})
}

func TestBootPendingFirstTransitionPreservesCauseWithBootAging(t *testing.T) {
	const cfgYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: web1
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 0
  - id: web2
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 30s

groups:
  - id: edge
    policy: all
    members: [web1, web2]
`
	seed := func(t *testing.T) (*store.DB, *clock.Fake) {
		t.Helper()
		clk := clock.NewFake(base)
		db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ctx := t.Context()
		for _, tr := range []model.Transition{
			{ResourceKind: model.KindMonitor, ResourceID: "web1", ToState: model.StateDown, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
			{ResourceKind: model.KindMonitor, ResourceID: "web2", ToState: model.StateUp, At: base.Add(-10 * time.Minute), ConfigGeneration: 1, Cause: model.CauseCheck},
		} {
			if _, err := db.ApplyTransition(ctx, tr); err != nil {
				t.Fatalf("seed %s: %v", tr.ResourceID, err)
			}
		}
		if err := db.SetPendingGroup(ctx, "edge", model.CauseCheck); err != nil {
			t.Fatalf("seed pending group: %v", err)
		}
		return db, clk
	}

	t.Run("commit", func(t *testing.T) {
		db, clk := seed(t)
		ctx := t.Context()
		eng, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		web2Rows := transitionsOf(t, db, model.KindMonitor, "web2")
		if len(web2Rows) != 2 || web2Rows[1].to != string(model.StateUnknown) || web2Rows[1].cause != string(model.CauseStaleness) {
			t.Errorf("web2 transitions = %+v, want seeded UP then UNKNOWN/staleness", web2Rows)
		}
		edgeRows := transitionsOf(t, db, model.KindGroup, "edge")
		if len(edgeRows) != 1 || edgeRows[0].from.Valid || edgeRows[0].to != string(model.StateDown) || edgeRows[0].cause != string(model.CauseCheck) {
			t.Errorf("edge transitions = %+v, want first DOWN from check (not staleness)", edgeRows)
		}
		if pending, err := db.PendingGroups(ctx); err != nil || len(pending) != 0 {
			t.Errorf("stored pending groups = (%v, %v), want empty", pending, err)
		}
		snap, err := eng.Snapshot(ctx)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		edge := groupView(t, snap, "edge")
		if edge.State != model.StateDown || edge.AvailableWeight != 0 || edge.UnknownWeight != 1 || edge.TotalWeight != 2 {
			t.Errorf("edge snapshot = %s %d/%d/%d, want DOWN 0/1/2",
				edge.State, edge.AvailableWeight, edge.UnknownWeight, edge.TotalWeight)
		}
	})

	t.Run("retry_fails", func(t *testing.T) {
		db, clk := seed(t)
		ctx := t.Context()
		eng, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger(), func(e *Engine) {
			origApply := e.applyTransition
			e.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
				if tr.ResourceID == "edge" {
					return 0, errors.New("boot retry failed")
				}
				return origApply(ctx, tr, work)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		web2Rows := transitionsOf(t, db, model.KindMonitor, "web2")
		if len(web2Rows) != 2 || web2Rows[1].to != string(model.StateUnknown) || web2Rows[1].cause != string(model.CauseStaleness) {
			t.Errorf("web2 transitions = %+v, want seeded UP then UNKNOWN/staleness", web2Rows)
		}
		if edgeRows := transitionsOf(t, db, model.KindGroup, "edge"); len(edgeRows) != 0 {
			t.Errorf("edge transitions = %+v, want none", edgeRows)
		}
		if got := eng.pendingGroups["edge"]; got != model.CauseCheck {
			t.Errorf("in-memory pendingGroups[edge] = %q, want check (not staleness)", got)
		}
		if pending, err := db.PendingGroups(ctx); err != nil || pending["edge"] != model.CauseCheck {
			t.Errorf("stored pending groups = (%v, %v), want edge/check (not staleness)", pending, err)
		}
		snap, err := eng.Snapshot(ctx)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		edge := groupView(t, snap, "edge")
		if edge.State != model.StateUnknown || edge.AvailableWeight != 0 || edge.UnknownWeight != 0 || edge.TotalWeight != 0 {
			t.Errorf("edge snapshot = %s %d/%d/%d, want UNKNOWN 0/0/0",
				edge.State, edge.AvailableWeight, edge.UnknownWeight, edge.TotalWeight)
		}
	})
}

// TestPendingGroupEvaluationIsRetriedAtBoot covers the restart half of D11.3: a
// failed parent write leaves the child DOWN and the parent UP; the repair is
// durable, and boot retries it after restoring the graph, so the parent does not
// stay UP forever.
func TestPendingGroupEvaluationIsRetriedAtBoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	eng1, err := New(writeConfig(t, phase10PushGroupYAML), db1, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := eng1.applyOutcome(ctx, eng1.monitors["beat"], eng1.monitors["beat"].cfg, base, check.Outcome{
		OK: true, Class: model.ResultOK, Latency: time.Millisecond,
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	boom := errors.New("boom")
	apply := eng1.applyTransition
	eng1.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
		if tr.ResourceKind == model.KindGroup {
			return 0, boom
		}
		return apply(ctx, tr, work)
	}

	// The heartbeat deadline passes: the child's DOWN commits, the parent's write
	// fails and is recorded durably.
	clk.Advance(31 * time.Second)
	if n := eng1.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("sweep = %d, want the expired heartbeat (1)", n)
	}
	if got := eng1.monitors["beat"].ms.State; got != model.StateDown {
		t.Fatalf("monitor state = %s, want DOWN", got)
	}
	if got := eng1.groups["edge"].state; got != model.StateUp {
		t.Fatalf("group state after the failed write = %s, want the previous UP", got)
	}
	if pending, err := db1.PendingGroups(ctx); err != nil || pending["edge"] != model.CauseDeadline {
		t.Fatalf("stored pending groups = (%v, %v), want edge/deadline", pending, err)
	}

	// The daemon stops and starts again against the same database.
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}
	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	eng2, err := New(writeConfig(t, phase10PushGroupYAML), db2, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}

	if got := eng2.groups["edge"].state; got != model.StateDown {
		t.Errorf("group state after the restart = %s, want DOWN: boot must retry the pending repair", got)
	}
	rows := transitionsOf(t, db2, model.KindGroup, "edge")
	if len(rows) != 2 {
		t.Fatalf("group transitions = %d, want 2 (heartbeat UP, retried DOWN): %+v", len(rows), rows)
	}
	last := rows[1]
	if last.from.String != string(model.StateUp) || last.to != string(model.StateDown) ||
		last.cause != string(model.CauseDeadline) {
		t.Errorf("retried transition = %+v, want UP → DOWN cause deadline", last)
	}
	if pending, err := db2.PendingGroups(ctx); err != nil || len(pending) != 0 {
		t.Errorf("stored pending groups after the boot retry = (%v, %v), want empty", pending, err)
	}
}

// TestCancelledGroupWriteStillPersistsPendingRepair covers D12.3: the shutdown
// that cancels the context is exactly the case the durable repair marker exists
// for. Here the cancel lands on the parent's transition write itself, so the
// write fails with context.Canceled — and the marker must still be recorded.
// Before D12.3 the marker was written with the same cancelled context, so the
// write failed too and a restart had no repair to make: the parent stayed UP.
func TestCancelledGroupWriteStillPersistsPendingRepair(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	eng1, err := New(writeConfig(t, phase10PushGroupYAML), db1, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := eng1.applyOutcome(ctx, eng1.monitors["beat"], eng1.monitors["beat"].cfg, base, check.Outcome{
		OK: true, Class: model.ResultOK, Latency: time.Millisecond,
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	// The daemon begins stopping while the parent's write is in flight: the
	// context is cancelled first, so the write itself fails with
	// context.Canceled rather than an injected storage fault.
	sweepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	apply := eng1.applyTransition
	eng1.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
		if tr.ResourceKind == model.KindGroup {
			cancel()
		}
		return apply(ctx, tr, work)
	}

	clk.Advance(31 * time.Second)
	if n := eng1.sweepStale(sweepCtx, clk.Now()); n != 1 {
		t.Fatalf("sweep = %d, want the expired heartbeat (1)", n)
	}
	if got := eng1.monitors["beat"].ms.State; got != model.StateDown {
		t.Fatalf("monitor state = %s, want DOWN: the monitor's write committed before the cancellation", got)
	}
	if got := eng1.groups["edge"].state; got != model.StateUp {
		t.Fatalf("group state after the cancelled write = %s, want the previous UP", got)
	}

	// The durable half must survive the cancellation; the read uses a fresh
	// context because the sweep's is cancelled, as a later restart's would be.
	if pending, err := db1.PendingGroups(ctx); err != nil || pending["edge"] != model.CauseDeadline {
		t.Fatalf("stored pending groups = (%v, %v), want edge/deadline: a cancelled write must still record the repair",
			pending, err)
	}

	// The daemon restarts against the same database.
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}
	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	eng2, err := New(writeConfig(t, phase10PushGroupYAML), db2, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}
	if got := eng2.groups["edge"].state; got != model.StateDown {
		t.Errorf("group state after the restart = %s, want DOWN: boot must retry the repair the cancellation did not lose", got)
	}
	rows := transitionsOf(t, db2, model.KindGroup, "edge")
	if len(rows) != 2 {
		t.Fatalf("group transitions = %d, want 2 (heartbeat UP, retried DOWN): %+v", len(rows), rows)
	}
	last := rows[1]
	if last.from.String != string(model.StateUp) || last.to != string(model.StateDown) ||
		last.cause != string(model.CauseDeadline) {
		t.Errorf("retried transition = %+v, want UP → DOWN cause deadline", last)
	}
	if pending, err := db2.PendingGroups(ctx); err != nil || len(pending) != 0 {
		t.Errorf("stored pending groups after the boot retry = (%v, %v), want empty", pending, err)
	}
}

func TestBootDeferredExpiryPreservesCauseWhenPendingChildUnchanged(t *testing.T) {
	const cfgYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: web1
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 0
  - id: web3
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 30s

groups:
  - id: edge
    policy: all
    members: [web1]
  - id: outer
    policy: all
    members: [edge, web3]
`
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()

	for _, tr := range []model.Transition{
		{ResourceKind: model.KindMonitor, ResourceID: "web1", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindMonitor, ResourceID: "web3", ToState: model.StateUp, At: base.Add(-10 * time.Minute), ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "edge", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "outer", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
	} {
		if _, err := db.ApplyTransition(ctx, tr); err != nil {
			t.Fatalf("seed %s %s: %v", tr.ResourceKind, tr.ResourceID, err)
		}
	}
	if err := db.SetPendingGroup(ctx, "edge", model.CauseCheck); err != nil {
		t.Fatalf("seed pending group: %v", err)
	}

	eng, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	if edgeRows := transitionsOf(t, db, model.KindGroup, "edge"); len(edgeRows) != 1 || edgeRows[0].to != string(model.StateUp) {
		t.Errorf("edge transitions = %+v, want only seeded UP", edgeRows)
	}
	outerRows := transitionsOf(t, db, model.KindGroup, "outer")
	if len(outerRows) != 2 || outerRows[1].from.String != string(model.StateUp) ||
		outerRows[1].to != string(model.StateUnknown) || outerRows[1].cause != string(model.CauseStaleness) {
		t.Errorf("outer transitions = %+v, want seeded UP then UNKNOWN/staleness (not check)", outerRows)
	}
	if len(eng.pendingGroups) != 0 {
		t.Errorf("in-memory pendingGroups = %v, want empty", eng.pendingGroups)
	}
	if pending, err := db.PendingGroups(ctx); err != nil || len(pending) != 0 {
		t.Errorf("stored pending groups = (%v, %v), want empty", pending, err)
	}
}

func TestBootPendingChildBehindDisabledParentDoesNotDeferAncestorExpiry(t *testing.T) {
	const cfgYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: web1
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 0
  - id: web3
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 30s

groups:
  - id: edge
    policy: all
    members: [web1]
  - id: mid
    enabled: false
    policy: all
    members: [edge]
  - id: outer
    policy: all
    members: [mid, web3]
`
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()

	for _, tr := range []model.Transition{
		{ResourceKind: model.KindMonitor, ResourceID: "web1", ToState: model.StateDown, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindMonitor, ResourceID: "web3", ToState: model.StateUp, At: base.Add(-10 * time.Minute), ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "outer", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
	} {
		if _, err := db.ApplyTransition(ctx, tr); err != nil {
			t.Fatalf("seed %s %s: %v", tr.ResourceKind, tr.ResourceID, err)
		}
	}
	if err := db.SetPendingGroup(ctx, "edge", model.CauseCheck); err != nil {
		t.Fatalf("seed pending group: %v", err)
	}

	var writeOrder []string
	eng, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger(), func(e *Engine) {
		origApply := e.applyTransition
		e.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
			writeOrder = append(writeOrder, tr.ResourceID)
			return origApply(ctx, tr, work)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"web3", "outer", "edge"}; !reflect.DeepEqual(writeOrder, want) {
		t.Errorf("transition write order = %v, want %v", writeOrder, want)
	}
	outerRows := transitionsOf(t, db, model.KindGroup, "outer")
	if len(outerRows) != 2 || outerRows[1].from.String != string(model.StateUp) ||
		outerRows[1].to != string(model.StateUnknown) || outerRows[1].cause != string(model.CauseStaleness) {
		t.Errorf("outer transitions = %+v, want seeded UP then UNKNOWN/staleness", outerRows)
	}
	edgeRows := transitionsOf(t, db, model.KindGroup, "edge")
	if len(edgeRows) != 1 || edgeRows[0].from.Valid || edgeRows[0].to != string(model.StateDown) ||
		edgeRows[0].cause != string(model.CauseCheck) {
		t.Errorf("edge transitions = %+v, want first DOWN from check", edgeRows)
	}
	if midRows := transitionsOf(t, db, model.KindGroup, "mid"); len(midRows) != 0 {
		t.Errorf("mid transitions = %+v, want none (disabled)", midRows)
	}
	if len(eng.pendingGroups) != 0 {
		t.Errorf("in-memory pendingGroups = %v, want empty", eng.pendingGroups)
	}
	if pending, err := db.PendingGroups(ctx); err != nil || len(pending) != 0 {
		t.Errorf("stored pending groups = (%v, %v), want empty", pending, err)
	}
}

func TestBootDeferredExpiryPreservesCauseWhenPendingChildRetryFails(t *testing.T) {
	const cfgYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: web1
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 0
  - id: web3
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 30s

groups:
  - id: edge
    policy: all
    members: [web1]
  - id: outer
    policy: all
    members: [edge, web3]
`
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()

	for _, tr := range []model.Transition{
		{ResourceKind: model.KindMonitor, ResourceID: "web1", ToState: model.StateDown, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindMonitor, ResourceID: "web3", ToState: model.StateUp, At: base.Add(-10 * time.Minute), ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "outer", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
	} {
		if _, err := db.ApplyTransition(ctx, tr); err != nil {
			t.Fatalf("seed %s %s: %v", tr.ResourceKind, tr.ResourceID, err)
		}
	}
	if err := db.SetPendingGroup(ctx, "edge", model.CauseCheck); err != nil {
		t.Fatalf("seed pending group: %v", err)
	}

	eng, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger(), func(e *Engine) {
		origApply := e.applyTransition
		e.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
			if tr.ResourceID == "edge" {
				return 0, errors.New("boot retry failed")
			}
			return origApply(ctx, tr, work)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if edgeRows := transitionsOf(t, db, model.KindGroup, "edge"); len(edgeRows) != 0 {
		t.Errorf("edge transitions = %+v, want none", edgeRows)
	}
	if got := eng.pendingGroups["edge"]; got != model.CauseCheck {
		t.Errorf("in-memory pendingGroups[edge] = %q, want check", got)
	}
	if pending, err := db.PendingGroups(ctx); err != nil || pending["edge"] != model.CauseCheck {
		t.Errorf("stored pending groups = (%v, %v), want edge/check", pending, err)
	}
	outerRows := transitionsOf(t, db, model.KindGroup, "outer")
	if len(outerRows) != 2 || outerRows[1].from.String != string(model.StateUp) ||
		outerRows[1].to != string(model.StateUnknown) || outerRows[1].cause != string(model.CauseStaleness) {
		t.Errorf("outer transitions = %+v, want seeded UP then UNKNOWN/staleness (not check)", outerRows)
	}
}

func TestBootDisabledPendingChildDoesNotStealReloadCause(t *testing.T) {
	const cfgYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s
  max_age: 0

monitors:
  - id: web1
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: web2
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true

groups:
  - id: edge
    enabled: false
    policy: all
    members: [web1]
  - id: outer
    policy: all
    members: [edge, web2]
`
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()

	if err := db.SetConfigState(ctx, 1, "fingerprint-of-the-old-configuration"); err != nil {
		t.Fatalf("seed config state: %v", err)
	}
	for _, tr := range []model.Transition{
		{ResourceKind: model.KindMonitor, ResourceID: "web1", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "outer", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
	} {
		if _, err := db.ApplyTransition(ctx, tr); err != nil {
			t.Fatalf("seed %s %s: %v", tr.ResourceKind, tr.ResourceID, err)
		}
	}
	if err := db.SetPendingGroup(ctx, "edge", model.CauseCheck); err != nil {
		t.Fatalf("seed pending group: %v", err)
	}

	eng, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	if eng.configGeneration != 2 {
		t.Fatalf("config generation = %d, want 2", eng.configGeneration)
	}
	if edgeRows := transitionsOf(t, db, model.KindGroup, "edge"); len(edgeRows) != 0 {
		t.Errorf("edge transitions = %+v, want none (disabled)", edgeRows)
	}
	outerRows := transitionsOf(t, db, model.KindGroup, "outer")
	if len(outerRows) != 2 || outerRows[1].from.String != string(model.StateUp) ||
		outerRows[1].to != string(model.StateUnknown) || outerRows[1].cause != string(model.CauseReload) {
		t.Errorf("outer transitions = %+v, want seeded UP then UNKNOWN/reload (not check)", outerRows)
	}
	if len(eng.pendingGroups) != 0 {
		t.Errorf("in-memory pendingGroups = %v, want empty", eng.pendingGroups)
	}
	if pending, err := db.PendingGroups(ctx); err != nil || len(pending) != 0 {
		t.Errorf("stored pending groups = (%v, %v), want empty", pending, err)
	}
}

func TestBootPendingChildDoesNotStealParentReloadCause(t *testing.T) {
	const cfgYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s
  max_age: 0

monitors:
  - id: web1
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: web2
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true

groups:
  - id: edge
    policy: all
    members: [web1]
  - id: outer
    policy: any
    members: [edge, web2]
`
	t.Run("unchanged", func(t *testing.T) {
		clk := clock.NewFake(base)
		db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ctx := t.Context()

		if err := db.SetConfigState(ctx, 1, "fingerprint-of-the-old-configuration"); err != nil {
			t.Fatalf("seed config state: %v", err)
		}
		for _, tr := range []model.Transition{
			{ResourceKind: model.KindMonitor, ResourceID: "web1", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
			{ResourceKind: model.KindMonitor, ResourceID: "web2", ToState: model.StateDown, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
			{ResourceKind: model.KindGroup, ResourceID: "edge", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
			{ResourceKind: model.KindGroup, ResourceID: "outer", ToState: model.StateDown, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		} {
			if _, err := db.ApplyTransition(ctx, tr); err != nil {
				t.Fatalf("seed %s %s: %v", tr.ResourceKind, tr.ResourceID, err)
			}
		}
		if err := db.SetPendingGroup(ctx, "edge", model.CauseCheck); err != nil {
			t.Fatalf("seed pending group: %v", err)
		}

		eng, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		if eng.configGeneration != 2 {
			t.Fatalf("config generation = %d, want 2", eng.configGeneration)
		}
		if edgeRows := transitionsOf(t, db, model.KindGroup, "edge"); len(edgeRows) != 1 || edgeRows[0].to != string(model.StateUp) {
			t.Errorf("edge transitions = %+v, want only seeded UP", edgeRows)
		}
		outerRows := transitionsOf(t, db, model.KindGroup, "outer")
		if len(outerRows) != 2 || outerRows[1].from.String != string(model.StateDown) ||
			outerRows[1].to != string(model.StateDegraded) || outerRows[1].cause != string(model.CauseReload) {
			t.Errorf("outer transitions = %+v, want seeded DOWN then DEGRADED/reload (not check)", outerRows)
		}
		if len(eng.pendingGroups) != 0 {
			t.Errorf("in-memory pendingGroups = %v, want empty", eng.pendingGroups)
		}
		if pending, err := db.PendingGroups(ctx); err != nil || len(pending) != 0 {
			t.Errorf("stored pending groups = (%v, %v), want empty", pending, err)
		}
	})

	t.Run("retry_fails", func(t *testing.T) {
		clk := clock.NewFake(base)
		db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ctx := t.Context()

		if err := db.SetConfigState(ctx, 1, "fingerprint-of-the-old-configuration"); err != nil {
			t.Fatalf("seed config state: %v", err)
		}
		for _, tr := range []model.Transition{
			{ResourceKind: model.KindMonitor, ResourceID: "web1", ToState: model.StateDown, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
			{ResourceKind: model.KindMonitor, ResourceID: "web2", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
			{ResourceKind: model.KindGroup, ResourceID: "outer", ToState: model.StateDown, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		} {
			if _, err := db.ApplyTransition(ctx, tr); err != nil {
				t.Fatalf("seed %s %s: %v", tr.ResourceKind, tr.ResourceID, err)
			}
		}
		if err := db.SetPendingGroup(ctx, "edge", model.CauseCheck); err != nil {
			t.Fatalf("seed pending group: %v", err)
		}

		eng, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger(), func(e *Engine) {
			origApply := e.applyTransition
			e.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
				if tr.ResourceID == "edge" {
					return 0, errors.New("boot retry failed")
				}
				return origApply(ctx, tr, work)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		if eng.configGeneration != 2 {
			t.Fatalf("config generation = %d, want 2", eng.configGeneration)
		}
		if edgeRows := transitionsOf(t, db, model.KindGroup, "edge"); len(edgeRows) != 0 {
			t.Errorf("edge transitions = %+v, want none", edgeRows)
		}
		if got := eng.pendingGroups["edge"]; got != model.CauseCheck {
			t.Errorf("in-memory pendingGroups[edge] = %q, want check", got)
		}
		if pending, err := db.PendingGroups(ctx); err != nil || pending["edge"] != model.CauseCheck {
			t.Errorf("stored pending groups = (%v, %v), want edge/check", pending, err)
		}
		outerRows := transitionsOf(t, db, model.KindGroup, "outer")
		if len(outerRows) != 2 || outerRows[1].from.String != string(model.StateDown) ||
			outerRows[1].to != string(model.StateDegraded) || outerRows[1].cause != string(model.CauseReload) {
			t.Errorf("outer transitions = %+v, want seeded DOWN then DEGRADED/reload (not check)", outerRows)
		}
	})
}

func TestBootDeferredExpiryUsesClampedExpiryTimestamp(t *testing.T) {
	const cfgYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: web1
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 0
  - id: web3
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 30s

groups:
  - id: edge
    policy: all
    members: [web1]
  - id: outer
    policy: all
    members: [edge, web3]
`
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()

	clampedAt := base.Add(10 * time.Second)
	for _, tr := range []model.Transition{
		{ResourceKind: model.KindMonitor, ResourceID: "web1", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindMonitor, ResourceID: "web3", ToState: model.StateUp, At: clampedAt, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "edge", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "outer", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
	} {
		if _, err := db.ApplyTransition(ctx, tr); err != nil {
			t.Fatalf("seed %s %s: %v", tr.ResourceKind, tr.ResourceID, err)
		}
	}
	if err := db.RecordCheck(ctx, store.CheckResult{
		MonitorID: "web3", At: base.Add(-10 * time.Minute), Class: model.ResultOK,
		ConfigGeneration: 1,
	}); err != nil {
		t.Fatalf("seed web3 result: %v", err)
	}
	if err := db.SetPendingGroup(ctx, "edge", model.CauseCheck); err != nil {
		t.Fatalf("seed pending group: %v", err)
	}

	sink := &recordingSink{}
	if _, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger(), WithTransitionSink(sink)); err != nil {
		t.Fatal(err)
	}
	web3Rows := transitionsOf(t, db, model.KindMonitor, "web3")
	if len(web3Rows) != 2 || web3Rows[1].to != string(model.StateUnknown) || web3Rows[1].cause != string(model.CauseStaleness) {
		t.Fatalf("web3 transitions = %+v, want seeded UP then UNKNOWN/staleness", web3Rows)
	}
	web3At, err := store.ParseTime(web3Rows[1].at)
	if err != nil {
		t.Fatalf("parse web3 transition time: %v", err)
	}
	if !web3At.Equal(clampedAt) {
		t.Fatalf("web3 expiry at = %s, want clamped %s", web3At, clampedAt)
	}

	outerRows := transitionsOf(t, db, model.KindGroup, "outer")
	if len(outerRows) != 2 || outerRows[1].from.String != string(model.StateUp) ||
		outerRows[1].to != string(model.StateUnknown) || outerRows[1].cause != string(model.CauseStaleness) {
		t.Fatalf("outer transitions = %+v, want seeded UP then UNKNOWN/staleness", outerRows)
	}
	outerAt, err := store.ParseTime(outerRows[1].at)
	if err != nil {
		t.Fatalf("parse outer transition time: %v", err)
	}
	if outerAt.Before(web3At) {
		t.Errorf("outer transition at = %s, want >= web3 clamped expiry %s (never bootAt %s)", outerAt, web3At, base)
	}
	calls := sink.snapshot()
	if len(calls) != 2 ||
		calls[0].t.ResourceKind != model.KindGroup || calls[0].t.ResourceID != "outer" ||
		calls[1].t.ResourceKind != model.KindMonitor || calls[1].t.ResourceID != "web3" {
		t.Errorf("sink calls = %+v, want [group/outer monitor/web3]", calls)
	}
}

func TestBootDeferredImmediateGroupSinkDeliveredAfterPendingParent(t *testing.T) {
	const cfgYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: web1
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 0
  - id: web3
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 30s

groups:
  - id: edge
    policy: all
    members: [web3]
  - id: outer
    policy: all
    members: [edge, web1]
`
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()

	// The clock stepped backwards after edge opened its current interval.
	edgeStart := base.Add(time.Minute)
	for _, tr := range []model.Transition{
		{ResourceKind: model.KindMonitor, ResourceID: "web1", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindMonitor, ResourceID: "web3", ToState: model.StateUp, At: base.Add(-10 * time.Minute), ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "edge", ToState: model.StateUp, At: edgeStart, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "outer", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
	} {
		if _, err := db.ApplyTransition(ctx, tr); err != nil {
			t.Fatalf("seed %s %s: %v", tr.ResourceKind, tr.ResourceID, err)
		}
	}
	if err := db.SetPendingGroup(ctx, "outer", model.CauseCheck); err != nil {
		t.Fatalf("seed pending group: %v", err)
	}

	sink := &recordingSink{}
	eng, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger(), WithTransitionSink(sink))
	if err != nil {
		t.Fatal(err)
	}
	calls := sink.snapshot()
	if len(calls) != 3 ||
		calls[0].t.ResourceKind != model.KindGroup || calls[0].t.ResourceID != "outer" ||
		calls[1].t.ResourceKind != model.KindGroup || calls[1].t.ResourceID != "edge" ||
		calls[2].t.ResourceKind != model.KindMonitor || calls[2].t.ResourceID != "web3" {
		t.Fatalf("sink calls = %+v, want [group/outer group/edge monitor/web3]", calls)
	}
	if !calls[1].t.At.Equal(edgeStart) || !calls[0].t.At.Equal(edgeStart) {
		t.Errorf("outer at %v, edge at %v, want both clamped to %v", calls[0].t.At, calls[1].t.At, edgeStart)
	}
	if outerRows := transitionsOf(t, db, model.KindGroup, "outer"); len(outerRows) != 2 ||
		outerRows[1].to != string(model.StateUnknown) || outerRows[1].cause != string(model.CauseCheck) {
		t.Errorf("outer transitions = %+v, want seeded UP then UNKNOWN/check", outerRows)
	}
	if edgeRows := transitionsOf(t, db, model.KindGroup, "edge"); len(edgeRows) != 2 ||
		edgeRows[1].to != string(model.StateUnknown) || edgeRows[1].cause != string(model.CauseStaleness) {
		t.Errorf("edge transitions = %+v, want seeded UP then UNKNOWN/staleness", edgeRows)
	}
	if len(eng.pendingGroups) != 0 {
		t.Errorf("in-memory pendingGroups = %v, want empty", eng.pendingGroups)
	}
	if pending, err := db.PendingGroups(ctx); err != nil || len(pending) != 0 {
		t.Errorf("stored pending groups = (%v, %v), want empty", pending, err)
	}
}

func TestPendingGroupRetryPersistsPropagatedParentsOnCancellation(t *testing.T) {
	eng := newSweepHarness(t, phase10PushGroupYAML+`
  - id: region
    policy: all
    members: [edge]
`)
	apply := eng.applyTransition
	eng.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
		if tr.ResourceID == "edge" {
			return 0, errors.New("first group write failed")
		}
		return apply(ctx, tr, work)
	}
	ctx := t.Context()
	if ok, err := eng.RecordPush(ctx, "beat", false, nil, base); !ok || err != nil {
		t.Fatalf("RecordPush = (%v, %v)", ok, err)
	}
	if pending, err := eng.st.PendingGroups(ctx); err != nil || pending["edge"] != model.CauseCheck {
		t.Fatalf("pending groups after RecordPush = (%v, %v), want edge/check", pending, err)
	}

	sweepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var regionAttempts atomic.Int64
	eng.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
		if tr.ResourceID == "region" {
			regionAttempts.Add(1)
		}
		id, err := apply(ctx, tr, work)
		if tr.ResourceID == "edge" && err == nil {
			cancel()
		}
		return id, err
	}

	if n := eng.sweepStale(sweepCtx, eng.clk.Now()); n != 0 {
		t.Fatalf("cancelled sweep = %d, want 0", n)
	}
	if regionAttempts.Load() != 0 {
		t.Fatalf("region transition attempts during cancelled sweep = %d, want 0", regionAttempts.Load())
	}
	if got := eng.pendingGroups["region"]; got != model.CauseCheck {
		t.Errorf("in-memory pendingGroups[region] = %q, want check", got)
	}
	if pending, err := eng.st.PendingGroups(ctx); err != nil || pending["region"] != model.CauseCheck || len(pending) != 1 {
		t.Errorf("stored pending groups after cancelled sweep = (%v, %v), want only region/check", pending, err)
	}
	if edgeRows := transitionsOf(t, eng.st, model.KindGroup, "edge"); len(edgeRows) != 1 ||
		edgeRows[0].to != string(model.StateDown) || edgeRows[0].cause != string(model.CauseCheck) {
		t.Errorf("edge transitions = %+v, want first DOWN from check", edgeRows)
	}
	if regionRows := transitionsOf(t, eng.st, model.KindGroup, "region"); len(regionRows) != 0 {
		t.Errorf("region transitions after cancelled sweep = %+v, want none", regionRows)
	}

	// Clearing the fault lets the next sweep commit the persisted propagated parent.
	eng.applyTransition = apply
	if n := eng.sweepStale(ctx, eng.clk.Now()); n != 0 {
		t.Fatalf("recovery sweep = %d, want 0", n)
	}
	if got := eng.groups["region"].state; got != model.StateDown {
		t.Errorf("region state after recovery sweep = %s, want DOWN", got)
	}
	if regionRows := transitionsOf(t, eng.st, model.KindGroup, "region"); len(regionRows) != 1 ||
		regionRows[0].from.Valid || regionRows[0].to != string(model.StateDown) || regionRows[0].cause != string(model.CauseCheck) {
		t.Errorf("region transitions after recovery sweep = %+v, want first DOWN from check", regionRows)
	}
	if len(eng.pendingGroups) != 0 {
		t.Errorf("in-memory pendingGroups after recovery sweep = %v, want empty", eng.pendingGroups)
	}
	if pending, err := eng.st.PendingGroups(ctx); err != nil || len(pending) != 0 {
		t.Errorf("stored pending groups after recovery sweep = (%v, %v), want empty", pending, err)
	}
}

func TestBootDeferredExpiryQuorumPendingChildUsesClampedTimestamp(t *testing.T) {
	const cfgYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: web1
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 0
  - id: web3
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 30s

groups:
  - id: edge
    policy: all
    members: [web1]
  - id: outer
    policy: quorum
    quorum_threshold: 2
    degraded_floor: 1
    members: [edge, web3]
`
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()

	clampedAt := base.Add(10 * time.Second)
	for _, tr := range []model.Transition{
		{ResourceKind: model.KindMonitor, ResourceID: "web1", ToState: model.StateDown, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindMonitor, ResourceID: "web3", ToState: model.StateUp, At: clampedAt, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "edge", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "outer", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
	} {
		if _, err := db.ApplyTransition(ctx, tr); err != nil {
			t.Fatalf("seed %s %s: %v", tr.ResourceKind, tr.ResourceID, err)
		}
	}
	if err := db.RecordCheck(ctx, store.CheckResult{
		MonitorID: "web3", At: base.Add(-10 * time.Minute), Class: model.ResultOK,
		ConfigGeneration: 1,
	}); err != nil {
		t.Fatalf("seed web3 result: %v", err)
	}
	if err := db.SetPendingGroup(ctx, "edge", model.CauseCheck); err != nil {
		t.Fatalf("seed pending group: %v", err)
	}

	sink := &recordingSink{}
	eng, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger(), WithTransitionSink(sink))
	if err != nil {
		t.Fatal(err)
	}
	web3Rows := transitionsOf(t, db, model.KindMonitor, "web3")
	if len(web3Rows) != 2 || web3Rows[1].to != string(model.StateUnknown) || web3Rows[1].cause != string(model.CauseStaleness) {
		t.Fatalf("web3 transitions = %+v, want seeded UP then UNKNOWN/staleness", web3Rows)
	}
	web3At, err := store.ParseTime(web3Rows[1].at)
	if err != nil {
		t.Fatalf("parse web3 transition time: %v", err)
	}
	if !web3At.Equal(clampedAt) {
		t.Fatalf("web3 expiry at = %s, want clamped %s", web3At, clampedAt)
	}
	edgeRows := transitionsOf(t, db, model.KindGroup, "edge")
	if len(edgeRows) != 2 || edgeRows[1].from.String != string(model.StateUp) ||
		edgeRows[1].to != string(model.StateDown) || edgeRows[1].cause != string(model.CauseCheck) {
		t.Fatalf("edge transitions = %+v, want seeded UP then DOWN/check", edgeRows)
	}
	outerRows := transitionsOf(t, db, model.KindGroup, "outer")
	if len(outerRows) != 2 || outerRows[1].from.String != string(model.StateUp) ||
		outerRows[1].to != string(model.StateUnknown) || outerRows[1].cause != string(model.CauseCheck) {
		t.Fatalf("outer transitions = %+v, want seeded UP then UNKNOWN/check", outerRows)
	}
	outerAt, err := store.ParseTime(outerRows[1].at)
	if err != nil {
		t.Fatalf("parse outer transition time: %v", err)
	}
	if outerAt.Before(web3At) {
		t.Errorf("outer transition at = %s, want >= web3 clamped expiry %s (never bootAt %s)", outerAt, web3At, base)
	}
	calls := sink.snapshot()
	if len(calls) != 3 ||
		calls[0].t.ResourceKind != model.KindGroup || calls[0].t.ResourceID != "outer" ||
		calls[1].t.ResourceKind != model.KindGroup || calls[1].t.ResourceID != "edge" ||
		calls[2].t.ResourceKind != model.KindMonitor || calls[2].t.ResourceID != "web3" {
		t.Errorf("sink calls = %+v, want [group/outer group/edge monitor/web3]", calls)
	}
	if len(eng.pendingGroups) != 0 {
		t.Errorf("in-memory pendingGroups = %v, want empty", eng.pendingGroups)
	}
	if pending, err := db.PendingGroups(ctx); err != nil || len(pending) != 0 {
		t.Errorf("stored pending groups = (%v, %v), want empty", pending, err)
	}
}

// resultTimes returns one monitor's recorded result timestamps in write order.
func resultTimes(t *testing.T, db *store.DB, monitorID string) []string {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(),
		`SELECT at FROM results WHERE monitor_id = ? ORDER BY id`, monitorID)
	if err != nil {
		t.Fatalf("query results: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var at string
		if err := rows.Scan(&at); err != nil {
			t.Fatalf("scan result at: %v", err)
		}
		out = append(out, at)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read results: %v", err)
	}
	return out
}

// assertMonotonicTimeline checks one resource's durable history: transitions are
// non-decreasing in write order, every interval has end >= start, and each
// closed interval ends exactly where the next one starts.
func assertMonotonicTimeline(t *testing.T, db *store.DB, kind model.ResourceKind, id string) []transitionRow {
	t.Helper()

	rows := transitionsOf(t, db, kind, id)
	var prev time.Time
	for i, r := range rows {
		at, err := store.ParseTime(r.at)
		if err != nil {
			t.Fatalf("%s %s transition %d: %v", kind, id, i, err)
		}
		if i > 0 && at.Before(prev) {
			t.Errorf("%s %s transition %d at %s is before its predecessor %s",
				kind, id, i, at, prev)
		}
		prev = at
	}

	intervals := intervalsOf(t, db, kind, id)
	for i, iv := range intervals {
		start, err := store.ParseTime(iv.start.String)
		if err != nil {
			t.Fatalf("%s %s interval %d start: %v", kind, id, i, err)
		}
		if !iv.end.Valid {
			continue
		}
		end, err := store.ParseTime(iv.end.String)
		if err != nil {
			t.Fatalf("%s %s interval %d end: %v", kind, id, i, err)
		}
		if end.Before(start) {
			t.Errorf("%s %s interval %d (%s) ends at %s before it starts at %s",
				kind, id, i, iv.state, end, start)
		}
		if i+1 < len(intervals) && intervals[i+1].start.String != iv.end.String {
			t.Errorf("%s %s interval %d ends at %s, but the next starts at %s",
				kind, id, i, iv.end.String, intervals[i+1].start.String)
		}
	}
	return rows
}

// Both children expire at boot. The first moves outer to DEGRADED and the
// second moves it to DOWN. A retry must not deliver DOWN first, since the
// later DEGRADED delivery would then resolve the newly opened incident.
func TestBootGroupRetryPreservesSinkOrder(t *testing.T) {
	const cfgYAML = `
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
      token: push-token-0123456789abcdef0123456789
  - id: beat2
    type: push
    max_age: 30s
    push:
      token: push-token-0123456789abcdef0123456788
groups:
  - id: edge
    policy: all
    members: [beat]
  - id: edge2
    policy: all
    members: [beat2]
  - id: outer
    policy: any
    members: [edge, edge2]
`
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for kind, ids := range map[model.ResourceKind][]string{
		model.KindMonitor: {"beat", "beat2"},
		model.KindGroup:   {"edge", "edge2", "outer"},
	} {
		for _, id := range ids {
			if _, err := db.ApplyTransition(t.Context(), model.Transition{
				ResourceKind: kind, ResourceID: id, ToState: model.StateUp,
				At: base.Add(-10 * time.Minute), ConfigGeneration: 1, Cause: model.CauseCheck,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	downAttempts := 0
	failFirstDown := func(e *Engine) {
		apply := e.applyTransition
		e.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
			if tr.ResourceID == "outer" && tr.ToState == model.StateDown {
				downAttempts++
				if downAttempts == 1 {
					return 0, errors.New("transient group write failure")
				}
			}
			return apply(ctx, tr, work)
		}
	}
	sink := &recordingSink{}
	if _, err := New(writeConfig(t, cfgYAML), db, bus.New(), clk, testLogger(), WithTransitionSink(sink), failFirstDown); err != nil {
		t.Fatal(err)
	}
	if downAttempts != 2 {
		t.Fatalf("outer DOWN attempts = %d, want 2", downAttempts)
	}
	calls := sink.snapshot()
	if len(calls) != 6 ||
		calls[0].t.ResourceID != "outer" || calls[0].t.ToState != model.StateDegraded ||
		calls[1].t.ResourceID != "outer" || calls[1].t.ToState != model.StateDown {
		t.Fatalf("sink calls = %+v, want outer DEGRADED then DOWN before its descendants", calls)
	}
}
