// public-status.test.mjs — the anonymous `/api/v1/status` data path (§16
// Phase 6), checked as pure data: no React, no DOM, no network.
//
// The public document is thin by design. These tests hold the two properties
// the view depends on: every field has a fallback (never `undefined`/`NaN`),
// and a withheld child is only ever a count.

import test from 'node:test'
import assert from 'node:assert/strict'

import { classifyPublicStatus, publicStatusModel } from './publicStatus.js'
import { withheldResources } from './format.js'

const NOW = Date.parse('2026-10-20T10:05:00Z')

function publicDocument() {
  return {
    probe: { name: 'edge-1' },
    generated_at: '2026-10-20T10:00:00Z',
    monitors: [
      { id: 'api', name: '', state: 'UP' },
      { id: 'db', name: 'Database', state: 'DOWN' },
    ],
    groups: [
      { id: 'web', name: 'Web', state: 'DEGRADED', children: ['api'], withheld_children: 2 },
      { id: 'core', name: 'Core', state: 'UP', children: ['db', 'web'], withheld_children: 0 },
    ],
  }
}

test('the public document projects to probe name, age, monitors and groups', () => {
  const model = publicStatusModel(publicDocument(), NOW)
  assert.equal(model.probeName, 'edge-1')
  assert.equal(model.generatedAt, '2026-10-20 10:00:00Z')
  assert.equal(model.generatedAgeMS, 5 * 60 * 1000)
  assert.equal(model.generatedAgeText, '5m ago')

  assert.deepEqual(
    model.monitors.map((m) => [m.id, m.name, m.state, m.stateText]),
    [
      ['api', 'api', 'UP', 'UP'],
      ['db', 'Database', 'DOWN', 'DOWN'],
    ],
  )

  const web = model.groups.find((g) => g.id === 'web')
  assert.equal(web.withheld, 2)
  assert.equal(web.withheldLabel, '2 unpublished resources')
  assert.deepEqual(web.children, ['api'])
  assert.equal(model.groups.find((g) => g.id === 'core').withheldLabel, '')

  // The tree is built from the same document: Core → Database, Web → API.
  assert.equal(model.nodeCount, 4)
  assert.deepEqual(model.roots.map((n) => n.id), ['core'])
  assert.deepEqual(model.roots[0].children.map((n) => n.id).sort(), ['db', 'web'])
})

test('every absent field falls back: no undefined, no NaN, no invented timestamp', () => {
  const model = publicStatusModel({ monitors: [{ id: 'x', state: 'UP' }] }, NOW)
  assert.equal(model.probeName, 'the probe')
  assert.equal(model.generatedAt, '—')
  assert.equal(model.generatedAgeMS, null)
  assert.equal(model.generatedAgeText, '—')
  assert.equal(model.monitors[0].name, 'x')
  assert.equal(model.monitors[0].state, 'UP')
  assert.equal(model.groups.length, 0)

  for (const value of [
    model.probeName,
    model.generatedAt,
    model.generatedAgeText,
    ...model.monitors.flatMap((m) => [m.id, m.name, m.state, m.stateText]),
  ]) {
    assert.equal(typeof value, 'string')
    assert.doesNotMatch(value, /undefined|NaN/)
  }
})

test('a document with no published resources is empty, not an error', () => {
  const model = publicStatusModel({}, NOW)
  assert.equal(model.empty, true)
  assert.equal(model.nodeCount, 0)
  assert.deepEqual(model.roots, [])
  assert.deepEqual(model.monitors, [])
  assert.deepEqual(model.groups, [])

  const noDoc = publicStatusModel(null, NOW)
  assert.equal(noDoc.empty, true)
  assert.equal(noDoc.probeName, 'the probe')
})

test('withheld children are a count only, with singular/plural wording', () => {
  assert.equal(withheldResources(1), '1 unpublished resource')
  assert.equal(withheldResources(3), '3 unpublished resources')
  assert.equal(withheldResources(0), '')
  assert.equal(withheldResources(undefined), '')
  assert.equal(withheldResources(null), '')

  const model = publicStatusModel(
    {
      groups: [{ id: 'g', name: 'g', state: 'UP', children: [], withheld_children: 1 }],
      monitors: [],
    },
    NOW,
  )
  assert.equal(model.groups[0].withheldLabel, '1 unpublished resource')
  // The label never contains a hidden id or name, only the count.
  assert.doesNotMatch(model.groups[0].withheldLabel, /g|hidden|secret/i)
})

test('the public fetch result classifies 404 as disabled and anything else as an error', () => {
  assert.equal(classifyPublicStatus({ kind: 'ok', status: 200, data: publicDocument() }).view, 'ready')
  assert.equal(classifyPublicStatus({ kind: 'error', status: 404, error: 'not found' }).view, 'disabled')
  assert.equal(classifyPublicStatus({ kind: 'error', status: 500, error: 'boom' }).view, 'error')
  assert.equal(classifyPublicStatus({ kind: 'unauthenticated', status: 401 }).view, 'error')
  assert.equal(classifyPublicStatus({ kind: 'denied', status: 403 }).view, 'error')
  assert.equal(classifyPublicStatus(null).view, 'error')
})
