// format.js — display helpers. Pure functions; no React, no clock, no DOM.

/** The four + one states the panel renders (§5.4.1). Unknown is its own class. */
export function stateClass(state) {
  switch (state) {
    case 'UP':
      return 'state-up'
    case 'DOWN':
      return 'state-down'
    case 'DEGRADED':
      return 'state-degraded'
    case 'EXCLUDED':
      return 'state-excluded'
    default:
      return 'state-unknown'
  }
}

/** The label next to a state badge. UNKNOWN is worded, never an empty badge (§12.2). */
export function stateLabel(state, row) {
  switch (state) {
    case 'UP':
      return 'UP'
    case 'DOWN':
      return 'DOWN'
    case 'DEGRADED':
      return 'DEGRADED'
    case 'EXCLUDED':
    case undefined:
    case null:
      return row && row.enabled === false ? 'EXCLUDED' : 'UNKNOWN'
    default:
      return 'UNKNOWN'
  }
}

/** RFC 3339 → `2026-10-19 01:02:03Z`, or a dash when the field is null (§10.1). */
export function timestamp(value) {
  if (!value) return '—'
  return String(value).replace('T', ' ').replace(/\+00:00$/, 'Z')
}

/** Milliseconds → `1.2s ago` / `in 40s`, at the panel's one-second resolution. */
export function relative(ms) {
  if (ms === null || ms === undefined || !Number.isFinite(ms)) return '—'
  const past = ms >= 0 ? ms : -ms
  const suffix = ms >= 0 ? ' ago' : ' from now'
  return `${durationSeconds(Math.round(past / 1000))}${suffix}`
}

/** Seconds → the shortest exact-looking unit, e.g. `45s`, `12m`, `3h`, `29d`. */
export function durationSeconds(seconds) {
  if (seconds === null || seconds === undefined || !Number.isFinite(seconds)) return '—'
  const s = Math.round(seconds)
  if (s < 0) return `-${durationSeconds(-s)}`
  if (s < 60) return `${s}s`
  if (s < 3600) return `${Math.floor(s / 60)}m${s % 60 ? `${s % 60}s` : ''}`
  // Up to a day and a half the honest unit is hours: §8.3.1's own example reads
  // `max gap 24h`, not `max gap 1d`.
  if (s < 36 * 3600) return `${Math.floor(s / 3600)}h${s % 3600 ? `${Math.floor((s % 3600) / 60)}m` : ''}`
  const d = Math.floor(s / 86400)
  return `${d}d${s % 86400 ? `${Math.floor((s % 86400) / 3600)}h` : ''}`
}

/** Milliseconds → duration string. */
export function durationMS(ms) {
  if (!Number.isFinite(ms)) return '—'
  return durationSeconds(ms / 1000)
}

/** A 0–1 ratio as a percentage with a fixed number of decimals. */
export function percent(ratio, digits = 2) {
  if (ratio === null || ratio === undefined || !Number.isFinite(ratio)) return '—'
  return `${(ratio * 100).toFixed(digits)}%`
}

/**
 * The availability figure with BOTH qualifiers and the covered-time
 * denominator (§8.3.1). Every availability percentage in the panel is produced
 * by this function, so a percentage can never appear without them.
 *
 * `availability: null` means there is no evidence at all — covered_seconds is
 * zero — and is rendered as such rather than as 0%, which would read as
 * "everything is down".
 */
export function availabilityText(history) {
  if (!history) return { value: '—', qualifiers: '' }
  const value =
    history.availability === null || history.availability === undefined
      ? 'no evidence'
      : `${percent(history.availability)} up`
  const qualifiers = coverageText(history)
  return { value, qualifiers }
}

/**
 * The qualifier half of an availability figure: coverage, resolution and the
 * denominator, e.g.
 *   `coverage 96.7% · max gap 24h · covered 29d of 30d · 30 observations`
 */
export function coverageText(history) {
  if (!history) return ''
  const qualifiers = [
    `coverage ${percent(history.coverage, 1)}`,
    `max gap ${durationSeconds(history.max_observation_gap_seconds)}`,
    `covered ${durationSeconds(history.covered_seconds)} of ${durationSeconds(windowDurationSeconds(history))}`,
    `${history.observations} observation${history.observations === 1 ? '' : 's'}`,
  ]

  // The public history document has no config generation (D9.3), so the
  // segment is present only when the document actually carries one. A finite
  // number is the documented shape; a non-empty string keeps an older writer
  // readable. Null, undefined, NaN, Infinity and '' are all "absent".
  const generation = history.config_generation
  if (typeof generation === 'number' && Number.isFinite(generation)) {
    qualifiers.push(`config gen ${generation}`)
  } else if (typeof generation === 'string' && generation.trim() !== '') {
    qualifiers.push(`config gen ${generation.trim()}`)
  }

  return qualifiers.join(' · ')
}

/** The window duration in seconds, derived from the echoed window. */
export function windowDurationSeconds(history) {
  if (!history || !history.window) return null
  const from = Date.parse(history.window.from)
  const to = Date.parse(history.window.to)
  if (!Number.isFinite(from) || !Number.isFinite(to)) return null
  return (to - from) / 1000
}

/** The label of one history interval's state, for the chart legend. */
export function intervalLabel(state) {
  switch (state) {
    case 'UP':
      return 'up'
    case 'DOWN':
      return 'down'
    case 'DEGRADED':
      return 'degraded'
    default:
      return 'unknown'
  }
}

/**
 * The only phrasing the panel uses for children the server withheld: a count,
 * never a name or an id (§11.4). Absent/zero yields an empty string so callers
 * can hide the whole element rather than render "undefined".
 */
export function withheldResources(count) {
  const n = typeof count === 'number' && Number.isFinite(count) ? count : 0
  if (n <= 0) return ''
  return `${n} unpublished resource${n === 1 ? '' : 's'}`
}

/** The window presets the detail views offer, in seconds. */
export const RANGES = [
  { label: '1h', seconds: 3600 },
  { label: '24h', seconds: 86400 },
  { label: '7d', seconds: 7 * 86400 },
  { label: '30d', seconds: 30 * 86400 },
]
