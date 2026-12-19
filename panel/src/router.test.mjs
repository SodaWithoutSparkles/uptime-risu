// router.test.mjs — the hash deep links (§4.6). Pure string in, string/selection
// out: no browser, no History API, no server change.
//
// router.js is new for Phase 4, so it is imported per test: a missing export then
// reports as a failed test with a reason instead of a module-link crash that
// would hide every other row.

import test from 'node:test'
import assert from 'node:assert/strict'

async function router() {
  return import('./router.js')
}

test('selectionFromHash parses monitor, group and warnings links (§4.6)', async () => {
  const { selectionFromHash } = await router()
  assert.equal(typeof selectionFromHash, 'function', 'router.js must export selectionFromHash')

  assert.deepEqual(selectionFromHash('#/monitor/web'), { kind: 'monitor', id: 'web' })
  assert.deepEqual(selectionFromHash('#/group/cluster-eu'), { kind: 'group', id: 'cluster-eu' })
  assert.deepEqual(selectionFromHash('#/warnings'), { kind: 'warnings' })
  assert.deepEqual(selectionFromHash('#/monitor/a%20b'), { kind: 'monitor', id: 'a b' }, 'ids are percent-decoded')
})

test('selectionFromHash returns null for empty, unknown or id-less links (§4.6)', async () => {
  const { selectionFromHash } = await router()
  for (const hash of ['', '#', '#/', '#/nope', '#/monitor/', '#/group/']) {
    assert.equal(selectionFromHash(hash), null, `${JSON.stringify(hash)} is not a selection`)
  }
})

test('hashForSelection writes the canonical link and round-trips (§4.6)', async () => {
  const { hashForSelection, selectionFromHash } = await router()
  assert.equal(typeof hashForSelection, 'function', 'router.js must export hashForSelection')

  assert.equal(hashForSelection(null), '')

  const selections = [
    { kind: 'monitor', id: 'web' },
    { kind: 'group', id: 'cluster-eu' },
    { kind: 'warnings' },
    { kind: 'monitor', id: 'a b' },
  ]
  for (const selection of selections) {
    const hash = hashForSelection(selection)
    assert.deepEqual(selectionFromHash(hash), selection, `${hash} must round-trip`)
  }

  assert.equal(hashForSelection({ kind: 'monitor', id: 'a b' }), '#/monitor/a%20b', 'ids are percent-encoded')
  assert.equal(hashForSelection({ kind: 'group', id: 'cluster eu' }), '#/group/cluster%20eu')
  assert.equal(hashForSelection({ kind: 'warnings' }), '#/warnings')
})

// ---------------------------------------------------------------------------
// Phase 9 routes: public drill-down, silences, incidents
// ---------------------------------------------------------------------------

test('selectionFromHash parses public, silences and incidents links (§9b–§9d)', async () => {
  const { selectionFromHash } = await router()

  assert.deepEqual(selectionFromHash('#/public/monitor/web'), {
    kind: 'public',
    resourceKind: 'monitor',
    id: 'web',
  })
  assert.deepEqual(selectionFromHash('#/public/group/cluster-eu'), {
    kind: 'public',
    resourceKind: 'group',
    id: 'cluster-eu',
  })
  assert.deepEqual(selectionFromHash('#/public/monitor/a%20b%2Fc'), {
    kind: 'public',
    resourceKind: 'monitor',
    id: 'a b/c',
  })
  assert.deepEqual(selectionFromHash('#/silences'), { kind: 'silences' })
  assert.deepEqual(selectionFromHash('#/incidents'), { kind: 'incidents' })
})

test('selectionFromHash rejects public links with an unknown kind, no id or a bad escape (§9b)', async () => {
  const { selectionFromHash } = await router()
  const rejected = [
    '#/public',
    '#/public/',
    '#/public/team/x',
    '#/public/MONITOR/x',
    '#/public/monitor',
    '#/public/monitor/',
    '#/public//x',
    '#/public/monitor/%E0%A4%A',
  ]
  for (const hash of rejected) {
    assert.equal(selectionFromHash(hash), null, `${JSON.stringify(hash)} is not a selection`)
  }
})

test('hashForSelection writes public, silences and incidents links and round-trips (§9b–§9d)', async () => {
  const { hashForSelection, selectionFromHash } = await router()

  assert.equal(hashForSelection({ kind: 'silences' }), '#/silences')
  assert.equal(hashForSelection({ kind: 'incidents' }), '#/incidents')
  assert.equal(
    hashForSelection({ kind: 'public', resourceKind: 'monitor', id: 'a b/c' }),
    '#/public/monitor/a%20b%2Fc',
    'the public id is percent-encoded',
  )

  const selections = [
    { kind: 'public', resourceKind: 'monitor', id: 'web' },
    { kind: 'public', resourceKind: 'group', id: 'cluster-eu' },
    { kind: 'public', resourceKind: 'monitor', id: 'a b/c' },
    { kind: 'silences' },
    { kind: 'incidents' },
  ]
  for (const selection of selections) {
    const hash = hashForSelection(selection)
    assert.deepEqual(selectionFromHash(hash), selection, `${hash} must round-trip`)
  }

  // A public selection with an unknown kind or an empty id has no canonical link.
  assert.equal(hashForSelection({ kind: 'public', resourceKind: 'team', id: 'x' }), '')
  assert.equal(hashForSelection({ kind: 'public', resourceKind: 'monitor', id: '' }), '')
  assert.equal(hashForSelection({ kind: 'public', resourceKind: 'monitor' }), '')
})
