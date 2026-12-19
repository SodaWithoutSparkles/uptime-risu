import { useCallback, useEffect, useState } from 'react'
import { ackIncident, fetchIncidents } from './api.js'
import { durationSeconds, timestamp } from './format.js'
import {
  applyAcknowledged,
  canAcknowledge,
  globalIncidentRows,
  incidentDuration,
} from './incidents.js'
import { hashForSelection } from './router.js'

/** The state filter the view offers; `all` omits the query parameter. */
const FILTERS = [
  { value: 'open', label: 'open' },
  { value: 'resolved', label: 'resolved' },
  { value: 'all', label: 'all' },
]

/** The permission an acknowledgement needs; the denial message names it. */
const ACK_DENIED_PREFIX = 'not permitted (`incident.acknowledge`)'

/**
 * Whether a wire row is open. The daemon sends `open` as a boolean and no
 * `state` string; a mapped row carries the string instead. Both are accepted
 * so the table renders either without inventing a closure.
 */
function rowState(row) {
  if (row && row.state === 'open') return 'open'
  if (row && row.state === 'resolved') return 'resolved'
  if (row && row.open === true) return 'open'
  return row && row.resolved_at ? 'resolved' : 'open'
}

/**
 * Open incidents across every resource (§9d).
 *
 * The default filter is `open`: a global incident view exists to answer "what
 * is broken now", and the resolved archive is one click away. Sorting is
 * `globalIncidentRows`' — open first, then newest opened — so a row is never
 * ordered as if a resolved incident needed attention.
 *
 * An acknowledgement is applied to the row in place (`applyAcknowledged`) and
 * never refetches the whole list: the daemon's answer is the new row, and a
 * refetch would make the table flicker for a change the panel already knows.
 * A row that cannot be acknowledged keeps its disabled button: hiding the
 * action would leave no way to see that it exists.
 *
 * A 401 means "not signed in", a 403 names the missing `incident.read`
 * permission, and a failure says the absence of rows is missing data rather
 * than a healthy fleet.
 */
export default function Incidents({ now }) {
  const [filter, setFilter] = useState('open')
  const [state, setState] = useState({ status: 'loading', incidents: [], error: '' })
  const [nonce, setNonce] = useState(0)
  // Acknowledgements are per row, not one global request state: two acks can be
  // in flight at once, and one failing must neither re-enable another row's
  // button nor clear its message. Both maps are keyed by the incident id.
  const [pending, setPending] = useState({})
  const [ackErrors, setAckErrors] = useState({})

  const refresh = useCallback(() => setNonce((n) => n + 1), [])

  useEffect(() => {
    let cancelled = false
    setState((s) => ({ ...s, status: 'loading', error: '' }))
    fetchIncidents({ state: filter === 'all' ? undefined : filter, limit: 100 }).then((result) => {
      if (cancelled) return
      if (result.kind === 'ok') {
        const list = result.data && Array.isArray(result.data.incidents) ? result.data.incidents : []
        setState({ status: list.length === 0 ? 'empty' : 'ready', incidents: list, error: '' })
        return
      }
      if (result.kind === 'denied') {
        setState({
          status: 'denied',
          incidents: [],
          error: result.error || 'the probe denied the incident request (403)',
        })
        return
      }
      if (result.kind === 'unauthenticated') {
        setState({
          status: 'unauthenticated',
          incidents: [],
          error: result.error || 'authentication required (401)',
        })
        return
      }
      setState({
        status: 'error',
        incidents: [],
        error: result.error || `incident request failed (${result.status})`,
      })
    })
    return () => {
      cancelled = true
    }
  }, [filter, nonce])

  const acknowledge = useCallback(async (row) => {
    const id = row.id
    // Mark only this row pending, and clear only its previous message: a
    // concurrent acknowledgement elsewhere keeps its own state untouched.
    setPending((p) => ({ ...p, [id]: true }))
    setAckErrors((errors) => {
      if (!(id in errors)) return errors
      const next = { ...errors }
      delete next[id]
      return next
    })

    const result = await ackIncident(id)

    setPending((p) => {
      if (!(id in p)) return p
      const next = { ...p }
      delete next[id]
      return next
    })

    if (result.kind === 'ok') {
      const at =
        result.data && typeof result.data.acknowledged_at === 'string'
          ? result.data.acknowledged_at
          : new Date().toISOString()
      setState((s) => ({ ...s, incidents: applyAcknowledged(s.incidents, id, at) }))
      return
    }
    if (result.kind === 'denied') {
      setAckErrors((errors) => ({
        ...errors,
        [id]: `${ACK_DENIED_PREFIX}: the probe denied acknowledging incident ${id}${
          result.error ? ` (${result.error})` : ''
        }. The incident is unchanged.`,
      }))
      return
    }
    if (result.kind === 'unauthenticated') {
      setAckErrors((errors) => ({
        ...errors,
        [id]: `Not signed in: acknowledging incident ${id} requires signing in. The incident is unchanged.`,
      }))
      return
    }
    setAckErrors((errors) => ({
      ...errors,
      [id]: `Acknowledge failed for incident ${id}${
        result.error ? ` (${result.error})` : ` (${result.status})`
      }. The incident is unchanged.`,
    }))
  }, [])

  const rows = globalIncidentRows(state.incidents)

  return (
    <section className="detail" aria-label="incidents">
      <header className="detail-head">
        <h2>incidents</h2>
        <span className="detail-kind">all resources</span>
      </header>

      <div className="section-head">
        <h3>incident list</h3>
        <span className="ranges" role="group" aria-label="incident state filter">
          {FILTERS.map((option) => (
            <button
              key={option.value}
              type="button"
              className={`range${filter === option.value ? ' is-active' : ''}`}
              aria-pressed={filter === option.value}
              onClick={() => setFilter(option.value)}
            >
              {option.label}
            </button>
          ))}
        </span>
        {state.status === 'ready' ? <span className="muted">{rows.length} shown</span> : null}
        <button type="button" className="range" onClick={refresh} disabled={state.status === 'loading'}>
          refresh
        </button>
      </div>

      {state.status === 'loading' ? <p className="muted">Loading incidents…</p> : null}

      {state.status === 'unauthenticated' ? (
        <p className="notice notice-error">
          Not signed in: sign in to read incidents ({state.error}). An unreadable list is not an empty fleet.
        </p>
      ) : null}

      {state.status === 'denied' ? (
        <p className="notice notice-denied">
          not permitted (`incident.read`): the probe denied the incident request ({state.error}). This is a permission
          state, not evidence that no incident occurred.
        </p>
      ) : null}

      {state.status === 'error' ? (
        <p className="notice notice-error">
          The incident request failed{state.error ? ` (${state.error})` : ''}. Treat the absence of rows as missing
          data, not as a healthy history.
        </p>
      ) : null}

      {state.status === 'empty' ? (
        <p className="muted">
          No {filter === 'all' ? '' : `${filter} `}incidents.
        </p>
      ) : null}

      {Object.entries(ackErrors).map(([id, message]) => (
        <p
          key={`ack-error-${id}`}
          className={
            message.startsWith(ACK_DENIED_PREFIX) ? 'notice notice-denied' : 'notice notice-error'
          }
        >
          {message}
        </p>
      ))}

      {state.status === 'ready' ? (
        <table className="results incidents-table">
          <thead>
            <tr>
              <th>id</th>
              <th>state</th>
              <th>resource</th>
              <th>opened</th>
              <th>duration</th>
              <th>ack</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((row) => {
              const resource = row.resource || {}
              const link = hashForSelection({ kind: resource.kind, id: resource.id })
              const current = rowState(row)
              const acked = Boolean(row.acknowledged_at) || row.acked === true
              const allowed = canAcknowledge(row)
              return (
                <tr key={row.id} className={current === 'open' ? 'row-bad' : undefined}>
                  <td>{row.id}</td>
                  <td>
                    <span className={current === 'open' ? 'incident-open' : 'muted'}>{current}</span>
                  </td>
                  <td>
                    {link ? <a href={link}>{resource.id}</a> : resource.id || '—'}
                    {resource.kind ? <span className="node-id"> {resource.kind}</span> : null}
                  </td>
                  <td>{timestamp(row.opened_at)}</td>
                  <td>{durationSeconds(incidentDuration(row, now))}</td>
                  <td>
                    {acked ? 'yes' : 'no'}
                    <button
                      type="button"
                      className="range incident-ack"
                      disabled={!allowed || Boolean(pending[row.id])}
                      onClick={() => acknowledge(row)}
                    >
                      {pending[row.id] ? 'acknowledging…' : 'acknowledge'}
                    </button>
                  </td>
                </tr>
              )
            })}
          </tbody>
        </table>
      ) : null}
    </section>
  )
}
