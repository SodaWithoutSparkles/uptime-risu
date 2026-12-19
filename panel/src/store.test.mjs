// store.test.mjs — the panel's pure logic, checked without a browser or a test
// framework: `node --test panel/src` uses Node's built-in runner, so the panel
// has no runtime or test dependency beyond React and Vite.
//
// The browser-level checks (SSE, resync, overdue, UNKNOWN rendering) are manual
// and listed in ../README.md; the coordinator runs those with the browser skill.

import test from 'node:test'
import assert from 'node:assert/strict'

import {
  Connection,
  applyEvent,
  applyResult,
  applySnapshot,
  applyTransition,
  buildTree,
  connectReason,
  emptyState,
  filterTree,
  formatExtras,
  groupDecision,
  groupDecisionLine,
  isPush,
  nextExpectedAt,
  overdue,
  probeIdOf,
  probeEntry,
  projectionLabel,
  recomputeGroupCounts,
  scheduleFresh,
  setConnection,
  setStreamOpen,
  snapshotAge,
  summarise,
} from './store.js'
import { availabilityText, coverageText } from './format.js'

const snapshot = () => ({
  probe: { id: 'edge-1', name: 'edge-1' },
  generated_at: '2026-10-19T00:00:00Z',
  monitors: [
    monitor('api', 'UP', { next_check_at: null }),
    monitor('db-a', 'UP'),
    monitor('db-b', 'DOWN'),
    monitor('db-c', 'UNKNOWN'),
  ],
  groups: [
    {
      id: 'db-cluster',
      name: 'Database cluster',
      state: 'DEGRADED',
      policy: 'any',
      tolerate_degraded: 0,
      degraded_floor: 1,
      degraded_children: 0,
      quorum_threshold: 3,
      up_children: 1,
      down_children: 1,
      unknown_children: 1,
      config_generation: 7,
      children: ['db-a', 'db-b', 'db-c'],
    },
    {
      id: 'web-stack',
      name: 'Web stack',
      state: 'DEGRADED',
      policy: 'all',
      tolerate_degraded: 0,
      degraded_floor: 2,
      degraded_children: 1,
      quorum_threshold: 2,
      up_children: 2,
      down_children: 0,
      unknown_children: 0,
      config_generation: 7,
      children: ['api', 'db-cluster'],
    },
  ],
})

function monitor(id, state, extra = {}) {
  return {
    id,
    name: id,
    state,
    result_class: state === 'UP' ? 'ok' : 'unreachable',
    last_check_at: '2026-10-18T23:59:30Z',
    next_check_at: '2026-10-19T00:00:30Z',
    latency_ms: 12,
    error: '',
    scheduler_lag_ms: 0,
    enabled: true,
    published: false,
    ...extra,
  }
}

// A two-level graph: `outer` lists a monitor and the group `inner`, and `inner`
// lists a disabled monitor and an EXCLUDED one, so the count rules (monitor and
// group children counted, disabled/EXCLUDED ignored, parent rebuilt) are all
// exercised at once.
function groupedSnapshot() {
  return {
    probe: { id: 'edge-1', name: 'edge-1' },
    generated_at: '2026-10-19T00:00:00Z',
    monitors: [
      monitor('m-a', 'UP'),
      monitor('m-b', 'DOWN'),
      monitor('m-off', 'UP', { enabled: false }),
      monitor('m-excl', 'EXCLUDED'),
    ],
    groups: [
      { id: 'inner', name: 'inner', state: 'UP', policy: 'all', children: ['m-a', 'm-b', 'm-off', 'm-excl'] },
      { id: 'outer', name: 'outer', state: 'UP', policy: 'all', children: ['inner', 'm-a'] },
    ],
  }
}

test('the store is keyed by probe id and falls back to local (D17)', () => {
  assert.equal(probeIdOf({ probe: { id: 'edge-1' } }), 'edge-1')
  assert.equal(probeIdOf({ probe: { id: '' } }), 'local')
  assert.equal(probeIdOf({}), 'local')

  const state = applySnapshot(emptyState(), snapshot())
  assert.deepEqual(Object.keys(state.probes), ['edge-1'])
  assert.equal(state.activeProbe, 'edge-1')
  assert.equal(probeEntry(state, 'edge-1').connection, Connection.Loading)

  // A second probe is additive: nothing about the first is restructured.
  const two = applySnapshot(state, { ...snapshot(), probe: { id: 'edge-2', name: 'edge-2' } })
  assert.deepEqual(Object.keys(two.probes).sort(), ['edge-1', 'edge-2'])
  assert.equal(probeEntry(two, 'edge-1').snapshot.probe.id, 'edge-1')
})

test('refresh follows a renamed probe even if its old stream closes later', () => {
  const before = applySnapshot(emptyState(), snapshot())
  const renamed = { ...snapshot(), probe: { id: 'edge-2' }, monitors: [monitor('new', 'DOWN')] }
  const after = setStreamOpen(applySnapshot(before, renamed), 'edge-1', false)
  assert.equal(after.activeProbe, 'edge-2')
  assert.equal(probeEntry(after, after.activeProbe).snapshot.monitors[0].id, 'new')
})

test('a snapshot is authoritative and keeps the event cursor', () => {
  let state = applySnapshot(emptyState(), snapshot())
  state = applyEvent(state, 'edge-1', {
    event: 'transition',
    id: 42,
    data: { resource_kind: 'monitor', resource_id: 'api', to_state: 'DOWN', at: '2026-10-19T00:00:01Z' },
  })
  assert.equal(probeEntry(state, 'edge-1').lastEventId, 42)

  state = applySnapshot(state, snapshot())
  assert.equal(probeEntry(state, 'edge-1').lastEventId, 42, 'refetch must not rewind the cursor')
  assert.equal(probeEntry(state, 'edge-1').snapshot.monitors[0].state, 'UP', 'the snapshot wins')
})

test('transitions are applied by id and deduplicated by id (§10.3)', () => {
  let state = applySnapshot(emptyState(), snapshot())
  const frame = {
    event: 'transition',
    id: 7,
    data: { resource_kind: 'monitor', resource_id: 'db-b', from_state: 'DOWN', to_state: 'UP', at: '2026-10-19T00:00:05Z' },
  }
  state = applyEvent(state, 'edge-1', frame)
  const after = probeEntry(state, 'edge-1')
  assert.equal(after.snapshot.monitors.find((m) => m.id === 'db-b').state, 'UP')
  assert.equal(after.eventsSeen, 1)

  // Replayed again (the replay and live paths overlap by design): applied once.
  state = applyEvent(state, 'edge-1', frame)
  assert.equal(probeEntry(state, 'edge-1').eventsSeen, 1)

  // An older id is ignored rather than applied out of order.
  state = applyEvent(state, 'edge-1', { event: 'transition', id: 3, data: { resource_kind: 'monitor', resource_id: 'db-b', to_state: 'DOWN' } })
  assert.equal(probeEntry(state, 'edge-1').snapshot.monitors.find((m) => m.id === 'db-b').state, 'UP')
})

test('a live monitor transition moves the parent group counts with it', () => {
  let state = applySnapshot(emptyState(), snapshot())
  state = applyTransition(
    state,
    'edge-1',
    { resource_kind: 'monitor', resource_id: 'db-b', to_state: 'UP', at: '2026-10-19T00:00:05Z' },
    9,
  )
  const cluster = probeEntry(state, 'edge-1').snapshot.groups.find((g) => g.id === 'db-cluster')
  assert.equal(cluster.up_children, 2)
  assert.equal(cluster.down_children, 0)
  assert.equal(cluster.unknown_children, 1)
  assert.equal(cluster.counts_source, 'client')
})

test('weighted explanations follow live child availability and unknowns', () => {
  const doc = snapshot()
  doc.groups.pop()
  const cluster = doc.groups[0]
  Object.assign(cluster, {
    policy: 'weighted', state: 'UP', quorum_threshold: 4, degraded_floor: 2,
    weights: { 'db-a': 4, 'db-b': 1, 'db-c': 1 }, weights_complete: true,
    available_weight: 4, unknown_weight: 1, total_weight: 6,
  })
  let state = applySnapshot(emptyState(), doc)
  for (const [kind, id, to, cursor] of [
    ['monitor', 'db-a', 'DOWN', 1],
    ['group', cluster.id, 'DOWN', 2],
    ['monitor', 'db-c', 'UP', 3],
  ]) {
    state = applyTransition(state, 'edge-1', { resource_kind: kind, resource_id: id, to_state: to }, cursor)
  }
  const group = probeEntry(state, 'edge-1').snapshot.groups[0]
  const decision = groupDecision(group)
  assert.equal(decision.verified, true, decision.reason)
  assert.equal(decision.decidedBy, 'floor')
  assert.equal(group.available_weight, 1)
  assert.equal(group.unknown_weight, 0)
})

test('retained events cannot revive disabled resources in the current snapshot', () => {
  const doc = snapshot()
  doc.groups.pop()
  Object.assign(doc.monitors[0], { enabled: false, state: 'EXCLUDED' })
  doc.groups[0].state = 'EXCLUDED'
  let state = applySnapshot(emptyState(), doc)
  state = applyTransition(state, 'edge-1', { resource_kind: 'monitor', resource_id: 'api', to_state: 'DOWN' }, 8)
  state = applyTransition(state, 'edge-1', { resource_kind: 'group', resource_id: 'db-cluster', to_state: 'DOWN' }, 9)
  const probe = probeEntry(state, 'edge-1')
  assert.equal(probe.lastEventId, 9)
  assert.equal(summarise(probe.snapshot).groups.down, 0)
  assert.equal(probe.snapshot.monitors[0].state, 'EXCLUDED')
  assert.equal(groupDecision(probe.snapshot.groups[0]).decidedBy, 'disabled')
})

test('a resync frame asks for a snapshot refetch (§10.3)', () => {
  let state = applySnapshot(emptyState(), snapshot())
  state = applyEvent(state, 'edge-1', { event: 'resync', id: null, data: { reason: 'replay_unavailable' } })
  const p = probeEntry(state, 'edge-1')
  assert.equal(p.needsSnapshot, true)
  assert.equal(p.resyncs, 1)
  assert.equal(p.resyncReason, 'replay_unavailable')
})

test('a resync refetch keeps a live stream live, and never revives a dropped one', () => {
  let state = applySnapshot(emptyState(), snapshot())
  state = setStreamOpen(state, 'edge-1', true)
  assert.equal(probeEntry(state, 'edge-1').connection, Connection.Live)

  state = applyEvent(state, 'edge-1', { event: 'resync', data: { reason: 'replay_unavailable' } })
  assert.equal(probeEntry(state, 'edge-1').connection, Connection.Reconnecting)
  state = applySnapshot(state, snapshot())
  assert.equal(probeEntry(state, 'edge-1').connection, Connection.Live, 'the stream never closed')
  assert.equal(probeEntry(state, 'edge-1').needsSnapshot, false)

  // A dropped stream stays dropped until it reopens, whatever the snapshot says.
  state = setStreamOpen(state, 'edge-1', false, 'interrupted')
  state = applySnapshot(state, snapshot())
  assert.equal(probeEntry(state, 'edge-1').connection, Connection.Reconnecting)
})

test('denial is a state, not a crash (Phase 3 denies every route)', () => {
  const state = setConnection(emptyState(), 'local', Connection.Denied, 'the probe denied the request (403)')
  const p = probeEntry(state, 'local')
  assert.equal(p.connection, Connection.Denied)
  assert.equal(p.snapshot, null)
  assert.match(p.error, /403/)
})

test('an unknown resource id in a transition is ignored', () => {
  const before = applySnapshot(emptyState(), snapshot())
  const after = applyTransition(before, 'edge-1', { resource_kind: 'monitor', resource_id: 'nope', to_state: 'DOWN' }, 11)
  assert.equal(probeEntry(after, 'edge-1').eventsSeen, 0)
})

test('the tree renders a shared dependency once per parent, marked shared', () => {
  const snap = snapshot()
  snap.groups[0].children = ['db-a', 'db-b']
  snap.groups[1].children = ['api', 'db-a']
  const tree = buildTree(snap)

  const dbA = tree.index.get('monitor:db-a')
  assert.deepEqual(
    dbA.parents.map((p) => p.id).sort(),
    ['db-cluster', 'web-stack'],
  )

  const rendered = []
  const walk = (nodes, parentId) => {
    for (const n of nodes) {
      rendered.push(`${parentId || 'root'}>${n.id}`)
      walk(n.children, n.id)
    }
  }
  walk(tree.roots, null)
  assert.ok(rendered.includes('db-cluster>db-a'))
  assert.ok(rendered.includes('web-stack>db-a'))
  assert.equal(rendered.filter((r) => r.endsWith('>db-a')).length, 2, 'once per parent, never merged')
  // db-c belongs to no group: a configured resource with no parent is a root,
  // not something to hide.
  assert.deepEqual(tree.roots.map((r) => r.id).sort(), ['db-c', 'db-cluster', 'web-stack'])
})

test('the tree survives a cycle and does not hang', () => {
  const snap = snapshot()
  snap.groups = [
    { id: 'a', name: 'a', state: 'UP', children: ['b'] },
    { id: 'b', name: 'b', state: 'UP', children: ['a'] },
  ]
  snap.monitors = []
  const tree = buildTree(snap)
  assert.ok(tree.roots.length >= 1, 'every node stays reachable')
  assert.equal(tree.nodeCount, 2)
})

test('the filter keeps matching nodes and their ancestors as context', () => {
  const tree = buildTree(snapshot())
  const hit = filterTree(tree.roots, 'db-b')
  assert.ok(hit.matched.has('monitor:db-b'))
  assert.ok(hit.context.has('group:db-cluster'))
  assert.equal(hit.query, 'db-b')
  assert.ok(filterTree(tree.roots, '   ').matched.size === 0, 'an empty filter is not applied')
})

test('nodeOpen lets an active filter open a matched node under a collapsed group (§4.3)', async () => {
  const { nodeOpen } = await import('./store.js')
  assert.equal(typeof nodeOpen, 'function', 'store.js must export nodeOpen')

  const filter = {
    query: 'web',
    matched: new Set(['monitor:web']),
    context: new Set(['group:cluster']),
  }
  // The group is explicitly collapsed, but the match below it must be reachable.
  assert.equal(nodeOpen('group:cluster', 0, { 'group:cluster': false }, filter), true)
  assert.equal(nodeOpen('monitor:web', 1, { 'group:cluster': false }, filter), true)

  // An unrelated branch has no match or context: it stays closed even though
  // its depth would otherwise default to open.
  assert.equal(nodeOpen('group:other', 0, { 'group:other': false }, filter), false)
  assert.equal(nodeOpen('monitor:other', 1, {}, filter), false)
})

test('nodeOpen honours the explicit toggle when the filter is empty (§4.3)', async () => {
  const { nodeOpen } = await import('./store.js')
  const noFilter = { query: '', matched: new Set(), context: new Set() }

  assert.equal(nodeOpen('group:g', 0, { 'group:g': false }, noFilter), false, 'collapsed by the user')
  assert.equal(nodeOpen('group:g', 2, { 'group:g': true }, noFilter), true, 'expanded by the user')
  // With no explicit intent the first two levels open by default.
  assert.equal(nodeOpen('monitor:m', 0, {}, noFilter), true)
  assert.equal(nodeOpen('monitor:m', 1, {}, noFilter), true)
  assert.equal(nodeOpen('monitor:m', 2, {}, noFilter), false)
})

test('group decisions name the threshold or the floor that decided (§6.2.1, §12.1)', () => {
  const quorum = groupDecision({
    state: 'UP',
    policy: 'quorum',
    quorum_threshold: 2,
    degraded_floor: 1,
    up_children: 2,
    degraded_children: 0,
    down_children: 1,
    unknown_children: 0,
  })
  assert.equal(quorum.decidedBy, 'quorum')
  assert.equal(quorum.verified, true)
  assert.match(
    groupDecisionLine({
      state: 'UP',
      policy: 'quorum',
      quorum_threshold: 2,
      degraded_floor: 1,
      up_children: 2,
      degraded_children: 0,
      down_children: 1,
      unknown_children: 0,
    }),
    /UP — quorum met \(2\/2/,
  )

  const floor = groupDecision({
    state: 'DEGRADED',
    policy: 'quorum',
    quorum_threshold: 3,
    degraded_floor: 1,
    up_children: 1,
    degraded_children: 0,
    down_children: 2,
    unknown_children: 0,
  })
  assert.equal(floor.decidedBy, 'floor')
  assert.equal(floor.verified, true)
  assert.match(floor.reason, /below quorum \(1\/3\) but at or above the floor 1/)

  const down = groupDecision({
    state: 'DOWN',
    policy: 'any',
    quorum_threshold: 3,
    degraded_floor: 2,
    up_children: 1,
    degraded_children: 0,
    down_children: 2,
    unknown_children: 0,
  })
  assert.equal(down.decidedBy, 'floor', 'ANY below its floor is DOWN, whatever the child count (§6.2.1)')
  assert.equal(down.verified, true)

  const unexplained = groupDecision({
    state: 'UP',
    policy: 'any',
    quorum_threshold: 3,
    degraded_floor: 1,
    up_children: 2,
    degraded_children: 0,
    down_children: 1,
    unknown_children: 0,
  })
  assert.equal(unexplained.verified, false, 'ANY with a DOWN child cannot be UP: the counts do not explain it')

  const anyBand = groupDecision({
    state: 'DEGRADED',
    policy: 'any',
    quorum_threshold: 3,
    degraded_floor: 1,
    up_children: 2,
    degraded_children: 0,
    down_children: 1,
    unknown_children: 0,
  })
  assert.equal(anyBand.decidedBy, 'floor')
  assert.match(anyBand.reason, /at or above the floor 1/)

  const tolerance = groupDecision({
    state: 'DEGRADED',
    policy: 'quorum',
    quorum_threshold: 2,
    degraded_floor: 1,
    tolerate_degraded: 0,
    up_children: 2,
    degraded_children: 1,
    down_children: 0,
    unknown_children: 0,
  })
  assert.equal(tolerance.decidedBy, 'tolerance')
  assert.match(tolerance.reason, /tolerate_degraded 0/)

  const weighted = groupDecision({
    state: 'UP',
    policy: 'weighted',
    quorum_threshold: 7,
    degraded_floor: 1,
    up_children: 2,
    degraded_children: 0,
    down_children: 0,
    unknown_children: 0,
  })
  assert.equal(weighted.decidedBy, 'unavailable')
  assert.equal(weighted.verified, false)
})

// The panel's ANY table must mirror the daemon exactly (spec decision 3): one
// uniform table over available = up + degraded, then the §6.4 tolerance pass,
// with an omitted tolerance behaving as 0 for ANY only.
function anyGroup({ up = 0, degraded = 0, down = 0, unknown = 0, floor = 1, tolerate, state }) {
  return {
    state,
    policy: 'any',
    quorum_threshold: up + degraded + down + unknown,
    degraded_floor: floor,
    tolerate_degraded: tolerate,
    up_children: up,
    degraded_children: degraded,
    down_children: down,
    unknown_children: unknown,
  }
}

test('ANY: [UP, DEGRADED] at the default tolerance 0 and an explicit 1 (§6.2, §6.4)', () => {
  const omitted = groupDecision(anyGroup({ up: 1, degraded: 1, floor: 1, state: 'DEGRADED' }))
  assert.equal(omitted.decidedBy, 'tolerance', 'omitted ANY tolerance is 0, so the degraded child is not absorbed')
  assert.equal(omitted.verified, true)
  assert.match(omitted.reason, /degraded child absorbed by the tolerance budget/)
  assert.match(omitted.reason, /tolerate_degraded 0/, 'the effective budget is named')

  const explicit = groupDecision(anyGroup({ up: 1, degraded: 1, floor: 1, tolerate: 1, state: 'UP' }))
  assert.equal(explicit.decidedBy, 'quorum')
  assert.equal(explicit.verified, true)
  assert.match(explicit.reason, /every one of 2 enabled children is available/)

  const floorTwo = groupDecision(anyGroup({ up: 1, degraded: 1, floor: 2, state: 'DEGRADED' }))
  assert.equal(floorTwo.decidedBy, 'tolerance', 'raising ANY floor cannot make identical children look healthier')
  assert.equal(floorTwo.verified, true)
})

test('ANY: a floor reaches DEGRADED, only the UNKNOWN children can reach it (§6.2)', () => {
  const degraded = groupDecision(anyGroup({ up: 1, unknown: 1, floor: 1, state: 'DEGRADED' }))
  assert.equal(degraded.decidedBy, 'floor')
  assert.equal(degraded.verified, true)

  const unknown = groupDecision(anyGroup({ up: 1, unknown: 1, floor: 2, state: 'UNKNOWN' }))
  assert.equal(unknown.decidedBy, 'unknown')
  assert.equal(unknown.verified, true)
})

test('ANY: a lone DEGRADED child is DEGRADED at n = 1 (§6.2, §6.4)', () => {
  const d = groupDecision(anyGroup({ degraded: 1, floor: 1, state: 'DEGRADED' }))
  assert.equal(d.decidedBy, 'tolerance', 'available == n is the UP row; tolerance 0 lowers it')
  assert.equal(d.verified, true)
  assert.match(d.reason, /tolerate_degraded 0/)

  const explicit = groupDecision(anyGroup({ degraded: 1, floor: 1, tolerate: 1, state: 'UP' }))
  assert.equal(explicit.decidedBy, 'quorum')
  assert.equal(explicit.verified, true)
})

test('ANY: a DOWN child below the floor is DOWN, and the reason states the counts (§6.2)', () => {
  const d = groupDecision(anyGroup({ up: 1, down: 2, floor: 2, state: 'DOWN' }))
  assert.equal(d.decidedBy, 'floor')
  assert.equal(d.verified, true)
  assert.match(d.reason, /below the floor 2 \(1 of 3 available\)/)
})

// Overdue now takes a fourth argument, the snapshot's age: a schedule read from
// a snapshot older than 2 × SNAPSHOT_REFRESH_MS must not produce a phantom
// overdue (§4.1). Passing a fresh age keeps the grace cases about the grace and
// the one-poll slack, not staleness.
const FRESH_AGE_MS = 2000

test('a monitor whose next check has passed is overdue, not recently checked (§7, §12.2)', () => {
  const m = monitor('api', 'UP', { next_check_at: '2026-10-19T00:00:30Z' })
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:00Z'), 0, FRESH_AGE_MS), null)
  const late = overdue(m, Date.parse('2026-10-19T00:01:10Z'), 0, FRESH_AGE_MS)
  assert.equal(late.lateMS, 40000)
  assert.equal(
    overdue({ ...m, next_check_at: null }, Date.parse('2026-10-19T00:01:10Z'), 0, FRESH_AGE_MS),
    null,
    'not scheduled is not overdue',
  )
})

test('a monitor inside the configured grace and one poll of slack is not flagged yet (§12.2, §4.1)', () => {
  const m = monitor('api', 'UP', { next_check_at: '2026-10-19T00:00:30Z' })
  const grace = 5000
  // The threshold is grace + SNAPSHOT_REFRESH_MS (15s): a 5s grace leaves 20s.
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:34Z'), grace, FRESH_AGE_MS), null, '4s late')
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:35Z'), grace, FRESH_AGE_MS), null, '5s late')
  // Exactly at the boundary is still inside: overdue means strictly past it.
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:50Z'), grace, FRESH_AGE_MS), null, 'exactly 20s late')
  assert.equal(
    overdue(m, Date.parse('2026-10-19T00:00:50.001Z'), grace, FRESH_AGE_MS).lateMS,
    20001,
    '20,001ms late is past the boundary',
  )
  // A non-positive or unparseable grace means no configured grace, but the
  // one-poll slack still applies rather than "never overdue".
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:31Z'), 0, FRESH_AGE_MS), null, '1s is inside the 15s slack')
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:46Z'), 0, FRESH_AGE_MS).lateMS, 16000)
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:46Z'), -5000, FRESH_AGE_MS).lateMS, 16000)
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:46Z'), null, FRESH_AGE_MS).lateMS, 16000)
})

test('a monitor past the grace plus slack is flagged with its true lateness (§12.2, §4.1)', () => {
  const m = monitor('api', 'UP', { next_check_at: '2026-10-19T00:00:30Z' })
  const grace = 5000
  // 25s late, 5s of grace: past 20s. The displayed lateness stays the true 25s,
  // not the 5s left after subtracting the grace or the one-poll slack.
  const late = overdue(m, Date.parse('2026-10-19T00:00:55Z'), grace, FRESH_AGE_MS)
  assert.equal(late.lateMS, 25000)
  assert.equal(late.nextAt, '2026-10-19T00:00:30Z')
})

test('a zero grace still leaves one poll of slack before flagging (§12.2, §4.1)', () => {
  const m = monitor('api', 'UP', { next_check_at: '2026-10-19T00:00:30Z' })
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:30Z'), 0, FRESH_AGE_MS), null, 'not late yet')
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:45Z'), 0, FRESH_AGE_MS), null, 'exactly 15s late is the slack')
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:45.001Z'), 0, FRESH_AGE_MS).lateMS, 15001)
})

test('overdue never fires from a snapshot too stale to judge the schedule (§4.1)', () => {
  const m = monitor('api', 'UP', { next_check_at: '2026-10-19T00:00:30Z' })
  // No interval in the snapshot: the 30s fallback bound applies. Just under it
  // the schedule is still judged; at it the stale banner already covers the
  // unknown schedule, so no phantom overdue.
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:55Z'), 5000, 29999).lateMS, 25000)
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:55Z'), 5000, 30000), null)
  assert.equal(overdue(m, Date.parse('2026-10-19T01:00:00Z'), 5000, 40000), null, 'very late but stale')
})

test('a 30s monitor is judged overdue out to twice its interval, not the fixed 30s cutoff (§4.1, §12.2)', () => {
  const m = monitor('api', 'UP', { next_check_at: '2026-10-19T00:00:30Z', interval_seconds: 30 })
  // 2 × 30s = 60s bounds a 30s monitor: a 40s-old snapshot is still evidence,
  // and 40s of lateness is well past the 15s one-poll slack.
  assert.equal(overdue(m, Date.parse('2026-10-19T00:01:10Z'), 0, 40000).lateMS, 40000, '40s old, 40s late')
  assert.equal(overdue(m, Date.parse('2026-10-19T00:00:50Z'), 0, 40000).lateMS, 20000, '40s old, 20s late')
  // Past 60s the snapshot is stale for this monitor and the stale notice covers it.
  assert.equal(overdue(m, Date.parse('2026-10-19T00:01:10Z'), 0, 70000), null, '70s old')
})

test('a snapshot is fresh relative to a monitor until max(2 × interval, 30s) (§12.2)', () => {
  const m = monitor('api', 'UP', { next_check_at: '2026-10-19T00:00:30Z' })
  // 2 × 30s = 60s bounds a 30s monitor: 5s is fresh, 70s is not.
  assert.equal(scheduleFresh({ ...m, interval_seconds: 30 }, 5000), true)
  assert.equal(scheduleFresh({ ...m, interval_seconds: 30 }, 70000), false)

  // An interval the snapshot does not carry falls back to the 30s bound.
  assert.equal(scheduleFresh(m, 25000), true)
  assert.equal(scheduleFresh(m, 40000), false)

  // An age the panel cannot measure is never fresh.
  assert.equal(scheduleFresh(m, null), false)

  // No next_check_at is never overdue, however fresh the snapshot is.
  assert.equal(overdue({ ...m, next_check_at: null }, Date.parse('2026-10-19T00:01:10Z'), 0, FRESH_AGE_MS), null)
})

test('the projection label is claimed only when the snapshot proves a reduced view (§4.9)', () => {
  const full = groupedSnapshot()
  assert.equal(projectionLabel(full), null, 'every group carries a policy: no claim')

  const reduced = {
    ...full,
    groups: full.groups.map((g) => {
      const { policy, ...rest } = g
      return rest
    }),
  }
  assert.equal(projectionLabel(reduced), 'status-only')

  // One group without a policy is enough: that is the evidence the projection is reduced.
  assert.equal(projectionLabel({ ...full, groups: [full.groups[0], { id: 'bare', name: 'bare', state: 'UP' }] }), 'status-only')

  // No groups at all is no evidence either way — do not claim anything, full or reduced.
  assert.equal(projectionLabel({ ...snapshot(), groups: [] }), null, 'status-only monitor document with empty groups')
  assert.equal(projectionLabel({ ...snapshot(), groups: undefined }), null, 'no groups key')
  assert.equal(projectionLabel(null), null)
})
test('a push monitor is never overdue, even when a next_check_at is present (§5.4.4)', () => {
  const m = monitor('push-cron', 'UP', {
    type: 'push',
    next_check_at: '2026-10-19T00:00:30Z',
    latency_ms: 0,
  })
  assert.equal(isPush(m), true)
  assert.equal(overdue(m, Date.parse('2026-10-19T01:00:00Z'), 0, FRESH_AGE_MS), null, 'nothing schedules a push monitor')
  assert.equal(overdue(m, Date.parse('2026-10-19T01:00:00Z'), 5000, 40000), null, 'not even in a stale snapshot')
  assert.equal(isPush(monitor('api', 'UP')), false)
})

test('a push monitor’s next expected push is last check plus interval (§5.4.4)', () => {
  const m = monitor('push-cron', 'UP', { type: 'push', interval_ms: 3_600_000 })
  assert.equal(nextExpectedAt(m), '2026-10-19T00:59:30.000Z')
  assert.equal(nextExpectedAt({ ...m, last_check_at: null }), null)
  assert.equal(nextExpectedAt({ ...m, last_check_at: 'not a timestamp' }), null)
  assert.equal(nextExpectedAt({ ...m, interval_ms: undefined }), null)
  assert.equal(nextExpectedAt(monitor('api', 'UP', { interval_ms: 3_600_000 })), null, 'not a push monitor')
})

test('the snapshot age is measured from the receive time, with generated_at as fallback (§12.2)', () => {
  const state = applySnapshot(emptyState(), snapshot(), Connection.Loading, 1_000_000)
  const p = probeEntry(state, 'edge-1')
  assert.equal(p.snapshotFetchedAt, 1_000_000)
  assert.equal(snapshotAge(p, 1_004_000), 4000)
  assert.equal(snapshotAge(p, 999_000), 0, 'clock skew never yields a negative age')

  // With no receive time the document's own generated_at is the fallback.
  const bare = probeEntry(applySnapshot(emptyState(), snapshot()), 'edge-1')
  assert.equal(snapshotAge(bare, Date.parse('2026-10-19T00:00:10Z')), 10000)
  assert.equal(snapshotAge({ snapshot: null, snapshotFetchedAt: null }, 1000), null)
})

test('availability is only ever rendered with both qualifiers and the denominator (§8.3.1)', () => {
  const history = {
    window: { from: '2026-09-19T00:00:00Z', to: '2026-10-19T00:00:00Z' },
    availability: 0.996,
    covered_seconds: 2505600,
    coverage: 0.967,
    max_observation_gap_seconds: 86400,
    observations: 30,
    config_generation: 4,
    intervals: [],
  }
  const { value, qualifiers } = availabilityText(history)
  assert.equal(value, '99.60% up')
  assert.match(qualifiers, /coverage 96\.7%/)
  assert.match(qualifiers, /max gap 24h/)
  assert.match(qualifiers, /covered 29d of 30d/)
  assert.match(coverageText(history), /30 observations/)

  const none = availabilityText({ ...history, availability: null, covered_seconds: 0, coverage: 0 })
  assert.equal(none.value, 'no evidence', 'no evidence is never 0%: that would read as all-down')
  assert.equal(availabilityText(null).value, '—')
})

test('the config-generation qualifier is omitted when the history document has none (§9b)', () => {
  const history = {
    window: { from: '2026-10-18T00:00:00Z', to: '2026-10-19T00:00:00Z' },
    availability: 0.99,
    covered_seconds: 86400,
    coverage: 1,
    max_observation_gap_seconds: 3600,
    observations: 24,
    config_generation: 7,
    intervals: [],
  }

  // The authenticated document still names its generation.
  assert.match(coverageText(history), /config gen 7$/)

  // The public history document deliberately has no config_generation (D9.3):
  // the segment disappears rather than rendering "config gen undefined".
  const publicHistory = { ...history }
  delete publicHistory.config_generation
  const qualifiers = coverageText(publicHistory)
  assert.doesNotMatch(qualifiers, /config gen/)
  assert.doesNotMatch(qualifiers, /undefined/)
  assert.ok(qualifiers.endsWith('24 observations'), 'the qualifier list has no dangling separator')
  assert.equal(qualifiers, coverageText({ ...history, config_generation: null }), 'null is absent too')
  assert.equal(qualifiers, coverageText({ ...history, config_generation: undefined }))
  assert.doesNotMatch(coverageText({ ...history, config_generation: Number.NaN }), /config gen/)
  assert.doesNotMatch(coverageText({ ...history, config_generation: Number.POSITIVE_INFINITY }), /config gen/)

  // A finite generation is rendered, including zero.
  assert.match(coverageText({ ...history, config_generation: 0 }), /config gen 0$/)
  // A non-empty string keeps compatibility with an older document.
  assert.match(coverageText({ ...history, config_generation: '4' }), /config gen 4$/)
  assert.doesNotMatch(coverageText({ ...history, config_generation: '' }), /config gen/)
})

test('the header summary counts monitor and group verdicts in separate buckets (§5.4.1, §4.2)', () => {
  const s = summarise(snapshot())
  assert.deepEqual(s.monitors, { total: 4, up: 2, degraded: 0, down: 1, unknown: 1, excluded: 0 })
  // The two DEGRADED groups: a monitor never carries DEGRADED (§5.4.1).
  assert.deepEqual(s.groups, { total: 2, up: 0, degraded: 2, down: 0, unknown: 0, excluded: 0 })

  const empty = summarise(null)
  assert.deepEqual(empty.monitors, { total: 0, up: 0, degraded: 0, down: 0, unknown: 0, excluded: 0 })
  assert.deepEqual(empty.groups, { total: 0, up: 0, degraded: 0, down: 0, unknown: 0, excluded: 0 })
})

test('a DOWN monitor and a DOWN group never share a bucket (§4.2)', () => {
  const mixed = {
    monitors: [
      { id: 'm-up', state: 'UP', enabled: true },
      { id: 'm-down', state: 'DOWN', enabled: true },
      { id: 'm-off', state: 'UP', enabled: false },
      { id: 'm-unknown', state: 'UNKNOWN', enabled: true },
    ],
    groups: [
      { id: 'g-down', state: 'DOWN' },
      { id: 'g-up', state: 'UP' },
      { id: 'g-degraded', state: 'DEGRADED' },
    ],
  }
  const s = summarise(mixed)
  assert.deepEqual(s.monitors, { total: 4, up: 1, degraded: 0, down: 1, unknown: 1, excluded: 1 })
  assert.deepEqual(s.groups, { total: 3, up: 1, degraded: 1, down: 1, unknown: 0, excluded: 0 })
  assert.equal(s.monitors.down, 1, 'the group DOWN is not a monitor DOWN')
  assert.equal(s.groups.down, 1, 'the monitor DOWN is not a group DOWN')
})

// ---------------------------------------------------------------------------
// Snapshot / live race (§10.3): snapshot first, then replay from 0
// ---------------------------------------------------------------------------

test('replay from 0 after the snapshot applies new transitions exactly once', () => {
  // The snapshot is fetched first; the stream then opens at cursor 0 and
  // replays the retained log from the beginning. Transitions that happened
  // while the snapshot was in flight land here; the snapshot already reflects
  // anything at or below its position, so replay is idempotent.
  let state = applySnapshot(emptyState(), snapshot())
  assert.equal(probeEntry(state, 'edge-1').lastEventId, null, 'no cursor before any transition')

  const replayed = [
    { event: 'transition', id: 3, data: { resource_kind: 'monitor', resource_id: 'db-b', to_state: 'UP' } },
    { event: 'transition', id: 4, data: { resource_kind: 'monitor', resource_id: 'db-c', to_state: 'UP' } },
    { event: 'transition', id: 5, data: { resource_kind: 'monitor', resource_id: 'api', to_state: 'DOWN' } },
  ]
  for (const frame of replayed) state = applyEvent(state, 'edge-1', frame)
  // The live path re-delivers id 4 inside the replay window: applied once.
  state = applyEvent(state, 'edge-1', replayed[1])

  const p = probeEntry(state, 'edge-1')
  assert.equal(p.lastEventId, 5, 'the cursor advances to the highest id')
  assert.equal(p.eventsSeen, 3, 'the duplicate id is ignored')
  assert.equal(p.snapshot.monitors.find((m) => m.id === 'db-b').state, 'UP')
  assert.equal(p.snapshot.monitors.find((m) => m.id === 'db-c').state, 'UP')
  assert.equal(p.snapshot.monitors.find((m) => m.id === 'api').state, 'DOWN')
})

test('after a restore the next live transition can be below the old cursor', () => {
  let state = applySnapshot(emptyState(), snapshot())
  const down = { resource_kind: 'monitor', resource_id: 'api', to_state: 'DOWN' }
  state = applyTransition(state, 'edge-1', down, 10)
  state = applyEvent(state, 'edge-1', {
    event: 'resync', data: { reason: 'replay_unavailable', reset_cursor: true },
  })
  state = applySnapshot(state, snapshot())
  state = applyEvent(state, 'edge-1', { event: 'transition', id: 4, data: down })
  const probe = probeEntry(state, 'edge-1')
  assert.equal(probe.snapshot.monitors[0].state, 'DOWN')
  assert.equal(probe.lastEventId, 4)
})

test('a resync asks for a refetch and the cursor continues, never rewinds (§10.3)', () => {
  let state = applySnapshot(emptyState(), snapshot())
  state = applyEvent(state, 'edge-1', {
    event: 'transition',
    id: 9,
    data: { resource_kind: 'monitor', resource_id: 'db-b', to_state: 'UP' },
  })
  state = applyEvent(state, 'edge-1', { event: 'resync', id: null, data: { reason: 'replay_unavailable' } })

  assert.equal(probeEntry(state, 'edge-1').needsSnapshot, true, 'the UI must refetch the snapshot')
  assert.equal(probeEntry(state, 'edge-1').lastEventId, 9)

  // The refetch replaces the authoritative document but keeps the cursor, so a
  // reconnect at the cursor neither drops (no rewind) nor duplicates events.
  state = applySnapshot(state, snapshot())
  const p = probeEntry(state, 'edge-1')
  assert.equal(p.needsSnapshot, false)
  assert.equal(p.lastEventId, 9, 'the refetch must not rewind the cursor')

  // A replay at or below the cursor is ignored; the next id applies.
  state = applyEvent(state, 'edge-1', {
    event: 'transition',
    id: 9,
    data: { resource_kind: 'monitor', resource_id: 'db-b', to_state: 'DOWN' },
  })
  assert.equal(probeEntry(state, 'edge-1').eventsSeen, 1, 'id 9 is already applied')
  state = applyEvent(state, 'edge-1', {
    event: 'transition',
    id: 10,
    data: { resource_kind: 'monitor', resource_id: 'db-b', to_state: 'DOWN' },
  })
  const after = probeEntry(state, 'edge-1')
  assert.equal(after.lastEventId, 10)
  assert.equal(after.eventsSeen, 2)
  assert.equal(after.snapshot.monitors.find((m) => m.id === 'db-b').state, 'DOWN')
})

// ---------------------------------------------------------------------------
// Live check results (update tier `results`, §10.3)
// ---------------------------------------------------------------------------

test('a live result updates the timing fields but never the state or transition', () => {
  let state = applySnapshot(emptyState(), snapshot())
  // Give the row a transition so the test can prove it survives a result.
  state = applyTransition(
    state,
    'edge-1',
    { resource_kind: 'monitor', resource_id: 'db-a', to_state: 'UP', at: '2026-10-18T23:59:00Z', cause: 'check' },
    3,
  )
  const before = probeEntry(state, 'edge-1').snapshot.monitors.find((m) => m.id === 'db-a')
  assert.equal(before.state, 'UP')
  assert.deepEqual(before.last_transition, { at: '2026-10-18T23:59:00Z', cause: 'check' })

  state = applyResult(state, 'edge-1', {
    monitor_id: 'db-a',
    at: '2026-10-19T00:00:05Z',
    state: 'DOWN',
    result_class: 'timeout',
    latency_ms: 250,
    error: 'tcp timeout',
    next_check_at: '2026-10-19T00:00:35Z',
  })

  const after = probeEntry(state, 'edge-1').snapshot.monitors.find((m) => m.id === 'db-a')
  assert.equal(after.last_check_at, '2026-10-19T00:00:05Z')
  assert.equal(after.next_check_at, '2026-10-19T00:00:35Z')
  assert.equal(after.latency_ms, 250)
  assert.equal(after.result_class, 'timeout')
  assert.equal(after.error, 'tcp timeout')
  assert.equal(after.scheduler_lag_ms, before.scheduler_lag_ms, 'scheduler lag is not a result field')

  // Transitions own state: the result's `state` is not applied.
  assert.equal(after.state, 'UP')
  assert.deepEqual(after.last_transition, before.last_transition)

  assert.equal(probeEntry(state, 'edge-1').resultTick, 1, 'the tick moves so derived data refetches')
})

test('a result tick counts every applied result and survives a snapshot refetch', () => {
  let state = applySnapshot(emptyState(), snapshot())
  state = applyResult(state, 'edge-1', { monitor_id: 'api', latency_ms: 11 })
  state = applyResult(state, 'edge-1', { monitor_id: 'db-b', latency_ms: 12, next_check_at: null })
  assert.equal(probeEntry(state, 'edge-1').resultTick, 2)

  // `next_check_at: null` is a real value ("not scheduled"), not an omission.
  assert.equal(probeEntry(state, 'edge-1').snapshot.monitors.find((m) => m.id === 'db-b').next_check_at, null)

  // The snapshot is authoritative for the document, but the tick is the
  // panel's own count and is not rewound by a refetch.
  state = applySnapshot(state, snapshot())
  assert.equal(probeEntry(state, 'edge-1').resultTick, 2)
  assert.equal(probeEntry(state, 'edge-1').snapshot.monitors.find((m) => m.id === 'api').latency_ms, 12)
})

test('a result for an unknown or invisible monitor is ignored whole', () => {
  const state = applySnapshot(emptyState(), snapshot())
  const unknown = { monitor_id: 'nope', latency_ms: 1, at: '2026-10-19T00:00:05Z' }

  assert.equal(applyResult(state, 'edge-1', unknown), state, 'no row to update, no tick')
  assert.equal(applyResult(state, 'edge-1', null), state)
  assert.equal(applyResult(state, 'edge-1', { latency_ms: 1 }), state, 'no monitor id is not a result for this snapshot')

  // A group id is not a monitor: monitor ids resolve first, but the panel does
  // not update a group from a check result either.
  assert.equal(applyResult(state, 'edge-1', { monitor_id: 'db-cluster', latency_ms: 1 }), state)

  // Before any snapshot there is nothing to apply a result to.
  const empty = emptyState()
  assert.equal(applyResult(empty, 'edge-1', { monitor_id: 'api', latency_ms: 1 }), empty)
})

test('the result frame travels through applyEvent like any other stream delta', () => {
  let state = applySnapshot(emptyState(), snapshot())
  state = applyEvent(state, 'edge-1', {
    event: 'result',
    id: null,
    data: { monitor_id: 'api', latency_ms: 33, result_class: 'ok' },
  })
  const p = probeEntry(state, 'edge-1')
  assert.equal(p.snapshot.monitors.find((m) => m.id === 'api').latency_ms, 33)
  assert.equal(p.resultTick, 1)
})

test('result and transition ticks are per resource, so unrelated rows do not move them', () => {
  let state = applySnapshot(emptyState(), snapshot())
  state = applyResult(state, 'edge-1', { monitor_id: 'api', latency_ms: 1 })
  state = applyResult(state, 'edge-1', { monitor_id: 'api', latency_ms: 2 })
  state = applyResult(state, 'edge-1', { monitor_id: 'db-b', latency_ms: 3 })

  let p = probeEntry(state, 'edge-1')
  assert.deepEqual(p.resultTicks, { api: 2, 'db-b': 1 }, 'only the monitor that reported moves')
  assert.equal(p.resultTicks['db-c'], undefined, 'a monitor with no result has no tick')
  assert.equal(p.resultTick, 3, 'the global count still totals every applied result (badge)')

  state = applyTransition(
    state,
    'edge-1',
    { resource_kind: 'monitor', resource_id: 'db-b', to_state: 'UP' },
    31,
  )
  state = applyTransition(
    state,
    'edge-1',
    { resource_kind: 'monitor', resource_id: 'db-b', to_state: 'DOWN' },
    32,
  )
  // An unknown resource advances the cursor but has no view of its own to tick.
  state = applyTransition(
    state,
    'edge-1',
    { resource_kind: 'monitor', resource_id: 'ghost', to_state: 'UP' },
    33,
  )
  p = probeEntry(state, 'edge-1')
  assert.deepEqual(p.transitionTicks, { 'monitor:db-b': 2 })
  assert.equal(p.lastEventId, 33, 'an unknown resource still advances the cursor')
  assert.equal(p.eventsSeen, 2, 'only known transitions are counted as shown')

  // The snapshot is authoritative for the document, but the panel's own tick
  // maps are not part of it: a poll must not reset the refetch keys.
  state = applySnapshot(state, snapshot())
  p = probeEntry(state, 'edge-1')
  assert.deepEqual(p.resultTicks, { api: 2, 'db-b': 1 }, 'a snapshot refetch keeps the result ticks')
  assert.deepEqual(p.transitionTicks, { 'monitor:db-b': 2 }, 'a snapshot refetch keeps the transition ticks')
})

// ---------------------------------------------------------------------------
// Periodic snapshot refetch (§10.3)
// ---------------------------------------------------------------------------

test('a periodic snapshot refetch keeps the cursor and does not double-apply events', () => {
  let state = applySnapshot(emptyState(), snapshot(), Connection.Loading, 1000)
  state = setStreamOpen(state, 'edge-1', true)
  state = applyEvent(state, 'edge-1', {
    event: 'transition',
    id: 9,
    data: { resource_kind: 'monitor', resource_id: 'db-b', to_state: 'UP' },
  })
  assert.equal(probeEntry(state, 'edge-1').lastEventId, 9)

  // The interval refetches: a new authoritative document arrives with a new
  // receive time, replacing the one the deltas had been applied to.
  state = applySnapshot(state, snapshot(), Connection.Loading, 16000)
  const p = probeEntry(state, 'edge-1')
  assert.equal(p.lastEventId, 9, 'the refetch must not rewind the cursor')
  assert.equal(p.snapshotFetchedAt, 16000, 'the refetch updates the receive time')
  assert.equal(p.connection, Connection.Live, 'a refetch under an open stream stays live')

  // Replays at or below the cursor are ignored; the next id applies once.
  state = applyEvent(state, 'edge-1', {
    event: 'transition',
    id: 9,
    data: { resource_kind: 'monitor', resource_id: 'db-b', to_state: 'DOWN' },
  })
  assert.equal(probeEntry(state, 'edge-1').eventsSeen, 1, 'id 9 is already applied')
  state = applyEvent(state, 'edge-1', {
    event: 'transition',
    id: 10,
    data: { resource_kind: 'monitor', resource_id: 'db-b', to_state: 'DOWN' },
  })
  assert.equal(probeEntry(state, 'edge-1').eventsSeen, 2)
  assert.equal(probeEntry(state, 'edge-1').lastEventId, 10)
})

// ---------------------------------------------------------------------------
// Derived group counts (§12.1)
// ---------------------------------------------------------------------------

test('recomputeGroupCounts rebuilds every group from the document (nested, EXCLUDED ignored)', () => {
  const state = recomputeGroupCounts(applySnapshot(emptyState(), groupedSnapshot()))
  const s = probeEntry(state, 'edge-1').snapshot
  const inner = s.groups.find((g) => g.id === 'inner')
  const outer = s.groups.find((g) => g.id === 'outer')

  // inner's children: m-a UP, m-b DOWN; the disabled monitor and the EXCLUDED
  // one are counted by neither side.
  assert.equal(inner.up_children, 1)
  assert.equal(inner.down_children, 1)
  assert.equal(inner.unknown_children, 0)
  assert.equal(inner.degraded_children, 0)

  // outer counts the monitor (UP) and the child group by its current state (UP).
  assert.equal(outer.up_children, 2)
  assert.equal(outer.down_children, 0)
})

test('counts follow a child transition and a child group moves its parent', () => {
  let state = applySnapshot(emptyState(), groupedSnapshot())

  // A monitor transition refreshes its group and the group above it.
  state = applyTransition(
    state,
    'edge-1',
    { resource_kind: 'monitor', resource_id: 'm-b', to_state: 'UP' },
    21,
  )
  let s = probeEntry(state, 'edge-1').snapshot
  assert.equal(s.groups.find((g) => g.id === 'inner').up_children, 2)
  assert.equal(s.groups.find((g) => g.id === 'inner').down_children, 0)
  assert.equal(s.groups.find((g) => g.id === 'outer').up_children, 2)
  assert.equal(s.groups.find((g) => g.id === 'outer').down_children, 0)

  // A group transition refreshes that group's parent's counts too: the old
  // behaviour updated only the transitioned group and left `outer` stale.
  state = applyTransition(
    state,
    'edge-1',
    { resource_kind: 'group', resource_id: 'inner', to_state: 'DOWN' },
    22,
  )
  s = probeEntry(state, 'edge-1').snapshot
  assert.equal(s.groups.find((g) => g.id === 'inner').state, 'DOWN')
  const outer = s.groups.find((g) => g.id === 'outer')
  assert.equal(outer.up_children, 1, 'm-a is UP; the child group is now DOWN')
  assert.equal(outer.down_children, 1)
})

test('recomputeGroupCounts leaves the store unchanged when there is no snapshot', () => {
  const state = emptyState()
  assert.equal(recomputeGroupCounts(state), state)
})

// ---------------------------------------------------------------------------
// Rich metadata (§5.5, §12.1)
// ---------------------------------------------------------------------------

test('formatExtras renders sorted key=value pairs and keeps non-strings JSON-shaped', () => {
  assert.equal(
    formatExtras({ status: 500, msg: 'disk full', tags: ['db', 'io'] }),
    'msg=disk full, status=500, tags=["db","io"]',
    'keys are sorted and non-strings are JSON-encoded',
  )
  assert.equal(
    formatExtras({ n: { b: 2, a: 1 }, ok: true }),
    'n={"b":2,"a":1}, ok=true',
    'nested objects keep their own shape',
  )
})

test('formatExtras degrades to an em dash when there is nothing to show', () => {
  assert.equal(formatExtras(undefined), '—')
  assert.equal(formatExtras(null), '—')
  assert.equal(formatExtras(''), '—')
  assert.equal(formatExtras({}), '—')
  assert.equal(formatExtras([]), '—', 'an array is not a metadata object')
})

test('formatMetadata renders deterministic key=value pairs for HTTP, DNS and TLS metadata (§4.8)', async () => {
  const { formatMetadata } = await import('./store.js')
  assert.equal(typeof formatMetadata, 'function', 'store.js must export formatMetadata')

  assert.equal(
    formatMetadata({ status: 200, method: 'GET', host: 'example.com' }),
    'host=example.com, method=GET, status=200',
    'HTTP metadata is ordered by key',
  )
  assert.equal(
    formatMetadata({ record: 'A', name: 'example.com', ttl: 300 }),
    'name=example.com, record=A, ttl=300',
    'DNS metadata uses the same order',
  )
  assert.equal(
    formatMetadata({ issuer: 'CN=ca', subject: 'CN=edge', expiry: '2026-12-01T00:00:00Z' }),
    'expiry=2026-12-01T00:00:00Z, issuer=CN=ca, subject=CN=edge',
  )
  assert.equal(
    formatMetadata({ ok: true, tags: ['a', 'b'] }),
    'ok=true, tags=["a","b"]',
    'non-string values keep their JSON shape',
  )

  // Push extras keep their current rendering; the existing formatExtras cases
  // above pin the old helper, and both must agree on a non-empty payload.
  const pushExtras = { status: 500, msg: 'disk full', tags: ['db', 'io'] }
  const expected = 'msg=disk full, status=500, tags=["db","io"]'
  assert.equal(formatExtras(pushExtras), expected)
  assert.equal(formatMetadata(pushExtras), expected)
})

test('formatMetadata caps each value at 200 characters and renders nothing as an empty string (§4.8)', async () => {
  const { formatMetadata } = await import('./store.js')
  const out = formatMetadata({ detail: 'x'.repeat(250) })
  assert.ok(out.startsWith('detail='))
  const value = out.slice('detail='.length)
  assert.ok(value.length <= 200, `metadata value length = ${value.length}, want <= 200`)
  assert.ok(!out.includes('x'.repeat(201)), 'the value past the 200-character cap is not rendered')

  for (const empty of [undefined, null, '', {}, []]) {
    assert.equal(formatMetadata(empty), '', `${String(empty)} has no metadata`)
  }
})

// ---------------------------------------------------------------------------
// Connect screen selection
// ---------------------------------------------------------------------------

test('connectReason sends every unusable connection to the connect screen', () => {
  assert.equal(connectReason(Connection.Unauthenticated), 'unauthenticated')
  assert.equal(connectReason(Connection.Denied), 'denied')
  assert.equal(connectReason(Connection.Error), 'error')
  assert.equal(connectReason(Connection.Loading), null, 'the shell renders while the snapshot is in flight')
  assert.equal(connectReason(Connection.Live), null)
  assert.equal(connectReason(Connection.Reconnecting), null, 'a dropped stream keeps the last snapshot')
  assert.equal(connectReason(undefined), null)
})
