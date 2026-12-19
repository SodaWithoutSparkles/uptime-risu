// silences.js — the silence form and listing's pure logic (§9c).
//
// The daemon is the authority: it answers 400 for a bad duration or reason and
// 404 for an unknown resource. But the form should not send a request it can
// already prove invalid, so these helpers mirror §9.1's bounds client-side:
// one of monitor/group with a non-empty id, a whole number of minutes from 1 to
// 90 days, and a reason of at most 200 UTF-8 bytes (which may be empty).
//
// Time is passed in (the panel's clock), never read here.

import { durationSeconds, timestamp } from './format.js'

/** 90 days of minutes — the daemon's `maxSilenceDuration`. */
export const MAX_SILENCE_MINUTES = 129_600

/** The daemon's byte bound on the free-text reason (§13). */
export const MAX_SILENCE_REASON_BYTES = 200

const RESOURCE_KINDS = ['monitor', 'group']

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

/** The form's minutes as a finite number, or null when it is not one. */
function minutesValue(value) {
  if (typeof value === 'number') return Number.isFinite(value) ? value : null
  if (typeof value === 'string' && value.trim() !== '') {
    const n = Number(value)
    return Number.isFinite(n) ? n : null
  }
  return null
}

function validMinutes(value) {
  const n = minutesValue(value)
  return n !== null && Number.isInteger(n) && n >= 1 && n <= MAX_SILENCE_MINUTES
}

/** The UTF-8 byte length the daemon counts (`len(req.Reason)`). */
function reasonBytes(reason) {
  return new TextEncoder().encode(reason === null || reason === undefined ? '' : String(reason)).length
}

/**
 * The daemon's duration string for a form value: `60` → `"60m"`.
 *
 * Returns `''` for anything that is not a whole number of minutes in
 * `[1, 129600]`. Accepting a numeric string lets the form pass its input value
 * straight through; validation still decides whether the form may submit.
 */
export function minutesToDuration(minutes) {
  const n = minutesValue(minutes)
  if (n === null || !Number.isInteger(n) || n < 1 || n > MAX_SILENCE_MINUTES) return ''
  return `${n}m`
}

/**
 * Validate the create form. Returns `{ok, errors}` where `errors` names only
 * the invalid fields (`kind`, `id`, `minutes`, `reason`), so the view can render
 * each message next to its input. A missing reason is valid.
 */
export function validateSilenceForm(form) {
  const input = form && typeof form === 'object' ? form : {}
  const errors = {}

  if (!RESOURCE_KINDS.includes(input.kind)) {
    errors.kind = 'choose a monitor or group'
  }
  if (typeof input.id !== 'string' || input.id.trim() === '') {
    errors.id = 'choose a resource'
  }
  if (!validMinutes(input.minutes)) {
    errors.minutes = `duration must be a whole number of minutes between 1 and ${MAX_SILENCE_MINUTES}`
  }
  if (reasonBytes(input.reason) > MAX_SILENCE_REASON_BYTES) {
    errors.reason = `reason must be ${MAX_SILENCE_REASON_BYTES} bytes or less`
  }

  return { ok: Object.keys(errors).length === 0, errors }
}

/**
 * Compact remaining time for a silence's `until`: `in 59m`, `expired`.
 *
 * `until` is exclusive (§9.1), so a silence whose end equals `now` has already
 * expired. An unparseable value or a missing clock renders `—` rather than a
 * countdown the panel cannot substantiate.
 */
export function formatRemaining(untilISO, now) {
  const until = parsed(untilISO)
  const at = parsed(now)
  if (until === null || at === null) return '—'

  const seconds = Math.floor((until - at) / 1000)
  if (seconds <= 0) return 'expired'
  return `in ${durationSeconds(seconds)}`
}

/**
 * Project a `/api/v1/alerts/silences` document into the table's rows.
 *
 * Shape, exactly: `{id, resourceKind, resourceId, untilText, reason, active}`.
 * `untilText` is the absolute end of the window (the daemon's `until` formatted
 * like every other timestamp); `formatRemaining` is available for a relative
 * "in 59m" annotation. A cached active verdict lasts only until its deadline.
 */
export function silenceRows(doc, now) {
  const silences = Array.isArray(doc && doc.silences) ? doc.silences : []
  const at = parsed(now)

  return silences.map((silence) => {
    const until = text(silence && silence.until) || null
    const untilMS = parsed(until)
    const active = untilMS !== null && at !== null
      ? silence.active !== false && untilMS > at
      : silence?.active === true
    const resource = (silence && silence.resource) || {}

    return {
      id: silence ? silence.id : null,
      resourceKind: text(resource.kind),
      resourceId: text(resource.id),
      untilText: timestamp(until),
      reason: text(silence && silence.reason),
      active,
    }
  })
}
