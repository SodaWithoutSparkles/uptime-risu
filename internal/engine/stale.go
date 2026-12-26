package engine

import (
	"context"
	"sort"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/stale"
	"github.com/sodawithoutsparkles/uptime-risu/internal/state"
)

// This file is the engine's half of the staleness pass (§5.4.4). The pass
// itself — the cadence, the clock-driven timer, the fact that it is the ONLY
// writer of no-check transitions — lives in internal/stale. This side owns the
// decision (which monitors have expired) and the two writes an expiry implies:
// the expiry transition, and the group pass that follows it. It is the sole
// caller of the expiry path, and nothing on the check, scheduler or
// storage-fault path can reach it (invariant 8).

// ageAtBoot ages the persisted observations of restored monitors before the
// first snapshot is served (§5.4.4 "Boot").
//
// Boot is the one place a wall-clock age comparison is correct. A persisted
// observation timestamp predates this process: it carries no monotonic
// reading, and the process's monotonic origin is later than the observation, so
// the only evidence of its age is the wall difference between the stored
// timestamp and now. Runtime ageing never does this (invariant 9).
//
// A monitor whose persisted observation is older than its max_age transitions
// here: to UNKNOWN (cause staleness) for an active probe, or to DOWN (cause
// deadline) for a push monitor, whose max_age is a heartbeat deadline rather
// than an uncertainty (§5.4.4). Its counters are cleared and its ancestors are
// reevaluated. A monitor whose observation is not expired records the residual
// age as observedMono so the runtime decision continues from where the
// persisted observation left off rather than restarting the window.
//
// Disabled monitors and monitors with max_age zero keep their observation
// age so a later reload can enable expiry without restarting the window.
func (e *Engine) ageAtBoot(ctx context.Context, generationFloor time.Time) ([]deferredBootExpiry, []groupSinkTransition, []staleSink) {
	wall := e.clk.Now()
	nowMono := e.clk.Monotonic()

	e.mu.Lock()
	defer e.mu.Unlock()

	var due []expiredResource
	var pending []staleSink
	for _, id := range e.monitorOrder {
		m := e.monitors[id]
		if m.ms.State != model.StateUp && m.ms.State != model.StateDown {
			// No restored observation to age (never checked, or already
			// UNKNOWN): there is nothing to expire.
			continue
		}
		age, ok := persistedAge(m, wall)
		if !ok {
			// The restored state has no timestamp to age against. That cannot
			// come from a real transition (every interval carries a start_at),
			// so the honest move is to treat the observation as fresh at boot
			// and let the next check decide.
			e.log.Warn("restored monitor has no observation timestamp; not aged at boot",
				"monitor", id, "state", m.ms.State)
			m.observed = true
			m.observedMono = nowMono
			continue
		}
		m.observed = true
		m.observedMono = nowMono.Ago(age)
		if !m.cfg.Enabled || !stale.Expired(age, m.cfg.MaxAge) {
			continue
		}

		// The previous interval stopped being trustworthy at the deadline,
		// even if the daemon could only record that fact on restart. A newly
		// applied policy cannot change history before it took effect.
		at := wall.Add(m.cfg.MaxAge - age)
		if at.Before(generationFloor) {
			at = generationFloor
		}
		if at.Before(m.intervalStart) {
			at = m.intervalStart
		}
		due = append(due, expiredResource{id: id, at: at})
	}

	// Defer groups that already carry a durable pending repair (and their
	// enabled ancestors) so boot's retryPendingGroups commits or retains them
	// with their original cause instead of clobbering it with CauseStaleness or
	// CauseDeadline. Groups that are absent or disabled cannot transition and
	// are cleared by retryPendingGroups, so neither they nor ancestors solely
	// behind them are held back. Deferred passes are returned so boot replays
	// them after retryPendingGroups with each monitor's clamped expiry
	// timestamp and original cause.
	//
	// Schema limit: if a restored-UP pending group's own sibling expired during
	// the same boot, pending_group_evaluations stores only (group_id, cause)
	// and cannot distinguish the original pending transition from that sibling
	// expiry.
	prePending := make(map[string]struct{}, len(e.pendingGroups))
	for id := range e.pendingGroups {
		if g := e.groups[id]; g == nil || !g.cfg.Enabled {
			continue
		}
		prePending[id] = struct{}{}
		for parent := range e.enabledAncestors(id) {
			prePending[parent] = struct{}{}
		}
	}
	var deferredExpiries []deferredBootExpiry
	var immediateSinks []groupSinkTransition
	rollUp := func(x expiredResource) {
		cause := expiryCause(e.monitors[x.id].cfg.Type)
		affected := e.ancestors(x.id)
		immediate := make(map[string]bool, len(affected))
		deferred := make(map[string]bool)
		for id := range affected {
			if _, ok := prePending[id]; ok {
				deferred[id] = true
				continue
			}
			immediate[id] = true
		}
		if len(immediate) > 0 {
			immediateSinks = append(immediateSinks, e.reevaluateAffectedCollect(ctx, immediate, x.at, cause, nil)...)
		}
		if len(deferred) > 0 {
			deferredExpiries = append(deferredExpiries, deferredBootExpiry{
				affected: deferred,
				at:       x.at,
				cause:    cause,
			})
		}
	}

	// Replay distinct deadlines in time order. Apply all simultaneous
	// expiries before evaluating their groups to avoid transient verdicts.
	sort.SliceStable(due, func(i, j int) bool { return due[i].at.Before(due[j].at) })
	var batch []expiredResource
	for _, x := range due {
		if len(batch) > 0 && !batch[0].at.Equal(x.at) {
			for _, committed := range batch {
				rollUp(committed)
			}
			batch = batch[:0]
		}
		id := x.id
		m := e.monitors[id]
		tr, transitionID, sink, changed, err := e.expire(ctx, m, x.at)
		if err != nil {
			// Keep the age so the next sweep retries the failed write.
			e.log.Error("boot staleness transition failed; keeping the restored state",
				"monitor", id, "error", err)
			continue
		}
		if !changed {
			// Already in the expiry target (a push monitor that was DOWN and
			// stayed silent): the observation is dropped but there is no state
			// change to write, publish or roll up.
			continue
		}
		batch = append(batch, x)
		pending = append(pending, staleSink{t: tr, id: transitionID, sink: sink, class: m.lastClass, diagnostic: m.errText})
	}
	for _, committed := range batch {
		rollUp(committed)
	}
	return deferredExpiries, immediateSinks, pending
}

// sweepStale is the staleness pass's callback: it ages every monitor whose
// observation has expired and returns how many it transitioned (§5.4.4). It is
// called on the pass's cadence with the current wall time, which becomes the
// transition timestamp; the age decision itself is monotonic.
//
// It is the exact runtime mirror of ageAtBoot, minus the wall-clock boot
// comparison: a monitor is eligible only when it is enabled, currently UP or
// DOWN, has an observed age and a positive max_age, and its monotonic elapsed
// time is past max_age. A write that fails leaves the previous state and is
// retried on the next tick (§3.2, invariant 4).
func (e *Engine) sweepStale(ctx context.Context, wall time.Time) int {
	e.observeClockStep(wall)

	e.mu.Lock()
	defer e.mu.Unlock()

	// D10.5: a group transition whose write failed is not left to a future
	// child check that may never come. The sweep is periodic and independent of
	// any check, so it retries those groups first, with the cause the failed
	// pass carried. A retry that fails again is re-recorded by the same rule in
	// applyGroupEvaluation, so the entry survives until the write commits.
	if ctx.Err() == nil {
		e.retryPendingGroups(ctx, wall)
		// Finding 1: deliver committed transitions the sink has not accepted
		// yet. Like the group retry this is a periodic, check-independent pass;
		// the durable row survives a failed call and a restart. Each resource's
		// retry stops at its first failure and the others continue.
		e.retryPendingSink(ctx)
	}

	nowMono := e.clk.Monotonic()

	var expired []expiredResource
	var pending []staleSink
	for _, id := range e.monitorOrder {
		m := e.monitors[id]
		if !staleCandidate(m) {
			continue
		}
		if !stale.Expired(nowMono.Since(m.observedMono), m.cfg.MaxAge) {
			continue
		}
		tr, transitionID, sink, changed, err := e.expire(ctx, m, wall)
		if err != nil {
			e.log.Error("staleness transition failed; keeping the previous state",
				"monitor", id, "error", err)
			// Leave the state alone and leave observed in place, so the next
			// tick retries the same expiry.
			continue
		}
		if !changed {
			// Already in the expiry target (a push monitor that was DOWN and
			// stayed silent): expiry is acknowledged by dropping the
			// observation, but there is no state change to write, publish or
			// roll up, and no interval is reopened.
			continue
		}
		expired = append(expired, expiredResource{id: id, at: tr.At})
		pending = append(pending, staleSink{t: tr, id: transitionID, sink: sink, class: m.lastClass, diagnostic: m.errText})
	}

	for _, x := range expired {
		e.reevaluateGroups(ctx, x.id, x.at, expiryCause(e.monitors[x.id].cfg.Type))
	}
	for _, p := range pending {
		e.recordTransition(ctx, p.id, p.sink, p.t, p.class, p.diagnostic)
	}
	return len(expired)
}

// observeClockStep samples the wall and monotonic clocks once per staleness
// tick — the daemon's existing periodic pass — and logs a material divergence at
// warn level (§5.4.4, spec decision 5).
//
// It is a measurement, not a diagnosis: the message names the direction and the
// measured delta and claims no cause. It reads no resource state and writes
// none; the check, group and transition paths never consult it. Age decisions
// stay on the monotonic axis, so the step itself cannot change a monitor's
// state. The detector rate-limits reports to one per StepReportInterval, and the
// message is a fixed string plus those two bounded attributes.
func (e *Engine) observeClockStep(wall time.Time) {
	if e.stepDetector == nil {
		return
	}
	// The zero Mono is the origin of this clock's monotonic axis, so Since
	// yields the raw elapsed reading the detector compares.
	step, ok := e.stepDetector.Sample(wall, e.clk.Monotonic().Since(clock.Mono{}))
	if !ok {
		return
	}
	direction := "backward"
	if step.Forward() {
		direction = "forward"
	}
	e.log.Warn("clock stepped "+direction+" relative to the monotonic clock; monitor state is unaffected",
		"delta", step.Delta.Round(time.Millisecond))
}

// staleCandidate reports whether a monitor may be aged by the runtime sweep: it
// must be enabled (disabled monitors are EXCLUDED and never aged, §5.4.5), hold
// an observed UP or DOWN state (UNKNOWN and unobserved monitors produce no row),
// carry a trustworthy observation age, and have staleness enabled
// (max_age > 0, §5.4.2).
func staleCandidate(m *monitorRun) bool {
	if !m.cfg.Enabled || !m.observed || m.cfg.MaxAge <= 0 {
		return false
	}
	return m.ms.State == model.StateUp || m.ms.State == model.StateDown
}

// expire acknowledges one expired observation. The caller holds e.mu.
//
// The target is per kind: an active probe becomes UNKNOWN because expiry means
// its observation can no longer be trusted, while a push monitor becomes DOWN
// because its max_age is a deadline and silence is definite failure (§5.4.4).
// Either way the transition bypasses state.Step — the window itself is the
// grace, so there is no threshold left to consume — and observed is cleared so
// the next sweep does not repeat it. The counters are cleared in every case:
// the observation they counted is no longer trustworthy.
//
// changed is false when the monitor is already in the target state. That is
// reachable only for a push monitor: an active probe's target is UNKNOWN and
// staleCandidate/ageAtBoot admit only UP or DOWN. A push monitor that was
// already DOWN when its deadline passed has not changed state, so there is no
// transition to write, nothing to publish and no group to reevaluate, and its
// open DOWN interval must not be reopened. The observation is still dropped so
// the sweep does not fire every tick; a later heartbeat then recovers through
// the ordinary apply path.
//
// On a write error nothing is adopted and nothing is published, so the snapshot
// and the durable log cannot disagree (§3.2, §10.3).
func (e *Engine) expire(ctx context.Context, m *monitorRun, at time.Time) (model.Transition, int64, *sinkRef, bool, error) {
	target, cause := expiryTarget(m.cfg.Type)
	prev := m.ms.State
	if target == prev {
		m.ms = state.MonitorState{State: target}
		m.observed = false
		return model.Transition{}, 0, nil, false, nil
	}

	// D10.3: the expiry is clamped to the open interval's start for the same
	// reason a check's transition is (see applyOutcome). A sweep can run with a
	// wall time earlier than the last committed transition when the wall stepped
	// backwards; the durable log must stay monotonic regardless of the wall axis.
	if !m.intervalStart.IsZero() && at.Before(m.intervalStart) {
		at = m.intervalStart
	}

	t := model.Transition{
		ResourceKind:     model.KindMonitor,
		ResourceID:       m.cfg.ID,
		FromState:        prev,
		ToState:          target,
		At:               at,
		ConfigGeneration: e.configGeneration,
		Cause:            cause,
	}
	// ONE snapshot decides both the durable write and the queue entry; the
	// caller defers the sink call until after the group pass, so the snapshot
	// must travel with the transition.
	sink := e.sink.Load()
	id, err := e.applyTransition(ctx, t, sinkWork(sink, m.lastClass, m.errText))
	if err != nil {
		return model.Transition{}, 0, nil, false, err
	}
	m.ms = state.MonitorState{State: target}
	m.observed = false
	m.intervalStart = t.At
	e.publish(t, id)
	return t, id, sink, true, nil
}

// expiryTarget is the per-kind outcome of an expired observation. A push
// monitor's max_age is a deadline: no heartbeat within it is DOWN with cause
// deadline (§5.4.4). Every active-probe type keeps the §5.4.4 rule that an
// untrustworthy observation is UNKNOWN with cause staleness.
func expiryTarget(t config.MonitorType) (model.State, model.Cause) {
	if t == config.MonitorTypePush {
		return model.StateDown, model.CauseDeadline
	}
	return model.StateUnknown, model.CauseStaleness
}

// expiryCause is the cause expiryTarget assigns, for the group pass that
// follows an expiry: a group transition is attributable to the same event as
// the child transition that produced it (§6.6).
func expiryCause(t config.MonitorType) model.Cause {
	_, cause := expiryTarget(t)
	return cause
}

// staleSink is one committed expiry transition awaiting its sink call. The call
// is deferred until every affected group has been reevaluated, so a group
// incident exists before a child notification job can be dispatched (§9.3).
type staleSink struct {
	t          model.Transition
	id         int64
	sink       *sinkRef
	class      model.ResultClass
	diagnostic string
}

// expiredResource identifies a monitor and its effective expiry time.
// It carries the transition's (clamped) At so the group pass is dated with the
// child transition it follows rather than with the sweep's wall reading, which
// the expiry may have had to move forward (D10.3).
type expiredResource struct {
	id string
	at time.Time
}

// deferredBootExpiry is a boot-time expiry group pass held back behind a
// pending repair so boot replays it after retryPendingGroups with the expired
// monitor's clamped transition timestamp and original cause.
type deferredBootExpiry struct {
	affected map[string]bool
	at       time.Time
	cause    model.Cause
}

// pendingGroupPersistTimeout bounds the detached write that records a repair
// marker. The write is deliberately not cancelled with its caller (D12.3), so
// it needs a bound of its own: shutdown must not hang on it either.
const pendingGroupPersistTimeout = 5 * time.Second

// persistPendingGroup durably records a group whose transition write failed
// (D11.3). The in-memory map stays authoritative for the running process: a
// persistence failure costs only the restart guarantee, so it is logged and
// never turned into a second state change (§3.2).
//
// The store call is detached from ctx's cancellation (D12.3). The common way
// this branch is reached is a shutdown that cancels the context the failed
// transition was attempted under, and that is exactly the case the marker
// exists for: a restart must not forget the repair. A cancelled context here
// would fail the marker write too and leave the parent stuck in its previous
// state. The in-memory entry still drives the current process; the detached,
// short-bounded write only protects the restart.
func (e *Engine) persistPendingGroup(ctx context.Context, id string, cause model.Cause) {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pendingGroupPersistTimeout)
	defer cancel()
	if err := e.st.SetPendingGroup(pctx, id, cause); err != nil {
		e.log.Error("could not persist pending group evaluation; a restart may lose this repair",
			"group", id, "cause", cause, "error", err)
	}
}

// clearPendingGroup drops a group's repair marker once its evaluation committed
// or produced no change, from memory and from durable storage (D11.3).
//
// Only a group that was actually pending is deleted from the store: the ordinary
// no-change pass runs for every ancestor of every check and must not write in
// the steady state (§8.4 single writer). A failed delete is logged and left to
// the next boot, which loads the row, retries the now-idempotent evaluation and
// deletes it then.
func (e *Engine) clearPendingGroup(ctx context.Context, id string) {
	if _, ok := e.pendingGroups[id]; !ok {
		return
	}
	delete(e.pendingGroups, id)
	// Detach from caller cancellation like persistPendingGroup: the transition
	// already committed, so failing the delete on shutdown would leave a stale
	// repair marker in SQLite until the next restart.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pendingGroupPersistTimeout)
	defer cancel()
	if err := e.st.DeletePendingGroup(dctx, id); err != nil {
		e.log.Error("could not clear durable pending group evaluation; retried at the next boot",
			"group", id, "error", err)
	}
}

// retryPendingGroups retries the groups whose transition write failed in an
// earlier pass (D10.5, §3.2, §6.6). The caller holds e.mu and has just read the
// clock; wall is the sweep's timestamp.
//
// The set is snapshotted before the retries so a failure re-records its group
// through the ordinary rule in applyGroupEvaluation instead of appending to the
// collection being walked, and a success clears it through clearPendingGroup.
// Entries are never removed up front: clearPendingGroup must still see them to
// delete the durable copy (D11.3), and a cancelled pass leaves the unattempted
// entries exactly where they were for the next sweep.
//
// A group the configuration no longer declares, or one that is now disabled,
// can never produce a transition; its repair is obsolete and is cleared.
//
// Cancellation is re-checked before clearing disabled/absent entries and before
// every queued group in e.groupOrder. A shutdown can land inside this loop (a
// group write in flight returns context.Canceled), and a sweep must not keep
// attempting writes once the daemon is stopping; any remaining changed
// non-pending propagated parents already queued in work are recorded and
// persisted on break so the next sweep or boot repairs them.
func (e *Engine) retryPendingGroups(ctx context.Context, wall time.Time) {
	sinks := e.retryPendingGroupsCollect(ctx, wall, nil)
	for i := len(sinks) - 1; i >= 0; i-- {
		s := sinks[i]
		e.recordTransition(ctx, s.id, s.sink, s.t, "", "")
	}
}

// retryPendingGroupsCollect returns commits in child-before-parent order.
// Boot combines these with other passes before delivery. atFloor accounts
// for monitor and group transitions already committed during boot.
func (e *Engine) retryPendingGroupsCollect(ctx context.Context, wall time.Time, atFloor map[string]time.Time) []groupSinkTransition {
	if len(e.pendingGroups) == 0 {
		return nil
	}
	pending := make(map[string]model.Cause, len(e.pendingGroups))
	for id, cause := range e.pendingGroups {
		g := e.groups[id]
		if g == nil || !g.cfg.Enabled {
			if ctx.Err() != nil {
				return nil
			}
			e.clearPendingGroup(ctx, id)
			continue
		}
		pending[id] = cause
	}
	if len(pending) == 0 {
		return nil
	}

	// Walk e.groupOrder (child-before-parent) once so propagation is
	// deterministic and sink delivery stays parent-before-child (§9.3). A
	// pending group keeps the cause recorded for it, and a parent only inherits
	// a child's cause when that child actually commits a transition: unchanged
	// groups clear without propagating, disabled/absent groups were cleared
	// above, and failed writes stay pending without propagating (so a sibling's
	// deferred boot expiry or reload keeps its own cause).
	work := make(map[string]model.Cause, len(pending))
	workAt := make(map[string]time.Time, len(pending))
	for id, cause := range pending {
		work[id] = cause
		at := wall
		if floor, ok := atFloor[id]; ok && floor.After(at) {
			at = floor
		}
		workAt[id] = at
	}

	var sinks []groupSinkTransition
	for i, id := range e.groupOrder {
		cause, ok := work[id]
		if !ok {
			continue
		}
		if ctx.Err() != nil {
			for _, remID := range e.groupOrder[i:] {
				remCause, ok := work[remID]
				if !ok {
					continue
				}
				if _, alreadyPending := e.pendingGroups[remID]; alreadyPending {
					continue
				}
				g := e.groups[remID]
				if g == nil || !g.cfg.Enabled {
					continue
				}
				if g.state != e.evaluate(g).State {
					if e.pendingGroups == nil {
						e.pendingGroups = make(map[string]model.Cause)
					}
					e.pendingGroups[remID] = remCause
					e.persistPendingGroup(ctx, remID, remCause)
				}
			}
			break
		}
		g := e.groups[id]
		if g == nil || !g.cfg.Enabled {
			continue
		}
		sinkTr, transitioned := e.applyGroupEvaluation(ctx, id, g, workAt[id], cause)
		if !transitioned {
			continue
		}
		sinks = append(sinks, sinkTr)
		for _, parent := range e.parents[id] {
			pg := e.groups[parent]
			if pg == nil || !pg.cfg.Enabled {
				continue
			}
			targetAt := sinkTr.t.At
			if floor, ok := atFloor[parent]; ok && floor.After(targetAt) {
				targetAt = floor
			}
			if _, ownCause := pending[parent]; ownCause {
				if targetAt.After(workAt[parent]) {
					workAt[parent] = targetAt
				}
				continue
			}
			if _, queued := work[parent]; !queued {
				work[parent] = cause
				workAt[parent] = targetAt
			} else if targetAt.After(workAt[parent]) {
				workAt[parent] = targetAt
			}
		}
	}
	return sinks
}

// persistedAge is the boot-time age of a monitor's restored observation: the
// wall difference between now and the observation's timestamp. LastCheckAt is
// preserved through retention. An older database may already have lost it,
// leaving the open interval's start as the best surviving evidence
// (§5.4.4 "Boot"). A negative difference (a wall step
// backwards, or a timestamp in the future) is clamped to zero: a persisted
// observation is never "from the future" in a way that should make it age early.
//
// ok is false when neither timestamp is present, which no real transition
// produces.
func persistedAge(m *monitorRun, now time.Time) (time.Duration, bool) {
	at := m.lastAt
	if at.IsZero() {
		at = m.intervalStart
	}
	if at.IsZero() {
		return 0, false
	}
	age := now.Sub(at)
	if age < 0 {
		age = 0
	}
	return age, true
}
