// group-tolerance.test.mjs — the panel's local resolution of the §6.4 degraded
// budget (§6.2, §6.4, spec decision 3, D9).
//
// The API keeps transmitting the configured `tolerate_degraded` verbatim, so an
// omitted setting arrives as `null`. The daemon, however, applies `0` for `ANY`
// and unlimited for every other policy (`eval.effectiveTolerance`). A panel that
// renders `null` as "unlimited" for an `ANY` group describes a budget the
// daemon never used, and one that never fires the "exceeded" badge hides the
// reason an `ANY` group reports `DEGRADED`. These cases pin the resolution, the
// badge, and its agreement with `groupDecision`.

import test from 'node:test'
import assert from 'node:assert/strict'

import { effectiveTolerance, groupDecision, toleranceStatus } from './store.js'

function group(overrides = {}) {
  return {
    id: 'g',
    name: 'g',
    policy: 'any',
    quorum_threshold: 3,
    degraded_floor: 1,
    tolerate_degraded: null,
    up_children: 3,
    degraded_children: 0,
    down_children: 0,
    unknown_children: 0,
    state: 'UP',
    ...overrides,
  }
}

test('an omitted tolerate_degraded is 0 for ANY and unlimited for every other policy', () => {
  // The wire value the API sends for an unset key.
  assert.equal(effectiveTolerance(group({ policy: 'any', tolerate_degraded: null })), 0)
  assert.equal(effectiveTolerance(group({ policy: 'all', tolerate_degraded: null })), null)
  assert.equal(effectiveTolerance(group({ policy: 'quorum', tolerate_degraded: null })), null)
  assert.equal(effectiveTolerance(group({ policy: 'weighted', tolerate_degraded: null })), null)
})

test('an absent tolerate_degraded resolves like an API-shaped null', () => {
  // A document that omits the key entirely is the same omission: ANY gets the
  // policy default 0, every other policy stays unlimited.
  const without = (overrides) => {
    const g = group(overrides)
    delete g.tolerate_degraded
    return g
  }
  assert.equal(effectiveTolerance(without({ policy: 'any' })), 0)
  assert.equal(effectiveTolerance(without({ policy: 'all' })), null)

  const any = toleranceStatus(without({ policy: 'any', up_children: 2, degraded_children: 1, state: 'DEGRADED' }))
  assert.equal(any.budget, 0)
  assert.equal(any.defaulted, true)
  assert.equal(any.visible, true, 'the row must show the effective 0 even without the wire key')
  assert.equal(any.exceeded, true, 'the badge must fire for an ANY group whose key is absent')

  const all = toleranceStatus(without({ policy: 'all', up_children: 1, degraded_children: 2 }))
  assert.equal(all.budget, null)
  assert.equal(all.visible, false, 'unlimited with no key has nothing to display')
  assert.equal(all.exceeded, false)
})

test('explicit values win over the ANY default, including an explicit 0', () => {
  assert.equal(effectiveTolerance(group({ policy: 'any', tolerate_degraded: 2 })), 2)
  assert.equal(effectiveTolerance(group({ policy: 'any', tolerate_degraded: 0 })), 0)
  assert.equal(effectiveTolerance(group({ policy: 'all', tolerate_degraded: 0 })), 0)
  assert.equal(effectiveTolerance(group({ policy: 'quorum', tolerate_degraded: 4 })), 4)
})

test('the row is visible for null, explicit 0 and explicit 1 alike', () => {
  for (const configured of [null, 0, 1]) {
    const status = toleranceStatus(group({ tolerate_degraded: configured }))
    assert.equal(status.visible, true, `tolerate_degraded ${configured}: the row must be shown`)
    assert.equal(status.defaulted, configured === null)
    assert.equal(status.budget, configured === null ? 0 : configured)
  }
})

test('ANY with an omitted budget fires the badge when a degraded child exceeds the effective 0', () => {
  const g = group({ tolerate_degraded: null, up_children: 2, degraded_children: 1, state: 'DEGRADED' })

  const status = toleranceStatus(g)
  assert.equal(status.budget, 0)
  assert.equal(status.defaulted, true, 'the row must say the 0 is the policy default, not an explicit setting')
  assert.equal(status.exceeded, true)
  assert.equal(status.over, 1)
})

test('ANY with an omitted budget and no degraded children does not fire the badge', () => {
  const status = toleranceStatus(group({ tolerate_degraded: null, up_children: 3, degraded_children: 0 }))
  assert.equal(status.budget, 0)
  assert.equal(status.defaulted, true)
  assert.equal(status.exceeded, false)
})

test('ANY with an explicit budget is judged against that budget, not the default', () => {
  const within = toleranceStatus(
    group({ tolerate_degraded: 1, up_children: 2, degraded_children: 1, state: 'DEGRADED' }),
  )
  assert.equal(within.budget, 1)
  assert.equal(within.defaulted, false)
  assert.equal(within.exceeded, false)

  const over = toleranceStatus(
    group({ tolerate_degraded: 1, up_children: 1, degraded_children: 2, state: 'DEGRADED' }),
  )
  assert.equal(over.budget, 1)
  assert.equal(over.defaulted, false)
  assert.equal(over.exceeded, true)
  assert.equal(over.over, 1)
})

test('other policies with an omitted budget stay unlimited and never fire the badge', () => {
  for (const policy of ['all', 'quorum', 'weighted']) {
    const status = toleranceStatus(
      group({ policy, tolerate_degraded: null, up_children: 1, degraded_children: 2, state: 'DEGRADED' }),
    )
    assert.equal(status.budget, null, `${policy}: an omitted budget is unlimited`)
    assert.equal(status.defaulted, false, `${policy}: unlimited is not an ANY default`)
    assert.equal(status.exceeded, false, `${policy}: unlimited cannot be exceeded`)
    assert.equal(status.over, 0)
  }
})

test('an explicit 0 on a non-ANY policy is strict, unlike an omission', () => {
  const status = toleranceStatus(
    group({ policy: 'all', tolerate_degraded: 0, up_children: 2, degraded_children: 1, state: 'DEGRADED' }),
  )
  assert.equal(status.budget, 0)
  assert.equal(status.defaulted, false)
  assert.equal(status.exceeded, true)
  assert.equal(status.over, 1)
})

test('missing child counts are not judged, even when the budget is 0', () => {
  const withoutCounts = group({ tolerate_degraded: null, degraded_children: undefined })
  delete withoutCounts.up_children
  const status = toleranceStatus(withoutCounts)
  assert.equal(status.budget, 0)
  assert.equal(status.exceeded, false, 'a document without child counts carries no evidence of an exceedance')
})

test('the resolved budget agrees with the decision the panel explains for ANY', () => {
  const g = group({ tolerate_degraded: null, up_children: 2, degraded_children: 1, state: 'DEGRADED' })
  const decision = groupDecision(g)

  assert.equal(decision.decidedBy, 'tolerance')
  assert.match(decision.reason, /tolerate_degraded 0\b/)
  assert.equal(effectiveTolerance(g), 0)
})
