// phase5-weighted-verify.test.mjs — independent Phase 5 verification of the
// panel's WEIGHTED branch (§6.2, §6.2.1, §6.4, §12.1).
//
// This file is written from docs/development/spec.md's WEIGHTED table alone. It contains its
// own reference evaluator and cross-checks `groupDecision` over a full matrix of
// (available/unknown/total/threshold/floor/tolerance) derived from every child
// state vector. It also mutates the reference's branch order (floor rows before
// the UNKNOWN rows) and shows the panel disagrees with that mutation on at least
// one case, so the check is sensitive to the row order §6.2 requires.

import test from 'node:test'
import assert from 'node:assert/strict'

import { groupDecision } from './store.js'

// ---------------------------------------------------------------------------
// Independent reference: §6.2's WEIGHTED table, then §6.4's tolerance pass.
// ---------------------------------------------------------------------------

// referenceWeighted returns the state AND the rule name, using exactly the row
// order of §6.2:
//   Σw(available) >= T            -> UP
//   Σw(available + unknown) >= T  -> UNKNOWN
//   Σw(available) >= F            -> DEGRADED
//   Σw(available + unknown) >= F  -> UNKNOWN
//   otherwise                     -> DOWN
function referenceWeighted({ available, unknown, total, threshold, floor, tolerate, degraded }) {
  const T = threshold
  const F = floor > 0 ? floor : 1
  let state
  let decidedBy
  if (T > 0 && available >= T) {
    state = 'UP'
    decidedBy = 'quorum'
  } else if (T > 0 && available + unknown >= T) {
    state = 'UNKNOWN'
    decidedBy = 'unknown'
  } else if (available >= F) {
    state = 'DEGRADED'
    decidedBy = 'floor'
  } else if (available + unknown >= F) {
    state = 'UNKNOWN'
    decidedBy = 'unknown'
  } else {
    state = 'DOWN'
    decidedBy = 'floor'
  }
  // §6.4: only lowers UP, never manufactures a verdict.
  if (state === 'UP' && tolerate !== null && degraded > tolerate) {
    state = 'DEGRADED'
    decidedBy = 'tolerance'
  }
  // `total` is part of the matrix (the panel uses it to decide verifiability);
  // it does not enter the state.
  void total
  return { state, decidedBy }
}

// mutatedWeighted swaps the UNKNOWN-before-floor order: it checks the floor row
// before the quorum-UNKNOWN row. §6.2's order forbids this; the panel must not
// agree with it.
function mutatedWeighted({ available, unknown, threshold, floor }) {
  const T = threshold
  const F = floor > 0 ? floor : 1
  if (T > 0 && available >= T) return 'UP'
  if (available >= F) return 'DEGRADED'
  if (T > 0 && available + unknown >= T) return 'UNKNOWN'
  if (available + unknown >= F) return 'UNKNOWN'
  return 'DOWN'
}

const STATES = ['UP', 'DEGRADED', 'DOWN', 'UNKNOWN']

// cartesian returns every child-state vector for the given member ids.
function cartesian(ids) {
  let out = [[]]
  for (let i = 0; i < ids.length; i++) {
    const next = []
    for (const prefix of out) {
      for (const s of STATES) next.push([...prefix, s])
    }
    out = next
  }
  return out
}

// makeGroup builds the snapshot shape `groupDecision` reads, with the three
// weight sums.
function makeGroup({ id, weights, vector, threshold, floor, tolerate, state }) {
  const counts = { up: 0, degraded: 0, down: 0, unknown: 0 }
  let available = 0
  let unknown = 0
  let total = 0
  const ids = Object.keys(weights)
  for (let i = 0; i < ids.length; i++) {
    const w = weights[ids[i]]
    total += w
    switch (vector[i]) {
      case 'UP':
        counts.up += 1
        available += w
        break
      case 'DEGRADED':
        counts.degraded += 1
        available += w
        break
      case 'UNKNOWN':
        counts.unknown += 1
        unknown += w
        break
      case 'DOWN':
        counts.down += 1
        break
    }
  }
  return {
    id,
    name: id,
    policy: 'weighted',
    quorum_threshold: threshold,
    degraded_floor: floor,
    tolerate_degraded: tolerate,
    up_children: counts.up,
    degraded_children: counts.degraded,
    down_children: counts.down,
    unknown_children: counts.unknown,
    weights,
    available_weight: available,
    unknown_weight: unknown,
    total_weight: total,
    state,
  }
}

// WEIGHT configs: mixed, all-default and single-child shapes.
const WEIGHT_SETS = [
  { name: 'mixed', weights: { a: 3, b: 1, c: 1 } },
  { name: 'unit', weights: { a: 1, b: 1, c: 1 } },
  { name: 'two', weights: { a: 2, b: 1 } },
  { name: 'single', weights: { a: 1 } },
  { name: 'wide', weights: { a: 1, b: 2, c: 3, d: 1 } },
]

const TOLERANCES = [null, 0, 1, 2]

test('a WEIGHTED verdict follows §6.2 + §6.4 for every present-sum case', () => {
  let cases = 0
  for (const set of WEIGHT_SETS) {
    const ids = Object.keys(set.weights)
    const total = Object.values(set.weights).reduce((s, w) => s + w, 0)
    for (const vector of cartesian(ids)) {
      for (let threshold = 1; threshold <= total; threshold++) {
        // floor 0 means "unset" (default 1); 1..threshold includes F == T.
        for (let floor = 0; floor <= threshold; floor++) {
          for (const tolerate of TOLERANCES) {
            const group = makeGroup({ id: 'w', weights: set.weights, vector, threshold, floor, tolerate, state: 'UP' })
            const degraded = group.degraded_children
            const ref = referenceWeighted({
              available: group.available_weight,
              unknown: group.unknown_weight,
              total: group.total_weight,
              threshold,
              floor,
              tolerate,
              degraded,
            })
            const d = groupDecision({ ...group, state: ref.state })
            assert.equal(d.state, ref.state, `${set.name} ${vector} T=${threshold} F=${floor} tol=${tolerate}: state`)
            assert.equal(d.decidedBy, ref.decidedBy, `${set.name} ${vector} T=${threshold} F=${floor} tol=${tolerate}: rule`)
            assert.equal(d.verified, true, `${set.name} ${vector} T=${threshold} F=${floor} tol=${tolerate}: must verify`)
            cases++
          }
        }
      }
    }
  }
  assert.ok(cases > 20000, `expected a large matrix, ran ${cases}`)
})

test('the mutated row order disagrees with the panel at least once', () => {
  let disagreements = 0
  let panelUnverified = 0
  for (const set of WEIGHT_SETS) {
    const ids = Object.keys(set.weights)
    const total = Object.values(set.weights).reduce((s, w) => s + w, 0)
    for (const vector of cartesian(ids)) {
      for (let threshold = 1; threshold <= total; threshold++) {
        for (let floor = 1; floor <= threshold; floor++) {
          const group = makeGroup({ id: 'w', weights: set.weights, vector, threshold, floor, tolerate: null, state: 'UP' })
          const correct = referenceWeighted({
            available: group.available_weight,
            unknown: group.unknown_weight,
            total: group.total_weight,
            threshold,
            floor,
            tolerate: null,
            degraded: group.degraded_children,
          })
          const mutated = mutatedWeighted({
            available: group.available_weight,
            unknown: group.unknown_weight,
            threshold,
            floor,
          })
          if (mutated !== correct.state) {
            disagreements++
            // Feed the mutated verdict to the panel: since the panel implements
            // §6.2's order, it must refuse to verify it.
            const d = groupDecision({ ...group, state: mutated })
            if (d.decidedBy === 'unavailable') throw new Error('sums were present')
            if (!d.verified) panelUnverified++
          }
        }
      }
    }
  }
  assert.ok(disagreements > 0, 'the mutated row order must differ from the correct order somewhere')
  assert.equal(panelUnverified, disagreements, 'the panel must reject every mutated verdict')

  // Concrete counterexample: unit weights, T=2, F=1, states [UP, UNKNOWN, DOWN].
  // available = 1, unknown = 1, so §6.2's order reaches the quorum-UNKNOWN row
  // (1+1 >= 2) and says UNKNOWN; the mutated order sees available >= F and says
  // DEGRADED. The panel must not verify the mutated verdict.
  const ce = makeGroup({
    id: 'w',
    weights: { a: 1, b: 1, c: 1 },
    vector: ['UP', 'UNKNOWN', 'DOWN'],
    threshold: 2,
    floor: 1,
    tolerate: null,
    state: 'DEGRADED', // the mutated verdict
  })
  assert.equal(
    mutatedWeighted({ available: ce.available_weight, unknown: ce.unknown_weight, threshold: 2, floor: 1 }),
    'DEGRADED',
  )
  const bad = groupDecision(ce)
  assert.equal(bad.decidedBy, 'unknown')
  assert.equal(bad.state, 'DEGRADED') // reported state stands
  assert.equal(bad.verified, false) // but the panel refuses to explain it
})

test('a WEIGHTED group without weight sums is unverified', () => {
  const base = {
    id: 'w',
    name: 'w',
    policy: 'weighted',
    quorum_threshold: 3,
    degraded_floor: 1,
    tolerate_degraded: null,
    up_children: 2,
    degraded_children: 0,
    down_children: 0,
    unknown_children: 1,
    state: 'UNKNOWN',
  }
  // Absent sums entirely.
  assert.equal(groupDecision(base).decidedBy, 'unavailable')
  assert.equal(groupDecision(base).verified, false)
  // A partial set cannot be trusted.
  assert.equal(groupDecision({ ...base, available_weight: 2, unknown_weight: 1 }).decidedBy, 'unavailable')
  // A zero total carries no weight evidence.
  assert.equal(
    groupDecision({ ...base, available_weight: 0, unknown_weight: 0, total_weight: 0 }).decidedBy,
    'unavailable',
  )
})

test('a WEIGHTED state that does not follow from the sums is unverified', () => {
  // The sums say DOWN (T=5, available=0, unknown=0); report UP instead.
  const group = makeGroup({
    id: 'w',
    weights: { a: 3, b: 1, c: 1 },
    vector: ['DOWN', 'DOWN', 'DOWN'],
    threshold: 5,
    floor: 1,
    tolerate: null,
    state: 'UP',
  })
  const d = groupDecision(group)
  assert.equal(d.state, 'UP') // the reported state stands
  assert.equal(d.verified, false)
})
