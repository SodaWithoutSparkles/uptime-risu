package engine

// The clock-step warning is diagnostic only (§5.4.4, spec decision 5). These
// tests drive the same periodic sweep the daemon runs, step the wall clock
// without moving the monotonic axis, and prove that the warning is logged while
// no monitor state, counter or transition changes.

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// clockStepYAML keeps one observed monitor with a partial failure counter, so
// the test can prove both the state and the hysteresis counters survive a
// reported clock step.
const clockStepYAML = `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: m
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 5
    max_age: 5m
`

// newClockStepEngine builds an engine with a capturing logger, without starting
// Run, so the test drives the staleness sweep directly.
func newClockStepEngine(t *testing.T, clk *clock.Fake, cap *captureHandler) *Engine {
	t.Helper()
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	eng, err := New(writeConfig(t, clockStepYAML), db, bus.New(), clk, slog.New(cap))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng
}

// clockWarnings returns the messages of the captured warn-level records that
// are clock-step reports.
func clockWarnings(cap *captureHandler) []string {
	cap.mu.Lock()
	defer cap.mu.Unlock()
	var out []string
	for _, r := range cap.records {
		if r.Level == slog.LevelWarn && strings.Contains(strings.ToLower(r.Message), "clock") {
			out = append(out, r.Message)
		}
	}
	return out
}

// monitorCounters reads one monitor's state and hysteresis counters under the
// engine mutex.
func monitorCounters(eng *Engine, id string) (model.State, int, int) {
	eng.mu.Lock()
	defer eng.mu.Unlock()
	m := eng.monitors[id]
	if m == nil {
		return "", 0, 0
	}
	return m.ms.State, m.ms.ConsecutiveOK, m.ms.ConsecutiveFail
}

// TestClockStepWarningDoesNotChangeState proves the warning is log-only: a
// forward wall step of 3s reports once at warn, and the monitor's state,
// hysteresis counters and transition log are exactly as they were.
func TestClockStepWarningDoesNotChangeState(t *testing.T) {
	clk := clock.NewFake(base)
	cap := &captureHandler{}
	eng := newClockStepEngine(t, clk, cap)

	// One successful observation, then one held failure: UP with fail = 1.
	m := eng.monitors["m"]
	reconfigureApply(t, eng, m, base, true)
	reconfigureApply(t, eng, m, base.Add(time.Second), false)
	state, oks, fails := monitorCounters(eng, "m")
	if state != model.StateUp || oks != 0 || fails != 1 {
		t.Fatalf("fixture counters = (state %s, ok %d, fail %d), want (UP, 0, 1)", state, oks, fails)
	}
	transitionsBefore := queryInt(t, eng.st, `SELECT COUNT(*) FROM transitions`)

	// The first sweep establishes the detector's baseline.
	eng.sweepStale(context.Background(), clk.Now())
	if got := clockWarnings(cap); len(got) != 0 {
		t.Fatalf("baseline sweep reported a clock step: %v", got)
	}

	// A wall step moves Now() and leaves Monotonic() where it was (§5.4.4,
	// invariant 9).
	clk.SetWall(clk.Now().Add(3 * time.Second))
	eng.sweepStale(context.Background(), clk.Now())

	warnings := clockWarnings(cap)
	if len(warnings) != 1 {
		t.Fatalf("clock-step warnings = %d (%v), want exactly 1 for a 3s forward step", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0], "forward") {
		t.Errorf("warning %q does not name the direction", warnings[0])
	}

	if got, gotOK, gotFail := monitorCounters(eng, "m"); got != model.StateUp || gotOK != 0 || gotFail != 1 {
		t.Errorf("counters after the clock step = (state %s, ok %d, fail %d), want (UP, 0, 1): "+
			"the warning never changes monitor state", got, gotOK, gotFail)
	}
	if after := queryInt(t, eng.st, `SELECT COUNT(*) FROM transitions`); after != transitionsBefore {
		t.Errorf("transitions = %d, want %d: a clock step writes no transition", after, transitionsBefore)
	}

	// A second step inside the rate-limit window is not reported, and still
	// changes nothing.
	clk.SetWall(clk.Now().Add(3 * time.Second))
	eng.sweepStale(context.Background(), clk.Now())
	if got := clockWarnings(cap); len(got) != 1 {
		t.Errorf("clock-step warnings after a second step inside the window = %d, want 1 (throttled)", len(got))
	}
	if got, gotOK, gotFail := monitorCounters(eng, "m"); got != model.StateUp || gotOK != 0 || gotFail != 1 {
		t.Errorf("counters after the throttled step = (state %s, ok %d, fail %d), want (UP, 0, 1)",
			got, gotOK, gotFail)
	}
	if after := queryInt(t, eng.st, `SELECT COUNT(*) FROM transitions`); after != transitionsBefore {
		t.Errorf("transitions = %d, want %d after the throttled step", after, transitionsBefore)
	}
}

// TestClockStepWarningBackwardDoesNotChangeState is the same proof for a
// backward step: a wall clock that jumps back must not make an observation look
// stale or fresh, and must not write anything.
func TestClockStepWarningBackwardDoesNotChangeState(t *testing.T) {
	clk := clock.NewFake(base)
	cap := &captureHandler{}
	eng := newClockStepEngine(t, clk, cap)

	m := eng.monitors["m"]
	reconfigureApply(t, eng, m, base, true)
	transitionsBefore := queryInt(t, eng.st, `SELECT COUNT(*) FROM transitions`)

	eng.sweepStale(context.Background(), clk.Now()) // baseline

	clk.SetWall(clk.Now().Add(-4 * time.Second))
	eng.sweepStale(context.Background(), clk.Now())

	warnings := clockWarnings(cap)
	if len(warnings) != 1 {
		t.Fatalf("clock-step warnings = %d (%v), want exactly 1 for a 4s backward step", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0], "backward") {
		t.Errorf("warning %q does not name the direction", warnings[0])
	}
	if got, _, _ := monitorCounters(eng, "m"); got != model.StateUp {
		t.Errorf("state after a backward step = %s, want UP: age is monotonic (§5.4.4)", got)
	}
	if after := queryInt(t, eng.st, `SELECT COUNT(*) FROM transitions`); after != transitionsBefore {
		t.Errorf("transitions = %d, want %d", after, transitionsBefore)
	}
}
