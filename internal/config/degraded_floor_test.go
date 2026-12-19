package config

import (
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/eval"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// evalSpec is the conversion a consumer performs when it feeds a resolved group
// to internal/eval. DegradedFloor is deliberately read through
// EvaluatorDegradedFloor, not directly: the effective value cannot distinguish
// an omitted floor from an explicitly configured one, and the set/unset bit is
// still what the snapshot and validation reason about. (Since spec decision 3
// the evaluator's ANY table is uniform, so the bit no longer changes the
// verdict; it remains part of the resolved configuration.)
func evalSpec(g *Group) eval.GroupSpec {
	return eval.GroupSpec{
		Policy:           g.Policy,
		QuorumThreshold:  g.QuorumThreshold,
		DegradedFloor:    g.EvaluatorDegradedFloor(),
		TolerateDegraded: g.TolerateDegraded,
	}
}

const floorOneChildMonitors = `
monitors:
  - id: only
    type: tcp
    target: 127.0.0.1
    port: 1
`

// TestAnyUnsetFloorKeepsTheDegradedBand is the F1 regression: an `any` group
// with one enabled child and no configured floor must stay floor-unset through
// resolution. Resolving the omitted floor to the effective 1 would erase the
// distinction the snapshot and validation keep. The ANY verdict itself is
// DEGRADED for a lone DEGRADED child at either floor: since spec decision 3 the
// tolerance pass, not the floor, reports the child's degradation.
func TestAnyUnsetFloorKeepsTheDegradedBand(t *testing.T) {
	t.Run("monitor child, unset floor", func(t *testing.T) {
		cfg, diags := loadString(t, floorOneChildMonitors+`
groups:
  - id: g
    policy: any
    members: [only]
`)
		if diags.HasErrors() {
			t.Fatalf("unexpected errors: %v", errorIDs(diags))
		}
		g := cfg.GroupByID["g"]
		if g == nil {
			t.Fatal("group g was not resolved")
		}
		if g.DegradedFloorSet {
			t.Error("DegradedFloorSet = true, want false: the operator omitted degraded_floor")
		}
		if g.DegradedFloor != DefaultDegradedFloor {
			t.Errorf("DegradedFloor = %d, want the effective default %d (§6.2.1, §10.2)",
				g.DegradedFloor, DefaultDegradedFloor)
		}
		if got := g.EvaluatorDegradedFloor(); got != 0 {
			t.Errorf("EvaluatorDegradedFloor() = %d, want 0 (unset)", got)
		}
		res := eval.Evaluate(evalSpec(g), []eval.Child{{ID: "only", State: model.StateDegraded, Weight: 1}})
		if res.State != model.StateDegraded {
			t.Errorf("state = %s, want DEGRADED: an unset floor keeps §6.2's ANY band", res.State)
		}
	})

	t.Run("monitor child, explicit floor 1", func(t *testing.T) {
		cfg, diags := loadString(t, floorOneChildMonitors+`
groups:
  - id: g
    policy: any
    degraded_floor: 1
    members: [only]
`)
		if diags.HasErrors() {
			t.Fatalf("unexpected errors: %v", errorIDs(diags))
		}
		g := cfg.GroupByID["g"]
		if !g.DegradedFloorSet {
			t.Error("DegradedFloorSet = false, want true: degraded_floor: 1 was configured")
		}
		if g.DegradedFloor != 1 {
			t.Errorf("DegradedFloor = %d, want 1", g.DegradedFloor)
		}
		if got := g.EvaluatorDegradedFloor(); got != 1 {
			t.Errorf("EvaluatorDegradedFloor() = %d, want 1", got)
		}
		// An explicit floor equal to n == 1 no longer collapses ANY's band
		// (spec decision 3): the policy row is UP for an available child, and
		// ANY's omitted tolerance of 0 lowers a lone DEGRADED child to
		// DEGRADED — the same verdict as an unset floor.
		res := eval.Evaluate(evalSpec(g), []eval.Child{{ID: "only", State: model.StateDegraded, Weight: 1}})
		if res.State != model.StateDegraded {
			t.Errorf("state = %s, want DEGRADED at every floor: the tolerance, not the floor, decides (§6.4)", res.State)
		}
	})

	t.Run("group child, unset floor", func(t *testing.T) {
		cfg, diags := loadString(t, `
monitors:
  - id: only
    type: tcp
    target: 127.0.0.1
    port: 1
groups:
  - id: inner
    policy: any
    members: [only]
  - id: outer
    policy: any
    members: [inner]
`)
		if diags.HasErrors() {
			t.Fatalf("unexpected errors: %v", errorIDs(diags))
		}
		outer := cfg.GroupByID["outer"]
		if outer == nil {
			t.Fatal("group outer was not resolved")
		}
		if len(outer.Members) != 1 || outer.Members[0].Kind != model.KindGroup {
			t.Fatalf("outer.Members = %+v, want one group child", outer.Members)
		}
		if outer.DegradedFloorSet || outer.EvaluatorDegradedFloor() != 0 {
			t.Errorf("outer floor set=%v value=%d, want unset/0", outer.DegradedFloorSet, outer.EvaluatorDegradedFloor())
		}
		res := eval.Evaluate(evalSpec(outer), []eval.Child{{ID: "inner", State: model.StateDegraded, Weight: 1}})
		if res.State != model.StateDegraded {
			t.Errorf("state = %s, want DEGRADED for a lone DEGRADED group child", res.State)
		}
	})
}

// TestQuorumAndWeightedUnsetFloorUseTheDefault pins that the explicitness bit
// changes nothing for QUORUM and WEIGHTED: their collapse is arithmetic (f >= k
// makes the DEGRADED row unreachable), so an unset floor still behaves as the
// documented default of 1 and matches an explicit floor of 1 exactly.
func TestQuorumAndWeightedUnsetFloorUseTheDefault(t *testing.T) {
	tests := []struct {
		name   string
		policy string
		quorum string
		child  eval.Child
	}{
		{
			name:   "quorum",
			policy: "quorum",
			quorum: "quorum_threshold: 2",
			child:  eval.Child{ID: "a", State: model.StateDegraded, Weight: 1},
		},
		{
			name:   "weighted",
			policy: "weighted",
			quorum: "quorum_threshold: 2",
			child:  eval.Child{ID: "a", State: model.StateDegraded, Weight: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := `
monitors:
  - id: a
    type: tcp
    target: 127.0.0.1
    port: 1
  - id: b
    type: tcp
    target: 127.0.0.1
    port: 2
`
			unsetSrc := base + "groups:\n  - id: g\n    policy: " + tt.policy + "\n    " + tt.quorum + "\n    members: [a, b]\n"
			explicitSrc := base + "groups:\n  - id: g\n    policy: " + tt.policy + "\n    " + tt.quorum + "\n    degraded_floor: 1\n    members: [a, b]\n"

			unsetCfg, diags := loadString(t, unsetSrc)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			g := unsetCfg.GroupByID["g"]
			if g.DegradedFloorSet {
				t.Error("DegradedFloorSet = true, want false")
			}
			if g.DegradedFloor != DefaultDegradedFloor {
				t.Errorf("DegradedFloor = %d, want the documented default %d", g.DegradedFloor, DefaultDegradedFloor)
			}
			if got := g.EvaluatorDegradedFloor(); got != 0 {
				t.Errorf("EvaluatorDegradedFloor() = %d, want 0 (unset)", got)
			}

			explicitCfg, diags := loadString(t, explicitSrc)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			explicit := explicitCfg.GroupByID["g"]

			children := []eval.Child{tt.child, {ID: "b", State: model.StateDown, Weight: 1}}
			got := eval.Evaluate(evalSpec(g), children)
			want := eval.Evaluate(evalSpec(explicit), children)
			if got.State != want.State {
				t.Errorf("unset floor state = %s, explicit floor 1 state = %s; want identical", got.State, want.State)
			}
		})
	}
}
