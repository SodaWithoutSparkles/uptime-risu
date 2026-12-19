// publicDetail.js — the anonymous drill-down's pure projection.
//
// The public incident document is deliberately thin (D9.2): `{id, state,
// opened_at, resolved_at, duration_s}` and nothing else. Free-text errors and
// metadata can name internal hosts and tokens, so they never reach this page.
// These helpers therefore copy only the display fields — a diagnostic key in
// the document has no path into a row.
//
// Time is passed in (the panel's one-second clock), never read here.

import { durationSeconds, timestamp } from './format.js'

/** A timestamp as epoch milliseconds, or null when absent/unparseable. */
function parsed(value) {
  if (value === null || value === undefined || value === '') return null
  if (value instanceof Date) {
    const ms = value.getTime()
    return Number.isFinite(ms) ? ms : null
  }
  const ms = typeof value === 'number' ? value : Date.parse(value)
  return Number.isFinite(ms) ? ms : null
}

function text(value) {
  return typeof value === 'string' ? value : ''
}

/**
 * The duration shown for one public row, in seconds.
 *
 * A resolved row reports the daemon's `duration_s` (falling back to the two
 * timestamps when an older document omits it). An open row is measured against
 * the panel's clock, so it keeps counting up while the page is open; the
 * server's `duration_s` is only a fallback for an unparseable `opened_at`.
 * Clock skew — the browser behind the probe — is clamped to zero.
 */
function publicDuration(state, openedAt, resolvedAt, reported, now) {
  const reportedS =
    typeof reported === 'number' && Number.isFinite(reported) ? Math.max(0, reported) : null

  if (state === 'resolved') {
    if (reportedS !== null) return reportedS
    const opened = parsed(openedAt)
    const closed = parsed(resolvedAt)
    if (opened !== null && closed !== null) return Math.max(0, (closed - opened) / 1000)
    return null
  }

  const opened = parsed(openedAt)
  const at = parsed(now)
  if (opened !== null && at !== null) return Math.max(0, (at - opened) / 1000)
  return reportedS
}

/**
 * Project a public incident document into the table's rows.
 *
 * Shape, exactly: `{id, state, openedAt, resolvedAt, durationS, openedText,
 * resolvedText, durationText}`. `state` is the document's when present, and is
 * inferred from `resolved_at` otherwise. Null timestamps render as `—`; the
 * open duration is not frozen — callers pass the live clock, so the row's
 * `durationS`/`durationText` advances as the panel re-renders.
 */
export function publicIncidentRows(doc, now) {
  const incidents = Array.isArray(doc)
    ? doc
    : Array.isArray(doc && doc.incidents)
      ? doc.incidents
      : []

  return incidents.map((incident) => {
    // An unparseable timestamp is not shown as if it were a time: it becomes
    // absent, and the row renders `—` like a missing one.
    const openedRaw = text(incident && incident.opened_at)
    const resolvedRaw = text(incident && incident.resolved_at)
    const openedAt = parsed(openedRaw) !== null ? openedRaw : null
    const resolvedAt = parsed(resolvedRaw) !== null ? resolvedRaw : null
    const explicit =
      incident && (incident.state === 'open' || incident.state === 'resolved') ? incident.state : null
    const state = explicit || (resolvedAt ? 'resolved' : 'open')
    const durationS = publicDuration(state, openedAt, resolvedAt, incident && incident.duration_s, now)

    return {
      id: incident ? incident.id : null,
      state,
      openedAt,
      resolvedAt,
      durationS,
      openedText: timestamp(openedAt),
      resolvedText: timestamp(resolvedAt),
      durationText: durationSeconds(durationS),
    }
  })
}

/** How many public incidents are open and how many are resolved. */
export function publicIncidentSummary(rows) {
  const summary = { open: 0, resolved: 0 }
  if (!Array.isArray(rows)) return summary
  for (const row of rows) {
    if (row && row.state === 'resolved') summary.resolved += 1
    else if (row && row.state === 'open') summary.open += 1
  }
  return summary
}

/** The three independent questions the anonymous page asks (D9.5). */
export const PUBLIC_SURFACES = ['resource', 'history', 'incidents']

/**
 * Bump one surface's request token and return the new map.
 *
 * Each fetch takes a token before it leaves; a reply carries the token it was
 * asked under. Numbers only ever increase per surface. A map without a usable
 * number for the surface starts at zero.
 */
export function nextSequence(tokens, surface) {
  const current = tokens && Number.isInteger(tokens[surface]) && tokens[surface] > 0 ? tokens[surface] : 0
  return { ...tokens, [surface]: current + 1 }
}

/**
 * Whether a reply should be applied, given the last applied token (D12.4).
 *
 * The page polls every 15 s, so requests routinely overlap: a 20 s answer
 * arrives after the next poll has already left. Comparing a reply against the
 * newest *started* request throws every slow-but-successful answer away and the
 * page never stops loading. Comparing it against the newest *applied* answer
 * keeps every reply that is still the freshest thing we have seen, and drops
 * only the genuinely out-of-order ones — a late reply older than one already on
 * screen. Tokens are per surface, so the three questions cannot block each
 * other.
 *
 * Zero and non-integers are "nothing applied/asked", never the oldest token, so
 * a reply that lost its token is not mistaken for the first one.
 */
export function shouldApply(seq, applied) {
  const last = Number.isInteger(applied) && applied > 0 ? applied : 0
  return Number.isInteger(seq) && seq > 0 && seq > last
}

/** Past this age the anonymous page says its figures may be out of date (D10.10). */
export const PUBLIC_STALE_MS = 45_000

/**
 * How old the page's last successful update is, and whether that is too old.
 *
 * The anonymous page keeps polling, but a poll can fail — or the probe can stop
 * answering — while the last document still says UP. This returns the line the
 * header shows (`updated 12s ago`) plus `stale`, which is true only once the age
 * passes 45 s. With no successful update yet there is nothing to age: the text
 * is `—` and the page is not called stale, because a false stale flag would
 * train the visitor to ignore the true one. A browser clock behind the probe is
 * clamped to zero, and an unusable clock is "freshness unknown", not staleness.
 */
export function publicFreshness(lastUpdatedMS, nowMS) {
  if (typeof lastUpdatedMS !== 'number' || !Number.isFinite(lastUpdatedMS)) {
    return { text: '—', stale: false }
  }
  const at = typeof nowMS === 'number' && Number.isFinite(nowMS) ? nowMS : lastUpdatedMS
  const ageMS = Math.max(0, at - lastUpdatedMS)
  return { text: `updated ${durationSeconds(ageMS / 1000)} ago`, stale: ageMS > PUBLIC_STALE_MS }
}

/**
 * The page's freshness, taken from its OLDEST successfully-updated surface.
 *
 * The resource, the history window and the incident list are three independent
 * requests, and they fail independently. If the resource request has been
 * failing for a minute while history and incidents keep answering, the page is
 * still showing a state from a minute ago — reporting the newest stamp would
 * call that page fresh and hide exactly the outage the visitor came to see. So
 * the oldest stamp wins. A surface that has never updated is unknown, not time
 * zero, and is ignored; with no stamp at all the page says `—` and is not
 * called stale (see `publicFreshness`).
 */
export function oldestUpdate(stamps, nowMS) {
  let oldest = null
  if (stamps && typeof stamps === 'object') {
    for (const value of Object.values(stamps)) {
      if (typeof value !== 'number' || !Number.isFinite(value)) continue
      if (oldest === null || value < oldest) oldest = value
    }
  }
  return publicFreshness(oldest, nowMS)
}
