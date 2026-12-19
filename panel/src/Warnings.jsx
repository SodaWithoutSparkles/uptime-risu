import { useCallback, useEffect, useState } from 'react'
import { fetchWarnings } from './api.js'
import { warningRows } from './warnings.js'

/**
 * The configuration warnings view (§4.7).
 *
 * The document is the daemon's environmental diagnostics: a missing external
 * dependency, an expired certificate, a deprecated option. It is fetched when
 * the view opens and when the user presses refresh — never on the snapshot
 * poll — because a warning is configuration state, not measurement state.
 *
 * Every outcome is stated: loading, empty, denied (403), not signed in (401)
 * and failed. A 401 is not a crash: the panel asks the user to sign in rather
 * than pretending the list is empty, because an empty list reads as "the
 * configuration is clean", which is a claim the panel cannot make here.
 */
export default function Warnings({ onCount }) {
  const [state, setState] = useState({ status: 'loading', rows: [], error: '' })
  const [nonce, setNonce] = useState(0)

  useEffect(() => {
    let cancelled = false
    setState((s) => ({ ...s, status: 'loading', error: '' }))
    fetchWarnings().then((result) => {
      if (cancelled) return
      if (result.kind === 'ok') {
        const rows = warningRows(result.data)
        setState({ status: 'ready', rows, error: '' })
        return
      }
      if (result.kind === 'denied') {
        setState({
          status: 'denied',
          rows: [],
          error: result.error || 'the probe denied the warnings request (403)',
        })
        return
      }
      if (result.kind === 'unauthenticated') {
        setState({
          status: 'unauthenticated',
          rows: [],
          error: result.error || 'authentication required (401)',
        })
        return
      }
      setState({
        status: 'error',
        rows: [],
        error: result.error || `warnings request failed (${result.status})`,
      })
    })
    return () => {
      cancelled = true
    }
  }, [nonce])

  // Report the loaded count to the header once the list is known. A non-ready
  // outcome reports nothing: the header must not claim "0 warnings" from a
  // denied or failed fetch, which would read as a clean configuration.
  useEffect(() => {
    if (typeof onCount !== 'function') return
    onCount(state.status === 'ready' ? state.rows.length : null)
  }, [state, onCount])

  const refresh = useCallback(() => setNonce((n) => n + 1), [])

  return (
    <section className="detail" aria-label="configuration warnings">
      <header className="detail-head">
        <h2>warnings</h2>
        <span className="detail-kind">configuration</span>
      </header>

      <div className="section-head">
        <h3>environmental diagnostics</h3>
        <button type="button" className="range" onClick={refresh} disabled={state.status === 'loading'}>
          refresh
        </button>
      </div>

      <WarningsBody state={state} />
    </section>
  )
}

function WarningsBody({ state }) {
  if (state.status === 'loading') {
    return <p className="muted">Loading warnings…</p>
  }
  if (state.status === 'denied') {
    return (
      <p className="notice notice-denied">
        Not permitted: the probe denied the warnings request ({state.error}). The warnings list needs the
        warnings-read permission, which this token does not have.
      </p>
    )
  }
  if (state.status === 'unauthenticated') {
    return (
      <p className="notice notice-error">
        Authentication required: sign in to read the configuration warnings ({state.error}).
      </p>
    )
  }
  if (state.status === 'error') {
    return <p className="notice notice-error">{state.error || 'the warnings request failed'}</p>
  }
  if (state.rows.length === 0) {
    return <p className="muted">no warnings — the active configuration reports no diagnostics.</p>
  }
  return (
    <table className="results warnings">
      <thead>
        <tr>
          <th>severity</th>
          <th>id</th>
          <th>path</th>
          <th>message</th>
        </tr>
      </thead>
      <tbody>
        {state.rows.map((row, i) => (
          <tr key={`${row.id}-${row.path}-${i}`} className={row.severity === 'error' ? 'row-bad' : undefined}>
            <td>{row.severity}</td>
            <td>{row.id || '—'}</td>
            <td className="diagnostic-cell">{row.path || '—'}</td>
            <td className="diagnostic-cell">{row.message || '—'}</td>
          </tr>
        ))}
      </tbody>
    </table>
  )
}
