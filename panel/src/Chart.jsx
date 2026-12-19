import { availabilityText, durationSeconds, timestamp } from './format.js'

/**
 * A hand-rolled SVG timeline (§12.2: no chart library).
 *
 * The bars are the history `intervals` — closed state segments clipped to the
 * window — and the availability figure below them is always rendered with BOTH
 * qualifiers and the covered-time denominator (§8.3.1). A figure without them
 * would be the one bug this component exists to prevent, so it does not accept
 * a way to render one.
 */
export default function Chart({ history, title = 'availability' }) {
  if (!history) {
    return <p className="muted">No history loaded.</p>
  }

  const { value, qualifiers } = availabilityText(history)
  const from = Date.parse(history.window.from)
  const to = Date.parse(history.window.to)
  const span = to - from
  const intervals = history.intervals || []

  return (
    <div className="chart">
      <div className="chart-head">
        {title ? <span className="chart-title">{title}</span> : null}
        <span className={`avail ${availabilityClass(history)}`}>{value}</span>
        <span className="qualifiers">{qualifiers}</span>
      </div>

      {intervals.length === 0 || !Number.isFinite(span) || span <= 0 ? (
        <p className="muted">
          No state transitions in this window. Coverage below states how much of it carries evidence.
        </p>
      ) : (
        <svg
          className="timeline"
          viewBox="0 0 1000 42"
          preserveAspectRatio="none"
          role="img"
          aria-label={`state timeline from ${history.window.from} to ${history.window.to}`}
        >
          <rect x="0" y="0" width="1000" height="28" className="track" />
          <Breakdown history={history} from={from} span={span} />
          {intervals.map((iv, i) => {
            const start = Date.parse(iv.from)
            const end = Date.parse(iv.to)
            const x = clamp(((start - from) / span) * 1000, 0, 1000)
            const w = clamp(((end - from) / span) * 1000 - x, 0.3, 1000)
            return (
              <rect
                key={`${iv.from}-${iv.state}-${i}`}
                x={x}
                y="0"
                width={w}
                height="28"
                className={`seg ${stateClass(iv.state)}`}
              >
                <title>{`${iv.state} ${timestamp(iv.from)} → ${timestamp(iv.to)}`}</title>
              </rect>
            )
          })}
          <line x1="0" y1="30" x2="1000" y2="30" className="axis" />
          <text x="0" y="40" className="axis-label">
            {timestamp(history.window.from)}
          </text>
          <text x="1000" y="40" className="axis-label axis-label-end">
            {timestamp(history.window.to)}
          </text>
        </svg>
      )}

      <div className="legend">
        <LegendItem cls="seg-up" label="UP" />
        <LegendItem cls="seg-degraded" label="DEGRADED (available)" />
        <LegendItem cls="seg-down" label="DOWN" />
        <LegendItem cls="seg-unknown" label="UNKNOWN (excluded from both sides)" />
        <span className="legend-item muted">
          resolution: an outage shorter than {durationSeconds(history.max_observation_gap_seconds)} is invisible here
        </span>
      </div>
    </div>
  )
}

/**
 * The covered/unknown breakdown of the same window: how much of it carries
 * evidence at all. It is a separate strip because coverage is a property of the
 * window, not of a state segment.
 */
function Breakdown({ history, from, span }) {
  const covered = clamp((history.covered_seconds / (span / 1000)) * 1000, 0, 1000)
  return (
    <>
      <rect x="0" y="28" width="1000" height="2" className="seg-unknown" />
      <rect x="0" y="28" width={covered} height="2" className="seg-covered" />
    </>
  )
}

function LegendItem({ cls, label }) {
  return (
    <span className="legend-item">
      <span className={`swatch ${cls}`} />
      {label}
    </span>
  )
}

function availabilityClass(history) {
  if (history.availability === null || history.availability === undefined) return 'avail-none'
  if (history.availability >= 0.999) return 'avail-good'
  if (history.availability >= 0.95) return 'avail-warn'
  return 'avail-bad'
}

function stateClass(state) {
  switch (state) {
    case 'UP':
      return 'seg-up'
    case 'DOWN':
      return 'seg-down'
    case 'DEGRADED':
      return 'seg-degraded'
    default:
      return 'seg-unknown'
  }
}

function clamp(value, lo, hi) {
  if (!Number.isFinite(value)) return lo
  return Math.min(hi, Math.max(lo, value))
}
