// incidents.js — the incident timeline's pure logic. No React, no clock, no DOM.
//
// The daemon's incident document is authoritative; these helpers only project
// it into rows the panel renders and derive the one figure the document cannot
// carry while an incident is still open: its age. Time is passed in (the
// panel's one-second clock), never read here.

/** Free text shown in the timeline is capped like every other diagnostic (§13). */
export const MAX_DIAGNOSTIC_LENGTH = 200

/**
 * Cap free text to the panel's diagnostic bound, stating the truncation.
 * Empty and missing text stay empty: the panel never invents a phrase.
 */
export function boundedDiagnostic(text, max = MAX_DIAGNOSTIC_LENGTH) {
  if (!text) return ''
  const trimmed = String(text).trim()
  if (trimmed.length <= max) return trimmed
  return `${trimmed.slice(0, max - 3)}...`
}

function parsed(value) {
  if (value === null || value === undefined || value === '') return null
  const ms = typeof value === 'number' ? value : Date.parse(value)
  return Number.isFinite(ms) ? ms : null
}

/**
 * The incident's duration in seconds (§9.1).
 *
 * A resolved incident carries the daemon's `duration_seconds`; when that is
 * absent it is derived from the two timestamps. An open incident is as old as
 * its `opened_at` is, measured against the caller's `now` (milliseconds, the
 * panel clock). A negative interval — clock skew between probe and browser —
 * is clamped to zero rather than rendered as a negative age.
 *
 * Accepts either the wire incident (`opened_at`/`resolved_at`) or a row made
 * by `incidentRows` (`opened`/`resolved`).
 */
export function incidentDuration(incident, now) {
  if (!incident) return null

  const resolvedAt = incident.resolved_at ?? incident.resolved ?? null
  if (resolvedAt) {
    const reported = incident.duration_seconds ?? incident.durationSeconds
    if (Number.isFinite(reported)) return Math.max(0, reported)
    const openedAt = parsed(incident.opened_at ?? incident.opened)
    const closedAt = parsed(resolvedAt)
    if (openedAt !== null && closedAt !== null) return Math.max(0, (closedAt - openedAt) / 1000)
    return null
  }

  const openedAt = parsed(incident.opened_at ?? incident.opened)
  const at = parsed(now)
  if (openedAt === null || at === null) return null
  return Math.max(0, (at - openedAt) / 1000)
}

/**
 * Project the incident list into render rows.
 *
 * `opened` and `resolved` keep the document's raw timestamps (null when the
 * incident is open or the field is absent); `acked` is a boolean because the
 * table answers yes/no, and `durationSeconds` is the closed duration the
 * daemon reported. The open duration is not frozen here — the component passes
 * the live clock to `incidentDuration`, so an open incident keeps counting up
 * while the panel is open.
 *
 * An incident is open when the document says so; when the flag is absent the
 * absence of `resolved_at` decides. This keeps a partial document renderable
 * without claiming a closure that did not happen.
 */
export function incidentRows(incidents) {
  if (!Array.isArray(incidents)) return []
  return incidents.map((incident) => {
    const resolvedAt = incident.resolved_at || null
    const acknowledgedAt = incident.acknowledged_at || null
    const flag = incident.open
    const open = flag === true || (flag === null || flag === undefined ? !resolvedAt : false)
    return {
      id: incident.id,
      state: open ? 'open' : 'resolved',
      resource: incident.resource || null,
      opened: incident.opened_at || null,
      resolved: resolvedAt,
      acked: Boolean(acknowledgedAt),
      class: incident.class || '',
      resultClass: incident.result_class || '',
      durationSeconds: incidentDuration(incident, null),
    }
  })
}

/**
 * The compact counts in the section head: how many incidents are open, how
 * many are resolved, and how many of either were acknowledged.
 */
export function incidentSummary(incidents) {
  const summary = { open: 0, resolved: 0, acknowledged: 0 }
  if (!Array.isArray(incidents)) return summary
  for (const row of incidentRows(incidents)) {
    if (row.state === 'open') summary.open += 1
    else summary.resolved += 1
    if (row.acked) summary.acknowledged += 1
  }
  return summary
}

// ---------------------------------------------------------------------------
// Global incident list (#/incidents, §9d)
// ---------------------------------------------------------------------------

/** Whether an incident is still open, from the wire flag or a mapped row. */
function isOpen(row) {
  if (!row || typeof row !== 'object') return false
  if (row.open === true || row.state === 'open') return true
  if (row.open === false || row.state === 'resolved') return false
  return !(row.resolved_at ?? row.resolved)
}

function idOf(row) {
  const n = Number(row && row.id)
  return Number.isFinite(n) ? n : 0
}

/**
 * Order the global incident list: open incidents first, then newest
 * `opened_at`, with the id descending breaking equal timestamps (so two
 * incidents opened in the same second keep a deterministic, newest-first
 * order). Accepts the wire rows or the mapped rows from `incidentRows`.
 *
 * The input array is never reordered: `slice()` sorts a copy.
 */
export function globalIncidentRows(incidents) {
  if (!Array.isArray(incidents)) return []
  return incidents.slice().sort((a, b) => {
    const aOpen = isOpen(a)
    const bOpen = isOpen(b)
    if (aOpen !== bOpen) return aOpen ? -1 : 1

    const aAt = parsed(a && (a.opened_at ?? a.opened))
    const bAt = parsed(b && (b.opened_at ?? b.opened))
    if (aAt !== bAt) {
      if (aAt === null) return 1
      if (bAt === null) return -1
      return bAt - aAt
    }

    return idOf(b) - idOf(a)
  })
}

/**
 * Whether the acknowledge button is available: the incident is open and has
 * not been acknowledged yet. A resolved or already-acknowledged row answers
 * false, which disables the button rather than hiding the action.
 */
export function canAcknowledge(row) {
  if (!row || typeof row !== 'object') return false
  if (!isOpen(row)) return false
  return !(row.acknowledged_at || row.acked === true)
}

/**
 * Apply one successful acknowledgement to the list: the matching row (by id,
 * number or string) gets `acknowledged_at = at`, its per-row pending flag is
 * cleared, and every other row is returned unchanged. The result is a new
 * array and a new row object; the input is not mutated.
 */
export function applyAcknowledged(rows, id, at) {
  if (!Array.isArray(rows)) return []
  return rows.map((row) => {
    if (!row || String(row.id) !== String(id)) return row
    const next = { ...row, acking: false }
    if (at !== undefined) next.acknowledged_at = at
    // A mapped row (`incidentRows`) carries a boolean instead of the timestamp.
    if ('acked' in row) next.acked = true
    return next
  })
}

// ---------------------------------------------------------------------------
// Background-refresh state (§12.1)
// ---------------------------------------------------------------------------

/**
 * The timeline's fetch state. `incidents` is what is on screen, `status` says
 * how to render it, `refreshing` marks an in-flight background refresh, and
 * `refreshError` is the last background failure (kind + bounded message) while
 * the old rows stay visible.
 */
export const INITIAL_INCIDENT_REFRESH = {
  status: 'loading',
  incidents: [],
  error: null,
  refreshing: false,
  refreshError: null,
}

/**
 * Reduce one incident-list fetch event.
 *
 * Actions:
 *   `{ type: 'start', background }` — a fetch began. A foreground start
 *     (selection change, acknowledgement) blanks the rows and shows loading: it
 *     is a different question, or the caller explicitly asked for a fresh
 *     answer. A background start (a `refreshKey` change) keeps the rows and
 *     marks `refreshing`, so a poll never empties the table.
 *   `{ type: 'success', incidents }` — replace the rows; empty becomes `empty`.
 *   `{ type: 'failure', background, kind, error }` — a background failure
 *     keeps the rows and records `refreshError` (the next success clears it);
 *     a foreground failure blanks the timeline into its denied/error state.
 *   `{ type: 'reset' }` — no resource selected.
 *
 * Every branch returns a fresh object; the input is never mutated.
 */
export function incidentRefresh(state, action) {
  const current = state || INITIAL_INCIDENT_REFRESH
  switch (action && action.type) {
    case 'reset':
      return { status: 'empty', incidents: [], error: null, refreshing: false, refreshError: null }

    case 'start':
      if (action.background) {
        return { ...current, refreshing: true, refreshError: null, error: null }
      }
      return {
        ...current,
        status: 'loading',
        incidents: [],
        error: null,
        refreshing: false,
        refreshError: null,
      }

    case 'success': {
      const incidents = Array.isArray(action.incidents) ? action.incidents : []
      return {
        status: incidents.length === 0 ? 'empty' : 'ready',
        incidents,
        error: null,
        refreshing: false,
        refreshError: null,
      }
    }

    case 'failure': {
      const kind = action.kind === 'denied' ? 'denied' : 'error'
      const error = action.error || null
      if (action.background) {
        return { ...current, refreshing: false, refreshError: { kind, error } }
      }
      return { status: kind, incidents: [], error, refreshing: false, refreshError: null }
    }

    default:
      return current
  }
}
