package engine

// Final Phase 5 verification (tester, independent of the implementation tests).
// Covers the review blocker on weight evidence adoption, the state/sums pairing
// invariant over mixed child states, and hand-built configuration normalization.
// The reference table below is transcribed from docs/development/spec.md §6.2/§6.4, not
// imported from internal/eval.

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

func p5FinalApply(t *testing.T, eng *Engine, id string, ok bool) {
	t.Helper()
	class := model.ResultOK
	if !ok {
		class = model.ResultAssertionFailed
	}
	eng.applyOutcome(context.Background(), eng.monitors[id], eng.monitors[id].cfg, base, check.Outcome{
		OK: ok, Class: class, Latency: time.Millisecond,
	})
}

func p5FinalGroup(t *testing.T, eng *Engine, id string) GroupView {
	t.Helper()
	snap, err := eng.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return groupView(t, snap, id)
}

// p5FinalFailedGroupWrite is the review blocker: a group transition write fails
// after the child states moved, so the evaluated sums differ from the adopted
// state's evidence. The snapshot must keep the OLD state and the OLD evidence,
// not pair the old state with the new sums.
func TestP5FinalFailedGroupWriteKeepsOldStateAndEvidence(t *testing.T) {
	const yaml = `
risu:
  name: p5-final

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: a
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: b
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: c
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true

groups:
  - id: cluster
    policy: weighted
    quorum_threshold: 4
    degraded_floor: 1
    members: [a, b, c]
    weights:
      a: 3
      b: 1
      c: 1
`
	eng := newSweepHarness(t, yaml)

	// Establish an adopted UP state with evidence {available:4 unknown:1
	// total:5}: a and b are UP, c has never been observed.
	p5FinalApply(t, eng, "a", true)
	p5FinalApply(t, eng, "b", true)
	before := p5FinalGroup(t, eng, "cluster")
	if before.State != model.StateUp ||
		before.AvailableWeight != 4 || before.UnknownWeight != 1 || before.TotalWeight != 5 {
		t.Fatalf("precondition: cluster = %s {avail:%d unknown:%d total:%d}, want UP {4 1 5}",
			before.State, before.AvailableWeight, before.UnknownWeight, before.TotalWeight)
	}
	groupRowsBefore := len(transitionsOf(t, eng.st, model.KindGroup, "cluster"))
	if groupRowsBefore != 1 {
		t.Fatalf("precondition: group transition rows = %d, want 1", groupRowsBefore)
	}

	// Fail only the group write; the monitor's own UP→DOWN transition is still
	// allowed to commit, which is exactly the window the review found.
	boom := context.DeadlineExceeded
	failGroup := true
	apply := eng.applyTransition
	eng.applyTransition = func(ctx context.Context, tr model.Transition, work *store.SinkWork) (int64, error) {
		if tr.ResourceKind == model.KindGroup && failGroup {
			return 0, boom
		}
		return apply(ctx, tr, work)
	}

	// a (weight 3) goes DOWN: the evaluator now says DEGRADED with
	// {available:1 unknown:1 total:5}. The group write fails, so neither the
	// old state nor the old evidence may move.
	p5FinalApply(t, eng, "a", false)

	afterFail := p5FinalGroup(t, eng, "cluster")
	if afterFail.State != model.StateUp {
		t.Errorf("state after failed group write = %s, want the OLD UP state", afterFail.State)
	}
	if afterFail.AvailableWeight != 4 || afterFail.UnknownWeight != 1 || afterFail.TotalWeight != 5 {
		t.Errorf("evidence after failed group write = {avail:%d unknown:%d total:%d}, want the OLD {4 1 5}: "+
			"new sums must never be paired with the old state",
			afterFail.AvailableWeight, afterFail.UnknownWeight, afterFail.TotalWeight)
	}
	if got := len(transitionsOf(t, eng.st, model.KindGroup, "cluster")); got != groupRowsBefore {
		t.Errorf("group transition rows after failed write = %d, want %d (no transition)", got, groupRowsBefore)
	}
	// The monitor state did move: this isolates the group-adoption bug.
	if got := eng.monitors["a"].ms.State; got != model.StateDown {
		t.Errorf("monitor a state = %s, want DOWN: the failed write was the group's", got)
	}

	// A later evaluation whose state is unchanged must still refresh the
	// evidence, and must not write a transition. a recovers (UP again), then c
	// is observed UP: the group is UP throughout but the evidence moves from
	// {4 1 5} to {5 0 5}.
	p5FinalApply(t, eng, "a", true)
	p5FinalApply(t, eng, "c", true)

	refreshed := p5FinalGroup(t, eng, "cluster")
	if refreshed.State != model.StateUp {
		t.Errorf("state after unchanged-state refreshes = %s, want UP", refreshed.State)
	}
	if refreshed.AvailableWeight != 5 || refreshed.UnknownWeight != 0 || refreshed.TotalWeight != 5 {
		t.Errorf("evidence after unchanged-state refreshes = {avail:%d unknown:%d total:%d}, want {5 0 5}: "+
			"an unchanged state must still adopt its evaluation's evidence",
			refreshed.AvailableWeight, refreshed.UnknownWeight, refreshed.TotalWeight)
	}
	if got := len(transitionsOf(t, eng.st, model.KindGroup, "cluster")); got != groupRowsBefore {
		t.Errorf("group transition rows after unchanged-state refreshes = %d, want %d (no transition)", got, groupRowsBefore)
	}

	// Allow the write. a goes DOWN again: the group genuinely transitions to
	// DEGRADED with {2 0 5}; state and evidence must move together.
	failGroup = false
	p5FinalApply(t, eng, "a", false)

	committed := p5FinalGroup(t, eng, "cluster")
	if committed.State != model.StateDegraded {
		t.Errorf("state after committed transition = %s, want DEGRADED", committed.State)
	}
	if committed.AvailableWeight != 2 || committed.UnknownWeight != 0 || committed.TotalWeight != 5 {
		t.Errorf("evidence after committed transition = {avail:%d unknown:%d total:%d}, want {2 0 5}",
			committed.AvailableWeight, committed.UnknownWeight, committed.TotalWeight)
	}
	rows := transitionsOf(t, eng.st, model.KindGroup, "cluster")
	if len(rows) != groupRowsBefore+1 {
		t.Fatalf("group transition rows after committed transition = %d, want %d", len(rows), groupRowsBefore+1)
	}
	last := rows[len(rows)-1]
	if last.from.String != string(model.StateUp) || last.to != string(model.StateDegraded) {
		t.Errorf("last group transition = %q -> %q, want UP -> DEGRADED", last.from.String, last.to)
	}
}

// p5FinalReferenceWeighted is §6.2's WEIGHTED table plus §6.4's tolerance pass,
// written independently of internal/eval.
func p5FinalReferenceWeighted(available, unknown, total, threshold, floor int) model.State {
	if total == 0 {
		return model.StateDown
	}
	f := floor
	if f < 1 {
		f = 1
	}
	switch {
	case available >= threshold:
		return model.StateUp
	case available+unknown >= threshold:
		return model.StateUnknown
	case available >= f:
		return model.StateDegraded
	case available+unknown >= f:
		return model.StateUnknown
	default:
		return model.StateDown
	}
}

// p5FinalAssertWeightEvidence checks every WEIGHTED group in the snapshot
// against its child states, using the configured T/F. It fails if the state and
// sums are not from the same evaluation, or if weights and children disagree.
func p5FinalAssertWeightEvidence(t *testing.T, snap Snapshot, thresholds map[string][2]int) {
	t.Helper()
	states := make(map[string]model.State, len(snap.Monitors)+len(snap.Groups))
	for _, m := range snap.Monitors {
		states[m.ID] = m.State
	}
	for _, g := range snap.Groups {
		states[g.ID] = g.State
	}

	for _, g := range snap.Groups {
		// The weights map is the mirror of the enabled children, for every
		// policy (the API/panel rely on it).
		if len(g.Weights) != len(g.Children) {
			t.Errorf("group %s: len(Weights)=%d, len(Children)=%d", g.ID, len(g.Weights), len(g.Children))
		}
		for _, child := range g.Children {
			if _, ok := g.Weights[child]; !ok {
				t.Errorf("group %s: child %q is missing from Weights %v", g.ID, child, g.Weights)
			}
			if _, ok := states[child]; !ok {
				t.Errorf("group %s: child %q has no snapshot state", g.ID, child)
			}
		}
		if g.Policy != model.PolicyWeighted {
			continue
		}

		var avail, unknown, total int
		for _, child := range g.Children {
			w := g.Weights[child]
			total += w
			switch states[child] {
			case model.StateUp, model.StateDegraded:
				avail += w
			case model.StateUnknown:
				unknown += w
			}
		}
		if g.AvailableWeight != avail || g.UnknownWeight != unknown || g.TotalWeight != total {
			t.Errorf("group %s: snapshot evidence = {avail:%d unknown:%d total:%d}, but its children imply {%d %d %d}",
				g.ID, g.AvailableWeight, g.UnknownWeight, g.TotalWeight, avail, unknown, total)
			continue
		}
		tf, ok := thresholds[g.ID]
		if !ok {
			t.Fatalf("test bug: no thresholds for weighted group %s", g.ID)
		}
		if want := p5FinalReferenceWeighted(avail, unknown, total, tf[0], tf[1]); g.State != want {
			t.Errorf("group %s: state = %s, but §6.2 over its own sums gives %s (avail=%d unknown=%d total=%d T=%d F=%d)",
				g.ID, g.State, want, avail, unknown, total, tf[0], tf[1])
		}
	}
}

// TestP5FinalWeightEvidenceFollowsMixedChildStates drives a real engine/store
// through a nested WEIGHTED graph whose parent sees UP, DEGRADED, DOWN and
// UNKNOWN children in one evaluation. After every step the snapshot's state and
// sums must agree with each other and with the weights map.
func TestP5FinalWeightEvidenceFollowsMixedChildStates(t *testing.T) {
	const yaml = `
risu:
  name: p5-final

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: m1
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: m2
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: m3
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: m4
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: m5
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true

groups:
  - id: g_up
    policy: all
    members: [m1]

  - id: g_deg
    policy: weighted
    quorum_threshold: 3
    degraded_floor: 1
    members: [m2, m3]
    weights:
      m2: 2
      m3: 1

  - id: cluster
    policy: weighted
    quorum_threshold: 5
    degraded_floor: 2
    members: [g_up, g_deg, m4, m5]
    weights:
      g_up: 3
      g_deg: 2
      m4: 2
      m5: 1
`
	eng := newSweepHarness(t, yaml)
	thresholds := map[string][2]int{
		"g_deg":   {3, 1},
		"cluster": {5, 2},
	}

	check := func(label string) Snapshot {
		t.Helper()
		snap, err := eng.Snapshot(context.Background())
		if err != nil {
			t.Fatalf("%s: Snapshot: %v", label, err)
		}
		p5FinalAssertWeightEvidence(t, snap, thresholds)
		return snap
	}

	check("boot")

	steps := []struct {
		label string
		id    string
		ok    bool
	}{
		{"m1 UP", "m1", true},
		{"m2 UP", "m2", true},
		{"m3 DOWN (g_deg DEGRADED)", "m3", false},
		{"m4 DOWN (cluster sees all four child states)", "m4", false},
		{"m5 DOWN", "m5", false},
		{"m1 DOWN (cluster DEGRADED)", "m1", false},
		{"m2 DOWN (cluster DOWN)", "m2", false},
	}
	for _, step := range steps {
		p5FinalApply(t, eng, step.id, step.ok)
		check(step.label)
	}

	// Pin the mixed evaluation the invariant above covered: the parent saw an
	// UP child, a DEGRADED child, a DOWN child and an UNKNOWN child together.
	snap, err := eng.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	states := map[string]model.State{}
	for _, m := range snap.Monitors {
		states[m.ID] = m.State
	}
	for _, g := range snap.Groups {
		states[g.ID] = g.State
	}
	cluster := groupView(t, snap, "cluster")
	if cluster.State != model.StateDown || cluster.AvailableWeight != 0 ||
		cluster.UnknownWeight != 0 || cluster.TotalWeight != 8 {
		t.Errorf("final cluster = %s {avail:%d unknown:%d total:%d}, want DOWN {0 0 8}",
			cluster.State, cluster.AvailableWeight, cluster.UnknownWeight, cluster.TotalWeight)
	}
	if got := states["g_deg"]; got != model.StateDown {
		t.Errorf("final g_deg state = %s, want DOWN", got)
	}
}

// TestP5FinalMixedChildStatesWereActuallyMixed keeps the mixed-state claim
// honest: it re-runs only the prefix that produces one child of each state and
// asserts the set explicitly.
func TestP5FinalMixedChildStatesWereActuallyMixed(t *testing.T) {
	const yaml = `
risu:
  name: p5-final

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: m1
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: m2
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: m3
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: m4
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: m5
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true

groups:
  - id: g_up
    policy: all
    members: [m1]
  - id: g_deg
    policy: weighted
    quorum_threshold: 3
    degraded_floor: 1
    members: [m2, m3]
    weights: {m2: 2, m3: 1}
  - id: cluster
    policy: weighted
    quorum_threshold: 5
    degraded_floor: 2
    members: [g_up, g_deg, m4, m5]
    weights: {g_up: 3, g_deg: 2, m4: 2, m5: 1}
`
	eng := newSweepHarness(t, yaml)
	p5FinalApply(t, eng, "m1", true)
	p5FinalApply(t, eng, "m2", true)
	p5FinalApply(t, eng, "m3", false)
	p5FinalApply(t, eng, "m4", false)

	snap, err := eng.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	states := map[string]model.State{}
	for _, m := range snap.Monitors {
		states[m.ID] = m.State
	}
	for _, g := range snap.Groups {
		states[g.ID] = g.State
	}
	cluster := groupView(t, snap, "cluster")
	got := map[model.State]bool{}
	for _, child := range cluster.Children {
		got[states[child]] = true
	}
	for _, want := range []model.State{model.StateUp, model.StateDegraded, model.StateDown, model.StateUnknown} {
		if !got[want] {
			t.Errorf("cluster child states %v are missing %s", got, want)
		}
	}
	if cluster.State != model.StateUp || cluster.AvailableWeight != 5 ||
		cluster.UnknownWeight != 1 || cluster.TotalWeight != 8 {
		t.Errorf("mixed cluster = %s {avail:%d unknown:%d total:%d}, want UP {5 1 8}",
			cluster.State, cluster.AvailableWeight, cluster.UnknownWeight, cluster.TotalWeight)
	}
}

// TestP5FinalHandBuiltZeroWeightNormalized covers a manually constructed
// config (not through the loader): a zero member weight is the §6.2 "unset"
// default of 1, so the evaluation, snapshot sums and weights map must all say
// weight 1. A state computed over zero weights would report DOWN here.
func TestP5FinalHandBuiltZeroWeightNormalized(t *testing.T) {
	cfg := &config.Config{
		Risu: config.Risu{Concurrency: 8, ScriptConcurrency: 2},
		Monitors: []*config.Monitor{
			{ID: "a", Type: config.MonitorTypeHTTP, Enabled: true, HTTP: &config.HTTP{URL: "http://127.0.0.1:1/"}},
			{ID: "b", Type: config.MonitorTypeHTTP, Enabled: true, HTTP: &config.HTTP{URL: "http://127.0.0.1:1/"}},
		},
		Groups: []*config.Group{{
			ID:               "g",
			Policy:           model.PolicyWeighted,
			Enabled:          true,
			QuorumThreshold:  2,
			DegradedFloor:    1,
			DegradedFloorSet: true,
			Members: []config.Member{
				{ID: "a", Kind: model.KindMonitor, Weight: 0, Enabled: true},
				{ID: "b", Kind: model.KindMonitor, Weight: 0, Enabled: true},
			},
		}},
	}

	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	eng, err := New(cfg, db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Boot: both monitor states are UNKNOWN, so the only correct reading of two
	// default weight-1 children is {available:0 unknown:2 total:2}, UNKNOWN.
	boot := p5FinalGroup(t, eng, "g")
	wantWeights := map[string]int{"a": 1, "b": 1}
	if !reflect.DeepEqual(boot.Weights, wantWeights) {
		t.Errorf("boot Weights = %v, want %v (zero means unset, §6.2)", boot.Weights, wantWeights)
	}
	if boot.TotalWeight != 2 || boot.UnknownWeight != 2 || boot.AvailableWeight != 0 {
		t.Errorf("boot evidence = {avail:%d unknown:%d total:%d}, want {0 2 2}",
			boot.AvailableWeight, boot.UnknownWeight, boot.TotalWeight)
	}
	if boot.State != model.StateUnknown {
		t.Errorf("boot state = %s, want UNKNOWN", boot.State)
	}

	p5FinalApply(t, eng, "a", true)
	p5FinalApply(t, eng, "b", true)

	got := p5FinalGroup(t, eng, "g")
	if !reflect.DeepEqual(got.Weights, wantWeights) {
		t.Errorf("Weights = %v, want %v", got.Weights, wantWeights)
	}
	if got.State != model.StateUp {
		t.Errorf("state = %s, want UP: two weight-1 children with T=2 must meet quorum", got.State)
	}
	if got.AvailableWeight != 2 || got.UnknownWeight != 0 || got.TotalWeight != 2 {
		t.Errorf("evidence = {avail:%d unknown:%d total:%d}, want {2 0 2}: sums must use the same normalized weights",
			got.AvailableWeight, got.UnknownWeight, got.TotalWeight)
	}
}
