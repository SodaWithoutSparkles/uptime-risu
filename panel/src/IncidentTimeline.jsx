import { useCallback, useEffect, useRef, useState } from 'react'
import { ackIncident, fetchIncidents } from './api.js'
import { durationSeconds, timestamp } from './format.js'
import { incidentDuration, incidentRefresh, incidentRows, incidentSummary } from './incidents.js'

/**
 * The incident timeline of a monitor or group (§9.1, §12.1).
 *
 * The daemon's incident list is fetched once per selection (and again after an
 * acknowledgement or when `refreshKey` changes); there is no polling loop of
 * its own — the panel already refreshes its snapshot and stream, and the
 * timeline is a durable record rather than a live gauge. `refreshKey` is the
 * caller's digest of a transition, a live result, or a new snapshot poll, so a
 * newly opened or resolved incident appears without a reload. A refreshKey
 * refresh is a background one: the rows already on screen stay there while the
 * request is in flight, and a failed refresh keeps them (saying so) instead of
 * blanking the timeline. The open incident's duration is still recomputed from
 * the panel's one-second clock, so it counts up without a request.
 *
 * A selection change and an acknowledgement refetch through the foreground
 * path: they show the loading state and replace the rows wholesale, because
 * the rows belong to a different question or the caller asked for the change.
 *
 * Every outcome is stated: loading, empty, denied, failed, and a failed
 * background refresh with stale rows. A 401/403 is a permission state, not a
 * crash — the production daemon denies every route until access control is
 * configured (§12.2).
 */
export default function IncidentTimeline({ kind, id, now, refreshKey = '' }) {
  const [state, setState] = useState(() => incidentRefresh(undefined, { type: 'start' }))
  const [nonce, setNonce] = useState(0)
  const [ack, setAck] = useState({ pending: null, denied: false, error: null })

  // The previous query tells a refreshKey-only change (background refresh)
  // apart from a selection change or an acknowledgement (foreground load).
  const lastQuery = useRef({ kind: null, id: null, nonce: 0 })
  // Whether the current rows came from a completed fetch. A background refresh
  // has nothing to keep before the first answer, and must show the loading
  // state instead.
  const loaded = useRef(false)

  useEffect(() => {
    if (!kind || !id) {
      loaded.current = false
      lastQuery.current = { kind: null, id: null, nonce: 0 }
      setState((s) => incidentRefresh(s, { type: 'reset' }))
      return undefined
    }

    const previous = lastQuery.current
    const background = loaded.current && previous.kind === kind && previous.id === id && previous.nonce === nonce
    lastQuery.current = { kind, id, nonce }
    if (!background) loaded.current = false

    let cancelled = false
    setState((s) => incidentRefresh(s, { type: 'start', background }))
    if (!background) setAck({ pending: null, denied: false, error: null })

    fetchIncidents({ kind, id }).then((result) => {
      if (cancelled) return
      if (result.kind === 'ok') {
        const list = result.data && Array.isArray(result.data.incidents) ? result.data.incidents : null
        if (list === null) {
          if (!background) loaded.current = false
          setState((s) =>
            incidentRefresh(s, {
              type: 'failure',
              background,
              kind: 'error',
              error: 'malformed incident response from the probe',
            }),
          )
          return
        }
        loaded.current = true
        setState((s) => incidentRefresh(s, { type: 'success', incidents: list }))
        return
      }
      if (result.kind === 'denied') {
        if (!background) loaded.current = false
        setState((s) =>
          incidentRefresh(s, {
            type: 'failure',
            background,
            kind: 'denied',
            error: result.error || 'the probe denied the incident request (403)',
          }),
        )
        return
      }
      if (!background) loaded.current = false
      setState((s) =>
        incidentRefresh(s, {
          type: 'failure',
          background,
          kind: 'error',
          error: result.error || `incident request failed (${result.status})`,
        }),
      )
    })

    return () => {
      cancelled = true
    }
  }, [kind, id, nonce, refreshKey])

  const onAcknowledge = useCallback(async (incidentId) => {
    setAck({ pending: incidentId, denied: false, error: null })
    const result = await ackIncident(incidentId)
    if (result.kind === 'ok') {
      setAck({ pending: null, denied: false, error: null })
      setNonce((n) => n + 1)
      return
    }
    if (result.kind === 'denied') {
      setAck({
        pending: null,
        denied: true,
        error: result.error || 'the probe denied the acknowledgement (403)',
      })
      return
    }
    setAck({ pending: null, denied: false, error: result.error || `acknowledgement failed (${result.status})` })
  }, [])

  const rows = incidentRows(state.incidents)
  const summary = incidentSummary(state.incidents)

  return (
    <section className="incidents" aria-label={`${kind} ${id} incidents`}>
      <div className="section-head">
        <h3>incidents</h3>
        {state.status === 'ready' || state.status === 'empty' ? (
          <span className="muted">
            {summary.open} open · {summary.resolved} resolved · {summary.acknowledged} acknowledged
          </span>
        ) : (
          <span className="muted">bounded query, most recent first (limit 100)</span>
        )}
        {state.refreshing ? <span className="muted">refreshing…</span> : null}
      </div>

      {state.status === 'loading' ? <p className="muted">Loading incidents…</p> : null}

      {state.status === 'denied' ? (
        <p className="notice notice-denied">
          <strong>Unauthorized</strong>: the probe denied the incident request{state.error ? ` (${state.error})` : ''}.
          Reading incidents requires <code>incident.read</code>; the production daemon denies every API request until
          access control is configured. This is a permission state, not an outage — and not evidence that no incident
          occurred.
        </p>
      ) : null}

      {state.status === 'error' ? (
        <p className="notice notice-error">
          The incident request failed{state.error ? ` (${state.error})` : ''}. The timeline is unavailable; treat the
          absence of rows as missing data, not as a healthy history.
        </p>
      ) : null}

      {/* A background refresh that fails keeps the rows on screen; the notice
          says they are the last good answer rather than the current one. */}
      {state.refreshError && state.refreshError.kind === 'denied' ? (
        <p className="notice notice-denied">
          <strong>Refresh denied</strong>: the probe denied the incident refresh
          {state.refreshError.error ? ` (${state.refreshError.error})` : ''}. The rows below are from the last
          successful fetch.
        </p>
      ) : null}
      {state.refreshError && state.refreshError.kind === 'error' ? (
        <p className="notice notice-error">
          Incident refresh failed{state.refreshError.error ? ` (${state.refreshError.error})` : ''}. The rows below are
          from the last successful fetch and may be stale.
        </p>
      ) : null}

      {state.status === 'empty' ? (
        <p className="muted">No incidents recorded for this {kind === 'group' ? 'group' : 'monitor'}.</p>
      ) : null}

      {ack.denied ? (
        <p className="notice notice-denied">
          <strong>Acknowledge denied</strong>: the probe requires <code>incident.acknowledge</code>
          {ack.error ? ` (${ack.error})` : ''}. The incident is unchanged.
        </p>
      ) : null}
      {ack.error && !ack.denied ? (
        <p className="notice notice-error">Acknowledge failed: {ack.error}. The incident is unchanged.</p>
      ) : null}

      {state.status === 'ready' ? (
        <table className="results incidents-table">
          <thead>
            <tr>
              <th>id</th>
              <th>state</th>
              <th>opened</th>
              <th>resolved</th>
              <th>duration</th>
              <th>ack</th>
              <th>class</th>
              <th>result class</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((row) => (
              <tr key={row.id} className={row.state === 'open' ? 'row-bad' : undefined}>
                <td>{row.id}</td>
                <td>
                  <span className={row.state === 'open' ? 'incident-open' : 'muted'}>{row.state}</span>
                </td>
                <td>{timestamp(row.opened)}</td>
                <td>{timestamp(row.resolved)}</td>
                <td>{durationSeconds(incidentDuration(row, now))}</td>
                <td>
                  {row.acked ? 'yes' : 'no'}
                  {row.state === 'open' && !row.acked ? (
                    <button
                      type="button"
                      className="range incident-ack"
                      disabled={ack.pending === row.id}
                      onClick={() => onAcknowledge(row.id)}
                    >
                      {ack.pending === row.id ? 'acknowledging…' : 'acknowledge'}
                    </button>
                  ) : null}
                </td>
                <td>{row.class || '—'}</td>
                <td>{row.resultClass || '—'}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : null}
    </section>
  )
}
