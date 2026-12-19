// Package history answers availability queries over a time window from the
// durable transition log alone, and reports the two mandatory qualifiers that
// make an availability figure honest: coverage and max_observation_gap
// (spec §8.1–§8.3.1, §6.6).
//
// # Reconstruction from transitions
//
// state_intervals is an index over the transition log, never an independent
// record (§8.2). Retention may prune it on the same schedule as full-resolution
// results, so this package reconstructs the state segments from transitions
// only and is therefore correct with the interval table empty or missing.
//
// The window is rebuilt as follows. The state carried into the window is the
// previous transition's ToState, whose segment starts at the window's From
// boundary. Each row inside the window closes the previous segment at its At and
// opens its ToState at that same instant; the final open segment ends at the
// window's To boundary. Every segment is then clipped to the window and any
// segment of non-positive duration is dropped, which is what makes a
// second-precision At that repeats (or that lands exactly on a boundary) safe.
//
// When there is no previous transition, the state before the first in-window
// row is unknown to us: a row whose FromState is set cannot be attributed to a
// start time, so no segment is invented for it. The first segment therefore
// always begins at the first row's At (whether or not that row's FromState is
// empty), and any time before it is left uncovered rather than guessed.
//
// # Availability, coverage and resolution
//
// Availability is available seconds over covered seconds; UP and DEGRADED are
// available, DOWN is not, and UNKNOWN is excluded from BOTH numerator and
// denominator (§8.3) — an UNKNOWN period is neither silently up nor silently
// down. The covered-seconds denominator is returned so a client can verify the
// arithmetic instead of trusting it (§8.3.1). Availability is nil when no time
// is covered: an absence of evidence is reported as an absence, not as 0% or
// 100%.
//
// Coverage is covered seconds over the window duration: it measures staleness.
// MaxObservationGapSeconds is the longest gap between consecutive observations
// inside the window, or the whole window duration when fewer than two
// observations fall inside it: it measures cadence, and it is the honest upper
// bound on the shortest outage this resource could have detected (§8.3.1).
//
// # Observations
//
// For a monitor an observation is a check result timestamp (results.at). Group
// evaluations are not persisted as results, so for a group the caller passes the
// group's transition timestamps as its observations; the gap between two group
// transitions is exactly the resolution at which the group state could have been
// observed to change. Observations outside the window are ignored, and
// duplicates or unsorted input are tolerated.
//
// # Bounded intervals
//
// Summary.Intervals is the chart-facing form of the segments: clipped, coalesced
// when adjacent and equal in state, and bounded to maxIntervals entries. A window
// that reconstructs more segments than that is bucketed, not sampled: the
// COVERED span — from the first reconstructed segment's start (the window's From
// when a prior transition fixes the state there, otherwise the first in-window
// row's At) to the window's To — is partitioned into at most maxIntervals
// equal-width, contiguous buckets whose boundaries are computed in whole seconds
// from that start, and each bucket is reported as one interval carrying the state
// with the greatest duration inside it. On an exact tie the worst state wins, in
// the order DOWN > UNKNOWN > DEGRADED > UP: with equal evidence for a bucket,
// understating availability is the conservative report.
//
// Bucketing is confined to the covered span so it never invents an observation.
// When the reconstruction begins after the window's From, the time before the
// first known segment is left out of Intervals rather than attributed to that
// segment: a chart must draw it as a gap, not as a state, because availability
// must not imply knowledge between observations (§8.3). Within the covered span,
// unlike dropping intervening segments, bucketing never leaves a hole: the
// buckets tile it exactly (no gaps, no overlaps, no rounding loss — the remainder
// seconds go one each to the earliest buckets), so the chart shows no UNKNOWN
// time that the log does not actually support. When the covered span does not
// divide evenly by the bucket count, buckets differ by at most one second and
// Summary.IntervalBucketSeconds reports the largest. Summary.Downsampled says
// whether bucketing happened at all, and Summary.IntervalBucketSeconds is 0 when
// it did not.
//
// The totals above — covered, available, coverage — are computed before
// bucketing over the whole window and are not affected by it: coverage in
// particular still counts the uncovered prefix as uncovered.
package history
