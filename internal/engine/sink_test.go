package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// sinkMonitorYAML is a single-monitor configuration whose check never runs in
// these tests: applyOutcome is driven directly with a synthetic outcome.
const sinkMonitorYAML = `
risu:
  name: engine-sink-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
`

// sinkGroupYAML adds one ALL group over the monitor, so one applied outcome
// commits both a monitor transition and a group transition.
const sinkGroupYAML = sinkMonitorYAML + `
groups:
  - id: edge
    policy: all
    members: [web]
`

// sinkCall is one recorded RecordTransition invocation.
type sinkCall struct {
	t          model.Transition
	class      model.ResultClass
	diagnostic string
}

// recordingSink is a TransitionSink that keeps every call for assertion.
type recordingSink struct {
	mu    sync.Mutex
	calls []sinkCall
}

func (s *recordingSink) RecordTransition(_ context.Context, t model.Transition, class model.ResultClass, diagnostic string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, sinkCall{t: t, class: class, diagnostic: diagnostic})
	return nil
}

// snapshot returns a copy of the recorded calls so assertions never race.
func (s *recordingSink) snapshot() []sinkCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sinkCall(nil), s.calls...)
}

// TestTransitionSinkReceivesCommittedMonitorTransition covers the monitor half
// of the sink contract: a committed transition reaches the sink exactly once
// with the observation's class and diagnostic.
func TestTransitionSinkReceivesCommittedMonitorTransition(t *testing.T) {
	eng := newSweepHarness(t, sinkMonitorYAML)
	sink := &recordingSink{}
	eng.SetTransitionSink(sink)

	const diagnostic = "connection refused"
	eng.applyOutcome(context.Background(), eng.monitors["web"], eng.monitors["web"].cfg, base, check.Outcome{
		OK:      false,
		Class:   model.ResultUnreachable,
		Latency: time.Millisecond,
		Err:     diagnostic,
	})

	calls := sink.snapshot()
	if len(calls) != 1 {
		t.Fatalf("sink calls = %d, want exactly 1: %+v", len(calls), calls)
	}
	got := calls[0]
	if got.t.ResourceKind != model.KindMonitor || got.t.ResourceID != "web" {
		t.Errorf("sink transition = %s/%s, want monitor/web", got.t.ResourceKind, got.t.ResourceID)
	}
	if got.t.ToState != model.StateDown || got.t.Cause != model.CauseCheck {
		t.Errorf("sink transition = %q cause %q, want DOWN cause check", got.t.ToState, got.t.Cause)
	}
	if got.class != model.ResultUnreachable {
		t.Errorf("sink class = %q, want %q", got.class, model.ResultUnreachable)
	}
	if got.diagnostic != diagnostic {
		t.Errorf("sink diagnostic = %q, want %q", got.diagnostic, diagnostic)
	}
	if got.t.ID != 0 {
		t.Errorf("sink transition id = %d, want the unpersisted in-memory transition", got.t.ID)
	}
}

// TestTransitionSinkNotCalledWhenTransitionFails covers the other half: the
// sink observes committed transitions only, so a storage fault produces no
// call (and, as before, no state change).
func TestTransitionSinkNotCalledWhenTransitionFails(t *testing.T) {
	eng := newSweepHarness(t, sinkMonitorYAML)
	sink := &recordingSink{}
	eng.SetTransitionSink(sink)

	faults := 0
	eng.applyTransition = func(context.Context, model.Transition, *store.SinkWork) (int64, error) {
		faults++
		return 0, errors.New("boom")
	}

	eng.applyOutcome(context.Background(), eng.monitors["web"], eng.monitors["web"].cfg, base, check.Outcome{
		OK:      false,
		Class:   model.ResultUnreachable,
		Latency: time.Millisecond,
		Err:     "connection refused",
	})

	if faults != 1 {
		t.Fatalf("applyTransition faults = %d, want 1", faults)
	}
	if calls := sink.snapshot(); len(calls) != 0 {
		t.Errorf("sink calls after a failed transition = %d, want 0: %+v", len(calls), calls)
	}
	// The transition and its pending row commit together, so a failed transition
	// write leaves no durable sink work behind.
	if n := queryInt(t, eng.st, `SELECT COUNT(*) FROM pending_sink_transitions`); n != 0 {
		t.Errorf("pending sink rows after a failed transition = %d, want 0", n)
	}
	if got := eng.monitors["web"].ms.State; got != "" {
		t.Errorf("state after a failed transition = %q, want the previous state", got)
	}
}

// TestTransitionSinkReceivesGroupTransitionWithEmptyClass covers the group half:
// a committed group transition reaches the sink with no observation to describe,
// so class and diagnostic are empty.
func TestTransitionSinkReceivesGroupTransitionWithEmptyClass(t *testing.T) {
	eng := newSweepHarness(t, sinkGroupYAML)
	sink := &recordingSink{}
	eng.SetTransitionSink(sink)

	eng.applyOutcome(context.Background(), eng.monitors["web"], eng.monitors["web"].cfg, base, check.Outcome{
		OK:      true,
		Class:   model.ResultOK,
		Latency: time.Millisecond,
	})

	calls := sink.snapshot()
	if len(calls) != 2 {
		t.Fatalf("sink calls = %d, want 2 (monitor and group): %+v", len(calls), calls)
	}

	var group, monitor *sinkCall
	for i := range calls {
		switch calls[i].t.ResourceKind {
		case model.KindGroup:
			group = &calls[i]
		case model.KindMonitor:
			monitor = &calls[i]
		}
	}
	if group == nil {
		t.Fatalf("no group transition reached the sink: %+v", calls)
	}
	if monitor == nil {
		t.Fatalf("no monitor transition reached the sink: %+v", calls)
	}
	if group.t.ResourceID != "edge" || group.t.ToState != model.StateUp {
		t.Errorf("group sink transition = %s → %s, want edge → UP", group.t.ResourceID, group.t.ToState)
	}
	if group.class != "" || group.diagnostic != "" {
		t.Errorf("group sink class/diagnostic = %q/%q, want both empty", group.class, group.diagnostic)
	}
	if monitor.class != model.ResultOK {
		t.Errorf("monitor sink class = %q, want %q", monitor.class, model.ResultOK)
	}
}

// sinkNestedGroupYAML nests two ALL groups so one monitor failure transitions
// both. The sink must see the outer group before the inner one: a parent's
// roll-up incident has to exist before a descendant group's job can be
// dispatched (§9.3).
const sinkNestedGroupYAML = sinkMonitorYAML + `
groups:
  - id: inner
    policy: all
    members: [web]
  - id: outer
    policy: all
    members: [inner]
`

// TestTransitionSinkGroupOrderIsParentFirst pins the deferred, reversed sink
// order of reevaluateGroups.
func TestTransitionSinkGroupOrderIsParentFirst(t *testing.T) {
	eng := newSweepHarness(t, sinkNestedGroupYAML)
	sink := &recordingSink{}
	eng.SetTransitionSink(sink)

	eng.applyOutcome(context.Background(), eng.monitors["web"], eng.monitors["web"].cfg, base, check.Outcome{
		OK:      false,
		Class:   model.ResultUnreachable,
		Latency: time.Millisecond,
		Err:     "connection refused",
	})

	calls := sink.snapshot()
	var groups []string
	for _, c := range calls {
		if c.t.ResourceKind == model.KindGroup {
			groups = append(groups, c.t.ResourceID)
		}
	}
	if len(groups) != 2 {
		t.Fatalf("group sink calls = %v, want inner and outer", groups)
	}
	if groups[0] != "outer" || groups[1] != "inner" {
		t.Errorf("group sink order = %v, want outer before inner", groups)
	}
	if last := calls[len(calls)-1]; last.t.ResourceKind != model.KindMonitor {
		t.Errorf("last sink call = %s/%s, want the monitor after every group",
			last.t.ResourceKind, last.t.ResourceID)
	}
}
