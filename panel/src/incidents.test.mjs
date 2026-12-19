// incidents.test.mjs — the timeline's pure logic, checked with Node's built-in
// runner (`node --test "src/**/*.test.mjs"`). No browser, no framework.

import test from 'node:test'
import assert from 'node:assert/strict'

import {
  MAX_DIAGNOSTIC_LENGTH,
  boundedDiagnostic,
  incidentDuration,
  incidentRefresh,
  incidentRows,
  incidentSummary,
} from './incidents.js'

const OPENED = '2026-10-19T00:00:00Z'
const NOW = Date.parse('2026-10-19T00:05:00Z')

function incident(extra = {}) {
  return {
    id: 12,
    resource: { id: 'api', kind: 'monitor' },
    opened_at: OPENED,
    resolved_at: null,
    acknowledged_at: null,
    result_class: 'unreachable',
    class: 'target_unreachable',
    cause: '',
    duration_seconds: null,
    open: true,
    ...extra,
  }
}

test('an open incident is as old as its opened_at, measured against now (§9.1)', () => {
  assert.equal(incidentDuration(incident(), NOW), 300)
  // Clock skew between probe and browser is reported as zero age, not a negative one.
  assert.equal(incidentDuration(incident(), Date.parse('2026-10-18T23:59:00Z')), 0)
  // Without a clock (an incident row before rendering) there is no duration to claim.
  assert.equal(incidentDuration(incident(), null), null)
  assert.equal(incidentDuration(incident({ opened_at: null }), NOW), null)
})

test('a resolved incident reports the daemon duration, not the wall clock (§9.1)', () => {
  const resolved = incident({
    resolved_at: '2026-10-19T00:04:00Z',
    duration_seconds: 240,
    open: false,
  })
  assert.equal(incidentDuration(resolved, NOW), 240, 'the closed duration is authoritative')
  // A missing duration falls back to the timestamps; a malformed one is null.
  assert.equal(incidentDuration({ ...resolved, duration_seconds: null }, NOW), 240)
  assert.equal(incidentDuration({ ...resolved, duration_seconds: undefined, opened_at: null }, NOW), null)
})

test('incidentRows maps the document faithfully, including null timestamps', () => {
  const closed = incident({
    id: 7,
    resolved_at: '2026-10-19T00:04:00Z',
    acknowledged_at: '2026-10-19T00:03:00Z',
    duration_seconds: 240,
    class: 'config_error',
    result_class: 'config_error',
    open: false,
  })
  const rows = incidentRows([incident(), closed])

  assert.equal(rows.length, 2)
  assert.deepEqual(rows[0], {
    id: 12,
    state: 'open',
    resource: { id: 'api', kind: 'monitor' },
    opened: OPENED,
    resolved: null,
    acked: false,
    class: 'target_unreachable',
    resultClass: 'unreachable',
    durationSeconds: null,
  })
  assert.equal(rows[1].state, 'resolved')
  assert.equal(rows[1].resolved, '2026-10-19T00:04:00Z')
  assert.equal(rows[1].acked, true)
  assert.equal(rows[1].durationSeconds, 240)
  assert.equal(rows[1].resultClass, 'config_error')

  // A document without the explicit flag is classified by its timestamps, and
  // a missing resource/class is rendered as absent rather than invented.
  const bare = incidentRows([{ id: 3, opened_at: OPENED }, { id: 4, opened_at: OPENED, resolved_at: null }])
  assert.equal(bare[0].state, 'open')
  assert.equal(bare[0].resource, null)
  assert.equal(bare[0].class, '')
  assert.equal(bare[1].state, 'open')
  assert.deepEqual(incidentRows(null), [])
  assert.deepEqual(incidentRows(undefined), [])
})

test('incidentSummary counts open, resolved and acknowledged incidents', () => {
  const closed = incident({ id: 1, resolved_at: '2026-10-19T00:01:00Z', open: false })
  const acked = incident({ id: 2, acknowledged_at: '2026-10-19T00:02:00Z' })
  const summary = incidentSummary([closed, acked, incident({ id: 3 })])
  assert.deepEqual(summary, { open: 2, resolved: 1, acknowledged: 1 })
  assert.deepEqual(incidentSummary([]), { open: 0, resolved: 0, acknowledged: 0 })
  assert.deepEqual(incidentSummary(null), { open: 0, resolved: 0, acknowledged: 0 })
})

test('free text is bounded to 200 characters with an explicit ellipsis (§13)', () => {
  const long = 'x'.repeat(MAX_DIAGNOSTIC_LENGTH + 50)
  const capped = boundedDiagnostic(long)
  assert.equal(capped.length, MAX_DIAGNOSTIC_LENGTH)
  assert.ok(capped.endsWith('...'))
  assert.equal(boundedDiagnostic('  short cause  '), 'short cause')
  assert.equal(boundedDiagnostic(''), '')
  assert.equal(boundedDiagnostic(null), '')
  assert.equal(boundedDiagnostic('tiny', 8), 'tiny')
  assert.equal(boundedDiagnostic('0123456789', 8), '01234...')
})

// ---------------------------------------------------------------------------
// Background refresh state
// ---------------------------------------------------------------------------

const ROWS = [incident()]
const READY = { status: 'ready', incidents: ROWS, error: null, refreshing: false, refreshError: null }

test('a background refresh start keeps the rows on screen', () => {
  const started = incidentRefresh(READY, { type: 'start', background: true })
  assert.equal(started.status, 'ready')
  assert.deepEqual(started.incidents, ROWS)
  assert.equal(started.refreshing, true)
  assert.equal(started.refreshError, null)

  // The input is not mutated by any branch.
  assert.equal(READY.refreshing, false)
  assert.equal(READY.incidents, ROWS)
})

test('a failed background refresh keeps the rows and records the error', () => {
  const started = incidentRefresh(READY, { type: 'start', background: true })
  const failed = incidentRefresh(started, {
    type: 'failure',
    background: true,
    kind: 'error',
    error: 'gateway timeout',
  })
  assert.equal(failed.status, 'ready', 'the rows are still the last good answer')
  assert.deepEqual(failed.incidents, ROWS)
  assert.equal(failed.refreshing, false)
  assert.deepEqual(failed.refreshError, { kind: 'error', error: 'gateway timeout' })

  const denied = incidentRefresh(started, { type: 'failure', background: true, kind: 'denied', error: '403' })
  assert.deepEqual(denied.incidents, ROWS, 'a denied refresh does not drop the rows either')
  assert.equal(denied.refreshError.kind, 'denied')
})

test('a foreground load (selection change or acknowledgement) blanks the rows', () => {
  const started = incidentRefresh(READY, { type: 'start' })
  assert.equal(started.status, 'loading')
  assert.deepEqual(started.incidents, [], 'the loading state does not show another resource rows')
  assert.equal(started.refreshing, false)
  assert.equal(started.refreshError, null)

  const failed = incidentRefresh(READY, { type: 'failure', kind: 'denied', error: '403' })
  assert.equal(failed.status, 'denied')
  assert.deepEqual(failed.incidents, [])
  assert.equal(failed.error, '403')
  assert.equal(failed.refreshError, null)
})

test('a successful refresh replaces the rows and clears the previous refresh error', () => {
  const stale = { ...READY, refreshError: { kind: 'error', error: 'old failure' } }
  const next = incidentRefresh(stale, { type: 'success', incidents: [incident({ id: 99 })] })
  assert.equal(next.status, 'ready')
  assert.equal(next.incidents.length, 1)
  assert.equal(next.incidents[0].id, 99)
  assert.equal(next.refreshError, null)
  assert.equal(next.refreshing, false)
  assert.equal(next.error, null)

  const empty = incidentRefresh(READY, { type: 'success', incidents: [] })
  assert.equal(empty.status, 'empty')
  assert.deepEqual(empty.incidents, [])

  const reset = incidentRefresh(READY, { type: 'reset' })
  assert.deepEqual(reset, { status: 'empty', incidents: [], error: null, refreshing: false, refreshError: null })
})

// ---------------------------------------------------------------------------
// Global open incidents (#/incidents, §9d)
// ---------------------------------------------------------------------------
//
// These helpers are new for Phase 9, so they are imported per test: a missing
// export then reports as one failed test instead of a module-link crash that
// would hide every other row.

async function globalIncidents() {
  return import('./incidents.js')
}

test('globalIncidentRows sorts open first, then newest opened_at, with id desc breaking ties', async () => {
  const { globalIncidentRows } = await globalIncidents()
  assert.equal(typeof globalIncidentRows, 'function', 'incidents.js must export globalIncidentRows')

  const rows = [
    { id: 1, resource: { id: 'a', kind: 'monitor' }, opened_at: '2026-10-18T00:00:00Z', resolved_at: null, open: true },
    { id: 4, resource: { id: 'b', kind: 'monitor' }, opened_at: '2026-10-19T02:00:00Z', resolved_at: null, open: true },
    { id: 2, resource: { id: 'c', kind: 'group' }, opened_at: '2026-10-19T03:00:00Z', resolved_at: '2026-10-19T04:00:00Z', open: false },
    { id: 9, resource: { id: 'd', kind: 'monitor' }, opened_at: '2026-10-17T00:00:00Z', resolved_at: '2026-10-17T01:00:00Z', open: false },
    { id: 5, resource: { id: 'e', kind: 'monitor' }, opened_at: '2026-10-19T02:00:00Z', resolved_at: null, open: true },
  ]
  const originalOrder = rows.map((row) => row.id)

  const sorted = globalIncidentRows(rows)

  assert.deepEqual(
    sorted.map((row) => row.id),
    [5, 4, 1, 2, 9],
    'open newest first (id desc on equal timestamps), then resolved newest first',
  )
  assert.deepEqual(rows.map((row) => row.id), originalOrder, 'the helper is pure: the input order is untouched')
  assert.deepEqual(sorted.map((row) => row.id).sort(), originalOrder.slice().sort(), 'no row is dropped or duplicated')
})

test('globalIncidentRows infers openness from timestamps and handles an empty document', async () => {
  const { globalIncidentRows } = await globalIncidents()

  const rows = [
    { id: 1, opened_at: '2026-10-19T00:00:00Z', resolved_at: '2026-10-19T01:00:00Z' },
    { id: 2, opened_at: '2026-10-19T02:00:00Z', resolved_at: null },
    { id: 3, opened_at: 'not a date', resolved_at: null, open: true },
  ]
  assert.deepEqual(globalIncidentRows(rows).map((row) => row.id), [2, 3, 1])

  for (const bad of [undefined, null, {}, 'nope', 42]) {
    assert.deepEqual(globalIncidentRows(bad), [], `${JSON.stringify(bad)} has no rows`)
  }
  assert.deepEqual(globalIncidentRows([]), [])
})

test('canAcknowledge is true only for an open incident that is not acknowledged yet', async () => {
  const { canAcknowledge } = await globalIncidents()
  assert.equal(typeof canAcknowledge, 'function', 'incidents.js must export canAcknowledge')

  assert.equal(canAcknowledge({ id: 1, open: true, acknowledged_at: null }), true)
  assert.equal(canAcknowledge({ id: 1, open: true }), true)
  assert.equal(canAcknowledge({ id: 1, open: true, acknowledged_at: '2026-10-19T00:01:00Z' }), false)
  assert.equal(canAcknowledge({ id: 1, open: false, acknowledged_at: null }), false, 'a resolved incident cannot be acked')
  assert.equal(canAcknowledge({ id: 1, state: 'open', acked: false }), true, 'a mapped row works too')
  assert.equal(canAcknowledge({ id: 1, state: 'open', acked: true }), false)
  assert.equal(canAcknowledge({ id: 1, state: 'resolved' }), false)
  assert.equal(canAcknowledge(null), false)
  assert.equal(canAcknowledge(undefined), false)
})

test('applyAcknowledged returns a new array with the ack applied and the pending flag cleared', async () => {
  const { applyAcknowledged } = await globalIncidents()
  assert.equal(typeof applyAcknowledged, 'function', 'incidents.js must export applyAcknowledged')

  const rows = [
    { id: 1, open: true, acknowledged_at: null, acking: true },
    { id: 2, open: true, acknowledged_at: null },
  ]
  const at = '2026-10-19T05:00:00Z'

  const next = applyAcknowledged(rows, 1, at)
  assert.notEqual(next, rows, 'the result is a new array')
  assert.deepEqual(next[0], { id: 1, open: true, acknowledged_at: at, acking: false })
  assert.deepEqual(next[1], rows[1], 'other rows are unchanged')
  assert.equal(rows[0].acknowledged_at, null, 'the input is not mutated')
  assert.equal(rows[0].acking, true)

  const byString = applyAcknowledged(rows, '2', at)
  assert.equal(byString[1].acknowledged_at, at, 'ids match across number/string')

  // A mapped row also gets its boolean acknowledgement state flipped.
  const mapped = applyAcknowledged([{ id: 3, state: 'open', acked: false, acking: true }], 3, at)
  assert.deepEqual(mapped[0], { id: 3, state: 'open', acked: true, acking: false, acknowledged_at: at })

  const unknown = applyAcknowledged(rows, 99, at)
  assert.deepEqual(unknown, rows, 'an unknown id changes nothing')
  assert.notEqual(unknown, rows)

  assert.deepEqual(applyAcknowledged(null, 1, at), [])
  assert.deepEqual(applyAcknowledged(undefined, 1, at), [])
})
