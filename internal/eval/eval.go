// Package eval implements the pure group-state evaluator described by spec §6:
// hierarchical group policies (§6.2), the degraded floor (§6.2.1), degraded
// propagation across group boundaries (§6.4) and the purity requirement (§6.5).
//
// Evaluate is a total, deterministic function of its arguments. It performs no
// I/O, consults no clock, never blocks and never mutates its input. Those
// properties are what keep a group's UNKNOWN bounded: because max_age bounds
// how long a child can be UNKNOWN and the evaluator is total over its inputs, a
// group's UNKNOWN always resolves without the evaluator ever observing time
// (§6.5).
package eval

import "github.com/sodawithoutsparkles/uptime-risu/internal/model"

// defaultDegradedFloor is the permissive floor of §6.2.1: "the more common
// operational question is 'is anything still serving'".
const defaultDegradedFloor = 1

// Child is one member of a group as the evaluator sees it. State is the child's
// own resolved state. EXCLUDED children are disabled or removed (§5.4.5): they
// are not counted in n or in u/g/d/x, contribute nothing to any threshold, and
// appear only in Result.Excluded (§6.2).
type Child struct {
	ID     string
	State  model.State
	Weight int // positive integer; meaningful for WEIGHTED only (§6.2)
}

// GroupSpec is a group's own evaluation configuration.
type GroupSpec struct {
	Policy model.Policy

	// QuorumThreshold is k for QUORUM and T for WEIGHTED (§6.2) — a count for
	// QUORUM, a weight sum for WEIGHTED. Zero means unset: ALL and ANY derive
	// their quorum from the enabled child count and ignore this field
	// (§6.2.1). Config validation requires a positive value for QUORUM and
	// WEIGHTED; see effectiveQuorum for the defensive fallback.
	QuorumThreshold int

	// DegradedFloor is f for ALL, ANY and QUORUM and F for WEIGHTED, in the
	// policy's own units (§6.2.1). Zero means unset and resolves to the
	// permissive default of 1. Config validation requires
	// 1 <= floor <= quorum threshold.
	DegradedFloor int

	// TolerateDegraded is the number of DEGRADED children the group absorbs
	// before it drops from UP to DEGRADED (§6.4), applied after the policy row.
	// nil means unlimited — the default for every policy except ANY, where an
	// omitted value behaves as 0 (the adopted ANY table, spec decision 3;
	// see effectiveTolerance).
	TolerateDegraded *int
}

// Result is the evaluated state plus the decision inputs. The counts and the
// tolerance verdict are always reported, whatever the configuration: tolerance
// is a presentation allowance, not a way to hide information (§6.4).
type Result struct {
	State model.State

	Enabled  int
	Up       int
	Degraded int
	Down     int
	Unknown  int
	Excluded int

	// DegradedChildren is the number of enabled children in DEGRADED state; it
	// is what TolerateDegraded is compared against (§6.4).
	DegradedChildren int
	// ToleranceExceeded reports whether DegradedChildren is above the
	// *effective* allowance: the configured tolerate_degraded, or the ANY
	// policy's 0 when the value is omitted (§6.4; see effectiveTolerance). It is
	// always false when the effective allowance is unlimited.
	ToleranceExceeded bool

	// AvailableWeight, UnknownWeight and TotalWeight are the WEIGHTED decision
	// inputs in weight units, computed by the same loop as the counts (§6.2).
	// AvailableWeight is Σw over UP and DEGRADED enabled children (both count
	// as available, §6.3); UnknownWeight is Σw over UNKNOWN enabled children;
	// TotalWeight is Σw over every enabled child. They are always reported,
	// whatever the policy and configuration: like the counts and the tolerance
	// verdict, they are the decision inputs, not a hidden internal (§6.4's
	// presentation rule). EXCLUDED children contribute to none of them.
	//
	// Child.Weight is expected to be positive; TotalWeight sums exactly the
	// weights it is given and applies no normalization.
	AvailableWeight int
	UnknownWeight   int
	TotalWeight     int
}

// counts is the decision input of every §6.2 table: n, the four classification
// counts over enabled children, and the weight sums WEIGHTED needs (F and T are
// weight sums, §6.2).
type counts struct {
	n, u, g, d, x              int
	wAvailable, wKnown, wTotal int
}

// Evaluate computes a group's state from its own configuration and the resolved
// states of its children (§6.2, §6.4). It is pure, total and never mutates
// children (§6.5).
func Evaluate(spec GroupSpec, children []Child) Result {
	var (
		res    Result
		wAvail int // Σw over UP + DEGRADED
		wKnown int // Σw over UP + DEGRADED + UNKNOWN
		wTotal int // Σw over every enabled child
	)
	for _, c := range children {
		if c.State == model.StateExcluded {
			res.Excluded++
			continue
		}
		res.Enabled++
		wTotal += c.Weight
		switch c.State {
		case model.StateUp:
			res.Up++
			wAvail += c.Weight
			wKnown += c.Weight
		case model.StateDegraded:
			res.Degraded++
			wAvail += c.Weight
			wKnown += c.Weight
		case model.StateDown:
			res.Down++
		case model.StateUnknown:
			res.Unknown++
			wKnown += c.Weight
		default:
			// Totality is unconditional (§6.7.7). A classification outside the
			// five §5.4.1 states cannot come from validated configuration;
			// the conservative reading is UNKNOWN — "no trustworthy
			// observation" (§6.3) — never a healthy assumption.
			res.Unknown++
			wKnown += c.Weight
		}
	}

	state := evaluatePolicy(spec, counts{
		n: res.Enabled, u: res.Up, g: res.Degraded, d: res.Down, x: res.Unknown,
		wAvailable: wAvail, wKnown: wKnown, wTotal: wTotal,
	})

	// The weight sums are the decision inputs of the same loop that produced
	// the counts, reported whatever the policy (§6.2, §6.4). UnknownWeight is
	// the unknown part of the known weight: wKnown counts UP, DEGRADED and
	// UNKNOWN, so subtracting the available weight leaves UNKNOWN.
	res.AvailableWeight = wAvail
	res.UnknownWeight = wKnown - wAvail
	res.TotalWeight = wTotal

	// §6.4 tolerance pass, applied after the policy row: a parent decides how
	// much of its children's degradation to absorb. It is monotone — it may
	// only lower UP to DEGRADED and never manufacture UNKNOWN or DOWN
	// (invariant 6) — and it is independent of the group's own floor (§6.2.1).
	// The allowance is resolved by effectiveTolerance: omitted is unlimited
	// except for ANY, where the adopted table makes it 0.
	tolerance := effectiveTolerance(spec)
	res.DegradedChildren = res.Degraded
	if tolerance != nil && res.Degraded > *tolerance {
		res.ToleranceExceeded = true
		if state == model.StateUp {
			state = model.StateDegraded
		}
	}
	res.State = state
	return res
}

// evaluatePolicy applies the §6.2 table of the configured policy. Thresholds are
// resolved first: ALL and ANY ignore the configured quorum threshold entirely.
func evaluatePolicy(spec GroupSpec, in counts) model.State {
	switch spec.Policy {
	case model.PolicyAll:
		return evaluateAll(in)
	case model.PolicyAny:
		return evaluateAny(spec.DegradedFloor, in)
	case model.PolicyQuorum:
		return evaluateQuorum(in, effectiveCountQuorum(spec.QuorumThreshold, in.n), effectiveFloor(spec.DegradedFloor))
	case model.PolicyWeighted:
		return evaluateWeighted(in, effectiveWeightQuorum(spec.QuorumThreshold, in.wTotal), effectiveFloor(spec.DegradedFloor))
	default:
		// An unrecognised policy string is rejected by config validation
		// (group.unknown_policy, §4.3). Defensively the evaluator falls back to
		// the fail-closed policy rather than reporting availability it cannot
		// justify (§6.2 "ALL — fail-closed").
		return evaluateAll(in)
	}
}

// evaluateAll is the §6.2 ALL table:
//
//	n == 0         → DOWN
//	∃ DOWN         → DOWN
//	∃ UNKNOWN      → UNKNOWN
//	u + g == n     → UP        → §6.4 tolerance pass
//
// There is no own DEGRADED row and there must not be one: once DOWN and UNKNOWN
// are excluded, u + g == n holds, so an otherwise row would be unreachable
// (§6.2). ALL produces DEGRADED only through the §6.4 tolerance pass. ALL
// ignores QuorumThreshold and DegradedFloor: its floor is the derived n, so the
// band between the floor and the quorum is empty (§6.2.1).
func evaluateAll(in counts) model.State {
	switch {
	case in.n == 0:
		return model.StateDown
	case in.d > 0:
		return model.StateDown
	case in.x > 0:
		return model.StateUnknown
	default: // every enabled child is UP or DEGRADED
		return model.StateUp
	}
}

// evaluateAny is the §6.2 ANY table with the derived quorum threshold n and the
// degraded floor f (§6.2.1: default 1):
//
//	n == 0             → DOWN
//	u + g == n         → UP         → §6.4 tolerance pass
//	u + g >= f         → DEGRADED
//	u + g + x >= f     → UNKNOWN
//	otherwise          → DOWN
//
// a = u + g is the available count: DEGRADED children count as available
// (§6.3). There is one table for every floor and no collapsed special case
// (spec decision 3). A floor above n — which validation rejects (§4.3) — is
// clamped to n before the table runs, so the evaluator stays total and an
// unvalidated floor cannot report DOWN for an input whose unknowns could still
// meet it. The policy's UP row is therefore "every enabled child is available",
// and lost redundancy is reported by the §6.4 tolerance pass, not by the policy
// row: ANY's omitted tolerance is 0 (see effectiveTolerance), so [UP, DEGRADED]
// is DEGRADED after the pass. This is why raising the floor cannot make
// identical children look healthier — the table never turns a degraded child
// into a healthy one, and the floor only decides how many DOWN/UNKNOWN children
// the group can absorb.
//
// The DEGRADED row is deliberately ordered before the UNKNOWN row (§6.2): a
// DEGRADED child is serving (§6.4), so the group is not unavailable, and the
// verdict does not depend on how the unknown resolves — one DEGRADED plus one
// UNKNOWN is DEGRADED whether the unknown turns out UP or DOWN. Returning
// UNKNOWN there would report a settled verdict as undecided (§6.3).
//
// ANY is not QUORUM(k = n) in row order. Over [UP, UNKNOWN] at the default
// floor, ANY is DEGRADED (u + g >= f) while QUORUM(k = 2) is UNKNOWN (u + g < k
// but u + g + x >= k): the ANY band reports lost redundancy rather than
// undecidability. Over [UP, UP] the two agree, which is the only row the old
// collapsed reading captured.
func evaluateAny(degradedFloor int, in counts) model.State {
	floor := effectiveFloor(degradedFloor)
	if in.n > 0 && floor > in.n {
		// Validation requires 1 <= f <= n for ANY (§4.3, §6.2.1), so a floor
		// above the enabled count cannot come from a loaded configuration.
		// Clamping it is defensive and keeps the table total over hand-built
		// specs: without the clamp an out-of-range floor could report DOWN for
		// an input whose UNKNOWN children could still meet the floor, which is
		// the fail-closed error §6.7.2 forbids. At f == n the clamp is the
		// identity, so validated configurations are unaffected.
		floor = in.n
	}
	available := in.u + in.g
	switch {
	case in.n == 0:
		return model.StateDown
	case available == in.n:
		return model.StateUp
	case available >= floor:
		return model.StateDegraded
	case available+in.x >= floor:
		return model.StateUnknown
	default:
		return model.StateDown
	}
}

// evaluateQuorum is the §6.2 QUORUM table:
//
//	n == 0             → DOWN
//	u + g >= k         → UP        → §6.4 tolerance pass
//	u + g + x >= k     → UNKNOWN
//	u + g >= f         → DEGRADED
//	u + g + x >= f     → UNKNOWN
//	otherwise          → DOWN
//
// Degraded children count as available (§6.3). Every DOWN this produces is
// provable: DOWN requires u + g + x < f, so promoting every unknown child to
// healthy still leaves the group below the floor (§6.2, §6.7.2).
//
// The collapse of §6.2.1 needs no special case here: with f >= k the DEGRADED
// row is unreachable, because u + g >= f implies u + g >= k and the UP row
// already claimed the input. The policy is then binary and never emits DEGRADED
// from its own policy (invariant 8).
func evaluateQuorum(in counts, k, f int) model.State {
	switch {
	case in.n == 0:
		return model.StateDown
	case in.u+in.g >= k:
		return model.StateUp
	case in.u+in.g+in.x >= k:
		return model.StateUnknown
	case in.u+in.g >= f:
		return model.StateDegraded
	case in.u+in.g+in.x >= f:
		return model.StateUnknown
	default:
		return model.StateDown
	}
}

// evaluateWeighted is the §6.2 WEIGHTED table with weight sums instead of
// counts: Σw(UP) + Σw(DEGRADED) is "available", and the UNKNOWN rows add
// Σw(UNKNOWN) to it.
//
//	n == 0                                     → DOWN
//	Σw(UP) + Σw(DEGRADED) >= T                 → UP       → §6.4 tolerance pass
//	Σw(UP) + Σw(DEGRADED) + Σw(UNKNOWN) >= T   → UNKNOWN
//	Σw(UP) + Σw(DEGRADED) >= F                 → DEGRADED
//	Σw(UP) + Σw(DEGRADED) + Σw(UNKNOWN) >= F   → UNKNOWN
//	otherwise                                  → DOWN
//
// The same provability argument as QUORUM holds, and F >= T collapses the band
// identically. Config validation requires 1 <= F <= T and positive weights
// (§6.2, §4.3).
func evaluateWeighted(in counts, t, f int) model.State {
	switch {
	case in.n == 0:
		return model.StateDown
	case in.wAvailable >= t:
		return model.StateUp
	case in.wKnown >= t:
		return model.StateUnknown
	case in.wAvailable >= f:
		return model.StateDegraded
	case in.wKnown >= f:
		return model.StateUnknown
	default:
		return model.StateDown
	}
}

// effectiveFloor resolves the degraded floor: an unset value (zero) is the
// permissive default of 1, and a non-positive value — which validation rejects,
// 1 <= f <= k (§6.2.1) — is treated as unset rather than as an always-satisfied
// floor.
func effectiveFloor(f int) int {
	if f < 1 {
		return defaultDegradedFloor
	}
	return f
}

// effectiveTolerance resolves the §6.4 allowance the tolerance pass applies.
//
// An omitted tolerate_degraded means unlimited for every policy except ANY,
// where the adopted table (§6.2, spec decision 3) makes an omitted value behave
// as 0. This is a property of the ANY policy, not a rewritten configuration
// default: the loader still records nil, and every other policy keeps
// "omitted = unlimited". Resolving it here — where the pass reads the
// allowance — keeps one place authoritative and makes Result.ToleranceExceeded
// describe the allowance actually used, so an ANY group with a DEGRADED child
// reports DEGRADED and ToleranceExceeded even when the operator wrote no
// tolerate_degraded key.
func effectiveTolerance(spec GroupSpec) *int {
	if spec.TolerateDegraded != nil {
		return spec.TolerateDegraded
	}
	if spec.Policy == model.PolicyAny {
		zero := 0
		return &zero
	}
	return nil
}

// effectiveCountQuorum resolves k for QUORUM. The spec requires it to be
// configured explicitly and validation rejects k < 1 (threshold.out_of_bounds,
// §4.3), so an unset value is a defensive case: we derive k from the enabled
// child count — every enabled child must be available — instead of treating
// zero as "quorum trivially met", which would report UP for a group with DOWN
// children. That fail-open verdict is exactly what §6.2.1's philosophy rejects.
func effectiveCountQuorum(k, enabled int) int {
	if k > 0 {
		return k
	}
	return enabled
}

// effectiveWeightQuorum resolves T for WEIGHTED, the weight-sum analogue of
// effectiveCountQuorum: an unset threshold requires every enabled child to be
// available.
func effectiveWeightQuorum(t, totalWeight int) int {
	if t > 0 {
		return t
	}
	return totalWeight
}
