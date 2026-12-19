import { useState } from 'react';
import { acknowledge, createSilence, deleteSilence, errorMessage, incident, silences, warnings } from './api.js';
import { demoWarnings } from './demo.js';
import { dateLabel, displayName, duration, humanize, plural, resourceLink } from './model.js';
import { useIncidents } from './overview.jsx';
import { Empty, Icon, Modal, PageHead, QueryMessage, ResourceName, SectionHead, useQuery } from './ui.jsx';

const silenceDurations = [['15m', '15 minutes'], ['1h', '1 hour'], ['4h', '4 hours'], ['24h', '1 day'], ['168h', '7 days']];

function IncidentTag({ row }) {
  return <span className={`incident-tag ${row.open ? 'tag-open' : 'tag-resolved'}`}>{row.open ? 'Open' : 'Resolved'}</span>;
}

export function Incidents({ workspace, initialState }) {
  const [filter, setFilter] = useState(initialState || '');
  const query = useIncidents(workspace, { status: filter, limit: 200 });
  const count = query.data?.incidents.length;
  return <>
    <PageHead title="Incidents" subtitle="Review outages and track investigation and recovery." />
    <section className="panel">
      <SectionHead title="Incident log" subtitle={count == null ? undefined : count === 200 ? 'Showing the latest 200 incidents' : plural(count, 'incident')}>
        <div className="segmented" aria-label="Incident state">{[['', 'All'], ['open', 'Open'], ['resolved', 'Resolved']].map(([value, label]) =>
          <button key={value} type="button" aria-pressed={filter === value} onClick={() => setFilter(value)}>{label}</button>)}</div>
      </SectionHead>
      <QueryMessage query={query} empty={count === 0 && 'No incidents in this view'} icon="check">
        <div className="table-scroll"><table><thead><tr><th>Service</th><th>Status</th><th>Opened</th><th>Duration</th><th>Cause</th><th><span className="sr-only">Details</span></th></tr></thead>
          <tbody>{query.data?.incidents.map(row => <tr key={row.id}>
            <td><ResourceName resource={workspace.resources.get(row.resource.id) || row.resource} href={`#/incidents/${row.id}`} /></td>
            <td><IncidentTag row={row} /></td><td>{dateLabel(row.opened_at)}</td><td>{duration(row.duration_seconds)}</td>
            <td>{row.cause || humanize(row.result_class)}</td><td className="row-jump"><a className="row-link" href={`#/incidents/${row.id}`} aria-label={`Open incident ${row.id}`}><Icon name="chevron" /></a></td>
          </tr>)}</tbody>
        </table></div>
      </QueryMessage>
    </section>
  </>;
}

export function IncidentDetail({ workspace, id }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [acknowledgedAt, setAcknowledgedAt] = useState(null);
  const query = useQuery(JSON.stringify([workspace.key, 'incident', id]), signal => workspace.demo
    ? workspace.sampleIncidents.find(row => row.id === Number(id)) || { missing: true }
    : incident(workspace.connection, id, signal), workspace.revision);
  const row = query.data?.resource && acknowledgedAt && !query.data.acknowledged_at
    ? { ...query.data, acknowledged_at: acknowledgedAt } : query.data;
  const resource = row?.resource && workspace.resources.get(row.resource.id);
  async function confirm() {
    setBusy(true);
    setError('');
    try {
      const next = workspace.demo ? { ...row, acknowledged_at: new Date().toISOString() } : await acknowledge(workspace.connection, row.id);
      setAcknowledgedAt(next.acknowledged_at);
      if (workspace.demo) workspace.setSampleIncidents(rows => rows.map(item => item.id === row.id ? next : item));
      workspace.changed();
    } catch (error) { setError(errorMessage(error)); }
    finally { setBusy(false); }
  }
  return <>
    <a className="back-link" href="#/incidents"><Icon name="back" />Incidents</a>
    <PageHead title={resource ? displayName(resource) : `Incident ${id}`} subtitle={`Incident #${id}`}>
      {row && !row.missing && <IncidentTag row={row} />}
    </PageHead>
    <section className="panel">
      <SectionHead title="Incident details">
        {row?.open && !row.acknowledged_at && <button className="button button-primary" onClick={confirm} disabled={busy}><Icon name="check" />{busy ? 'Acknowledging…' : 'Acknowledge'}</button>}
      </SectionHead>
      <QueryMessage query={query} empty={row?.missing && 'Incident not found'}>
        {row && !row.missing && <div className="panel-inner">
          {error && <p role="alert" className="form-error">{error}</p>}
          <dl className="detail-list incident-facts">
            <div><dt>Service</dt><dd>{resource ? <a className="text-link" href={resourceLink(resource.kind, resource.id)}>{displayName(resource)}</a> : row.resource.id}</dd></div>
            <div><dt>Opened</dt><dd>{dateLabel(row.opened_at)}</dd></div>
            <div><dt>Resolved</dt><dd>{dateLabel(row.resolved_at)}</dd></div>
            <div><dt>Duration</dt><dd>{duration(row.duration_seconds)}</dd></div>
            <div><dt>Acknowledged</dt><dd>{dateLabel(row.acknowledged_at)}</dd></div>
            <div><dt>Result class</dt><dd>{humanize(row.result_class)}</dd></div>
            <div><dt>Incident class</dt><dd>{humanize(row.class)}</dd></div>
            <div><dt>Cause</dt><dd>{row.cause || '—'}</dd></div>
          </dl>
        </div>}
      </QueryMessage>
    </section>
  </>;
}

function SilenceDialog({ workspace, onClose }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  async function submit(event) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const resource = workspace.resources.get(form.get('resource'));
    if (!resource || busy) return;
    const reason = form.get('reason').trim();
    if (new TextEncoder().encode(reason).length > 200) {
      setError('Enter a reason of 200 bytes or fewer.');
      return;
    }
    const durationValue = form.get('duration');
    setBusy(true);
    setError('');
    try {
      if (workspace.demo) {
        const amount = Number.parseInt(durationValue, 10);
        const millis = amount * (durationValue.endsWith('m') ? 60_000 : 3_600_000);
        workspace.setSampleSilences(rows => [{ id: Date.now(), resource: { kind: resource.kind, id: resource.id },
          created_at: new Date().toISOString(), until: new Date(Date.now() + millis).toISOString(), reason, active: true }, ...rows]);
      } else {
        await createSilence(workspace.connection, { kind: resource.kind, resource: resource.id, duration: durationValue, reason });
      }
      workspace.changed();
      onClose();
    } catch (error) { setError(errorMessage(error)); }
    finally { setBusy(false); }
  }
  return <Modal title="Create alert silence" description="Pause notifications for one monitor or group for a set duration." onClose={() => { if (!busy) onClose(); }}>
    <form className="form" onSubmit={submit}>
      <label>Service<select name="resource" required defaultValue=""><option value="" disabled>Select a service</option>
        {[...workspace.resources.values()].map(row => <option key={row.id} value={row.id}>{displayName(row)} ({row.kind})</option>)}
      </select></label>
      <label>Duration<select name="duration" defaultValue="1h">{silenceDurations.map(([value, label]) => <option key={value} value={value}>{label}</option>)}</select></label>
      <label>Reason <span className="muted">(optional)</span><textarea name="reason" rows="3" maxLength={200} /></label>
      {error && <p role="alert" className="form-error">{error}</p>}
      <div className="form-actions"><button className="button" type="button" onClick={onClose} disabled={busy}>Cancel</button>
        <button className="button button-primary" type="submit" disabled={busy}>{busy ? 'Creating…' : 'Create silence'}</button></div>
    </form>
  </Modal>;
}

function RemoveSilence({ workspace, row, onClose }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  async function remove() {
    setBusy(true);
    setError('');
    try {
      if (workspace.demo) workspace.setSampleSilences(rows => rows.filter(item => item.id !== row.id));
      else await deleteSilence(workspace.connection, row.id);
      workspace.changed();
      onClose();
    } catch (error) { setError(errorMessage(error)); }
    finally { setBusy(false); }
  }
  const resource = workspace.resources.get(row.resource.id);
  return <Modal title="Remove alert silence?" description={`This ends the silence for ${resource ? displayName(resource) : row.resource.id}.`} onClose={() => { if (!busy) onClose(); }}>
    {error && <p role="alert" className="form-error">{error}</p>}
    <div className="form-actions"><button className="button" onClick={onClose} disabled={busy}>Cancel</button>
      <button className="button button-danger" onClick={remove} disabled={busy}>{busy ? 'Removing…' : 'Remove silence'}</button></div>
  </Modal>;
}

export function Silences({ workspace }) {
  const [active, setActive] = useState(true);
  const [creating, setCreating] = useState(false);
  const [removing, setRemoving] = useState(null);
  const query = useQuery(JSON.stringify([workspace.key, 'silences', active]), signal => {
    if (!workspace.demo) return silences(workspace.connection, active, signal);
    const rows = workspace.sampleSilences.map(row => ({ ...row, active: Date.parse(row.until) > Date.now() }));
    return { silences: active ? rows.filter(row => row.active) : rows };
  }, workspace.revision);
  return <>
    <PageHead title="Alert silences" subtitle="Temporarily pause alert delivery during maintenance." />
    <section className="panel">
      <SectionHead title="Notification silences">
        <div className="filters"><div className="segmented" aria-label="Silence state">
          <button type="button" aria-pressed={active} onClick={() => setActive(true)}>Active</button>
          <button type="button" aria-pressed={!active} onClick={() => setActive(false)}>All</button>
        </div>{query.data && workspace.resources.size > 0 && <button className="button button-primary" onClick={() => setCreating(true)}><Icon name="plus" />New silence</button>}</div>
      </SectionHead>
      <QueryMessage query={query} empty={query.data?.silences.length === 0 && (active ? 'No active silences' : 'No silences recorded')} icon="bell">
        <div className="table-scroll"><table><thead><tr><th>Service</th><th>Status</th><th>Ends</th><th>Reason</th><th><span className="sr-only">Actions</span></th></tr></thead>
          <tbody>{query.data?.silences.map(row => <tr key={row.id}>
            <td><ResourceName resource={workspace.resources.get(row.resource.id) || row.resource} href={workspace.resources.has(row.resource.id) ? resourceLink(row.resource.kind, row.resource.id) : undefined} /></td>
            <td><span className={`incident-tag ${row.active ? 'tag-resolved' : 'tag-neutral'}`}>{row.active ? 'Active' : 'Expired'}</span></td>
            <td>{dateLabel(row.until)}</td><td>{row.reason || '—'}</td><td className="row-jump"><button className="icon-button" aria-label={`Remove silence ${row.id}`} onClick={() => setRemoving(row)}><Icon name="trash" /></button></td>
          </tr>)}</tbody>
        </table></div>
      </QueryMessage>
    </section>
    {creating && <SilenceDialog workspace={workspace} onClose={() => setCreating(false)} />}
    {removing && <RemoveSilence workspace={workspace} row={removing} onClose={() => setRemoving(null)} />}
  </>;
}

export function Settings({ workspace, onConnect, onDisconnect }) {
  const query = useQuery(`${workspace.key}:warnings`, signal => workspace.demo
    ? { warnings: demoWarnings } : warnings(workspace.connection, signal), workspace.revision);
  return <>
    <PageHead title="Settings" subtitle="Manage this browser’s probe connection and review configuration warnings." />
    <section className="panel">
      <SectionHead title="Probe connection" />
      <div className="panel-inner settings-connection">
        <dl className="detail-list">
          <div><dt>Current probe</dt><dd>{workspace.snapshot.probe.name || workspace.snapshot.probe.id}</dd></div>
          <div><dt>API origin</dt><dd>{workspace.demo ? 'Demo workspace' : workspace.connection.origin}</dd></div>
        </dl>
        <div className="form-actions">
          {!workspace.demo && <button className="button" onClick={onDisconnect}>Disconnect</button>}
          <button className="button button-primary" onClick={onConnect}><Icon name="plug" />{workspace.demo ? 'Connect probe' : 'Change connection'}</button>
        </div>
      </div>
    </section>
    <section className="panel">
      <SectionHead title="Configuration warnings" />
      <QueryMessage query={query} empty={query.data?.warnings.length === 0 && 'No configuration warnings'} icon="check">
        <ul className="warnings-list">{query.data?.warnings.map((row, index) => <li key={`${row.id}-${row.path}-${index}`}>
          <span className="activity-icon tone-amber"><Icon name="alert" /></span>
          <div><strong>{row.message}</strong><p>{[row.id, row.path, row.resource].filter(Boolean).join(' · ')}</p></div>
          {row.suppressed && <span className="incident-tag tag-neutral">Suppressed</span>}
        </li>)}</ul>
      </QueryMessage>
    </section>
  </>;
}
