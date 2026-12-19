package engine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// receiveResult reads one result event, failing rather than hanging.
func receiveResult(t *testing.T, ch <-chan bus.Result) bus.Result {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no result event arrived")
		return bus.Result{}
	}
}

// TestResultEventOnActiveCheck covers the probe path: a committed, adopted
// result is published with the monitor id, its execution instant, the resulting
// state, the class and latency, and the scheduled next check time (§10.3).
func TestResultEventOnActiveCheck(t *testing.T) {
	target := newFlakyTarget(t, true)

	var (
		results <-chan bus.Result
		unsub   func()
	)
	h := newHarnessWith(t, fmt.Sprintf(monitorYAML, target.server.URL), func(e *Engine) {
		results, unsub = e.bus.SubscribeResults()
	})
	t.Cleanup(unsub)

	r := receiveResult(t, results)

	if r.MonitorID != "web" {
		t.Errorf("monitor_id = %q, want web", r.MonitorID)
	}
	if r.State != model.StateUp {
		t.Errorf("state = %s, want UP", r.State)
	}
	if r.Class != model.ResultOK {
		t.Errorf("result_class = %s, want %s", r.Class, model.ResultOK)
	}
	if r.Err != "" {
		t.Errorf("error = %q, want empty for a successful check", r.Err)
	}
	if !r.At.Equal(h.clk.Now()) {
		t.Errorf("at = %s, want the execution instant %s", r.At, h.clk.Now())
	}
	if r.NextCheckAt.IsZero() {
		t.Fatal("next_check_at is zero for a scheduled monitor")
	}
	if want := h.nextCheckAt("web"); !r.NextCheckAt.Equal(want) {
		t.Errorf("next_check_at = %s, want the scheduler's slot %s", r.NextCheckAt, want)
	}
}

// TestPushResultEventHasNoNextCheck covers the push path: a heartbeat is an
// ordinary adopted result and is published, but a push monitor is not
// scheduled, so its next_check_at is empty and no latency is reported.
func TestPushResultEventHasNoNextCheck(t *testing.T) {
	eng := newSweepHarness(t, pushYAML("30s", ""))
	clk := eng.clk.(*clock.Fake)
	results, unsub := eng.bus.SubscribeResults()
	t.Cleanup(unsub)

	accepted, err := eng.RecordPush(context.Background(), "beat", true, nil, clk.Now())
	if err != nil || !accepted {
		t.Fatalf("RecordPush(up) = %v, %v, want true, nil", accepted, err)
	}

	r := receiveResult(t, results)
	if r.MonitorID != "beat" {
		t.Errorf("monitor_id = %q, want beat", r.MonitorID)
	}
	if r.State != model.StateUp {
		t.Errorf("state = %s, want UP", r.State)
	}
	if r.Class != model.ResultOK {
		t.Errorf("result_class = %s, want %s", r.Class, model.ResultOK)
	}
	if r.LatencyMS != 0 {
		t.Errorf("latency_ms = %d, want 0: a heartbeat has no round trip", r.LatencyMS)
	}
	if r.Err != "" {
		t.Errorf("error = %q, want empty", r.Err)
	}
	if !r.NextCheckAt.IsZero() {
		t.Errorf("next_check_at = %s, want the zero time for an unscheduled monitor", r.NextCheckAt)
	}
	if !r.At.Equal(clk.Now()) {
		t.Errorf("at = %s, want the receive instant %s", r.At, clk.Now())
	}
}

// TestRejectedResultIsNotPublished covers the in-flight guard: a result that
// arrives after its monitor was removed is written as history but never
// adopted, so no result event may be published for it.
func TestRejectedResultIsNotPublished(t *testing.T) {
	eng := newSweepHarness(t, pushYAML("30s", ""))
	clk := eng.clk.(*clock.Fake)
	results, unsub := eng.bus.SubscribeResults()
	t.Cleanup(unsub)

	// Capture the run and its configuration, then remove it, which is exactly
	// the state applyOutcome sees for an in-flight result whose monitor a reload
	// removed or replaced.
	eng.mu.Lock()
	m := eng.monitors["beat"]
	cfg := m.cfg
	delete(eng.monitors, "beat")
	eng.mu.Unlock()

	recorded, err := eng.applyOutcome(context.Background(), m, cfg, clk.Now(), check.Outcome{OK: true, Class: model.ResultOK})
	if err != nil {
		t.Fatalf("applyOutcome = %v", err)
	}
	if recorded {
		t.Fatal("applyOutcome adopted a result for a removed monitor")
	}

	select {
	case r := <-results:
		t.Fatalf("result event published for a rejected result: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
}
