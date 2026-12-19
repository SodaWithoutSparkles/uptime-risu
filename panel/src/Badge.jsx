import { stateClass, stateLabel } from './format.js'
import { Connection } from './store.js'

/**
 * The one state indicator of the panel (§12.2). UNKNOWN is neutral grey and
 * carries the word: it must never read as success or as failure.
 */
export function StateBadge({ state, row, title }) {
  const cls = stateClass(row && row.enabled === false && !state ? 'EXCLUDED' : state)
  const text = stateLabel(state, row)
  return (
    <span className={`badge ${cls}`} title={title || text}>
      {text}
    </span>
  )
}

/** Smaller inline badge for child lists, where density matters (§12.2). */
export function MiniBadge({ state }) {
  return <span className={`badge badge-mini ${stateClass(state)}`}>{stateLabel(state)}</span>
}

const CONNECTION_TEXT = {
  [Connection.Loading]: 'connecting',
  [Connection.Live]: 'live',
  [Connection.Reconnecting]: 'reconnecting',
  [Connection.Polling]: 'polling',
  [Connection.Denied]: 'unauthorized',
  [Connection.Unauthenticated]: 'signed out',
  [Connection.Error]: 'no data',
}

/** The probe connection indicator: stale data is stated, not implied (§12.2). */
export function ConnectionBadge({ connection }) {
  return <span className={`conn conn-${connection}`}>{CONNECTION_TEXT[connection] || connection}</span>
}
