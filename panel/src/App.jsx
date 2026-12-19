import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ConnectionBadge } from './Badge.jsx'
import GroupDetail from './GroupDetail.jsx'
import Incidents from './Incidents.jsx'
import MonitorDetail from './MonitorDetail.jsx'
import PublicDetail from './PublicDetail.jsx'
import PublicStatus from './PublicStatus.jsx'
import Silences from './Silences.jsx'
import Tree from './Tree.jsx'
import Warnings from './Warnings.jsx'
import {
  UPDATE_MODES,
  clearToken,
  fetchPublicStatus,
  fetchSnapshot,
  getServerLabel,
  getToken,
  getUpdateMode,
  openStream,
  setUpdateMode as saveUpdateMode,
} from './api.js'
import { RANGES, relative, timestamp } from './format.js'
import { classifyPublicStatus } from './publicStatus.js'
import { hashForSelection, selectionFromHash } from './router.js'
import {
  Connection,
  LOCAL_PROBE_ID,
  SNAPSHOT_REFRESH_MS,
  applyEvent,
  applyResult,
  applySnapshot,
  buildTree,
  connectReason,
  emptyState,
  probeEntry,
  probeIdOf,
  projectionLabel,
  setConnection,
  setStreamOpen,
  snapshotAge,
  summarise,
} from './store.js'

/**
 * The panel shell (§12).
 *
 * The snapshot is authoritative and the event stream applies deltas to it
 * (§10.3). The order is the correctness argument, so it is fixed:
 *
 *   1. fetch `/api/v1/state` (the snapshot);
 *   2. open `/api/v1/events` at cursor 0, so the retained transition log is
 *      replayed from the beginning. Every transition committed between the
 *      snapshot read and the stream opening is therefore delivered and applied
 *      — idempotently, because the store deduplicates by transition id and the
 *      snapshot already reflects anything up to its own position.
 *
 * The store keeps the highest applied transition id as its cursor. Reconnects
 * resume from that cursor instead of 0 (the non-secret cursor travels in the
 * `last_event_id` query parameter; the bearer token is a request header). A
 * `resync` frame means the stream can no longer re-anchor the client: the
 * panel refetches the snapshot and keeps its cursor unless a restored probe
 * explicitly asks it to reset (§10.3).
 *
 * The store is keyed by probe id (D17), so a second probe is additive: this
 * component renders the active one and nothing here assumes there is only one.
 *
 * The live-update tier is a user preference (`risu.updates`):
 *
 *   `results`     — stream transitions and live check results;
 *   `transitions` — stream transitions only (the default);
 *   `polling`     — no stream at all, the snapshot poll is the data path.
 *
 * The snapshot poll runs in every tier as a fallback, so switching tiers never
 * takes data away for longer than one interval.
 */
const UPDATE_MODE_HINTS = {
  results: 'stream transitions and live check results',
  transitions: 'stream transitions; snapshot poll for everything else',
  polling: 'no event stream; snapshot poll only',
}

export default function App() {
  const [state, setState] = useState(emptyState)
  // The selection is addressable: the initial view comes from the hash, so a
  // reload or a shared link restores it, and every new selection writes back.
  const [selection, setSelection] = useState(() =>
    selectionFromHash(typeof window !== 'undefined' ? window.location.hash : ''),
  )
  const [search, setSearch] = useState('')
  const [range, setRange] = useState(RANGES[1].seconds)
  const [now, setNow] = useState(() => Date.now())
  // The tier is read once at mount and applied without a reload: changing it
  // re-runs the stream effect (closing the old stream) and takes effect on the
  // next render.
  const [updateMode, setUpdateMode] = useState(getUpdateMode)
  // The anonymous public document, fetched only after `/state` answered 401.
  // The authenticated shell is never attempted in that state (§16 Phase 6).
  const [publicView, setPublicView] = useState({ status: 'loading', data: null, error: '' })
  const activeProbe = state.activeProbe || LOCAL_PROBE_ID
  const probe = probeEntry(state, activeProbe)
  const snapshot = probe.snapshot
  const hasSnapshot = Boolean(snapshot)
  // A 401, a 403 or a failed request means the panel cannot use the daemon.
  // That ejects to the connect screen only while there is no snapshot to show:
  // a transient refetch failure must not throw away a live shell. Once a
  // snapshot exists the shell (and its connection badge) keeps rendering.
  const reason = connectReason(probe.connection)
  const unauthenticated = reason === 'unauthenticated'
  const showConnect = Boolean(reason) && !snapshot

  // The stream effect reads the cursor out of the live state without depending
  // on it: the effect must open the stream once per (ready, probe), not once
  // per applied transition, but a reconnect has to resume from the cursor that
  // is current at the moment it reopens.
  const stateRef = useRef(state)
  useEffect(() => {
    stateRef.current = state
  }, [state])

  // Deep links (§4.6). The hash is the address of the current view: a
  // `hashchange` (back/forward, an edited or shared URL) restores the
  // selection, and a new selection writes the canonical hash back. The two
  // effects cannot loop: a write produces the hash that parses back to the same
  // selection, so the write effect finds nothing to change on the next pass.
  //
  // The mount effect normalises the address the user landed on (an unencoded
  // id, a stray trailing slash) with `replaceState`, so the panel does not add
  // a duplicate history entry just for reading its own link. Selections the
  // user makes afterwards assign `location.hash`, which pushes an entry, so
  // Back returns to the previous view.
  useEffect(() => {
    if (typeof window === 'undefined') return
    const want = hashForSelection(selectionFromHash(window.location.hash))
    if (window.location.hash === want) return
    window.history.replaceState(
      null,
      '',
      `${window.location.pathname}${window.location.search}${want}`,
    )
  }, [])

  useEffect(() => {
    if (typeof window === 'undefined') return undefined
    const onHashChange = () => setSelection(selectionFromHash(window.location.hash))
    window.addEventListener('hashchange', onHashChange)
    return () => window.removeEventListener('hashchange', onHashChange)
  }, [])

  useEffect(() => {
    if (typeof window === 'undefined') return
    const want = hashForSelection(selection)
    if (window.location.hash === want) return
    if (want === '') {
      // Clearing the selection removes the fragment rather than leaving a bare
      // '#' behind, and does not add a history entry of its own.
      window.history.replaceState(null, '', `${window.location.pathname}${window.location.search}`)
      return
    }
    window.location.hash = want
  }, [selection])

  const loadSnapshot = useCallback(async () => {
    const result = await fetchSnapshot()
    if (result.kind === 'superseded') return
    const fetchedAt = Date.now()
    // In polling mode there is no stream to become live, so a successful fetch
    // must not leave the badge saying "connecting" forever.
    const connection = updateMode === 'polling' ? Connection.Polling : Connection.Loading
    setState((s) => {
      const key = s.activeProbe || LOCAL_PROBE_ID
      switch (result.kind) {
        case 'ok':
          return applySnapshot(s, result.data, connection, fetchedAt)
        case 'unauthenticated':
          return setConnection(
            s,
            key,
            Connection.Unauthenticated,
            result.error || 'authentication required (401)',
          )
        case 'denied':
          return setConnection(
            s,
            key,
            Connection.Denied,
            result.error || 'the probe denied the request (403)',
          )
        default:
          return setConnection(s, key, Connection.Error, result.error || `snapshot request failed (${result.status})`)
      }
    })
  }, [updateMode])

  // One snapshot fetch on mount, and a fresh one whenever a resync frame says
  // the stream cannot re-anchor us (§10.3).
  useEffect(() => {
    loadSnapshot()
  }, [loadSnapshot])

  // The public status document. It is anonymous, so it is fetched only when the
  // state request said "authentication required": a 403 keeps the denied state,
  // and a signed-in view never touches this route.
  const loadPublicStatus = useCallback(async () => {
    setPublicView((v) => ({ ...v, status: 'loading', error: '' }))
    const result = await fetchPublicStatus()
    const classified = classifyPublicStatus(result)
    setPublicView({
      status: classified.view,
      data: classified.data || null,
      error: classified.error || '',
    })
  }, [])

  // Start a fresh page after sign-in so the snapshot and every request use
  // the newly saved probe and credential.
  const signIn = useCallback(() => {
    if (typeof window !== 'undefined') window.location.reload()
  }, [])

  // Switching target clears the token only. The stored server URL stays put, so
  // the connect form that appears after the reload is prefilled with the probe
  // the user is leaving rather than an empty field.
  const changeServer = useCallback(() => {
    clearToken()
    if (typeof window !== 'undefined') window.location.reload()
  }, [])

  // Signing out is the same one-way door as switching server: drop the token
  // and reload, so the state request starts over without it. The hash survives
  // (a reload keeps the fragment), so the view the user was reading returns
  // after the anonymous or sign-in state resolves (§4.9).
  const signOut = useCallback(() => {
    clearToken()
    if (typeof window !== 'undefined') window.location.reload()
  }, [])

  useEffect(() => {
    if (probe.needsSnapshot && !unauthenticated) loadSnapshot()
  }, [probe.needsSnapshot, unauthenticated, loadSnapshot])

  useEffect(() => {
    if (unauthenticated) loadPublicStatus()
  }, [unauthenticated, loadPublicStatus])

  // The live stream. It opens only once a snapshot exists: SSE applies deltas to
  // the snapshot, and a delta with nothing to apply it to is not state. It opens
  // at cursor 0 (the retained log replayed from the beginning) so nothing
  // committed while the snapshot was in flight is lost; reconnects resume from
  // the highest applied id.
  //
  // The polling tier opens no stream at all; the results tier additionally asks
  // for live `result` frames, which update the monitor rows without touching
  // their state (transitions own that).
  const streamKey = probeIdOf(snapshot)
  const streamReady = Boolean(snapshot) && probe.connection !== Connection.Denied && !unauthenticated
  const streamActive = streamReady && updateMode !== 'polling'
  useEffect(() => {
    if (!streamActive) return undefined
    const source = openStream({
      includeResults: updateMode === 'results',
      cursor: () => probeEntry(stateRef.current, streamKey).lastEventId,
      onOpen: () => setState((s) => setStreamOpen(s, streamKey, true)),
      onEvent: (message) => setState((s) => applyEvent(s, streamKey, message)),
      onResult: (result) => setState((s) => applyResult(s, streamKey, result)),
      onError: () =>
        setState((s) =>
          probeEntry(s, streamKey).connection === Connection.Denied
            ? s
            : setStreamOpen(s, streamKey, false, 'event stream interrupted; reconnecting'),
        ),
    })
    return () => source.close()
  }, [streamActive, streamKey, updateMode])

  // Entering polling mode closes the stream (the effect above), but the store
  // still says "live" from the last frame. Move it to the polling state at
  // once, so the badge never claims a stream the panel is not running.
  useEffect(() => {
    // No snapshot means there is no probe entry to move yet; creating one here
    // would make `local` the active probe before the snapshot names the real id.
    if (!hasSnapshot || updateMode !== 'polling') return
    setState((s) => {
      const p = probeEntry(s, streamKey)
      if (!p.streamOpen && p.connection === Connection.Polling) return s
      return setStreamOpen(s, streamKey, false, null, Connection.Polling)
    })
  }, [hasSnapshot, updateMode, streamKey])

  // The snapshot is polled on an interval whether or not a stream is open. In
  // the transitions tier it is what keeps fields the stream does not carry —
  // the schedule, the last check, the latency, the result class — current. In
  // the polling tier it is the only data path. In every tier a stream that
  // fails to connect (a panel origin absent from the daemon's CORS list, say)
  // must not freeze the schedule. The interval tick is skipped while the
  // document is hidden, because a hidden tab has no reader to keep current and
  // the age is stated explicitly when it becomes visible again.
  useEffect(() => {
    if (unauthenticated || !hasSnapshot) return undefined
    const id = setInterval(() => {
      if (typeof document !== 'undefined' && document.hidden) return
      loadSnapshot()
    }, SNAPSHOT_REFRESH_MS)
    return () => clearInterval(id)
  }, [unauthenticated, hasSnapshot, loadSnapshot])

  // A one-second clock, for the overdue and relative-time renderings (§12.2).
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(id)
  }, [])

  const tree = useMemo(() => buildTree(snapshot), [snapshot])
  const summary = useMemo(() => summarise(snapshot), [snapshot])
  // What the token is allowed to see, derived from the snapshot alone. The chip
  // renders only when the document positively proves a reduced view: no groups
  // is no evidence, and a full projection needs no badge (§4.9).
  const projection = useMemo(() => projectionLabel(snapshot), [snapshot])
  // The warnings list is fetched by the Warnings view, not by the snapshot poll;
  // once it has loaded it reports its row count up so the header can state it.
  const [warningsCount, setWarningsCount] = useState(null)
  // The snapshot's age, recomputed with the one-second clock so the header can
  // state it and the schedule verdict can depend on it (§12.2).
  const ageMS = snapshotAge(probe, now)
  // Total applied results, for the topbar badge only. Data refetches key off
  // the per-resource ticks below, so one monitor's result cannot refresh
  // another monitor's history or every visible incident timeline.
  const resultTick = probe.resultTick || 0
  // The probe's advertised public origin, when it configured one. The push
  // endpoint uses it instead of the panel's API origin; validation happens at
  // use time in api.js.
  const publicUrl = snapshot && snapshot.probe ? snapshot.probe.public_url : null
  // The probe's configured overdue grace, used to suppress the overdue flag for
  // a few seconds of scheduling jitter. An absent field (or a probe that does
  // not carry it) means no grace, which is the pre-grace behavior (§12.2).
  const overdueGraceMS =
    snapshot && snapshot.probe && Number.isFinite(Number(snapshot.probe.overdue_grace_ms))
      ? Number(snapshot.probe.overdue_grace_ms)
      : 0

  const selectedNode = selection && tree.index ? tree.index.get(`${selection.kind}:${selection.id}`) : null

  // The selected monitor's own result tick (0 for a group or no selection).
  const selectedResultTick =
    selectedNode && selectedNode.kind === 'monitor' ? (probe.resultTicks || {})[selectedNode.id] || 0 : 0

  // Derived data (the incident timeline) has no stream of its own: it refetches
  // when this resource's transition tick, this monitor's result tick, or the
  // snapshot generation moves. An unrelated resource's transition/result
  // leaves the key unchanged. The key is a string so the effect compares it by
  // value.
  const refreshKey = selectedNode
    ? `${(probe.transitionTicks || {})[`${selectedNode.kind}:${selectedNode.id}`] || 0}:${selectedResultTick}:${
        snapshot ? snapshot.generated_at : ''
      }`
    : ''

  const onSelect = useCallback((next) => {
    setSelection(next)
  }, [])

  // Persist the tier and apply it in place: the stream effect re-runs and the
  // panel's derived data refreshes. No reload, no token change.
  const onChangeUpdateMode = useCallback((mode) => {
    saveUpdateMode(mode)
    setUpdateMode(mode)
  }, [])

  // A 401 is "not signed in", not "denied": the public status page is the whole
  // view in that state. A 403 or a failed request has no public view to fall
  // back on, but it still needs the connect form when there is nothing else to
  // render: without it, an unreachable daemon leaves no way to set the URL.
  // A snapshot is always worth keeping, so these states only eject the shell
  // before one has arrived. Nothing below this point is rendered when it does,
  // so the panel never attempts a layout (or a stream) it knows it cannot fill.
  //
  // The public drill-down comes first because it is anonymous: it renders the
  // same way signed in and signed out, and it must not depend on a snapshot or
  // on the connect branch (D9.1).
  if (selection && selection.kind === 'public') {
    // Keyed by the address so a link to another resource starts from that
    // resource's own loading state instead of briefly showing the previous one.
    return <PublicDetail key={hashForSelection(selection)} selection={selection} now={now} />
  }

  if (showConnect) {
    // The incident and silence views are addressable routes, and D9.4 says a
    // denied `/state` must not hide them: the route renders its own 401/403
    // state. The shell here is minimal on purpose — there is no snapshot to
    // fill the authenticated topbar with, and the route only needs a way back.
    if (selection && (selection.kind === 'incidents' || selection.kind === 'silences')) {
      return (
        <div className="app">
          <header className="topbar">
            <div className="brand">
              <span className="brand-mark">risu</span>
              <span className="probe">{selection.kind}</span>
            </div>
            <div className="meta">
              <a className="range" href="#/">
                ← back
              </a>
            </div>
          </header>
          <main className="main">
            {selection.kind === 'incidents' ? (
              <Incidents now={now} />
            ) : (
              <Silences snapshot={snapshot} now={now} />
            )}
          </main>
        </div>
      )
    }

    return (
      <PublicStatus
        reason={reason}
        error={probe.error}
        view={publicView}
        now={now}
        rejected={Boolean(getToken())}
        onSignIn={signIn}
        onRefresh={loadPublicStatus}
      />
    )
  }

  return (
    <div className="app">
      <header className="topbar">
        <div className="brand">
          <span className="brand-mark">risu</span>
          <span className="probe">
            probe {snapshot && snapshot.probe ? snapshot.probe.name || snapshot.probe.id : '—'}
            <span className="muted"> ({activeProbe})</span>
          </span>
          <ConnectionBadge connection={probe.connection} />
          <span className="server-chip" title="the probe this panel talks to">
            <span className="muted">server</span> {getServerLabel() || 'this origin'}
            <button type="button" className="server-chip-change" onClick={changeServer}>
              change
            </button>
          </span>
        </div>
        <div className="counters">
          <SummaryCounters counts={summary.monitors} noun="monitor" showExcluded />
          <SummaryCounters counts={summary.groups} noun="group" showExcluded />
        </div>
        <div className="meta">
          {projection ? (
            <span
              className="tag"
              title="this token gets a status-only projection: policy, thresholds and child counts are omitted"
            >
              {projection}
            </span>
          ) : null}
          <span className="muted">updates</span>
          <span className="ranges" role="group" aria-label="live update tier">
            {UPDATE_MODES.map((mode) => (
              <button
                key={mode}
                type="button"
                className={`range${mode === updateMode ? ' is-active' : ''}`}
                aria-pressed={mode === updateMode}
                title={UPDATE_MODE_HINTS[mode]}
                onClick={() => onChangeUpdateMode(mode)}
              >
                {mode}
              </button>
            ))}
          </span>
          <button
            type="button"
            className={`range${selection && selection.kind === 'warnings' ? ' is-active' : ''}`}
            aria-pressed={Boolean(selection && selection.kind === 'warnings')}
            title="the active configuration's environmental warnings"
            onClick={() => setSelection({ kind: 'warnings' })}
          >
            warnings
            {warningsCount === null ? '' : ` (${warningsCount})`}
          </button>
          {/* The incident and silence views are always in the header: a 403 is
              the view's own permission state, so hiding the entry would hide
              the fact that the token lacks the permission (§9c, §9d). */}
          <button
            type="button"
            className={`range${selection && selection.kind === 'incidents' ? ' is-active' : ''}`}
            aria-pressed={Boolean(selection && selection.kind === 'incidents')}
            title="open incidents across every resource"
            onClick={() => setSelection({ kind: 'incidents' })}
          >
            incidents
          </button>
          <button
            type="button"
            className={`range${selection && selection.kind === 'silences' ? ' is-active' : ''}`}
            aria-pressed={Boolean(selection && selection.kind === 'silences')}
            title="active alert silences"
            onClick={() => setSelection({ kind: 'silences' })}
          >
            silences
          </button>
          <span className="muted">
            snapshot {snapshot ? timestamp(snapshot.generated_at) : '—'} · {relative(ageMS)} · events{' '}
            {probe.eventsSeen} · resyncs {probe.resyncs}
            {updateMode === 'results' ? ` · results ${resultTick}` : ''}
          </span>
          <button type="button" className="range" onClick={loadSnapshot}>
            refresh
          </button>
          <button type="button" className="range" onClick={signOut}>
            Sign out
          </button>
        </div>
      </header>

      {probe.connection === Connection.Reconnecting ? (
        <p className="strip">
          Event stream interrupted — the panel is reconnecting from its last applied transition id. The snapshot below
          is the last authoritative one; values may be stale until the stream resumes.
        </p>
      ) : null}

      <div className="layout">
        <aside className="sidebar">
          <div className="search">
            <label htmlFor="filter">filter</label>
            <input
              id="filter"
              type="search"
              value={search}
              placeholder="id or name"
              autoComplete="off"
              onChange={(e) => setSearch(e.target.value)}
            />
            {search ? (
              <button type="button" className="range" onClick={() => setSearch('')}>
                clear
              </button>
            ) : null}
          </div>
          {snapshot ? (
            <Tree
              roots={tree.roots}
              search={search}
              selection={selection}
              onSelect={onSelect}
              now={now}
              snapshotAgeMS={ageMS}
              overdueGraceMS={overdueGraceMS}
            />
          ) : (
            <p className="muted">No snapshot.</p>
          )}
        </aside>

        <main className="main">
          {selection && selection.kind === 'incidents' ? (
            <Incidents now={now} />
          ) : selection && selection.kind === 'silences' ? (
            <Silences snapshot={snapshot} now={now} />
          ) : selection && selection.kind === 'warnings' ? (
            <Warnings onCount={setWarningsCount} />
          ) : !snapshot ? (
            <p className="muted">
              {probe.connection === Connection.Loading
                ? 'Loading the snapshot…'
                : 'No snapshot yet: details appear once the probe answers.'}
            </p>
          ) : !selection ? (
            <p className="muted">Select a group or monitor to see its detail.</p>
          ) : !selectedNode ? (
            <p className="muted">
              {selection.kind} {selection.id} is not in the current snapshot.
            </p>
          ) : selectedNode.kind === 'group' ? (
            <GroupDetail
              key={selectedNode.id}
              group={selectedNode.group}
              snapshot={snapshot}
              children={selectedNode.children}
              range={range}
              onRange={setRange}
              onSelect={onSelect}
              now={now}
              refreshKey={refreshKey}
            />
          ) : (
            <MonitorDetail
              key={selectedNode.id}
              monitor={selectedNode.monitor}
              now={now}
              range={range}
              onRange={setRange}
              snapshotAgeMS={ageMS}
              resultTick={selectedResultTick}
              refreshKey={refreshKey}
              publicUrl={publicUrl}
              overdueGraceMS={overdueGraceMS}
            />
          )}
        </main>
      </div>
    </div>
  )
}

/**
 * One side of the header: the total plus its own verdicts. Monitor and group
 * counts are separate buckets (§4.2), so a group DOWN is never rendered beside
 * the monitor verdicts as if it were one. Zero-count verdicts are omitted —
 * they carry no information and the row has to survive a narrow topbar.
 */
function SummaryCounters({ counts, noun, showExcluded = false }) {
  const verdicts = [
    ['up', 'UP'],
    ['degraded', 'DEGRADED'],
    ['down', 'DOWN'],
    ['unknown', 'UNKNOWN'],
  ].filter(([key]) => counts[key] > 0)
  return (
    <>
      <span>
        {counts.total} {noun}
        {counts.total === 1 ? '' : 's'}
        {showExcluded && counts.excluded > 0 ? ` (${counts.excluded} excluded)` : ''}
      </span>
      {verdicts.map(([key, label]) => (
        <span key={`${noun}-${key}`} className={`c-${key}`}>
          {counts[key]} {label}
        </span>
      ))}
    </>
  )
}
