import { useDeferredValue, useMemo, useState } from 'react';
import { MonitorTable, useHistory, useIncidents } from './overview.jsx';
import { age, dateLabel, degradedTolerance, displayName, duration, groupDecision, historyRanges, humanize, indexParents, isOverdue, latency, percentage, plural, resourceLink } from './model.js';
import { demoNow } from './demo.js';
import { Empty, HistoryLegend, HistoryStrip, Icon, LatencyChart, PageHead, QueryMessage, ResourceName, Search, SectionHead, StateFilter, Status } from './ui.jsx';

export function Monitors({ workspace, initialState }) {
  const [search, setSearch] = useState('');
  const [state, setState] = useState(initialState || '');
  const query = useDeferredValue(search.trim().toLowerCase());
  const { monitors } = workspace.snapshot;
  const filtered = monitors.filter(row => (!state || row.state === state) &&
    [displayName(row), row.id, row.type].some(field => field?.toLowerCase().includes(query)));
  return <>
    <PageHead title="Monitors" subtitle="Check status, latency, and scheduling for every visible monitor." />
    <section className="panel">
      <SectionHead title="Monitor directory" subtitle={`${filtered.length} of ${plural(monitors.length, 'monitor')}`}>
        <div className="filters"><Search value={search} onChange={setSearch} placeholder="Search monitors" />
          <StateFilter value={state} onChange={setState} /></div>
      </SectionHead>
      {filtered.length ? <MonitorTable workspace={workspace} monitors={filtered} />
        : <Empty title={monitors.length ? 'No matching monitors' : 'No visible monitors'} description={monitors.length ? 'Try a different name, check type, or status.' : 'Monitor visibility is set in the probe configuration.'} />}
    </section>
  </>;
}

function GroupBranch({ resource, directory, parents, matches, depth = 0, searching }) {
  const [expanded, setExpanded] = useState(depth === 0);
  const group = resource.kind === 'group';
  const children = (resource.children || []).filter(id => matches.has(id));
  const open = searching || expanded;
  const otherParents = (parents.get(resource.id) || []).length;
  const decision = group ? groupDecision(resource) : null;
  return <li className="tree-branch">
    <div className="tree-row">
      {group && children.length ? <button type="button" className={`icon-button tree-toggle${open ? ' expanded' : ''}`} aria-label={`${open ? 'Collapse' : 'Expand'} ${displayName(resource)}`} aria-expanded={open} onClick={() => setExpanded(!open)} disabled={searching}><Icon name="chevron" /></button> : <span className="tree-toggle" />}
      <ResourceName resource={resource} href={resourceLink(resource.kind, resource.id)} />
      {otherParents > 1 && <span className="shared" title={`Member of ${parents.get(resource.id).map(displayName).join(', ')}`}><Icon name="link" />Shared in {otherParents} groups</span>}
      {decision && (resource.state === 'DEGRADED' || (resource.state === 'UP' && resource.degraded_children > 0)) && <span className="decision-inline">{decision}</span>}
      <Status state={resource.state} />
    </div>
    {group && open && (children.length > 0 || resource.withheld_children > 0) && <ul className="tree-list nested" aria-label={`${displayName(resource)} members`}>
      {children.map(id => <GroupBranch key={id} resource={directory.get(id)} directory={directory} parents={parents} depth={depth + 1} matches={matches} searching={searching} />)}
      {resource.withheld_children > 0 && <li className="tree-withheld"><Icon name="lock" />{plural(resource.withheld_children, 'member')} outside your scope</li>}
    </ul>}
  </li>;
}

export function Groups({ workspace }) {
  const [search, setSearch] = useState('');
  const [state, setState] = useState('');
  const query = useDeferredValue(search.trim().toLowerCase());
  const { groups, monitors } = workspace.snapshot;
  const parents = useMemo(() => indexParents(groups), [groups]);
  const matches = useMemo(() => {
    const matches = new Set();
    const seen = new Set();
    function visit(resource) {
      if (seen.has(resource.id)) return matches.has(resource.id);
      seen.add(resource.id);
      const own = (!state || resource.state === state) && [displayName(resource), resource.id, resource.policy].some(field => field?.toLowerCase().includes(query));
      const children = (resource.children || []).map(id => workspace.resources.get(id)).filter(Boolean).map(visit);
      if (own || children.some(Boolean)) matches.add(resource.id);
      return matches.has(resource.id);
    }
    for (const resource of workspace.resources.values()) visit(resource);
    return matches;
  }, [workspace.resources, query, state]);
  const roots = [...groups, ...monitors].filter(row => !parents.has(row.id) && matches.has(row.id));
  return <>
    <PageHead title="Service groups" subtitle="Explore service dependencies and the checks that determine group health." />
    <section className="panel">
      <SectionHead title="Service tree" subtitle={`${plural(groups.length, 'group')} · ${plural(monitors.length, 'monitor')}`}>
        <div className="filters"><Search value={search} onChange={setSearch} placeholder="Search services" />
          <StateFilter value={state} onChange={setState} /></div>
      </SectionHead>
      {roots.length ? <ul className="tree-list tree-roots">{roots.map(row => <GroupBranch key={row.id}
        resource={workspace.resources.get(row.id)} directory={workspace.resources} parents={parents} matches={matches} searching={Boolean(query || state)} />)}</ul>
        : <Empty icon="groups" title={query || state ? 'No matching services' : 'No visible services'} />}
    </section>
  </>;
}

export function HistoryPanel({ query, hours, setHours }) {
  const data = query.data;
  const windowLabel = historyRanges.find(([value]) => value === hours)?.[1] || `${hours} hours`;
  return <section className="panel history-panel">
    <SectionHead title="Availability history" subtitle={`Last ${windowLabel}`}>
      {setHours && <select className="control" aria-label="History window" value={hours} onChange={event => setHours(Number(event.target.value))}>
        {historyRanges.map(([value, label]) => <option key={value} value={value}>{label}</option>)}
      </select>}
    </SectionHead>
    <QueryMessage query={query}>
      {data && <div className="panel-inner">
        <div className="detail-metrics">
          <Metric label="Availability" value={percentage(data.availability)} />
          <Metric label="Coverage" value={percentage(data.coverage)} />
          <Metric label="Longest observation gap" value={duration(data.max_observation_gap_seconds)} />
        </div>
        <HistoryStrip history={data} />
        <div className="timeline-labels"><span>{dateLabel(data.window.from)}</span><span>{dateLabel(data.window.to)}</span></div>
        <HistoryLegend />
        {data.downsampled && <p className="muted meta-note">The probe summarized intervals in {duration(data.interval_bucket_seconds)} buckets.</p>}
      </div>}
    </QueryMessage>
  </section>;
}

function Metric({ label, value }) {
  return <div className="metric"><span>{label}</span><strong>{value ?? '—'}</strong></div>;
}

function MonitorFacts({ resource, workspace }) {
  const overdue = isOverdue(resource, workspace.demo ? demoNow : workspace.now, workspace.snapshot.probe.overdue_grace_ms);
  return <section className="panel">
    <SectionHead title="Current check"><Status state={resource.state} /></SectionHead>
    <div className="panel-inner">
      <div className="detail-metrics">
        <Metric label="Last check" value={dateLabel(resource.last_check_at)} />
        <Metric label="Latency" value={latency(resource.latency_ms)} />
        <Metric label="Next check" value={overdue ? <span className="overdue">Overdue · {dateLabel(resource.next_check_at)}</span> : dateLabel(resource.next_check_at)} />
      </div>
      {resource.type && <dl className="detail-list">
        <div><dt>Check type</dt><dd>{resource.type.toUpperCase()}</dd></div>
        <div><dt>{resource.type === 'push' ? 'Heartbeat interval' : 'Check interval'}</dt><dd>{resource.interval_ms ? duration(resource.interval_ms / 1000) : '—'}</dd></div>
        <div><dt>Maximum age</dt><dd>{resource.max_age_ms ? duration(resource.max_age_ms / 1000) : '—'}</dd></div>
        <div><dt>Scheduler lag</dt><dd>{Number.isFinite(resource.scheduler_lag_ms) ? `${resource.scheduler_lag_ms} ms` : '—'}</dd></div>
        <div><dt>Last result</dt><dd>{humanize(resource.result_class)}</dd></div>
      </dl>}
      {resource.error && <div className="diagnostic"><Icon name="alert" /><span>{resource.error}</span></div>}
    </div>
  </section>;
}

function GroupFacts({ resource, workspace }) {
  const decision = groupDecision(resource);
  const weighted = resource.policy === 'weighted';
  return <section className="panel">
    <SectionHead title="Group evaluation"><Status state={resource.state} /></SectionHead>
    <div className="panel-inner">
      {resource.policy && <>
        <div className="detail-metrics">
          <Metric label="Policy" value={resource.policy.toUpperCase()} />
          <Metric label="Quorum threshold" value={resource.quorum_threshold} />
          <Metric label="Degraded floor" value={resource.degraded_floor} />
        </div>
        {decision && <p className="diagnostic group-decision"><Icon name="groups" />{decision}</p>}
        <dl className="detail-list">
          <div><dt>Configuration generation</dt><dd>{resource.config_generation ?? '—'}</dd></div>
          <div><dt>Degraded tolerance</dt><dd>{degradedTolerance(resource) ?? 'Unlimited'}</dd></div>
          <div><dt>Degraded members</dt><dd>{resource.degraded_children ?? '—'}{resource.withheld_children > 0 ? ' visible' : ''}</dd></div>
          {weighted && <>
            <div><dt>Available weight</dt><dd>{resource.available_weight ?? 'Withheld'}</dd></div>
            <div><dt>Unknown weight</dt><dd>{resource.unknown_weight ?? 'Withheld'}</dd></div>
            <div><dt>Total weight</dt><dd>{resource.total_weight ?? 'Withheld'}</dd></div>
          </>}
        </dl>
      </>}
      <h3 className="minor-title">Members</h3>
      {resource.children?.length ? <ul className="member-list">{resource.children.map(id => {
        const child = workspace.resources.get(id);
        return <li key={id}>{child ? <><ResourceName resource={child} href={resourceLink(child.kind, id)} />
          {weighted && <span className="muted">Weight {resource.weights?.[id] ?? '—'}</span>}<Status state={child.state} /></> : <span>{id}</span>}</li>;
      })}</ul> : <p className="muted">No visible members.</p>}
      {!!resource.withheld_children && <p className="muted"><Icon name="lock" /> {plural(resource.withheld_children, 'member')} outside your scope</p>}
    </div>
  </section>;
}

function Checks({ query }) {
  const results = query.data?.results || [];
  return <section className="panel checks-panel">
    <SectionHead title="Recent checks" subtitle={results.length ? `Latest ${plural(results.length, 'result')} in this window` : 'Check results in this window'} />
    <QueryMessage query={query} empty={query.data && !results.length && 'No recent check results'} icon="pulse">
      {results.length > 0 && <>
        <div className="panel-inner check-chart"><LatencyChart results={results} />
          <div className="timeline-labels"><span>{dateLabel(results[0].at)}</span><span>{dateLabel(results.at(-1).at)}</span></div></div>
        <div className="table-scroll"><table><thead><tr><th>Observed</th><th>Result</th><th>Latency</th><th>Diagnostic</th></tr></thead>
          <tbody>{results.slice().reverse().map((entry, index) => <tr key={`${entry.at}-${index}`}>
            <td>{dateLabel(entry.at)}</td><td><span className={`incident-tag ${entry.ok ? 'tag-resolved' : 'tag-open'}`}>{humanize(entry.result_class || (entry.ok ? 'Passed' : 'Failed'))}</span></td>
            <td>{latency(entry.latency_ms)}</td><td className="diagnostic-cell">{entry.error || '—'}
              {entry.metadata != null && <details className="metadata"><summary>Check metadata</summary><pre>{JSON.stringify(entry.metadata, null, 2)}</pre></details>}</td>
          </tr>)}</tbody></table></div>
      </>}
    </QueryMessage>
  </section>;
}

export function ResourceIncidents({ query, publicView = false }) {
  return <section className="panel">
    <SectionHead title="Incident timeline" />
    <QueryMessage query={query} empty={query.data?.incidents.length === 0 && 'No incidents recorded'} icon="check">
      <ul className="timeline-list">{query.data?.incidents.map(row => {
        const open = publicView ? row.state === 'open' : row.open;
        const label = publicView ? (open ? 'Incident opened' : 'Incident resolved') : row.cause || humanize(row.result_class);
        return <li key={row.id}>
          <span className={`activity-icon tone-${open ? 'red' : 'green'}`}><Icon name={open ? 'alert' : 'check'} /></span>
          <div>{publicView ? <strong>{label}</strong> : <a href={`#/incidents/${row.id}`}>{label}</a>}
            <p>{dateLabel(row.opened_at)} · {duration(row.duration_s ?? row.duration_seconds)}</p></div>
          <span className={`incident-tag ${open ? 'tag-open' : 'tag-resolved'}`}>{open ? 'Open' : 'Resolved'}</span>
        </li>;
      })}</ul>
    </QueryMessage>
  </section>;
}

export function ResourceDetail({ workspace, resource }) {
  const [hours, setHours] = useState(24);
  const kind = resource.kind;
  const history = useHistory(workspace, resource, hours, kind === 'monitor' ? 50 : 0);
  const incidents = useIncidents(workspace, { kind, id: resource.id, limit: 12 });
  return <>
    <a className="back-link" href={kind === 'group' ? '#/groups' : '#/monitors'}><Icon name="back" />{kind === 'group' ? 'Service groups' : 'Monitors'}</a>
    <PageHead title={displayName(resource)} subtitle={resource.id}>
      {resource.published && <span className="label-chip"><Icon name="eye" />Published</span>}
    </PageHead>
    <div className="detail-grid">
      {kind === 'monitor' ? <MonitorFacts resource={resource} workspace={workspace} /> : <GroupFacts resource={resource} workspace={workspace} />}
      <HistoryPanel query={history} hours={hours} setHours={setHours} />
    </div>
    {kind === 'monitor' && <Checks query={history} />}
    <ResourceIncidents query={incidents} />
  </>;
}
