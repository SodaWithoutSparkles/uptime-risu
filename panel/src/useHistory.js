// useHistory.js — one bounded history query per selection (§8.3.1).

import { useCallback, useEffect, useState } from 'react'
import { fetchHistory } from './api.js'

/**
 * Fetch the availability summary for one resource and window.
 *
 * Returns `{ status, history, error, reload }` where `status` is
 * `idle | loading | ready | denied | error`. The window is resolved by the
 * daemon when `to` is omitted, so the panel never has to agree with the
 * server's clock to ask a well-formed question.
 *
 * `resultTick` is this monitor's applied live-result count
 * (`resultTicks[monitor.id]`), not the probe-wide total. It is not sent to the
 * daemon; it is part of the effect key, so a live result in the `results` tier
 * refetches this projection and the table/chart move without a reload, while a
 * result for another monitor leaves it alone. In the other tiers the tick stays
 * put and the query runs only when the selection, window or explicit reload
 * changes.
 *
 * A monitor query asks for a bounded 200 results: enough for the latency plot
 * and the recent-results table, without turning the detail view into a bulk
 * export. Groups have no results projection.
 */
export function useHistory(kind, id, rangeSeconds, resultTick = 0) {
  const [state, setState] = useState({ status: 'idle', history: null, error: null, nonce: 0 })

  const reload = useCallback(() => setState((s) => ({ ...s, nonce: s.nonce + 1 })), [])

  useEffect(() => {
    if (!kind || !id) {
      setState((s) => ({ ...s, status: 'idle', history: null, error: null }))
      return undefined
    }

    let cancelled = false
    setState((s) => ({ ...s, status: 'loading', error: null }))

    const from = new Date(Date.now() - rangeSeconds * 1000).toISOString().replace(/\.\d{3}Z$/, 'Z')
    fetchHistory({
      kind,
      id,
      from,
      includeResults: kind === 'monitor',
      limit: kind === 'monitor' ? 200 : null,
    }).then((result) => {
      if (cancelled) return
      switch (result.kind) {
        case 'ok':
          setState((s) => ({ ...s, status: 'ready', history: result.data, error: null }))
          break
        case 'denied':
          setState((s) => ({
            ...s,
            status: 'denied',
            history: null,
            error: result.error || 'the probe denied this query',
          }))
          break
        default:
          setState((s) => ({
            ...s,
            status: 'error',
            history: null,
            error: result.error || `history request failed (${result.status})`,
          }))
          break
      }
    })

    return () => {
      cancelled = true
    }
  }, [kind, id, rangeSeconds, state.nonce, resultTick])

  return { ...state, reload }
}
