// Unit tests for the group evaluator.
//
// Every expectation in this file is a transcription of the normative tables in
// docs/development/spec.md: §6.2 (policy tables), §6.2.1 (the degraded floor),
// §6.4 (degraded propagation, tolerate_degraded and the ANY tolerance default),
// §6.7 (the nine invariants) and §14.1 (required unit-test coverage). They were
// written from the spec before the implementation existed.
package eval

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

type namedSpec struct {
	name string
	spec GroupSpec
}

func ptr(v int) *int { return &v }

// buildChildren turns a compact classification string into children.
// u=UP, g=DEGRADED, d=DOWN, x=UNKNOWN, e=EXCLUDED (§5.4.1, §5.4.5).
func buildChildren(mix string, weight func(i int) int) []Child {
	states := map[rune]model.State{
		'u': model.StateUp,
		'g': model.StateDegraded,
		'd': model.StateDown,
		'x': model.StateUnknown,
		'e': model.StateExcluded,
	}
	out := make([]Child, 0, len(mix))
	for i, r := range mix {
		st, ok := states[r]
		if !ok {
			panic("unknown classification " + string(r))
		}
		out = append(out, Child{ID: string(r) + strconv.Itoa(i), State: st, Weight: weight(i)})
	}
	return out
}

// mixChildren uses weight 1 for every child.
func mixChildren(mix string) []Child {
	return buildChildren(mix, func(int) int { return 1 })
}

// weightedChildren gives position i the weight i%3+1 so a WEIGHTED group's sums
// differ across children while staying deterministic.
func weightedChildren(mix string) []Child {
	return buildChildren(mix, func(i int) int { return i%3 + 1 })
}

// mixes enumerates every combination of the four classifications that appear on
// a group's own policy tables, so the tests are exhaustive over a small input
// space (§14.1: "a total function of a small input space").
func mixes(n int) []string {
	out := []string{""}
	for i := 0; i < n; i++ {
		next := make([]string, 0, len(out)*4)
		for _, pre := range out {
			for _, c := range []rune{'u', 'g', 'd', 'x'} {
				next = append(next, pre+string(c))
			}
		}
		out = next
	}
	return out
}

// mixesWithExcluded enumerates all five classifications, including EXCLUDED.
func mixesWithExcluded(n int) []string {
	out := []string{""}
	for i := 0; i < n; i++ {
		next := make([]string, 0, len(out)*5)
		for _, pre := range out {
			for _, c := range []rune{'u', 'g', 'd', 'x', 'e'} {
				next = append(next, pre+string(c))
			}
		}
		out = next
	}
	return out
}

func allMixes(max int) []string {
	var out []string
	for n := 0; n <= max; n++ {
		out = append(out, mixes(n)...)
	}
	return out
}

func allMixesWithExcluded(max int) []string {
	var out []string
	for n := 0; n <= max; n++ {
		out = append(out, mixesWithExcluded(n)...)
	}
	return out
}

// enabled reports the enabled child count and the sum of enabled weights.
func enabled(children []Child) (n, totalWeight int) {
	for _, c := range children {
		if c.State == model.StateExcluded {
			continue
		}
		n++
		totalWeight += c.Weight
	}
	return n, totalWeight
}

// countsOf is an independent recount of the decision inputs (§6.2 notation).
func countsOf(children []Child) counts {
	var in counts
	for _, c := range children {
		if c.State == model.StateExcluded {
			continue
		}
		in.n++
		in.wTotal += c.Weight
		switch c.State {
		case model.StateUp:
			in.u++
			in.wAvailable += c.Weight
			in.wKnown += c.Weight
		case model.StateDegraded:
			in.g++
			in.wAvailable += c.Weight
			in.wKnown += c.Weight
		case model.StateDown:
			in.d++
		default: // UNKNOWN, and any unrecognised classification
			in.x++
			in.wKnown += c.Weight
		}
	}
	return in
}

// unknownIndices returns the positions of the UNKNOWN children.
func unknownIndices(children []Child) []int {
	var out []int
	for i, c := range children {
		if c.State == model.StateUnknown {
			out = append(out, i)
		}
	}
	return out
}

// subsets enumerates every subset of idx (2^len(idx)); used to try every partial
// assignment of UNKNOWN children to a healthy state (§6.7.2).
func subsets(idx []int) [][]int {
	out := make([][]int, 0, 1<<len(idx))
	for mask := 0; mask < 1<<len(idx); mask++ {
		var set []int
		for bit, i := range idx {
			if mask&(1<<bit) != 0 {
				set = append(set, i)
			}
		}
		out = append(out, set)
	}
	return out
}

// resolve returns a copy of children where the positions in set take state to.
// The input slice is never touched.
func resolve(children []Child, set []int, to model.State) []Child {
	out := slices.Clone(children)
	for _, i := range set {
		out[i].State = to
	}
	return out
}

// floorOr is the effective degraded floor: 0 (or any non-positive value, which
// config validation rejects) means the permissive default of 1 (§6.2.1).
func floorOr(f int) int {
	if f < 1 {
		return defaultDegradedFloor
	}
	return f
}

// kOr is the effective quorum threshold for QUORUM (count) and WEIGHTED
// (weight sum). The spec requires it to be configured; an unset value is a
// defensive case only (see the implementation).
func kOr(k, derived int) int {
	if k > 0 {
		return k
	}
	return derived
}

// specVariants returns the spec configurations a validated group carries for
// the given children: each policy at its default floor and at floor == quorum
// threshold (§14.1).
func specVariants(children []Child) []namedSpec {
	n, totalWeight := enabled(children)
	if n < 1 {
		n = 1
	}
	if totalWeight < 1 {
		totalWeight = 1
	}
	return []namedSpec{
		{"all-default-floor", GroupSpec{Policy: model.PolicyAll}},
		{"all-floor-at-quorum-ignored", GroupSpec{Policy: model.PolicyAll, QuorumThreshold: n, DegradedFloor: n}},
		{"any-default-floor", GroupSpec{Policy: model.PolicyAny}},
		{"any-floor-at-quorum", GroupSpec{Policy: model.PolicyAny, DegradedFloor: n}},
		{"quorum-default-floor", GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: n}},
		{"quorum-floor-at-quorum", GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: n, DegradedFloor: n}},
		{"weighted-default-floor", GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: totalWeight}},
		{"weighted-floor-at-quorum", GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: totalWeight, DegradedFloor: totalWeight}},
	}
}

// invariantSpecs adds interior floors to the default/at-quorum pair, where the
// child counts allow one (§14.1).
func invariantSpecs(children []Child) []namedSpec {
	out := specVariants(children)
	n, totalWeight := enabled(children)
	if n >= 3 {
		out = append(out,
			namedSpec{"any-floor-interior", GroupSpec{Policy: model.PolicyAny, DegradedFloor: 2}},
			namedSpec{"quorum-floor-interior", GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: n, DegradedFloor: 2}},
		)
	}
	if totalWeight >= 3 {
		out = append(out, namedSpec{"weighted-floor-interior", GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: totalWeight, DegradedFloor: 2}})
	}
	return out
}

// collapsedFloorSpecs returns specs whose floor equals their quorum threshold
// (invariant 8, §6.2.1), including a floor above the quorum, which validated
// configuration rejects but the evaluator must still handle.
func collapsedFloorSpecs(children []Child) []namedSpec {
	n, totalWeight := enabled(children)
	if n < 1 {
		n = 1
	}
	if totalWeight < 1 {
		totalWeight = 1
	}
	return []namedSpec{
		{"quorum-f-equals-k", GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: n, DegradedFloor: n}},
		{"quorum-f-above-k-invalid", GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: n, DegradedFloor: n + 2}},
		{"weighted-F-equals-T", GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: totalWeight, DegradedFloor: totalWeight}},
		{"any-floor-equals-n", GroupSpec{Policy: model.PolicyAny, DegradedFloor: n}},
		{"any-floor-above-n-invalid", GroupSpec{Policy: model.PolicyAny, DegradedFloor: n + 2}},
	}
}

// thresholdsFitEnabled reports whether a spec's thresholds can be met by the
// enabled children at all. Config validation requires k <= enabled members and
// 1 <= F <= T, but a spec is evaluated for a concrete child slice here, so the
// invariant tests skip the configurations validation would reject.
func thresholdsFitEnabled(children []Child, spec GroupSpec) bool {
	in := countsOf(children)
	switch spec.Policy {
	case model.PolicyQuorum:
		return kOr(spec.QuorumThreshold, in.n) <= in.n && floorOr(spec.DegradedFloor) <= in.n
	case model.PolicyWeighted:
		return kOr(spec.QuorumThreshold, in.wTotal) <= in.wTotal && floorOr(spec.DegradedFloor) <= in.wTotal
	default:
		return true
	}
}

// oracleResult is a second, deliberately literal transcription of the §6.2
// tables, written row by row in the order the spec lists them. The exhaustive
// loops compare it against Evaluate so that a divergence fails the suite rather
// than hiding behind a shared helper.
func oracleResult(spec GroupSpec, in counts) model.State {
	switch spec.Policy {
	case model.PolicyAny:
		// §6.2 ANY, one uniform table (spec decision 3): available children
		// satisfy the UP row, and the floor only decides DEGRADED/UNKNOWN/DOWN.
		switch {
		case in.n == 0:
			return model.StateDown
		case in.u+in.g == in.n:
			return model.StateUp
		case in.u+in.g >= floorOr(spec.DegradedFloor):
			return model.StateDegraded
		case in.u+in.g+in.x >= floorOr(spec.DegradedFloor):
			return model.StateUnknown
		default:
			return model.StateDown
		}
	case model.PolicyQuorum, model.PolicyWeighted:
		var available, known, quorum int
		if spec.Policy == model.PolicyQuorum {
			available, known = in.u+in.g, in.u+in.g+in.x
			quorum = kOr(spec.QuorumThreshold, in.n)
		} else {
			available, known = in.wAvailable, in.wKnown
			quorum = kOr(spec.QuorumThreshold, in.wTotal)
		}
		switch {
		case in.n == 0:
			return model.StateDown
		case available >= quorum:
			return model.StateUp
		case known >= quorum:
			return model.StateUnknown
		case available >= floorOr(spec.DegradedFloor):
			return model.StateDegraded
		case known >= floorOr(spec.DegradedFloor):
			return model.StateUnknown
		default:
			return model.StateDown
		}
	default: // ALL, and the fail-closed fallback for unrecognised policies
		switch {
		case in.n == 0:
			return model.StateDown
		case in.d > 0:
			return model.StateDown
		case in.x > 0:
			return model.StateUnknown
		default: // u + g == n
			return model.StateUp
		}
	}
}

// oracleState is oracleResult plus the §6.4 tolerance pass, resolved exactly as
// Evaluate resolves it. The exhaustive sweep compares the whole evaluator
// against it, so the policy row and the pass stay separately transcribed.
func oracleState(spec GroupSpec, in counts) model.State {
	st := oracleResult(spec, in)
	tol := effectiveTolerance(spec)
	if tol != nil && in.g > *tol && st == model.StateUp {
		st = model.StateDegraded
	}
	return st
}

func describe(spec namedSpec, children []Child, in counts) string {
	return fmt.Sprintf("policy=%s spec=%+v mix=%q n=%d u=%d g=%d d=%d x=%d",
		spec.name, spec.spec, mixString(children), in.n, in.u, in.g, in.d, in.x)
}

func mixString(children []Child) string {
	letter := map[model.State]string{
		model.StateUp: "u", model.StateDegraded: "g", model.StateDown: "d",
		model.StateUnknown: "x", model.StateExcluded: "e",
	}
	out := ""
	for _, c := range children {
		if s, ok := letter[c.State]; ok {
			out += s
		} else {
			out += "?"
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// §6.2 policy tables (hand-written expectations, transcribed from the spec)
// ---------------------------------------------------------------------------

func TestPolicyTablesFromSpec(t *testing.T) {
	all := func(spec GroupSpec) GroupSpec { spec.Policy = model.PolicyAll; return spec }
	any := func(spec GroupSpec) GroupSpec { spec.Policy = model.PolicyAny; return spec }
	quorum := func(k, f int) GroupSpec {
		return GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: k, DegradedFloor: f}
	}
	weighted := func(wt, f int) GroupSpec {
		return GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: wt, DegradedFloor: f}
	}

	cases := []struct {
		spec  GroupSpec
		mix   string
		want  model.State
		count string
	}{
		// §6.2 ALL — fail-closed. No own DEGRADED row: u + g == n is UP.
		{all(GroupSpec{}), "", model.StateDown, "n == 0"},
		{all(GroupSpec{}), "u", model.StateUp, "u + g == n"},
		{all(GroupSpec{}), "g", model.StateUp, "ALL has no own DEGRADED row (§6.2)"},
		{all(GroupSpec{}), "ug", model.StateUp, "u + g == n"},
		{all(GroupSpec{}), "d", model.StateDown, "∃ DOWN"},
		{all(GroupSpec{}), "x", model.StateUnknown, "∃ UNKNOWN"},
		{all(GroupSpec{}), "ux", model.StateUnknown, "∃ UNKNOWN"},
		{all(GroupSpec{}), "gx", model.StateUnknown, "∃ UNKNOWN"},
		{all(GroupSpec{}), "dx", model.StateDown, "∃ DOWN is ordered before ∃ UNKNOWN"},
		{all(GroupSpec{}), "ud", model.StateDown, "∃ DOWN"},
		{all(GroupSpec{}), "uuu", model.StateUp, "u + g == n"},
		{all(GroupSpec{}), "uud", model.StateDown, "∃ DOWN"},
		{all(GroupSpec{}), "e", model.StateDown, "EXCLUDED is not counted: n == 0"},
		{all(GroupSpec{}), "ue", model.StateUp, "EXCLUDED ignored"},
		{all(GroupSpec{}), "de", model.StateDown, "EXCLUDED ignored"},

		// §6.2 ANY — inherent degradation band, floor default 1.
		{any(GroupSpec{}), "", model.StateDown, "n == 0"},
		{any(GroupSpec{}), "u", model.StateUp, "u == n"},
		{any(GroupSpec{}), "g", model.StateDegraded, "u + g >= f"},
		{any(GroupSpec{}), "d", model.StateDown, "otherwise"},
		{any(GroupSpec{}), "x", model.StateUnknown, "x > 0"},
		{any(GroupSpec{}), "uu", model.StateUp, "u == n"},
		{any(GroupSpec{}), "ug", model.StateDegraded, "ANY is UP only when every child is UP"},
		{any(GroupSpec{}), "uud", model.StateDegraded, "u > 0 before x > 0"},
		{any(GroupSpec{}), "ux", model.StateDegraded, "g > 0 clause ordered before x > 0"},
		{any(GroupSpec{}), "gx", model.StateDegraded, "g > 0 clause ordered before x > 0"},
		{any(GroupSpec{}), "gd", model.StateDegraded, "a DEGRADED child never makes ANY DOWN"},
		{any(GroupSpec{}), "dx", model.StateUnknown, "x > 0"},
		{any(GroupSpec{}), "dd", model.StateDown, "otherwise"},
		{any(GroupSpec{}), "xx", model.StateUnknown, "x > 0"},

		// §6.2 QUORUM — k = 2, floor default 1.
		{quorum(2, 0), "", model.StateDown, "n == 0"},
		{quorum(2, 0), "uu", model.StateUp, "u + g >= k"},
		{quorum(2, 0), "ug", model.StateUp, "DEGRADED counts as available (§6.3)"},
		{quorum(2, 0), "ud", model.StateDegraded, "u + g >= f"},
		{quorum(2, 0), "ux", model.StateUnknown, "u + g + x >= k is checked before the floor rows"},
		{quorum(2, 0), "uuu", model.StateUp, "u + g >= k"},
		{quorum(2, 0), "uud", model.StateUp, "u + g >= k"},
		{quorum(2, 0), "dx", model.StateUnknown, "u + g + x >= f"},
		{quorum(2, 0), "xx", model.StateUnknown, "u + g + x >= k"},
		{quorum(2, 0), "dd", model.StateDown, "otherwise"},

		// §6.2 QUORUM — floor == quorum threshold, the band is empty (§6.2.1).
		{quorum(2, 2), "uu", model.StateUp, "u + g >= k"},
		{quorum(2, 2), "ug", model.StateUp, "DEGRADED counts as available for QUORUM"},
		{quorum(2, 2), "ud", model.StateDown, "f == k collapses the band: DEGRADED becomes DOWN"},
		{quorum(2, 2), "uxd", model.StateUnknown, "u + g + x >= k"},
		{quorum(2, 2), "ddx", model.StateDown, "otherwise"},
		{quorum(2, 2), "xx", model.StateUnknown, "u + g + x >= k"},

		// §6.2 WEIGHTED — T = 3, F = 1, unit weights.
		{weighted(3, 0), "uuu", model.StateUp, "Σ == T"},
		{weighted(3, 0), "uud", model.StateDegraded, "Σ == T-1 >= F"},
		{weighted(3, 0), "uux", model.StateUnknown, "Σ + Σw(UNKNOWN) >= T"},
		{weighted(3, 0), "udd", model.StateDegraded, "Σ == F"},
		{weighted(3, 0), "udx", model.StateDegraded, "Σ >= F, Σ + Σw(UNKNOWN) < T"},
		{weighted(3, 0), "ddd", model.StateDown, "Σ == F-1"},
		{weighted(3, 0), "ddx", model.StateUnknown, "Σ + Σw(UNKNOWN) == F"},

		// §6.4 worked example — db-cluster: ANY over three replicas, one UP.
		{any(GroupSpec{}), "udd", model.StateDegraded, "§6.2.1 example: floor 1 -> DEGRADED"},
		{any(GroupSpec{DegradedFloor: 2}), "udd", model.StateDown, "§6.2.1 example: floor 2 -> DOWN"},
	}

	for _, tc := range cases {
		children := mixChildren(tc.mix)
		got := Evaluate(tc.spec, children)
		if got.State != tc.want {
			t.Errorf("%s: Evaluate(%+v, %q) = %s, want %s [%s]",
				tc.count, tc.spec, tc.mix, got.State, tc.want, tc.count)
		}
	}
}

// ---------------------------------------------------------------------------
// §6.2/§6.2.1/§6.4 ANY — one uniform policy table (spec decision 3)
// ---------------------------------------------------------------------------

// TestAnyUniformTable is the adopted ANY table:
//
//	n == 0             → DOWN
//	a == n             → UP         where a = u + g
//	a >= floor         → DEGRADED
//	a + x >= floor     → UNKNOWN
//	otherwise          → DOWN
//
// followed by the §6.4 tolerance pass, where an omitted tolerate_degraded is 0
// for ANY (not unlimited). This is the truth table the decision requires.
func TestAnyUniformTable(t *testing.T) {
	anyFloor := func(f int) GroupSpec {
		return GroupSpec{Policy: model.PolicyAny, DegradedFloor: f}
	}
	anyTolerance := func(f, tol int) GroupSpec {
		return GroupSpec{Policy: model.PolicyAny, DegradedFloor: f, TolerateDegraded: ptr(tol)}
	}

	cases := []struct {
		name  string
		spec  GroupSpec
		mix   string
		want  model.State
		proof string
	}{
		{"[UP, DEGRADED] floor 1", anyFloor(1), "ug", model.StateDegraded,
			"a == n is UP, then tolerance 0 lowers it (§6.4)"},
		{"[UP, DEGRADED] floor 2", anyFloor(2), "ug", model.StateDegraded,
			"raising the floor must not make identical children healthier"},
		{"[UP, DEGRADED] floor 1 tolerate 1", anyTolerance(1, 1), "ug", model.StateUp,
			"an explicit tolerance 1 absorbs the child"},
		{"[UP, DEGRADED] floor 2 tolerate 1", anyTolerance(2, 1), "ug", model.StateUp,
			"an explicit tolerance 1 absorbs the child at both floors"},
		{"[UP, DOWN] floor 1", anyFloor(1), "ud", model.StateDegraded,
			"a = 1 >= f = 1"},
		{"[UP, DOWN] floor 2", anyFloor(2), "ud", model.StateDown,
			"a = 1 < f = 2 and a + x = 1 < 2"},
		{"[UP, UNKNOWN] floor 1", anyFloor(1), "ux", model.StateDegraded,
			"a = 1 >= f = 1: a degraded/unknown child is still serving"},
		{"[UP, UNKNOWN] floor 2", anyFloor(2), "ux", model.StateUnknown,
			"a = 1 < f; a + x = 2 >= f"},
		{"[DEGRADED] n = 1 floor 1", anyFloor(1), "g", model.StateDegraded,
			"a == n is UP, then tolerance 0 lowers it"},
		{"[DEGRADED] n = 1 floor 2", anyFloor(2), "g", model.StateDegraded,
			"both floors agree for one degraded child"},
		{"n = 0, explicit floor", anyFloor(1), "", model.StateDown,
			"the n == 0 totality row precedes every other row"},
		{"n = 0, unset floor", GroupSpec{Policy: model.PolicyAny}, "", model.StateDown,
			"the n == 0 totality row precedes every other row"},
	}
	for _, tc := range cases {
		got := Evaluate(tc.spec, mixChildren(tc.mix))
		if got.State != tc.want {
			t.Errorf("%s: Evaluate(%+v, %q) = %s, want %s (%s)",
				tc.name, tc.spec, tc.mix, got.State, tc.want, tc.proof)
		}
	}
}

// TestAnyOutOfRangeFloorEqualsFloorN pins the defensive clamp: validation
// requires 1 <= f <= n for ANY (§4.3, §6.2.1), so a larger floor can only come
// from a hand-built configuration. The evaluator clamps it to n, which keeps the
// table total and prevents an invalid floor from reporting DOWN for an input
// whose UNKNOWN children could still meet the floor (§6.7.2). The asserted
// inputs are the ones the clamp changes or could plausibly change.
func TestAnyOutOfRangeFloorEqualsFloorN(t *testing.T) {
	anyFloor := func(f int) GroupSpec { return GroupSpec{Policy: model.PolicyAny, DegradedFloor: f} }

	cases := []struct {
		mix  string
		want model.State
	}{
		{"ux", model.StateUnknown},  // a = 1 < n, a + x = 2 >= clamped f = 2
		{"ud", model.StateDown},     // a = 1 below the clamped floor, nothing unknown
		{"ug", model.StateDegraded}, // a == n is UP, then tolerance 0 lowers it
		{"uu", model.StateUp},
		{"xx", model.StateUnknown}, // a = 0, a + x = 2 >= clamped f = 2
		{"dd", model.StateDown},
	}
	for _, tc := range cases {
		outOfRange := Evaluate(anyFloor(3), mixChildren(tc.mix))
		atN := Evaluate(anyFloor(2), mixChildren(tc.mix))
		if outOfRange != atN {
			t.Errorf("[out-of-range floor] mix %q with floor 3 = %+v, floor 2 = %+v; want identical",
				tc.mix, outOfRange, atN)
		}
		if outOfRange.State != tc.want {
			t.Errorf("[out-of-range floor] mix %q with floor 3 = %s, want %s", tc.mix, outOfRange.State, tc.want)
		}
	}

	// The clamp makes f > n exactly f == n for every input: the above is not a
	// coincidence of two chosen mixes.
	for _, mix := range allMixes(3) {
		children := mixChildren(mix)
		n := countsOf(children).n
		if n == 0 {
			continue // the n == 0 row is decided before the floor is read
		}
		for _, above := range []int{1, 2} {
			got := Evaluate(anyFloor(n+above), children)
			want := Evaluate(anyFloor(n), children)
			if got != want {
				t.Errorf("mix %q (n=%d): floor %d = %+v, floor %d = %+v; want identical",
					mix, n, n+above, got, n, want)
			}
		}
	}
}

// TestAnyIsNotQuorumAtDerivedThreshold pins the row-order difference the
// decision calls out: ANY is not QUORUM(k = n). [UP, UNKNOWN] is DEGRADED under
// ANY's default floor, because the DEGRADED row (a >= f) precedes the UNKNOWN
// row, while QUORUM(k = n) reports UNKNOWN. The two policies agree on [UP, UP].
func TestAnyIsNotQuorumAtDerivedThreshold(t *testing.T) {
	anySpec := GroupSpec{Policy: model.PolicyAny}
	quorumAtDerived := GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 2}

	gotAny := Evaluate(anySpec, mixChildren("ux"))
	gotQuorum := Evaluate(quorumAtDerived, mixChildren("ux"))
	if gotAny.State != model.StateDegraded {
		t.Errorf("ANY over [UP, UNKNOWN] = %s, want DEGRADED (a >= f)", gotAny.State)
	}
	if gotQuorum.State != model.StateUnknown {
		t.Errorf("QUORUM(k = n) over [UP, UNKNOWN] = %s, want UNKNOWN", gotQuorum.State)
	}
	if gotAny.State == gotQuorum.State {
		t.Errorf("ANY and QUORUM(k = n) agreed on [UP, UNKNOWN] (%s); the row order differs (§6.2)",
			gotAny.State)
	}

	if a, q := Evaluate(anySpec, mixChildren("uu")), Evaluate(quorumAtDerived, mixChildren("uu")); a.State != q.State {
		t.Errorf("ANY over [UP, UP] = %s, QUORUM(k = n) = %s; want agreement", a.State, q.State)
	}
}

// TestAnyOmittedToleranceIsZero pins the second half of the ANY decision: an
// omitted tolerate_degraded behaves exactly as an explicit 0 for ANY, while every
// other policy keeps "omitted = unlimited".
func TestAnyOmittedToleranceIsZero(t *testing.T) {
	for _, mix := range allMixes(4) {
		children := mixChildren(mix)

		omitted := Evaluate(GroupSpec{Policy: model.PolicyAny}, children)
		explicitZero := Evaluate(GroupSpec{
			Policy:           model.PolicyAny,
			TolerateDegraded: ptr(0),
		}, children)
		if omitted != explicitZero {
			t.Errorf("ANY mix %q: omitted tolerance = %+v, explicit 0 = %+v; want identical",
				mix, omitted, explicitZero)
		}
		if omitted.ToleranceExceeded != (omitted.Degraded > 0) {
			t.Errorf("ANY mix %q: ToleranceExceeded = %v with %d degraded children; want the explicit-0 verdict",
				mix, omitted.ToleranceExceeded, omitted.Degraded)
		}

		for _, spec := range []GroupSpec{
			{Policy: model.PolicyAll},
			{Policy: model.PolicyQuorum, QuorumThreshold: 2},
			{Policy: model.PolicyWeighted, QuorumThreshold: 2},
		} {
			unlimited := spec
			unlimited.TolerateDegraded = ptr(1 << 20)
			got := Evaluate(spec, children)
			want := Evaluate(unlimited, children)
			if got.State != want.State || got.ToleranceExceeded {
				t.Errorf("%s mix %q: omitted tolerance = (%s, exceeded %v), want unlimited (%s, false)",
					spec.Policy, mix, got.State, got.ToleranceExceeded, want.State)
			}
		}
	}
}

// TestAnyDegradedComesFromTolerancePass is the clarification in the decision:
// the policy table's a == n row is UP, and the DEGRADED verdict for
// [UP, DEGRADED] is produced by the §6.4 tolerance pass. With an explicit
// unlimited tolerance the same input is UP at every floor.
func TestAnyDegradedComesFromTolerancePass(t *testing.T) {
	for _, floor := range []int{1, 2, 3} {
		unlimited := GroupSpec{Policy: model.PolicyAny, DegradedFloor: floor, TolerateDegraded: ptr(1 << 20)}
		got := Evaluate(unlimited, mixChildren("ug"))
		if got.State != model.StateUp {
			t.Errorf("ANY floor %d over [UP, DEGRADED] with unlimited tolerance = %s, want UP (a == n)",
				floor, got.State)
		}
		if got.ToleranceExceeded {
			t.Errorf("ANY floor %d: ToleranceExceeded = true with an unlimited tolerance", floor)
		}

		strict := GroupSpec{Policy: model.PolicyAny, DegradedFloor: floor, TolerateDegraded: ptr(0)}
		got = Evaluate(strict, mixChildren("ug"))
		if got.State != model.StateDegraded || !got.ToleranceExceeded {
			t.Errorf("ANY floor %d over [UP, DEGRADED] with tolerance 0 = %+v, want DEGRADED with ToleranceExceeded",
				floor, got)
		}
	}
}

// ---------------------------------------------------------------------------
// exhaustive sweep of the tables, counts reporting, totality, purity
// ---------------------------------------------------------------------------

func TestExhaustiveAgainstSpecTables(t *testing.T) {
	for _, weighting := range []string{"uniform", "positional"} {
		for _, mix := range allMixes(4) {
			children := mixChildren(mix)
			if weighting == "positional" {
				children = weightedChildren(mix)
			}
			in := countsOf(children)
			for _, ns := range specVariants(children) {
				before := slices.Clone(children)
				got := Evaluate(ns.spec, children)
				desc := describe(ns, children, in) + " weighting=" + weighting

				if !reflect.DeepEqual(before, children) {
					t.Fatalf("%s: Evaluate mutated its input slice", desc)
				}
				if want := oracleState(ns.spec, in); got.State != want {
					t.Errorf("%s: state = %s, want %s", desc, got.State, want)
				}
				if got.Enabled != in.n || got.Up != in.u || got.Degraded != in.g ||
					got.Down != in.d || got.Unknown != in.x {
					t.Errorf("%s: counts = {enabled:%d up:%d degraded:%d down:%d unknown:%d}, want {n:%d u:%d g:%d d:%d x:%d}",
						desc, got.Enabled, got.Up, got.Degraded, got.Down, got.Unknown, in.n, in.u, in.g, in.d, in.x)
				}
				if want := len(children) - in.n; got.Excluded != want {
					t.Errorf("%s: Excluded = %d, want %d", desc, got.Excluded, want)
				}
				// §6.4: degraded_children and the tolerance verdict are reported
				// whatever the configuration.
				if got.DegradedChildren != got.Degraded {
					t.Errorf("%s: DegradedChildren = %d, want %d", desc, got.DegradedChildren, got.Degraded)
				}
				// The weight sums are the WEIGHTED decision inputs, computed by
				// the same loop and reported whatever the policy (§6.2, §6.4).
				if got.AvailableWeight != in.wAvailable ||
					got.UnknownWeight != in.wKnown-in.wAvailable ||
					got.TotalWeight != in.wTotal {
					t.Errorf("%s: weights = {available:%d unknown:%d total:%d}, want {available:%d unknown:%d total:%d}",
						desc, got.AvailableWeight, got.UnknownWeight, got.TotalWeight,
						in.wAvailable, in.wKnown-in.wAvailable, in.wTotal)
				}
				wantExceeded := func() bool {
					tol := effectiveTolerance(ns.spec)
					return tol != nil && got.Degraded > *tol
				}()
				if got.ToleranceExceeded != wantExceeded {
					t.Errorf("%s: ToleranceExceeded = %v, want %v", desc, got.ToleranceExceeded, wantExceeded)
				}
				// invariant 7: totality over the four emitted states.
				switch got.State {
				case model.StateUp, model.StateDegraded, model.StateDown, model.StateUnknown:
				default:
					t.Errorf("%s: state %q is not one of the four emittable states", desc, got.State)
				}
			}
		}
	}
}

// validQuorumThresholds enumerates every (k, f) pair a validated QUORUM group
// may carry over n enabled children: 1 <= f <= k <= n (§6.2.1). The k = n end is
// what specVariants already covered; the interior ks and interior floors are the
// configurations §14.1 asks the sweep to reach.
func validQuorumThresholds(n int) [][2]int {
	var out [][2]int
	for k := 1; k <= n; k++ {
		for f := 1; f <= k; f++ {
			out = append(out, [2]int{k, f})
		}
	}
	return out
}

// validWeightedThresholds enumerates every (T, F) pair a validated WEIGHTED
// group may carry over a total enabled weight Σw: 1 <= F <= T <= Σw (§6.2.1).
// T = Σw is the derived-quorum end; the lower Ts and interior Fs are the
// boundaries the previous sweep never reached.
func validWeightedThresholds(totalWeight int) [][2]int {
	var out [][2]int
	for t := 1; t <= totalWeight; t++ {
		for f := 1; f <= t; f++ {
			out = append(out, [2]int{t, f})
		}
	}
	return out
}

// TestExhaustiveThresholdBoundariesAgainstSpecTables sweeps QUORUM and WEIGHTED
// over *every* valid threshold/floor configuration — not only k = n and
// T = Σw — and compares each verdict against the literal §6.2 transcription in
// oracleResult (§14.1: quorum boundaries at each valid k and weighted boundaries
// at each valid T, at every valid floor). Weights are capped at four children
// (and three per child), so the input space stays small and the sweep quick.
func TestExhaustiveThresholdBoundariesAgainstSpecTables(t *testing.T) {
	cases, combos := 0, 0
	for _, weighting := range []string{"uniform", "positional"} {
		for _, mix := range allMixes(4) {
			children := mixChildren(mix)
			if weighting == "positional" {
				children = weightedChildren(mix)
			}
			in := countsOf(children)
			combos++

			for _, kf := range validQuorumThresholds(in.n) {
				spec := GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: kf[0], DegradedFloor: kf[1]}
				if got, want := Evaluate(spec, children).State, oracleResult(spec, in); got != want {
					t.Errorf("quorum k=%d f=%d mix=%q weighting=%s: state = %s, want %s",
						kf[0], kf[1], mix, weighting, got, want)
				}
				cases++
			}
			for _, tf := range validWeightedThresholds(in.wTotal) {
				spec := GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: tf[0], DegradedFloor: tf[1]}
				if got, want := Evaluate(spec, children).State, oracleResult(spec, in); got != want {
					t.Errorf("weighted T=%d F=%d mix=%q weighting=%s: state = %s, want %s",
						tf[0], tf[1], mix, weighting, got, want)
				}
				cases++
			}
		}
	}
	t.Logf("swept %d threshold configurations over %d child/weighting combinations", cases, combos)
}

// TestEmptyGroupIsTotal asserts the n == 0 row of all four policies (§6.2) as a
// totality property, not as a provable DOWN: there is nothing to prove against
// (§6.2 "The empty group", §6.7.2).
func TestEmptyGroupIsTotal(t *testing.T) {
	specs := []namedSpec{
		{"all", GroupSpec{Policy: model.PolicyAll}},
		{"any", GroupSpec{Policy: model.PolicyAny}},
		{"quorum", GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 1}},
		{"weighted", GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: 1}},
		// Thresholds that would be met trivially by an empty set must not
		// produce UP: DOWN is the defensive answer (§6.2).
		{"quorum-unset-threshold", GroupSpec{Policy: model.PolicyQuorum}},
		{"weighted-unset-threshold", GroupSpec{Policy: model.PolicyWeighted}},
		{"any-floor-1", GroupSpec{Policy: model.PolicyAny, DegradedFloor: 1}},
	}
	for _, ns := range specs {
		for _, mix := range []string{"", "e", "ee"} {
			got := Evaluate(ns.spec, mixChildren(mix))
			if got.State != model.StateDown {
				t.Errorf("%s with %q: state = %s, want DOWN (totality row n == 0)", ns.name, mix, got.State)
			}
			if got.Enabled != 0 {
				t.Errorf("%s with %q: Enabled = %d, want 0", ns.name, mix, got.Enabled)
			}
			if got.Excluded != len(mix) {
				t.Errorf("%s with %q: Excluded = %d, want %d", ns.name, mix, got.Excluded, len(mix))
			}
		}
	}
}

// TestExcludedChildrenAreNeverCounted covers §6.2's "EXCLUDED children are not
// counted in n or in any of u/g/d/x" and §5.4.5.
func TestExcludedChildrenAreNeverCounted(t *testing.T) {
	allSpecs := []namedSpec{
		{"all", GroupSpec{Policy: model.PolicyAll}},
		{"any", GroupSpec{Policy: model.PolicyAny}},
		{"quorum", GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 2}},
		{"weighted", GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: 2}},
	}
	for _, mix := range allMixes(3) {
		plain := mixChildren(mix)
		withExcluded := append(append([]Child{}, plain...),
			Child{ID: "disabled", State: model.StateExcluded, Weight: 99})
		for _, ns := range allSpecs {
			got := Evaluate(ns.spec, withExcluded)
			want := Evaluate(ns.spec, plain)
			if got.Enabled != want.Enabled || got.Up != want.Up || got.Degraded != want.Degraded ||
				got.Down != want.Down || got.Unknown != want.Unknown {
				t.Errorf("%s with %q: EXCLUDED child changed the counts: %+v vs %+v", ns.name, mix, got, want)
			}
			if got.State != want.State {
				t.Errorf("%s with %q: EXCLUDED child changed the state: %s vs %s", ns.name, mix, got.State, want.State)
			}
			if got.Excluded != 1 {
				t.Errorf("%s with %q: Excluded = %d, want 1", ns.name, mix, got.Excluded)
			}
		}
	}

	// An EXCLUDED child's weight is not part of any WEIGHTED sum either.
	// T = 10 can only be met by the UP child's weight of 1 if the disabled
	// child's weight 99 were (wrongly) counted.
	got := Evaluate(GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: 10},
		[]Child{
			{ID: "up", State: model.StateUp, Weight: 1},
			{ID: "off", State: model.StateExcluded, Weight: 99},
		})
	if got.State != model.StateDegraded {
		t.Errorf("EXCLUDED weight leaked into the WEIGHTED sums: state = %s, want DEGRADED", got.State)
	}
}

// ---------------------------------------------------------------------------
// §6.7 invariants
// ---------------------------------------------------------------------------

// TestInvariant1_PureDeterministicAndOrderIndependent: "same inputs, same
// output, no I/O" plus the §6.5 requirement that evaluation never blocks and
// never touches a clock.
func TestInvariant1_PureDeterministicAndOrderIndependent(t *testing.T) {
	for _, mix := range allMixesWithExcluded(3) {
		children := weightedChildren(mix)
		for _, ns := range invariantSpecs(children) {
			before := slices.Clone(children)

			first := Evaluate(ns.spec, children)
			second := Evaluate(ns.spec, children)
			if first != second {
				t.Errorf("%s: not deterministic: %+v vs %+v", ns.name, first, second)
			}

			reversed := slices.Clone(children)
			slices.Reverse(reversed)
			if third := Evaluate(ns.spec, reversed); third != first {
				t.Errorf("%s mix %q: child order changed the result: %+v vs %+v", ns.name, mix, third, first)
			}

			if !reflect.DeepEqual(before, children) {
				t.Fatalf("%s mix %q: Evaluate mutated its input", ns.name, mix)
			}
		}
	}
}

// TestInvariant2_DownIsProvable: for n >= 1 every DOWN is provable — no
// assignment of UNKNOWN children to a healthy state (UP or DEGRADED) produced a
// non-DOWN result. For ALL the claim is vacuous in a specific sense that
// TestInvariant2AllVacuity asserts explicitly; n == 0 is covered separately as
// totality (TestEmptyGroupIsTotal).
func TestInvariant2_DownIsProvable(t *testing.T) {
	promotions := 0
	for _, mix := range allMixes(4) {
		children := mixChildren(mix)
		idx := unknownIndices(children)
		for _, ns := range invariantSpecs(children) {
			got := Evaluate(ns.spec, children)
			if got.State != model.StateDown {
				continue
			}
			in := countsOf(children)
			if in.n == 0 {
				// The empty-group DOWN row is totality, not provability: there
				// is nothing to prove against. It is asserted in
				// TestEmptyGroupIsTotal (§6.2 "The empty group", §6.7.2).
				continue
			}
			for _, target := range []model.State{model.StateUp, model.StateDegraded} {
				for _, set := range subsets(idx) {
					promotions++
					resolved := Evaluate(ns.spec, resolve(children, set, target))
					if resolved.State != model.StateDown {
						t.Errorf("%s mix %q: DOWN is not provable: promoting %v to %s gave %s",
							ns.name, mix, set, target, resolved.State)
					}
				}
			}
		}
	}
	if promotions == 0 {
		t.Fatal("no DOWN verdict was exercised with a promotable UNKNOWN child: the test is vacuous")
	}
	t.Logf("exercised %d UNKNOWN promotions against DOWN verdicts", promotions)
}

// TestInvariant2AllVacuity asserts the §6.7.2 vacuity claim for ALL explicitly
// rather than letting it pass unnoticed.
//
// §6.7.2 says invariant 2 "holds vacuously" for ALL "because ALL never emits
// DOWN while any child is UNKNOWN". The §6.2 table orders ∃DOWN before
// ∃UNKNOWN, so ALL does emit DOWN next to an UNKNOWN child: [DOWN, UNKNOWN] is
// DOWN. The substantive claim — that an UNKNOWN child never *causes* ALL's
// verdict, and that no assignment of UNKNOWN children can change it — is
// asserted here in its precise form, and the counterexample to the literal
// phrasing is asserted too, so the discrepancy cannot hide.
func TestInvariant2AllVacuity(t *testing.T) {
	spec := GroupSpec{Policy: model.PolicyAll}
	downWithUnknown := 0
	for _, mix := range allMixes(4) {
		children := mixChildren(mix)
		in := countsOf(children)
		if in.n == 0 {
			continue // asserted as totality elsewhere
		}
		got := Evaluate(spec, children)
		if got.State != model.StateDown {
			continue
		}
		if in.d == 0 {
			t.Errorf("mix %q: ALL emitted DOWN with no DOWN child: %+v", mix, got)
		}
		if in.x > 0 {
			downWithUnknown++
		}
		// Whatever the UNKNOWN children resolve to, ALL's DOWN stands.
		for _, target := range []model.State{model.StateUp, model.StateDegraded, model.StateDown} {
			for _, set := range subsets(unknownIndices(children)) {
				if resolved := Evaluate(spec, resolve(children, set, target)); resolved.State != model.StateDown {
					t.Errorf("mix %q: ALL's DOWN changed to %s when %v became %s", mix, resolved.State, set, target)
				}
			}
		}
	}
	if downWithUnknown == 0 {
		t.Fatal("expected ALL to emit DOWN alongside an UNKNOWN child ([DOWN, UNKNOWN]); " +
			"§6.7.2's literal phrasing 'never emits DOWN while any child is UNKNOWN' is contradicted by the §6.2 table order — " +
			"the honest reading is that UNKNOWN children never *cause* DOWN, which is asserted above")
	}

	// ALL's DOWN is exactly "some enabled child is DOWN".
	for _, mix := range allMixes(4) {
		children := mixChildren(mix)
		in := countsOf(children)
		if in.n == 0 {
			continue
		}
		got := Evaluate(spec, children)
		if want := in.d > 0; (got.State == model.StateDown) != want {
			t.Errorf("mix %q: DOWN = %v, want %v (DOWN only when a child is DOWN)", mix, got.State == model.StateDown, want)
		}
	}
}

// TestInvariant3_DegradedChildNeverCausesDown: "DEGRADED children always count
// as available. A degraded child can never, on its own, make a parent DOWN."
// (§6.4)
func TestInvariant3_DegradedChildNeverCausesDown(t *testing.T) {
	for _, mix := range allMixes(4) {
		children := mixChildren(mix)
		in := countsOf(children)
		for _, ns := range invariantSpecs(children) {
			got := Evaluate(ns.spec, children)

			if got.State == model.StateDown {
				// Upgrading DEGRADED children to UP must not rescue or change
				// the verdict: it cannot have been the degradation that made
				// the group DOWN.
				upgraded := slices.Clone(children)
				for i := range upgraded {
					if upgraded[i].State == model.StateDegraded {
						upgraded[i].State = model.StateUp
					}
				}
				if res := Evaluate(ns.spec, upgraded); res.State != model.StateDown {
					t.Errorf("%s mix %q: DEGRADED child caused DOWN (UP-grading them gave %s)",
						ns.name, mix, res.State)
				}
			}

			// "a group whose only non-UP children are DEGRADED is not DOWN"
			if in.n >= 1 && in.d == 0 && in.x == 0 && thresholdsFitEnabled(children, ns.spec) {
				if got.State == model.StateDown {
					t.Errorf("%s mix %q: group is DOWN although every enabled child is UP or DEGRADED",
						ns.name, mix)
				}
			}
		}
	}
}

// TestInvariant4_UnknownOnlyWhenUndecided: "A parent is never UNKNOWN when DOWN
// is provable" (§6.7.4). A witness that DOWN is not provable is a resolution of
// the UNKNOWN children that yields a non-DOWN verdict; promoting every UNKNOWN
// child to UP is such a witness, and here it must exist.
func TestInvariant4_UnknownOnlyWhenUndecided(t *testing.T) {
	unknownVerdicts := 0
	for _, mix := range allMixes(4) {
		children := mixChildren(mix)
		idx := unknownIndices(children)
		for _, ns := range invariantSpecs(children) {
			got := Evaluate(ns.spec, children)
			if got.State != model.StateUnknown {
				continue
			}
			unknownVerdicts++
			if len(idx) == 0 {
				t.Errorf("%s mix %q: UNKNOWN with no UNKNOWN child: %+v", ns.name, mix, got)
				continue
			}
			var witness model.State
			found := false
			for _, target := range []model.State{model.StateUp, model.StateDegraded} {
				if res := Evaluate(ns.spec, resolve(children, idx, target)); res.State != model.StateDown {
					witness, found = res.State, true
					break
				}
			}
			if !found {
				t.Errorf("%s mix %q: UNKNOWN although every resolution gives DOWN (DOWN is provable)", ns.name, mix)
			} else if witness == model.StateUnknown {
				t.Errorf("%s mix %q: UNKNOWN survived resolving every UNKNOWN child", ns.name, mix)
			}
		}
	}
	if unknownVerdicts == 0 {
		t.Fatal("no UNKNOWN verdict was exercised: the test is vacuous")
	}
}

// TestInvariant5_UnknownNeverResolvesToUp: "UNKNOWN never silently resolves to
// UP" (§6.7.5). Two forms:
//   - demoting every UNKNOWN child to DOWN must not change a UP verdict, so the
//     group was UP on evidence that does not depend on the unknowns;
//   - ALL and ANY (at its default floor) additionally require the fail-closed
//     form: an UNKNOWN child anywhere means the group is not UP at all.
func TestInvariant5_UnknownNeverResolvesToUp(t *testing.T) {
	for _, mix := range allMixes(4) {
		children := mixChildren(mix)
		idx := unknownIndices(children)
		for _, ns := range invariantSpecs(children) {
			got := Evaluate(ns.spec, children)
			if got.State != model.StateUp {
				continue
			}
			demoted := resolve(children, idx, model.StateDown)
			if res := Evaluate(ns.spec, demoted); res.State != model.StateUp {
				t.Errorf("%s mix %q: UP depended on an UNKNOWN child (demoting them gave %s)",
					ns.name, mix, res.State)
			}
			failClosed := ns.spec.Policy == model.PolicyAll ||
				(ns.spec.Policy == model.PolicyAny && ns.spec.DegradedFloor == 0)
			if failClosed && got.Unknown > 0 {
				t.Errorf("%s mix %q: UP with %d UNKNOWN child(ren)", ns.name, mix, got.Unknown)
			}
		}
	}
}

// TestInvariant6_ToleranceOnlyLowersUpToDegraded (§6.4, §6.7.6).
func TestInvariant6_ToleranceOnlyLowersUpToDegraded(t *testing.T) {
	tolerances := []*int{nil, ptr(0), ptr(1), ptr(2), ptr(99)}
	huge := 1 << 20
	for _, mix := range allMixes(4) {
		children := mixChildren(mix)
		for _, base := range specVariants(children) {
			// The policy-row baseline has no tolerance at all. An explicit
			// huge value expresses that for every policy, including ANY, whose
			// omitted tolerance is 0 rather than unlimited.
			noTolerance := base.spec
			noTolerance.TolerateDegraded = ptr(huge)
			unlimited := Evaluate(noTolerance, children)
			for _, tol := range tolerances {
				spec := base.spec
				spec.TolerateDegraded = tol
				got := Evaluate(spec, children)
				desc := fmt.Sprintf("%s mix %q tolerate=%v", base.name, mix, tol)

				switch {
				case unlimited.State == model.StateUp:
					if got.State != model.StateUp && got.State != model.StateDegraded {
						t.Errorf("%s: tolerance produced %s from UP (only DEGRADED is allowed)", desc, got.State)
					}
				default:
					if got.State != unlimited.State {
						t.Errorf("%s: tolerance changed %s to %s", desc, unlimited.State, got.State)
					}
				}
				if got.Enabled != unlimited.Enabled || got.Up != unlimited.Up ||
					got.Degraded != unlimited.Degraded || got.Down != unlimited.Down ||
					got.Unknown != unlimited.Unknown {
					t.Errorf("%s: tolerance changed the counts: %+v vs %+v", desc, got, unlimited)
				}
				if got.DegradedChildren != unlimited.DegradedChildren {
					t.Errorf("%s: tolerance changed DegradedChildren: %d vs %d",
						desc, got.DegradedChildren, unlimited.DegradedChildren)
				}
				effective := effectiveTolerance(spec)
				want := effective != nil && got.Degraded > *effective
				if got.ToleranceExceeded != want {
					t.Errorf("%s: ToleranceExceeded = %v, want %v", desc, got.ToleranceExceeded, want)
				}
			}
		}
	}
}

// TestInvariant7_TotalityOverAllClassifications: every policy is total over the
// five child classifications, including n == 0 (§6.7.7).
func TestInvariant7_TotalityOverAllClassifications(t *testing.T) {
	seen := map[model.State]int{}
	for _, mix := range allMixesWithExcluded(3) {
		children := weightedChildren(mix)
		for _, ns := range invariantSpecs(children) {
			got := Evaluate(ns.spec, children)
			switch got.State {
			case model.StateUp, model.StateDegraded, model.StateDown, model.StateUnknown:
			default:
				t.Fatalf("%s mix %q: undefined result %q", ns.name, mix, got.State)
			}
			if got.Enabled+got.Excluded != len(children) {
				t.Fatalf("%s mix %q: Enabled+Excluded = %d, want %d",
					ns.name, mix, got.Enabled+got.Excluded, len(children))
			}
			if got.Up+got.Degraded+got.Down+got.Unknown != got.Enabled {
				t.Fatalf("%s mix %q: classifications do not sum to Enabled: %+v", ns.name, mix, got)
			}
			seen[got.State]++
		}
	}
	for _, st := range []model.State{model.StateUp, model.StateDegraded, model.StateDown, model.StateUnknown} {
		if seen[st] == 0 {
			t.Errorf("no input produced %s; the sweep is not covering the state space", st)
		}
	}
}

// TestInvariant8_FloorAtQuorumNeverOwnDegraded: a group whose degraded floor
// equals its quorum threshold never emits DEGRADED from its own policy
// (§6.2.1, §6.7.8). DEGRADED may still arrive through the §6.4 tolerance pass,
// which is why ToleranceExceeded is part of the assertion. For ANY the omitted
// tolerance is 0, so "the policy row alone" is observed by supplying an explicit
// unlimited allowance.
func TestInvariant8_FloorAtQuorumNeverOwnDegraded(t *testing.T) {
	for _, mix := range allMixes(4) {
		children := mixChildren(mix)
		for _, ns := range collapsedFloorSpecs(children) {
			got := Evaluate(ns.spec, children)
			if got.State == model.StateDegraded && !got.ToleranceExceeded {
				t.Errorf("%s mix %q: floor == quorum emitted DEGRADED from its own policy: %+v",
					ns.name, mix, got)
			}

			unlimited := ns.spec
			unlimited.TolerateDegraded = ptr(1 << 20)
			if got := Evaluate(unlimited, children); got.State == model.StateDegraded {
				t.Errorf("%s mix %q: floor == quorum emitted DEGRADED with the tolerance pass disabled: %+v",
					ns.name, mix, got)
			}
		}
	}
}

// TestInvariant9_SharedChildAndUnmutatedInputs: a shared resource is evaluated
// identically for each of its parents, and the evaluator never mutates the
// child slice it is given (§6.5, §6.7.9).
func TestInvariant9_SharedChildAndUnmutatedInputs(t *testing.T) {
	shared := Child{ID: "db", State: model.StateDegraded, Weight: 2}
	parents := []namedSpec{
		{"parent-all", GroupSpec{Policy: model.PolicyAll}},
		{"parent-any", GroupSpec{Policy: model.PolicyAny}},
		{"parent-quorum", GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 2}},
		{"parent-weighted", GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: 2}},
	}

	// The same Child value, in each parent, alongside a different sibling: the
	// child's own contribution must be identical wherever it appears.
	sibling := Child{ID: "api", State: model.StateUp, Weight: 1}
	snapshot := slices.Clone([]Child{shared, sibling})

	first := make(map[string]Result, len(parents))
	for _, p := range parents {
		kidsForParent := []Child{shared, sibling}
		first[p.name] = Evaluate(p.spec, kidsForParent)
	}
	// Re-evaluating in a different order for a different parent must reproduce
	// the same verdict for the same spec, and the shared child is untouched.
	for _, p := range parents {
		again := Evaluate(p.spec, []Child{sibling, shared})
		if again != first[p.name] {
			t.Errorf("%s: shared child evaluated differently on the second parent call: %+v vs %+v",
				p.name, again, first[p.name])
		}
	}
	if !reflect.DeepEqual([]Child{shared, sibling}, snapshot) {
		t.Fatal("shared Child values were mutated")
	}
	if shared != (Child{ID: "db", State: model.StateDegraded, Weight: 2}) {
		t.Fatal("shared Child was mutated")
	}

	// Deep equality of the input slice across a full sweep.
	for _, mix := range allMixes(4) {
		children := weightedChildren(mix)
		for _, ns := range invariantSpecs(children) {
			before := slices.Clone(children)
			Evaluate(ns.spec, children)
			if !reflect.DeepEqual(before, children) {
				t.Fatalf("%s mix %q: input slice changed", ns.name, mix)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// §6.4 tolerance, floor independence, weighted boundaries, ANY vs QUORUM
// ---------------------------------------------------------------------------

// TestToleranceBothDirections covers §14.1's "tolerate_degraded in both
// directions: absorbing and strict, across all four policies".
func TestToleranceBothDirections(t *testing.T) {
	cases := []struct {
		name    string
		spec    GroupSpec
		mix     string
		want    map[string]model.State // keyed by "nil", "0", "1", "2"
		comment string
	}{
		{
			name: "all",
			spec: GroupSpec{Policy: model.PolicyAll},
			mix:  "ugg",
			want: map[string]model.State{"nil": model.StateUp, "0": model.StateDegraded, "1": model.StateDegraded, "2": model.StateUp},
		},
		{
			name: "any-floor-at-quorum",
			spec: GroupSpec{Policy: model.PolicyAny, DegradedFloor: 2},
			mix:  "ug",
			// ANY's omitted tolerance is 0, so "nil" behaves as an explicit 0
			// (spec decision 3).
			want: map[string]model.State{"nil": model.StateDegraded, "0": model.StateDegraded, "1": model.StateUp, "2": model.StateUp},
		},
		{
			name: "quorum",
			spec: GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 2},
			mix:  "ug",
			want: map[string]model.State{"nil": model.StateUp, "0": model.StateDegraded, "1": model.StateUp, "2": model.StateUp},
		},
		{
			name: "weighted",
			spec: GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: 2},
			mix:  "ug",
			want: map[string]model.State{"nil": model.StateUp, "0": model.StateDegraded, "1": model.StateUp, "2": model.StateUp},
		},
	}
	for _, tc := range cases {
		children := mixChildren(tc.mix)
		for key, want := range tc.want {
			spec := tc.spec
			switch key {
			case "nil":
				spec.TolerateDegraded = nil
			default:
				n, err := strconv.Atoi(key)
				if err != nil {
					t.Fatal(err)
				}
				spec.TolerateDegraded = ptr(n)
			}
			got := Evaluate(spec, children)
			if got.State != want {
				t.Errorf("%s mix %q tolerate=%s: state = %s, want %s",
					tc.name, tc.mix, key, got.State, want)
			}
		}
	}

	// Strict tolerance never manufactures a verdict: a group that is not UP
	// stays exactly where it was (§6.4, §6.7.6).
	strict := GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 3, TolerateDegraded: ptr(0)}
	got := Evaluate(strict, mixChildren("ugdd"))
	if got.State != model.StateDegraded || !got.ToleranceExceeded || got.DegradedChildren != 1 {
		t.Errorf("strict tolerance moved a non-UP verdict: %+v, want DEGRADED with ToleranceExceeded", got)
	}
}

// TestFloorAndToleranceAreIndependent is §14.1's degraded_floor independence
// case (§6.4): the floor removes the group's own DEGRADED output, but a
// DEGRADED child still pulls the group to DEGRADED through tolerate_degraded.
func TestFloorAndToleranceAreIndependent(t *testing.T) {
	// db-cluster: ANY over three children, one DEGRADED. A floor at the quorum
	// threshold no longer collapses the band: the policy row is UP (every child
	// is available), and ANY's default tolerance of 0 is what reports DEGRADED.
	atQuorum := Evaluate(GroupSpec{Policy: model.PolicyAny, DegradedFloor: 3},
		mixChildren("uug"))
	if atQuorum.State != model.StateDegraded {
		t.Errorf("ANY with floor == n = 3 over %q: state = %s, want DEGRADED (the tolerance pass, §6.4)",
			"uug", atQuorum.State)
	}
	if !atQuorum.ToleranceExceeded {
		t.Error("floor == n: ToleranceExceeded = false, want true (the tolerance, not the floor, decided)")
	}
	if atQuorum.DegradedChildren != 1 {
		t.Errorf("DegradedChildren = %d, want 1 (reported whatever the configuration)",
			atQuorum.DegradedChildren)
	}

	// The same children with a generous tolerance: the policy row is UP and the
	// child's degradation is absorbed. The floor did not change.
	absorbed := Evaluate(GroupSpec{Policy: model.PolicyAny, DegradedFloor: 3, TolerateDegraded: ptr(1)},
		mixChildren("uug"))
	if absorbed.State != model.StateUp || absorbed.ToleranceExceeded {
		t.Errorf("floor == quorum with tolerance 1: %+v, want UP (the tolerance absorbed the child)", absorbed)
	}

	// §6.4's worked example: web-stack (ALL) over [api, db-cluster] where the
	// cluster reports DEGRADED.
	webStack := func(tol *int) Result {
		return Evaluate(GroupSpec{Policy: model.PolicyAll, TolerateDegraded: tol},
			[]Child{
				{ID: "api", State: model.StateUp, Weight: 1},
				{ID: "db-cluster", State: model.StateDegraded, Weight: 1},
			})
	}
	if got := webStack(ptr(0)); got.State != model.StateDegraded {
		t.Errorf("web-stack tolerate_degraded: 0 -> %s, want DEGRADED", got.State)
	}
	if got := webStack(ptr(2)); got.State != model.StateUp {
		t.Errorf("web-stack tolerate_degraded: 2 -> %s, want UP", got.State)
	}
	if got := webStack(nil); got.State != model.StateUp {
		t.Errorf("web-stack default (unlimited) -> %s, want UP", got.State)
	}

	// And the cluster's own band, floors 1 and 2, from the §6.2.1 example.
	if got := Evaluate(GroupSpec{Policy: model.PolicyAny}, mixChildren("udd")); got.State != model.StateDegraded {
		t.Errorf("db-cluster floor 1 -> %s, want DEGRADED", got.State)
	}
	if got := Evaluate(GroupSpec{Policy: model.PolicyAny, DegradedFloor: 2}, mixChildren("udd")); got.State != model.StateDown {
		t.Errorf("db-cluster floor 2 -> %s, want DOWN", got.State)
	}
}

// TestWeightedThresholdBoundaries covers §14.1's weighted boundaries at F = 1,
// F = T and an interior F, including the exact boundaries Σ == T, Σ == T-1,
// Σ == F and Σ == F-1.
func TestWeightedThresholdBoundaries(t *testing.T) {
	unit := func(t, f int) GroupSpec {
		return GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: t, DegradedFloor: f}
	}
	cases := []struct {
		name  string
		spec  GroupSpec
		mix   string
		ws    []int
		want  model.State
		bound string
	}{
		// F = 1, T = 3, unit weights.
		{"F=1", unit(3, 1), "uuu", []int{1, 1, 1}, model.StateUp, "Σ == T"},
		{"F=1", unit(3, 1), "uud", []int{1, 1, 1}, model.StateDegraded, "Σ == T-1, Σ >= F"},
		{"F=1", unit(3, 1), "uux", []int{1, 1, 1}, model.StateUnknown, "Σ + Σw(UNKNOWN) == T"},
		{"F=1", unit(3, 1), "udd", []int{1, 1, 1}, model.StateDegraded, "Σ == F"},
		{"F=1", unit(3, 1), "ddd", []int{1, 1, 1}, model.StateDown, "Σ == F-1"},
		{"F=1", unit(3, 1), "ddx", []int{1, 1, 1}, model.StateUnknown, "Σ + Σw(UNKNOWN) == F"},

		// F = T = 3: the band is empty (§6.2.1).
		{"F=T", unit(3, 3), "uuu", []int{1, 1, 1}, model.StateUp, "Σ == T"},
		{"F=T", unit(3, 3), "uud", []int{1, 1, 1}, model.StateDown, "Σ == T-1 < F"},
		{"F=T", unit(3, 3), "uux", []int{1, 1, 1}, model.StateUnknown, "Σ + Σw(UNKNOWN) >= T"},
		{"F=T", unit(3, 3), "uug", []int{1, 1, 1}, model.StateUp, "DEGRADED counts as available"},

		// Interior F = 2 with mixed weights (1, 2, 3), T = 4.
		{"F interior", unit(4, 2), "ugd", []int{1, 2, 3}, model.StateDegraded, "Σ == T-1 == 3 >= F"},
		{"F interior", unit(4, 2), "ugx", []int{1, 2, 3}, model.StateUnknown, "Σ + Σw(UNKNOWN) == 6 >= T"},
		{"F interior", unit(4, 2), "udd", []int{1, 2, 3}, model.StateDown, "Σ == F-1 == 1"},
		{"F interior", unit(4, 2), "gdd", []int{1, 2, 3}, model.StateDown, "Σ == 1 < F"},
		{"F interior", unit(4, 2), "g", []int{2}, model.StateDegraded, "Σ == F == 2"},
		{"F interior", unit(4, 2), "ggd", []int{1, 2, 3}, model.StateDegraded, "Σ == T-1 == 3 >= F"},
		{"F interior", unit(4, 2), "ggg", []int{1, 2, 3}, model.StateUp, "Σ == T+2 == 6 >= T"},
		{"F interior", unit(4, 2), "uud", []int{1, 2, 3}, model.StateDegraded, "Σ == T-1 == 3"},
		{"F interior", unit(4, 2), "uuu", []int{1, 2, 3}, model.StateUp, "Σ == 6 >= T"},
		{"F interior", unit(4, 2), "udx", []int{1, 2, 3}, model.StateUnknown, "Σ + Σw(UNKNOWN) == 4 >= T, checked before the floor rows"},
	}
	for _, tc := range cases {
		var children []Child
		for i, r := range tc.mix {
			children = append(children, Child{
				ID:     string(r) + strconv.Itoa(i),
				State:  map[rune]model.State{'u': model.StateUp, 'g': model.StateDegraded, 'd': model.StateDown, 'x': model.StateUnknown}[r],
				Weight: tc.ws[i],
			})
		}
		got := Evaluate(tc.spec, children)
		if got.State != tc.want {
			t.Errorf("%s mix %q weights %v: state = %s, want %s (%s)",
				tc.name, tc.mix, tc.ws, got.State, tc.want, tc.bound)
		}
	}
}

// TestAnyVersusQuorumKOne asserts that the difference between ANY and
// QUORUM(k=1) is real: QUORUM(k=1) asks only whether anything is available,
// ANY additionally reports lost redundancy (§6.2).
func TestAnyVersusQuorumKOne(t *testing.T) {
	anySpec := GroupSpec{Policy: model.PolicyAny}
	q1 := GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 1}
	for _, mix := range []string{"udd", "uud", "uxd", "uxx"} {
		children := mixChildren(mix)
		gotAny := Evaluate(anySpec, children)
		gotQ1 := Evaluate(q1, children)
		if gotAny.State == model.StateDegraded && gotQ1.State == model.StateUp {
			continue // the deliberate difference
		}
		t.Errorf("mix %q: ANY = %s, QUORUM(k=1) = %s; ANY must report lost redundancy where QUORUM(k=1) does not",
			mix, gotAny.State, gotQ1.State)
	}
	if got := Evaluate(anySpec, mixChildren("uu")); got.State != model.StateUp {
		t.Errorf("ANY with every child UP = %s, want UP", got.State)
	}
}

// ---------------------------------------------------------------------------
// count reporting and defensive configurations
// ---------------------------------------------------------------------------

// TestCountsAreAlwaysReported: the API always reports degraded_children and
// whether the tolerance was exceeded, regardless of the configured value (§6.4).
func TestCountsAreAlwaysReported(t *testing.T) {
	specs := []GroupSpec{
		{Policy: model.PolicyAll, TolerateDegraded: nil},
		{Policy: model.PolicyAll, TolerateDegraded: ptr(1)},
		{Policy: model.PolicyAny},
		{Policy: model.PolicyQuorum, QuorumThreshold: 2},
		{Policy: model.PolicyWeighted, QuorumThreshold: 2},
	}
	for _, spec := range specs {
		got := Evaluate(spec, mixChildren("ugdxe"))
		want := countsOf(mixChildren("ugdxe"))
		if got.Enabled != want.n || got.Up != want.u || got.Degraded != want.g ||
			got.Down != want.d || got.Unknown != want.x || got.Excluded != 1 {
			t.Errorf("%+v: counts = %+v, want %+v with Excluded 1", spec, got, want)
		}
		if got.DegradedChildren != want.g {
			t.Errorf("%+v: DegradedChildren = %d, want %d", spec, got.DegradedChildren, want.g)
		}
	}
}

// TestWeightSumsAreAlwaysReported: AvailableWeight, UnknownWeight and
// TotalWeight are the WEIGHTED decision inputs, in weight units, computed from
// the same loop as the counts and reported whatever the policy (§6.2). UP and
// DEGRADED both count as available (§6.3), UNKNOWN is its own sum, DOWN is in
// none of them, and an EXCLUDED child contributes to none of the three (§6.2).
func TestWeightSumsAreAlwaysReported(t *testing.T) {
	children := []Child{
		{ID: "u", State: model.StateUp, Weight: 2},
		{ID: "g", State: model.StateDegraded, Weight: 3},
		{ID: "d", State: model.StateDown, Weight: 5},
		{ID: "x", State: model.StateUnknown, Weight: 7},
		{ID: "e", State: model.StateExcluded, Weight: 11},
	}
	specs := []GroupSpec{
		{Policy: model.PolicyAll},
		{Policy: model.PolicyAny},
		{Policy: model.PolicyQuorum, QuorumThreshold: 2},
		{Policy: model.PolicyWeighted, QuorumThreshold: 5},
		{Policy: model.Policy("bogus")}, // the defensive fallback reports them too
	}
	for _, spec := range specs {
		got := Evaluate(spec, children)
		if got.AvailableWeight != 5 {
			t.Errorf("%s: AvailableWeight = %d, want 5 (Σw UP+DEGRADED)", spec.Policy, got.AvailableWeight)
		}
		if got.UnknownWeight != 7 {
			t.Errorf("%s: UnknownWeight = %d, want 7 (Σw UNKNOWN)", spec.Policy, got.UnknownWeight)
		}
		if got.TotalWeight != 17 {
			t.Errorf("%s: TotalWeight = %d, want 17 (Σw over enabled; the EXCLUDED weight 11 must not count)",
				spec.Policy, got.TotalWeight)
		}
	}

	t.Run("absent weight sums as given, no normalization", func(t *testing.T) {
		// eval.Child.Weight is expected positive (§6.2); an absent (zero)
		// weight contributes zero. The evaluator reports exactly what it is
		// given and invents no default — normalization is the loader's job, so
		// TotalWeight is not back-filled.
		got := Evaluate(GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: 4}, []Child{
			{ID: "unset", State: model.StateUp},
			{ID: "set", State: model.StateUp, Weight: 4},
		})
		if got.AvailableWeight != 4 || got.UnknownWeight != 0 || got.TotalWeight != 4 {
			t.Errorf("weights = {available:%d unknown:%d total:%d}, want {4 0 4}: an absent weight is zero, not one",
				got.AvailableWeight, got.UnknownWeight, got.TotalWeight)
		}
	})

	t.Run("an all-UNKNOWN group puts its whole total in unknown", func(t *testing.T) {
		// weightedChildren("xxx") gives weights 1, 2, 3.
		got := Evaluate(GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: 1}, weightedChildren("xxx"))
		if got.AvailableWeight != 0 || got.TotalWeight != 6 || got.UnknownWeight != got.TotalWeight {
			t.Errorf("weights = {available:%d unknown:%d total:%d}, want {0 6 6}",
				got.AvailableWeight, got.UnknownWeight, got.TotalWeight)
		}
	})
}

// TestDefensiveConfigurationsAreTotal: configurations that validation rejects
// must still produce a defined, fail-closed verdict rather than a panic (§6.7.7
// totality is unconditional; §6.5 purity).
func TestDefensiveConfigurationsAreTotal(t *testing.T) {
	t.Run("unknown policy falls back to fail-closed ALL", func(t *testing.T) {
		spec := GroupSpec{Policy: model.Policy("bogus")}
		for _, mix := range allMixes(3) {
			got := Evaluate(spec, mixChildren(mix))
			want := Evaluate(GroupSpec{Policy: model.PolicyAll}, mixChildren(mix))
			if got.State != want.State {
				t.Errorf("mix %q: state = %s, want %s", mix, got.State, want.State)
			}
		}
	})

	t.Run("unset quorum is derived, never a free pass", func(t *testing.T) {
		for _, mix := range allMixes(3) {
			children := mixChildren(mix)
			n, _ := enabled(children)
			if n < 1 {
				n = 1
			}
			gotQ := Evaluate(GroupSpec{Policy: model.PolicyQuorum}, children)
			wantQ := Evaluate(GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: n}, children)
			if gotQ.State != wantQ.State {
				t.Errorf("quorum unset, mix %q: %s, want %s (derived k = n)", mix, gotQ.State, wantQ.State)
			}
			// An unset (zero) WEIGHTED threshold derives T = Σw, so the group
			// must mirror the explicitly-configured T = Σw group rather than
			// treating zero as "quorum trivially met" (§6.2.1). The floor is
			// left unset too, exercising its fallback to 1.
			_, totalWeight := enabled(children)
			if totalWeight < 1 {
				totalWeight = 1
			}
			gotW := Evaluate(GroupSpec{Policy: model.PolicyWeighted}, children)
			wantW := Evaluate(GroupSpec{Policy: model.PolicyWeighted, QuorumThreshold: totalWeight}, children)
			if gotW.State != wantW.State {
				t.Errorf("weighted unset, mix %q: %s, want %s (derived T = Σw = %d)",
					mix, gotW.State, wantW.State, totalWeight)
			}
			if gotW.State == model.StateUp && countsOf(children).wAvailable < totalWeight {
				t.Errorf("weighted unset, mix %q: UP with unavailable weight %d < derived T %d",
					mix, countsOf(children).wAvailable, totalWeight)
			}
		}
		// A group with a DOWN child is never UP under an unset quorum.
		if got := Evaluate(GroupSpec{Policy: model.PolicyQuorum}, mixChildren("ud")); got.State == model.StateUp {
			t.Errorf("quorum with unset threshold reported UP for %q: %+v", "ud", got)
		}
	})

	t.Run("quorum k larger than the enabled children never reports UP", func(t *testing.T) {
		spec := GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 5}
		for _, mix := range allMixes(3) {
			got := Evaluate(spec, mixChildren(mix))
			if got.State == model.StateUp {
				t.Errorf("mix %q: UP although k cannot be met: %+v", mix, got)
			}
		}
	})

	t.Run("floor above quorum collapses instead of panicking", func(t *testing.T) {
		for _, mix := range allMixes(3) {
			children := mixChildren(mix)
			above := Evaluate(GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 2, DegradedFloor: 7}, children)
			at := Evaluate(GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 2, DegradedFloor: 2}, children)
			if above.State != at.State {
				t.Errorf("mix %q: floor 7 -> %s, floor 2 -> %s; both collapse the band",
					mix, above.State, at.State)
			}
			if above.State == model.StateDegraded {
				t.Errorf("mix %q: floor above quorum emitted DEGRADED: %+v", mix, above)
			}
		}
	})

	t.Run("negative floor resolves to the default", func(t *testing.T) {
		for _, mix := range allMixes(3) {
			children := mixChildren(mix)
			neg := Evaluate(GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 2, DegradedFloor: -3}, children)
			def := Evaluate(GroupSpec{Policy: model.PolicyQuorum, QuorumThreshold: 2}, children)
			if neg.State != def.State {
				t.Errorf("mix %q: floor -3 -> %s, default -> %s", mix, neg.State, def.State)
			}
		}
	})

	t.Run("unrecognised child classification is UNKNOWN", func(t *testing.T) {
		children := []Child{
			{ID: "odd", State: model.State("bogus"), Weight: 1},
			{ID: "up", State: model.StateUp, Weight: 1},
		}
		got := Evaluate(GroupSpec{Policy: model.PolicyAll}, children)
		if got.State != model.StateUnknown || got.Unknown != 1 || got.Enabled != 2 {
			t.Errorf("state = %s, unknown = %d, enabled = %d; want UNKNOWN, 1, 2", got.State, got.Unknown, got.Enabled)
		}
	})
}
