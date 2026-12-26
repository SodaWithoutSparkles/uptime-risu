package config

import (
	"math"
	"sort"
	"strings"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"gopkg.in/yaml.v3"
)

// nodeIndex maps a resource id to its configuration index, which is what the
// diagnostic paths use. It also classifies a member reference: monitors and
// groups share one id space here, so a reference is unambiguous (§4.4).
type nodeIndex struct {
	kind    map[string]model.ResourceKind
	enabled map[string]bool
}

// resolveGroups resolves every group definition and detects membership cycles
// (§6.1, §6.2), then records the group-level warnings.
func (l *loader) resolveGroups(monitors map[string]*Monitor) ([]*Group, map[string]*Group) {
	idx := l.buildNodeIndex(monitors)

	groups := make([]*Group, 0, len(l.raw.Groups))
	byID := make(map[string]*Group, len(l.raw.Groups))
	l.groupSrc = make([]*yaml.Node, len(l.raw.Groups))
	edges := make(map[string][]string, len(l.raw.Groups))
	indexOf := make(map[string]int, len(l.raw.Groups))

	for i, rg := range l.raw.Groups {
		if rg == nil {
			l.errAt(ErrInvalidValue, fieldRef{path: groupPath(i)}, "groups[%d] must be a mapping", i)
			groups = append(groups, &Group{Index: i})
			continue
		}
		l.groupSrc[i] = rg.src
		g := l.resolveGroup(rg, i, idx, monitors, edges)
		switch {
		case g.ID == "":
			// Reported while resolving.
		case byID[g.ID] != nil:
			first := byID[g.ID]
			l.errAt(ErrGroupDuplicateID, ref(rg.src, groupPath(i)+".id", g.ID, "id"),
				"duplicate group id %q; it is already declared at %s:%d (§4.4)", g.ID, first.File, first.Line)
		case monitors[g.ID] != nil:
			mon := monitors[g.ID]
			l.errAt(ErrGroupDuplicateID, ref(rg.src, groupPath(i)+".id", g.ID, "id"),
				"group id %q is already used by a monitor (declared at %s:%d); monitors and groups share one id space so that a member reference stays unambiguous (§4.4)",
				g.ID, mon.File, mon.Line)
		default:
			byID[g.ID] = g
			indexOf[g.ID] = i
		}
		groups = append(groups, g)
	}

	l.detectCycles(groups, edges, indexOf)
	return groups, byID
}

// buildNodeIndex records, for every declared resource id, whether it is a
// monitor or a group and whether it is enabled.
//
// Enabled state is taken from the *declared* value for groups (a group declared
// later in the file has not been resolved yet when an earlier group names it)
// and from the resolved monitor otherwise. A monitor always wins an id clash
// here; the clash itself is reported as group.duplicate_id, once, when the group
// resolves.
func (l *loader) buildNodeIndex(monitors map[string]*Monitor) nodeIndex {
	idx := nodeIndex{
		kind:    make(map[string]model.ResourceKind),
		enabled: make(map[string]bool),
	}
	for id, mon := range monitors {
		idx.kind[id] = model.KindMonitor
		idx.enabled[id] = mon.Enabled
	}
	for _, rg := range l.raw.Groups {
		if rg == nil || rg.ID == "" {
			continue
		}
		if _, clash := idx.kind[rg.ID]; clash {
			continue
		}
		idx.kind[rg.ID] = model.KindGroup
		idx.enabled[rg.ID] = rg.Enabled == nil || *rg.Enabled
	}
	return idx
}

// resolveGroup resolves one group: policy, members, weights and thresholds
// (§6.1, §6.2, §6.2.1), and records the group's warnings.
func (l *loader) resolveGroup(rg *rawGroup, i int, idx nodeIndex, monitors map[string]*Monitor, edges map[string][]string) *Group {
	path := groupPath(i)
	g := &Group{
		ID:        rg.ID,
		Policy:    model.Policy(rg.Policy),
		Enabled:   rg.Enabled == nil || *rg.Enabled,
		Published: rg.Published != nil && *rg.Published,
		RollUp:    rg.RollUp == nil || *rg.RollUp,
		Index:     i,
		File:      rg.file,
		Line:      nodeLine(rg.src),
	}
	if g.ID == "" {
		l.errAt(ErrInvalidValue, ref(rg.src, path+".id", "", "id"),
			"group id is required: it is the stable identity that history, membership and incidents refer to (§4.4)")
	} else if g.ID == reservedResourceIDHistory {
		l.errAt(ErrInvalidValue, ref(rg.src, path+".id", g.ID, "id"),
			"group id %q is reserved: it conflicts with GET /api/v1/status/history", g.ID)
	}

	switch g.Policy {
	case model.PolicyAll, model.PolicyAny, model.PolicyQuorum, model.PolicyWeighted:
	default:
		if rg.Policy == "" {
			l.errAt(ErrGroupUnknownPolicy, ref(rg.src, path+".policy", g.ID, "policy"),
				"group policy is required; supported policies are all, any, quorum and weighted (§6.2)")
		} else {
			l.errAt(ErrGroupUnknownPolicy, ref(rg.src, path+".policy", g.ID, "policy"),
				"unknown policy %q; supported policies are all, any, quorum and weighted (§6.2)", rg.Policy)
		}
	}

	membersRef := ref(rg.src, path+".members", g.ID, "members")
	seen := make(map[string]bool, len(rg.Members))
	unresolved := false
	for _, id := range rg.Members {
		kind, ok := idx.kind[id]
		if !ok {
			unresolved = true
			l.errAt(ErrGroupUnknownMember, membersRef,
				"unknown member %q: no monitor or group declares that id. An unresolvable reference is a structural error (§4.3)", id)
			continue
		}
		if seen[id] {
			// Membership in two *different* groups is legal and never a
			// duplicate; twice in the same group is (§6.1).
			l.errAt(ErrGroupDuplicateMember, membersRef,
				"duplicate member %q in one group; membership in two different groups is legal, twice in the same group is not (§6.1)", id)
			continue
		}
		seen[id] = true
		g.Members = append(g.Members, Member{ID: id, Kind: kind, Weight: 1, Enabled: idx.enabled[id]})
	}

	weights := l.resolveWeights(rg, path, idx, seen)
	for k := range g.Members {
		if w, ok := weights[g.Members[k].ID]; ok {
			g.Members[k].Weight = w
		}
	}

	// n counts enabled children; EXCLUDED children are counted nowhere (§6.2).
	enabledCount := 0
	enabledWeight := 0
	weightOverflowed := false
	for _, m := range g.Members {
		// Cycle detection runs over every configured edge, including through
		// disabled resources: disabling a group must not turn a cycle into a
		// configuration that is accepted, because the flag is not permanent.
		// It runs before the weight check so an overflowing child still
		// contributes its edge.
		if m.Kind == model.KindGroup && g.ID != "" {
			edges[g.ID] = append(edges[g.ID], m.ID)
		}
		if idx.enabled[m.ID] {
			enabledCount++
			// The total is compared against thresholds and printed, so it must
			// not wrap: a wrapped sum would make a mounted threshold look
			// reachable when the real total is far below it (§4.3).
			if !weightOverflowed && m.Weight > math.MaxInt-enabledWeight {
				weightOverflowed = true
				l.errAt(ErrWeightOverflow, membersRef,
					"total weight of the enabled members overflows the weight type; the weights must sum without overflow (§4.3)")
			}
			if !weightOverflowed {
				enabledWeight += m.Weight
			}
		}
	}

	if enabledCount == 0 && !unresolved {
		// Only reported when the member list itself resolved: an unresolvable
		// reference is the actionable error, and reporting both would bury it.
		l.errAt(ErrGroupNoEnabledChildren, membersRef,
			"group has no enabled members, so there is nothing for it to assert availability over (§4.3, §6.2)")
	}

	l.resolveTolerance(rg, g, path)
	if weightOverflowed {
		// The true total is not representable, so the threshold bounds and the
		// redundancy warning would be computed from a partial sum. The overflow
		// is the actionable error; a derived threshold diagnostic would bury it
		// (§4.3), the same reason the no-enabled-children report waits for the
		// member list to resolve.
		return g
	}
	l.resolveThresholds(rg, g, path, enabledCount, enabledWeight)
	l.groupWarnings(rg, g, path, enabledCount, enabledWeight)
	return g
}

// resolveWeights reads the group-level `weights:` map (§6.2 WEIGHTED).
//
// The spec names per-child weights but fixes no YAML shape for them, so they
// are read here as a map from child id to positive integer. A weight for
// something that is not a member of this group is an error rather than a silent
// no-op: it means the operator's mental model of the group has drifted.
func (l *loader) resolveWeights(rg *rawGroup, path string, idx nodeIndex, members map[string]bool) map[string]int {
	if len(rg.Weights) == 0 {
		return nil
	}
	names := make([]string, 0, len(rg.Weights))
	for name := range rg.Weights {
		names = append(names, name)
	}
	sort.Strings(names) // deterministic diagnostic order

	weights := make(map[string]int, len(rg.Weights))
	for _, name := range names {
		node := rg.Weights[name]
		r := ref(rg.src, path+".weights."+name, rg.ID, "weights")
		if _, ok := idx.kind[name]; !ok {
			l.errAt(ErrGroupUnknownMember, r, "unknown member %q in weights: no monitor or group declares that id (§4.3)", name)
			continue
		}
		if !members[name] {
			l.errAt(ErrGroupUnknownMember, r, "weights names %q, which is not a member of this group (§6.2)", name)
			continue
		}
		v, ok := l.integer(&node, r, "weight")
		if !ok {
			continue
		}
		if v <= 0 {
			l.errAt(ErrWeightNonPositive, r, "weight must be a positive integer, got %d (§6.2)", v)
			continue
		}
		weights[name] = v
	}
	if len(weights) == 0 {
		return nil
	}
	return weights
}

// resolveThresholds resolves the two thresholds of §6.2.1: the quorum threshold
// k (QUORUM) or T (WEIGHTED), and the degraded floor f or F.
//
// QUORUM's k and WEIGHTED's T are configured and required; ALL and ANY derive
// their quorum from the enabled member count, which is also what
// `risu probe` prints as "quorum" (cli.md). A mounted threshold that the group
// could never reach is a structural error: it would leave the group permanently
// DOWN for a reason that is visible only in the arithmetic (§4.3).
func (l *loader) resolveThresholds(rg *rawGroup, g *Group, path string, enabledCount, enabledWeight int) {
	quorum, quorumOK := 0, false

	switch g.Policy {
	case model.PolicyAll:
		g.QuorumThreshold = enabledCount
		g.DegradedFloor = enabledCount
		if present(&rg.DegradedFloor) {
			// ALL's band is empty: u+g == n once DOWN and UNKNOWN are excluded,
			// so there is no floor to sit on (§6.2). A value is accepted and
			// bounded, and the policy still emits no DEGRADED of its own.
			if v, ok := l.floor(rg, path, g); ok {
				l.boundFloor(rg, path, g.ID, v, enabledCount)
				g.DegradedFloor = v
				g.DegradedFloorSet = true
			}
		}
	case model.PolicyAny:
		g.QuorumThreshold = enabledCount
		// The effective value defaults to 1 for the §10.2 snapshot; the
		// explicitness bit stays false so the evaluator receives "unset" and
		// resolves the default itself. The bit no longer changes the ANY
		// verdict: the table is uniform (spec decision 3).
		g.DegradedFloor = DefaultDegradedFloor
		if v, ok := l.floor(rg, path, g); ok {
			l.boundFloor(rg, path, g.ID, v, enabledCount)
			g.DegradedFloor = v
			g.DegradedFloorSet = true
		}
	case model.PolicyQuorum:
		if !present(&rg.QuorumThreshold) {
			l.errAt(ErrThresholdOutOfBounds, ref(rg.src, path+".quorum_threshold", g.ID, "quorum_threshold"),
				"quorum_threshold (k) is required when policy is quorum, because a quorum with no number is not a quorum (§6.2)")
		} else if v, ok := l.integer(&rg.QuorumThreshold, ref(rg.src, path+".quorum_threshold", g.ID, "quorum_threshold"), "quorum_threshold"); ok {
			quorum, quorumOK = v, true
			if v < 1 || v > enabledCount {
				l.errAt(ErrThresholdOutOfBounds, ref(rg.src, path+".quorum_threshold", g.ID, "quorum_threshold"),
					"quorum_threshold %d is outside the valid range 1..%d for %d enabled members (§4.2, §6.2)", v, enabledCount, enabledCount)
			}
		}
		g.QuorumThreshold = quorum
		g.DegradedFloor = DefaultDegradedFloor
		if v, ok := l.floor(rg, path, g); ok {
			if quorumOK && (v < 1 || v > quorum) {
				l.errAt(ErrThresholdOutOfBounds, ref(rg.src, path+".degraded_floor", g.ID, "degraded_floor"),
					"degraded_floor %d must satisfy 1 <= f <= quorum_threshold (%d) (§6.2.1)", v, quorum)
			}
			g.DegradedFloor = v
			g.DegradedFloorSet = true
		}
	case model.PolicyWeighted:
		if !present(&rg.QuorumThreshold) {
			l.errAt(ErrThresholdOutOfBounds, ref(rg.src, path+".quorum_threshold", g.ID, "quorum_threshold"),
				"quorum_threshold (T) is required when policy is weighted: it is a weight sum and is never derived (§6.2)")
		} else if v, ok := l.integer(&rg.QuorumThreshold, ref(rg.src, path+".quorum_threshold", g.ID, "quorum_threshold"), "quorum_threshold"); ok {
			quorum, quorumOK = v, true
			if v < 1 || v > enabledWeight {
				l.errAt(ErrThresholdOutOfBounds, ref(rg.src, path+".quorum_threshold", g.ID, "quorum_threshold"),
					"quorum_threshold %d exceeds the total weight (%d) of the enabled members, so the group could never reach quorum (§6.2)", v, enabledWeight)
			}
		}
		g.QuorumThreshold = quorum
		g.DegradedFloor = DefaultDegradedFloor
		if v, ok := l.floor(rg, path, g); ok {
			if quorumOK && (v < 1 || v > quorum) {
				l.errAt(ErrThresholdOutOfBounds, ref(rg.src, path+".degraded_floor", g.ID, "degraded_floor"),
					"degraded_floor %d must satisfy 1 <= F <= quorum_threshold (%d) (§6.2.1)", v, quorum)
			}
			g.DegradedFloor = v
			g.DegradedFloorSet = true
		}
	}
}

// floor reads degraded_floor when it is configured.
func (l *loader) floor(rg *rawGroup, path string, g *Group) (int, bool) {
	if !present(&rg.DegradedFloor) {
		return 0, false
	}
	return l.integer(&rg.DegradedFloor, ref(rg.src, path+".degraded_floor", g.ID, "degraded_floor"), "degraded_floor")
}

// boundFloor bounds a configured floor to the enabled member count for the
// policies whose band is a count of children (§6.2.1).
func (l *loader) boundFloor(rg *rawGroup, path, id string, v, enabledCount int) {
	if v < 1 || v > enabledCount {
		l.errAt(ErrThresholdOutOfBounds, ref(rg.src, path+".degraded_floor", id, "degraded_floor"),
			"degraded_floor %d must satisfy 1 <= floor <= the %d enabled members (§6.2.1)", v, enabledCount)
	}
}

// resolveTolerance reads tolerate_degraded (§6.4). Omitted means unlimited,
// which is deliberately not the same value as an explicit 0: nil is "absorb any
// degradation", 0 is "absorbing one degraded child costs UP".
func (l *loader) resolveTolerance(rg *rawGroup, g *Group, path string) {
	if !present(&rg.TolerateDegraded) {
		return
	}
	r := ref(rg.src, path+".tolerate_degraded", g.ID, "tolerate_degraded")
	v, ok := l.integer(&rg.TolerateDegraded, r, "tolerate_degraded")
	if !ok {
		return
	}
	if v < 0 {
		l.errAt(ErrInvalidValue, r,
			"tolerate_degraded must not be negative; 0 is the strict setting and omitting the key means unlimited (§6.4)")
		return
	}
	g.TolerateDegraded = &v
}

// groupWarnings records the two group-level warnings of §4.3. Both describe a
// configuration that works and has no redundancy headroom left, which is a
// deliberate choice often enough that it is a warning rather than an error.
func (l *loader) groupWarnings(rg *rawGroup, g *Group, path string, enabledCount, enabledWeight int) {
	at := itemRef(rg.src, path, g.ID)

	switch g.Policy {
	case model.PolicyQuorum:
		if present(&rg.QuorumThreshold) && g.QuorumThreshold >= 1 && g.QuorumThreshold == enabledCount {
			l.warnAt(WarnQuorumNoRedundancy, at,
				"quorum %d equals the %d enabled members: no member may fail, so the group cannot lose redundancy before it is DOWN (§6.2.1)",
				g.QuorumThreshold, enabledCount)
		}
	case model.PolicyWeighted:
		if present(&rg.QuorumThreshold) && g.QuorumThreshold >= 1 && g.QuorumThreshold == enabledWeight {
			l.warnAt(WarnQuorumNoRedundancy, at,
				"quorum weight %d equals the total weight %d of the enabled members: no redundancy headroom remains (§6.2.1)",
				g.QuorumThreshold, enabledWeight)
		}
	case model.PolicyAny:
		if enabledCount == 1 {
			l.warnAt(WarnAnyNoFailoverHeadroom, at,
				"an any group with a single enabled member has no failover: its degradation band is unreachable and it reports UP only when that member is UP (§6.2)")
		}
	}
}

// detectCycles rejects a group graph that is not acyclic (§6.1). All four
// policies are covered — the graph is a property of membership, not of the
// policy — and every configured edge is followed, so a cycle that runs through
// a disabled group is still rejected.
func (l *loader) detectCycles(groups []*Group, edges map[string][]string, indexOf map[string]int) {
	const (
		white = iota
		grey
		black
	)
	color := make(map[string]int, len(edges))
	var stack []string

	var visit func(id string)
	visit = func(id string) {
		color[id] = grey
		stack = append(stack, id)
		for _, child := range edges[id] {
			switch color[child] {
			case white:
				visit(child)
			case grey:
				i, ok := indexOf[id]
				if !ok {
					continue
				}
				l.errAt(ErrGroupCycle, ref(l.groupSrc[i], groupPath(i)+".members", id, "members"),
					"membership cycle: %s \u2192 %s. The group graph must be acyclic (§6.1)", strings.Join(stack, " \u2192 "), child)
			}
		}
		stack = stack[:len(stack)-1]
		color[id] = black
	}

	// Deterministic order: configuration order, not map order.
	visited := make(map[string]bool, len(groups))
	for _, g := range groups {
		if g.ID == "" || visited[g.ID] || color[g.ID] != white {
			continue
		}
		visited[g.ID] = true
		visit(g.ID)
	}
}
