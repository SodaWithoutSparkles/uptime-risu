import { MiniBadge, StateBadge } from './Badge.jsx'
import Chart from './Chart.jsx'
import { DataNotice, RangePicker } from './Controls.jsx'
import IncidentTimeline from './IncidentTimeline.jsx'
import { withheldResources } from './format.js'
import { groupDecision, toleranceStatus } from './store.js'
import { useHistory } from './useHistory.js'

/** A field the document actually carries: absent is not the same as null/zero. */
function hasField(row, key) {
  return Boolean(row) && Object.prototype.hasOwnProperty.call(row, key)
}

/**
 * Group detail (§12.1): the policy, the aggregate state, the two thresholds and
 * which of them decided the current state, the child classification, the
 * tolerance, the configuration generation, and the group's own availability
 * with both qualifiers.
 *
 * "Which one decided it" is the requirement that drives the layout: the
 * threshold, the floor and the counts are shown together so the verdict can be
 * checked against them rather than taken on trust (§8.3.1's spirit, applied to
 * group evaluation).
 */
export default function GroupDetail({
  group,
  snapshot,
  children,
  range,
  onRange,
  onSelect,
  now,
  refreshKey = '',
}) {
  const history = useHistory('group', group.id, range)
  const decision = groupDecision(group)
  // §6.4: an omitted tolerate_degraded is 0 for ANY and unlimited elsewhere,
  // so the row and the badge must describe the budget the daemon applies, not
  // the configured null. The wire still carries the null (§6.2/§6.4, D9).
  // `toleranceStatus` also decides whether the row belongs in this document, so
  // an absent key on ANY still shows the effective 0 and can fire the badge.
  const tolerance = toleranceStatus(group)
  const showsTolerance = tolerance.visible
  const hasChildCounts = ['up_children', 'down_children', 'unknown_children', 'degraded_children'].every((key) =>
    Number.isFinite(group[key]),
  )
  const exceeded = showsTolerance && tolerance.exceeded
  const withheldCount =
    Number.isFinite(group.withheld_children) && group.withheld_children > 0 ? group.withheld_children : 0
  const withheldLabel = withheldResources(withheldCount)

  return (
    <section className="detail" aria-label={`group ${group.id}`}>
      <header className="detail-head">
        <StateBadge state={group.state} row={group} />
        <h2>{group.name || group.id}</h2>
        <span className="detail-id">{group.id}</span>
        <span className="detail-kind">group</span>
      </header>

      <p className="decision">{decisionLine(group, decision)}</p>
      {decision.reduced ? (
        <p className="notice notice-stale">
          Reduced status view: this token receives the group's id, name, state and published children only. Policy,
          thresholds and child counts are not included, so the panel does not explain the verdict.
        </p>
      ) : null}
      {decision.withheld ? (
        <p className="notice notice-stale">
          Evidence withheld: the probe filtered this group for the token. The reported state stands, but the hidden
          children and weights cannot be enumerated or verified here (§11.4).
        </p>
      ) : null}
      {!decision.verified && !decision.withheld && !decision.reduced ? (
        <p className="notice notice-warn">
          The reported state does not follow from the child counts in this document. The state comes from the probe;
          the explanation does not. Refetch the snapshot before drawing a conclusion.
        </p>
      ) : null}

      <dl className="grid">
        {hasField(group, 'policy') ? <Row label="policy" value={group.policy} /> : null}
        {hasField(group, 'quorum_threshold') ? <Row label="quorum threshold" value={thresholdText(group)} /> : null}
        {hasField(group, 'degraded_floor') ? <Row label="degraded floor" value={group.degraded_floor} /> : null}
        {!decision.reduced && !decision.withheld ? (
          <Row label="decided by" value={`${decision.decidedBy} — ${decision.reason}`} />
        ) : null}
        {hasChildCounts ? (
          <Row
            label="available children"
            value={`${decision.available} of ${decision.n} (UP ${group.up_children} + DEGRADED ${group.degraded_children})`}
          />
        ) : null}
        {hasChildCounts ? (
          <Row
            label="children"
            value={`UP ${group.up_children} · DEGRADED ${group.degraded_children} · DOWN ${group.down_children} · UNKNOWN ${group.unknown_children}`}
          />
        ) : null}
        {withheldCount > 0 ? (
          <Row label="withheld children" value={`${withheldLabel} (count only, never named)`} />
        ) : null}
        {showsTolerance ? (
          <Row
            label="tolerate degraded"
            value={
              tolerance.budget === null ? (
                'unlimited (default, §6.4)'
              ) : (
                <span className={exceeded ? 'warn-text' : undefined}>
                  {tolerance.defaulted ? '0 (default for any)' : tolerance.budget}
                  {exceeded
                    ? ` — exceeded by ${tolerance.over} degraded child(ren): redundancy lost`
                    : ' — not exceeded'}
                </span>
              )
            }
          />
        ) : null}
        {hasChildCounts ? (
          <Row
            label="degraded children"
            value={`${group.degraded_children}${exceeded ? ' (over tolerance)' : ''}`}
          />
        ) : null}
        {hasField(group, 'config_generation') ? (
          <Row label="config generation" value={group.config_generation} />
        ) : null}
        {hasField(group, 'counts_source') ? (
          <Row
            label="child counts from"
            value={
              group.counts_source === 'client'
                ? 'rebuilt in the panel after a live transition (probe figures arrive with the next snapshot)'
                : 'the probe snapshot'
            }
          />
        ) : null}
      </dl>

      <div className="section-head">
        <h3>members</h3>
        <span className="muted">
          {children.length} rendered child(ren)
          {withheldCount > 0 ? ` · ${withheldLabel} not shown` : ''}
        </span>
      </div>
      <ul className="children">
        {children.map((child) => (
          <li key={child.key}>
            <button type="button" className="link" onClick={() => onSelect({ kind: child.kind, id: child.id })}>
              <MiniBadge state={child.enabled === false ? 'EXCLUDED' : child.state} />
              {child.name}
              <span className="node-id">{child.id}</span>
            </button>
            {group.children.filter((id) => id === child.id).length > 1 ? (
              <span className="tag tag-shared" title="named more than once by this group's members list">
                listed twice
              </span>
            ) : null}
          </li>
        ))}
      </ul>

      <div className="section-head">
        <h3>group availability</h3>
        <RangePicker value={range} onChange={onRange} />
      </div>
      <DataNotice status={history.status} error={history.error} />
      {history.status === 'ready' ? <Chart history={history.history} title="" /> : null}

      <IncidentTimeline kind="group" id={group.id} now={now} refreshKey={refreshKey} />
    </section>
  )
}

function decisionLine(group, decision) {
  if (decision.decidedBy === 'unavailable' || decision.decidedBy === 'withheld') {
    return `${decision.state} — ${decision.reason}`
  }
  const suffix = decision.verified ? '' : ' (unverified: see note)'
  return `${decision.state} — ${decision.reason}${suffix}`
}

function thresholdText(group) {
  if (group.policy === 'all' || group.policy === 'any') {
    return `${group.quorum_threshold} (derived from the enabled children)`
  }
  if (group.policy === 'weighted') {
    // A WEIGHTED threshold is a weight sum, not a child count (§6.2.1). The
    // snapshot's own sums are shown so the verdict can be checked against them
    // when they are present; an older probe reports none, and a filtered group
    // reports none deliberately.
    if (group.quorum_threshold === 0) {
      return '0 — not reported by this probe (built without the configuration)'
    }
    if (group.weights_complete === false || Number(group.withheld_children) > 0) {
      return `${group.quorum_threshold} in weight units — weight evidence withheld`
    }
    const sums =
      typeof group.available_weight === 'number' &&
      typeof group.total_weight === 'number' &&
      group.total_weight > 0
        ? ` — Σw ${group.available_weight}/${group.total_weight} available`
        : ' — weight sums not in this snapshot'
    return `${group.quorum_threshold} in weight units${sums}`
  }
  if (group.quorum_threshold === 0) {
    return '0 — not reported by this probe (built without the configuration)'
  }
  return group.quorum_threshold
}

function Row({ label, value }) {
  return (
    <>
      <dt>{label}</dt>
      <dd>{value}</dd>
    </>
  )
}
