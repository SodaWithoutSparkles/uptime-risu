import { RANGES } from './format.js'

/** The bounded window presets the detail views share (§8.3.1 caps a window at 90 days). */
export function RangePicker({ value, onChange, disabled = false }) {
  return (
    <div className="ranges" role="group" aria-label="history window">
      {RANGES.map((r) => (
        <button
          key={r.label}
          type="button"
          className={`range${r.seconds === value ? ' is-active' : ''}`}
          aria-pressed={r.seconds === value}
          disabled={disabled}
          onClick={() => onChange(r.seconds)}
        >
          {r.label}
        </button>
      ))}
    </div>
  )
}

/** The panel's one presentation of a denied or failed data path (§12.2). */
export function DataNotice({ status, error, what = 'history' }) {
  if (status === 'denied') {
    return (
      <p className="notice notice-denied">
        Unauthorized: the probe denied the {what} request{error ? ` (${error})` : ''}. The production daemon denies
        every API request until access control is configured, so this view is empty rather than wrong.
      </p>
    )
  }
  if (status === 'error') {
    return <p className="notice notice-error">{error || `the ${what} request failed`}</p>
  }
  if (status === 'loading') {
    return <p className="muted">Loading {what}…</p>
  }
  return null
}
