package engine

import (
	"context"
	"sort"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/eval"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// evaluateAll evaluates every group once, in child-before-parent order, and
// records the verdict. It writes nothing: at boot there is no observation to
// record, and outside boot a transition is written by reevaluateGroups, which
// is the only caller that knows an observation happened.
func (e *Engine) evaluateAll() {
	for _, id := range e.groupOrder {
		g := e.groups[id]
		res := e.evaluate(g)
		_, pending := e.pendingGroups[id]
		if !g.observed && !pending {
			// No persisted row: the group's state is whatever its restored
			// children imply (§6.5). With no rows at all that is UNKNOWN for a
			// fail-closed policy, which is the honest first snapshot (§5.4.4).
			g.adoptEvaluation(res)
			g.state = res.State
		} else if g.state == res.State {
			g.adoptEvaluation(res)
		}
	}
}

// evaluate runs the pure evaluator over one group's children (§6.5).
func (e *Engine) evaluate(g *groupRun) eval.Result {
	children := make([]eval.Child, 0, len(g.members))
	for _, mem := range g.members {
		children = append(children, eval.Child{
			ID:     mem.id,
			State:  e.stateOf(mem.id),
			Weight: mem.weight,
		})
	}
	return eval.Evaluate(g.spec, children)
}

// reevaluateGroups reevaluates the groups that can have changed because a check
// of child completed, and writes the transitions that follow (§2.2 step 6,
// §6.6). It runs after every recorded check, not only after the monitor moved:
// that is what retries a group transition whose write failed while the
// monitor's own state stayed put (§3.2). It writes only when the evaluated
// state differs from the adopted state, so repeated passes are idempotent.
//
// cause is carried onto each written transition: a check passes CauseCheck and
// the staleness pass passes CauseStaleness — or CauseDeadline when the expired
// child is a push monitor — so a group transition is attributable to the same
// event as the child transition that produced it.
//
// Groups are visited in child-before-parent order, so a parent sees its child's
// new state within the same pass, and each group is visited at most once even
// when it is reached through several of its children. A shared child therefore
// evaluates identically for each of its parents — it is the same single
// evaluation — which is what §6.1 and invariant 9 require; nothing here
// coordinates per parent.
//
// The caller already holds e.mu.
func (e *Engine) reevaluateGroups(ctx context.Context, child string, at time.Time, cause model.Cause) {
	e.reevaluateAffected(ctx, e.ancestors(child), at, cause)
}

// reevaluateAllGroups evaluates every group once, in child-before-parent order.
// Reload uses it after swapping in a new membership graph: every group is
// potentially affected, and the pass writes a transition only where the
// evaluated state really differs from the adopted one (D-REL).
//
// The caller already holds e.mu.
func (e *Engine) reevaluateAllGroups(ctx context.Context, at time.Time, cause model.Cause) {
	affected := make(map[string]bool, len(e.groups))
	for id := range e.groups {
		affected[id] = true
	}
	e.reevaluateAffected(ctx, affected, at, cause)
}

// reevaluateAffected is the shared body of the group passes. affected is the
// set of group ids to evaluate; iteration still follows groupOrder so a parent
// never evaluates before its child.
//
// The caller already holds e.mu.
func (e *Engine) reevaluateAffected(ctx context.Context, affected map[string]bool, at time.Time, cause model.Cause) {
	for _, s := range e.reevaluateAffectedCollect(ctx, affected, at, cause, nil) {
		e.recordTransition(ctx, s.id, s.sink, s.t, "", "")
	}
}

// reevaluateAffectedCollect runs the same evaluation pass as reevaluateAffected
// and returns the committed sink entries ordered parent-before-child (the
// reverse of evaluation order) without delivering them. Callers that must
// deliver other ancestor transitions first (such as boot's deferred pending
// repairs) hold the returned slice until those ancestors have run.
//
// The caller already holds e.mu.
func (e *Engine) reevaluateAffectedCollect(ctx context.Context, affected map[string]bool, at time.Time, cause model.Cause, atFloor map[string]time.Time) []groupSinkTransition {
	// The sink calls are deferred until the whole pass has finished, and are
	// returned parent-before-child (the reverse of the evaluation order): a
	// parent group's roll-up incident must exist before a descendant group's
	// notification job can be dispatched (§9.3). Publishing to the bus stays
	// inline: SSE order is transition order. Each entry carries its committed id
	// so the durable sink work can be identified for deletion.
	var pending []groupSinkTransition

	// passAt is the timestamp a group transition may carry. It starts at the
	// observation time and only moves forward: a group's At is clamped to its
	// own open interval's start (D10.3), and when a child group in this same
	// pass committed a later timestamp, its parent must not be dated before it.
	passAt := at

	for _, id := range e.groupOrder {
		if !affected[id] {
			continue
		}
		g := e.groups[id]
		if !g.cfg.Enabled {
			// EXCLUDED: it contributes nothing to its parents and its state
			// never changes (§5.4.5, §6.2).
			continue
		}

		// Deferred boot passes can observe children committed in earlier passes.
		groupAt := passAt
		if floor, ok := atFloor[id]; ok && floor.After(groupAt) {
			groupAt = floor
		}
		sinkTr, transitioned := e.applyGroupEvaluation(ctx, id, g, groupAt, cause)
		if !transitioned {
			continue
		}
		pending = append(pending, sinkTr)
		if sinkTr.t.At.After(passAt) {
			passAt = sinkTr.t.At
		}
	}

	for i, j := 0, len(pending)-1; i < j; i, j = i+1, j-1 {
		pending[i], pending[j] = pending[j], pending[i]
	}
	return pending
}

// applyGroupEvaluation evaluates one enabled group and adopts or commits the
// result. It returns the deferred sink entry and true only when a transition
// actually committed; unchanged evaluations clear any leftover pending marker
// and failed writes keep or record the pending marker with cause.
//
// The caller already holds e.mu.
func (e *Engine) applyGroupEvaluation(ctx context.Context, id string, g *groupRun, at time.Time, cause model.Cause) (groupSinkTransition, bool) {
	res := e.evaluate(g)

	if g.state == res.State {
		// No change: either the child's change did not move this group, or
		// the group has not been observed yet and already reports the
		// verdict its children imply. Neither is a transition. The evidence
		// still refreshes: the state and its decision inputs are both from
		// this evaluation. A repair left over from an earlier failed write
		// is complete, so it is cleared (D11.3).
		g.adoptEvaluation(res)
		e.clearPendingGroup(ctx, id)
		return groupSinkTransition{}, false
	}

	from := model.State("")
	if g.observed {
		from = g.state
	}
	// D10.3: the same monotonicity rule as the monitor path. A group
	// evaluation can be dated earlier than a transition already committed
	// for this group (a child's slow completion, a wall step backwards), and
	// writing it as-is would close the open interval before it started.
	trAt := at
	if !g.intervalStart.IsZero() && trAt.Before(g.intervalStart) {
		trAt = g.intervalStart
	}
	t := model.Transition{
		ResourceKind:     model.KindGroup,
		ResourceID:       id,
		FromState:        from,
		ToState:          res.State,
		At:               trAt,
		ConfigGeneration: e.configGeneration,
		Cause:            cause,
	}
	// ONE snapshot decides both the durable write and the queue entry; a
	// concurrent sink swap must not split them.
	sink := e.sink.Load()
	transitionID, err := e.applyTransition(ctx, t, sinkWork(sink, "", ""))
	if err != nil {
		// A storage fault never becomes a state change (§3.2, invariant 4):
		// the group keeps the state a reader could already see, and its
		// parents therefore evaluate against that state. The next recorded
		// check of any descendant retries this pass (§3.2, §6.6), and the
		// next staleness sweep retries it even if no check ever comes
		// (D10.5). The entry is re-recorded here so that retry knows the
		// cause to attribute the transition to, and mirrored to the store so
		// a restart does not lose the repair (D11.3).
		e.log.Error("group transition failed; keeping the previous group state",
			"group", id, "from", from, "to", res.State, "error", err)
		if e.pendingGroups == nil {
			e.pendingGroups = make(map[string]model.Cause)
		}
		e.pendingGroups[id] = cause
		e.persistPendingGroup(ctx, id, cause)
		return groupSinkTransition{}, false
	}
	g.state = res.State
	g.observed = true
	g.intervalStart = t.At
	g.configGeneration = t.ConfigGeneration
	g.adoptEvaluation(res)
	e.clearPendingGroup(ctx, id)
	e.publish(t, transitionID)
	return groupSinkTransition{t: t, id: transitionID, sink: sink}, true
}

// groupSinkTransition is one committed group transition awaiting its sink call,
// with the committed id the durable work is keyed by and the sink snapshot taken
// at its write.
type groupSinkTransition struct {
	t    model.Transition
	id   int64
	sink *sinkRef
}

// ancestors returns every group that transitively contains id. The reverse
// index is built once, from the resolved configuration (§6.1); walking it is
// the whole of "affected groups".
func (e *Engine) ancestors(id string) map[string]bool {
	out := make(map[string]bool)
	queue := []string{id}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, parent := range e.parents[current] {
			if out[parent] {
				continue
			}
			out[parent] = true
			queue = append(queue, parent)
		}
	}
	return out
}

// enabledAncestors returns every enabled group reachable from id through
// enabled parents. Walking stops at absent or disabled groups because a
// disabled group contributes nothing to its parents and never transitions
// (§5.4.5, §6.2).
func (e *Engine) enabledAncestors(id string) map[string]bool {
	out := make(map[string]bool)
	queue := []string{id}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, parent := range e.parents[current] {
			if out[parent] {
				continue
			}
			g := e.groups[parent]
			if g == nil || !g.cfg.Enabled {
				continue
			}
			out[parent] = true
			queue = append(queue, parent)
		}
	}
	return out
}

// orderGroups sorts the configured groups so that every group comes after the
// groups it contains.
//
// Configuration order is not a dependency order: a group may name a group
// declared later, so the order is derived by Kahn's algorithm over the
// child→parent edges of e.parents, with the configuration index breaking ties
// so the result is deterministic. The graph is acyclic — configuration
// validation rejects membership cycles (§6.1, §4.3) — and an unexpected cycle
// is handled by appending the remaining groups in configuration order rather
// than dropping them: a group evaluated late is still evaluated, and §3.2
// prefers a wrong order to a missing evaluation.
func (e *Engine) orderGroups() []string {
	index := make(map[string]int, len(e.cfg.Groups))
	for _, g := range e.cfg.Groups {
		index[g.ID] = g.Index
	}

	// A group's indegree is how many of its members are groups: those must be
	// placed before it, because evaluating it reads their state.
	indegree := make(map[string]int, len(e.groups))
	for id := range e.groups {
		indegree[id] = 0
	}
	for _, g := range e.cfg.Groups {
		if _, ok := indegree[g.ID]; !ok {
			continue
		}
		for _, mem := range g.Members {
			if mem.Kind != model.KindGroup {
				continue
			}
			if _, ok := e.groups[mem.ID]; !ok {
				continue
			}
			indegree[g.ID]++
		}
	}

	remaining := make(map[string]bool, len(indegree))
	for id := range indegree {
		remaining[id] = true
	}

	out := make([]string, 0, len(indegree))
	for len(remaining) > 0 {
		next := ""
		for id := range remaining {
			if indegree[id] != 0 {
				continue
			}
			if next == "" || index[id] < index[next] {
				next = id
			}
		}
		if next == "" {
			// Unreachable for a validated configuration: a cycle remains.
			left := make([]string, 0, len(remaining))
			for id := range remaining {
				left = append(left, id)
			}
			sort.Slice(left, func(i, j int) bool { return index[left[i]] < index[left[j]] })
			out = append(out, left...)
			break
		}
		delete(remaining, next)
		out = append(out, next)
		// Every group containing next has one fewer unresolved child.
		for _, parent := range e.parents[next] {
			indegree[parent]--
		}
	}
	return out
}
