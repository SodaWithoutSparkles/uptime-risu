// group-decision.test.mjs — the WEIGHTED branch of `groupDecision` (§6.2, §6.4,
// §12.1). The panel can verify a WEIGHTED verdict only from the snapshot's own
// weight sums (`weights`/`available_weight`/`unknown_weight`/`total_weight`,
// §10.2); an older probe reports none, and then the panel must say so instead of
// inventing arithmetic.
//
// These cases drive the decision from child states and weights through a small
// reference implementation of §6.2's WEIGHTED table, then assert that
// `groupDecision` arrives at the same state and names the same rule.

import test from 'node:test'
import assert from 'node:assert/strict'

import { groupDecision, groupDecisionLine } from './store.js'

// db-a carries the same weight as the two others together: a verdict driven by
// weights must follow it and not the child count.
const WEIGHTS = { 'db-a': 2, 'db-b': 1, 'db-c': 1 } // Σw = 4
const UNIT = { a: 1, b: 1, c: 1 } // Σw = 3, every child as one unit

function makeGroup({ states, weights = WEIGHTS, quorum, floor, tolerate = null, state }) {
  const counts = { up: 0, degraded: 0, down: 0, unknown: 0 }
  let availableWeight = 0
  let unknownWeight = 0
  for (const [id, st] of Object.entries(states)) {
    const w = weights[id] ?? 1
    switch (st) {
      case 'UP':
        counts.up += 1
        availableWeight += w
        break
      case 'DEGRADED':
        counts.degraded += 1
        availableWeight += w
        break
      case 'UNKNOWN':
        counts.unknown += 1
        unknownWeight += w
        break
      case 'DOWN':
        counts.down += 1
        break
      default:
        break
    }
  }
  const totalWeight = Object.values(weights).reduce((sum, w) => sum + w, 0)
  return {
    id: 'w',
    name: 'w',
    policy: 'weighted',
    quorum_threshold: quorum,
    degraded_floor: floor,
    tolerate_degraded: tolerate,
    up_children: counts.up,
    degraded_children: counts.degraded,
    down_children: counts.down,
    unknown_children: counts.unknown,
    weights,
    available_weight: availableWeight,
    unknown_weight: unknownWeight,
    total_weight: totalWeight,
    state,
  }
}

// §6.2's WEIGHTED table plus §6.4's tolerance pass, applied to the child states.
function referenceWeighted({ states, weights = WEIGHTS, quorum, floor, tolerate = null }) {
  let availableWeight = 0
  let unknownWeight = 0
  let degraded = 0
  for (const [id, st] of Object.entries(states)) {
    const w = weights[id] ?? 1
    if (st === 'UP' || st === 'DEGRADED') availableWeight += w
    if (st === 'UNKNOWN') unknownWeight += w
    if (st === 'DEGRADED') degraded += 1
  }
  const k = quorum
  const f = floor > 0 ? floor : 1
  let state
  let decidedBy
  if (k > 0 && availableWeight >= k) {
    state = 'UP'
    decidedBy = 'quorum'
  } else if (k > 0 && availableWeight + unknownWeight >= k) {
    state = 'UNKNOWN'
    decidedBy = 'unknown'
  } else if (availableWeight >= f) {
    state = 'DEGRADED'
    decidedBy = 'floor'
  } else if (availableWeight + unknownWeight >= f) {
    state = 'UNKNOWN'
    decidedBy = 'unknown'
  } else {
    state = 'DOWN'
    decidedBy = 'floor'
  }
  if (state === 'UP' && tolerate !== null && degraded > tolerate) {
    state = 'DEGRADED'
    decidedBy = 'tolerance'
  }
  return { state, decidedBy }
}

const CASES = [
  {
    name: 'quorum in weight units',
    states: { 'db-a': 'UP', 'db-b': 'UP', 'db-c': 'DOWN' },
    quorum: 3,
    floor: 1,
  },
  {
    name: 'quorum with a DEGRADED child counting as available',
    states: { 'db-a': 'UP', 'db-b': 'DEGRADED', 'db-c': 'DOWN' },
    quorum: 3,
    floor: 1,
  },
  {
    name: 'DEGRADED between the weight floor and the weight quorum',
    states: { 'db-a': 'UP', 'db-b': 'DOWN', 'db-c': 'UNKNOWN' },
    quorum: 4,
    floor: 1,
  },
  {
    name: 'DOWN below the weight floor',
    states: { 'db-a': 'UP', 'db-b': 'DOWN', 'db-c': 'DOWN' },
    quorum: 4,
    floor: 3,
  },
  {
    name: 'UNKNOWN when the UNKNOWN weight could still reach the quorum',
    states: { 'db-a': 'UP', 'db-b': 'UNKNOWN', 'db-c': 'DOWN' },
    quorum: 3,
    floor: 1,
  },
  {
    name: 'UNKNOWN when the UNKNOWN weight could still reach the floor',
    states: { a: 'UP', b: 'UNKNOWN', c: 'DOWN' },
    weights: UNIT,
    quorum: 3,
    floor: 2,
  },
  {
    name: 'F == T collapses the band to UP',
    states: { a: 'UP', b: 'UP', c: 'DOWN' },
    weights: UNIT,
    quorum: 2,
    floor: 2,
  },
  {
    name: 'F == T collapses the band to UNKNOWN',
    states: { a: 'UP', b: 'UP', c: 'UNKNOWN' },
    weights: UNIT,
    quorum: 3,
    floor: 3,
  },
  {
    name: 'F == T collapses the band to DOWN, never DEGRADED',
    states: { a: 'UP', b: 'UP', c: 'DOWN' },
    weights: UNIT,
    quorum: 3,
    floor: 3,
  },
  {
    name: 'tolerance exceeded turns the weight quorum UP into DEGRADED',
    states: { 'db-a': 'UP', 'db-b': 'DEGRADED', 'db-c': 'DOWN' },
    quorum: 2,
    floor: 1,
    tolerate: 0,
  },
  {
    name: 'tolerance not exceeded keeps the weight quorum UP',
    states: { 'db-a': 'UP', 'db-b': 'DEGRADED', 'db-c': 'DOWN' },
    quorum: 2,
    floor: 1,
    tolerate: 1,
  },
]

test('a WEIGHTED verdict is verified from the snapshot weight sums (§6.2, §12.1)', () => {
  for (const c of CASES) {
    const expected = referenceWeighted(c)
    const d = groupDecision(makeGroup({ ...c, state: expected.state }))
    assert.equal(d.state, expected.state, `${c.name}: state`)
    assert.equal(d.decidedBy, expected.decidedBy, `${c.name}: rule`)
    assert.equal(d.verified, true, `${c.name}: the sums in the snapshot explain the state`)
  }
})

test('the WEIGHTED reason states the sums and their unit (Σw, weight units)', () => {
  const up = groupDecision(
    makeGroup({ states: { 'db-a': 'UP', 'db-b': 'UP', 'db-c': 'DOWN' }, quorum: 3, floor: 1, state: 'UP' }),
  )
  assert.match(up.reason, /Σw 3\/3/)
  assert.match(up.reason, /weight units/)

  const degraded = groupDecision(
    makeGroup({ states: { 'db-a': 'UP', 'db-b': 'DOWN', 'db-c': 'UNKNOWN' }, quorum: 4, floor: 1, state: 'DEGRADED' }),
  )
  assert.match(degraded.reason, /Σw 2/)

  const down = groupDecision(
    makeGroup({ states: { 'db-a': 'UP', 'db-b': 'DOWN', 'db-c': 'DOWN' }, quorum: 4, floor: 3, state: 'DOWN' }),
  )
  assert.match(down.reason, /Σw 2/)

  const tolerance = groupDecision(
    makeGroup({
      states: { 'db-a': 'UP', 'db-b': 'DEGRADED', 'db-c': 'DOWN' },
      quorum: 2,
      floor: 1,
      tolerate: 0,
      state: 'DEGRADED',
    }),
  )
  assert.equal(tolerance.decidedBy, 'tolerance')
  assert.match(tolerance.reason, /tolerate_degraded 0/)
  assert.match(tolerance.reason, /Σw 3\/2/)
})

test('a WEIGHTED group whose state does not follow from its sums is unverified', () => {
  // The sums say DEGRADED; the snapshot reports UP. The reported state stands,
  // but the panel must not claim to have explained it.
  const d = groupDecision(
    makeGroup({ states: { 'db-a': 'UP', 'db-b': 'DOWN', 'db-c': 'UNKNOWN' }, quorum: 4, floor: 1, state: 'UP' }),
  )
  assert.equal(d.decidedBy, 'floor')
  assert.equal(d.verified, false)
  assert.match(groupDecisionLine(makeGroup({
    states: { 'db-a': 'UP', 'db-b': 'DOWN', 'db-c': 'UNKNOWN' },
    quorum: 4,
    floor: 1,
    state: 'UP',
  })), /does not follow from these/)
})

test('an older WEIGHTED snapshot without weight sums stays unverified', () => {
  const base = {
    id: 'w',
    name: 'w',
    policy: 'weighted',
    quorum_threshold: 7,
    degraded_floor: 1,
    tolerate_degraded: null,
    up_children: 2,
    degraded_children: 0,
    down_children: 0,
    unknown_children: 0,
    state: 'UP',
  }

  // No sums at all.
  const absent = groupDecision(base)
  assert.equal(absent.decidedBy, 'unavailable')
  assert.equal(absent.verified, false)
  assert.match(absent.reason, /child weights are not in the snapshot/)

  // A zero total carries no weight evidence either.
  const zero = groupDecision({ ...base, available_weight: 0, unknown_weight: 0, total_weight: 0 })
  assert.equal(zero.decidedBy, 'unavailable')
  assert.equal(zero.verified, false)

  // A partial set of sums cannot be trusted: all three must be present.
  const partial = groupDecision({ ...base, available_weight: 2, unknown_weight: 0 })
  assert.equal(partial.decidedBy, 'unavailable')
  assert.equal(partial.verified, false)

  // The fallback line never claims verification.
  assert.equal(groupDecisionLine(base), `UP — ${absent.reason}`)
})

test('the other policies are untouched by the weight sums', () => {
  const quorum = groupDecision({
    state: 'UP',
    policy: 'quorum',
    quorum_threshold: 2,
    degraded_floor: 1,
    up_children: 2,
    degraded_children: 0,
    down_children: 0,
    unknown_children: 0,
    available_weight: 9,
    unknown_weight: 9,
    total_weight: 9,
  })
  assert.equal(quorum.decidedBy, 'quorum')
  assert.match(quorum.reason, /available children/)
})

test('inconsistent weight evidence is never used to verify a WEIGHTED verdict', () => {
  const base = makeGroup({
    states: { 'db-a': 'UP', 'db-b': 'UP', 'db-c': 'DOWN' },
    quorum: 4,
    floor: 1,
    state: 'DEGRADED',
  })

  // The weights map sums to 4, but total_weight claims 9.
  const wrongTotal = groupDecision({ ...base, total_weight: 9 })
  assert.equal(wrongTotal.decidedBy, 'unavailable')
  assert.equal(wrongTotal.verified, false)

  // Available and unknown together exceed the total: the sums contradict
  // themselves.
  const overCounted = groupDecision({ ...base, available_weight: 9, unknown_weight: 2, total_weight: 4 })
  assert.equal(overCounted.decidedBy, 'unavailable')
  assert.equal(overCounted.verified, false)

  // A listed child has no weight in the map.
  const missingWeight = groupDecision({
    ...base,
    weights: { 'db-a': 2, 'db-b': 1 },
  })
  assert.equal(missingWeight.decidedBy, 'unavailable')
  assert.equal(missingWeight.verified, false)
})
