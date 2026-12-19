import { useCallback, useEffect, useState } from 'react'
import { pushEndpoint } from './api.js'
import { StateBadge } from './Badge.jsx'
import Chart from './Chart.jsx'
import { DataNotice, RangePicker } from './Controls.jsx'
import IncidentTimeline from './IncidentTimeline.jsx'
import LatencyChart from './LatencyChart.jsx'
import { durationMS, relative, timestamp } from './format.js'
import { checkAge, formatMetadata, isPush, nextExpectedAt, overdue, scheduleFresh } from './store.js'
import { useHistory } from './useHistory.js'

/**
 * Whether the document carries the field at all. A status-only token receives
 * id/name/state/enabled/published only; an absent diagnostic row is omitted,
 * while a present-but-null value ("never checked") is still shown.
 */
function hasField(row, key) {
  return Boolean(row) && Object.prototype.hasOwnProperty.call(row, key)
}

/**
 * Whether a result row carries renderable metadata. Every monitor type may
 * report some (§5.5): HTTP status and method, DNS record and TTL, TLS issuer
 * and subject, and a push caller's free-form extras. The column exists only
 * when at least one row has metadata, so a status-only projection keeps its
 * narrower table.
 */
function rowHasMetadata(row) {
  if (!row || typeof row.metadata !== 'object' || row.metadata === null || Array.isArray(row.metadata)) {
    return false
  }
  return Object.keys(row.metadata).length > 0
}

/**
 * Monitor detail (§12.1, §12.2).
 *
 * Everything the check knows is shown, including the parts that are empty: a
 * monitor that has never been checked has no `last_check_at` at all, which is
 * not the same as a zero timestamp, and its `next_check_at` may be in the past
 * (overdue) which is not the same as recently checked (§7).
 *
 * A past `next_check_at` is only evidence while the snapshot carrying it is
 * fresh. When the snapshot is older than the monitor's own bound, the panel
 * says the schedule is unknown rather than claiming the check "has not run":
 * the daemon may have run it since (§12.2).
 *
 * The probe's configured `risu.overdue_grace` delays the flag until
 * `next_check_at + grace`; the notice still reports the true lateness, so the
 * grace never hides how late the check is, only whether it is called overdue.
 */
export default function MonitorDetail({
  monitor,
  now,
  range,
  onRange,
  snapshotAgeMS,
  resultTick = 0,
  refreshKey = '',
  publicUrl = null,
  overdueGraceMS = 0,
}) {
  const history = useHistory('monitor', monitor.id, range, resultTick)
  const scheduleKnown = scheduleFresh(monitor, snapshotAgeMS)
  const late = scheduleKnown ? overdue(monitor, now, overdueGraceMS, snapshotAgeMS) : null
  const age = checkAge(monitor, now)
  const push = isPush(monitor)
  const expectedAt = nextExpectedAt(monitor)
  const results = history.history && history.history.results ? history.history.results : null
  const hasMetadata = Boolean(results) && results.some(rowHasMetadata)

  return (
    <section className="detail" aria-label={`monitor ${monitor.id}`}>
      <header className="detail-head">
        <StateBadge state={monitor.enabled === false ? 'EXCLUDED' : monitor.state} row={monitor} />
        <h2>{monitor.name || monitor.id}</h2>
        <span className="detail-id">{monitor.id}</span>
        <span className="detail-kind">monitor</span>
      </header>

      {late ? (
        <p className="notice notice-overdue">
          <strong>overdue</strong>: next check was due {timestamp(late.nextAt)} ({relative(late.lateMS)}) and has not
          run. A check that never ran is not an observation.
        </p>
      ) : null}

      {!push && !scheduleKnown && monitor.next_check_at ? (
        <p className="notice notice-stale">
          <strong>schedule unknown</strong>:{' '}
          {snapshotAgeMS === null || snapshotAgeMS === undefined
            ? 'the snapshot age is not known'
            : `snapshot ${durationMS(snapshotAgeMS)} old`}
          — too old to say whether the next check is overdue, so the panel does not claim it has not run (§12.2).
        </p>
      ) : null}

      <dl className="grid">
        <Row label="state" value={<StateBadge state={monitor.state} row={monitor} />} />
        {hasField(monitor, 'type') ? <Row label="type" value={monitor.type || '—'} /> : null}
        {hasField(monitor, 'result_class') ? (
          <Row label="result class" value={monitor.result_class || '—'} />
        ) : null}
        {hasField(monitor, 'last_check_at') ? (
          <Row
            label="last check"
            value={
              monitor.last_check_at
                ? `${timestamp(monitor.last_check_at)} (${relative(age ? age.ageMS : null)})`
                : 'never checked'
            }
          />
        ) : null}
        {push ? (
          <>
            {hasField(monitor, 'interval_ms') ? (
              <Row label="expected cadence" value={durationMS(monitor.interval_ms)} />
            ) : null}
            {hasField(monitor, 'max_age_ms') ? (
              <Row
                label="deadline"
                value={
                  <>
                    {durationMS(monitor.max_age_ms)}{' '}
                    <span className="muted">— silence past this is DOWN (§5.4.4)</span>
                  </>
                }
              />
            ) : null}
            <Row
              label="next expected"
              value={
                expectedAt
                  ? `${timestamp(expectedAt.replace(/\.\d{3}Z$/, 'Z'))} (${relative(-(Date.parse(expectedAt) - now))})`
                  : '—'
              }
            />
            <Row
              label="push endpoint"
              value={<PushEndpoint key={monitor.id} id={monitor.id} publicUrl={publicUrl} />}
            />
          </>
        ) : null}
        {!push && hasField(monitor, 'next_check_at') ? (
          <Row
            label="next check"
            value={
              monitor.next_check_at
                ? `${timestamp(monitor.next_check_at)} (${relative(-(Date.parse(monitor.next_check_at) - now))})`
                : 'not scheduled'
            }
          />
        ) : null}
        {!push && hasField(monitor, 'latency_ms') ? (
          <Row label="latency" value={monitor.latency_ms > 0 ? `${monitor.latency_ms} ms` : '—'} />
        ) : null}
        {!push && hasField(monitor, 'scheduler_lag_ms') ? (
          <Row
            label="scheduler lag"
            value={
              !Number.isFinite(monitor.scheduler_lag_ms)
                ? '—'
                : monitor.scheduler_lag_ms > 0
                  ? <span className="warn-text">{durationMS(monitor.scheduler_lag_ms)} (started late, §7)</span>
                  : 'on time'
            }
          />
        ) : null}
        {typeof monitor.enabled === 'boolean' ? (
          <Row label="enabled" value={monitor.enabled === false ? 'no (excluded from groups)' : 'yes'} />
        ) : null}
        {typeof monitor.published === 'boolean' ? (
          <Row label="published" value={monitor.published ? 'yes' : 'no (not in the public status view)'} />
        ) : null}
      </dl>

      {monitor.error ? (
        <div className="diagnostic">
          <h3>bounded diagnostic</h3>
          <pre>{monitor.error}</pre>
        </div>
      ) : null}

      <div className="section-head">
        <h3>history</h3>
        <RangePicker value={range} onChange={onRange} />
      </div>
      <DataNotice status={history.status} error={history.error} />
      {history.status === 'ready' ? <Chart history={history.history} /> : null}
      {/* A push monitor has no latency: its result row carries no measurement,
          and an empty plot would only imply one is missing. */}
      {!push && results && results.length > 0 ? <LatencyChart results={results} /> : null}

      <div className="section-head">
        <h3>recent check results</h3>
        <span className="muted">newest last, bounded by the query (§8.4)</span>
      </div>
      {results === null ? (
        <p className="muted">No results loaded.</p>
      ) : results.length === 0 ? (
        <p className="muted">No check results in this window.</p>
      ) : (
        <table className="results">
          <thead>
            <tr>
              <th>at</th>
              <th>ok</th>
              <th>result class</th>
              {push ? null : <th>latency</th>}
              <th>diagnostic</th>
              {hasMetadata ? <th>metadata</th> : null}
            </tr>
          </thead>
          <tbody>
            {results.map((r, i) => (
              <tr key={`${r.at}-${r.latency_ms}-${r.result_class}-${i}`} className={r.ok ? undefined : 'row-bad'}>
                <td>{timestamp(r.at)}</td>
                <td>{r.ok ? 'yes' : 'no'}</td>
                <td>{r.result_class}</td>
                {push ? null : <td>{r.latency_ms} ms</td>}
                <td className="diagnostic-cell">{r.error || ''}</td>
                {hasMetadata ? <td className="diagnostic-cell">{formatMetadata(r.metadata) || '—'}</td> : null}
              </tr>
            ))}
          </tbody>
        </table>
      )}

      <IncidentTimeline kind="monitor" id={monitor.id} now={now} refreshKey={refreshKey} />
    </section>
  )
}

function Row({ label, value }) {
  return (
    <>
      <dt>{label}</dt>
      <dd>{value}</dd>
    </>
  )
}

/**
 * The ingest endpoint of a push monitor: a template, never a credential. The
 * token is not fetched, displayed or stored here — the row only says where the
 * caller puts it (§5.4.4).
 *
 * The copy action follows the incident-acknowledge pattern: it states every
 * outcome (copying, copied, unavailable/denied) instead of failing silently.
 *
 * `publicUrl` is the probe's configured `risu.public_url`: when it is a valid
 * origin, the endpoint advertises it rather than the panel's API origin, so an
 * external caller posts to the address the operator published. Validation
 * lives in `api.js`; an unusable value falls back silently to the old origin.
 */
function PushEndpoint({ id, publicUrl = null }) {
  const endpoint = pushEndpoint(id, publicUrl)
  const [copy, setCopy] = useState({ pending: false, copied: false, error: null })

  // The confirmation is transient: the label reverts by itself.
  useEffect(() => {
    if (!copy.copied) return undefined
    const timer = setTimeout(() => setCopy({ pending: false, copied: false, error: null }), 2000)
    return () => clearTimeout(timer)
  }, [copy.copied])

  const onCopy = useCallback(async () => {
    if (!navigator.clipboard || typeof navigator.clipboard.writeText !== 'function') {
      setCopy({ pending: false, copied: false, error: 'the clipboard is not available in this browser context' })
      return
    }
    setCopy({ pending: true, copied: false, error: null })
    try {
      await navigator.clipboard.writeText(endpoint)
      setCopy({ pending: false, copied: true, error: null })
    } catch {
      setCopy({ pending: false, copied: false, error: 'the browser denied clipboard access' })
    }
  }, [endpoint])

  return (
    <div className="endpoint">
      <code className="endpoint-value">POST {endpoint}</code>
      <button
        type="button"
        className={copy.copied ? 'range endpoint-copy is-copied' : 'range endpoint-copy'}
        disabled={copy.pending}
        onClick={onCopy}
      >
        <span role="status" aria-live="polite">
          {copy.pending ? 'copying…' : copy.copied ? 'copied' : 'copy'}
        </span>
      </button>
      <span className="muted endpoint-hint">
        send it with the <code>Authorization: Bearer $RISU_PUSH_TOKEN</code> header;{' '}
        <code>?auth=</code> is a convenience for tools that cannot set headers and may be logged by proxies. The token
        is never shown here.
      </span>
      {copy.error ? (
        <span className="copy-error" role="status" aria-live="polite">
          copy failed: {copy.error}
        </span>
      ) : null}
    </div>
  )
}
