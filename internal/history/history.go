package history

import (
	"sort"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// maxIntervals bounds Summary.Intervals for the chart. A window whose
// reconstruction yields more segments than this is bucketed (see bucketize):
// the covered span is partitioned into at most maxIntervals equal-width buckets,
// one per output interval, so the chart stays contiguous. The arithmetic totals
// are unaffected because they are computed before bucketing.
const maxIntervals = 2000

// Window is the half-open-at-the-edges time span a Summary describes. Both
// bounds are inclusive instants; the window duration is To minus From.
type Window struct {
	From time.Time
	To   time.Time
}

// Interval is one state segment clipped to the query window. Its State is the
// state that held over [From, To).
type Interval struct {
	State model.State
	From  time.Time
	To    time.Time
}

// Summary is the result of an availability query. It is total: every field is
// meaningful even when the transition log is empty.
type Summary struct {
	// Availability is available seconds over covered seconds, or nil when no
	// time is covered — an absence of evidence, not 0% or 100% (§8.3).
	Availability *float64
	// CoveredSeconds is the denominator: known non-UNKNOWN time (§8.3.1).
	CoveredSeconds int64
	// Coverage is CoveredSeconds over the window duration, or 0 when the
	// window has no duration.
	Coverage float64
	// MaxObservationGapSeconds is the longest gap between consecutive
	// observations inside the window, or the window duration when fewer than
	// two observations fall inside it.
	MaxObservationGapSeconds int64
	// Observations is the number of observation timestamps inside the window.
	Observations int
	// ConfigGeneration is the highest generation among the in-window rows, or
	// 0 when there are none. The previous transition does not contribute: it
	// belongs to a different, earlier generation's history.
	ConfigGeneration int64
	// Intervals is the clipped, coalesced segments, bounded to maxIntervals. It
	// is either the segments themselves (Downsampled false) or one interval per
	// equal-width bucket (Downsampled true); in both cases the intervals are
	// contiguous and span the covered part of the window only. Uncovered time —
	// the prefix before the first known segment when no prior transition gives
	// the state at the window's From — is intentionally absent: a chart must
	// render it as a gap, never as a state (§8.3), because availability must not
	// imply knowledge between observations.
	Intervals []Interval
	// Downsampled reports whether Intervals is a bucketed reduction of a
	// segment list that exceeded maxIntervals.
	Downsampled bool
	// IntervalBucketSeconds is the width of a bucket when Downsampled, and 0
	// otherwise. Buckets are equal in whole seconds except when the covered span
	// length does not divide evenly: the remainder seconds are distributed
	// deterministically to the earliest buckets, so buckets differ by at most
	// one second and this field holds the LARGEST bucket's width.
	IntervalBucketSeconds int64
}

// FromTransitions builds the availability summary for one resource over w from
// the transition log alone (§8.2).
//
// prev is the last transition strictly before w (nil when none); rows are the
// transitions inside w, in ascending id order; observations are the observation
// timestamps inside w (results.at for monitors; a group's transition timestamps
// for groups — group evaluations are not persisted). The function is pure, never
// panics, and tolerates empty input, a zero-duration window and rows outside the
// window.
func FromTransitions(prev *model.Transition, rows []model.Transition, observations []time.Time, w Window) Summary {
	var s Summary

	for _, r := range rows {
		if r.ConfigGeneration > s.ConfigGeneration {
			s.ConfigGeneration = r.ConfigGeneration
		}
	}

	windowSeconds := durationSeconds(w.From, w.To)

	// Reconstruct the state segments from the log, then make them presentable
	// for the chart. Totals are summed before downsampling.
	segments := coalesce(reconstruct(prev, rows, w))

	var availableSeconds int64
	for _, seg := range segments {
		d := durationSeconds(seg.From, seg.To)
		switch seg.State {
		case model.StateUp, model.StateDegraded:
			s.CoveredSeconds += d
			availableSeconds += d
		case model.StateDown:
			s.CoveredSeconds += d
		}
	}

	if s.CoveredSeconds > 0 {
		a := float64(availableSeconds) / float64(s.CoveredSeconds)
		s.Availability = &a
	}
	if windowSeconds > 0 {
		s.Coverage = float64(s.CoveredSeconds) / float64(windowSeconds)
	}

	s.MaxObservationGapSeconds, s.Observations = observationGap(observations, w, windowSeconds)
	s.Intervals, s.IntervalBucketSeconds, s.Downsampled = presentIntervals(segments, w)
	return s
}

// reconstruct turns the transition log into clipped state segments for w.
//
// The state carried into the window comes from prev; each row closes the open
// segment at its At and opens its ToState there; the last open segment ends at
// w.To. With no prev, nothing is open at w.From, so the first segment begins at
// the first row's At and any earlier time stays uncovered.
func reconstruct(prev *model.Transition, rows []model.Transition, w Window) []Interval {
	var segs []Interval

	openState := model.State("")
	var openStart time.Time
	if prev != nil {
		openState = prev.ToState
		openStart = prev.At
		if openStart.Before(w.From) {
			openStart = w.From
		}
	}

	for _, r := range rows {
		if openState != "" {
			if seg, ok := clip(openState, openStart, r.At, w); ok {
				segs = append(segs, seg)
			}
		}
		openState = r.ToState
		openStart = r.At
	}
	if openState != "" {
		if seg, ok := clip(openState, openStart, w.To, w); ok {
			segs = append(segs, seg)
		}
	}
	return segs
}

// clip bounds one segment to w and reports whether it still has positive
// duration. Zero-length and inverted segments are dropped, never counted as
// negative time.
func clip(state model.State, start, end time.Time, w Window) (Interval, bool) {
	if start.Before(w.From) {
		start = w.From
	}
	if end.After(w.To) {
		end = w.To
	}
	if !end.After(start) {
		return Interval{}, false
	}
	return Interval{State: state, From: start, To: end}, true
}

// coalesce merges adjacent segments that share a state, so a run of same-state
// segments is one Interval.
func coalesce(segs []Interval) []Interval {
	out := make([]Interval, 0, len(segs))
	for _, seg := range segs {
		if n := len(out); n > 0 {
			last := &out[n-1]
			if last.State == seg.State && last.To.Equal(seg.From) {
				last.To = seg.To
				continue
			}
		}
		out = append(out, seg)
	}
	return out
}

// presentIntervals returns the chart-facing intervals for segs, plus the bucket
// width and the downsampled flag. Segments within the cap are returned as they
// are. More than maxIntervals are reduced by bucketize, which preserves the
// covered span's contiguity rather than dropping intervening segments: a dropped
// segment would leave a hole a chart would draw as UNKNOWN even though the state
// there is known.
func presentIntervals(segs []Interval, w Window) ([]Interval, int64, bool) {
	if len(segs) <= maxIntervals {
		return segs, 0, false
	}
	buckets, width := bucketize(segs, w, maxIntervals)
	return buckets, width, true
}

// bucketize reduces segs to at most cap equal-width, contiguous buckets over the
// covered span [segs[0].From, w.To]. It never buckets the whole window: when the
// reconstruction has no prior transition it starts at the first in-window row,
// so the time before that row is unobserved. A bucket beginning at w.From would
// carry a known state into time the probe never observed, which is exactly what
// bucketing must not do. The uncovered prefix is left out; a chart renders it as
// a gap, not as a state (§8.3: availability must not imply knowledge between
// observations).
//
// Because the buckets tile the covered span with no gap and no overlap, the
// returned intervals are contiguous and their total duration equals the covered
// duration of segs: no second within the observed span is dropped, so the chart
// shows no invented UNKNOWN time. Buckets no segment reaches (an internal gap,
// which reconstruction does not produce) are omitted rather than guessed.
//
// Bucket boundaries are computed in whole seconds from the covered span's start.
// When that span does not divide evenly by the bucket count the remainder is
// handed, one second each, to the earliest buckets, so the buckets differ by at
// most one second and the partition is exact (no rounding loss). The returned
// width is the largest bucket's width; the smallest is that minus one when there
// is a remainder.
//
// Each bucket takes the state with the greatest duration inside it. On an exact
// tie the worst state wins, in the order DOWN > UNKNOWN > DEGRADED > UP: with
// equal evidence for a bucket, understating availability is the conservative
// report.
func bucketize(segs []Interval, w Window, cap int) ([]Interval, int64) {
	if cap < 1 || len(segs) == 0 {
		// Degenerate input: nothing sensible to bucket. Return the segments
		// unchanged so callers still get a contiguous, truthful sequence.
		return segs, 0
	}
	start := segs[0].From
	span := durationSeconds(start, w.To)
	if span < 1 {
		return segs, 0
	}
	buckets := int64(cap)
	if span < buckets {
		// A span shorter than the bucket cap cannot hold more buckets than it
		// has seconds; one-second buckets keep every bucket non-empty-able.
		buckets = span
	}
	base := span / buckets
	remainder := span % buckets
	// boundary returns the offset, in whole seconds from start, of bucket j's
	// low edge. boundary(0) == 0 and boundary(buckets) == span.
	boundary := func(j int64) int64 { return j*base + min(j, remainder) }

	// acc[j][rank] is the seconds of state rank held by bucket j.
	acc := make([][4]int64, buckets)
	for _, seg := range segs {
		a := int64(seg.From.Sub(start) / time.Second)
		b := int64(seg.To.Sub(start) / time.Second)
		if a < 0 {
			a = 0
		}
		if b > span {
			b = span
		}
		if b <= a {
			continue
		}
		rank := stateRank(seg.State)
		first := sort.Search(int(buckets), func(j int) bool { return boundary(int64(j)+1) > a })
		for j := int64(first); j < buckets && boundary(j) < b; j++ {
			lo := max(boundary(j), a)
			hi := min(boundary(j+1), b)
			if hi > lo {
				acc[j][rank] += hi - lo
			}
		}
	}

	out := make([]Interval, 0, buckets)
	for j := int64(0); j < buckets; j++ {
		best := -1
		var bestDur int64
		// Scan from the worst rank down so a tie keeps the worst state.
		for rank := len(acc[j]) - 1; rank >= 0; rank-- {
			if acc[j][rank] > bestDur {
				bestDur = acc[j][rank]
				best = rank
			}
		}
		if best < 0 {
			continue // no segment touches this bucket
		}
		out = append(out, Interval{
			State: rankState(best),
			From:  start.Add(time.Duration(boundary(j)) * time.Second),
			To:    start.Add(time.Duration(boundary(j+1)) * time.Second),
		})
	}
	largest := (span + buckets - 1) / buckets
	return out, largest
}

// stateRank orders the four states by the tie-break severity used by bucketize:
// higher is worse, and DOWN > UNKNOWN > DEGRADED > UP. Any unexpected state is
// treated as UNKNOWN, which is neither a silent UP nor a silent DOWN.
func stateRank(s model.State) int {
	switch s {
	case model.StateDown:
		return 3
	case model.StateUnknown:
		return 2
	case model.StateDegraded:
		return 1
	case model.StateUp:
		return 0
	default:
		return 2
	}
}

// rankState is stateRank's inverse for the four known states.
func rankState(rank int) model.State {
	switch rank {
	case 3:
		return model.StateDown
	case 2:
		return model.StateUnknown
	case 1:
		return model.StateDegraded
	default:
		return model.StateUp
	}
}

// observationGap returns the largest gap between consecutive in-window
// observations and the count of them. With fewer than two it returns the window
// duration, the honest bound on undetectable outages (§8.3.1).
func observationGap(observations []time.Time, w Window, windowSeconds int64) (int64, int) {
	in := make([]time.Time, 0, len(observations))
	for _, t := range observations {
		if t.Before(w.From) || t.After(w.To) {
			continue
		}
		in = append(in, t)
	}
	if len(in) < 2 {
		return windowSeconds, len(in)
	}
	sort.Slice(in, func(i, j int) bool { return in[i].Before(in[j]) })
	var maxGap int64
	for i := 1; i < len(in); i++ {
		if g := durationSeconds(in[i-1], in[i]); g > maxGap {
			maxGap = g
		}
	}
	return maxGap, len(in)
}

// durationSeconds is the whole-second span between two instants, never negative.
// Stored timestamps have second precision, so this is exact for persisted data.
func durationSeconds(from, to time.Time) int64 {
	d := to.Sub(from)
	if d <= 0 {
		return 0
	}
	return int64(d / time.Second)
}
