// Package state implements the pure per-monitor state machine of §5.4: one
// Step per completed check result, hysteresis by consecutive counts (§5.4.2),
// and the UNKNOWN bypass (§5.4.4).
//
// It is deliberately pure: no clock, no I/O, no goroutines, no globals, no
// mutation of its input. The same inputs always produce the same output, so the
// machine can be replayed from the transition log and asserted in unit tests
// without any harness. The staleness transition into UNKNOWN (§5.4.4) is
// produced by the staleness pass, not here — a monitor enters this machine with
// UNKNOWN either because it has no result yet or because a prior observation
// aged out, and in both cases the next result resolves the state directly.
//
// This package is about a monitor. Groups are evaluated from monitor state by
// the evaluator (§6.2, internal/eval); they never see the raw results or the
// hysteresis counters, which is what makes threshold tuning invisible to group
// evaluation (§5.4.2).
package state

import "github.com/sodawithoutsparkles/uptime-risu/internal/model"

// Thresholds are the hysteresis counters of §5.4.2. Both default to 1, which is
// fail-loud: a single failed check is reported immediately rather than smoothed
// away. The valid range is 1–10 and values outside it are a structural
// configuration error rejected by internal/config (§4.3); this package does not
// re-validate, but it is total over every input.
//
// A zero value is not a way to disable hysteresis: a Failure or Recovery below
// 1 is treated as the default 1, because a threshold of 0 would mean "transition
// on no evidence" and the spec defines 0 as the unset default (§5.4.2).
type Thresholds struct{ Failure, Recovery int }

// withDefaults returns th with any threshold below 1 replaced by the spec
// default of 1 (§5.4.2 "Both default to 1"). It never rejects or clamps an
// upper value: bounds are enforced once, in internal/config (§5.4.2, §4.3).
func (th Thresholds) withDefaults() Thresholds {
	if th.Failure < 1 {
		th.Failure = 1
	}
	if th.Recovery < 1 {
		th.Recovery = 1
	}
	return th
}

// MonitorState is the persisted per-monitor machine state of §5.4.2.
//
// State is "" only before the first ever result; afterwards it is UP, DOWN or
// UNKNOWN — never DEGRADED, which is group-only (§5.4.1), and never EXCLUDED,
// which is presentation, not evaluation (§5.4.5). The counters are the
// consecutive-success and consecutive-failure tallies that hysteresis reads.
type MonitorState struct {
	State           model.State
	ConsecutiveOK   int
	ConsecutiveFail int
}

// Step advances the machine by one check outcome and returns the resulting
// state. The input is not modified.
//
// ok is the checker's verdict: false for every failing assertion and for every
// unexecutable check, because an execution error is DOWN (§5.4.3). class is the
// diagnostic that accompanies the result; it never alters state (§5.4.3), so
// this function accepts it for API symmetry and ignores it.
//
// Thresholds gate state only (§5.4.2): while the counters are below their
// threshold the previous state is held, so groups observing monitor state see
// no change and the raw result never leaks into group evaluation.
func Step(prev MonitorState, ok bool, _ model.ResultClass, th Thresholds) MonitorState {
	th = th.withDefaults()

	var next MonitorState
	switch prev.State {
	case model.StateUp:
		// §5.4.2: a failing monitor remains UP until failure_threshold
		// consecutive failures are recorded.
		if ok {
			// Holding UP while the counter is below its threshold is what
			// keeps hysteresis invisible to group evaluation (§5.4.2).
			next = MonitorState{State: model.StateUp, ConsecutiveOK: prev.ConsecutiveOK + 1}
		} else {
			fails := prev.ConsecutiveFail + 1
			next = MonitorState{State: model.StateUp, ConsecutiveFail: fails}
			if fails >= th.Failure {
				next.State = model.StateDown
			}
		}
	case model.StateDown:
		// §5.4.2: a recovering monitor remains DOWN until recovery_threshold
		// consecutive successes are recorded.
		if ok {
			oks := prev.ConsecutiveOK + 1
			next = MonitorState{State: model.StateDown, ConsecutiveOK: oks}
			if oks >= th.Recovery {
				next.State = model.StateUp
			}
		} else {
			next = MonitorState{State: model.StateDown, ConsecutiveFail: prev.ConsecutiveFail + 1}
		}
	default:
		// Two cases share this arm, and both resolve directly to UP or DOWN
		// with no threshold consulted (§5.4.4):
		//
		//   - "" is the first ever result (§5.4.2, "first check").
		//   - UNKNOWN is a state of not knowing: the first successful check
		//     moves the monitor directly to UP and the first failing check
		//     directly to DOWN, consuming no counter, because "hysteresis exists
		//     to damp flapping around a state the monitor is believed to be in;
		//     UNKNOWN is a state of not knowing, so there is nothing to damp
		//     around" (§5.4.4, invariant 10).
		//
		// Any other value (a state a leaf monitor can never legally hold, such
		// as DEGRADED or EXCLUDED) is treated the same way. That keeps Step
		// total — §3.2 requires that a monitor failure must never crash the
		// daemon — and it resynchronises onto a legal state instead of
		// propagating a corrupt or replayed row, so the postcondition "a
		// monitor's state is one of UP, DOWN, UNKNOWN" holds (§5.4.6 invariant 1).
		if ok {
			next = MonitorState{State: model.StateUp, ConsecutiveOK: 1}
		} else {
			next = MonitorState{State: model.StateDown, ConsecutiveFail: 1}
		}
	}
	return next
}
