// latency.test.mjs — the latency projection of the check results, checked
// without a browser. The chart is React/SVG, but this rule is pure data:
// failed checks are gaps, not 0 ms points.

import test from 'node:test'
import assert from 'node:assert/strict'

import { latencySamples, latencySegments } from './latency.js'

test('the projection keeps successful measurements, including a real 0 ms, and drops failures', () => {
  const results = [
    { at: '2026-11-02T00:00:03Z', ok: true, latency_ms: 30 },
    { at: '2026-11-02T00:00:01Z', ok: true, latency_ms: 0 }, // sub-millisecond: kept
    { at: '2026-11-02T00:00:02Z', ok: false, latency_ms: 0 }, // failed: gap, not 0
    { at: '2026-11-02T00:00:04Z', ok: true, latency_ms: '5' }, // non-numeric: dropped
    { at: '2026-11-02T00:00:05Z', ok: true, latency_ms: 50 },
    { at: '2026-11-02T00:00:06Z', ok: true, latency_ms: null }, // absent: dropped
  ]

  assert.deepEqual(latencySamples(results), [
    { at: Date.parse('2026-11-02T00:00:01Z'), latency: 0 },
    { at: Date.parse('2026-11-02T00:00:03Z'), latency: 30 },
    { at: Date.parse('2026-11-02T00:00:05Z'), latency: 50 },
  ])

  // The failed check's 0 must not sneak in beside the legitimate one.
  assert.equal(latencySamples(results).filter((s) => s.latency === 0).length, 1)

  // A skipped row splits the line: the failed check at :02 and the
  // non-numeric row at :04 each end a run, so no polyline bridges them.
  assert.deepEqual(latencySegments(results), [
    [{ at: Date.parse('2026-11-02T00:00:01Z'), latency: 0 }],
    [{ at: Date.parse('2026-11-02T00:00:03Z'), latency: 30 }],
    [{ at: Date.parse('2026-11-02T00:00:05Z'), latency: 50 }],
  ])
})

test('the projection tolerates absent or malformed input and keeps ok unset as an observation', () => {
  assert.deepEqual(latencySamples(null), [])
  assert.deepEqual(latencySamples(undefined), [])
  assert.deepEqual(latencySamples([]), [])
  assert.deepEqual(latencySegments('nope'), [])

  const at = '2026-11-02T00:00:01Z'
  // A row without `ok` predates the field being projected; the measurement is
  // still shown. A NaN/invalid timestamp cannot be placed on the x-axis.
  assert.deepEqual(latencySamples([{ at, latency_ms: 7 }, { at: 'not a time', latency_ms: 9 }]), [
    { at: Date.parse(at), latency: 7 },
  ])
})

// ---------------------------------------------------------------------------
// Zero-baseline domain (§4.4)
// ---------------------------------------------------------------------------

test('latencyDomain keeps a zero baseline and floors the top to 1 ms (§4.4)', async () => {
  const { latencyDomain } = await import('./latency.js')
  assert.equal(typeof latencyDomain, 'function', 'latency.js must export latencyDomain')

  assert.deepEqual(latencyDomain([2, 3]), { lo: 0, hi: 3 })
  assert.deepEqual(latencyDomain([]), { lo: 0, hi: 1 })
  assert.deepEqual(latencyDomain(null), { lo: 0, hi: 1 })

  // The chart holds `{ at, latency }` samples; both input shapes project alike.
  assert.deepEqual(latencyDomain([{ latency: 2 }, { latency: 3 }]), { lo: 0, hi: 3 })
  // A genuine 0 ms sample stays at the baseline; the top is still floored to 1.
  assert.deepEqual(latencyDomain([{ latency: 0 }]), { lo: 0, hi: 1 })
  assert.deepEqual(latencyDomain([{ latency: 0 }, { latency: 5 }]), { lo: 0, hi: 5 })
})

test('latencyDomain ignores the samples the sampler drops (§4.4)', async () => {
  const { latencyDomain } = await import('./latency.js')
  // Compose with latencySamples so a failed check and an absent latency are
  // dropped before the domain is computed, exactly as the chart plots them.
  const results = [
    { at: '2026-11-02T00:00:01Z', ok: true, latency_ms: 2 },
    { at: '2026-11-02T00:00:02Z', ok: false, latency_ms: 0 },
    { at: '2026-11-02T00:00:03Z', ok: true, latency_ms: null },
    { at: '2026-11-02T00:00:04Z', ok: true, latency_ms: 4 },
  ]
  assert.deepEqual(latencyDomain(latencySamples(results)), { lo: 0, hi: 4 })
  assert.deepEqual(
    latencyDomain(latencySamples([{ at: '2026-11-02T00:00:01Z', ok: false, latency_ms: 99 }])),
    { lo: 0, hi: 1 },
  )
})
