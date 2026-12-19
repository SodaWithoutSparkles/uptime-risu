import { useCallback, useEffect, useRef, useState } from 'react'
import { fetchPublicHistory, fetchPublicIncidents, fetchPublicResource } from './api.js'
import { StateBadge } from './Badge.jsx'
import Chart from './Chart.jsx'
import { RangePicker } from './Controls.jsx'
import LatencyChart from './LatencyChart.jsx'
import { withheldResources } from './format.js'
import { nextSequence, oldestUpdate, publicIncidentRows, publicIncidentSummary, PUBLIC_SURFACES, shouldApply } from './publicDetail.js'
import { hashForSelection } from './router.js'

/** The drill-down opens on the same default window as the authenticated detail. */
const DEFAULT_RANGE = 86400

/** The anonymous page refreshes itself this often (D10.10). */
const POLL_MS = 15_000

const LOADING = { status: 'loading', doc: null, error: '' }

/**
 * Map one anonymous fetch result onto the view's state.
 *
 * A 404 is the documented "not published" answer (D9.1): an unpublished
 * resource, an unknown id and a probe with the public view disabled all answer
 * it, so the page states the one thing it can verify rather than guessing which
 * of the three happened. Every other failure is retryable.
 */
function outcome(result, what) {
  if (result && result.kind === 'ok') return { status: 'ready', doc: result.data, error: '' }
  if (result && result.kind === 'error' && result.status === 404) {
    return { status: 'missing', doc: null, error: '' }
  }
  return {
    status: 'error',
    doc: null,
    error:
      (result && result.error) ||
      `the ${what} request failed${result && result.status ? ` (${result.status})` : ''}`,
  }
}

/**
 * One anonymous response, merged with what is already on screen.
 *
 * A ready or not-published answer replaces the surface. A failed *background*
 * refresh keeps the last good document visible instead of blanking the page:
 * the freshness line already reports how old it is, and the stale banner says
 * what that means for the state below. Only a failure with nothing behind it
 * becomes the error state with its retry button (D10.10).
 */
function merge(prev, result, what) {
  const next = outcome(result, what)
  if (next.status === 'ready' || next.status === 'missing') return next
  return prev.status === 'ready' ? prev : next
}

/**
 * The public drill-down (§9b, D9.1–D9.3).
 *
 * It is anonymous data, so it is reachable whether or not the panel is signed
 * in: App renders it before the connect/public branch. It therefore owns its
 * whole page (a topbar and a body) rather than living in the authenticated
 * shell, which may not exist in this state.
 *
 * One request per surface (D9.5): the resource document, one bounded history
 * window ending now, and the most recent public incidents. The incident table
 * is projected through `publicIncidentRows`, so the document's diagnostics —
 * if an older daemon still sent any — have no path into the markup. `now` is
 * the panel's one-second clock: an open incident keeps counting up without a
 * request.
 *
 * The page also re-asks all three surfaces every 15 s (D10.10). A public page
 * can stay open for hours, and what a visitor needs is the state now, not the
 * state when they reloaded: without the poll, a tab opened while UP keeps
 * saying UP through an outage. A refresh is a background refresh — the previous
 * answer stays on screen until a new one arrives, so a slow or failed poll never
 * flashes "Loading" over data the visitor is reading.
 *
 * Each surface carries its own "last successful update" stamp, and the page is
 * only as fresh as the oldest of them. The three requests fail independently:
 * history and incidents answering while the resource request has been failing
 * for a minute leaves a state on screen from a minute ago, so the newest stamp
 * would call that page fresh. The header reports the oldest stamp's age; past
 * 45 s the page says it is stale instead of quietly presenting old state as
 * current.
 *
 * Polls overlap: a request can take longer than the 15 s between rounds, or
 * than a manual retry. Each surface therefore carries two tokens (D12.4): the
 * one last *started* and the one last *applied*. A reply applies when it is
 * newer than the last applied reply — not the newest started one. With a 20 s
 * answer and a 15 s poll every slow success is still the freshest thing the page
 * has seen, so it must land; comparing against the newest started request would
 * throw all of them away and the page would never leave "Loading". Only a reply
 * older than one already applied is dropped, which is exactly the out-of-order
 * case the guard exists for. Freshness is stamped only by an accepted answer.
 */
export default function PublicDetail({ selection, now }) {
  const id = selection && selection.id ? selection.id : ''
  const [resource, setResource] = useState(LOADING)
  const [history, setHistory] = useState(LOADING)
  const [incidents, setIncidents] = useState(LOADING)
  const [range, setRange] = useState(DEFAULT_RANGE)
  const [nonce, setNonce] = useState(0)
  // One stamp per surface; null means that surface has not answered yet.
  const [updated, setUpdated] = useState({ resource: null, history: null, incidents: null })
  const asked = useRef({ id, range })
  // Per surface (D12.4): `next` is the token of the last request that left,
  // `applied` the token of the last reply accepted onto the page. A reply is
  // applied when `seq > applied` — never compared against `next`, so a slow but
  // successful poll still renders.
  const next = useRef({ resource: 0, history: 0, incidents: 0 })
  const applied = useRef({ resource: 0, history: 0, incidents: 0 })

  // The resource, the history window and the incident list are independent
  // questions; they are fetched concurrently and each states its own outcome.
  // One effect owns all three so one timer polls them together, and so a
  // navigation or a manual retry cannot leave an old poll running.
  useEffect(() => {
    let cancelled = false

    // A different resource, or a different window, is a different question and
    // starts from the loading state. A poll or a retry is not: keep the answer
    // already on screen.
    if (asked.current.id !== id) {
      asked.current = { id, range }
      setResource(LOADING)
      setHistory(LOADING)
      setIncidents(LOADING)
      setUpdated({ resource: null, history: null, incidents: null })
    } else if (asked.current.range !== range) {
      asked.current = { id, range }
      setHistory(LOADING)
    }

    // Only the surface that answered is stamped, and only when its answer was
    // accepted. A failed request leaves its own stamp alone, so that surface
    // keeps ageing and goes stale on its own even while the other two keep
    // succeeding.
    const stamp = (surface) => {
      if (!cancelled) setUpdated((prev) => ({ ...prev, [surface]: Date.now() }))
    }

    // A different resource or window, or a manual retry, is a new round of
    // questions. Bump every surface past anything still in flight and mark the
    // bumped point applied: a reply from the previous round is discarded rather
    // than merged into the new answer, however late it arrives.
    for (const surface of PUBLIC_SURFACES) next.current = nextSequence(next.current, surface)
    applied.current = { ...next.current }

    // Each request takes its token before it leaves; the reply carries it back.
    const ask = (surface) => {
      next.current = nextSequence(next.current, surface)
      return next.current[surface]
    }

    // A reply is taken only when it is newer than the last accepted one for its
    // surface (D12.4). Taking it records it as applied, so an older reply that
    // arrives afterwards is dropped instead of overwriting it.
    const accept = (surface, seq) => {
      if (cancelled || !shouldApply(seq, applied.current[surface])) return false
      applied.current = { ...applied.current, [surface]: seq }
      return true
    }

    const load = () => {
      // A late reply older than one already on screen is dropped: a delayed UP
      // answer must never overwrite the newer DOWN answer that already landed,
      // nor restamp it as fresh.
      const resourceSeq = ask('resource')
      fetchPublicResource(id).then((result) => {
        if (!accept('resource', resourceSeq)) return
        setResource((prev) => merge(prev, result, 'published resource'))
        if (result && result.kind === 'ok') stamp('resource')
      })
      const historySeq = ask('history')
      fetchPublicHistory(id, range).then((result) => {
        if (!accept('history', historySeq)) return
        setHistory((prev) => merge(prev, result, 'history'))
        if (result && result.kind === 'ok') stamp('history')
      })
      const incidentsSeq = ask('incidents')
      fetchPublicIncidents(id).then((result) => {
        if (!accept('incidents', incidentsSeq)) return
        setIncidents((prev) => merge(prev, result, 'incident'))
        if (result && result.kind === 'ok') stamp('incidents')
      })
    }

    load()
    const timer = setInterval(load, POLL_MS)
    return () => {
      cancelled = true
      clearInterval(timer)
    }
  }, [id, range, nonce])

  const retry = useCallback(() => setNonce((n) => n + 1), [])

  const freshness = oldestUpdate(updated, now)
  const doc = resource.doc
  const row = doc && doc.resource ? doc.resource : null
  const kind = row ? row.kind : selection.resourceKind
  const published = resource.status === 'ready' && Boolean(row) && row.published !== false
  const children = doc && Array.isArray(doc.children) ? doc.children : []
  const withheld = doc && Number(doc.withheld_children) > 0 ? Number(doc.withheld_children) : 0
  const incidentRows = publicIncidentRows(incidents.doc, now)
  const incidentSummary = publicIncidentSummary(incidentRows)

  return (
    <div className="public">
      <header className="topbar">
        <div className="brand">
          <span className="brand-mark">risu</span>
          <span className="probe">public status</span>
        </div>
        <div className="meta">
          {freshness.text !== '—' ? <span className="muted">{freshness.text}</span> : null}
          <a className="range public-back" href="#/">
            ← back
          </a>
        </div>
      </header>

      <main className="public-body">
        {freshness.stale && published ? (
          <p className="notice notice-stale">
            <strong>stale</strong>: {freshness.text}. The probe has not answered a refresh, so the state, history and
            incidents below may be out of date.
          </p>
        ) : null}

        {resource.status === 'loading' ? <p className="muted">Loading the published resource…</p> : null}

        {resource.status === 'missing' ? (
          <section className="public-note" aria-label="not published">
            <h2>Not published</h2>
            <p className="muted">
              {kind} {id} is not part of this probe&apos;s public status view. An unpublished resource and an unknown
              id answer the same, so this page cannot tell them apart.
            </p>
          </section>
        ) : null}

        {resource.status === 'error' ? (
          <section className="public-note" aria-label="public resource unavailable">
            <h2>Public resource unavailable</h2>
            <p className="notice notice-error">{resource.error || 'the published resource request failed'}</p>
            <button type="button" className="range" onClick={retry}>
              retry
            </button>
          </section>
        ) : null}

        {resource.status === 'ready' && row && row.published === false ? (
          <section className="public-note" aria-label="not published">
            <h2>Not published</h2>
            <p className="muted">
              {row.kind} {row.id} is not part of this probe&apos;s public status view.
            </p>
          </section>
        ) : null}

        {resource.status === 'ready' && !row ? (
          <section className="public-note" aria-label="public resource unavailable">
            <h2>Public resource unavailable</h2>
            <p className="notice notice-error">malformed response from the probe</p>
            <button type="button" className="range" onClick={retry}>
              retry
            </button>
          </section>
        ) : null}

        {published ? (
          <>
            <header className="detail-head public-detail-head">
              <StateBadge state={row.state} row={row} />
              <h2>{row.name || row.id}</h2>
              <span className="detail-id">{row.id}</span>
              <span className="detail-kind">{row.kind}</span>
            </header>

            {row.kind === 'group' ? (
              <>
                <div className="section-head">
                  <h3>published members</h3>
                  <span className="muted">
                    {children.length} listed
                    {withheld > 0 ? ` · ${withheldResources(withheld)} not shown` : ''}
                  </span>
                </div>
                {children.length === 0 ? (
                  <p className="muted">No published members.</p>
                ) : (
                  <ul className="children public-children">
                    {children.map((child) => (
                      <li key={`${child.kind}:${child.id}`}>
                        <a
                          className="public-link"
                          href={hashForSelection({ kind: 'public', resourceKind: child.kind, id: child.id })}
                        >
                          <StateBadge state={child.state} row={child} />
                          {child.name || child.id}
                        </a>
                        {child.name && child.name !== child.id ? (
                          <span className="node-id">{child.id}</span>
                        ) : null}
                      </li>
                    ))}
                  </ul>
                )}
                {withheld > 0 ? (
                  <p className="muted">
                    {withheldResources(withheld)} are hidden from the public view and are reported as a count only.
                  </p>
                ) : null}
              </>
            ) : null}

            <div className="section-head">
              <h3>availability</h3>
              <RangePicker value={range} onChange={setRange} disabled={history.status === 'loading'} />
            </div>
            {history.status === 'loading' ? <p className="muted">Loading history…</p> : null}
            {history.status === 'missing' ? (
              <p className="muted">The history for this resource is not published.</p>
            ) : null}
            {history.status === 'error' ? (
              <p className="notice notice-error">{history.error || 'the history request failed'}</p>
            ) : null}
            {history.status === 'ready' && history.doc ? <Chart history={history.doc} /> : null}
            {history.status === 'ready' && Array.isArray(history.doc && history.doc.results) ? (
              <LatencyChart results={history.doc.results} />
            ) : null}

            <div className="section-head">
              <h3>incidents</h3>
              {incidents.status === 'ready' ? (
                <span className="muted">
                  {incidentSummary.open} open · {incidentSummary.resolved} resolved
                </span>
              ) : (
                <span className="muted">bounded query, most recent first (limit 50)</span>
              )}
            </div>
            {incidents.status === 'loading' ? <p className="muted">Loading incidents…</p> : null}
            {incidents.status === 'missing' ? <p className="muted">The incidents for this resource are not published.</p> : null}
            {incidents.status === 'error' ? (
              <p className="notice notice-error">{incidents.error || 'the incident request failed'}</p>
            ) : null}
            {incidents.status === 'ready' && incidentRows.length === 0 ? (
              <p className="muted">No incidents recorded for this resource.</p>
            ) : null}
            {incidents.status === 'ready' && incidentRows.length > 0 ? (
              <table className="results public-incidents">
                <thead>
                  <tr>
                    <th>id</th>
                    <th>state</th>
                    <th>opened</th>
                    <th>resolved</th>
                    <th>duration</th>
                  </tr>
                </thead>
                <tbody>
                  {incidentRows.map((incident) => (
                    <tr key={incident.id} className={incident.state === 'open' ? 'row-bad' : undefined}>
                      <td>{incident.id}</td>
                      <td>
                        <span className={incident.state === 'open' ? 'incident-open' : 'muted'}>
                          {incident.state}
                        </span>
                      </td>
                      <td>{incident.openedText}</td>
                      <td>{incident.resolvedText}</td>
                      <td>{incident.durationText}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            ) : null}
          </>
        ) : null}
      </main>
    </div>
  )
}
