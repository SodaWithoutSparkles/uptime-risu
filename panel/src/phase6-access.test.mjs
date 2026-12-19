// phase6-access.test.mjs — the authenticated panel's tolerance of Phase 6
// server-filtered snapshots (§11.4, §16 Phase 6).
//
// Three server shapes must not be rendered as contradictions:
//   * `weights_complete: false` with null weight sums (weight evidence withheld);
//   * `withheld_children > 0` (counts are over visible children only, and must
//     not be recomputed into a claim of completeness);
//   * the status-only projection, which omits policy, thresholds and counts.

import test from 'node:test'
import assert from 'node:assert/strict'

import {
  applySnapshot,
  applyTransition,
  buildTree,
  emptyState,
  groupDecision,
  groupDecisionLine,
  probeEntry,
  summarise,
} from './store.js'
import { withheldResources } from './format.js'
import { publicStatusModel } from './publicStatus.js'

function weightedGroup(overrides = {}) {
  return {
    id: 'w',
    name: 'w',
    state: 'UP',
    policy: 'weighted',
    quorum_threshold: 5,
    degraded_floor: 1,
    tolerate_degraded: null,
    up_children: 2,
    degraded_children: 0,
    down_children: 0,
    unknown_children: 0,
    children: ['a', 'b'],
    weights: { a: 3, b: 2 },
    available_weight: 5,
    unknown_weight: 0,
    total_weight: 5,
    weights_complete: true,
    withheld_children: 0,
    ...overrides,
  }
}

test('weights_complete:false is evidence withheld, not an unverified verdict', () => {
  const group = weightedGroup({
    weights_complete: false,
    withheld_children: 2,
    available_weight: null,
    unknown_weight: null,
    total_weight: null,
  })
  const decision = groupDecision(group)
  assert.equal(decision.decidedBy, 'withheld')
  assert.equal(decision.withheld, true)
  assert.equal(decision.verified, false)
  assert.equal(decision.state, 'UP')
  assert.match(decision.reason, /evidence withheld/)

  const line = groupDecisionLine(group)
  assert.match(line, /evidence withheld/)
  assert.doesNotMatch(line, /does not follow/)
  assert.doesNotMatch(line, /unverified/)
})

test('a filtered non-weighted group does not claim its visible counts are complete', () => {
  const group = {
    id: 'g',
    name: 'g',
    state: 'UP',
    policy: 'all',
    quorum_threshold: 2,
    degraded_floor: 1,
    up_children: 2,
    degraded_children: 0,
    down_children: 0,
    unknown_children: 0,
    children: ['a', 'b'],
    withheld_children: 3,
  }
  const decision = groupDecision(group)
  assert.equal(decision.decidedBy, 'withheld')
  assert.equal(decision.withheld, true)
  assert.match(decision.reason, /3 unpublished child resources/)
  assert.match(groupDecisionLine(group), /evidence withheld/)
})

test('the status-only projection (no policy/thresholds/counts) is reduced, not contradictory', () => {
  const reduced = {
    id: 'g',
    name: 'g',
    state: 'DEGRADED',
    published: true,
    children: ['api'],
    withheld_children: 0,
  }
  const decision = groupDecision(reduced)
  assert.equal(decision.reduced, true)
  assert.equal(decision.decidedBy, 'unavailable')
  assert.equal(decision.verified, false)
  assert.equal(decision.state, 'DEGRADED')
  assert.match(decision.reason, /filtered for this token/)
  assert.doesNotMatch(groupDecisionLine(reduced), /does not follow/)

  // buildTree and summarise tolerate the same reduced rows.
  const snapshot = {
    monitors: [{ id: 'api', name: 'api', state: 'UP', published: true, enabled: true }],
    groups: [reduced],
  }
  const tree = buildTree(snapshot)
  assert.equal(tree.index.get('group:g').group.withheld_children, 0)
  const summary = summarise(snapshot)
  assert.equal(summary.monitors.total, 1)
  assert.equal(summary.groups.total, 1)
})

test('withheld groups keep the server counts; a transition does not recompute them', () => {
  const snapshot = {
    probe: { id: 'edge-1', name: 'edge-1' },
    monitors: [
      { id: 'm-a', name: 'm-a', state: 'UP', enabled: true },
      { id: 'm-b', name: 'm-b', state: 'DOWN', enabled: true },
    ],
    groups: [
      {
        id: 'g',
        name: 'g',
        state: 'UP',
        policy: 'all',
        children: ['m-a', 'm-b'],
        up_children: 9,
        down_children: 0,
        unknown_children: 0,
        degraded_children: 0,
        withheld_children: 4,
        weights_complete: false,
      },
    ],
  }

  let state = applySnapshot(emptyState(), snapshot)
  state = applyTransition(
    state,
    'edge-1',
    { resource_kind: 'monitor', resource_id: 'm-a', to_state: 'DOWN' },
    1,
  )
  const group = probeEntry(state, 'edge-1').snapshot.groups[0]
  assert.equal(group.up_children, 9, 'the server count is kept, not rebuilt from visible children')
  assert.equal(group.down_children, 0)
  assert.equal(group.counts_source, undefined, 'no client-rebuilt claim is made')
})

test('a status-only group gains no counts from a live transition', () => {
  const snapshot = {
    probe: { id: 'edge-1', name: 'edge-1' },
    monitors: [{ id: 'api', name: 'api', state: 'UP', enabled: true, published: true }],
    groups: [{ id: 'g', name: 'g', state: 'UP', published: true, children: ['api'], withheld_children: 0 }],
  }
  let state = applySnapshot(emptyState(), snapshot)
  state = applyTransition(
    state,
    'edge-1',
    { resource_kind: 'monitor', resource_id: 'api', to_state: 'DOWN' },
    2,
  )
  const group = probeEntry(state, 'edge-1').snapshot.groups[0]
  for (const key of ['up_children', 'down_children', 'unknown_children', 'degraded_children']) {
    assert.equal(key in group, false, `${key} must stay absent in the reduced projection`)
  }
  assert.equal(group.counts_source, undefined)
})

test('the public view never names a withheld resource', () => {
  const model = publicStatusModel(
    {
      probe: { name: 'edge-1' },
      generated_at: null,
      monitors: [{ id: 'api', name: 'api', state: 'UP' }],
      groups: [{ id: 'web', name: 'Web', state: 'UP', children: ['api'], withheld_children: 2 }],
    },
    1000,
  )
  const web = model.groups.find((g) => g.id === 'web')
  assert.equal(web.withheldLabel, withheldResources(2))
  assert.equal(web.withheldLabel, '2 unpublished resources')
  // The group's published children are named; nothing else is.
  assert.deepEqual(web.children, ['api'])
})
