package engine

// Phase 5 engine policy matrix. These tests wire the REAL engine and REAL store
// (newSweepHarness) and drive them exclusively through applyOutcome, so no
// scheduler loop runs and every state change is deterministic. Each scenario
// gets a fresh harness. The assertions are on the §6.2 policy tables, the §6.2.1
// floor collapse and the §6.4 tolerance pass, read back through eng.Snapshot and
// the unified transitions table (§6.6) — never on the evaluator's internals.

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// policyScenario is the shared fixture driver: one real engine and store, with
// group evaluation driven only by monitor outcomes.
type policyScenario struct {
	t   *testing.T
	eng *Engine
	ctx context.Context
}

func newPolicyScenario(t *testing.T, yaml string) *policyScenario {
	t.Helper()
	return &policyScenario{t: t, eng: newSweepHarness(t, yaml), ctx: context.Background()}
}

// apply drives one monitor outcome through the real apply path (§2.2 steps 5–6):
// the result is recorded, the monitor's state machine is stepped and every
// ancestor group is reevaluated in child-before-parent order. The fixture
// thresholds are 1, so one outcome decides the monitor's state (fail-loud,
// §5.4.2).
func (s *policyScenario) apply(id string, ok bool) {
	s.t.Helper()
	class := model.ResultOK
	if !ok {
		class = model.ResultAssertionFailed
	}
	s.eng.applyOutcome(s.ctx, s.eng.monitors[id], s.eng.monitors[id].cfg, base, check.Outcome{
		OK: ok, Class: class, Latency: time.Millisecond,
	})
}

// bringUp applies one successful outcome per id, in argument order.
func (s *policyScenario) bringUp(ids ...string) {
	s.t.Helper()
	for _, id := range ids {
		s.apply(id, true)
	}
}

// group reads one group's entry from the live snapshot (§10.2).
func (s *policyScenario) group(id string) GroupView {
	s.t.Helper()
	snap, err := s.eng.Snapshot(s.ctx)
	if err != nil {
		s.t.Fatalf("Snapshot: %v", err)
	}
	return groupView(s.t, snap, id)
}

// assertState pins one group's state and returns the snapshot entry it read.
func (s *policyScenario) assertState(id string, want model.State) GroupView {
	s.t.Helper()
	got := s.group(id)
	if got.State != want {
		s.t.Fatalf("group %s state = %s, want %s (§6.2)", id, got.State, want)
	}
	return got
}

// groupEdges returns the (from, to) pair of every committed transition of one
// group, in commit order. from is "" for a first (no predecessor) row (§6.6).
func (s *policyScenario) groupEdges(id string) [][2]string {
	s.t.Helper()
	rows := transitionsOf(s.t, s.eng.st, model.KindGroup, id)
	out := make([][2]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, [2]string{r.from.String, r.to})
	}
	return out
}

// assertEdges pins the whole committed transition history of one group, which
// is how the tests show which band edges were crossed and in what order.
func (s *policyScenario) assertEdges(id string, want [][2]string) {
	s.t.Helper()
	got := s.groupEdges(id)
	if !reflect.DeepEqual(got, want) {
		s.t.Errorf("group %s transitions = %v, want %v (§6.2, §6.6)", id, got, want)
	}
}

// lastTransition returns the newest committed transition of one group.
func (s *policyScenario) lastTransition(id string) transitionRow {
	s.t.Helper()
	rows := transitionsOf(s.t, s.eng.st, model.KindGroup, id)
	if len(rows) == 0 {
		s.t.Fatalf("group %s has no committed transition", id)
	}
	return rows[len(rows)-1]
}

// assertNoDegradedTransition fails when a policy that must be binary emitted a
// DEGRADED row of its own (§6.2.1 collapse, invariant 8).
func (s *policyScenario) assertNoDegradedTransition(id string) {
	s.t.Helper()
	for _, e := range s.groupEdges(id) {
		if e[1] == string(model.StateDegraded) {
			s.t.Errorf("group %s emitted a DEGRADED transition with its band collapsed: %v (§6.2.1)", id, e)
		}
	}
}

// pmHeader, pmMonitors and pmConfig compose every fixture. The four monitors
// never run a check in these tests — applyOutcome supplies the outcome — so the
// URL is a placeholder and the extra monitors not named by a group are inert.
const pmHeader = `
risu:
  name: policy-matrix-test

defaults:
  interval: 30s
  timeout: 2s
`

const pmMonitors = `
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
  - id: web
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
`

func pmConfig(groups string) string { return pmHeader + pmMonitors + groups }

// TestPolicyMatrixQuorumBand walks the §6.2 QUORUM table over three enabled
// children with k = 2 and the default floor f = 1: k decides UP, then f decides
// the DEGRADED band, then nothing is available and the group is DOWN.
func TestPolicyMatrixQuorumBand(t *testing.T) {
	s := newPolicyScenario(t, pmConfig(`
groups:
  - id: cluster
    policy: quorum
    quorum_threshold: 2
    members: [a, b, c]
`))

	// Two of three UP reaches k, so the group leaves its boot UNKNOWN.
	s.bringUp("a", "b", "c")
	s.assertState("cluster", model.StateUp)
	s.assertEdges("cluster", [][2]string{{"", string(model.StateUp)}})

	// available = 2 = k: still UP. Lost redundancy is not degradation until it
	// crosses the quorum threshold.
	s.apply("a", false)
	s.assertState("cluster", model.StateUp)
	s.assertEdges("cluster", [][2]string{{"", string(model.StateUp)}})

	// available = 1: below k, at or above f = 1 → DEGRADED.
	s.apply("b", false)
	s.assertState("cluster", model.StateDegraded)

	// available = 0: below f → DOWN.
	s.apply("c", false)
	s.assertState("cluster", model.StateDown)
	s.assertEdges("cluster", [][2]string{
		{"", string(model.StateUp)},
		{string(model.StateUp), string(model.StateDegraded)},
		{string(model.StateDegraded), string(model.StateDown)},
	})

	// Recovery retraces the same band upwards and ends at UP.
	s.bringUp("c")
	s.assertState("cluster", model.StateDegraded)
	s.bringUp("b", "a")
	s.assertState("cluster", model.StateUp)
	s.assertEdges("cluster", [][2]string{
		{"", string(model.StateUp)},
		{string(model.StateUp), string(model.StateDegraded)},
		{string(model.StateDegraded), string(model.StateDown)},
		{string(model.StateDown), string(model.StateDegraded)},
		{string(model.StateDegraded), string(model.StateUp)},
	})
}

// TestPolicyMatrixQuorumCollapsedFloor covers §6.2.1: f == k collapses the
// DEGRADED band, so the quorum policy emits only UP, UNKNOWN and DOWN. The same
// one-of-three input that is DEGRADED at the default floor is DOWN here.
func TestPolicyMatrixQuorumCollapsedFloor(t *testing.T) {
	s := newPolicyScenario(t, pmConfig(`
groups:
  - id: cluster
    policy: quorum
    quorum_threshold: 2
    degraded_floor: 2
    members: [a, b, c]
`))

	s.bringUp("a", "b", "c")
	s.assertState("cluster", model.StateUp)

	// available = 2 = k: still UP.
	s.apply("a", false)
	s.assertState("cluster", model.StateUp)

	// available = 1: below k and below f = k, so DOWN directly.
	s.apply("b", false)
	s.assertState("cluster", model.StateDown)
	s.assertEdges("cluster", [][2]string{
		{"", string(model.StateUp)},
		{string(model.StateUp), string(model.StateDown)},
	})
	s.assertNoDegradedTransition("cluster")
}

// TestPolicyMatrixWeightedUsesWeightsNotCounts covers §6.2 WEIGHTED: the verdict
// is a sum of weights, not a count of children. Weights are {a:3, b:1, c:1},
// T = 3, F = 1 (total weight 5).
func TestPolicyMatrixWeightedUsesWeightsNotCounts(t *testing.T) {
	s := newPolicyScenario(t, pmConfig(`
groups:
  - id: cluster
    policy: weighted
    quorum_threshold: 3
    degraded_floor: 1
    members: [a, b, c]
    weights:
      a: 3
      b: 1
      c: 1
`))

	s.bringUp("a", "b", "c")
	s.assertState("cluster", model.StateUp)

	// a alone carries 3 units. Its failure leaves 2 < T but >= F = 1, so the
	// group is DEGRADED.
	s.apply("a", false)
	if got := s.assertState("cluster", model.StateDegraded); got.AvailableWeight != 2 {
		t.Errorf("AvailableWeight = %d, want 2 after a (weight 3) fails (§6.2)", got.AvailableWeight)
	}

	// Restore a, then fail BOTH low-weight children: two children down, but
	// only two weight units lost. 5 − 1 − 1 = 3 = T, so the group is UP — the
	// weight, not the child count, decides.
	s.apply("a", true)
	s.apply("b", false)
	s.apply("c", false)
	if got := s.assertState("cluster", model.StateUp); got.AvailableWeight != 3 {
		t.Errorf("AvailableWeight = %d, want 3 = T with b and c down (§6.2)", got.AvailableWeight)
	}
}

// TestPolicyMatrixWeightedCollapsedFloor covers §6.2.1 for WEIGHTED: F == T
// removes the group's own DEGRADED band, so a weight below T is DOWN directly.
func TestPolicyMatrixWeightedCollapsedFloor(t *testing.T) {
	s := newPolicyScenario(t, pmConfig(`
groups:
  - id: cluster
    policy: weighted
    quorum_threshold: 3
    degraded_floor: 3
    members: [a, b, c]
    weights:
      a: 3
      b: 1
      c: 1
`))

	s.bringUp("a", "b", "c")
	s.assertState("cluster", model.StateUp)

	// a down leaves 2 < T = 3 and < F = 3, so DOWN directly. With F = 1 the
	// same input would be DEGRADED (TestPolicyMatrixWeightedUsesWeightsNotCounts).
	s.apply("a", false)
	s.assertState("cluster", model.StateDown)
	s.assertNoDegradedTransition("cluster")
}

// pmNestedConfig is the nested fixture of §6.4: inner ANY over [a,b,c] (an
// inherent DEGRADED band) and outer ALL over [inner, web]. extra appends an
// outer-level key such as a tolerate_degraded line.
func pmNestedConfig(extra string) string {
	return pmConfig(`
groups:
  - id: inner
    policy: any
    members: [a, b, c]

  - id: outer
    policy: all
    members: [inner, web]` + extra)
}

// TestPolicyMatrixNestedPropagation covers §6.4 across a group boundary: a
// monitor failure degrades the inner group, and the outer ALL group decides
// whether to absorb that degradation (default, unlimited) or refuse it
// (tolerate_degraded: 0). The transitions of both groups land in the one unified
// table (§6.6), the child group's row committed before its parent's.
func TestPolicyMatrixNestedPropagation(t *testing.T) {
	t.Run("default tolerance absorbs the degraded child", func(t *testing.T) {
		s := newPolicyScenario(t, pmNestedConfig(""))
		s.bringUp("a", "b", "c", "web")
		s.assertState("inner", model.StateUp)
		s.assertState("outer", model.StateUp)

		s.apply("a", false)
		s.assertState("inner", model.StateDegraded)

		// outer: ALL evaluates normally with DEGRADED counted as available
		// (§6.3), and the omitted tolerance is unlimited (§6.4), so it is UP.
		got := s.assertState("outer", model.StateUp)
		if got.TolerateDegraded != nil {
			t.Errorf("TolerateDegraded = %v, want nil (unlimited, §6.4)", *got.TolerateDegraded)
		}
		if got.DegradedChildren != 1 {
			t.Errorf("outer DegradedChildren = %d, want 1 (§6.4)", got.DegradedChildren)
		}

		inner := s.lastTransition("inner")
		if inner.from.String != string(model.StateUp) || inner.to != string(model.StateDegraded) {
			t.Errorf("inner transition = %q → %s, want UP → DEGRADED (§6.4)", inner.from.String, inner.to)
		}
	})

	t.Run("tolerate_degraded 0 refuses it", func(t *testing.T) {
		s := newPolicyScenario(t, pmNestedConfig("\n    tolerate_degraded: 0\n"))
		s.bringUp("a", "b", "c", "web")
		s.assertState("inner", model.StateUp)
		s.assertState("outer", model.StateUp)

		s.apply("a", false)
		s.assertState("inner", model.StateDegraded)
		got := s.assertState("outer", model.StateDegraded)
		if got.TolerateDegraded == nil || *got.TolerateDegraded != 0 {
			t.Errorf("outer TolerateDegraded = %v, want 0 (§6.4)", got.TolerateDegraded)
		}
		if got.DegradedChildren != 1 {
			t.Errorf("outer DegradedChildren = %d, want 1 (§6.4)", got.DegradedChildren)
		}

		// One pass moved both groups, and both rows are in the unified table
		// tagged resource_kind = group (§6.6). The child group is committed
		// before its parent, so the parent evaluated the child's new state.
		inner := s.lastTransition("inner")
		outer := s.lastTransition("outer")
		if inner.from.String != string(model.StateUp) || inner.to != string(model.StateDegraded) {
			t.Errorf("inner transition = %q → %s, want UP → DEGRADED", inner.from.String, inner.to)
		}
		if outer.from.String != string(model.StateUp) || outer.to != string(model.StateDegraded) {
			t.Errorf("outer transition = %q → %s, want UP → DEGRADED", outer.from.String, outer.to)
		}
		if inner.id >= outer.id {
			t.Errorf("inner transition id %d >= outer transition id %d: a child group must be committed before its parent (§6.6)",
				inner.id, outer.id)
		}
		if kinds := queryInt(t, s.eng.st, `SELECT COUNT(DISTINCT resource_kind) FROM transitions`); kinds != 2 {
			t.Errorf("transitions contains %d resource kinds, want 2 (monitors and groups share one table, §6.6)", kinds)
		}
	})
}

// TestPolicyMatrixFloorToleranceIndependence covers §6.2.1's last paragraph and
// §6.4: the outer floor governs only the DEGRADED band the group's own policy
// emits, while tolerate_degraded governs how much of a child's degradation it
// absorbs. A collapsed floor must not suppress the child's DEGRADED.
func TestPolicyMatrixFloorToleranceIndependence(t *testing.T) {
	// inner ANY over [a,b] carries a DEGRADED band; outer ALL over [inner, web]
	// sits at degraded_floor = 2 = n, so its own band is collapsed.
	outer := func(tolerance string) string {
		return pmConfig(`
groups:
  - id: inner
    policy: any
    members: [a, b]

  - id: outer
    policy: all
    degraded_floor: 2
    members: [inner, web]` + tolerance)
	}

	// degradedChild brings the graph UP and then fails a, so inner is DEGRADED
	// (u = 1 of n = 2). Both subtests share this setup and differ only in the
	// outer tolerance.
	degradedChild := func(t *testing.T, tolerance string) *policyScenario {
		t.Helper()
		s := newPolicyScenario(t, outer(tolerance))
		s.bringUp("a", "b", "web")
		s.assertState("inner", model.StateUp)
		s.assertState("outer", model.StateUp)
		s.apply("a", false)
		s.assertState("inner", model.StateDegraded)
		return s
	}

	t.Run("tolerate_degraded 0 still yields outer DEGRADED", func(t *testing.T) {
		// The strict tolerance reaches DEGRADED even though the outer floor is
		// at its quorum threshold (§6.2.1, §6.4).
		s := degradedChild(t, "\n    tolerate_degraded: 0\n")
		got := s.assertState("outer", model.StateDegraded)
		if got.DegradedFloor != 2 {
			t.Errorf("outer DegradedFloor = %d, want 2 = n (§6.2.1)", got.DegradedFloor)
		}
		if got.DegradedChildren != 1 {
			t.Errorf("outer DegradedChildren = %d, want 1", got.DegradedChildren)
		}
	})

	t.Run("generous tolerance leaves outer UP", func(t *testing.T) {
		s := degradedChild(t, "\n    tolerate_degraded: 2\n")
		got := s.assertState("outer", model.StateUp)
		if got.DegradedChildren != 1 {
			t.Errorf("outer DegradedChildren = %d, want 1: tolerance is a presentation allowance, not a hidden count (§6.4)", got.DegradedChildren)
		}
	})
}

// TestPolicyMatrixSharedChildOneTransitionPerParent covers §6.1 and invariant 9:
// a monitor may have more than one parent, and one change must produce exactly
// one transition row per parent, evaluated identically for each.
func TestPolicyMatrixSharedChildOneTransitionPerParent(t *testing.T) {
	s := newPolicyScenario(t, pmConfig(`
groups:
  - id: g1
    policy: any
    members: [a, b]

  - id: g2
    policy: any
    members: [a, c]
`))

	s.bringUp("a", "b", "c")
	s.assertState("g1", model.StateUp)
	s.assertState("g2", model.StateUp)

	before1 := len(s.groupEdges("g1"))
	before2 := len(s.groupEdges("g2"))

	// The shared child fails: both parents move UP → DEGRADED in one pass.
	s.apply("a", false)
	g1 := s.assertState("g1", model.StateDegraded)
	g2 := s.assertState("g2", model.StateDegraded)
	if g1.State != g2.State {
		t.Errorf("shared child evaluated differently for its parents: g1 %s, g2 %s (invariant 9)", g1.State, g2.State)
	}

	for _, tc := range []struct {
		id     string
		before int
	}{{"g1", before1}, {"g2", before2}} {
		edges := s.groupEdges(tc.id)
		if len(edges) != tc.before+1 {
			t.Fatalf("%s transitions = %d, want %d: exactly one row per parent for the change (§6.1, §6.6)",
				tc.id, len(edges), tc.before+1)
		}
		if last := edges[len(edges)-1]; last != [2]string{string(model.StateUp), string(model.StateDegraded)} {
			t.Errorf("%s transition = %v, want UP → DEGRADED", tc.id, last)
		}
	}
	// The whole change is exactly two group rows: one per parent, no duplicate.
	if got, want := queryInt(t, s.eng.st, `SELECT COUNT(*) FROM transitions WHERE resource_kind = ?`, string(model.KindGroup)), before1+before2+2; got != want {
		t.Errorf("group transitions = %d, want %d: one per parent for the shared child's change (§6.1)", got, want)
	}
}
