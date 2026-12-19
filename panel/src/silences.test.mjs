// silences.test.mjs — the silence form and listing, projected without a browser.
//
// The daemon validates too (400/404), but the panel should not send a request it
// already knows is invalid: these helpers are the client-side mirror of §9.1
// (positive minutes, 90-day cap, 200-byte reason) and the table's row shape.

import test from 'node:test'
import assert from 'node:assert/strict'

import {
  MAX_SILENCE_MINUTES,
  MAX_SILENCE_REASON_BYTES,
  formatRemaining,
  minutesToDuration,
  silenceRows,
  validateSilenceForm,
} from './silences.js'

const NOW = Date.parse('2026-10-19T00:00:00Z')
const VALID = { kind: 'monitor', id: 'api', minutes: 60, reason: '' }

test('minutesToDuration writes the daemon duration string and rejects out-of-range values', () => {
  assert.equal(MAX_SILENCE_MINUTES, 129_600, '90 days of minutes')
  assert.equal(minutesToDuration(1), '1m')
  assert.equal(minutesToDuration(60), '60m')
  assert.equal(minutesToDuration('90'), '90m', 'a form value is accepted')
  assert.equal(minutesToDuration(MAX_SILENCE_MINUTES), '129600m')

  for (const bad of [0, -1, 1.5, '1.5', '', '  ', 'abc', null, undefined, MAX_SILENCE_MINUTES + 1, NaN, Infinity]) {
    assert.equal(minutesToDuration(bad), '', `${JSON.stringify(bad)} has no duration string`)
  }
})

test('validateSilenceForm accepts a complete form and the documented boundaries', () => {
  assert.deepEqual(validateSilenceForm(VALID), { ok: true, errors: {} })
  assert.deepEqual(
    validateSilenceForm({ kind: 'group', id: 'cluster-eu', minutes: 1, reason: '' }),
    { ok: true, errors: {} },
    'one minute is the lower bound',
  )
  assert.deepEqual(
    validateSilenceForm({ ...VALID, minutes: MAX_SILENCE_MINUTES }),
    { ok: true, errors: {} },
    '90 days is the upper bound',
  )
  assert.deepEqual(
    validateSilenceForm({ ...VALID, minutes: '90' }),
    { ok: true, errors: {} },
    'the form passes its value as a string',
  )
  assert.deepEqual(
    validateSilenceForm({ ...VALID, reason: 'x'.repeat(MAX_SILENCE_REASON_BYTES) }),
    { ok: true, errors: {} },
    '200 ASCII bytes is allowed',
  )
  assert.deepEqual(
    validateSilenceForm({ ...VALID, reason: 'é'.repeat(100) }),
    { ok: true, errors: {} },
    '200 UTF-8 bytes is allowed, even when it is fewer characters',
  )
})

test('validateSilenceForm names every invalid field and only those', () => {
  const cases = [
    [{ ...VALID, kind: '' }, ['kind']],
    [{ ...VALID, kind: 'team' }, ['kind']],
    [{ ...VALID, id: '' }, ['id']],
    [{ ...VALID, id: '   ' }, ['id']],
    [{ ...VALID, minutes: 0 }, ['minutes']],
    [{ ...VALID, minutes: -5 }, ['minutes']],
    [{ ...VALID, minutes: 1.5 }, ['minutes']],
    [{ ...VALID, minutes: 'abc' }, ['minutes']],
    [{ ...VALID, minutes: '' }, ['minutes']],
    [{ ...VALID, minutes: MAX_SILENCE_MINUTES + 1 }, ['minutes']],
    [{ ...VALID, reason: 'x'.repeat(MAX_SILENCE_REASON_BYTES + 1) }, ['reason']],
    [{ ...VALID, reason: 'é'.repeat(101) }, ['reason']],
    [{ ...VALID, kind: 'nope', id: '', minutes: 0 }, ['id', 'kind', 'minutes']],
  ]

  for (const [form, expected] of cases) {
    const result = validateSilenceForm(form)
    assert.equal(result.ok, false, `${JSON.stringify(form)} must not pass validation`)
    assert.deepEqual(Object.keys(result.errors).sort(), expected, `${JSON.stringify(form)} reports ${expected}`)
    for (const key of expected) {
      assert.equal(typeof result.errors[key], 'string')
      assert.ok(result.errors[key].length > 0, `${key} has a message`)
    }
  }

  // An absent form reports every required field; an empty reason stays valid.
  assert.deepEqual(Object.keys(validateSilenceForm(null).errors).sort(), ['id', 'kind', 'minutes'])
})

test('formatRemaining is compact and treats until as exclusive', () => {
  assert.equal(formatRemaining('2026-10-19T00:59:00Z', NOW), 'in 59m')
  assert.equal(formatRemaining('2026-10-19T00:00:30Z', NOW), 'in 30s')
  assert.equal(formatRemaining('2026-10-19T01:00:00Z', NOW), 'in 1h')
  assert.equal(formatRemaining('2026-10-19T02:30:00Z', NOW), 'in 2h30m')
  assert.equal(formatRemaining('2026-10-19T00:00:00Z', NOW), 'expired', 'until equal to now is already inactive')
  assert.equal(formatRemaining('2026-10-18T23:59:00Z', NOW), 'expired')

  assert.equal(formatRemaining(null, NOW), '—')
  assert.equal(formatRemaining('', NOW), '—')
  assert.equal(formatRemaining('not a date', NOW), '—')
  assert.equal(formatRemaining('2026-10-19T00:59:00Z', null), '—')
})

test('silenceRows maps the listing into the table shape and friendly text', () => {
  const listing = {
    silences: [
      {
        id: 5,
        resource: { id: 'api', kind: 'monitor' },
        created_at: '2026-10-18T23:00:00Z',
        until: '2026-10-19T01:00:00Z',
        reason: 'deploy',
        active: true,
      },
      {
        id: 6,
        resource: { id: 'cluster-eu', kind: 'group' },
        created_at: '2026-10-17T00:00:00Z',
        until: '2026-10-18T00:00:00Z',
        reason: '',
        active: false,
      },
      {
        // An older daemon (or a hand-made document) without `active`: derive it
        // from until vs the panel's clock. Until is exclusive.
        id: 7,
        resource: { id: 'web', kind: 'monitor' },
        until: '2026-10-19T01:00:00Z',
      },
      { id: 8 },
    ],
  }

  const rows = silenceRows(listing, NOW)

  assert.equal(rows.length, 4)
  assert.deepEqual(rows[0], {
    id: 5,
    resourceKind: 'monitor',
    resourceId: 'api',
    untilText: '2026-10-19 01:00:00Z',
    reason: 'deploy',
    active: true,
  })
  assert.deepEqual(Object.keys(rows[0]).sort(), ['active', 'id', 'reason', 'resourceId', 'resourceKind', 'untilText'])
  assert.equal(rows[1].resourceKind, 'group')
  assert.equal(rows[1].untilText, '2026-10-18 00:00:00Z')
  assert.equal(rows[1].active, false)
  assert.equal(rows[2].active, true, 'active is derived when the document omits it')
  assert.deepEqual(rows[3], {
    id: 8,
    resourceKind: '',
    resourceId: '',
    untilText: '—',
    reason: '',
    active: false,
  })
})

test('an open list stops counting a cached active silence at its deadline', () => {
  const doc = {
    silences: [
      { id: 1, active: true, until: '2026-10-19T00:01:00Z' },
      { id: 2, active: true, until: '2026-10-19T00:02:00Z' },
    ],
  }
  const active = (now) => silenceRows(doc, now).filter((row) => row.active).map((row) => row.id)
  assert.deepEqual(active(NOW + 59_999), [1, 2])
  assert.deepEqual(active('2026-10-19T00:01:00Z'), [2])
  assert.deepEqual(active(NOW + 120_000), [])
})

test('silenceRows tolerates a malformed listing', () => {
  for (const bad of [undefined, null, {}, { silences: null }, { silences: {} }, { silences: 'nope' }, 'nope', 42]) {
    assert.deepEqual(silenceRows(bad, NOW), [], `${JSON.stringify(bad)} has no silences`)
  }
  assert.deepEqual(silenceRows({ silences: [] }, NOW), [])
})
