package engine

import (
	"context"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// Run schedules and executes checks until ctx is cancelled, then drains the
// checks that are still in flight and returns nil (§7, §3.2 "Shutdown should
// stop scheduling new work, cancel or finish active checks within a bounded
// period"). Cancellation is how a daemon stops: it is not an error.
//
// The loop is a single goroutine that never blocks on a check. Each due monitor
// gets its own goroutine, because a slow check must not delay unrelated checks
// (§7), and a per-monitor running flag keeps executions from overlapping
// unintentionally (§7). Waiting goes through the injected clock's After, so a
// test can drive the schedule deterministically (D23).
//
// Run also starts the §5.4.4 staleness pass, exactly once. Run itself must be
// called at most once (see the Engine doc), so the pass is never started twice;
// it drains through the same WaitGroup as the checks.
func (e *Engine) Run(ctx context.Context) error {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.stalePass.Run(ctx)
	}()

	for {
		e.startDue(ctx)

		delay, ok := e.nextWake()
		var timer <-chan time.Time
		if ok {
			// clk.After counts from the instant it is called, which is why the
			// delay is computed from a fresh reading immediately before it.
			timer = e.clk.After(delay)
		}

		select {
		case <-ctx.Done():
			// Bounded drain: every in-flight check runs against a context
			// derived from ctx, so cancellation aborts them and this wait
			// ends without a timeout of its own (§3.2, §7). The staleness pass
			// also returns on ctx.Done, so it is drained here too.
			e.wg.Wait()
			return nil
		case <-timer:
		case <-e.wake:
		}
	}
}

// latenessWarnThreshold is how late an execution must start before the delay is
// a saturation event rather than ordinary scheduling jitter (§7).
//
// §7 requires the delay to be observable, and it is: the snapshot always carries
// the exact next_check_at and lag, and the delay is logged at DEBUG regardless.
// This threshold only decides whether the log shouts (WARN) or whispers (DEBUG),
// so routine jitter cannot drown the genuine saturation an operator needs to see.
//
// On a real clock the schedule carries sub-second precision, so a microsecond of
// lateness is normal on nearly every tick. A delay of a quarter of the configured
// interval — and never less than a second, so a fast cadence does not WARN on
// ordinary jitter — is the point at which a missed slot is meaningful for the
// monitor.
func latenessWarnThreshold(interval time.Duration) time.Duration {
	threshold := interval / 4
	if threshold < time.Second {
		threshold = time.Second
	}
	return threshold
}

// startDue starts the execution of every monitor whose next check is due and
// which has no execution in flight.
//
// Saturation is handled here rather than by a queue, per §7: a monitor has at
// most one pending execution, a missed interval is skipped rather than queued,
// and a check that became due while its previous execution was in flight runs
// late — once — when that execution finishes. The lateness is recorded, not
// absorbed, so the snapshot can report it (§7, §10.2).
//
// A due monitor also has to acquire a concurrency slot before it may start
// (§3.1): one of the global budget, and — for an ICMP, DNS or script check —
// one of the child-process budget as well. A TLS check is in process, so it
// draws only on the global budget. The acquisition is non-blocking: a monitor
// that cannot get a slot keeps its due time and stays unscheduled, so it runs
// late once when a slot frees rather than starting a queue or blocking the
// loop. The slot is released by the check's own goroutine.
//
// The scan of monitorOrder starts at the rotating schedule cursor rather than at
// the head of the order, so a monitor that just consumed a slot cannot take it
// again ahead of a monitor that has been due longer (§7).
func (e *Engine) startDue(ctx context.Context) {
	if e.onStartDue != nil {
		e.onStartDue()
	}

	// One reading for the whole pass, so every monitor due in this pass is
	// scheduled against the same instant and its result carries the same
	// execution timestamp.
	start := e.clk.Now()

	type dueCheck struct {
		m       *monitorRun
		cfg     *config.Monitor
		at      time.Time
		slot    time.Time
		lag     time.Duration
		release func()
		// generation is the configuration generation this admission was made
		// under (D12.2). It travels with the check to its result row, so a
		// reload that lands mid-flight cannot re-attribute the observation.
		generation int64
	}
	var due []dueCheck

	e.mu.Lock()
	// The scan starts at the cursor rather than at the head of the order, and
	// wraps. Ordering alone is not a schedule: with the slot freed by the first
	// monitor's own execution, a head-first scan re-admits that monitor whenever
	// its next slot is already due and starves everything behind it (§7). The
	// cursor is advanced past the last admission of this pass, so the next pass
	// resumes with the monitor that has waited longest behind the one that ran.
	//
	// That rule alone is not enough when the caps differ. A monitor due but
	// blocked on the subprocess cap can be passed by a monitor later in the
	// order that needs only the global cap; if the next scan resumed after that
	// admission (and wrapped back to the head), the blocked monitor could lose
	// the slot to a monitor that runs and becomes due again before it, forever
	// (D11.1). So a pass that blocked a due monitor resumes at the first such
	// monitor in scan order — starting at the cursor and wrapping — and no
	// admission later in the pass can move the scan past it.
	//
	// Scan order, not the lowest configuration index, is what the rotation
	// needs: with one slot and order [a, b, c] where a and b are always due,
	// the lowest blocked index is always a or b, so c never heads the scan and
	// is starved (W12.1). The first blocked monitor met from the cursor wraps
	// the whole order, so c takes its turn.
	n := len(e.monitorOrder)
	cursor := 0
	if n > 0 {
		cursor = e.scheduleCursor % n
	}
	lastAdmitted := -1
	firstBlocked := -1
	for i := 0; i < n; i++ {
		idx := (cursor + i) % n
		id := e.monitorOrder[idx]
		m := e.monitors[id]
		if !m.schedulable() || m.running || m.next.After(start) {
			continue
		}
		// Acquire before mutating any bookkeeping: a monitor that cannot get a
		// slot must stay exactly as it was — still due, not running, its next
		// slot unadvanced.
		release, ok := e.lim.TryAcquire(m.subprocess())
		if !ok {
			m.blocked = true
			// The scan already runs in rotated order, so the first blocked
			// monitor met is the one that resumes the rotation.
			if firstBlocked < 0 {
				firstBlocked = idx
			}
			continue
		}
		m.blocked = false
		slot := m.next
		switch {
		case m.firstDue:
			// The boot execution: nothing was promised before startup, so it is
			// due at the moment it actually starts and reports no lag (§7).
			m.firstDue = false
			m.lag = 0
			slot = start
		case start.After(slot):
			m.lag = start.Sub(slot)
		default:
			m.lag = 0
		}
		// The next slot is one interval from the execution that actually ran,
		// not from the slot that was missed, so a slow or saturated monitor
		// cannot accumulate a catch-up queue (§7).
		m.next = start.Add(m.cfg.Interval)
		m.running = true
		// D12.2: the generation the check is admitted under is captured here,
		// under e.mu, and travels with the check to its result row. It is the
		// only attribution that survives the run being replaced or removed.
		lastAdmitted = idx
		due = append(due, dueCheck{
			m: m, cfg: m.cfg, at: start, slot: slot, lag: m.lag, release: release,
			generation: e.configGeneration,
		})
	}
	// A due monitor that could not acquire a slot takes precedence over the
	// last admission: resume at the first such monitor in the scan, so an
	// admission that only needed the global budget cannot move the next scan
	// past it. The cursor moves only when the pass admitted something
	// otherwise: a pass that admitted nothing has no service to resume after,
	// and moving the cursor there would hand the next free slot back to the
	// monitor that just ran — the case this rotation exists to prevent.
	switch {
	case firstBlocked >= 0:
		e.scheduleCursor = firstBlocked
	case lastAdmitted >= 0:
		e.scheduleCursor = (lastAdmitted + 1) % n
	}
	e.mu.Unlock()

	for _, check := range due {
		// §7: a delay must be observable, not silently absorbed. The snapshot
		// carries next_check_at and the lag exactly, whatever the log level;
		// the log level is only proportional to the size of the delay.
		if check.lag > 0 {
			attrs := []any{
				"monitor", check.cfg.ID,
				"late_by", check.lag,
				"scheduled_at", check.slot,
				"started_at", check.at,
			}
			// A delay at or above the threshold is a real saturation event an
			// operator should see; anything below it is scheduling jitter and
			// is still logged, at DEBUG, so it never drowns the real ones.
			if check.lag >= latenessWarnThreshold(check.cfg.Interval) {
				e.log.Warn("check started later than its slot; the missed interval is skipped", attrs...)
			} else {
				e.log.Debug("check started slightly later than its slot; the missed interval is skipped", attrs...)
			}
		}
		// The WaitGroup is incremented in this goroutine, before the loop can
		// reach the cancellation branch, so Run never waits on a check it has
		// not yet registered.
		e.wg.Add(1)
		go func(m *monitorRun, cfg *config.Monitor, at time.Time, generation int64, release func()) {
			defer e.wg.Done()
			// The outer net: a fault in the result path costs one execution
			// instead of the process. It is registered before the release and
			// finish defers so it still catches a panic raised in runCheck.
			defer func() {
				if r := recover(); r != nil {
					e.log.Error("check path panicked; the monitor keeps its previous state",
						"monitor", cfg.ID, "panic", r)
				}
			}()
			// finish runs after release (defers unwind last-registered-first),
			// so the loop sees a free slot when finish's wake signal lands: a
			// saturation-blocked monitor is started rather than re-blocked.
			defer e.finish(m)
			defer release()
			e.runCheck(ctx, m, cfg, at, generation)
		}(check.m, check.cfg, check.at, check.generation, check.release)
	}
}

// finish releases a monitor's execution slot and wakes the loop, so a monitor
// that became due while this execution was in flight runs late once, at the
// next opportunity, instead of being queued twice (§7).
func (e *Engine) finish(m *monitorRun) {
	e.mu.Lock()
	m.running = false
	e.mu.Unlock()
	e.signal()
}

// nextWake returns how long the loop may sleep before another monitor is due,
// and whether any timer is needed at all.
//
// A monitor with an execution in flight is skipped: its completion signals the
// loop. A monitor still flagged as saturation-blocked by the startDue pass that
// just ran contributes no timer: it cannot run until some in-flight check frees
// a slot, and that completion signals the loop (finish → signal). Reporting a
// zero delay for it would spin the loop, which is a busy loop, not a schedule.
//
// So the wake delay is the earliest due time among monitors that are not
// saturation-blocked (which is normally a future time), and when nothing has a
// timer and something is blocked the loop waits on ctx or wake alone (§7).
func (e *Engine) nextWake() (time.Duration, bool) {
	now := e.clk.Now()

	e.mu.Lock()
	defer e.mu.Unlock()

	var (
		best  time.Duration
		found bool
	)
	for _, id := range e.monitorOrder {
		m := e.monitors[id]
		if !m.schedulable() || m.running || m.next.IsZero() {
			continue
		}
		if m.blocked {
			// Saturation-blocked: no timer of its own; a slot release signals
			// the loop. Completing the loop with no timer is correct because a
			// blocked monitor implies an in-flight check that will signal wake.
			continue
		}
		delay := m.next.Sub(now)
		if delay < 0 {
			delay = 0
		}
		if !found || delay < best {
			best, found = delay, true
		}
	}
	return best, found
}

// signal tells the loop that an execution finished, so a monitor that became
// due while it was in flight is started at the next opportunity instead of
// waiting for a timer that may already have been consumed (§7).
func (e *Engine) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// stateOf reads a child's state as the evaluator sees it: EXCLUDED for a
// disabled resource (§5.4.5) and UNKNOWN for one that has never been observed
// (§5.4.4). A member id the configuration does not declare cannot occur —
// validation rejects an unknown reference (§4.3) — and is reported as UNKNOWN,
// the conservative answer (§6.3, §7 of §6.2's "otherwise" rows).
func (e *Engine) stateOf(id string) model.State {
	if m := e.monitors[id]; m != nil {
		if !m.cfg.Enabled {
			return model.StateExcluded
		}
		if m.ms.State == "" {
			return model.StateUnknown
		}
		return m.ms.State
	}
	if g := e.groups[id]; g != nil {
		if !g.cfg.Enabled {
			return model.StateExcluded
		}
		if g.state == "" {
			return model.StateUnknown
		}
		return g.state
	}
	return model.StateUnknown
}
