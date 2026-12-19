package engine

// Independent Phase 5 verification (tester). These tests are written from the
// normative tables in docs/development/spec.md §6.2/§6.2.1/§6.3/§6.4/§6.7 and §14.1, not
// from the project's own expected values. They drive the REAL engine and REAL
// store through the real apply path (applyOutcome) and assert:
//
//   - the snapshot's WEIGHTED weight evidence (weights map + the three sums) in
//     every group state, with EXCLUDED children excluded and default weight 1;
//   - a table-driven sweep of the real engine over every child-state vector for
//     QUORUM and WEIGHTED at the default floor, the collapsed floor, and an
//     interior floor, against an independently written reference evaluator.
//
// Nothing here calls internal/eval.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// ---------------------------------------------------------------------------
// Independent reference evaluator, transcribed from §6.2/§6.2.1/§6.4.
// ---------------------------------------------------------------------------

type p5Child struct {
	state  model.State
	weight int
}

// p5Reference computes the group state from the SPEC text alone. It deliberately
// does not share code with internal/eval.
func p5Reference(policy model.Policy, threshold, floor int, tolerate *int, children []p5Child) model.State {
	n, u, g, x := 0, 0, 0, 0
	wAvail, wKnown := 0, 0
	for _, c := range children {
		n++
		switch c.state {
		case model.StateUp:
			u++
			wAvail += c.weight
			wKnown += c.weight
		case model.StateDegraded:
			g++
			wAvail += c.weight
			wKnown += c.weight
		case model.StateUnknown:
			x++
			wKnown += c.weight
		}
	}
	if floor < 1 {
		floor = 1 // §6.2.1: default floor is 1
	}

	var st model.State
	switch policy {
	case model.PolicyQuorum:
		// §6.2 QUORUM table.
		switch {
		case n == 0:
			st = model.StateDown
		case u+g >= threshold:
			st = model.StateUp
		case u+g+x >= threshold:
			st = model.StateUnknown
		case u+g >= floor:
			st = model.StateDegraded
		case u+g+x >= floor:
			st = model.StateUnknown
		default:
			st = model.StateDown
		}
	case model.PolicyWeighted:
		// §6.2 WEIGHTED table, in weight units.
		switch {
		case n == 0:
			st = model.StateDown
		case wAvail >= threshold:
			st = model.StateUp
		case wKnown >= threshold:
			st = model.StateUnknown
		case wAvail >= floor:
			st = model.StateDegraded
		case wKnown >= floor:
			st = model.StateUnknown
		default:
			st = model.StateDown
		}
	default:
		panic("p5Reference only covers QUORUM and WEIGHTED")
	}
	// §6.4 tolerance pass: only lowers UP, never manufactures a verdict.
	if tolerate != nil && g > *tolerate && st == model.StateUp {
		st = model.StateDegraded
	}
	return st
}

// ---------------------------------------------------------------------------
// Shared fixtures / drivers.
// ---------------------------------------------------------------------------

const p5Header = `
risu:
  name: phase5-verify

defaults:
  interval: 30s
  timeout: 2s
`

func p5Monitors(ids ...string) string {
	var b strings.Builder
	b.WriteString("monitors:\n")
	for _, id := range ids {
		fmt.Fprintf(&b, "  - id: %s\n    type: http\n    url: http://127.0.0.1:1/health\n    allow_private: true\n", id)
	}
	return b.String()
}

// p5Apply drives one monitor outcome through the real apply path (§2.2 step 6).
func p5Apply(t *testing.T, eng *Engine, id string, ok bool) {
	t.Helper()
	class := model.ResultOK
	if !ok {
		class = model.ResultAssertionFailed
	}
	eng.applyOutcome(context.Background(), eng.monitors[id], eng.monitors[id].cfg, base, check.Outcome{
		OK: ok, Class: class, Latency: time.Millisecond,
	})
}

func p5Snapshot(t *testing.T, eng *Engine) Snapshot {
	t.Helper()
	snap, err := eng.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return snap
}

// p5ResourceState reads a monitor's or group's state out of the snapshot.
func p5ResourceState(t *testing.T, snap Snapshot, id string) model.State {
	t.Helper()
	for _, m := range snap.Monitors {
		if m.ID == id {
			return m.State
		}
	}
	for _, g := range snap.Groups {
		if g.ID == id {
			return g.State
		}
	}
	t.Fatalf("resource %q is not in the snapshot", id)
	return ""
}

// ---------------------------------------------------------------------------
// Item 1 — snapshot weight evidence in every state.
// ---------------------------------------------------------------------------

// The outer WEIGHTED group has mixed weights: a=3, inner=2, b and c unset
// (default weight 1), and a disabled child z with weight 99. Σw over the FOUR
// enabled children is 3+1+1+2 = 7; z is EXCLUDED and must contribute nothing.
const p5EvidenceConfig = p5Header + `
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
  - id: p
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: q
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: z
    type: http
    enabled: false
    url: http://127.0.0.1:1/health
    allow_private: true

groups:
  - id: inner
    policy: any
    members: [p, q]

  - id: outer
    policy: weighted
    quorum_threshold: 6
    degraded_floor: 2
    members: [a, b, c, inner, z]
    weights:
      a: 3
      inner: 2
      z: 99
`

// TestPhase5VerifyWeightEvidence covers the snapshot weight evidence in every
// state: UP, DEGRADED, UNKNOWN and DOWN. The sums the snapshot reports must equal
// the sums the §6.2 WEIGHTED table uses, recomputed independently from the
// children's own reported states and the per-child weights, with the disabled
// child z absent from both the weights map and the sums.
func TestPhase5VerifyWeightEvidence(t *testing.T) {
	// Each case builds a fresh engine (states only move forward), drives the
	// children to the states named, and expects the outer group's own state.
	cases := []struct {
		name    string
		up      []string
		down    []string
		want    model.State
		wantSum [3]int // available, unknown, total
	}{
		{
			// a,b,c UP and inner UP (p,q UP): 3+1+1+2 = 7 >= T = 6.
			name: "UP", up: []string{"a", "b", "c", "p", "q"}, down: nil,
			want: model.StateUp, wantSum: [3]int{7, 0, 7},
		},
		{
			// a DOWN (0), b,c UP (1+1), inner DEGRADED (p UP, q DOWN -> 2).
			// available = 4 < T = 6 and >= F = 2 -> DEGRADED.
			name: "DEGRADED", up: []string{"b", "c", "p"}, down: []string{"a", "q"},
			want: model.StateDegraded, wantSum: [3]int{4, 0, 7},
		},
		{
			// a DOWN (0), inner DOWN (p,q DOWN -> 0), b,c never observed
			// (UNKNOWN -> 1+1). available = 0 < F = 2 but available+unknown = 2
			// >= F -> UNKNOWN.
			name: "UNKNOWN", down: []string{"a", "p", "q"},
			want: model.StateUnknown, wantSum: [3]int{0, 2, 7},
		},
		{
			// Everything enabled DOWN: available = 0, unknown = 0 -> DOWN.
			name: "DOWN", down: []string{"a", "b", "c", "p", "q"},
			want: model.StateDown, wantSum: [3]int{0, 0, 7},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newSweepHarness(t, p5EvidenceConfig)
			for _, id := range tc.up {
				p5Apply(t, eng, id, true)
			}
			for _, id := range tc.down {
				p5Apply(t, eng, id, false)
			}
			snap := p5Snapshot(t, eng)
			got := groupView(t, snap, "outer")

			if got.State != tc.want {
				t.Fatalf("outer state = %s, want %s (§6.2 WEIGHTED, §6.2.1)", got.State, tc.want)
			}

			// The weights map mirrors the enabled members: a=3, b=1, c=1,
			// inner=2; z is EXCLUDED and absent (§5.4.5, §6.2).
			wantWeights := map[string]int{"a": 3, "b": 1, "c": 1, "inner": 2}
			if len(got.Weights) != len(wantWeights) {
				t.Fatalf("outer Weights = %v, want %v", got.Weights, wantWeights)
			}
			for k, v := range wantWeights {
				if got.Weights[k] != v {
					t.Errorf("outer Weights[%q] = %d, want %d", k, got.Weights[k], v)
				}
			}
			if _, ok := got.Weights["z"]; ok {
				t.Errorf("outer Weights contains the disabled child z: %v (§5.4.5)", got.Weights)
			}

			// Recompute the sums from the children's own reported states.
			var wantAvail, wantUnknown, wantTotal int
			for _, id := range []string{"a", "b", "c", "inner", "z"} {
				if id == "z" {
					continue // EXCLUDED
				}
				w := got.Weights[id] // 1 when unset, per §6.2
				st := p5ResourceState(t, snap, id)
				wantTotal += w
				switch st {
				case model.StateUp, model.StateDegraded:
					wantAvail += w
				case model.StateUnknown:
					wantUnknown += w
				}
			}
			if got.AvailableWeight != wantAvail {
				t.Errorf("AvailableWeight = %d, want %d (Σw over UP+DEGRADED, §6.2)", got.AvailableWeight, wantAvail)
			}
			if got.UnknownWeight != wantUnknown {
				t.Errorf("UnknownWeight = %d, want %d (Σw over UNKNOWN, §6.2)", got.UnknownWeight, wantUnknown)
			}
			if got.TotalWeight != wantTotal {
				t.Errorf("TotalWeight = %d, want %d (Σw over every enabled child, §6.2)", got.TotalWeight, wantTotal)
			}
			if [3]int{got.AvailableWeight, got.UnknownWeight, got.TotalWeight} != tc.wantSum {
				t.Errorf("weight sums = %v, want %v", [3]int{got.AvailableWeight, got.UnknownWeight, got.TotalWeight}, tc.wantSum)
			}

			// The weights map's key set is exactly the enabled children (§6.5):
			// sorted copies must match.
			gotIDs := append([]string(nil), got.Children...)
			wIDs := make([]string, 0, len(got.Weights))
			for k := range got.Weights {
				wIDs = append(wIDs, k)
			}
			sort.Strings(gotIDs)
			sort.Strings(wIDs)
			if strings.Join(gotIDs, ",") != strings.Join(wIDs, ",") {
				t.Errorf("Children %v do not mirror Weights keys %v", got.Children, wIDs)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Item 3 — table-driven real-engine sweep for QUORUM and WEIGHTED.
// ---------------------------------------------------------------------------

type p5GroupSpec struct {
	id        string
	policy    model.Policy
	threshold int
	floor     int // 0 means "unset" (omit degraded_floor -> default 1)
	weights   map[string]int
}

func p5TableConfig(specs []p5GroupSpec) string {
	var b strings.Builder
	b.WriteString(p5Header)
	b.WriteString(p5Monitors("a", "b", "c"))
	b.WriteString("\ngroups:\n")
	for _, s := range specs {
		fmt.Fprintf(&b, "  - id: %s\n    policy: %s\n    quorum_threshold: %d\n", s.id, s.policy, s.threshold)
		if s.floor > 0 {
			fmt.Fprintf(&b, "    degraded_floor: %d\n", s.floor)
		}
		b.WriteString("    members: [a, b, c]\n")
		if s.weights != nil {
			b.WriteString("    weights:\n")
			for _, k := range []string{"a", "b", "c"} {
				fmt.Fprintf(&b, "      %s: %d\n", k, s.weights[k])
			}
		}
	}
	return b.String()
}

// p5Specs is the sweep configuration set. QUORUM is swept over k = 1..3 and the
// default floor, the floor 1, an interior floor and the collapsed floor f == k.
// WEIGHTED uses both the mixed weights {a:3,b:1,c:1} (Σw = 5) and the all-default
// weights (Σw = 3), swept across T, the default/interior/collapsed floor and
// T = Σw.
var p5Specs = []p5GroupSpec{
	{id: "q_k1_fdef", policy: model.PolicyQuorum, threshold: 1},
	{id: "q_k1_f1", policy: model.PolicyQuorum, threshold: 1, floor: 1},
	{id: "q_k2_fdef", policy: model.PolicyQuorum, threshold: 2},
	{id: "q_k2_f1", policy: model.PolicyQuorum, threshold: 2, floor: 1},
	{id: "q_k2_f2", policy: model.PolicyQuorum, threshold: 2, floor: 2},
	{id: "q_k3_fdef", policy: model.PolicyQuorum, threshold: 3},
	{id: "q_k3_f1", policy: model.PolicyQuorum, threshold: 3, floor: 1},
	{id: "q_k3_f2", policy: model.PolicyQuorum, threshold: 3, floor: 2}, // interior
	{id: "q_k3_f3", policy: model.PolicyQuorum, threshold: 3, floor: 3}, // collapsed
	{id: "w_T1_f1", policy: model.PolicyWeighted, threshold: 1, floor: 1, weights: map[string]int{"a": 3, "b": 1, "c": 1}},
	{id: "w_T2_fdef", policy: model.PolicyWeighted, threshold: 2, weights: map[string]int{"a": 3, "b": 1, "c": 1}},
	{id: "w_T2_f1", policy: model.PolicyWeighted, threshold: 2, floor: 1, weights: map[string]int{"a": 3, "b": 1, "c": 1}},
	{id: "w_T2_f2", policy: model.PolicyWeighted, threshold: 2, floor: 2, weights: map[string]int{"a": 3, "b": 1, "c": 1}},
	{id: "w_T3_fdef", policy: model.PolicyWeighted, threshold: 3, weights: map[string]int{"a": 3, "b": 1, "c": 1}},
	{id: "w_T3_f2", policy: model.PolicyWeighted, threshold: 3, floor: 2, weights: map[string]int{"a": 3, "b": 1, "c": 1}}, // interior
	{id: "w_T3_f3", policy: model.PolicyWeighted, threshold: 3, floor: 3, weights: map[string]int{"a": 3, "b": 1, "c": 1}}, // collapsed
	{id: "w_T4_f1", policy: model.PolicyWeighted, threshold: 4, floor: 1, weights: map[string]int{"a": 3, "b": 1, "c": 1}},
	{id: "w_T5_fdef", policy: model.PolicyWeighted, threshold: 5, weights: map[string]int{"a": 3, "b": 1, "c": 1}},         // T = Σw
	{id: "w_T5_f5", policy: model.PolicyWeighted, threshold: 5, floor: 5, weights: map[string]int{"a": 3, "b": 1, "c": 1}}, // T = F = Σw
	{id: "wu_T2_fdef", policy: model.PolicyWeighted, threshold: 2},                                                         // weights omitted -> all 1 (Σw = 3)
	{id: "wu_T2_f2", policy: model.PolicyWeighted, threshold: 2, floor: 2},                                                 // collapsed, default weights
	{id: "wu_T3_f3", policy: model.PolicyWeighted, threshold: 3, floor: 3},                                                 // collapsed at Σw
}

// TestPhase5VerifyEngineSweep drives every child-state vector (UP/DOWN/UNKNOWN
// over three monitors) through the real engine and compares each configured
// group against p5Reference. The expected values come only from §6.2/§6.2.1.
func TestPhase5VerifyEngineSweep(t *testing.T) {
	states := []model.State{model.StateUp, model.StateDown, model.StateUnknown}
	ids := []string{"a", "b", "c"}
	cfg := p5TableConfig(p5Specs)

	// By group id, the reference children to build for a state vector.
	childrenFor := func(s p5GroupSpec, vector [3]model.State) []p5Child {
		out := make([]p5Child, 0, 3)
		for i, id := range ids {
			w := 1
			if s.weights != nil {
				w = s.weights[id]
			}
			out = append(out, p5Child{state: vector[i], weight: w})
		}
		return out
	}

	checked := 0
	for _, va := range states {
		for _, vb := range states {
			for _, vc := range states {
				vector := [3]model.State{va, vb, vc}
				eng := newSweepHarness(t, cfg)
				for i, id := range ids {
					switch vector[i] {
					case model.StateUp:
						p5Apply(t, eng, id, true)
					case model.StateDown:
						p5Apply(t, eng, id, false)
					case model.StateUnknown:
						// never observed -> UNKNOWN
					}
				}
				snap := p5Snapshot(t, eng)
				for _, s := range p5Specs {
					got := groupView(t, snap, s.id)
					want := p5Reference(s.policy, s.threshold, s.floor, nil, childrenFor(s, vector))
					if got.State != want {
						t.Errorf("vector %v group %s (%s k/T=%d f=%d): state = %s, want %s (§6.2)",
							vector, s.id, s.policy, s.threshold, s.floor, got.State, want)
					}
					checked++

					// Cross-check the reported weight sums for WEIGHTED.
					if s.policy == model.PolicyWeighted {
						var wa, wu, wt int
						for _, c := range childrenFor(s, vector) {
							wt += c.weight
							switch c.state {
							case model.StateUp, model.StateDegraded:
								wa += c.weight
							case model.StateUnknown:
								wu += c.weight
							}
						}
						if got.AvailableWeight != wa || got.UnknownWeight != wu || got.TotalWeight != wt {
							t.Errorf("vector %v group %s: sums = {%d %d %d}, want {%d %d %d}",
								vector, s.id, got.AvailableWeight, got.UnknownWeight, got.TotalWeight, wa, wu, wt)
						}
					}
				}
			}
		}
	}
	t.Logf("checked %d group decisions across %d child-state vectors", checked, 27)
}

// ---------------------------------------------------------------------------
// Item 3 — nested propagation (§6.4) and floor/tolerance independence.
// ---------------------------------------------------------------------------

func p5NestedConfig(outerTarget string) string {
	return p5Header + p5Monitors("p", "q", "web") + `
groups:
  - id: inner
    policy: any
    members: [p, q]

` + outerTarget
}

// TestPhase5VerifyNestedPropagation covers §6.4 across a boundary for both
// QUORUM and WEIGHTED: a DEGRADED child group is counted as available, so a
// permissive tolerance leaves the parent UP and a strict tolerate_degraded: 0
// lowers it to DEGRADED — even though the parent's own policy met quorum.
func TestPhase5VerifyNestedPropagation(t *testing.T) {
	// bringInnerDegraded brings the graph UP then fails p, leaving inner (ANY
	// over p,q) DEGRADED with 1 of 2 available.
	bringInnerDegraded := func(t *testing.T, yaml string) Snapshot {
		t.Helper()
		eng := newSweepHarness(t, yaml)
		p5Apply(t, eng, "p", true)
		p5Apply(t, eng, "q", true)
		p5Apply(t, eng, "web", true)
		if got := groupView(t, p5Snapshot(t, eng), "inner").State; got != model.StateUp {
			t.Fatalf("inner state = %s, want UP before the failure", got)
		}
		p5Apply(t, eng, "p", false)
		snap := p5Snapshot(t, eng)
		if got := groupView(t, snap, "inner").State; got != model.StateDegraded {
			t.Fatalf("inner state = %s, want DEGRADED (1 of 2 available, §6.2 ANY)", got)
		}
		return snap
	}

	t.Run("quorum absorbs a degraded child (default tolerance)", func(t *testing.T) {
		// outer: QUORUM k=2 over [inner, web]; inner DEGRADED (1) + web UP (1)
		// = 2 >= k == 2 -> UP (§6.3: DEGRADED counts as available).
		yaml := p5NestedConfig("  - id: outer\n    policy: quorum\n    quorum_threshold: 2\n    members: [inner, web]\n")
		snap := bringInnerDegraded(t, yaml)
		got := groupView(t, snap, "outer")
		if got.State != model.StateUp {
			t.Errorf("outer state = %s, want UP (DEGRADED child counts as available, §6.3/§6.4)", got.State)
		}
		if got.DegradedChildren != 1 {
			t.Errorf("outer DegradedChildren = %d, want 1 (§6.4)", got.DegradedChildren)
		}
	})

	t.Run("quorum refuses a degraded child (tolerate_degraded 0)", func(t *testing.T) {
		yaml := p5NestedConfig("  - id: outer\n    policy: quorum\n    quorum_threshold: 2\n    tolerate_degraded: 0\n    members: [inner, web]\n")
		snap := bringInnerDegraded(t, yaml)
		if got := groupView(t, snap, "outer").State; got != model.StateDegraded {
			t.Errorf("outer state = %s, want DEGRADED (§6.4 strict)", got)
		}
	})

	t.Run("weighted absorbs a degraded child (default tolerance)", func(t *testing.T) {
		// outer: WEIGHTED T=2 F=1, weights inner=3 web=1; inner DEGRADED
		// contributes 3 units >= T -> UP.
		yaml := p5NestedConfig("  - id: outer\n    policy: weighted\n    quorum_threshold: 2\n    degraded_floor: 1\n    members: [inner, web]\n    weights:\n      inner: 3\n      web: 1\n")
		snap := bringInnerDegraded(t, yaml)
		got := groupView(t, snap, "outer")
		if got.State != model.StateUp {
			t.Errorf("outer state = %s, want UP (Σw=4 >= T=2, §6.2)", got.State)
		}
		if got.AvailableWeight != 4 {
			t.Errorf("outer AvailableWeight = %d, want 4 (inner 3 DEGRADED + web 1 UP)", got.AvailableWeight)
		}
	})

	t.Run("weighted refuses a degraded child (tolerate_degraded 0)", func(t *testing.T) {
		yaml := p5NestedConfig("  - id: outer\n    policy: weighted\n    quorum_threshold: 2\n    degraded_floor: 1\n    tolerate_degraded: 0\n    members: [inner, web]\n    weights:\n      inner: 3\n      web: 1\n")
		snap := bringInnerDegraded(t, yaml)
		if got := groupView(t, snap, "outer").State; got != model.StateDegraded {
			t.Errorf("outer state = %s, want DEGRADED (§6.4 strict)", got)
		}
	})
}

// TestPhase5VerifyNestedTwoLevels covers propagation through more than one
// boundary (§14.1 "nested group evaluation, including DEGRADED propagation
// through multiple levels"): inner ANY -> mid ANY -> top ALL.
func TestPhase5VerifyNestedTwoLevels(t *testing.T) {
	yaml := p5Header + p5Monitors("p", "q", "r", "s") + `
groups:
  - id: inner
    policy: any
    members: [p, q]

  - id: mid
    policy: any
    members: [inner, r]

  - id: top
    policy: all
    members: [mid, s]
`
	eng := newSweepHarness(t, yaml)
	for _, id := range []string{"p", "q", "r", "s"} {
		p5Apply(t, eng, id, true)
	}
	if got := groupView(t, p5Snapshot(t, eng), "top").State; got != model.StateUp {
		t.Fatalf("top state = %s, want UP", got)
	}

	// p fails: inner DEGRADED; mid sees a DEGRADED child plus r UP, so mid is
	// DEGRADED (u=1 of n=2 -> inherent ANY band); top ALL counts it as available
	// and, with the default unlimited tolerance, is UP.
	p5Apply(t, eng, "p", false)
	snap := p5Snapshot(t, eng)
	if got := groupView(t, snap, "inner").State; got != model.StateDegraded {
		t.Errorf("inner = %s, want DEGRADED", got)
	}
	if got := groupView(t, snap, "mid").State; got != model.StateDegraded {
		t.Errorf("mid = %s, want DEGRADED (propagated through one boundary)", got)
	}
	if got := groupView(t, snap, "top").State; got != model.StateUp {
		t.Errorf("top = %s, want UP (default tolerance absorbs the degraded mid child, §6.4)", got)
	}
}

// TestPhase5VerifyFloorToleranceIndependence covers §6.2.1's last paragraph and
// §6.4 for both QUORUM and WEIGHTED: a floor at the quorum threshold removes the
// group's OWN DEGRADED band, but a DEGRADED child still pulls the group to
// DEGRADED under a strict tolerance. The two settings are independent.
func TestPhase5VerifyFloorToleranceIndependence(t *testing.T) {
	// QUORUM f == k == 2; inner ANY is DEGRADED, web UP.
	quorumOuter := func(tol string) string {
		return p5NestedConfig("  - id: outer\n    policy: quorum\n    quorum_threshold: 2\n    degraded_floor: 2\n    members: [inner, web]\n" + tol)
	}
	drive := func(t *testing.T, yaml string) Snapshot {
		t.Helper()
		eng := newSweepHarness(t, yaml)
		for _, id := range []string{"p", "q", "web"} {
			p5Apply(t, eng, id, true)
		}
		p5Apply(t, eng, "p", false) // inner -> DEGRADED
		snap := p5Snapshot(t, eng)
		if got := groupView(t, snap, "inner").State; got != model.StateDegraded {
			t.Fatalf("inner = %s, want DEGRADED", got)
		}
		return snap
	}

	t.Run("quorum collapsed floor + tolerate_degraded 0 still DEGRADED", func(t *testing.T) {
		snap := drive(t, quorumOuter("    tolerate_degraded: 0\n"))
		got := groupView(t, snap, "outer")
		if got.DegradedFloor != 2 {
			t.Errorf("outer DegradedFloor = %d, want 2 (== k, §6.2.1)", got.DegradedFloor)
		}
		if got.State != model.StateDegraded {
			t.Errorf("outer = %s, want DEGRADED: the collapsed floor must not suppress the child's DEGRADED (§6.2.1, §6.4)", got.State)
		}
	})

	t.Run("quorum collapsed floor + generous tolerance UP", func(t *testing.T) {
		snap := drive(t, quorumOuter("    tolerate_degraded: 2\n"))
		if got := groupView(t, snap, "outer").State; got != model.StateUp {
			t.Errorf("outer = %s, want UP with generous tolerance (§6.4)", got)
		}
	})

	// WEIGHTED f == F == T == 2 with weights inner=1, web=1. inner DEGRADED
	// gives Σw = 2 >= T -> UP; a strict tolerance lowers it to DEGRADED.
	weightedOuter := func(tol string) string {
		return p5NestedConfig("  - id: outer\n    policy: weighted\n    quorum_threshold: 2\n    degraded_floor: 2\n    members: [inner, web]\n    weights:\n      inner: 1\n      web: 1\n" + tol)
	}

	t.Run("weighted collapsed floor + tolerate_degraded 0 still DEGRADED", func(t *testing.T) {
		snap := drive(t, weightedOuter("    tolerate_degraded: 0\n"))
		got := groupView(t, snap, "outer")
		if got.DegradedFloor != 2 {
			t.Errorf("outer DegradedFloor = %d, want 2 (== T, §6.2.1)", got.DegradedFloor)
		}
		if got.State != model.StateDegraded {
			t.Errorf("outer = %s, want DEGRADED (§6.2.1, §6.4)", got.State)
		}
	})

	t.Run("weighted collapsed floor + generous tolerance UP", func(t *testing.T) {
		snap := drive(t, weightedOuter("    tolerate_degraded: 2\n"))
		if got := groupView(t, snap, "outer").State; got != model.StateUp {
			t.Errorf("outer = %s, want UP with generous tolerance (§6.4)", got)
		}
	})

	// A collapsed WEIGHTED floor must not emit its OWN DEGRADED band: with inner
	// DOWN and web UP, Σw = 1 < F = T = 2 -> DOWN directly, not DEGRADED.
	t.Run("weighted collapsed floor emits no own DEGRADED", func(t *testing.T) {
		eng := newSweepHarness(t, weightedOuter(""))
		for _, id := range []string{"p", "q", "web"} {
			p5Apply(t, eng, id, true)
		}
		// inner DOWN: both p and q down.
		p5Apply(t, eng, "p", false)
		p5Apply(t, eng, "q", false)
		snap := p5Snapshot(t, eng)
		if got := groupView(t, snap, "inner").State; got != model.StateDown {
			t.Fatalf("inner = %s, want DOWN", got)
		}
		if got := groupView(t, snap, "outer").State; got != model.StateDown {
			t.Errorf("outer = %s, want DOWN (Σw=1 < F=T=2, no band, §6.2.1)", got)
		}
	})
}
