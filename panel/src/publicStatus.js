// publicStatus.js — the anonymous public status document, projected for render.
//
// Everything here is a pure function of the document and the caller's clock:
// no React, no DOM, no network. That keeps the public view's data path
// testable with `node --test`, like the rest of the panel's state logic.
//
// The document is deliberately thin (§16 Phase 6): a probe name, a generation
// time and the published monitors/groups. Any field may be absent — an older
// daemon, a narrowed deployment — so every accessor here falls back rather than
// producing `undefined` or `NaN` in the markup.

import { relative, stateLabel, timestamp, withheldResources } from './format.js'
import { buildTree } from './store.js'

/** A timestamp as epoch milliseconds, or null when absent/unparseable. */
function parsed(value) {
  if (!value) return null
  const ms = typeof value === 'number' ? value : Date.parse(value)
  return Number.isFinite(ms) ? ms : null
}

function text(value) {
  return typeof value === 'string' ? value : ''
}

/** The resource's display name: the id when the document names none. */
function nameOf(row) {
  return text(row && row.name) || text(row && row.id)
}

/** The state, or UNKNOWN when the document does not carry one. */
function stateOf(row) {
  return text(row && row.state) || 'UNKNOWN'
}

function publicRow(row) {
  const id = text(row && row.id)
  const state = stateOf(row)
  return {
    id,
    name: nameOf(row) || id,
    state,
    stateText: stateLabel(state, row),
  }
}

/**
 * Project a `/api/v1/status` document into everything the public view renders.
 *
 * Returns `{ probeName, generatedAt, generatedAgeMS, generatedAgeText,
 * monitors, groups, roots, nodeCount, empty }`. Monitors and groups are flat
 * normalized lists (for tests and simple counts); `roots` is the same set as a
 * tree so a group's published children are shown under it. A group's
 * `withheldLabel` is the only wording for hidden children: a count, never a
 * name (§11.4).
 */
export function publicStatusModel(doc, now) {
  const monitorRows = Array.isArray(doc && doc.monitors) ? doc.monitors : []
  const groupRows = Array.isArray(doc && doc.groups) ? doc.groups : []

  const monitors = monitorRows.map(publicRow).sort(byName)
  const groups = groupRows
    .map((row) => {
      const base = publicRow(row)
      const children = Array.isArray(row && row.children)
        ? row.children.map((child) => String(child)).filter((child) => child.length > 0)
        : []
      const rawWithheld = row ? Number(row.withheld_children) : 0
      const withheld = Number.isFinite(rawWithheld) && rawWithheld > 0 ? rawWithheld : 0
      return { ...base, children, withheld, withheldLabel: withheldResources(withheld) }
    })
    .sort(byName)

  const generatedAt = doc && doc.generated_at ? doc.generated_at : null
  const generatedMS = parsed(generatedAt)
  const nowMS = now instanceof Date ? now.getTime() : Number(now)
  const generatedAgeMS =
    generatedMS !== null && Number.isFinite(nowMS) ? Math.max(0, nowMS - generatedMS) : null

  // `buildTree` reads the same monitors/groups shapes, so the public view
  // reuses the one tree builder (shared dependencies, cycles, dangling ids)
  // instead of growing a second, subtly different one.
  const tree = buildTree({ monitors: monitorRows, groups: groupRows })

  return {
    probeName: text(doc && doc.probe && doc.probe.name) || 'the probe',
    generatedAt: generatedAt ? timestamp(generatedAt) : '—',
    generatedAgeMS,
    generatedAgeText: relative(generatedAgeMS),
    monitors,
    groups,
    roots: tree.roots,
    nodeCount: tree.nodeCount,
    empty: tree.nodeCount === 0,
  }
}

function byName(a, b) {
  const an = a.name.toLowerCase()
  const bn = b.name.toLowerCase()
  if (an !== bn) return an < bn ? -1 : 1
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0
}

/**
 * Classify a `/api/v1/status` fetch result for the public view.
 *
 * 404 is not an error: it is the documented "public status is disabled" state
 * (§16 Phase 6), so the view offers sign-in rather than an error wall.
 */
export function classifyPublicStatus(result) {
  if (!result) {
    return { view: 'error', status: 0, error: 'the public status request failed' }
  }
  if (result.kind === 'ok') {
    return { view: 'ready', status: result.status, data: result.data }
  }
  if (result.kind === 'error' && result.status === 404) {
    return { view: 'disabled', status: 404, error: '' }
  }
  if (result.kind === 'unauthenticated' || result.kind === 'denied') {
    return {
      view: 'error',
      status: result.status,
      error: result.error || 'the probe rejected the public status request',
    }
  }
  return {
    view: 'error',
    status: result.status || 0,
    error: result.error || 'the public status request failed',
  }
}
