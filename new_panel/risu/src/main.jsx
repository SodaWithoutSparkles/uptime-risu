import { useEffect, useMemo, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { errorMessage, forgetSession, getSnapshot, probeOrigin, saveConnection, savedConnection } from './api.js';
import { demoIncidents, demoSnapshot } from './demo.js';
import { displayName, resourceIndex, STATES, timeLabel } from './model.js';
import { IncidentDetail, Incidents, Settings, Silences } from './operations.jsx';
import { Overview } from './overview.jsx';
import { useProbe } from './probe.js';
import { Groups, Monitors, ResourceDetail } from './resources.jsx';
import { Brand, Empty, Icon, Modal, PageHead } from './ui.jsx';
import './styles.css';

const navigation = [
  ['overview', 'Overview', 'overview'], ['monitors', 'Monitors', 'monitor'],
  ['groups', 'Service groups', 'groups'], ['incidents', 'Incidents', 'incidents'],
  ['silences', 'Alert silences', 'bell'], ['settings', 'Settings', 'settings'],
];

function parseRoute(hash) {
  const [path, query] = hash.slice(1).split('?');
  const [, section = '', segment] = path.split('/');
  let id;
  try { if (segment) id = decodeURIComponent(segment); } catch { return { section: 'missing' }; }
  const filter = new URLSearchParams(query).get('state');
  if (!section || section === 'overview') return { section: 'overview' };
  if (section === 'monitor' || section === 'group') return id ? { section, id } : { section: 'missing' };
  if (section === 'incidents' && id && !/^[1-9]\d*$/.test(id)) return { section: 'missing' };
  if (navigation.some(([key]) => key === section)) return { section, id, filter };
  return { section: 'missing' };
}

function ConnectDialog({ origin, onConnected, onClose }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [showToken, setShowToken] = useState(false);
  async function submit(event) {
    event.preventDefault();
    if (busy) return;
    const form = new FormData(event.currentTarget);
    const token = form.get('token').trim();
    setBusy(true);
    setError('');
    try {
      let address;
      try { address = probeOrigin(form.get('origin')); }
      catch { throw new Error('Enter an HTTP or HTTPS origin such as https://risu.example.net.'); }
      if (!token) throw new Error('Enter the access token configured on this probe.');
      const connection = { origin: address, token };
      const snapshot = await getSnapshot(connection);
      saveConnection(connection);
      onConnected({ ...connection, snapshot });
    } catch (error) { setError(errorMessage(error)); }
    finally { setBusy(false); }
  }
  return <Modal title="Connect a probe" description="Enter the origin and access token of your Risu daemon." onClose={() => { if (!busy) onClose(); }}>
    <form className="form" onSubmit={submit}>
      <label>Probe origin<input name="origin" type="text" autoFocus required defaultValue={origin} placeholder="https://risu.example.net" autoComplete="off" spellCheck="false" /></label>
      <label>Access token<span className="input-with-button"><input name="token" type={showToken ? 'text' : 'password'} required autoComplete="off" spellCheck="false" />
        <button className="icon-button" type="button" aria-label={showToken ? 'Hide token' : 'Show token'} onClick={() => setShowToken(!showToken)}><Icon name="eye" /></button></span></label>
      {error && <p className="form-error" role="alert">{error}</p>}
      <div className="form-actions"><button type="button" className="button" disabled={busy} onClick={onClose}>Cancel</button>
        <button type="submit" className="button button-primary" disabled={busy}><Icon name="plug" />{busy ? 'Connecting…' : 'Connect probe'}</button></div>
    </form>
  </Modal>;
}

function publicLink(connection, demo) {
  if (demo) return './status.html?demo=1';
  return connection.origin === window.location.origin ? './status.html' : `./status.html?api=${encodeURIComponent(connection.origin)}`;
}

function Nav({ section, connection, name, phase, demo, mobile, onClose, onConnect }) {
  const nav = ([key, title, icon]) => <a className="nav-link" aria-current={section === key ? 'page' : undefined} href={`#/${key}`} key={key} onClick={onClose}>
    <Icon name={icon} /><span>{title}</span>
  </a>;
  const health = demo ? 'Demo workspace' : phase === 'live' ? 'Live connection' : phase === 'polling' ? 'Snapshot updates' : phase === 'connecting' ? 'Connecting' : 'Disconnected';
  return <>
    {mobile && <button type="button" className="nav-backdrop" aria-label="Close navigation" onClick={onClose} />}
    <aside className={`sidebar${mobile ? ' sidebar-open' : ''}`} id="sidebar">
      <a href="#/overview" className="brand-link" aria-label="Risu overview" onClick={onClose}><Brand /></a>
      <nav aria-label="Main navigation">
        <div className="nav-section"><span className="nav-title">WORKSPACE</span>{navigation.slice(0, 4).map(nav)}</div>
        <div className="nav-section"><span className="nav-title">MANAGEMENT</span>{navigation.slice(4).map(nav)}</div>
      </nav>
      <div className="sidebar-bottom">
        <a className="nav-link public-link" href={publicLink(connection, demo)}><Icon name="globe" /><span>Public status</span><Icon name="external" /></a>
        <button type="button" className="probe-card" onClick={() => { onClose(); onConnect(); }}>
          <span className="probe-icon"><Icon name="server" /></span>
          <span className="probe-text"><strong>{name}</strong><small><i className={`connection-dot ${demo || phase === 'live' ? 'dot-green' : phase === 'polling' ? 'dot-neutral' : 'dot-amber'}`} />{health}</small></span>
          <Icon name="chevron" />
        </button>
      </div>
    </aside>
  </>;
}

function PanelView({ workspace, route, onConnect, onDisconnect }) {
  const { section, id, filter } = route;
  if (section === 'overview') return <Overview workspace={workspace} onConnect={onConnect} />;
  if (section === 'monitors') return <Monitors workspace={workspace} initialState={Object.hasOwn(STATES, filter) ? filter : ''} />;
  if (section === 'groups') return <Groups workspace={workspace} />;
  if (section === 'silences') return <Silences workspace={workspace} />;
  if (section === 'settings') return <Settings workspace={workspace} onConnect={onConnect} onDisconnect={onDisconnect} />;
  if (section === 'incidents') return id ? <IncidentDetail workspace={workspace} id={id} />
    : <Incidents workspace={workspace} initialState={['open', 'resolved'].includes(filter) ? filter : ''} />;
  const resource = workspace.resources.get(id);
  if (resource?.kind === section) return <ResourceDetail workspace={workspace} resource={resource} />;
  return <><PageHead title="Page unavailable" /><section className="panel"><Empty title="This view is unavailable" description="The resource may have been removed or may be outside your access scope.">
    <a href="#/overview" className="button"><Icon name="back" />Back to overview</a>
  </Empty></section></>;
}

function App() {
  const [connection, setConnection] = useState(savedConnection);
  const [epoch, setEpoch] = useState(0);
  const [hash, setHash] = useState(window.location.hash);
  const [mobile, setMobile] = useState(false);
  const [connecting, setConnecting] = useState(false);
  const [now, setNow] = useState(Date.now);
  const [revision, setRevision] = useState(0);
  const [sampleIncidents, setSampleIncidents] = useState(demoIncidents);
  const [sampleSilences, setSampleSilences] = useState([]);
  const remote = useProbe(connection);
  const demo = connection.token === null;
  const snapshot = demo ? demoSnapshot : remote.snapshot;
  const resources = useMemo(() => resourceIndex(snapshot), [snapshot?.groups, snapshot?.monitors]);
  const route = parseRoute(hash);
  const active = route.section === 'monitor' ? 'monitors' : route.section === 'group' ? 'groups' : route.section;
  const crumb = navigation.find(([key]) => key === active)?.[1] || 'Unavailable';
  const detail = resources.get(route.id);

  useEffect(() => {
    const onHash = () => {
      setHash(window.location.hash);
      setMobile(false);
      window.scrollTo(0, 0);
    };
    window.addEventListener('hashchange', onHash);
    const timer = setInterval(() => setNow(Date.now()), 15_000);
    return () => { window.removeEventListener('hashchange', onHash); clearInterval(timer); };
  }, []);
  useEffect(() => { document.title = `${detail ? displayName(detail) : crumb} · Risu`; }, [detail, crumb]);
  useEffect(() => { if (remote.phase === 'denied') forgetSession(); }, [remote.phase]);

  const workspace = {
    key: demo ? 'demo' : `${connection.origin}:${epoch}`, demo, connection, snapshot, resources, now,
    lastSync: remote.lastSync, revision: remote.revision + revision, sampleIncidents, setSampleIncidents,
    sampleSilences, setSampleSilences, refresh: remote.refresh, changed: () => setRevision(value => value + 1),
  };
  function disconnect() {
    forgetSession();
    setConnection({ origin: connection.origin, token: null });
    setEpoch(value => value + 1);
  }
  function connected(next) {
    setConnection(next);
    setConnecting(false);
    setEpoch(value => value + 1);
  }
  const openConnection = () => setConnecting(true);
  return <div className="app-shell">
    <a className="skip" href="#main-content" onClick={event => { event.preventDefault(); document.querySelector('#main-content')?.focus(); }}>Skip to content</a>
    <Nav section={active} connection={connection} name={snapshot?.probe.name || snapshot?.probe.id || 'Risu probe'} phase={remote.phase}
      demo={demo} mobile={mobile} onClose={() => setMobile(false)} onConnect={openConnection} />
    <div className="app-body">
      <header className="topbar">
        <div className="breadcrumbs">
          <button type="button" className="icon-button mobile-menu" aria-label="Open navigation" aria-controls="sidebar" aria-expanded={mobile} onClick={() => setMobile(true)}><Icon name="menu" /></button>
          <span className="breadcrumb-home">Workspace</span><Icon name="chevron" /><span>{crumb}</span>
        </div>
        <div className="top-actions">
          <span className={`connection-chip${demo ? ' demo-chip' : ''}`} title={remote.lastSync && !demo ? `Last synced ${timeLabel(remote.lastSync)}` : undefined}>
            <i className={`connection-dot ${demo ? 'dot-demo' : remote.phase === 'live' ? 'dot-green' : remote.phase === 'polling' ? 'dot-neutral' : 'dot-amber'}`} />
            {demo ? 'Demo mode' : remote.phase === 'live' ? 'Live' : remote.phase === 'polling' ? 'Snapshot mode' : remote.phase === 'connecting' ? 'Connecting' : 'Disconnected'}
          </span>
          {demo ? <button className="icon-button top-icon" aria-label="Probe connection settings" onClick={openConnection}><Icon name="settings" /></button>
            : <button className="icon-button top-icon" aria-label="Refresh probe" onClick={remote.refresh}><Icon name="refresh" /></button>}
        </div>
      </header>
      <main className="main" id="main-content" tabIndex="-1">
        {snapshot && remote.issue && !demo && <div className="connection-notice" role="status"><Icon name="alert" />{remote.issue} Showing the last snapshot from {timeLabel(remote.lastSync)}.</div>}
        {snapshot ? <PanelView key={`${epoch}:${hash}`} workspace={workspace} route={route} onConnect={openConnection} onDisconnect={disconnect} />
          : <><PageHead title={crumb} />
            <section className="panel"><Empty icon="plug" title={remote.phase === 'connecting' ? 'Connecting to probe' : 'Probe connection unavailable'} description={remote.issue || connection.origin}>
              <button className="button button-primary" onClick={openConnection}><Icon name="plug" />Connect probe</button>
              <button className="button" onClick={disconnect}>Open demo</button>
            </Empty></section></>}
        <footer className="footer"><span><Icon name="pulse" /> Risu Uptime</span><span>{demo ? 'Sample data' : remote.lastSync ? `Last synced ${timeLabel(remote.lastSync)}` : ''}</span></footer>
      </main>
    </div>
    {connecting && <ConnectDialog origin={connection.origin} onConnected={connected} onClose={() => setConnecting(false)} />}
  </div>;
}

createRoot(document.getElementById('root')).render(<App />);
