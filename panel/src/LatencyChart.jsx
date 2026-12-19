import { timestamp } from './format.js'
import { latencyDomain, latencySamples, latencySegments } from './latency.js'

/**
 * A hand-rolled SVG latency plot (§12.2: no chart library).
 *
 * It is deliberately separate from `Chart.jsx`: availability is a bounded
 * ratio over state intervals, while latency is an unbounded measurement over
 * discrete check results. The two share only the visual language — thin
 * strokes, a neutral palette, no animation.
 *
 * `results` is the `include=results` projection of `/api/v1/history`, oldest
 * first or not; the samples are sorted here so the line always runs left to
 * right. A failed check and a row without a finite `latency_ms` are not
 * plotted as 0 ms — they are gaps. A successful `0` (a sub-millisecond check)
 * is a real measurement and stays. `latencySegments` splits the line at those
 * gaps so one polyline cannot bridge across a failed check.
 */
export default function LatencyChart({ results, title = 'latency' }) {
  const samples = latencySamples(results)
  const segments = latencySegments(results)

  if (samples.length === 0) {
    return (
      <div className="chart latency-chart">
        <div className="chart-head">
          {title ? <span className="chart-title">{title}</span> : null}
        </div>
        <p className="muted">no latency samples</p>
      </div>
    )
  }

  // The y-axis always starts at 0 ms (§4.4): a chart scaled to the lowest
  // sample turns a 2 → 3 ms wobble into a cliff that never happened.
  const { lo, hi } = latencyDomain(samples)
  const first = samples[0].at
  const last = samples[samples.length - 1].at
  const span = last - first

  // The plot box inside the viewBox: room above and below for the min/max
  // labels, and one line for the time axis.
  const top = 12
  const bottom = 98
  const height = bottom - top
  const yOf = (value) => (hi === lo ? top + height / 2 : top + (1 - (value - lo) / (hi - lo)) * height)
  const xOf = (at) => (span > 0 ? ((at - first) / span) * 1000 : 500)

  const pointsOf = (segment) =>
    segment.map((s) => `${xOf(s.at).toFixed(2)},${yOf(s.latency).toFixed(2)}`).join(' ')

  return (
    <div className="chart latency-chart">
      <div className="chart-head">
        {title ? <span className="chart-title">{title}</span> : null}
        <span className="qualifiers">
          min {lo} ms · max {hi} ms · {samples.length} sample{samples.length === 1 ? '' : 's'}
        </span>
      </div>

      <svg
        className="latency-plot"
        viewBox="0 0 1000 130"
        preserveAspectRatio="none"
        role="img"
        aria-label={`latency from ${timestamp(first)} to ${timestamp(last)}, minimum ${lo} ms, maximum ${hi} ms`}
      >
        {/* The min and max guides state the scale without a full axis. */}
        <line x1="0" y1={yOf(hi)} x2="1000" y2={yOf(hi)} className="latency-guide" />
        <line x1="0" y1={yOf(lo)} x2="1000" y2={yOf(lo)} className="latency-guide" />
        <text x="996" y={Math.max(10, yOf(hi) - 3)} className="axis-label latency-label">
          max {hi} ms
        </text>
        <text x="996" y={Math.min(126, yOf(lo) + 11)} className="axis-label latency-label">
          min {lo} ms
        </text>

        {segments.map((segment, i) =>
          segment.length > 1 ? (
            <polyline key={`segment-${i}`} points={pointsOf(segment)} className="latency-line" />
          ) : null,
        )}
        {samples.map((s, i) => (
          <circle key={`${s.at}-${i}`} cx={xOf(s.at)} cy={yOf(s.latency)} r="2.5" className="latency-point">
            <title>{`${timestamp(new Date(s.at).toISOString())} · ${s.latency} ms`}</title>
          </circle>
        ))}

        <line x1="0" y1={bottom} x2="1000" y2={bottom} className="axis" />
        <text x="0" y="124" className="axis-label">
          {timestamp(new Date(first).toISOString())}
        </text>
        <text x="1000" y="124" className="axis-label axis-label-end">
          {timestamp(new Date(last).toISOString())}
        </text>
      </svg>
    </div>
  )
}
