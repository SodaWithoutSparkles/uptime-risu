package engine

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// weightedYAML is a WEIGHTED group over three monitors with weights a=3, b=1,
// c=1, quorum_threshold T=4 and degraded_floor F=1 (§6.2). Σw = 5, so a quorum
// of 4 needs the high-weight child plus one other, and the floor of 1 is met by
// any single enabled child.
const weightedYAML = `
risu:
  name: engine-test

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

// TestSnapshotReportsWeightedEvidence covers the snapshot weight evidence of
// §6.2/§6.4: the per-child weights and the three weight sums a panel needs to
// verify a WEIGHTED verdict. The engine is driven directly through applyOutcome
// with a real store, so the sums change exactly as children fail and recover,
// and every snapshot pairs the sums with the state of the same evaluation.
func TestSnapshotReportsWeightedEvidence(t *testing.T) {
	eng := newSweepHarness(t, weightedYAML)
	ctx := context.Background()

	apply := func(id string, ok bool) {
		t.Helper()
		class := model.ResultOK
		if !ok {
			class = model.ResultAssertionFailed
		}
		eng.applyOutcome(ctx, eng.monitors[id], eng.monitors[id].cfg, base, check.Outcome{
			OK: ok, Class: class, Latency: time.Millisecond,
		})
	}
	view := func() GroupView {
		t.Helper()
		snap, err := eng.Snapshot(ctx)
		if err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		return groupView(t, snap, "cluster")
	}

	// The boot evaluation already reports the configured weights and the full
	// total: every child is UNKNOWN, so nothing is available yet.
	got := view()
	if want := map[string]int{"a": 3, "b": 1, "c": 1}; !reflect.DeepEqual(got.Weights, want) {
		t.Errorf("Weights = %v, want %v", got.Weights, want)
	}
	if got.TotalWeight != 5 || got.AvailableWeight != 0 || got.UnknownWeight != 5 {
		t.Fatalf("boot weights = {available:%d unknown:%d total:%d}, want {0 5 5}",
			got.AvailableWeight, got.UnknownWeight, got.TotalWeight)
	}
	if got.State != model.StateUnknown {
		t.Errorf("boot state = %s, want UNKNOWN", got.State)
	}

	// Every child UP: the whole 5 of weight is available and quorum T = 4 holds.
	apply("a", true)
	apply("b", true)
	apply("c", true)
	got = view()
	if got.State != model.StateUp || got.AvailableWeight != 5 || got.UnknownWeight != 0 || got.TotalWeight != 5 {
		t.Fatalf("all UP: %+v, want UP {available:5 unknown:0 total:5}", got)
	}

	// The high-weight child fails: 1 + 1 = 2 is below T = 4 but at or above
	// F = 1, so the group is DEGRADED and the sums track the failure.
	apply("a", false)
	got = view()
	if got.State != model.StateDegraded || got.AvailableWeight != 2 || got.UnknownWeight != 0 || got.TotalWeight != 5 {
		t.Fatalf("a DOWN: %+v, want DEGRADED {available:2 unknown:0 total:5}", got)
	}

	// One more low-weight failure leaves a single unit of weight: still the
	// floor, still DEGRADED.
	apply("b", false)
	got = view()
	if got.State != model.StateDegraded || got.AvailableWeight != 1 || got.UnknownWeight != 0 || got.TotalWeight != 5 {
		t.Fatalf("a+b DOWN: %+v, want DEGRADED {available:1 unknown:0 total:5}", got)
	}

	// The last child fails: no weight is available, below F = 1, so DOWN.
	apply("c", false)
	got = view()
	if got.State != model.StateDown || got.AvailableWeight != 0 || got.UnknownWeight != 0 || got.TotalWeight != 5 {
		t.Fatalf("all DOWN: %+v, want DOWN {available:0 unknown:0 total:5}", got)
	}

	// Recovery restores weight, not count: the lone 3-weight child is at or
	// above the floor but below quorum, so DEGRADED, with the sums from the
	// same evaluation as the state.
	apply("a", true)
	got = view()
	if got.State != model.StateDegraded || got.AvailableWeight != 3 || got.UnknownWeight != 0 || got.TotalWeight != 5 {
		t.Fatalf("a UP: %+v, want DEGRADED {available:3 unknown:0 total:5}", got)
	}

	// One more recovery reaches quorum T = 4 again — the point is that it is
	// the weights, not the child count (2 of 3 children is not quorum by count
	// alone), that decides.
	apply("b", true)
	got = view()
	if got.State != model.StateUp || got.AvailableWeight != 4 || got.UnknownWeight != 0 || got.TotalWeight != 5 {
		t.Fatalf("a+b UP: %+v, want UP {available:4 unknown:0 total:5}", got)
	}
}

// TestSnapshotWeightExcludesDisabledChild covers §5.4.5/§6.2: a disabled child
// is EXCLUDED, so it is absent from the snapshot's weights and its configured
// weight (10, far more than the enabled total) contributes nothing to any sum.
func TestSnapshotWeightExcludesDisabledChild(t *testing.T) {
	eng := newSweepHarness(t, `
risu:
  name: engine-test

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
    enabled: false
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: c
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true

groups:
  - id: cluster
    policy: weighted
    quorum_threshold: 2
    members: [a, b, c]
    weights:
      a: 1
      b: 10
      c: 1
`)
	snap, err := eng.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	got := groupView(t, snap, "cluster")

	if want := map[string]int{"a": 1, "c": 1}; !reflect.DeepEqual(got.Weights, want) {
		t.Errorf("Weights = %v, want %v: the disabled child must be excluded (§5.4.5)", got.Weights, want)
	}
	if _, ok := got.Weights["b"]; ok {
		t.Error("Weights contains the disabled child b")
	}
	if got.TotalWeight != 2 {
		t.Errorf("TotalWeight = %d, want 2: the disabled child's weight 10 must not count", got.TotalWeight)
	}
	if got.AvailableWeight != 0 || got.UnknownWeight != 2 {
		t.Errorf("weights = {available:%d unknown:%d}, want {0 2}", got.AvailableWeight, got.UnknownWeight)
	}
	if !reflect.DeepEqual(got.Children, []string{"a", "c"}) {
		t.Errorf("Children = %v, want [a c]: the weights map must mirror the enabled members", got.Children)
	}
}
