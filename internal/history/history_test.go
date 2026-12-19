// Unit tests for availability computation.
//
// Every expectation here is a transcription of docs/development/spec.md §8.1–§8.3.1 and of
// the Phase 3 contract in agent/2026-10-18_mvp-build/phase3_action-plan.md. They
// were written to falsify, not to restate the implementation: each case names
// the rule it pins and would fail if the reconstruction, the UNKNOWN exclusion,
// the denominator or the gap bound were wrong.
package history

import (
	"math"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// base is an arbitrary UTC instant; tests express times as whole-second offsets
// from it, matching the second precision the store persists.
var base = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// at returns base plus n seconds.
func at(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }

func closeEnough(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// checkWellFormed asserts the invariants every Summary must hold regardless of
// input: the interval bound, clipping to the window, positive durations and time
// order.
func checkWellFormed(t *testing.T, s Summary, w Window) {
	t.Helper()
	if len(s.Intervals) > maxIntervals {
		t.Fatalf("intervals = %d, want <= %d", len(s.Intervals), maxIntervals)
	}
	var lastTo time.Time
	haveLast := false
	for i, iv := range s.Intervals {
		if !iv.To.After(iv.From) {
			t.Fatalf("interval %d has non-positive duration: %+v", i, iv)
		}
		if iv.From.Before(w.From) || iv.To.After(w.To) {
			t.Fatalf("interval %d outside window: %+v", i, iv)
		}
		if haveLast && iv.From.Before(lastTo) {
			t.Fatalf("interval %d out of order: %+v", i, iv)
		}
		lastTo, haveLast = iv.To, true
	}
}

// ---------------------------------------------------------------------------
// basic reconstruction
// ---------------------------------------------------------------------------

func TestFromTransitionsBasic(t *testing.T) {
	t0, t1, t2, t3 := at(0), at(10), at(20), at(30)
	prev := &model.Transition{ToState: model.StateDown, At: t0, ConfigGeneration: 99}
	rows := []model.Transition{
		{FromState: model.StateDown, ToState: model.StateUp, At: t1, ConfigGeneration: 3},
		{FromState: model.StateUp, ToState: model.StateDown, At: t2, ConfigGeneration: 7},
	}
	obs := []time.Time{t1, t2}
	w := Window{From: t0, To: t3}

	got := FromTransitions(prev, rows, obs, w)

	if got.Availability == nil {
		t.Fatal("Availability = nil, want 10/30")
	}
	if !closeEnough(*got.Availability, 10.0/30.0) {
		t.Errorf("Availability = %v, want %v", *got.Availability, 10.0/30.0)
	}
	if got.CoveredSeconds != 30 {
		t.Errorf("CoveredSeconds = %d, want 30", got.CoveredSeconds)
	}
	if !closeEnough(got.Coverage, 1.0) {
		t.Errorf("Coverage = %v, want 1.0", got.Coverage)
	}
	if got.MaxObservationGapSeconds != 10 {
		t.Errorf("MaxObservationGapSeconds = %d, want 10", got.MaxObservationGapSeconds)
	}
	if got.Observations != 2 {
		t.Errorf("Observations = %d, want 2", got.Observations)
	}
	if got.ConfigGeneration != 7 {
		t.Errorf("ConfigGeneration = %d, want 7 (highest among rows; prev does not count)", got.ConfigGeneration)
	}
	want := []Interval{
		{State: model.StateDown, From: t0, To: t1},
		{State: model.StateUp, From: t1, To: t2},
		{State: model.StateDown, From: t2, To: t3},
	}
	if !reflect.DeepEqual(got.Intervals, want) {
		t.Errorf("Intervals = %+v, want %+v", got.Intervals, want)
	}
	checkWellFormed(t, got, w)
}

func TestUnknownExcludedFromBothSides(t *testing.T) {
	t0, t1, t2, t3 := at(0), at(10), at(20), at(30)
	prev := &model.Transition{ToState: model.StateUp, At: t0}
	rows := []model.Transition{
		{FromState: model.StateUp, ToState: model.StateUnknown, At: t1},
		{FromState: model.StateUnknown, ToState: model.StateUp, At: t2},
	}
	w := Window{From: t0, To: t3}

	got := FromTransitions(prev, rows, nil, w)

	// UNKNOWN is excluded from numerator AND denominator: the ratio is computed
	// on the 20s of known-up time only, and reports 100%, while coverage drops.
	if got.CoveredSeconds != 20 {
		t.Errorf("CoveredSeconds = %d, want 20 (UNKNOWN excluded)", got.CoveredSeconds)
	}
	if got.Availability == nil || !closeEnough(*got.Availability, 1.0) {
		t.Errorf("Availability = %v, want 1.0", got.Availability)
	}
	if !closeEnough(got.Coverage, 20.0/30.0) {
		t.Errorf("Coverage = %v, want %v", got.Coverage, 20.0/30.0)
	}
	if got.MaxObservationGapSeconds != 30 {
		t.Errorf("MaxObservationGapSeconds = %d, want 30 (window duration, <2 observations)", got.MaxObservationGapSeconds)
	}
	want := []Interval{
		{State: model.StateUp, From: t0, To: t1},
		{State: model.StateUnknown, From: t1, To: t2},
		{State: model.StateUp, From: t2, To: t3},
	}
	if !reflect.DeepEqual(got.Intervals, want) {
		t.Errorf("Intervals = %+v, want %+v", got.Intervals, want)
	}
	checkWellFormed(t, got, w)
}

// TestPrunedIntervalsNoInventedPriorSegment pins the pruned-interval
// equivalence: with no prev and a first row whose FromState is set, the state
// before that row is unknown to us, so the query must not invent a prior
// segment. It starts at the row's At and leaves the earlier time uncovered.
func TestPrunedIntervalsNoInventedPriorSegment(t *testing.T) {
	t0, t1, t2, t3 := at(0), at(10), at(20), at(30)
	rows := []model.Transition{
		{FromState: model.StateDown, ToState: model.StateUp, At: t1}, // FromState set, no prev
		{FromState: model.StateUp, ToState: model.StateDown, At: t2},
	}
	w := Window{From: t0, To: t3}

	got := FromTransitions(nil, rows, nil, w)

	if len(got.Intervals) == 0 || !got.Intervals[0].From.Equal(t1) {
		t.Fatalf("first interval = %+v, want it to start at t1 (no invented prior segment)", got.Intervals)
	}
	if got.CoveredSeconds != 20 {
		t.Errorf("CoveredSeconds = %d, want 20 (t0..t1 uncovered)", got.CoveredSeconds)
	}
	if !closeEnough(got.Coverage, 20.0/30.0) {
		t.Errorf("Coverage = %v, want %v", got.Coverage, 20.0/30.0)
	}
	// "birth" row: FromState empty, ToState begins at its own At.
	birth := []model.Transition{{FromState: "", ToState: model.StateUp, At: t1}}
	gotBirth := FromTransitions(nil, birth, nil, w)
	if len(gotBirth.Intervals) != 1 || !gotBirth.Intervals[0].From.Equal(t1) {
		t.Fatalf("birth row intervals = %+v, want single segment from t1", gotBirth.Intervals)
	}
	if gotBirth.CoveredSeconds != 20 {
		t.Errorf("birth CoveredSeconds = %d, want 20", gotBirth.CoveredSeconds)
	}
	checkWellFormed(t, got, w)
}

// TestUncoveredPrefixIntervalsStartAtFirstRow pins the covered-span rule end to
// end: with no prior transition the state before the first in-window row is
// unknown, so Intervals must not begin at the window's From. The first interval
// starts at that row's At, the set is contiguous through To, and nothing covers
// the uncovered prefix — while coverage still counts it as uncovered.
func TestUncoveredPrefixIntervalsStartAtFirstRow(t *testing.T) {
	t0, t1, t2 := at(0), at(10), at(20)
	rows := []model.Transition{
		{FromState: model.StateDown, ToState: model.StateUp, At: t1}, // no prev
		{FromState: model.StateUp, ToState: model.StateDown, At: t2},
	}
	w := Window{From: t0, To: at(30)}

	got := FromTransitions(nil, rows, nil, w)

	if len(got.Intervals) == 0 {
		t.Fatalf("Intervals = %+v, want a covered span from t1", got.Intervals)
	}
	if !got.Intervals[0].From.Equal(t1) {
		t.Errorf("intervals[0].From = %v, want %v (first row's At, NOT the window From)", got.Intervals[0].From, t1)
	}
	last := got.Intervals[len(got.Intervals)-1]
	if !last.To.Equal(w.To) {
		t.Errorf("last interval To = %v, want %v", last.To, w.To)
	}
	var prevTo time.Time
	for i, iv := range got.Intervals {
		if iv.From.Before(t1) {
			t.Fatalf("interval %d = %+v covers the uncovered prefix [t0, t1)", i, iv)
		}
		if i > 0 && !iv.From.Equal(prevTo) {
			t.Fatalf("interval %d From = %v, want previous To %v", i, iv.From, prevTo)
		}
		prevTo = iv.To
	}
	// Coverage, availability and the denominator are computed over the window,
	// exactly as before: the prefix is uncovered time, not lost time.
	if got.CoveredSeconds != 20 {
		t.Errorf("CoveredSeconds = %d, want 20 (t0..t1 uncovered)", got.CoveredSeconds)
	}
	if got.Availability == nil || !closeEnough(*got.Availability, 0.5) {
		t.Errorf("Availability = %v, want 0.5 (10s up of 20s covered)", got.Availability)
	}
	if !closeEnough(got.Coverage, 20.0/30.0) {
		t.Errorf("Coverage = %v, want %v", got.Coverage, 20.0/30.0)
	}
	checkWellFormed(t, got, w)
}

// TestZeroLengthSegment pins the second-precision-at rule: two rows sharing an
// At produce a zero-length segment that is dropped, never a negative or NaN
// duration.
func TestZeroLengthSegment(t *testing.T) {
	t0, t1, t2 := at(0), at(10), at(20)
	prev := &model.Transition{ToState: model.StateUp, At: t0}
	rows := []model.Transition{
		{FromState: model.StateUp, ToState: model.StateDown, At: t1},
		{FromState: model.StateDown, ToState: model.StateUp, At: t1}, // same instant
	}
	w := Window{From: t0, To: t2}

	got := FromTransitions(prev, rows, nil, w)

	if got.Availability == nil || math.IsNaN(*got.Availability) {
		t.Fatalf("Availability = %v, want a finite 1.0", got.Availability)
	}
	if !closeEnough(*got.Availability, 1.0) {
		t.Errorf("Availability = %v, want 1.0", *got.Availability)
	}
	if got.CoveredSeconds != 20 {
		t.Errorf("CoveredSeconds = %d, want 20", got.CoveredSeconds)
	}
	want := []Interval{{State: model.StateUp, From: t0, To: t2}} // zero-length DOWN dropped, UP coalesced
	if !reflect.DeepEqual(got.Intervals, want) {
		t.Errorf("Intervals = %+v, want %+v", got.Intervals, want)
	}
	checkWellFormed(t, got, w)
}

// ---------------------------------------------------------------------------
// observations
// ---------------------------------------------------------------------------

func TestObservationGap(t *testing.T) {
	w := Window{From: at(0), To: at(60)} // 60s window
	tests := []struct {
		name    string
		obs     []time.Time
		wantGap int64
		wantObs int
	}{
		{"none -> window duration", nil, 60, 0},
		{"one -> window duration", []time.Time{at(10)}, 60, 1},
		{"boundary count", []time.Time{at(0), at(60)}, 60, 2},
		{"three -> largest gap", []time.Time{at(0), at(10), at(35)}, 25, 3},
		{"outside ignored", []time.Time{at(-5), at(70)}, 60, 0},
		{"outside ignored with inside", []time.Time{at(-5), at(0), at(10), at(35), at(70)}, 25, 3},
		{"unsorted tolerated", []time.Time{at(35), at(0), at(10)}, 25, 3},
		{"duplicates tolerated", []time.Time{at(0), at(0), at(10)}, 10, 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := FromTransitions(nil, nil, tc.obs, w)
			if got.MaxObservationGapSeconds != tc.wantGap {
				t.Errorf("MaxObservationGapSeconds = %d, want %d", got.MaxObservationGapSeconds, tc.wantGap)
			}
			if got.Observations != tc.wantObs {
				t.Errorf("Observations = %d, want %d", got.Observations, tc.wantObs)
			}
		})
	}
}

// TestObservationGapHasNoLeadingEdgeGap pins that the gap is measured between
// consecutive observations only: the stretch from the window's start to the
// first observation is not a gap, because there was no earlier observation whose
// silence it could describe. A naive "gap from window start" would report 40s
// here instead of the true 10s.
func TestObservationGapHasNoLeadingEdgeGap(t *testing.T) {
	w := Window{From: at(0), To: at(60)}
	obs := []time.Time{at(40), at(50)}

	got := FromTransitions(nil, nil, obs, w)

	if got.MaxObservationGapSeconds != 10 {
		t.Errorf("MaxObservationGapSeconds = %d, want 10 (between the two observations, not from window start)", got.MaxObservationGapSeconds)
	}
	if got.Observations != 2 {
		t.Errorf("Observations = %d, want 2", got.Observations)
	}
}

// TestObservationGapKeepsEveryInterveningObservation is a continuity assertion
// for the gap: the middle observation must count, so the largest gap is 20s. An
// implementation that dropped an intervening observation (or computed only the
// first-to-last span) would report 40s.
func TestObservationGapKeepsEveryInterveningObservation(t *testing.T) {
	w := Window{From: at(0), To: at(60)}
	obs := []time.Time{at(10), at(30), at(50)}

	got := FromTransitions(nil, nil, obs, w)

	if got.MaxObservationGapSeconds != 20 {
		t.Errorf("MaxObservationGapSeconds = %d, want 20 (no intervening observation dropped)", got.MaxObservationGapSeconds)
	}
	if got.Observations != 3 {
		t.Errorf("Observations = %d, want 3", got.Observations)
	}
}

// ---------------------------------------------------------------------------
// coalescing and bounding
// ---------------------------------------------------------------------------

func TestCoalesceAdjacentSameState(t *testing.T) {
	t0, t1, t2, t3 := at(0), at(10), at(20), at(30)
	prev := &model.Transition{ToState: model.StateUp, At: t0}
	// A self-transition (UP -> UP) must not split the run.
	rows := []model.Transition{{FromState: model.StateUp, ToState: model.StateUp, At: t1}}
	got := FromTransitions(prev, rows, nil, Window{From: t0, To: t2})
	want := []Interval{{State: model.StateUp, From: t0, To: t2}}
	if !reflect.DeepEqual(got.Intervals, want) {
		t.Fatalf("Intervals = %+v, want coalesced %+v", got.Intervals, want)
	}

	// A same state that is NOT adjacent must stay separate.
	rows2 := []model.Transition{
		{FromState: model.StateUp, ToState: model.StateDown, At: t1},
		{FromState: model.StateDown, ToState: model.StateUp, At: t2},
	}
	got2 := FromTransitions(prev, rows2, nil, Window{From: t0, To: t3})
	if len(got2.Intervals) != 3 {
		t.Errorf("Intervals = %+v, want 3 (UP,DOWN,UP not adjacent)", got2.Intervals)
	}
}

func TestIntervalBoundSpansWindow(t *testing.T) {
	const n = 2499 // 2500 alternating segments, above the 2000 cap
	prev := &model.Transition{ToState: model.StateDown, At: at(0)}
	rows := make([]model.Transition, 0, n)
	for i := 0; i < n; i++ {
		st := model.StateUp
		if i%2 == 1 {
			st = model.StateDown
		}
		rows = append(rows, model.Transition{ToState: st, At: at(i + 1)})
	}
	w := Window{From: at(0), To: at(n + 1)}

	got := FromTransitions(prev, rows, nil, w)

	if len(got.Intervals) > maxIntervals {
		t.Fatalf("Intervals = %d, want <= %d", len(got.Intervals), maxIntervals)
	}
	if len(got.Intervals) < 2 {
		t.Fatalf("Intervals = %d, want a downsampled set", len(got.Intervals))
	}
	// The covered span here is the whole window: a prev transition fixes the
	// state at w.From. The bucketed intervals must therefore start at w.From and
	// end at w.To, and tile the covered span exactly.
	coveredStart := w.From
	coveredSpan := durationSeconds(coveredStart, w.To)
	first, last := got.Intervals[0], got.Intervals[len(got.Intervals)-1]
	if !first.From.Equal(coveredStart) {
		t.Errorf("first interval From = %v, want covered start %v", first.From, coveredStart)
	}
	if !last.To.Equal(w.To) {
		t.Errorf("last interval To = %v, want %v", last.To, w.To)
	}
	if !got.Downsampled {
		t.Error("Downsampled = false, want true for > maxIntervals segments")
	}
	if got.IntervalBucketSeconds <= 0 {
		t.Errorf("IntervalBucketSeconds = %d, want > 0", got.IntervalBucketSeconds)
	}
	// The window is 2500s paired with 2000 buckets: 1500 one-second buckets
	// remainder 500 two-second buckets, so the largest bucket is 2s.
	if got.IntervalBucketSeconds != 2 {
		t.Errorf("IntervalBucketSeconds = %d, want 2 (largest of 2000 buckets over 2500s)", got.IntervalBucketSeconds)
	}
	// Bucketing preserves the partition: the intervals tile the covered span.
	var total int64
	for i, iv := range got.Intervals {
		total += durationSeconds(iv.From, iv.To)
		if iv.From.Before(coveredStart) {
			t.Fatalf("interval %d From = %v, before covered start %v", i, iv.From, coveredStart)
		}
		// Contiguity: a dropped intervening segment would leave iv.From later
		// than the previous bucket's To.
		if i > 0 && !iv.From.Equal(got.Intervals[i-1].To) {
			t.Fatalf("interval %d From = %v, want previous To %v (dropped segment)",
				i, iv.From, got.Intervals[i-1].To)
		}
	}
	if total != coveredSpan {
		t.Errorf("sum of interval durations = %d, want %d (no time dropped)", total, coveredSpan)
	}
	// Totals are computed before downsampling and must be unaffected.
	if got.CoveredSeconds != int64(n+1) {
		t.Errorf("CoveredSeconds = %d, want %d", got.CoveredSeconds, n+1)
	}
	checkWellFormed(t, got, w)

	// Determinism: the same input yields the same reduction.
	again := FromTransitions(prev, rows, nil, w)
	if !reflect.DeepEqual(got.Intervals, again.Intervals) {
		t.Error("bucketing is not deterministic")
	}
}

// TestBucketingUncoveredPrefixPartitionsCoveredSpan pins the defect fix for the
// >cap path: when the reconstruction does not start at the window's From, the
// buckets partition the covered span [firstSegment.From, To] exactly. No bucket
// starts at From (that would extend a known state into unobserved time), none
// covers the uncovered prefix, and the buckets stay contiguous through To with no
// second of covered time dropped. Coverage still counts the prefix as uncovered.
func TestBucketingUncoveredPrefixPartitionsCoveredSpan(t *testing.T) {
	const n = 2499 // alternating segments, above the 2000 cap
	const prefixEnd = 101
	rows := make([]model.Transition, 0, n)
	for i := 0; i < n; i++ {
		st := model.StateUp
		if i%2 == 1 {
			st = model.StateDown
		}
		rows = append(rows, model.Transition{ToState: st, At: at(prefixEnd + i)})
	}
	// No prev: the state before the first row is unknown, so [0, prefixEnd) is
	// uncovered. The final segment always runs to w.To.
	w := Window{From: at(0), To: at(prefixEnd + n)}
	coveredStart := at(prefixEnd)
	coveredSpan := durationSeconds(coveredStart, w.To)

	got := FromTransitions(nil, rows, nil, w)

	if !got.Downsampled {
		t.Fatal("Downsampled = false, want true for > maxIntervals segments")
	}
	if len(got.Intervals) > maxIntervals {
		t.Fatalf("Intervals = %d, want <= %d", len(got.Intervals), maxIntervals)
	}
	first, last := got.Intervals[0], got.Intervals[len(got.Intervals)-1]
	if !first.From.Equal(coveredStart) {
		t.Errorf("first interval From = %v, want covered start (first row At) %v", first.From, coveredStart)
	}
	if first.From.Equal(w.From) {
		t.Errorf("first interval From = %v, want NOT the window From %v (no invented observation)", first.From, w.From)
	}
	if !last.To.Equal(w.To) {
		t.Errorf("last interval To = %v, want %v", last.To, w.To)
	}
	var total int64
	for i, iv := range got.Intervals {
		total += durationSeconds(iv.From, iv.To)
		if iv.From.Before(coveredStart) {
			t.Fatalf("interval %d = %+v covers the uncovered prefix", i, iv)
		}
		if i > 0 && !iv.From.Equal(got.Intervals[i-1].To) {
			t.Fatalf("interval %d From = %v, want previous To %v (dropped segment)",
				i, iv.From, got.Intervals[i-1].To)
		}
	}
	if total != coveredSpan {
		t.Errorf("sum of interval durations = %d, want covered span %d", total, coveredSpan)
	}
	// Arithmetic totals are over the window and unaffected by bucketing.
	if got.CoveredSeconds != coveredSpan {
		t.Errorf("CoveredSeconds = %d, want %d", got.CoveredSeconds, coveredSpan)
	}
	if !closeEnough(got.Coverage, float64(coveredSpan)/float64(prefixEnd+n)) {
		t.Errorf("Coverage = %v, want %v", got.Coverage, float64(coveredSpan)/float64(prefixEnd+n))
	}
	if got.IntervalBucketSeconds <= 0 {
		t.Errorf("IntervalBucketSeconds = %d, want > 0", got.IntervalBucketSeconds)
	}
	checkWellFormed(t, got, w)
}

// TestBucketingKeepsMidSpanUnknown pins that a known UNKNOWN segment inside the
// covered span survives bucketing: it is a state, not a gap, so it must still be
// reported. The worst-state tie rule is unchanged.
func TestBucketingKeepsMidSpanUnknown(t *testing.T) {
	w := Window{From: at(0), To: at(6)}
	segs := []Interval{
		{State: model.StateUp, From: at(0), To: at(2)},
		{State: model.StateUnknown, From: at(2), To: at(4)},
		{State: model.StateUp, From: at(4), To: at(6)},
	}

	got, _ := bucketize(segs, w, 3)

	want := []Interval{
		{State: model.StateUp, From: at(0), To: at(2)},
		{State: model.StateUnknown, From: at(2), To: at(4)},
		{State: model.StateUp, From: at(4), To: at(6)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buckets = %+v, want %+v (UNKNOWN preserved)", got, want)
	}
}

// TestBucketingPartitionsWindowExactly pins the no-rounding-loss rule: with a
// window length that does not divide evenly by the bucket count, the buckets
// still tile [From, To] exactly and contiguously, and the reported bucket width
// is the largest bucket's.
func TestBucketingPartitionsWindowExactly(t *testing.T) {
	w := Window{From: at(0), To: at(5)}
	// Six segments to force the tiny cap used here; only the bucket shape is
	// under test.
	segs := []Interval{
		{State: model.StateUp, From: at(0), To: at(1)},
		{State: model.StateDown, From: at(1), To: at(2)},
		{State: model.StateUp, From: at(2), To: at(3)},
		{State: model.StateDown, From: at(3), To: at(4)},
		{State: model.StateUp, From: at(4), To: at(5)},
	}

	got, width := bucketize(segs, w, 2)

	// Two buckets over 5s: [0,3) and [3,5); the first takes the extra second.
	// Bucket 0 holds UP 2s vs DOWN 1s; bucket 1 is an even DOWN/UP tie, which
	// the rule resolves to DOWN.
	want := []Interval{
		{State: model.StateUp, From: at(0), To: at(3)},
		{State: model.StateDown, From: at(3), To: at(5)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buckets = %+v, want %+v", got, want)
	}
	if width != 3 {
		t.Errorf("width = %d, want 3 (largest bucket)", width)
	}
	var total int64
	for _, iv := range got {
		total += durationSeconds(iv.From, iv.To)
	}
	if total != 5 {
		t.Errorf("total = %d, want 5", total)
	}
}

// TestBucketingTieGoesToWorstState pins the documented tie rule: a bucket split
// evenly between two states reports the worse one, DOWN > UNKNOWN > DEGRADED >
// UP, so equal evidence never flatters availability.
func TestBucketingTieGoesToWorstState(t *testing.T) {
	w := Window{From: at(0), To: at(4)}
	// Each pair of segments fills one two-second bucket exactly half and half.
	segs := []Interval{
		{State: model.StateUp, From: at(0), To: at(1)},
		{State: model.StateDown, From: at(1), To: at(2)}, // bucket 0: UP 1s vs DOWN 1s
		{State: model.StateDegraded, From: at(2), To: at(3)},
		{State: model.StateUnknown, From: at(3), To: at(4)}, // bucket 1: DEGRADED vs UNKNOWN
	}

	got, _ := bucketize(segs, w, 2)

	want := []Interval{
		{State: model.StateDown, From: at(0), To: at(2)},
		{State: model.StateUnknown, From: at(2), To: at(4)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buckets = %+v, want %+v (tie -> worst state)", got, want)
	}
}

// TestBucketingFullBucketStateIsReported pins that a state occupying a whole
// bucket is reported as itself: bucketing must not invent a different state or
// smear a neighbour into the bucket.
func TestBucketingFullBucketStateIsReported(t *testing.T) {
	w := Window{From: at(0), To: at(4)}
	segs := []Interval{
		{State: model.StateUp, From: at(0), To: at(2)},   // fills bucket 0
		{State: model.StateDown, From: at(2), To: at(3)}, // bucket 1: DOWN 1s
		{State: model.StateUp, From: at(3), To: at(4)},   // bucket 1: UP 1s -> tie -> DOWN
	}

	got, _ := bucketize(segs, w, 2)

	want := []Interval{
		{State: model.StateUp, From: at(0), To: at(2)},
		{State: model.StateDown, From: at(2), To: at(4)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buckets = %+v, want %+v", got, want)
	}
}

// TestNoBucketingAtOrBelowCap pins that the interval list is untouched when it
// already fits: no spurious flag, no bucket width, and the segments verbatim.
func TestNoBucketingAtOrBelowCap(t *testing.T) {
	w := Window{From: at(0), To: at(3)}
	prev := &model.Transition{ToState: model.StateUp, At: at(0)}
	rows := []model.Transition{
		{ToState: model.StateDown, At: at(1)},
		{ToState: model.StateUp, At: at(2)},
	}
	got := FromTransitions(prev, rows, nil, w)
	if got.Downsampled {
		t.Error("Downsampled = true below the cap")
	}
	if got.IntervalBucketSeconds != 0 {
		t.Errorf("IntervalBucketSeconds = %d, want 0 below the cap", got.IntervalBucketSeconds)
	}
	want := []Interval{
		{State: model.StateUp, From: at(0), To: at(1)},
		{State: model.StateDown, From: at(1), To: at(2)},
		{State: model.StateUp, From: at(2), To: at(3)},
	}
	if !reflect.DeepEqual(got.Intervals, want) {
		t.Errorf("Intervals = %+v, want unchanged %+v", got.Intervals, want)
	}
}

// ---------------------------------------------------------------------------
// totality
// ---------------------------------------------------------------------------

func TestEmptyAndZeroWindow(t *testing.T) {
	zero := Window{From: at(5), To: at(5)}
	got := FromTransitions(nil, nil, nil, zero)
	if got.Availability != nil {
		t.Errorf("Availability = %v, want nil", got.Availability)
	}
	if got.Coverage != 0 {
		t.Errorf("Coverage = %v, want 0", got.Coverage)
	}
	if got.CoveredSeconds != 0 {
		t.Errorf("CoveredSeconds = %d, want 0", got.CoveredSeconds)
	}
	if got.MaxObservationGapSeconds != 0 {
		t.Errorf("MaxObservationGapSeconds = %d, want 0", got.MaxObservationGapSeconds)
	}
	if len(got.Intervals) != 0 {
		t.Errorf("Intervals = %+v, want none", got.Intervals)
	}

	w := Window{From: at(0), To: at(30)}
	empty := FromTransitions(nil, nil, nil, w)
	if empty.Availability != nil {
		t.Errorf("Availability = %v, want nil (no evidence)", empty.Availability)
	}
	if empty.Coverage != 0 {
		t.Errorf("Coverage = %v, want 0", empty.Coverage)
	}
	if empty.MaxObservationGapSeconds != 30 {
		t.Errorf("MaxObservationGapSeconds = %d, want 30", empty.MaxObservationGapSeconds)
	}

	// Inverted window is not a panic and reports nothing.
	inverted := FromTransitions(nil, nil, nil, Window{From: at(30), To: at(0)})
	if inverted.Coverage != 0 || inverted.Availability != nil {
		t.Errorf("inverted window = %+v, want no coverage", inverted)
	}
}

func TestRowsOutsideWindowDoNotPanic(t *testing.T) {
	w := Window{From: at(0), To: at(30)}
	rows := []model.Transition{
		{ToState: model.StateUp, At: at(-10)},
		{ToState: model.StateDown, At: at(40)},
	}
	got := FromTransitions(nil, rows, []time.Time{at(-100), at(100)}, w)
	checkWellFormed(t, got, w)
}

func TestConfigGeneration(t *testing.T) {
	prev := &model.Transition{ToState: model.StateUp, At: at(0), ConfigGeneration: 99}
	rows := []model.Transition{
		{ToState: model.StateDown, At: at(10), ConfigGeneration: 4},
		{ToState: model.StateUp, At: at(20), ConfigGeneration: 2},
	}
	got := FromTransitions(prev, rows, nil, Window{From: at(0), To: at(30)})
	if got.ConfigGeneration != 4 {
		t.Errorf("ConfigGeneration = %d, want 4", got.ConfigGeneration)
	}
	none := FromTransitions(prev, nil, nil, Window{From: at(0), To: at(30)})
	if none.ConfigGeneration != 0 {
		t.Errorf("ConfigGeneration = %d, want 0 with no rows", none.ConfigGeneration)
	}
}

// ---------------------------------------------------------------------------
// property test
// ---------------------------------------------------------------------------

// TestPropertyReconstructionPartitionsWindow is a fuzz-ish property test: for
// random transition sequences with a known prior state, the reconstructed
// intervals must partition the window exactly (covered + unknown == window), so
// no second is invented or lost.
func TestPropertyReconstructionPartitionsWindow(t *testing.T) {
	rng := rand.New(rand.NewSource(20261019))
	states := []model.State{model.StateUp, model.StateDown, model.StateUnknown, model.StateDegraded}

	for iter := 0; iter < 500; iter++ {
		windowLen := 10 + rng.Intn(300)
		w := Window{From: at(0), To: at(windowLen)}
		prev := &model.Transition{
			ToState: states[rng.Intn(len(states))],
			At:      at(-1 - rng.Intn(50)),
		}

		var rows []model.Transition
		for cur := 0; cur < windowLen; {
			cur += 1 + rng.Intn(10)
			if cur > windowLen {
				break
			}
			rows = append(rows, model.Transition{
				FromState:        states[rng.Intn(len(states))],
				ToState:          states[rng.Intn(len(states))],
				At:               at(cur),
				ConfigGeneration: int64(rng.Intn(5)),
			})
		}

		got := FromTransitions(prev, rows, nil, w)

		var total, covered, unknown int64
		for _, iv := range got.Intervals {
			d := int64(iv.To.Sub(iv.From) / time.Second)
			total += d
			switch iv.State {
			case model.StateUp, model.StateDegraded, model.StateDown:
				covered += d
			default:
				unknown += d
			}
		}
		if total != int64(windowLen) {
			t.Fatalf("iter %d: sum of interval durations = %d, want %d", iter, total, windowLen)
		}
		if covered+unknown != int64(windowLen) {
			t.Fatalf("iter %d: covered+unknown = %d, want %d", iter, covered+unknown, windowLen)
		}
		if got.CoveredSeconds != covered {
			t.Fatalf("iter %d: CoveredSeconds = %d, want %d", iter, got.CoveredSeconds, covered)
		}
		if !closeEnough(got.Coverage, float64(covered)/float64(windowLen)) {
			t.Fatalf("iter %d: Coverage = %v, want %v", iter, got.Coverage, float64(covered)/float64(windowLen))
		}
		checkWellFormed(t, got, w)
	}
}
