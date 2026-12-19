package engine

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// bootSinkYAML has one push monitor, one active probe and a group over the push
// monitor, so boot aging commits all three transition kinds the engine can
// produce at boot: monitor DOWN/deadline, monitor UNKNOWN/staleness and the
// group rollup of the push monitor.
const bootSinkYAML = `
risu:
  name: engine-boot-sink-test

defaults:
  interval: 1h
  timeout: 2s
  max_age: 5s

monitors:
  - id: beat
    type: push
    interval: 1s
    max_age: 5s
    push:
      token: engine-boot-sink-token-0123456789ab
  - id: web
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 5s

groups:
  - id: edge
    policy: all
    members: [beat]
`

// TestConstructionSinkReceivesBootTransitions covers the sink contract at boot:
// a sink supplied to New through WithTransitionSink observes every transition
// boot aging commits, exactly once. It then swaps the sink and proves the boot
// sink is not called again and the replacement sees only the new transition, so
// the daemon's later installation of its dispatcher-generation manager cannot
// duplicate the boot incidents or jobs.
func TestConstructionSinkReceivesBootTransitions(t *testing.T) {
	clk := clock.NewFake(base)
	st, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	ctx := context.Background()

	// Seed one observed UP interval per resource at base, then age the process
	// past max_age before constructing the engine. This is the daemon stopped
	// long enough for its persisted observations to expire.
	seed := func(kind model.ResourceKind, id string) {
		t.Helper()
		if _, err := st.ApplyTransition(ctx, model.Transition{
			ResourceKind:     kind,
			ResourceID:       id,
			ToState:          model.StateUp,
			At:               base,
			ConfigGeneration: 1,
			Cause:            model.CauseCheck,
		}); err != nil {
			t.Fatalf("seed %s/%s: %v", kind, id, err)
		}
	}
	seed(model.KindMonitor, "beat")
	seed(model.KindMonitor, "web")
	seed(model.KindGroup, "edge")

	clk.Advance(10 * time.Second)

	bootSink := &recordingSink{}
	eng, err := New(writeConfig(t, bootSinkYAML), st, bus.New(), clk, testLogger(),
		WithTransitionSink(bootSink))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// --- Boot transitions reached the construction sink. ---------------------
	calls := bootSink.snapshot()
	if len(calls) != 3 {
		t.Fatalf("boot sink calls = %d, want 3: %+v", len(calls), calls)
	}
	byResource := make(map[string]sinkCall, len(calls))
	for _, c := range calls {
		byResource[string(c.t.ResourceKind)+"/"+c.t.ResourceID] = c
	}
	for _, want := range []struct {
		key   string
		state model.State
		cause model.Cause
	}{
		{"monitor/beat", model.StateDown, model.CauseDeadline},
		{"monitor/web", model.StateUnknown, model.CauseStaleness},
		{"group/edge", model.StateDown, model.CauseDeadline},
	} {
		got, ok := byResource[want.key]
		if !ok {
			t.Errorf("boot sink did not see %s; saw %v", want.key, byResource)
			continue
		}
		if got.t.ToState != want.state || got.t.Cause != want.cause {
			t.Errorf("%s transition = %q cause %q, want %q cause %q",
				want.key, got.t.ToState, got.t.Cause, want.state, want.cause)
		}
	}

	// The transitions are durable too: boot writes before the sink call.
	rows, err := st.TransitionsAfter(ctx, 0, 100)
	if err != nil {
		t.Fatalf("read transitions: %v", err)
	}
	if len(rows) != 6 {
		t.Fatalf("transitions = %d, want 6 (three seeds + three boot transitions): %+v", len(rows), rows)
	}

	// --- A later sink swap must not replay the boot transitions. -------------
	second := &recordingSink{}
	eng.SetTransitionSink(second)
	if _, err := eng.applyOutcome(ctx, eng.monitors["web"], eng.monitors["web"].cfg, clk.Now(), check.Outcome{
		OK:      true,
		Class:   model.ResultOK,
		Latency: time.Millisecond,
	}); err != nil {
		t.Fatalf("applyOutcome: %v", err)
	}

	if n := len(bootSink.snapshot()); n != 3 {
		t.Errorf("boot sink calls after the swap = %d, want the original 3 (no replay)", n)
	}
	post := second.snapshot()
	if len(post) != 1 {
		t.Fatalf("replacement sink calls = %d, want exactly 1: %+v", len(post), post)
	}
	if post[0].t.ResourceID != "web" || post[0].t.ToState != model.StateUp {
		t.Errorf("replacement sink saw %s/%s -> %q, want monitor/web -> UP",
			post[0].t.ResourceKind, post[0].t.ResourceID, post[0].t.ToState)
	}
	rows, err = st.TransitionsAfter(ctx, 0, 100)
	if err != nil {
		t.Fatalf("read transitions after the recovery: %v", err)
	}
	if len(rows) != 7 {
		t.Errorf("transitions after the recovery = %d, want 7 (the recovery is the only new row)", len(rows))
	}
}
