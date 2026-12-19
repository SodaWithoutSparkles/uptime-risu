// Final Phase 5 verification (tester): the panel must never claim to have
// verified a WEIGHTED verdict from inconsistent weight evidence. The three
// falsifying shapes are sums that exceed the total, a weights map that does not
// sum to the reported total, and a listed child with no weight.

import test from 'node:test'
import assert from 'node:assert/strict'

import { groupDecision, groupDecisionLine } from './store.js'

function group(overrides = {}) {
  return {
    id: 'w',
    name: 'w',
    policy: 'weighted',
    quorum_threshold: 4,
    degraded_floor: 1,
    tolerate_degraded: null,
    up_children: 2,
    degraded_children: 0,
    down_children: 1,
    unknown_children: 0,
    children: ['a', 'b', 'c'],
    weights: { a: 3, b: 1, c: 1 },
    available_weight: 4,
    unknown_weight: 0,
    total_weight: 5,
    state: 'UP',
    ...overrides,
  }
}

// Fallback cases: the sums and weights alone would make the panel verify UP, so
// only the consistency check can stop it.
const INCONSISTENT = [
  {
    name: 'available + unknown exceed the total',
    g: group({ available_weight: 6, unknown_weight: 1, total_weight: 5 }),
  },
  {
    name: 'the weights map does not sum to total_weight',
    g: group({ total_weight: 9 }),
  },
  {
    name: 'a listed child has no weight',
    g: group({ weights: { a: 3, b: 1 } }),
  },
]

for (const { name, g } of INCONSISTENT) {
  test(`inconsistent weight evidence is unverified: ${name}`, () => {
    const d = groupDecision(g)
    assert.equal(d.verified, false, `${name}: panel must not verify`)
    assert.equal(d.decidedBy, 'unavailable', `${name}: verdict explanation must be unavailable`)
    // The reported state is authoritative and is still shown, but not as a
    // verified conclusion.
    assert.equal(d.state, g.state)
    assert.match(groupDecisionLine(g), /cannot be verified here/)
  })
}

test('consistent weight evidence still verifies a WEIGHTED verdict', () => {
  // Control: the same document with every sum and weight present and agreeing
  // is verifiable, so the failures above are not a blanket refusal.
  const d = groupDecision(group())
  assert.equal(d.verified, true)
  assert.equal(d.decidedBy, 'quorum')
  assert.equal(d.state, 'UP')
})
