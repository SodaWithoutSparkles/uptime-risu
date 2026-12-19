import { history, incidents } from './api.js';
import { demoHistory, demoNow } from './demo.js';
import { age, checkType, displayName, healthSummary, isOverdue, latency, plural, resourceLink, stateInfo } from './model.js';
import { Empty, HistoryLegend, HistoryStrip, Icon, LatencyChart, PageHead, QueryMessage, ResourceName, SectionHead, Status, useQuery } from './ui.jsx';

function loadHistory(workspace, resource, hours, results, signal) {
  const query = { kind: resource.kind || 'monitor', id: resource.id, hours, results, signal,
    now: workspace.lastSync ? Date.parse(workspace.snapshot.generated_at) || Date.now() : Date.now() };
  return workspace.demo ? demoHistory(query) : history(workspace.connection, query);
}

export function useHistory(workspace, resource, hours, results) {
  return useQuery(resource ? JSON.stringify([workspace.key, resource.kind, resource.id, hours, results]) : null,
    signal => loadHistory(workspace, resource, hours, results, signal), workspace.revision);
}

export function useIncidents(workspace, { kind, id, status, limit = 50 } = {}) {
  return useQuery(JSON.stringify([workspace.key, 'incidents', kind, id, status, limit]), signal => {
    if (!workspace.demo) return incidents(workspace.connection, { kind, id, status, limit, signal });
    return { incidents: workspace.sampleIncidents.filter(row => (!kind || row.resource.kind === kind) &&
      (!id || row.resource.id === id) && (!status || row.open === (status === 'open'))).slice(0, limit) };
  }, workspace.revision);
}

function Hero({ workspace, health, monitorCounts: counts, featured }) {
  const chart = useHistory(workspace, featured, 1, 36);
  const { state, title } = health;
  const activeCount = workspace.snapshot.monitors.length - counts.EXCLUDED;
  const description = counts.DOWN
    ? `${plural(counts.DOWN, 'monitor')} ${counts.DOWN === 1 ? 'is' : 'are'} down. ${counts.UP} of ${activeCount} active monitors operational.`
    : health.description;
  return <section className="health-hero" aria-label="System health">
    <div className="health-content">
      <div className="eyebrow hero-eyebrow"><span className={`signal signal-${stateInfo(state).tone}`} />SYSTEM HEALTH</div>
      <h2>{title}</h2>
      <p>{description}</p>
      {state === 'DOWN' ? <a href="#/incidents" className="hero-link">View incidents <Icon name="arrow" /></a>
        : <a href="#/monitors" className="hero-link">View monitors <Icon name="arrow" /></a>}
    </div>
    {featured ? <div className="hero-chart">
      <div className="hero-chart-head"><div><span className="eyebrow">RECENT LATENCY</span>
        <a href={resourceLink('monitor', featured.id)}>{displayName(featured)}</a></div>
        <strong>{latency(featured.latency_ms)}</strong></div>
      <LatencyChart dark results={chart.data?.results} label={`${displayName(featured)} latency`} />
    </div> : <div className="hero-chart hero-distribution">
      <span className="eyebrow">MONITOR STATES</span>
      <div className="distribution" aria-label="Current monitor state distribution">
        {Object.entries(counts).filter(([, count]) => count).map(([key, count]) => <span key={key}
          className={`bar-${stateInfo(key).tone}`} style={{ flexGrow: count }} title={`${count} ${stateInfo(key).label.toLowerCase()}`} />)}
      </div>
      <div className="distribution-labels">{Object.entries(counts).filter(([, count]) => count).map(([key, count]) => <span key={key}>{count} {stateInfo(key).label.toLowerCase()}</span>)}</div>
    </div>}
  </section>;
}

function Stat({ title, value, detail, icon, tone, href }) {
  return <a className="stat-card" href={href}>
    <span className={`stat-icon tone-${tone}`}><Icon name={icon} /></span>
    <span className="stat-title">{title}</span>
    <strong>{value}</strong>
    {detail && <small>{detail}</small>}
    <Icon name="arrow" className="stat-arrow" />
  </a>;
}

function MonitorRow({ monitor, workspace, compact }) {
  const chart = useHistory(workspace, compact ? monitor : null, 24);
  const overdue = isOverdue(monitor, workspace.demo ? demoNow : workspace.now, workspace.snapshot.probe.overdue_grace_ms);
  return <tr>
    <td><ResourceName resource={monitor} href={resourceLink('monitor', monitor.id)} /></td>
    {!compact && <td><span className="type-chip">{checkType(monitor)[0]}</span></td>}
    <td><Status state={monitor.state} /></td>
    {compact && <td className="strip-cell">{chart.data ? <HistoryStrip history={chart.data} compact /> : <span className="muted" title={chart.error ? 'History unavailable' : 'Loading history'}>—</span>}</td>}
    <td className="numeric">{latency(monitor.latency_ms)}</td>
    {!compact && <td>{overdue ? <span className="overdue"><Icon name="clock" />Overdue</span> : age(monitor.last_check_at, workspace.demo ? demoNow : workspace.now)}</td>}
    <td className="row-jump"><a href={resourceLink('monitor', monitor.id)} className="row-link" aria-label={`Open ${displayName(monitor)} details`}><Icon name="chevron" /></a></td>
  </tr>;
}

export function MonitorTable({ workspace, monitors, compact = false }) {
  if (!monitors.length) return <Empty title="No monitors to display" description="Monitors configured on this probe appear here." />;
  return <div className="table-scroll"><table className={`monitor-table${compact ? ' compact-table' : ''}`}>
    <thead><tr><th>Monitor</th>{!compact && <th>Type</th>}<th>Status</th>{compact && <th>Last 24 hours</th>}<th>Latency</th>{!compact && <th>Last check</th>}<th><span className="sr-only">Details</span></th></tr></thead>
    <tbody>{monitors.map(monitor => <MonitorRow key={monitor.id} monitor={monitor} workspace={workspace} compact={compact} />)}</tbody>
  </table></div>;
}

function RecentIncidents({ workspace }) {
  const query = useIncidents(workspace, { limit: 4 });
  return <section className="panel recent-incidents" aria-label="Recent incidents">
    <SectionHead title="Recent incidents" subtitle="Latest changes in service health" />
    <QueryMessage query={query} empty={query.data?.incidents.length === 0 && 'No incidents recorded'} icon="check">
      <ul className="activity-list">{query.data?.incidents.map(row => {
        const resource = workspace.resources.get(row.resource.id);
        const label = resource ? displayName(resource) : row.resource.id;
        return <li key={row.id}>
          <span className={`activity-icon tone-${row.open ? 'red' : 'green'}`}><Icon name={row.open ? 'alert' : 'check'} /></span>
          <div className="activity-content">
            <div className="activity-title"><a href={`#/incidents/${row.id}`}>{label}</a><span className={`incident-tag ${row.open ? 'tag-open' : 'tag-resolved'}`}>{row.open ? 'Open' : 'Resolved'}</span></div>
            <p>{row.cause || (row.open ? 'Incident opened' : 'Service recovered')}</p>
            <small>{age(row.resolved_at || row.opened_at, workspace.now)}</small>
          </div>
        </li>;
      })}</ul>
    </QueryMessage>
    <div className="section-foot"><a href="#/incidents" className="text-link">View incident log <Icon name="arrow" /></a></div>
  </section>;
}

export function Overview({ workspace, onConnect }) {
  const { monitors, groups } = workspace.snapshot;
  const health = healthSummary([...monitors, ...groups]);
  const monitorHealth = healthSummary(monitors);
  const open = useIncidents(workspace, { status: 'open', limit: 200 });
  const active = open.data?.incidents.length;
  const featured = monitors.find(monitor => monitor.state === 'UP' && monitor.latency_ms > 0);
  const summaryRows = monitors.length <= 5 ? monitors : [...monitors.slice(0, 4),
    monitors.slice(4).find(monitor => monitor.state === 'DOWN') || monitors[4]];
  return <>
    <PageHead title="Overview" subtitle="Service health and availability at a glance.">
      {workspace.demo ? <button className="button button-primary" onClick={onConnect}><Icon name="plug" />Connect probe</button>
        : <button className="button" onClick={workspace.refresh}><Icon name="refresh" />Refresh snapshot</button>}
    </PageHead>
    <Hero workspace={workspace} featured={featured} health={health} monitorCounts={monitorHealth.counts} />
    <div className="stats-grid" aria-label="Monitor totals">
      <Stat icon="monitor" tone="green" title="Total monitors" value={monitors.length} detail={plural(groups.length, 'service group')} href="#/monitors" />
      <Stat icon="check" tone="green" title="Operational" value={monitorHealth.counts.UP} detail="Passing checks" href="#/monitors?state=UP" />
      <Stat icon="alert" tone="red" title="Down" value={monitorHealth.counts.DOWN} detail="Failing checks" href="#/monitors?state=DOWN" />
      <Stat icon="incidents" tone="amber" title="Open incidents" value={active == null ? '—' : active === 200 ? '200+' : active} detail={open.error ? 'Incident data unavailable' : 'Across visible services'} href="#/incidents?state=open" />
    </div>
    <div className="overview-grid">
      <section className="panel monitor-panel">
        <SectionHead title="Monitor status" subtitle={monitors.length > summaryRows.length ? `Showing ${summaryRows.length} of ${monitors.length} monitors` : plural(monitors.length, 'configured monitor')}>
          <a className="button button-small" href="#/monitors">All monitors <Icon name="arrow" /></a>
        </SectionHead>
        <MonitorTable workspace={workspace} monitors={summaryRows} compact />
        {monitors.length > 0 && <div className="section-foot"><HistoryLegend /></div>}
      </section>
      <RecentIncidents workspace={workspace} />
    </div>
  </>;
}
