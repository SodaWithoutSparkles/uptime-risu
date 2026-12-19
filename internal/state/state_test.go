// Unit tests for the pure per-monitor state machine.
//
// Every expectation below is a transcription of the normative spec tables —
// §5.4.1 (states; DEGRADED is group-only), §5.4.2 (transitions, hysteresis,
// defaults), §5.4.3 (execution errors are DOWN; the class is a diagnostic) and
// §5.4.4/§5.4.6 invariant 10 (recovery from UNKNOWN bypasses hysteresis without
// consulting a threshold). The tests were written against the spec, not against
// the implementation.
package state

import (
	"reflect"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// allClasses is every result_class of §5.4.3. The class must never change state,
// so the totality and independence tests must sweep all of them.
var allClasses = []model.ResultClass{
	model.ResultOK,
	model.ResultAssertionFailed,
	model.ResultUnreachable,
	model.ResultTimeout,
	model.ResultConfigError,
	model.ResultInternalError,
}

// allStates is every state the sweep drives into the machine. "" is "no result
// yet"; UNKNOWN is a stale or never-observed monitor (§5.4.4).
var allStates = []model.State{"", model.StateUp, model.StateDown, model.StateUnknown}

// ---------------------------------------------------------------------------
// sequence harness
// ---------------------------------------------------------------------------

type step struct {
	ok   bool
	next MonitorState
}

// runSeq feeds a sequence of outcomes through Step and asserts the full machine
// state after each one. Asserting the counters, not just the state, is what
// pins down counter consumption.
func runSeq(t *testing.T, name string, start MonitorState, th Thresholds, steps []step) {
	t.Helper()
	cur := start
	for i, s := range steps {
		got := Step(cur, s.ok, model.ResultOK, th)
		if !reflect.DeepEqual(got, s.next) {
			t.Errorf("%s: step %d (%s, ok=%v, th=%+v): got %+v, want %+v",
				name, i+1, cur.State, s.ok, th, got, s.next)
			return
		}
		cur = got
	}
}

// ---------------------------------------------------------------------------
// 1. first ever result
// ---------------------------------------------------------------------------

func TestFirstEverResultResolvesDirectly(t *testing.T) {
	// §5.4.2 "first check": (no result) ──► UP or DOWN, no counter consulted.
	cases := []struct {
		name string
		ok   bool
		th   Thresholds
		want MonitorState
	}{
		{"ok", true, Thresholds{Failure: 1, Recovery: 1}, MonitorState{State: model.StateUp, ConsecutiveOK: 1}},
		{"fail", false, Thresholds{Failure: 1, Recovery: 1}, MonitorState{State: model.StateDown, ConsecutiveFail: 1}},
		// The thresholds must not gate the first result even at the upper bound.
		{"ok with max thresholds", true, Thresholds{Failure: 10, Recovery: 10}, MonitorState{State: model.StateUp, ConsecutiveOK: 1}},
		{"fail with max thresholds", false, Thresholds{Failure: 10, Recovery: 10}, MonitorState{State: model.StateDown, ConsecutiveFail: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Step(MonitorState{}, tc.ok, model.ResultOK, tc.th)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Step({}, ok=%v, %+v) = %+v, want %+v", tc.ok, tc.th, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 2. failure hysteresis
// ---------------------------------------------------------------------------

func TestFailureThresholdHoldsUpUntilReached(t *testing.T) {
	// §5.4.2: "a failing monitor remains UP until failure_threshold consecutive
	// failures are recorded". With failure_threshold 3, two failures keep UP,
	// the third flips to DOWN.
	up := MonitorState{State: model.StateUp}
	runSeq(t, "three failures", up, Thresholds{Failure: 3, Recovery: 3}, []step{
		{ok: false, next: MonitorState{State: model.StateUp, ConsecutiveFail: 1}},
		{ok: false, next: MonitorState{State: model.StateUp, ConsecutiveFail: 2}},
		{ok: false, next: MonitorState{State: model.StateDown, ConsecutiveFail: 3}},
	})

	// "a success in between resets the counter": the two failures before it
	// must not accumulate towards the threshold.
	runSeq(t, "success resets the failure counter", up, Thresholds{Failure: 3, Recovery: 3}, []step{
		{ok: false, next: MonitorState{State: model.StateUp, ConsecutiveFail: 1}},
		{ok: false, next: MonitorState{State: model.StateUp, ConsecutiveFail: 2}},
		{ok: true, next: MonitorState{State: model.StateUp, ConsecutiveOK: 1}},
		{ok: false, next: MonitorState{State: model.StateUp, ConsecutiveFail: 1}},
		{ok: false, next: MonitorState{State: model.StateUp, ConsecutiveFail: 2}},
		{ok: false, next: MonitorState{State: model.StateDown, ConsecutiveFail: 3}},
	})

	// Failure while already DOWN keeps DOWN and keeps counting; the recovery
	// threshold, not the failure threshold, governs the way back.
	runSeq(t, "failure while down", MonitorState{State: model.StateDown}, Thresholds{Failure: 3, Recovery: 2}, []step{
		{ok: false, next: MonitorState{State: model.StateDown, ConsecutiveFail: 1}},
		{ok: false, next: MonitorState{State: model.StateDown, ConsecutiveFail: 2}},
	})
}

// ---------------------------------------------------------------------------
// 3. recovery hysteresis
// ---------------------------------------------------------------------------

func TestRecoveryThresholdHoldsDownUntilReached(t *testing.T) {
	// §5.4.2: "a recovering monitor remains in its previous state until
	// recovery_threshold consecutive successes are recorded".
	down := MonitorState{State: model.StateDown}
	runSeq(t, "three successes", down, Thresholds{Failure: 3, Recovery: 3}, []step{
		{ok: true, next: MonitorState{State: model.StateDown, ConsecutiveOK: 1}},
		{ok: true, next: MonitorState{State: model.StateDown, ConsecutiveOK: 2}},
		{ok: true, next: MonitorState{State: model.StateUp, ConsecutiveOK: 3}},
	})

	runSeq(t, "failure resets the recovery counter", down, Thresholds{Failure: 3, Recovery: 3}, []step{
		{ok: true, next: MonitorState{State: model.StateDown, ConsecutiveOK: 1}},
		{ok: true, next: MonitorState{State: model.StateDown, ConsecutiveOK: 2}},
		{ok: false, next: MonitorState{State: model.StateDown, ConsecutiveFail: 1}},
		{ok: true, next: MonitorState{State: model.StateDown, ConsecutiveOK: 1}},
		{ok: true, next: MonitorState{State: model.StateDown, ConsecutiveOK: 2}},
		{ok: true, next: MonitorState{State: model.StateUp, ConsecutiveOK: 3}},
	})
}

// ---------------------------------------------------------------------------
// 4 & 5. defaults
// ---------------------------------------------------------------------------

func TestDefaultThresholdsFlipImmediately(t *testing.T) {
	// §5.4.2: both thresholds default to 1 — fail-loud. A single failure flips
	// UP→DOWN, a single success flips DOWN→UP.
	one := Thresholds{Failure: 1, Recovery: 1}
	if got := Step(MonitorState{State: model.StateUp}, false, model.ResultTimeout, one); got.State != model.StateDown {
		t.Errorf("UP + one failure with 1/1 thresholds = %+v, want DOWN", got)
	}
	if got := Step(MonitorState{State: model.StateDown}, true, model.ResultOK, one); got.State != model.StateUp {
		t.Errorf("DOWN + one success with 1/1 thresholds = %+v, want UP", got)
	}
}

func TestZeroValueThresholdsBehaveAsDefaults(t *testing.T) {
	// §5.4.2: a zero value is the unset default, so Thresholds{} must behave as
	// 1/1. A zero threshold is never a way to disable hysteresis.
	var zero Thresholds
	if zero.Failure != 0 || zero.Recovery != 0 {
		t.Fatalf("expected zero value, got %+v", zero)
	}
	if got := Step(MonitorState{State: model.StateUp}, false, model.ResultUnreachable, zero); got.State != model.StateDown {
		t.Errorf("UP + one failure with zero thresholds = %+v, want DOWN", got)
	}
	if got := Step(MonitorState{State: model.StateDown}, true, model.ResultOK, zero); got.State != model.StateUp {
		t.Errorf("DOWN + one success with zero thresholds = %+v, want UP", got)
	}
	// Both zero and explicit 1/1 must agree on a whole sequence.
	for _, ok := range []bool{true, false} {
		start := MonitorState{State: model.StateUp}
		a := Step(start, ok, model.ResultOK, zero)
		b := Step(start, ok, model.ResultOK, Thresholds{Failure: 1, Recovery: 1})
		if !reflect.DeepEqual(a, b) {
			t.Errorf("zero thresholds %+v != 1/1 thresholds %+v", a, b)
		}
	}
	// Negative thresholds are a configuration error rejected in
	// internal/config (§4.3), but Step must stay total and must not treat them
	// as "transition on no evidence": they resolve to the default 1.
	neg := Thresholds{Failure: -5, Recovery: -5}
	if got := Step(MonitorState{State: model.StateUp}, false, model.ResultOK, neg); got.State != model.StateDown {
		t.Errorf("UP + one failure with negative thresholds = %+v, want DOWN", got)
	}
}

// ---------------------------------------------------------------------------
// 6. UNKNOWN bypass (invariant 10)
// ---------------------------------------------------------------------------

func TestUnknownBypassesHysteresis(t *testing.T) {
	// §5.4.4: "The first successful check after an UNKNOWN moves the monitor
	// directly to UP, and the first failing check moves it directly to DOWN.
	// Neither consumes recovery_threshold or failure_threshold." §5.4.6
	// invariant 10 repeats this. Thresholds at the upper bound of the valid
	// range prove that no threshold is consulted.
	//
	// The result still IS one consecutive observation, so the resolved
	// MonitorState carries ConsecutiveOK or ConsecutiveFail of 1 — asserted
	// explicitly below. "Does not consult a threshold" is what §5.4.4 and
	// invariant 10 require; it does not mean the observation goes uncounted.
	max := Thresholds{Failure: 10, Recovery: 10}
	unknown := MonitorState{State: model.StateUnknown}
	runSeq(t, "unknown resolves on one result and counts one observation", unknown, max, []step{
		{ok: true, next: MonitorState{State: model.StateUp, ConsecutiveOK: 1}},
	})
	runSeq(t, "unknown resolves on one failure and counts one observation", unknown, max, []step{
		{ok: false, next: MonitorState{State: model.StateDown, ConsecutiveFail: 1}},
	})

	// Pre-existing counters from a previous life must not gate the transition
	// either: the resolution reads no threshold, so the seed of 9 or 10 cannot
	// block it. The result's counter is the new observation's own count (1),
	// replacing the stale seed rather than adding to it.
	for _, start := range []MonitorState{
		{State: model.StateUnknown, ConsecutiveOK: 9},
		{State: model.StateUnknown, ConsecutiveFail: 9},
		{State: model.StateUnknown, ConsecutiveOK: 10, ConsecutiveFail: 10},
	} {
		got := Step(start, true, model.ResultOK, max)
		if got.State != model.StateUp {
			t.Errorf("Step(%+v, ok=true) = %+v, want UP regardless of counters", start, got)
		}
		if got != (MonitorState{State: model.StateUp, ConsecutiveOK: 1}) {
			t.Errorf("Step(%+v, ok=true) = %+v, want UP with the observation counted once", start, got)
		}
		got = Step(start, false, model.ResultTimeout, max)
		if got.State != model.StateDown {
			t.Errorf("Step(%+v, ok=false) = %+v, want DOWN regardless of counters", start, got)
		}
		if got != (MonitorState{State: model.StateDown, ConsecutiveFail: 1}) {
			t.Errorf("Step(%+v, ok=false) = %+v, want DOWN with the observation counted once", start, got)
		}
	}

	// The resolved counters seed the *next* step: from UNKNOWN→DOWN one success
	// counts as the first of recovery_threshold, not the zeroth.
	down := Step(MonitorState{State: model.StateUnknown}, false, model.ResultTimeout, Thresholds{Failure: 1, Recovery: 2})
	if !reflect.DeepEqual(down, MonitorState{State: model.StateDown, ConsecutiveFail: 1}) {
		t.Fatalf("UNKNOWN + failure = %+v, want DOWN with one consecutive failure", down)
	}
	if got := Step(down, true, model.ResultOK, Thresholds{Failure: 1, Recovery: 2}); got.State != model.StateDown {
		t.Errorf("one success after UNKNOWN→DOWN must not satisfy recovery_threshold 2, got %+v", got)
	}
	if got := Step(Step(down, true, model.ResultOK, Thresholds{Failure: 1, Recovery: 2}), true, model.ResultOK, Thresholds{Failure: 1, Recovery: 2}); got.State != model.StateUp {
		t.Errorf("two successes after UNKNOWN→DOWN must satisfy recovery_threshold 2, got %+v", got)
	}
}

// ---------------------------------------------------------------------------
// 7. hysteresis is invisible to group evaluation
// ---------------------------------------------------------------------------

func TestHysteresisInvisibleWhileBelowThreshold(t *testing.T) {
	// §5.4.2: "Groups observe monitor state, never raw results, so hysteresis
	// is invisible to group evaluation." A flapping sequence that never reaches
	// either threshold must return the same state every step.
	th := Thresholds{Failure: 3, Recovery: 3}
	cur := MonitorState{State: model.StateUp}
	flaps := []bool{false, true, false, true, false, true, false, true, false, true}
	for i, ok := range flaps {
		next := Step(cur, ok, model.ResultOK, th)
		if next.State != model.StateUp {
			t.Fatalf("step %d (ok=%v) held state %s, want UP", i+1, ok, next.State)
		}
		cur = next
	}

	// The mirror image from DOWN.
	cur = MonitorState{State: model.StateDown}
	for i, ok := range []bool{true, false, true, false, true, false, true, false} {
		next := Step(cur, ok, model.ResultTimeout, th)
		if next.State != model.StateDown {
			t.Fatalf("step %d (ok=%v) held state %s, want DOWN", i+1, ok, next.State)
		}
		cur = next
	}
}

// ---------------------------------------------------------------------------
// 8. purity
// ---------------------------------------------------------------------------

func TestStepIsPure(t *testing.T) {
	prev := MonitorState{State: model.StateUp, ConsecutiveOK: 4, ConsecutiveFail: 2}
	before := prev
	th := Thresholds{Failure: 3, Recovery: 3}
	first := Step(prev, false, model.ResultTimeout, th)
	if prev != before {
		t.Fatalf("Step mutated its input: %+v -> %+v", before, prev)
	}
	for i := 0; i < 100; i++ {
		if got := Step(prev, false, model.ResultTimeout, th); got != first {
			t.Fatalf("call %d returned %+v, want the same result as call 1 (%+v)", i+1, got, first)
		}
		if prev != before {
			t.Fatalf("call %d mutated the input: %+v", i+1, prev)
		}
	}
	// The returned value must not alias the input either: mutating the result
	// must not be observable through prev.
	first.ConsecutiveFail = 99
	if prev != before {
		t.Fatalf("Step's result aliases its input: %+v", prev)
	}
}

// ---------------------------------------------------------------------------
// 9. totality
// ---------------------------------------------------------------------------

func TestStepIsTotal(t *testing.T) {
	// §3.2: a monitor failure must not crash the daemon. §5.4.6 invariant 1: a
	// monitor's state is one of UP, DOWN, UNKNOWN. Exhaustive sweep over
	// (prev state) × (ok) × (result_class) × (thresholds).
	thresholds := []Thresholds{{}, {Failure: 1, Recovery: 1}, {Failure: 3, Recovery: 5}, {Failure: 10, Recovery: 10}}
	for _, st := range allStates {
		for _, ok := range []bool{true, false} {
			for _, class := range allClasses {
				for _, th := range thresholds {
					prev := MonitorState{State: st}
					got := Step(prev, ok, class, th)
					switch got.State {
					case model.StateUp, model.StateDown, model.StateUnknown:
					default:
						t.Fatalf("Step({%q}, %v, %q, %+v) = %q, not a monitor state", st, ok, class, th, got.State)
					}
					if got.ConsecutiveOK < 0 || got.ConsecutiveFail < 0 {
						t.Fatalf("Step({%q}, %v, %q, %+v) = %+v, negative counter", st, ok, class, th, got)
					}
				}
			}
		}
	}

	// Hostile inputs beyond the legal domain: states a monitor can never hold,
	// counters that cannot occur, and thresholds outside the validated range.
	// Step must still return a legal monitor state and never panic (§5.4.6
	// invariant 1, §3.2).
	hostile := []MonitorState{
		{State: model.StateDegraded},
		{State: model.StateExcluded},
		{State: "garbage"},
		{State: model.StateUp, ConsecutiveOK: -3, ConsecutiveFail: -1},
		{State: model.StateDown, ConsecutiveOK: 1 << 30, ConsecutiveFail: 1 << 30},
		{State: model.StateUnknown, ConsecutiveOK: -1, ConsecutiveFail: -1},
	}
	hostileThresholds := []Thresholds{{Failure: -1, Recovery: -1}, {Failure: 1 << 30, Recovery: 1 << 30}, {Failure: 1000, Recovery: 0}}
	for _, prev := range hostile {
		for _, ok := range []bool{true, false} {
			for _, class := range allClasses {
				for _, th := range hostileThresholds {
					got := Step(prev, ok, class, th)
					switch got.State {
					case model.StateUp, model.StateDown, model.StateUnknown:
					default:
						t.Fatalf("Step(%+v, %v, %q, %+v) = %q, not a monitor state", prev, ok, class, th, got.State)
					}
					if got.State == model.StateDegraded {
						t.Fatalf("Step(%+v, %v, %q, %+v) produced DEGRADED", prev, ok, class, th)
					}
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// 10. no DEGRADED, and the class never changes state
// ---------------------------------------------------------------------------

func TestDEGRADEDIsNeverProduced(t *testing.T) {
	// §5.4.1: "Leaf monitors use only UP, DOWN, and UNKNOWN. A monitor has no
	// redundancy to lose, so DEGRADED is never produced for a monitor."
	for _, st := range append(allStates, model.StateDegraded, model.StateExcluded) {
		for _, ok := range []bool{true, false} {
			for _, class := range allClasses {
				for _, th := range []Thresholds{{}, {Failure: 3, Recovery: 3}, {Failure: 10, Recovery: 10}} {
					if got := Step(MonitorState{State: st}, ok, class, th); got.State == model.StateDegraded {
						t.Fatalf("Step({%q}, %v, %q, %+v) produced DEGRADED", st, ok, class, th)
					}
				}
			}
		}
	}
}

func TestClassDoesNotAffectState(t *testing.T) {
	// §5.4.3: "result_class is stored with the check result... It does not alter
	// state." A DOWN from config_error, timeout and unreachable must be
	// indistinguishable in state (§5.4.6 invariant 3: execution errors produce
	// DOWN), and so must each success class.
	prevStates := append(allStates, model.StateDegraded, model.StateExcluded)
	for _, st := range prevStates {
		for _, ok := range []bool{true, false} {
			for _, th := range []Thresholds{{}, {Failure: 3, Recovery: 5}, {Failure: 10, Recovery: 10}} {
				want := Step(MonitorState{State: st}, ok, allClasses[0], th)
				for _, class := range allClasses {
					got := Step(MonitorState{State: st}, ok, class, th)
					if got != want {
						t.Fatalf("class %q changed the outcome for (%q, ok=%v, %+v): got %+v, want %+v",
							class, st, ok, th, got, want)
					}
				}
			}
		}
	}

	// The three execution-error classes named in the brief are DOWN whenever the
	// verdict is a failure, whatever the state they arrive in.
	for _, class := range []model.ResultClass{model.ResultConfigError, model.ResultTimeout, model.ResultUnreachable} {
		for _, st := range allStates {
			got := Step(MonitorState{State: st}, false, class, Thresholds{Failure: 1, Recovery: 1})
			if got.State != model.StateDown {
				t.Errorf("Step({%q}, ok=false, %q) = %q, want DOWN", st, class, got.State)
			}
		}
	}
}
