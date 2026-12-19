package engine

// Independent Phase 4 verification of the engine → notify ordering contract.
// It wires the REAL engine, REAL store, REAL notify.Manager and REAL
// Dispatcher: the destination seam is the only production path not replaced.
//
// The sink order is load-bearing, not cosmetic: the Manager writes the
// incident and the jobs synchronously, while the Dispatcher runs on another
// goroutine and may tick between two sink calls. If the inner group's job were
// enqueued before the outer group's incident existed, the dispatcher would see
// no covering incident and deliver it instead of rolling it up.

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/notify"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// orderYAML nests outer -> inner -> web and filters the destination to the
// inner group and the monitor, so the outer group's job is irrelevant to the
// dispatcher and cannot mask the roll-up decision under test.
const orderYAML = sinkNestedGroupYAML + `
notifications:
  coalesce_window: 1s
  rate_limit: 100
  rate_limit_window: 1h
  destinations:
    - id: hooks
      type: webhook
      url: http://127.0.0.1:1/hook
      allow_private: true
      resources: [inner, web]
`

// orderCheckingSink forwards to the real Manager and, after each durable
// write, ticks the real Dispatcher at the coalescing boundary. That is the
// worst-case interleaving a concurrent dispatcher can produce: it sees exactly
// the transitions the engine has committed so far.
type orderCheckingSink struct {
	mgr    *notify.Manager
	d      *notify.Dispatcher
	clk    clock.Clock
	window time.Duration
	after  func(model.Transition)
	err    error
}

// tickAtWindow advances the fake clock together with the tick label, then ticks
// at that instant. Tick's argument is only the due-job label; the wall-clock
// decisions (the coalescing window and the delivery timestamps) read the clock.
// Advancing only the label would leave the job inside its window and change
// which suppression the tick observes.
func tickAtWindow(ctx context.Context, clk clock.Clock, d *notify.Dispatcher, window time.Duration) error {
	at := clk.Now().Add(window)
	if fake, ok := clk.(*clock.Fake); ok {
		fake.SetWall(at)
	}
	return d.Tick(ctx, at)
}

func (s *orderCheckingSink) RecordTransition(ctx context.Context, t model.Transition, class model.ResultClass, diagnostic string) error {
	if err := s.mgr.RecordTransition(ctx, t, class, diagnostic); err != nil {
		return err
	}
	if s.after != nil {
		s.after(t)
	}
	if err := tickAtWindow(ctx, s.clk, s.d, s.window); err != nil {
		s.err = err
	}
	return nil
}

// TestPVEngineSinkGroupOrderCreatesOuterIncidentFirst drives a real monitor
// failure through the real engine and asserts three things together:
//
//  1. the sink order is outer group, inner group, then the monitor;
//  2. the outer incident exists before the inner group's job is dispatched;
//  3. that inner job is therefore rolled_up, and so is the monitor's.
//
// The dispatcher ticks after EVERY sink call. Removing the reversed sink order
// in reevaluateGroups makes call (2) inner-before-outer, at which point the
// inner job is enqueued with no open ancestor and this test fails on its job
// state. TestPVEngineSinkGroupOrderWrongControlBelow proves that failure mode.
func TestPVEngineSinkGroupOrderCreatesOuterIncidentFirst(t *testing.T) {
	eng := newSweepHarness(t, orderYAML)
	clk := eng.clk
	log := slog.New(slog.DiscardHandler)
	mgr := notify.NewManager(eng.cfg, eng.st, clk, log)
	d := notify.NewDispatcher(eng.cfg, eng.st, clk, log)

	var order []string
	sink := &orderCheckingSink{
		mgr:    mgr,
		d:      d,
		clk:    clk,
		window: eng.cfg.Notifications.CoalesceWindow,
		after: func(tr model.Transition) {
			order = append(order, string(tr.ResourceKind)+"/"+tr.ResourceID)
			if tr.ResourceKind == model.KindGroup && tr.ResourceID == "inner" {
				if _, open, err := eng.st.OpenIncidentFor(context.Background(), model.KindGroup, "outer"); err != nil || !open {
					t.Errorf("outer incident at inner sink call: open=%v err=%v (must already exist)", open, err)
				}
			}
		},
	}
	eng.SetTransitionSink(sink)

	eng.applyOutcome(context.Background(), eng.monitors["web"], eng.monitors["web"].cfg, base, check.Outcome{
		OK:      false,
		Class:   model.ResultUnreachable,
		Latency: time.Millisecond,
		Err:     "connection refused",
	})
	if sink.err != nil {
		t.Fatalf("dispatcher tick during the sink pass: %v", sink.err)
	}

	wantOrder := []string{"group/outer", "group/inner", "monitor/web"}
	if len(order) != len(wantOrder) {
		t.Fatalf("sink calls = %v, want %v", order, wantOrder)
	}
	for i := range wantOrder {
		if order[i] != wantOrder[i] {
			t.Fatalf("sink order = %v, want parent groups first and the monitor last (%v)", order, wantOrder)
		}
	}

	for _, res := range []struct {
		kind model.ResourceKind
		id   string
	}{
		{model.KindGroup, "outer"},
		{model.KindGroup, "inner"},
		{model.KindMonitor, "web"},
	} {
		if _, open, err := eng.st.OpenIncidentFor(context.Background(), res.kind, res.id); err != nil || !open {
			t.Errorf("%s/%s incident: open=%v err=%v, want an open incident", res.kind, res.id, open, err)
		}
	}

	// One job per destination-matching transition: inner then web. Both must
	// have been suppressed by the open ancestor incidents.
	rows, err := eng.st.ReadDB().QueryContext(context.Background(),
		`SELECT state FROM notification_jobs ORDER BY id`)
	if err != nil {
		t.Fatalf("query job states: %v", err)
	}
	defer rows.Close()
	var states []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan job state: %v", err)
		}
		states = append(states, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate job states: %v", err)
	}
	if len(states) != 2 || states[0] != store.JobRolledUp || states[1] != store.JobRolledUp {
		t.Errorf("job states = %v, want [rolled_up rolled_up] (inner and monitor covered by outer)", states)
	}
}

// TestPVEngineSinkGroupOrderWrongControlBelow is the falsification control for
// the test above: the same real Manager and Dispatcher, fed inner-before-outer
// and ticked after each write, do NOT roll the inner job up. The only
// difference from the passing test is the order the engine now supplies.
func TestPVEngineSinkGroupOrderWrongControlBelow(t *testing.T) {
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "control.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := writeConfig(t, orderYAML)
	log := slog.New(slog.DiscardHandler)
	mgr := notify.NewManager(cfg, db, clk, log)
	d := notify.NewDispatcher(cfg, db, clk, log)

	record := func(kind model.ResourceKind, id string) {
		mgr.RecordTransition(context.Background(), model.Transition{
			ResourceKind: kind,
			ResourceID:   id,
			FromState:    model.StateUp,
			ToState:      model.StateDown,
			At:           base,
			Cause:        model.CauseCheck,
		}, model.ResultUnreachable, "connection refused")
		if err := tickAtWindow(context.Background(), clk, d, cfg.Notifications.CoalesceWindow); err != nil {
			t.Fatalf("Tick: %v", err)
		}
	}

	// Wrong order: the child group is recorded before its parent.
	record(model.KindGroup, "inner")
	record(model.KindGroup, "outer")
	record(model.KindMonitor, "web")

	var state string
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT state FROM notification_jobs ORDER BY id LIMIT 1`).Scan(&state); err != nil {
		t.Fatalf("read inner job state: %v", err)
	}
	if state == store.JobRolledUp {
		t.Fatalf("inner job state with reversed sink order = %q; the parent-first assertion would be vacuous", state)
	}
}
