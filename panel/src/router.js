// router.js — the panel's hash deep links (§4.6).
//
// A link is the only addressable view the panel has: the daemon serves one
// static shell, so the selection lives in `location.hash` rather than a path
// the server would have to route. These two functions are the whole contract —
// pure strings in and out, no browser globals — so App.jsx only has to wire
// `hashchange` and the writes.
//
//   #/monitor/<id>   → { kind: 'monitor', id }
//   #/group/<id>     → { kind: 'group', id }
//   #/public/<kind>/<id> → { kind: 'public', resourceKind: 'monitor'|'group', id }
//   #/warnings       → { kind: 'warnings' }
//   #/silences       → { kind: 'silences' }
//   #/incidents      → { kind: 'incidents' }
//   anything else    → null
//
// Ids are percent-encoded, so an id containing a space or a slash survives the
// round-trip and a malformed escape is rejected rather than thrown.

const RESOURCE_KINDS = ['monitor', 'group']

function decodeId(segment) {
  if (!segment) return null
  try {
    return decodeURIComponent(segment)
  } catch {
    return null
  }
}

/**
 * Parse the tail of `#/public/` — `<resourceKind>/<id>`.
 *
 * The public drill-down names both the resource kind and its id because the
 * anonymous API route is `/status/{id}`, where the daemon resolves the kind
 * itself: the link must still know which kind it linked to. An unknown kind is
 * not a selection, exactly as `#/team/x` is not.
 */
function parsePublic(rest) {
  const slash = rest.indexOf('/')
  if (slash < 0) return null
  const resourceKind = rest.slice(0, slash)
  if (!RESOURCE_KINDS.includes(resourceKind)) return null
  const id = decodeId(rest.slice(slash + 1))
  if (!id) return null
  return { kind: 'public', resourceKind, id }
}

/**
 * Parse a hash into the selection it names, or `null` when it names none.
 * The empty hash, the root hash, an unknown route and a route without an id
 * are all "no selection" — the panel shows its default view rather than an
 * error, because a hand-edited or truncated link is a normal thing to receive.
 */
export function selectionFromHash(hash) {
  if (typeof hash !== 'string') return null
  const raw = hash.startsWith('#') ? hash.slice(1) : hash
  if (!raw.startsWith('/')) return null
  const path = raw.slice(1)
  if (path === 'warnings') return { kind: 'warnings' }
  if (path === 'silences') return { kind: 'silences' }
  if (path === 'incidents') return { kind: 'incidents' }
  if (path.startsWith('public/')) return parsePublic(path.slice('public/'.length))
  const slash = path.indexOf('/')
  if (slash < 0) return null
  const kind = path.slice(0, slash)
  if (kind !== 'monitor' && kind !== 'group') return null
  const id = decodeId(path.slice(slash + 1))
  if (!id) return null
  return { kind, id }
}

/**
 * The canonical hash for a selection, or `''` for none. The output is exactly
 * what `selectionFromHash` reads back, so a link the panel writes is a link the
 * panel restores — including the encoded id and the route's fixed spelling.
 */
export function hashForSelection(selection) {
  if (!selection || typeof selection !== 'object') return ''
  if (selection.kind === 'warnings') return '#/warnings'
  if (selection.kind === 'silences') return '#/silences'
  if (selection.kind === 'incidents') return '#/incidents'
  if (selection.kind === 'public') {
    if (!RESOURCE_KINDS.includes(selection.resourceKind)) return ''
    if (typeof selection.id !== 'string' || selection.id === '') return ''
    return `#/public/${selection.resourceKind}/${encodeURIComponent(selection.id)}`
  }
  if (selection.kind !== 'monitor' && selection.kind !== 'group') return ''
  if (typeof selection.id !== 'string' || selection.id === '') return ''
  return `#/${selection.kind}/${encodeURIComponent(selection.id)}`
}
