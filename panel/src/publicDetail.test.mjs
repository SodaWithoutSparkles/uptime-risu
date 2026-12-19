// publicDetail.test.mjs — the public drill-down's pure projection.
//
// The public incident document is deliberately thin (D9.2): an id, a state and
// three timestamps/durations. These tests pin the rendered shape so a future
// daemon field cannot leak into the anonymous page by accident.

import test from 'node:test'
import assert from 'node:assert/strict'

import {
  nextSequence,
  oldestUpdate,
  publicFreshness,
  publicIncidentRows,
  publicIncidentSummary,
  shouldApply,
} from './publicDetail.js'

const NOW = Date.parse('2026-10-19T00:05:00Z')
const OPENED = '2026-10-19T00:00:00Z'
const RESOLVED = '2026-10-19T00:04:00Z'

function doc(incidents) {
  return { incidents }
}

test('an open public incident is as old as its opened_at against the panel clock', () => {
  const rows = publicIncidentRows(
    doc([
      {
        id: 3,
        state: 'open',
        opened_at: OPENED,
        resolved_at: null,
        duration_s: 999,
        error: 'probe https://internal.example/?token=abc',
        metadata: { secret: true },
        result_class: 'unreachable',
        acknowledged_at: '2026-10-19T00:01:00Z',
      },
    ]),
    NOW,
  )

  assert.equal(rows.length, 1)
  assert.deepEqual(rows[0], {
    id: 3,
    state: 'open',
    openedAt: OPENED,
    resolvedAt: null,
    durationS: 300,
    openedText: '2026-10-19 00:00:00Z',
    resolvedText: '—',
    durationText: '5m',
  })
  assert.deepEqual(
    Object.keys(rows[0]).sort(),
    ['durationS', 'durationText', 'id', 'openedAt', 'openedText', 'resolvedAt', 'resolvedText', 'state'],
    'the public row carries exactly the display keys',
  )
  for (const diagnostic of ['error', 'metadata', 'result_class', 'acknowledged_at', 'cause', 'resource']) {
    assert.equal(diagnostic in rows[0], false, `${diagnostic} must never reach the public row`)
  }
})

test('a resolved public incident reports the daemon duration and its resolution', () => {
  const rows = publicIncidentRows(
    doc([
      { id: 7, state: 'resolved', opened_at: OPENED, resolved_at: RESOLVED, duration_s: 240 },
      // A document without duration_s still has both timestamps to derive it from.
      { id: 8, state: 'resolved', opened_at: OPENED, resolved_at: RESOLVED },
    ]),
    NOW,
  )

  assert.deepEqual(rows[0], {
    id: 7,
    state: 'resolved',
    openedAt: OPENED,
    resolvedAt: RESOLVED,
    durationS: 240,
    openedText: '2026-10-19 00:00:00Z',
    resolvedText: '2026-10-19 00:04:00Z',
    durationText: '4m',
  })
  assert.equal(rows[1].durationS, 240, 'a missing duration_s falls back to the timestamps')
  assert.equal(rows[1].state, 'resolved')
})

test('the public state is explicit when present and inferred from resolved_at otherwise', () => {
  const rows = publicIncidentRows(
    doc([
      { id: 1, opened_at: OPENED, resolved_at: null },
      { id: 2, opened_at: OPENED, resolved_at: RESOLVED },
      // An open row without a parseable opened_at falls back to the reported age.
      { id: 3, state: 'open', opened_at: 'not a date', resolved_at: null, duration_s: 42 },
    ]),
    NOW,
  )

  assert.deepEqual(
    rows.map((row) => row.state),
    ['open', 'resolved', 'open'],
  )
  assert.equal(rows[2].durationS, 42)
  assert.equal(rows[2].openedText, '—')
})

test('a malformed public document projects to no rows', () => {
  for (const bad of [undefined, null, {}, { incidents: null }, { incidents: {} }, { incidents: 'nope' }, 'nope', 42]) {
    assert.deepEqual(publicIncidentRows(bad, NOW), [], `${JSON.stringify(bad)} has no public incidents`)
  }
  assert.deepEqual(publicIncidentRows(doc([]), NOW), [])
})

test('publicIncidentSummary counts the two public states', () => {
  const rows = publicIncidentRows(
    doc([
      { id: 1, state: 'open', opened_at: OPENED, resolved_at: null },
      { id: 2, state: 'resolved', opened_at: OPENED, resolved_at: RESOLVED, duration_s: 240 },
      { id: 3, state: 'open', opened_at: OPENED, resolved_at: null },
    ]),
    NOW,
  )
  assert.deepEqual(publicIncidentSummary(rows), { open: 2, resolved: 1 })
  assert.deepEqual(publicIncidentSummary([]), { open: 0, resolved: 0 })
  assert.deepEqual(publicIncidentSummary(null), { open: 0, resolved: 0 })
})

// D10.10: the anonymous page polls, so the age of the last successful update is
// the only thing standing between a stale "UP" and a visitor. The threshold is
// strict: 45 s old is still fresh, one millisecond more is stale.
test('a public page reports the age of its last successful update', () => {
  assert.deepEqual(publicFreshness(NOW, NOW + 12_000), { text: 'updated 12s ago', stale: false })
  assert.deepEqual(publicFreshness(NOW, NOW + 45_000), { text: 'updated 45s ago', stale: false })
  assert.deepEqual(publicFreshness(NOW, NOW + 45_001), { text: 'updated 45s ago', stale: true })
  assert.deepEqual(publicFreshness(NOW, NOW + 90_000), { text: 'updated 1m30s ago', stale: true })
})

test('a public page with no successful update shows a dash and is not called stale', () => {
  for (const missing of [null, undefined, NaN, Infinity, -Infinity, '']) {
    assert.deepEqual(
      publicFreshness(missing, NOW),
      { text: '—', stale: false },
      `${String(missing)} is not a timestamp`,
    )
  }
})

test('clock skew never renders a negative age, and an unusable clock is not staleness', () => {
  // A browser clock behind the probe reports an age in the future; the panel
  // clamps it to zero rather than printing "updated -0s ago".
  assert.deepEqual(publicFreshness(NOW, NOW - 5_000), { text: 'updated 0s ago', stale: false })
  // No usable clock is "freshness unknown", not "stale": false alarms are worse.
  assert.deepEqual(publicFreshness(NOW, NaN), { text: 'updated 0s ago', stale: false })
})

// The three public surfaces refresh independently, so the page can be as old as
// its oldest one. A resource request that has failed for a minute must not be
// covered up by history and incidents that keep answering.
test('the page is as fresh as its oldest successfully-updated surface', () => {
  assert.deepEqual(
    oldestUpdate({ resource: NOW - 60_000, history: NOW - 2_000, incidents: NOW - 1_000 }, NOW),
    { text: 'updated 1m ago', stale: true },
    'a stale resource is not hidden by fresh history and incidents',
  )
  assert.deepEqual(
    oldestUpdate({ resource: NOW - 3_000, history: NOW - 2_000, incidents: NOW - 1_000 }, NOW),
    { text: 'updated 3s ago', stale: false },
  )
})

test('oldestUpdate ignores surfaces that have never updated and dashes with none', () => {
  // A null surface is "no answer yet", not time zero: it must not be the oldest.
  assert.deepEqual(oldestUpdate({ resource: null, history: NOW - 2_000, incidents: null }, NOW), {
    text: 'updated 2s ago',
    stale: false,
  })
  assert.deepEqual(oldestUpdate({ resource: null, history: NOW - 50_000, incidents: null }, NOW), {
    text: 'updated 50s ago',
    stale: true,
  })
  for (const empty of [null, undefined, {}, { resource: null, history: null, incidents: null }]) {
    assert.deepEqual(oldestUpdate(empty, NOW), { text: '—', stale: false }, `${JSON.stringify(empty)} has no update`)
  }
})

// D11.6: the page polls, so replies can arrive out of order. A slow initial UP
// answer must not land after a newer DOWN answer and be stamped as fresh.
test('a request token only advances its own surface', () => {
  const start = { resource: 0, history: 0, incidents: 0 }
  const once = nextSequence(start, 'resource')
  assert.deepEqual(once, { resource: 1, history: 0, incidents: 0 })
  assert.deepEqual(start, { resource: 0, history: 0, incidents: 0 }, 'the old map is not mutated')
  const twice = nextSequence(once, 'resource')
  assert.deepEqual(twice, { resource: 2, history: 0, incidents: 0 })
  assert.deepEqual(nextSequence(twice, 'history'), { resource: 2, history: 1, incidents: 0 })
})

test('a request token starts at one when the map has no usable number', () => {
  for (const bad of [undefined, null, {}, { resource: null }, { resource: NaN }, { resource: '3' }]) {
    assert.equal(nextSequence(bad, 'resource').resource, 1, `${JSON.stringify(bad)} has no resource token`)
  }
})

test('a reply applies when it is newer than the last applied reply', () => {
  // D12.4: the rule is "newer than the last APPLIED", not "the newest started".
  // 15 s poll, 20 s answers: request 2 has already left when answer 1 lands.
  let next = { resource: 0, history: 0, incidents: 0 }
  let applied = { resource: 0, history: 0, incidents: 0 }
  const ask = () => {
    next = nextSequence(next, 'history')
    return next.history
  }
  const arrive = (seq) => {
    if (!shouldApply(seq, applied.history)) return null
    applied = { ...applied, history: seq }
    return seq
  }

  const first = ask()
  const second = ask()
  assert.equal(applied.history, 0, 'nothing has applied while both requests are in flight')
  assert.equal(arrive(first), 1, 'the slow answer is accepted even though a newer request started')
  assert.equal(arrive(second), 2, 'the next answer in order applies')
  assert.equal(arrive(first), null, 'a duplicate late answer is not re-applied')
})

test('a late reply older than or equal to the last applied reply is discarded', () => {
  assert.equal(shouldApply(1, 2), false, 'a late older reply never overwrites a newer applied one')
  assert.equal(shouldApply(2, 2), false, 'a reply already applied is not applied twice')
  // Zero and non-integers are "no request", not the oldest request.
  assert.equal(shouldApply(0, 0), false)
  for (const bad of [undefined, null, NaN, Infinity, '2', 2.5]) {
    assert.equal(shouldApply(bad, 1), false, `${String(bad)} is not a sequence`)
  }
  for (const bad of [undefined, null, NaN, Infinity, '1', -1]) {
    assert.equal(shouldApply(2, bad), true, `${String(bad)} applied reads as nothing applied`)
  }
})

test('after a reset only replies to post-reset requests apply', () => {
  // A resource change or a manual retry bumps every surface past anything in
  // flight and marks that point applied: pre-reset replies are discarded even
  // if they arrive after the reset. The counters stay monotonic.
  const next = { resource: 5, history: 3, incidents: 0 }
  let applied = { resource: 2, history: 3, incidents: 0 }
  // Reset: the bump advances next, and applied moves up to it.
  const reset = {}
  for (const surface of ['resource', 'history', 'incidents']) {
    reset[surface] = nextSequence(next, surface)[surface]
  }
  applied = { ...reset }
  assert.equal(shouldApply(4, applied.resource), false, 'a pre-reset reply is discarded')
  assert.equal(shouldApply(5, applied.resource), false, 'the reply to the request that was in flight is discarded')
  assert.equal(shouldApply(6, applied.resource), false, 'the bump itself is already applied')
  assert.equal(shouldApply(7, applied.resource), true, 'the first post-reset request applies')
  assert.equal(shouldApply(1, applied.history), false, 'history restarts from its bumped token, not from one')
  assert.equal(shouldApply(1, applied.incidents), false, 'the bump itself is already applied on an untouched surface')
  assert.equal(shouldApply(2, applied.incidents), true, 'the first post-reset request on an untouched surface applies')
  assert.deepEqual(reset, { resource: 6, history: 4, incidents: 1 }, 'the bump only advances its own surface')
})
