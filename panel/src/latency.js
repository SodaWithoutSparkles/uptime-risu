// latency.js — the pure latency projection of the `include=results` history.
//
// A result row is either an observation or an absence of one. A failed check
// (`ok: false`) produced no usable latency, and a row without a finite
// `latency_ms` is likewise not a measurement. Neither is plotted as 0 ms: a
// zero-latency point would claim a sub-millisecond response that was never
// observed, and would drag the y-axis down to zero. They are skipped, and the
// line is broken where they fall so the gap is visible rather than bridged.
//
// Success with `latency_ms: 0` is a real sub-millisecond measurement and stays.
// The output is ordered oldest → newest, whatever order the daemon used.

/** One row's plottable coordinates, or null when it is not an observation. */
function observation(row) {
  if (!row || typeof row !== 'object') return null
  const at = Date.parse(row.at)
  if (!Number.isFinite(at)) return null
  if (row.ok === false) return null
  if (typeof row.latency_ms !== 'number' || !Number.isFinite(row.latency_ms)) return null
  return { at, latency: row.latency_ms }
}

/**
 * The chart's fixed y-domain: `{ lo: 0, hi }`, where `hi` is the highest plotted
 * latency floored to 1 ms (§4.4).
 *
 * The baseline is always zero: a chart that starts at the lowest sample makes a
 * 2 ms → 3 ms wobble look like a 50% swing. The top is floored to 1 so an empty
 * set, a single 0 ms sample, or an all-zero run still yields a drawable band.
 *
 * Input is either the `{ at, latency }` samples `latencySamples` returns or bare
 * numbers; the same rules apply, so a non-numeric or failed sample contributes
 * nothing.
 */
export function latencyDomain(samples) {
  let hi = 0
  if (Array.isArray(samples)) {
    for (const sample of samples) {
      if (sample && typeof sample === 'object' && sample.ok === false) continue
      const value = typeof sample === 'number' ? sample : sample && typeof sample === 'object' ? sample.latency : null
      if (typeof value !== 'number' || !Number.isFinite(value)) continue
      if (value > hi) hi = value
    }
  }
  return { lo: 0, hi: Math.max(1, hi) }
}

/**
 * The plottable samples, oldest first: `[{ at, latency }]`. Failed checks and
 * non-numeric latencies are dropped, not coerced; a successful `0` is kept.
 */
export function latencySamples(results) {
  return latencySegments(results).flat()
}

/**
 * The same samples split into contiguous runs. A skipped row (a failed check,
 * or one with no finite measurement) ends the current run, so the chart draws a
 * polyline per run and leaves a visible gap instead of connecting across it.
 */
export function latencySegments(results) {
  if (!Array.isArray(results)) return []

  // Order first, then walk: a skipped row only reads as a gap if it is known
  // to sit between two observations in time.
  const ordered = results
    .map((row) => ({ row, at: Date.parse(row && row.at) }))
    .filter((entry) => Number.isFinite(entry.at))
    .sort((a, b) => a.at - b.at)

  const segments = []
  let current = []
  for (const { row } of ordered) {
    const point = observation(row)
    if (point) {
      current.push(point)
      continue
    }
    if (current.length > 0) {
      segments.push(current)
      current = []
    }
  }
  if (current.length > 0) segments.push(current)
  return segments
}
