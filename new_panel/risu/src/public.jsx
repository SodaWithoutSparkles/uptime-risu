import { useEffect, useMemo, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { errorMessage, getSnapshot, history, incidents, probeOrigin } from './api.js';
import { demoHistory, demoIncidents, demoPublicSnapshot } from './demo.js';
import { dateLabel, displayName, healthSummary, plural, resourceIndex, stateInfo } from './model.js';
import { HistoryPanel, ResourceIncidents } from './resources.jsx';
import { Brand, Empty, Icon, PageHead, ResourceName, SectionHead, Status, useQuery } from './ui.jsx';
import './styles.css';

const params = new URLSearchParams(window.location.search);
const demo = params.get('demo') === '1';
let origin;
let addressError;
try { origin = probeOrigin(params.get('api') || ''); }
catch { addressError = new Error('The public status link contains an invalid probe origin.'); }
const connection = { origin, token: null };
const link = id => `#/service/${encodeURIComponent(id)}`;

function selection() {
  try { return decodeURIComponent(window.location.hash.match(/^#\/service\/(.+)$/)?.[1] || ''); }
  catch { return ''; }
}

function PublicDetails({ resource, index, generatedAt, revision }) {
  const [hours, setHours] = useState(24);
  const query = useQuery(JSON.stringify([resource.id, hours]), signal => {
    const options = { kind: resource.kind, id: resource.id, hours, publicView: true, signal,
      now: Date.parse(generatedAt) || Date.now() };
    return demo ? demoHistory(options) : history(connection, options);
  }, revision);
  const log = useQuery(resource.id, signal => demo ? {
    incidents: demoIncidents.filter(row => row.resource.id === resource.id).map(row => ({
      id: row.id, state: row.open ? 'open' : 'resolved', opened_at: row.opened_at,
      resolved_at: row.resolved_at, duration_s: row.duration_seconds,
    })),
  } : incidents(connection, { id: resource.id, publicView: true, limit: 12, signal }), revision);
  return <>
    <a href="#/" className="back-link"><Icon name="back" />All services</a>
    <PageHead title={displayName(resource)}><Status state={resource.state} /></PageHead>
    <HistoryPanel query={query} hours={hours} setHours={setHours} />
    {!!resource.children?.length && <section className="panel"><SectionHead title="Group members" />
      <ul className="member-list public-list">{resource.children.map(id => index.get(id)).filter(Boolean).map(child => <li key={child.id}>
        <ResourceName resource={child} href={link(child.id)} subtitle={false} /><Status state={child.state} />
      </li>)}</ul>
    </section>}
    <ResourceIncidents query={log} publicView />
  </>;
}

function PublicPage() {
  const [id, setID] = useState(selection);
  const [revision, setRevision] = useState(0);
  const query = useQuery(addressError ? null : 'public-probe', signal => demo ? demoPublicSnapshot : getSnapshot(connection, { publicView: true, signal }), revision);
  const snapshot = query.data;
  const index = useMemo(() => resourceIndex(snapshot), [snapshot]);
  const resource = index.get(id);
  const health = snapshot && healthSummary(index.values());
  const error = addressError || query.error;
  useEffect(() => {
    const changed = () => { setID(selection()); window.scrollTo(0, 0); };
    window.addEventListener('hashchange', changed);
    const timer = demo ? null : setInterval(() => setRevision(value => value + 1), 60_000);
    return () => { window.removeEventListener('hashchange', changed); clearInterval(timer); };
  }, []);
  return <div className="public-shell">
    <header className="public-top"><a href="#/" aria-label="Risu public status home"><Brand /></a>
      {demo ? <span className="connection-chip demo-chip"><i className="connection-dot dot-demo" />Demo mode</span> : <span className="label-chip">Public status</span>}
    </header>
    <main className="public-main">
      {error ? <><PageHead title="Public status" /><section className="panel"><Empty icon="alert" title="Status is unavailable"
        description={error.status === 404 ? 'This probe does not have a public status page enabled.' : errorMessage(error)}>
        <button className="button" onClick={() => setRevision(value => value + 1)}><Icon name="refresh" />Try again</button>
      </Empty></section></> : !snapshot ? <div className="loading" role="status">Loading service status…</div>
        : resource ? <PublicDetails key={id} resource={resource} index={index} generatedAt={snapshot.generated_at} revision={revision} />
          : id ? <section className="panel"><Empty title="Service unavailable" description="This service is unavailable on the public status page."><a className="button" href="#/">All services</a></Empty></section>
            : <>
              <PageHead title="Public status" subtitle={snapshot.probe.name || snapshot.probe.id} />
              <section className="health-hero public-hero" aria-label="Current service health"><div className="health-content">
                <div className="eyebrow hero-eyebrow"><span className={`signal signal-${stateInfo(health.state).tone}`} />SERVICE HEALTH</div>
                <h2>{health.title}</h2><p>{health.description}</p>
              </div></section>
              <section className="panel"><SectionHead title="Published services" subtitle={plural(index.size, 'service')} />
                {index.size ? <ul className="member-list public-list">{[...index.values()].map(row => <li key={row.id}>
                  <ResourceName resource={row} href={link(row.id)} subtitle={false} /><Status state={row.state} />
                  <a className="row-link" href={link(row.id)} aria-label={`View ${displayName(row)} status`}><Icon name="chevron" /></a>
                </li>)}</ul> : <Empty title="No published services" />}
              </section>
            </>}
      <footer className="footer"><span><Icon name="pulse" /> Risu Uptime</span>{snapshot && <span>Updated {dateLabel(snapshot.generated_at)}</span>}</footer>
    </main>
  </div>;
}

createRoot(document.getElementById('root')).render(<PublicPage />);
