// Package rollup computes warm availability buckets from the durable history
// (D-RUP, §8.2).
//
// It is pure: it has no clock, no database and no knowledge of the store. The
// caller supplies the resource's transitions and observation timestamps and maps
// the resulting buckets onto store.Rollup rows. The segment arithmetic follows
// internal/history exactly, so a rollup and an availability query disagree only
// if one of them was given different evidence — not because they count
// differently (§8.3).
package rollup

import (
	"sort"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// Bucket is one closed warm-history bucket: the availability seconds and
// observation evidence for [Start, Start+bucket) (D-RUP).
//
// Up counts UP and DEGRADED time — DEGRADED is available (§8.3). Down counts
// DOWN time. Unknown counts UNKNOWN and uncovered time: UNKNOWN is excluded from
// both up and down, so it gets its own column rather than being silently counted
// as either (§8.3). MaxGap is the longest gap between consecutive observations
// inside the bucket, or the bucket width when fewer than two fall inside it
// (§8.3.1). Observations is the number of observation instants inside it.
//
// FirstObservationAt and LastObservationAt are the earliest and latest
// observation instants inside the bucket. They are the bucket's outer edges: a
// gap that starts in one bucket and ends in the next is only visible by
// comparing adjacent buckets' edges. Both are zero when the bucket has no
// observation (§8.3.1).
type Bucket struct {
	Start              time.Time
	Up                 int64
	Down               int64
	Unknown            int64
	MaxGap             int64
	Observations       int64
	FirstObservationAt time.Time
	LastObservationAt  time.Time
}

// Join combines two chronologically adjacent, non-overlapping sub-buckets
// produced by Buckets into one bucket.
//
// Preconditions:
//   - left and right must be adjacent, non-overlapping sub-buckets produced by
//     Buckets on whole-second boundaries with whole-second transition
//     timestamps (required for exact split invariance, especially the
//     fewer-than-two-observations MaxGap fallback and Up/Down/Unknown
//     additivity).
//   - Whenever a bucket has Observations > 0, both FirstObservationAt and
//     LastObservationAt must be non-zero. If either edge is zero, Join skips
//     boundary-gap computation across that part rather than producing a
//     saturated ~292-year duration and leaves the missing edge zero.
func Join(left, right Bucket) Bucket {
	out := Bucket{Start: left.Start}
	var haveBoundary, haveGap bool
	for _, part := range []Bucket{left, right} {
		out.Up += part.Up
		out.Down += part.Down
		out.Unknown += part.Unknown
		if part.Observations <= 0 {
			continue
		}
		if out.Observations == 0 && !part.FirstObservationAt.IsZero() {
			out.FirstObservationAt = part.FirstObservationAt
		}
		if part.Observations >= 2 {
			out.MaxGap = max(out.MaxGap, part.MaxGap)
			haveGap = true
		}
		if part.FirstObservationAt.IsZero() || part.LastObservationAt.IsZero() ||
			part.LastObservationAt.Before(part.FirstObservationAt) {
			haveBoundary = false
			out.LastObservationAt = time.Time{}
			out.Observations += part.Observations
			continue
		}
		if haveBoundary && !part.FirstObservationAt.Before(out.LastObservationAt) {
			out.MaxGap = max(out.MaxGap, wholeSeconds(out.LastObservationAt, part.FirstObservationAt))
			haveGap = true
		}
		out.Observations += part.Observations
		if !haveBoundary || !part.FirstObservationAt.Before(out.LastObservationAt) {
			out.LastObservationAt = part.LastObservationAt
		}
		haveBoundary = true
	}
	if out.Observations < 2 || !haveGap {
		out.MaxGap = out.Up + out.Down + out.Unknown
	}
	return out
}

// segment is one state held over a time span, the same shape history's
// reconstruction produces before it is presented for a chart.
type segment struct {
	state    model.State
	from, to time.Time
}

// Buckets splits the closed buckets of [from, to) into availability totals.
//
// Buckets tile the window from `from`, each `bucket` wide. Only buckets that are
// fully closed are returned: Start >= from and Start+bucket <= to. The trailing
// partial bucket — the one containing "now" while its span has not finished — is
// deliberately omitted, because its seconds are not final and writing it would
// publish a number the next catch-up has to overwrite (D-RUP).
//
// The state at `from` comes from the latest transition at or before it, so a
// caller anchoring the window passes that transition along with the in-window
// rows (the equivalent of history's prev argument). With no such anchor the time
// before the first transition is UNKNOWN. UNKNOWN and uncovered time both go to
// Unknown: the bucket's three columns always add up to its width, and neither
// the numerator nor the denominator of availability is inferred from a gap
// (§8.3).
//
// Observations are the evidence instants — results.at for monitors, transition
// timestamps for groups — and each belongs to exactly one bucket, the half-open
// span that starts at it. Fewer than two in a bucket make MaxGap the bucket
// width, history's honest bound on undetectable outages (§8.3.1).
//
// kind names the resource kind for the caller's benefit; the arithmetic is
// identical for monitors and groups, and the caller passes only one resource's
// rows. A non-positive bucket or an empty [from, to) window yields no buckets.
// The function is pure and never panics.
func Buckets(kind model.ResourceKind, transitions []model.Transition, observations []time.Time, from, to time.Time, bucket time.Duration) []Bucket {
	_ = kind // see the doc comment: the arithmetic does not depend on the kind
	if bucket <= 0 || !to.After(from) {
		return nil
	}
	count := int64(to.Sub(from) / bucket)
	if count < 1 {
		return nil
	}
	windowEnd := from.Add(time.Duration(count) * bucket)

	out := make([]Bucket, count)
	for i := range out {
		out[i].Start = from.Add(time.Duration(i) * bucket)
	}

	fillAvailability(out, reconstruct(transitions, from, windowEnd), from, bucket)
	fillObservations(out, observations, from, bucket)
	return out
}

// reconstruct turns the transition log into contiguous state segments over the
// window. It mirrors history.reconstruct: a segment ends where the next
// transition begins, and the last one runs to windowEnd. Unlike history, there is
// no separate prev argument; a transition at or before the window start simply
// sets the carried state, so the caller can pass the anchor row in transitions.
//
// Every second of the window is covered by a segment, starting as UNKNOWN. That
// is what lets a bucket total its three columns to the bucket width: uncovered
// time is recorded as UNKNOWN rather than dropped.
func reconstruct(transitions []model.Transition, from, to time.Time) []segment {
	rows := make([]model.Transition, len(transitions))
	copy(rows, transitions)
	// Stable, by time only: same-second transitions keep the caller's ID order,
	// which is the log's ordering authority (§6.6).
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].At.Before(rows[j].At) })

	segs := make([]segment, 0, len(rows)+1)
	state := model.StateUnknown
	cur := from

	for _, t := range rows {
		if !t.At.After(from) {
			// The transition at or before the window sets the state carried into
			// it; it contributes no in-window span of its own.
			state = t.ToState
			continue
		}
		if !t.At.Before(to) {
			break
		}
		if t.At.After(cur) {
			segs = append(segs, segment{state: state, from: cur, to: t.At})
		}
		state = t.ToState
		cur = t.At
	}
	if cur.Before(to) {
		segs = append(segs, segment{state: state, from: cur, to: to})
	}
	return segs
}

// fillAvailability adds each segment's whole seconds to the bucket(s) it spans.
// Sections are clipped to bucket edges, so a segment crossing a boundary
// contributes to both sides and no second is counted twice.
func fillAvailability(out []Bucket, segs []segment, from time.Time, width time.Duration) {
	for _, seg := range segs {
		j := int64(seg.from.Sub(from) / width)
		if j < 0 {
			j = 0
		}
		for ; j < int64(len(out)); j++ {
			start := from.Add(time.Duration(j) * width)
			if !start.Before(seg.to) {
				break
			}
			end := start.Add(width)
			lo, hi := seg.from, seg.to
			if start.After(lo) {
				lo = start
			}
			if end.Before(hi) {
				hi = end
			}
			if hi.After(lo) {
				addSeconds(&out[j], seg.state, wholeSeconds(lo, hi))
			}
		}
	}
}

// fillObservations assigns observation instants to their half-open bucket,
// computes each bucket's longest consecutive-observation gap, and records the
// first and last instant so adjacent buckets can be compared across the edge.
func fillObservations(out []Bucket, observations []time.Time, from time.Time, width time.Duration) {
	windowEnd := from.Add(time.Duration(len(out)) * width)
	in := make([]time.Time, 0, len(observations))
	for _, t := range observations {
		if t.Before(from) || !t.Before(windowEnd) {
			continue
		}
		in = append(in, t)
	}
	sort.Slice(in, func(i, j int) bool { return in[i].Before(in[j]) })

	idx := 0
	for j := range out {
		start := from.Add(time.Duration(j) * width)
		end := start.Add(width)
		for idx < len(in) && in[idx].Before(start) {
			idx++
		}

		var (
			n       int64
			maxGap  int64
			first   time.Time
			prev    time.Time
			haveAny bool
		)
		for idx < len(in) && in[idx].Before(end) {
			if haveAny {
				if g := wholeSeconds(prev, in[idx]); g > maxGap {
					maxGap = g
				}
			} else {
				first = in[idx]
			}
			prev, haveAny = in[idx], true
			n++
			idx++
		}
		out[j].Observations = n
		if n < 2 {
			out[j].MaxGap = wholeSeconds(start, end)
		} else {
			out[j].MaxGap = maxGap
		}
		if n > 0 {
			out[j].FirstObservationAt = first
			out[j].LastObservationAt = prev
		}
	}
}

// addSeconds credits one segment's duration to the bucket column its state
// belongs to. Any state other than the four evaluated ones is treated as
// UNKNOWN: EXCLUDED and the empty state are not evidence of availability or of
// failure.
func addSeconds(b *Bucket, state model.State, seconds int64) {
	switch state {
	case model.StateUp, model.StateDegraded:
		b.Up += seconds
	case model.StateDown:
		b.Down += seconds
	default:
		b.Unknown += seconds
	}
}

// wholeSeconds is the whole-second span between two instants, never negative.
// Stored timestamps have second precision, so this is exact for persisted data;
// like history's durationSeconds it truncates rather than rounds up.
func wholeSeconds(from, to time.Time) int64 {
	d := to.Sub(from)
	if d <= 0 {
		return 0
	}
	return int64(d / time.Second)
}
