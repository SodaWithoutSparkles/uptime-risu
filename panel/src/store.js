// store.js — the panel's client-side state, as pure functions.
//
// Nothing in this file touches the DOM, React, the clock or the network: every
// export is a total function of its arguments. That is what makes the two rules
// the panel has to get right testable without a browser (§10.3, §12.2):
//
//   1. the snapshot is authoritative, and SSE applies deltas to it;
//   2. the store is keyed by probe id, so a second probe is additive (D17) —
//      adding one must not restructure anything here.
//
// Manual and automated verification steps live in ../README.md.

/** The probe id the daemon reports when the configuration names no probe (§10.2, D17). */
export const LOCAL_PROBE_ID = 'local'

/**
 * How often the panel refetches `/api/v1/state` while the stream is open. SSE
 * carries transitions only (§10.3): every other field of the snapshot — the
 * schedule, the last check, the latency, the result class, the history — would
 * otherwise stay frozen until the user clicked refresh. The snapshot stays
 * authoritative; this only keeps it current. It is one constant so the interval
 * is defined in a single place.
 */
export const SNAPSHOT_REFRESH_MS = 15000

/**
 * The floor on how old a snapshot may be before the panel stops trusting a
 * monitor's schedule from it (§7, §12.2). A monitor is judged overdue only
 * while the snapshot is younger than `max(2 × interval, this)`; an interval the
 * snapshot does not carry falls back to this bound.
 */
export const SNAPSHOT_FRESH_FALLBACK_MS = 30000

/** Connection state of one probe's data path, rendered as-is by the UI. */
export const Connection = {
  /** The first snapshot has not been answered yet. */
  Loading: 'loading',
  /** The event stream is open and transitions are being applied. */
  Live: 'live',
  /** The stream dropped; `openStream` is retrying with the current cursor. */
  Reconnecting: 'reconnecting',
  /** No stream is used at all: the snapshot poll is the only data path. */
  Polling: 'polling',
  /** The daemon denied the request (403). */
  Denied: 'denied',
  /** No valid token (401): the App renders the public status view, not this shell. */
  Unauthenticated: 'unauthenticated',
  /** The request failed for any other reason (network, 5xx, malformed body). */
  Error: 'error',
}

/**
 * Which connect screen a connection state requires, or null when the
 * authenticated shell can render. A 401 is "not signed in" (the public view
 * plus the sign-in form). A 403 or a failed request means the daemon cannot be
 * used at all — the panel has no data and no other way to change the target —
 * so those states show the connect form instead of an empty shell.
 */
export function connectReason(connection) {
  switch (connection) {
    case Connection.Unauthenticated:
      return 'unauthenticated'
    case Connection.Denied:
      return 'denied'
    case Connection.Error:
      return 'error'
    default:
      return null
  }
}

/** An empty store. The root shape is exactly the D17 shape: keyed by probe id. */
export function emptyState() {
  return { probes: {}, activeProbe: null }
}

function newProbe(probeId) {
  return {
    probeId,
    // The §10.2 snapshot document, or null before one has been received.
    snapshot: null,
    // When the panel received the stored snapshot, in epoch milliseconds. It is
    // the panel's own clock, so it measures how stale the view is without
    // depending on the probe's clock (§12.2).
    snapshotFetchedAt: null,
    connection: Connection.Loading,
    // Highest transition id applied. It is the SSE cursor and the dedup key.
    lastEventId: null,
    // Human-readable cause of a Denied/Error connection, never an internal detail.
    error: null,
    eventsSeen: 0,
    resyncs: 0,
    // Counts applied live check results (the `result` frames of the `results`
    // update tier). It is not a cursor: result frames are live-only and carry
    // no id. The global count backs the topbar badge; the per-monitor map is
    // the refetch key, so a result for one monitor does not refetch another's
    // history or every visible incident timeline.
    resultTick: 0,
    resultTicks: {},
    // Per-resource transition counts, keyed `${kind}:${id}`. They are what an
    // incident timeline or another derived view watches: a transition for one
    // resource does not refresh the others.
    transitionTicks: {},
    // Set by a resync frame; the UI refetches the snapshot and clears it on arrival.
    needsSnapshot: false,
    // Whether the event stream is currently open. It is tracked separately from
    // `connection` because a resync refetch overwrites `connection` and must not
    // turn a live stream into a "connecting" one (and a dropped stream must not
    // be reported as live by an arriving snapshot).
    streamOpen: false,
  }
}

/** The D17 key for a snapshot: the probe's own id, or `local` when it names none. */
export function probeIdOf(snapshot) {
  const id = snapshot && snapshot.probe ? snapshot.probe.id : null
  return typeof id === 'string' && id.length > 0 ? id : LOCAL_PROBE_ID
}

/** One probe's entry, synthesised when it has never been touched. */
export function probeEntry(state, probeId) {
  const key = probeId || LOCAL_PROBE_ID
  return state.probes[key] || newProbe(key)
}

function withProbe(state, probeId, patch) {
  const current = probeEntry(state, probeId)
  const next = typeof patch === 'function' ? { ...current, ...patch(current) } : { ...current, ...patch }
  return {
    ...state,
    probes: { ...state.probes, [current.probeId]: next },
    // The first probe to produce data becomes the active one; with one probe in
    // the MVP that is always it (D17).
    activeProbe: state.activeProbe || current.probeId,
  }
}

/** Record the connection state of one probe's data path. */
export function setConnection(state, probeId, connection, error = null) {
  return withProbe(state, probeId, { connection, error })
}

/**
 * Record that the event stream opened or dropped. `openStream` reconnects on
 * its own after a bounded retry, so a drop is a state to report, not a failure
 * to recover from by hand (§12.2: stale data is stated explicitly).
 */
export function setStreamOpen(state, probeId, open, error = null, connection = null) {
  return withProbe(state, probeId, {
    streamOpen: open,
    // Most drops mean "reconnecting"; the polling tier passes its own state so
    // a panel that deliberately runs no stream is not reported as retrying one.
    connection: connection || (open ? Connection.Live : Connection.Reconnecting),
    error: open ? null : error,
  })
}

/**
 * Store a snapshot. The document is authoritative (§10.3): it replaces the
 * previous one whole, so fields the delta path does not maintain cannot go
 * stale unnoticed.
 */
export function applySnapshot(state, snapshot, connection = Connection.Loading, fetchedAt = null) {
  const probeId = probeIdOf(snapshot)
  // A live configuration reload can rename the probe at the active endpoint.
  return withProbe({ ...state, activeProbe: probeId }, probeId, (p) => ({
    snapshot,
    // The refetch time is the panel's own clock: it is what makes the snapshot's
    // age measurable (§12.2). A caller that does not supply one (a pure test)
    // leaves the previous value in place rather than inventing a timestamp.
    snapshotFetchedAt:
      fetchedAt === null || fetchedAt === undefined ? p.snapshotFetchedAt : fetchedAt,
    // A refetch while the stream is open (a resync, or the refresh button) must
    // not downgrade a live connection to "connecting": the stream is still
    // delivering, and the indicator would lie about it. A refetch while the
    // stream is down stays "reconnecting", because it is not live yet.
    connection: p.streamOpen
      ? Connection.Live
      : p.connection === Connection.Reconnecting
        ? Connection.Reconnecting
        : connection,
    error: null,
    needsSnapshot: false,
    // The cursor survives the refetch. The server deduplicates by transition id
    // (§10.3), and rewinding it would replay transitions the snapshot already
    // contains.
    lastEventId: p.lastEventId,
  }))
}

/** A resync frame: the stream cannot re-anchor the client, so a snapshot refetch is required (§10.3). */
export function applyResync(state, probeId, reason = null, resetCursor = false) {
  return withProbe(state, probeId, (p) => ({
    resyncs: p.resyncs + 1,
    needsSnapshot: true,
    resyncReason: reason,
    // Only a cursor ahead of a restored database is no longer valid.
    lastEventId: resetCursor ? null : p.lastEventId,
    connection: Connection.Reconnecting,
  }))
}

/**
 * Apply one decoded SSE frame. Frames this panel does not know are ignored
 * rather than treated as errors: §10.3 allows the stream to grow.
 */
export function applyEvent(state, probeId, message) {
  if (!message) return state
  switch (message.event) {
    case 'transition':
      return applyTransition(state, probeId, message.data, message.id)
    case 'result':
      return applyResult(state, probeId, message.data)
    case 'resync':
      return applyResync(state, probeId, message.data?.reason, message.data?.reset_cursor === true)
    default:
      return state
  }
}

/**
 * Apply one `transition` frame to the stored snapshot, by resource id (§10.3).
 *
 * A transition carries the resource's new state and nothing else: last check,
 * latency and result class arrive with the next snapshot. The state is applied
 * because it is the one field the snapshot and the stream both define.
 *
 * Only an applied transition bumps the tick its derived views watch.
 */
export function applyTransition(state, probeId, frame, frameId = null) {
  const p = probeEntry(state, probeId)
  if (!p.snapshot || !frame) return state

  const id = numericId(frameId !== null && frameId !== undefined ? frameId : frame.id)
  if (p.lastEventId !== null && id !== null && id <= p.lastEventId) {
    // Already applied (or already replayed): the live path and the replay path
    // are deduplicated by transition id (§10.3).
    return state
  }

  // Replay can include resources removed or disabled since the event. Advance
  // the log cursor even when the current snapshot can't apply the change.
  const next = applyTransitionToSnapshot(p.snapshot, frame)
  const changed = next !== p.snapshot
  const tickKey = `${frame.resource_kind}:${frame.resource_id}`
  const transitionTicks = p.transitionTicks || {}
  const applied = withProbe(state, probeId, {
    snapshot: next,
    lastEventId: id === null ? p.lastEventId : id,
    eventsSeen: p.eventsSeen + (changed ? 1 : 0),
    transitionTicks: changed
      ? { ...transitionTicks, [tickKey]: (transitionTicks[tickKey] || 0) + 1 }
      : transitionTicks,
  })
  // A transition moves its parents' derived counts whichever kind it is: a
  // monitor's new state is the input of every group that lists it, and a
  // group's new state is the input of the group above it. Rebuild every
  // group's counts from the document's own states so the group detail can
  // never explain a verdict with the figures that were true before the
  // transition (§12.1). An unknown resource leaves the document unchanged, so
  // there is nothing to recount.
  return changed ? recomputeGroupCounts(applied) : applied
}

/** Apply one transition to a snapshot document, returning a new document. */
export function applyTransitionToSnapshot(snapshot, frame) {
  const { resource_kind: kind, resource_id: id, to_state: to } = frame
  if (!id || !to || (kind !== 'monitor' && kind !== 'group')) return snapshot
  const key = kind === 'monitor' ? 'monitors' : 'groups'
  const list = snapshot[key]
  const row = Array.isArray(list) && list.find((item) => item.id === id)
  if (!row || row.enabled === false || row.state === 'EXCLUDED') return snapshot
  const updated = { ...row, state: to, last_transition: { at: frame.at || null, cause: frame.cause || null } }
  return { ...snapshot, [key]: list.map((item) => (item === row ? updated : item)) }
}

/**
 * Apply one live `result` frame to the stored snapshot (§10.3).
 *
 * A result is a completed check, not a state change: it carries the monitor's
 * fresh timing fields but the state and `last_transition` remain owned by the
 * transition path. Applying a result therefore moves `last_check_at`,
 * `next_check_at`, `latency_ms`, `result_class` and `error` only — a result
 * that says `DOWN` while the transition stream has not announced the move
 * leaves the badge on the state the transitions define.
 *
 * `resultTicks[monitor_id]` is bumped so the views that derive from this
 * monitor know their data is stale; it is not a cursor. The global `resultTick`
 * only backs the topbar total, so a result for monitor A cannot make monitor
 * B's history refetch. A result for a monitor this snapshot does not contain
 * (an unknown id, or one filtered out for this token) is ignored whole: there
 * is no row to update, and pretending otherwise would count a frame the panel
 * cannot show (§11.4).
 */
export function applyResult(state, probeId, result) {
  if (!result) return state
  const p = probeEntry(state, probeId)
  const snapshot = p.snapshot
  if (!snapshot || !Array.isArray(snapshot.monitors)) return state

  const monitorId = result.monitor_id
  if (typeof monitorId !== 'string' || monitorId.length === 0) return state
  if (!snapshot.monitors.some((m) => m.id === monitorId)) return state

  const monitors = snapshot.monitors.map((m) => (m.id === monitorId ? withResult(m, result) : m))
  const resultTicks = p.resultTicks || {}
  return withProbe(state, probeId, {
    snapshot: { ...snapshot, monitors },
    // The global count is the topbar's total; consumers that refetch data for
    // one resource key off `resultTicks` instead.
    resultTick: p.resultTick + 1,
    resultTicks: { ...resultTicks, [monitorId]: (resultTicks[monitorId] || 0) + 1 },
  })
}

/**
 * One monitor row with a result's timing fields applied. Only fields the frame
 * actually carries are replaced, so an older or partial frame cannot blank a
 * value with `undefined`; `scheduler_lag_ms` is deliberately left alone (it is
 * a scheduler observation, not a check result).
 */
function withResult(monitor, result) {
  const next = { ...monitor }
  if (has(result, 'at')) next.last_check_at = result.at
  if (has(result, 'next_check_at')) next.next_check_at = result.next_check_at
  if (has(result, 'latency_ms')) next.latency_ms = result.latency_ms
  if (has(result, 'result_class')) next.result_class = result.result_class
  if (has(result, 'error')) next.error = result.error
  return next
}

function has(object, key) {
  return Object.prototype.hasOwnProperty.call(object, key)
}

/** The state a snapshot holds for a child id, resolving monitors over groups (as the API does). */
export function resourceState(snapshot, id) {
  if (!snapshot) return null
  if (Array.isArray(snapshot.monitors)) {
    const m = snapshot.monitors.find((x) => x.id === id)
    if (m) return m.state
  }
  if (Array.isArray(snapshot.groups)) {
    const g = snapshot.groups.find((x) => x.id === id)
    if (g) return g.state
  }
  return null
}

/**
 * Count a group's children by state, in the same way the snapshot's
 * up/down/unknown/degraded counts are defined: EXCLUDED children (disabled, or
 * absent) contribute to nothing (§6.2, §6.3).
 */
export function childCounts(snapshot, group) {
  const counts = {
    up: 0, degraded: 0, down: 0, unknown: 0, excluded: 0, missing: 0, total: 0,
    availableWeight: 0, unknownWeight: 0,
  }
  const children = Array.isArray(group.children) ? group.children : []
  for (const childId of children) {
    const enabled = monitorEnabled(snapshot, childId)
    const state = resourceState(snapshot, childId)
    counts.total += 1
    if (state === null) {
      counts.missing += 1
      continue
    }
    if (enabled === false || state === 'EXCLUDED') {
      counts.excluded += 1
      continue
    }
    const weight = weightNumber(group.weights?.[childId]) ?? 0
    switch (state) {
      case 'UP':
        counts.up += 1
        counts.availableWeight += weight
        break
      case 'DEGRADED':
        counts.degraded += 1
        counts.availableWeight += weight
        break
      case 'DOWN':
        counts.down += 1
        break
      case 'UNKNOWN':
        counts.unknown += 1
        counts.unknownWeight += weight
        break
      default:
        break
    }
  }
  return counts
}

function monitorEnabled(snapshot, id) {
  const monitors = snapshot && snapshot.monitors
  if (!Array.isArray(monitors)) return null
  const m = monitors.find((x) => x.id === id)
  return m ? m.enabled !== false : null
}

/** Rebuild every group's child counts from the document's own states. */
export function recountGroups(snapshot) {
  if (!Array.isArray(snapshot.groups)) return snapshot
  const groups = snapshot.groups.map((g) => {
    // The server computed this group's counts over the children it was allowed
    // to show and reported `withheld_children` for the rest. Rebuilding the
    // figures from the visible children alone would silently turn "4 UP, 1
    // withheld" into "4 of 4 UP" — a count that reads as complete when it is
    // not (§11.4). Keep the server's figures and its withheld marker.
    if (Number(g && g.withheld_children) > 0) return g
    // A status-only group omits its policy and child counts entirely.
    // Inventing counts from the published children would present a subset as
    // the whole group, so the client keeps the document's silence instead of
    // filling it in.
    if (g.policy === undefined || g.policy === null || g.policy === '') return g
    const c = childCounts(snapshot, g)
    return {
      ...g,
      up_children: c.up,
      down_children: c.down,
      unknown_children: c.unknown,
      degraded_children: c.degraded,
      ...(g.policy === 'weighted' && g.weights_complete && !c.excluded && !c.missing
        ? { available_weight: c.availableWeight, unknown_weight: c.unknownWeight }
        : {}),
      // Names the source of the counts: the probe's own figures on a snapshot,
      // the client's reconstruction after a live transition. The UI says so.
      counts_source: 'client',
    }
  })
  return { ...snapshot, groups }
}

/**
 * Rebuild every group's derived child counts from the states the store holds,
 * for every probe. It is applied after any transition, so a group's
 * up/down/unknown/degraded figures always agree with its current children —
 * including a parent group whose child is another group whose state just
 * changed, which updating only the transitioned resource left stale (§12.1:
 * the group view must state which threshold decided the verdict from the
 * counts that are actually current).
 *
 * Pure: it reads `state.probes[*].snapshot` and returns new objects, leaving
 * the input untouched, and returns the input unchanged when it holds no
 * snapshot to recount.
 */
export function recomputeGroupCounts(state) {
  if (!state || !state.probes) return state
  let changed = false
  const probes = {}
  for (const [probeId, probe] of Object.entries(state.probes)) {
    if (probe && probe.snapshot) {
      const snapshot = recountGroups(probe.snapshot)
      if (snapshot !== probe.snapshot) {
        probes[probeId] = { ...probe, snapshot }
        changed = true
        continue
      }
    }
    probes[probeId] = probe
  }
  return changed ? { ...state, probes } : state
}

function numericId(value) {
  const n = typeof value === 'number' ? value : Number.parseInt(String(value ?? ''), 10)
  return Number.isFinite(n) ? n : null
}

// ---------------------------------------------------------------------------
// Service tree (§12.1)
// ---------------------------------------------------------------------------

/** Stable key for a resource inside the tree: the two id spaces are separate. */
export function nodeKey(kind, id) {
  return `${kind}:${id}`
}

/**
 * Build the service tree from a snapshot.
 *
 * Membership is the groups' `children` arrays, so a resource with several
 * parents appears once per parent; every node also carries the full parent list
 * so a shared dependency is rendered with all of its parents visible rather
 * than as a separate instance (§6.1, §12.1).
 *
 * The configuration forbids cycles (§4.3); the builder still terminates on one
 * (`cyclic` marks the back-edge) so a malformed snapshot cannot hang the UI.
 */
export function buildTree(snapshot) {
  const nodes = new Map()
  const monitors = (snapshot && snapshot.monitors) || []
  const groups = (snapshot && snapshot.groups) || []

  for (const g of groups) {
    nodes.set(nodeKey('group', g.id), {
      key: nodeKey('group', g.id),
      kind: 'group',
      id: g.id,
      name: g.name || g.id,
      state: g.state || 'UNKNOWN',
      enabled: true,
      group: g,
      monitor: null,
      parents: [],
      children: [],
      dangling: [],
      cyclic: false,
      synthetic: false,
    })
  }
  for (const m of monitors) {
    nodes.set(nodeKey('monitor', m.id), {
      key: nodeKey('monitor', m.id),
      kind: 'monitor',
      id: m.id,
      name: m.name || m.id,
      state: m.state || 'UNKNOWN',
      enabled: m.enabled !== false,
      group: null,
      monitor: m,
      parents: [],
      children: [],
      dangling: [],
      cyclic: false,
      synthetic: false,
    })
  }

  // A child id is resolved the way the API resolves it: monitors win a
  // collision with a group id.
  const resolve = (id) => nodes.get(nodeKey('monitor', id)) || nodes.get(nodeKey('group', id)) || null

  for (const g of groups) {
    const parent = nodes.get(nodeKey('group', g.id))
    const seen = new Set()
    for (const childId of Array.isArray(g.children) ? g.children : []) {
      const child = resolve(childId)
      if (!child) {
        // The snapshot names a child it does not contain. Rendering it as a gap
        // is honest; omitting it would hide a configuration that does not
        // reconcile with the state document.
        parent.dangling.push(String(childId))
        continue
      }
      if (seen.has(child.key)) continue
      seen.add(child.key)
      child.parents.push({ kind: parent.kind, id: parent.id })
      parent.children.push(child)
    }
  }

  const all = [...nodes.values()]
  const roots = all.filter((n) => n.parents.length === 0)

  // A cycle leaves its members with parents and no root, which would hide them
  // entirely. Mark the back-edge during the walk and surface anything
  // unreachable as its own root instead.
  const visited = new Set()
  const walk = (node, ancestors) => {
    if (ancestors.has(node.key)) {
      node.cyclic = true
      return
    }
    visited.add(node.key)
    const nextAncestors = new Set(ancestors)
    nextAncestors.add(node.key)
    for (const child of node.children) walk(child, nextAncestors)
  }
  for (const node of roots) walk(node, new Set())

  for (const node of all) {
    if (!visited.has(node.key)) {
      node.synthetic = true // reachable only through a cycle
      roots.push(node)
      walk(node, new Set())
    }
  }

  sortTree(roots)

  const index = new Map()
  const indexAll = (list, seen) => {
    for (const node of list) {
      if (seen.has(node.key)) continue
      seen.add(node.key)
      if (!index.has(node.key)) index.set(node.key, node)
      indexAll(node.children, seen)
    }
  }
  indexAll(roots, new Set())

  return { roots, index, nodeCount: all.length }
}

// sortTree orders every level groups-first and by name, and sorts each node's
// children exactly once: a shared node is reached from every parent, and a
// cyclic membership would otherwise recurse forever.
function sortTree(roots) {
  const seen = new Set()
  const walk = (nodes) => {
    nodes.sort(compareNodes)
    for (const node of nodes) {
      if (seen.has(node.key)) continue
      seen.add(node.key)
      walk(node.children)
    }
  }
  walk(roots)
}

function compareNodes(a, b) {
  if (a.kind !== b.kind) return a.kind === 'group' ? -1 : 1
  const an = a.name.toLowerCase()
  const bn = b.name.toLowerCase()
  if (an !== bn) return an < bn ? -1 : 1
  return a.id < b.id ? -1 : a.id > b.id ? 1 : 0
}

/**
 * Filter the tree by a search string over id and name (§12.1). A node is kept
 * when it matches or when any descendant does; kept ancestors are marked as
 * context so the UI can show the path without pretending they matched.
 */
export function filterTree(roots, needle) {
  const q = (needle || '').trim().toLowerCase()
  const result = { matched: new Set(), context: new Set(), query: q }
  if (q === '') return result

  const walk = (node) => {
    let hit = false
    for (const child of node.children) {
      if (walk(child)) hit = true
    }
    const selfMatches = node.id.toLowerCase().includes(q) || node.name.toLowerCase().includes(q)
    if (selfMatches) {
      result.matched.add(node.key)
      hit = true
    } else if (hit) {
      result.context.add(node.key)
    }
    return hit
  }
  for (const root of roots) walk(root)
  return result
}

/**
 * Whether a tree node renders expanded (§4.3).
 *
 * A non-empty filter wins over collapse: while searching, only the branches
 * that lead to a match (the match itself, or an ancestor kept as context) are
 * open, even if the user had collapsed that group. The filter is therefore
 * never hidden behind a stale toggle, and clearing it restores the previous
 * expansion because `toggled` is left untouched.
 *
 * With no filter the explicit toggle wins, and the first two levels are open by
 * default so a first paint shows the aggregates and their immediate children.
 */
export function nodeOpen(key, depth, toggled, filter) {
  if (filter && filter.query) {
    return Boolean(filter.matched && filter.matched.has(key)) || Boolean(filter.context && filter.context.has(key))
  }
  const explicit = toggled ? toggled[key] : undefined
  if (explicit !== undefined) return explicit
  return depth < 2
}

// ---------------------------------------------------------------------------
// Group decisions (§6.2.1, §6.4, §12.1)
// ---------------------------------------------------------------------------

/**
 * Resolve the §6.4 degraded budget the daemon actually applies, from the
 * configured group document alone.
 *
 * An explicit `tolerate_degraded` wins. An omitted key (`null` on the wire) is
 * `0` for `ANY` — the policy's own default (§6.2, §6.4, spec decision 3) — and
 * unlimited (`null`) for every other policy. This mirrors `effectiveTolerance`
 * in internal/eval; the API keeps transmitting the configured null, so every
 * consumer has to apply the policy rule itself rather than reading the field
 * policy-blind.
 */
export function effectiveTolerance(group) {
  const configured = group?.tolerate_degraded
  if (configured !== null && configured !== undefined) {
    return num(configured)
  }
  return group?.policy === 'any' ? 0 : null
}

/**
 * The effective budget plus the two facts the panel's tolerance row needs:
 * whether the figure is the `ANY` policy default rather than an explicit
 * setting (`defaulted`), and whether the visible degraded children exceed it
 * (`exceeded`, with the `over` count). A `null` budget is unlimited, so it can
 * never be exceeded.
 *
 * `visible` says whether the row belongs in the document at all: either the key
 * is present (an explicit value or an API-shaped `null`) or the policy resolves
 * a budget without it (`ANY`'s default `0`). An absent key on another policy is
 * unlimited with nothing to display. Using the resolved budget here, rather than
 * the raw field, keeps the row and the exceeded badge consistent with
 * `groupDecision`, which resolves the same default.
 *
 * `exceeded` is only meaningful when the snapshot carries the four child
 * counts; a document without them stays unjudged, exactly like the component's
 * `hasChildCounts` guard.
 */
export function toleranceStatus(group) {
  const configured = group?.tolerate_degraded
  const omitted = configured === null || configured === undefined
  const budget = effectiveTolerance(group)
  const visible = !omitted || budget !== null
  const countsKnown = ['up_children', 'down_children', 'unknown_children', 'degraded_children'].every((key) =>
    Number.isFinite(group?.[key]),
  )
  const over = countsKnown && budget !== null ? num(group.degraded_children) - budget : 0
  return {
    budget,
    visible,
    defaulted: omitted && group?.policy === 'any',
    exceeded: over > 0,
    over: over > 0 ? over : 0,
  }
}

/**
 * Explain which threshold decided a group's current state (§12.1).
 *
 * The reported state is authoritative and is never replaced by this
 * computation; the function's job is to state the rule that produced it, from
 * the counts the snapshot carries, and to say so plainly when the counts cannot
 * account for the state (a document read mid-update, or a WEIGHTED group whose
 * weights the snapshot does not carry).
 *
 * Returns `{ state, decidedBy, available, threshold, floor, reason, verified }`
 * where `decidedBy` is one of `quorum`, `floor`, `tolerance`, `children`,
 * `unknown`, `empty`, `unavailable`, plus `withheld` when the document was
 * filtered for this token.
 *
 * Two Phase 6 shapes are not evidence of a contradiction and must not be
 * rendered as one: a status-only group omits its policy and thresholds
 * (`reduced: true`), and a filtered group withholds children and/or weight
 * evidence (`withheld: true`). In both cases the reported state is shown and
 * the panel says its inputs are not visible, rather than claiming the state
 * does not follow from counts it was never given.
 */
export function groupDecision(group) {
  const counts = {
    up: num(group.up_children),
    down: num(group.down_children),
    unknown: num(group.unknown_children),
    degraded: num(group.degraded_children),
  }
  const available = counts.up + counts.degraded
  const threshold = num(group.quorum_threshold)
  const floor = num(group.degraded_floor)
  const tolerated = group.tolerate_degraded === null || group.tolerate_degraded === undefined
    ? null
    : num(group.tolerate_degraded)
  const n = counts.up + counts.degraded + counts.down + counts.unknown
  const withheldChildren = Math.max(0, num(group.withheld_children))
  const state = group.state

  let decidedBy = 'children'
  let reason = ''
  let verified = true

  // The status-only projection keeps id/name/state/published/children and
  // drops the policy, the thresholds and every count: there is nothing here to
  // verify, and no contradiction to report.
  if (group.policy === undefined || group.policy === null || group.policy === '') {
    return {
      state,
      decidedBy: 'unavailable',
      available,
      threshold: null,
      floor: null,
      reason: 'the group document was filtered for this token: policy, thresholds and child counts are not included',
      verified: false,
      counts,
      n,
      reduced: true,
    }
  }

  if (state === 'EXCLUDED') {
    return { state, decidedBy: 'disabled', available, threshold, floor, reason: 'group is disabled', verified: true, counts, n }
  }

  if (group.policy === 'weighted') {
    // A filtered group reports `weights_complete: false` and null weight sums.
    // The panel must not turn that into "unverified" (a claim about arithmetic
    // it can see) nor "contradictory": the evidence is withheld (§11.4).
    if (group.weights_complete === false || withheldChildren > 0) {
      return {
        state,
        decidedBy: 'withheld',
        available,
        threshold,
        floor,
        reason: withheldReason(withheldChildren, 'weighted verdict'),
        verified: false,
        counts,
        n,
        withheld: true,
      }
    }

    // A WEIGHTED verdict is verifiable only when the snapshot carries the
    // weight sums (§10.2). An older probe reports none; then the panel states
    // the configured threshold and does not claim to have checked the
    // arithmetic.
    const availableWeight = weightNumber(group.available_weight)
    const unknownWeight = weightNumber(group.unknown_weight)
    const totalWeight = weightNumber(group.total_weight)

    if (
      availableWeight !== null &&
      unknownWeight !== null &&
      totalWeight !== null &&
      totalWeight > 0 &&
      weightEvidenceConsistent(group, availableWeight, unknownWeight, totalWeight)
    ) {
      // §6.2's WEIGHTED table, in weight units:
      //   Σw(available) >= T            -> UP (then the tolerance pass);
      //   Σw(available + unknown) >= T  -> UNKNOWN;
      //   Σw(available) >= F            -> DEGRADED;
      //   Σw(available + unknown) >= F  -> UNKNOWN; else DOWN.
      const k = threshold
      const f = floor > 0 ? floor : 1

      if (k > 0 && availableWeight >= k) {
        decidedBy = 'quorum'
        reason = `quorum met in weight units (Σw ${availableWeight}/${k} available)`
        verified = state === 'UP'
        // §6.4, applied to the policy's own UP and only after it: the tolerance
        // can lower UP to DEGRADED and never manufacture a verdict.
        if (tolerated !== null && counts.degraded > tolerated) {
          decidedBy = 'tolerance'
          reason = `quorum met in weight units (Σw ${availableWeight}/${k}), but ${counts.degraded} degraded children exceed tolerate_degraded ${tolerated}`
          verified = state === 'DEGRADED'
        }
      } else if (k > 0 && availableWeight + unknownWeight >= k) {
        decidedBy = 'unknown'
        reason = `below the weight quorum in weight units (Σw ${availableWeight}/${k} available) but Σw ${availableWeight + unknownWeight} with UNKNOWN could still reach it`
        verified = state === 'UNKNOWN'
      } else if (availableWeight >= f) {
        decidedBy = 'floor'
        reason = `below the weight quorum (Σw ${availableWeight}/${k === 0 ? 'not reported' : k}) but at or above the floor ${f} in weight units`
        verified = state === 'DEGRADED'
      } else if (availableWeight + unknownWeight >= f) {
        decidedBy = 'unknown'
        reason = `below the floor ${f} on known children (Σw ${availableWeight} available) but Σw ${availableWeight + unknownWeight} with UNKNOWN could still raise it in weight units`
        verified = state === 'UNKNOWN'
      } else {
        decidedBy = 'floor'
        reason = `below the floor ${f} in weight units (Σw ${availableWeight} available)`
        verified = state === 'DOWN'
      }
      return { state, decidedBy, available, threshold: k, floor: f, reason, verified, counts, n }
    }

    decidedBy = 'unavailable'
    verified = false
    reason =
      state === 'UP'
        ? `quorum met in weight units (threshold ${threshold === 0 ? 'not reported' : threshold})`
        : state === 'DEGRADED'
          ? `below the configured weight quorum but at or above the floor`
          : state === 'DOWN'
            ? `below the degraded floor in weight units`
            : `weighted verdict undecided`
    reason += '; child weights are not in the snapshot, so the arithmetic cannot be verified here'
    return { state, decidedBy, available, threshold, floor, reason, verified, counts, n }
  }

  // Every other policy needs the whole child set: the server evaluates the
  // verdict over all children but reports counts over the visible ones only.
  // Recomputing a verdict from the visible counts would silently drop the
  // withheld children, so the panel states that the evidence is incomplete.
  if (withheldChildren > 0) {
    return {
      state,
      decidedBy: 'withheld',
      available,
      threshold,
      floor,
      reason: withheldReason(withheldChildren, 'verdict'),
      verified: false,
      counts,
      n,
      withheld: true,
    }
  }

  if (n === 0) {
    decidedBy = 'empty'
    reason = 'no enabled children'
    return { state, decidedBy, available, threshold, floor, reason, verified: state === 'DOWN', counts, n }
  }

  if (group.policy === 'all') {
    // ALL has no band: n is the derived quorum threshold and any DOWN wins.
    if (counts.down > 0) {
      decidedBy = 'children'
      reason = `${counts.down} of ${n} enabled children DOWN`
      verified = state === 'DOWN'
    } else if (counts.unknown > 0) {
      decidedBy = 'unknown'
      reason = `${counts.unknown} of ${n} enabled children UNKNOWN: the verdict is not decided`
      verified = state === 'UNKNOWN'
    } else {
      decidedBy = 'quorum'
      reason = `all ${n} enabled children are available`
      verified = state === 'UP' || state === 'DEGRADED'
    }
    if (tolerated !== null && counts.degraded > tolerated && (state === 'DEGRADED' || state === 'UP')) {
      decidedBy = 'tolerance'
      reason = `all ${n} enabled children available, but ${counts.degraded} degraded exceeds tolerate_degraded ${tolerated}`
      verified = state === 'DEGRADED' || tolerated >= counts.degraded
    }
    return { state, decidedBy, available, threshold: n, floor: n, reason, verified, counts, n }
  }

  if (group.policy === 'any') {
    // ANY's §6.2 table is uniform — there is no collapsed branch:
    //   n == 0            -> DOWN       (handled above as `empty`)
    //   available == n    -> UP         -> §6.4 tolerance pass
    //   available >= f    -> DEGRADED
    //   available + unknown >= f -> UNKNOWN
    //   otherwise         -> DOWN
    // DEGRADED children count as available (§6.3). The policy row therefore
    // never reports lost redundancy by itself; the tolerance pass does, and an
    // omitted tolerance is 0 for ANY (spec decision 3). Every other policy
    // keeps "omitted = unlimited", which is why the allowance is resolved here
    // and not in the shared read above.
    const k = n
    const f = floor > 0 ? floor : 1
    const budget = effectiveTolerance(group)
    if (available === n) {
      decidedBy = 'quorum'
      reason = `every one of ${n} enabled children is available (quorum ${k})`
      verified = state === 'UP'
      if (counts.degraded > budget) {
        // §6.4 applied to the policy's own UP: the tolerance pass may lower UP
        // to DEGRADED and never manufacture a verdict.
        decidedBy = 'tolerance'
        reason = `${counts.degraded} degraded child${counts.degraded === 1 ? '' : 'ren'} absorbed by the tolerance budget: the count exceeds tolerate_degraded ${budget}, so the policy's UP is lowered to DEGRADED`
        verified = state === 'DEGRADED'
      }
    } else if (available >= f) {
      decidedBy = 'floor'
      reason = `${available} of ${n} enabled children available: below the quorum ${k} but at or above the floor ${f}, so redundancy is reduced rather than lost`
      verified = state === 'DEGRADED'
    } else if (available + counts.unknown >= f) {
      decidedBy = 'unknown'
      reason = `below the floor ${f} on known children (${available} available), but ${counts.unknown} UNKNOWN children could still raise it`
      verified = state === 'UNKNOWN'
    } else {
      decidedBy = 'floor'
      reason = `below the floor ${f} (${available} of ${n} available)`
      verified = state === 'DOWN'
    }
    return { state, decidedBy, available, threshold: k, floor: f, reason, verified, counts, n }
  }

  // QUORUM (and any policy whose threshold is configured), §6.2:
  //   available >= k -> UP; available + unknown >= k -> UNKNOWN;
  //   available >= f -> DEGRADED; available + unknown >= f -> UNKNOWN; else DOWN.
  const k = threshold
  const f = floor
  if (k > 0 && available >= k) {
    decidedBy = 'quorum'
    reason = `quorum met (${available}/${k} available children)`
    verified = state === 'UP' || state === 'DEGRADED'
    if (tolerated !== null && counts.degraded > tolerated) {
      decidedBy = 'tolerance'
      reason = `quorum met (${available}/${k}), but ${counts.degraded} degraded children exceed tolerate_degraded ${tolerated}`
      verified = state === 'DEGRADED'
    }
  } else if (k > 0 && available + counts.unknown >= k) {
    decidedBy = 'unknown'
    reason = `below quorum (${available}/${k} available) but ${counts.unknown} UNKNOWN children could still decide it`
    verified = state === 'UNKNOWN'
  } else if (f > 0 && available >= f) {
    decidedBy = 'floor'
    reason = `below quorum (${available}/${k === 0 ? 'not reported' : k}) but at or above the floor ${f}`
    verified = state === 'DEGRADED'
    if (tolerated !== null && counts.degraded > tolerated) {
      decidedBy = 'tolerance'
      reason = `at or above the floor ${f} (${available} available), and ${counts.degraded} degraded children exceed tolerate_degraded ${tolerated}`
    }
  } else if (f > 0 && available + counts.unknown >= f) {
    decidedBy = 'unknown'
    reason = `below the floor ${f} on known children, but ${counts.unknown} UNKNOWN children could still raise it`
    verified = state === 'UNKNOWN'
  } else {
    decidedBy = 'floor'
    reason = `below the floor ${f} (${available} available)`
    verified = state === 'DOWN'
  }
  return { state, decidedBy, available, threshold: k, floor: f, reason, verified, counts, n }
}

/**
 * One compact sentence for the group header, e.g.
 *   `UP — quorum met (2/2 available children, threshold 2)`
 *   `DEGRADED — below quorum (1/3) but at or above floor 1`
 *   `DOWN — below floor 1`
 */
export function groupDecisionLine(group) {
  const d = groupDecision(group)
  if (d.decidedBy === 'empty') return `${d.state} — ${d.reason} (derived quorum threshold ${d.threshold})`
  if (d.decidedBy === 'unavailable' || d.decidedBy === 'withheld') return `${d.state} — ${d.reason}`
  const suffix = d.verified ? '' : ' [reported state does not follow from these counts]'
  return `${d.state} — ${d.reason}${suffix}`
}

/** Why the panel cannot verify a filtered group's verdict, without naming anything hidden. */
function withheldReason(withheldChildren, what) {
  const hidden =
    withheldChildren > 0
      ? `${withheldChildren} unpublished child resource${withheldChildren === 1 ? '' : 's'}`
      : 'Child evidence'
  return `${hidden} withheld from this token: the ${what} cannot be verified here (evidence withheld)`
}

function num(value) {
  const n = typeof value === 'number' ? value : Number.parseInt(String(value ?? ''), 10)
  return Number.isFinite(n) ? n : 0
}

/**
 * A weight sum as the snapshot reports it, or null when the field is absent.
 * Missing must stay distinct from a genuine zero: zero is a real sum the
 * WEIGHTED table can be applied to, whereas an absent field means an older
 * probe whose snapshot cannot verify the verdict at all.
 */
function weightNumber(value) {
  if (value === null || value === undefined) return null
  const n = typeof value === 'number' ? value : Number.parseInt(String(value), 10)
  return Number.isFinite(n) ? n : null
}

/**
 * weightEvidenceConsistent checks that the three sums can describe the same
 * children the snapshot lists. A snapshot that fails this is not trusted for a
 * WEIGHTED verdict: the panel would otherwise "verify" arithmetic over numbers
 * that do not add up (e.g. a corrupt or partially older document).
 *
 * It is deliberately a consistency check, not a re-evaluation: the panel does
 * not know which children are UP vs UNKNOWN from the sums alone, but it does
 * know the weights map must sum to total_weight and every enabled child must
 * have one.
 */
function weightEvidenceConsistent(group, available, unknown, total) {
  if (available < 0 || unknown < 0) return false
  if (available + unknown > total) return false
  const weights = group.weights
  // This probe always publishes the weights map with the sums. Absent weights
  // means a partial/older document, and the panel does not verify arithmetic it
  // cannot tie back to the listed children.
  if (weights === undefined || weights === null || typeof weights !== 'object') return false
  const children = Array.isArray(group.children) ? group.children : Object.keys(weights)
  let sum = 0
  for (const child of children) {
    const w = weightNumber(weights[child])
    if (w === null || w < 1) return false
    sum += w
  }
  return sum === total
}

// ---------------------------------------------------------------------------
// Monitor timing (§7, §12.2)
// ---------------------------------------------------------------------------

/** True for a monitor the daemon does not schedule: it waits for `POST /api/v1/push/{id}` (§5.4.4). */
export function isPush(monitor) {
  return Boolean(monitor) && monitor.type === 'push'
}

/** One metadata value as text: the string itself, everything else its JSON shape. */
function metadataValue(value) {
  if (typeof value === 'string') return value
  let text
  try {
    text = JSON.stringify(value)
  } catch {
    text = String(value)
  }
  return text === undefined ? '' : text
}

/**
 * A check result's rich metadata (§5.5) as one compact line: `key=value` pairs
 * with the keys sorted, non-string values JSON-encoded so an object or array
 * keeps its shape. Every value is capped at 200 characters, so a pasted log
 * line or a certificate body cannot push the results table out of the page.
 * No metadata is `''`: the caller decides how to render "nothing".
 */
export function formatMetadata(metadata) {
  if (!metadata || typeof metadata !== 'object' || Array.isArray(metadata)) return ''
  const keys = Object.keys(metadata).sort()
  if (keys.length === 0) return ''
  return keys
    .map((key) => {
      const value = metadataValue(metadata[key])
      return `${key}=${value.length > 200 ? value.slice(0, 200) : value}`
    })
    .join(', ')
}

/**
 * `formatMetadata` with the push monitor's historical "no extras" dash. Push
 * results carried extras before metadata was generalised, so the old helper
 * stays exported and keeps its contract: an empty payload is `—`, never an
 * empty string that would read as "there was metadata and it was blank".
 */
export function formatExtras(metadata) {
  const text = formatMetadata(metadata)
  return text === '' ? '—' : text
}

/**
 * A monitor whose `next_check_at` has passed is overdue, not recently checked
 * (§12.2). The comparison is against the caller's `now` so the render is a
 * function of its inputs rather than of the clock.
 *
 * `graceMS` is the probe's configured `risu.overdue_grace`
 * (`probe.overdue_grace_ms` in the snapshot). It only suppresses the flag: a
 * check is overdue when `now` is later than `next_check_at + grace`, and the
 * reported `lateMS` remains the true lateness `now - next_check_at`, so the
 * displayed delay never includes the grace. Zero (the default when the field is
 * absent) means flag as soon as the check is due.
 *
 * A push monitor is never scheduled, so it is never overdue — stated up front
 * rather than left to the absent `next_check_at`, so a snapshot that starts
 * carrying one cannot produce a phantom overdue.
 *
 * `snapshotAgeMS` is the age of the snapshot the schedule was read from. A
 * snapshot too old to judge this monitor's schedule (`!scheduleFresh`) is not
 * evidence about it at all: the stale banner already says so, and flagging a
 * check from it would be a phantom overdue (§4.1). One poll of slack
 * (`SNAPSHOT_REFRESH_MS`) is added to the grace so a check is only flagged once
 * the panel has had a full refresh interval to observe the new schedule.
 */
export function overdue(monitor, now, graceMS = 0, snapshotAgeMS = null) {
  if (isPush(monitor)) return null
  if (!monitor || !monitor.next_check_at) return null
  if (snapshotAgeMS !== null && snapshotAgeMS !== undefined && !scheduleFresh(monitor, snapshotAgeMS)) {
    return null
  }
  const next = Date.parse(monitor.next_check_at)
  if (!Number.isFinite(next)) return null
  const at = now instanceof Date ? now.getTime() : Number(now)
  if (!Number.isFinite(at)) return null
  const grace = Number(graceMS)
  const late = at - next
  const threshold = (Number.isFinite(grace) && grace > 0 ? grace : 0) + SNAPSHOT_REFRESH_MS
  if (late <= threshold) return null
  return { lateMS: late, nextAt: monitor.next_check_at }
}

/**
 * When a push monitor's next push is expected: `last_check_at + interval_ms` as
 * an ISO string. Push monitors have no `next_check_at` (nothing schedules them),
 * so the expected cadence is the only schedule the panel can state (§5.4.4).
 * Null for a non-push monitor, and for a missing or unparseable input: an
 * expectation the panel cannot compute is not reported as "due now".
 */
export function nextExpectedAt(monitor) {
  if (!isPush(monitor)) return null
  if (!monitor.last_check_at) return null
  const last = Date.parse(monitor.last_check_at)
  if (!Number.isFinite(last)) return null
  if (!Number.isFinite(monitor.interval_ms)) return null
  const date = new Date(last + monitor.interval_ms)
  // A huge but finite interval_ms overflows the Date range; a schedule the
  // panel cannot represent is unknown, not an error.
  if (Number.isNaN(date.getTime())) return null
  return date.toISOString()
}

/**
 * A result older than the monitor's `max_age` would be UNKNOWN; the panel does
 * not know `max_age`, so it reports age and lets the state badge carry the
 * verdict (§5.4.4). Returning null for a missing timestamp keeps "never
 * checked" distinct from "checked at the epoch".
 */
export function checkAge(monitor, now) {
  if (!monitor || !monitor.last_check_at) return null
  const at = Date.parse(monitor.last_check_at)
  if (!Number.isFinite(at)) return null
  const ms = (now instanceof Date ? now.getTime() : Number(now)) - at
  if (!Number.isFinite(ms)) return null
  return { ageMS: ms, at: monitor.last_check_at }
}

/**
 * How old the probe's stored snapshot is, in milliseconds, measured from the
 * time the panel received it, with the snapshot's own `generated_at` as a
 * fallback when no receive time was recorded. Null when neither is known: an
 * age the panel cannot measure must not be reported as zero (§12.2).
 */
export function snapshotAge(probe, now) {
  const at = now instanceof Date ? now.getTime() : Number(now)
  if (!Number.isFinite(at)) return null
  const fetched = probe ? probe.snapshotFetchedAt : null
  const base = Number.isFinite(fetched)
    ? fetched
    : probe && probe.snapshot
      ? Date.parse(probe.snapshot.generated_at)
      : NaN
  if (!Number.isFinite(base)) return null
  // A clock that drifts between the panel and the probe can make the age
  // negative; an age below zero is not a fact the panel can report.
  return Math.max(0, at - base)
}

/**
 * The monitor's own check interval in milliseconds, or null when the snapshot
 * does not carry one. §10.2's snapshot has no interval field today, so the
 * common case is null and the fallback bound applies; the shapes here are the
 * ones a snapshot could grow into (§10.3 allows the document to grow).
 */
export function monitorIntervalMS(monitor) {
  if (!monitor) return null
  if (Number.isFinite(monitor.interval_ms)) return monitor.interval_ms
  if (Number.isFinite(monitor.interval_seconds)) return monitor.interval_seconds * 1000
  if (typeof monitor.interval === 'number' && Number.isFinite(monitor.interval)) return monitor.interval * 1000
  if (typeof monitor.interval === 'string') return parseDurationMS(monitor.interval)
  return null
}

function parseDurationMS(text) {
  const match = /^(\d+(?:\.\d+)?)(ms|s|m|h)$/.exec(text.trim())
  if (!match) return null
  const value = Number.parseFloat(match[1])
  switch (match[2]) {
    case 'ms':
      return value
    case 's':
      return value * 1000
    case 'm':
      return value * 60000
    default:
      return value * 3600000
  }
}

/**
 * Whether a snapshot of the given age is fresh enough to judge this monitor's
 * schedule (§7, §12.2). Fresh means younger than `max(2 × interval, 30s)`; an
 * interval the snapshot does not carry falls back to the 30s bound. A stale
 * snapshot is not evidence about whether a check is overdue, so the UI must
 * say the schedule is unknown instead of claiming it "has not run".
 */
export function scheduleFresh(monitor, snapshotAgeMS) {
  if (snapshotAgeMS === null || snapshotAgeMS === undefined) return false
  const age = Number(snapshotAgeMS)
  if (!Number.isFinite(age)) return false
  const interval = monitorIntervalMS(monitor)
  const bound = interval === null ? SNAPSHOT_FRESH_FALLBACK_MS : Math.max(2 * interval, SNAPSHOT_FRESH_FALLBACK_MS)
  return age < bound
}

/**
 * The projection a snapshot represents, as the header chip's label (§4.9).
 *
 * A status-only projection strips a group's `policy` (with its thresholds and
 * child counts), so a group without one is the existing evidence of a reduced
 * view; `GroupDetail` already infers the same thing from the document alone.
 *
 * `null` means "claim nothing": a snapshot with no groups carries no evidence
 * either way (a status-only token may simply have published monitors and no
 * groups), and a full projection needs no badge. Only a group that positively
 * proves the reduction earns `'status-only'`. No server field is added.
 */
export function projectionLabel(snapshot) {
  const groups = snapshot && Array.isArray(snapshot.groups) ? snapshot.groups : []
  if (groups.length === 0) return null
  const reduced = groups.some(
    (group) => !group || group.policy === undefined || group.policy === null || group.policy === '',
  )
  return reduced ? 'status-only' : null
}

/**
 * The overview counters the header shows: monitor verdicts and group verdicts
 * in separate buckets (§4.2). A group's DOWN is not a monitor's DOWN, and a
 * monitor is never DEGRADED — sharing buckets made the header say "1 DOWN" for
 * two unrelated resources, and made the monitor total count groups.
 */
export function summarise(snapshot) {
  const monitors = emptyCounts()
  const groups = emptyCounts()
  if (snapshot) {
    for (const m of snapshot.monitors || []) {
      monitors.total += 1
      if (m.enabled === false) {
        monitors.excluded += 1
        continue
      }
      count(monitors, m.state)
    }
    for (const g of snapshot.groups || []) {
      groups.total += 1
      count(groups, g.state)
    }
  }
  return { monitors, groups }
}

function emptyCounts() {
  return { total: 0, up: 0, degraded: 0, down: 0, unknown: 0, excluded: 0 }
}

function count(bucket, state) {
  switch (state) {
    case 'UP':
      bucket.up += 1
      break
    case 'DEGRADED':
      bucket.degraded += 1
      break
    case 'DOWN':
      bucket.down += 1
      break
    case 'EXCLUDED':
      bucket.excluded += 1
      break
    default:
      bucket.unknown += 1
      break
  }
}
