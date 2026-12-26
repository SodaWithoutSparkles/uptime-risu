import { useDeferredValue, useEffect, useMemo, useRef, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { bulkPublicHistory, errorMessage, getSnapshot, history, incidents, probeOrigin } from './api.js';
import { demoHistory, demoIncidents, demoPublicBulkHistory, demoPublicSnapshot } from './demo.js';
import { dateLabel, displayName, duration, fitBarCount, healthSummary, historyBuckets, historyGroupings, HOUR, indexParents, inferIntervalMs, percentage, plural, publicHistoryRanges, resourceIndex, sliceAvailability, stateInfo } from './model.js';
import { HistoryPanel, ResourceIncidents } from './resources.jsx';
import { Brand, Empty, HistoryLegend, HistoryStrip, Icon, PageHead, ResourceName, Search, SectionHead, StateFilter, Status, useQuery } from './ui.jsx';
import './styles.css';

const HISTORY_CONCURRENCY = 6;
const MAX_AUTO_BARS = 40;
const MAX_FIXED_BARS = 48;
const WINDOW_PRESETS = { 1: '1h', 6: '6h', 24: '24h', 168: '7d', 720: '30d' };

const params = new URLSearchParams(window.location.search);
const demo = params.get('demo') === '1';
let origin;
let addressError;
try { origin = probeOrigin(params.get('api') || ''); }
catch { addressError = new Error('The public status link contains an invalid probe origin.'); }
const connection = { origin, token: null };
const link = id => `#/service/${encodeURIComponent(id)}`;

const shortAge = (ms, now) => {
  const seconds = Math.max(0, Math.round((now - ms) / 1_000));
  return seconds < 60 ? 'now' : `${duration(seconds)} ago`;
};

function selection() {
  try { return decodeURIComponent(window.location.hash.match(/^#\/service\/(.+)$/)?.[1] || ''); }
  catch { return ''; }
}

// Use the cached bulk endpoint; fall back to per-resource calls only on 404 (older probe).
function usePublicHistories(snapshot, index, fetchHours, revision, retryTick) {
  const [entries, setEntries] = useState({});
  const entriesRef = useRef(entries);
  entriesRef.current = entries;

  useEffect(() => {
    if (!snapshot || !index.size) return;
    const now = Date.parse(snapshot.generated_at) || Date.now();
    const todo = [...index.values()].filter(row => {
      const prev = entriesRef.current[row.id];
      if (!prev) return true;
      if (prev.revision !== revision || prev.fetchedHours < fetchHours) return true;
      return Boolean(prev.error) && prev.retryTick !== retryTick;
    });
    if (!todo.length) return;

    const controller = new AbortController();
    async function loadPerResource() {
      let cursor = 0;
      async function worker() {
        while (!controller.signal.aborted && cursor < todo.length) {
          const resource = todo[cursor];
          cursor += 1;
          const options = { kind: resource.kind, id: resource.id, hours: fetchHours, publicView: true, signal: controller.signal, now };
          try {
            const data = await history(connection, options);
            if (!controller.signal.aborted) {
              setEntries(prev => ({ ...prev, [resource.id]: { data, fetchedHours: fetchHours, revision, retryTick } }));
            }
          } catch (error) {
            if (!controller.signal.aborted) {
              setEntries(prev => ({ ...prev, [resource.id]: { error, fetchedHours: fetchHours, revision, retryTick } }));
            }
          }
        }
      }
      await Promise.all(Array.from({ length: Math.min(HISTORY_CONCURRENCY, todo.length) }, worker));
    }

    (async () => {
      try {
        const doc = await (demo
          ? demoPublicBulkHistory(fetchHours)
          : bulkPublicHistory(connection, { window: WINDOW_PRESETS[fetchHours] || '24h', signal: controller.signal }));
        if (controller.signal.aborted) return;
        const next = {};
        for (const row of index.values()) {
          const item = doc.items?.[row.id];
          next[row.id] = item
            ? { data: { ...item, window: doc.window }, fetchedHours: fetchHours, revision, retryTick }
            : { error: new Error('History unavailable'), fetchedHours: fetchHours, revision, retryTick };
        }
        setEntries(prev => ({ ...prev, ...next }));
      } catch (error) {
        if (controller.signal.aborted) return;
        if (!demo && error?.status === 404) {
          await loadPerResource();
          return;
        }
        const failed = {};
        for (const row of todo) {
          failed[row.id] = { error, fetchedHours: fetchHours, revision, retryTick };
        }
        setEntries(prev => ({ ...prev, ...failed }));
      }
    })();

    return () => controller.abort();
  }, [snapshot, index, fetchHours, revision, retryTick]);

  return entries;
}

function summarizeHistory(entry, rangeHours, bucketMode, childStepMs, barWidth) {
  if (!entry || entry.fetchedHours < rangeHours) return { status: 'loading' };
  if (entry.error) {
    const label = entry.error.status === 422 ? 'Range too large' : entry.error.status === 503 ? 'History busy' : 'History unavailable';
    return { status: 'error', label, title: errorMessage(entry.error) };
  }
  const data = entry.data;
  if (data.truncated) {
    return { status: 'error', label: 'Too many transitions', title: 'This service exceeded the transition limit for this window.' };
  }
  const winStart = Date.parse(data.window.from);
  const winEnd = Date.parse(data.window.to);
  const rangeFrom = Math.max(winStart, winEnd - rangeHours * HOUR);
  const autoBars = fitBarCount(barWidth, { max: MAX_AUTO_BARS });
  const fixedBars = fitBarCount(barWidth, { max: MAX_FIXED_BARS });
  let options;
  if (bucketMode === 'auto') {
    options = { from: rangeFrom, to: winEnd, maxBars: autoBars };
  } else if (bucketMode === 'finest') {
    const stepMs = data.interval_ms || inferIntervalMs(data.results) || childStepMs || 0;
    const latestResult = data.results?.length
      ? Math.max(...data.results.map(row => Date.parse(row.at)).filter(Number.isFinite))
      : 0;
    const anchorEnd = latestResult > rangeFrom ? latestResult : winEnd;
    options = stepMs > 0
      ? { from: rangeFrom, to: winEnd, bucketMs: stepMs, anchorEnd, maxBars: autoBars }
      : { from: rangeFrom, to: winEnd, maxBars: autoBars };
  } else if (bucketMode === '86400000') {
    options = { from: rangeFrom, to: winEnd, calendarDay: true, maxBars: fixedBars };
  } else {
    options = { from: rangeFrom, to: winEnd, bucketMs: Number(bucketMode), maxBars: fixedBars };
  }
  const bins = historyBuckets(data, options);
  const spanFrom = bins[0]?.from ?? rangeFrom;
  const spanTo = bins.at(-1)?.to ?? winEnd;
  const availability = sliceAvailability(data, spanFrom, spanTo);
  const downsampled = Boolean(data.downsampled);
  return {
    status: 'ready',
    bins,
    availability,
    startLabel: shortAge(spanFrom, winEnd),
    endLabel: shortAge(spanTo, winEnd),
    downsampled,
    bucketSeconds: data.interval_bucket_seconds,
    capped: bucketMode !== 'auto' && bucketMode !== 'finest' && spanFrom > rangeFrom + (Number(bucketMode) || 0),
  };
}

function PublicBranch({ resource, index, matches, summaries, depth = 0, searching, ancestors }) {
  const [expanded, setExpanded] = useState(true);
  const group = resource.kind === 'group';
  const nextAncestors = new Set(ancestors);
  nextAncestors.add(resource.id);
  const children = (resource.children || []).filter(id => matches.has(id) && index.has(id) && !nextAncestors.has(id));
  const open = searching || expanded;
  const summary = summaries.get(resource.id);
  return <li className="tree-branch">
    <div className="tree-row public-tree-row">
      <div className="public-name-slot">
        {group && children.length
          ? <button type="button" className={`icon-button tree-toggle${open ? ' expanded' : ''}`}
            aria-label={`${open ? 'Collapse' : 'Expand'} ${displayName(resource)}`} aria-expanded={open}
            onClick={() => setExpanded(!open)} disabled={searching}><Icon name="chevron" /></button>
          : <span className="tree-toggle" />}
        <ResourceName resource={resource} href={link(resource.id)} />
      </div>
      <div className="public-bar-slot">
        {summary?.status === 'ready' && summary.bins.length > 0 ? <>
          <HistoryStrip bins={summary.bins} pills />
          <div className="public-bar-labels">
            <span>{summary.startLabel}</span>
            <span>{summary.downsampled ? `~${duration(summary.bucketSeconds)} res · ` : summary.capped ? `Latest ${summary.bins.length} · ` : ''}{summary.endLabel}</span>
          </div>
        </> : summary?.status === 'error'
          ? <span className="public-bar-note" title={summary.title}>{summary.label}</span>
          : <span className="public-bar-note">{summary?.status === 'ready' ? 'No history yet' : 'Loading history…'}</span>}
      </div>
      <span className="public-uptime numeric" title={summary?.availability != null ? 'Availability across displayed bars' : undefined}>
        {summary?.status === 'ready' ? percentage(summary.availability) : '—'}
      </span>
      <div className="public-status-slot"><Status state={resource.state} /></div>
    </div>
    {group && open && (children.length > 0 || resource.withheld_children > 0) && <ul className="tree-list nested" aria-label={`${displayName(resource)} members`}>
      {children.map(id => <PublicBranch key={id} resource={index.get(id)} index={index} matches={matches}
        summaries={summaries} depth={depth + 1} searching={searching} ancestors={nextAncestors} />)}
      {resource.withheld_children > 0 && <li className="tree-withheld"><Icon name="lock" />{plural(resource.withheld_children, 'unpublished member')}</li>}
    </ul>}
  </li>;
}

function PublicTree({ snapshot, index, rangeHours, onRangeChange, bucketMode, setBucketMode, entries, onRetryFailed }) {
  const [search, setSearch] = useState('');
  const [state, setState] = useState('');
  const [barWidth, setBarWidth] = useState(0);
  const panelRef = useRef(null);
  const query = useDeferredValue(search.trim().toLowerCase());
  const { groups, monitors } = snapshot;
  const parents = useMemo(() => indexParents(groups), [groups]);

  useEffect(() => {
    const panel = panelRef.current;
    if (!panel) return;
    const measure = () => {
      const widths = [...panel.querySelectorAll('.public-bar-slot')].map(el => el.clientWidth).filter(w => w > 0);
      if (widths.length) setBarWidth(Math.round(Math.min(...widths)));
    };
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(panel);
    return () => observer.disconnect();
  }, [index.size, query, state]);

  const matches = useMemo(() => {
    const matched = new Set();
    const visiting = new Set();
    const done = new Set();
    function visit(resource) {
      if (done.has(resource.id)) return matched.has(resource.id);
      if (visiting.has(resource.id)) return false;
      visiting.add(resource.id);
      const own = (!state || resource.state === state) && [displayName(resource), resource.id].some(field => field?.toLowerCase().includes(query));
      const childMatch = (resource.children || []).map(id => index.get(id)).filter(Boolean).map(visit);
      visiting.delete(resource.id);
      done.add(resource.id);
      if (own || childMatch.some(Boolean)) matched.add(resource.id);
      return matched.has(resource.id);
    }
    for (const resource of index.values()) visit(resource);
    return matched;
  }, [index, query, state]);

  const summaries = useMemo(() => {
    const nativeSteps = new Map();
    for (const monitor of monitors) {
      const data = entries[monitor.id]?.data;
      const step = data?.interval_ms || inferIntervalMs(data?.results);
      if (step > 0) nativeSteps.set(monitor.id, step);
    }
    const groupStep = (id, seen = new Set()) => {
      if (nativeSteps.has(id)) return nativeSteps.get(id);
      const node = index.get(id);
      if (!node?.children?.length || seen.has(id)) return 0;
      seen.add(id);
      let best = 0;
      for (const child of node.children) {
        const step = groupStep(child, seen);
        if (step > 0 && (!best || step < best)) best = step;
      }
      return best;
    };
    const out = new Map();
    for (const resource of index.values()) {
      const childStep = resource.kind === 'group' ? groupStep(resource.id) : 0;
      out.set(resource.id, summarizeHistory(entries[resource.id], rangeHours, bucketMode, childStep, barWidth));
    }
    return out;
  }, [index, monitors, entries, rangeHours, bucketMode, barWidth]);

  const failedCount = [...summaries.values()].filter(row => row.status === 'error').length;
  const roots = [...groups, ...monitors].filter(row => !parents.has(row.id) && matches.has(row.id));
  const subtitle = groups.length ? `${plural(groups.length, 'group')} · ${plural(monitors.length, 'monitor')}` : plural(monitors.length, 'monitor');

  return <section className="panel" ref={panelRef}>
    <SectionHead title="Service tree" subtitle={subtitle}>
      <div className="filters">
        <Search value={search} onChange={setSearch} placeholder="Search services" />
        <StateFilter value={state} onChange={setState} />
        <select className="control" aria-label="History window" value={rangeHours} onChange={event => onRangeChange(Number(event.target.value))}>
          {publicHistoryRanges.map(([value, label]) => <option key={value} value={value}>{label}</option>)}
        </select>
        <select className="control" aria-label="Group bars by" value={bucketMode} onChange={event => setBucketMode(event.target.value)}>
          {historyGroupings.map(([value, label]) => <option key={value} value={value}>{label}</option>)}
        </select>
      </div>
    </SectionHead>
    {roots.length
      ? <ul className="tree-list tree-roots">{roots.map(row => <PublicBranch key={row.id} resource={index.get(row.id)} index={index}
        matches={matches} summaries={summaries} searching={Boolean(query || state)} ancestors={new Set()} />)}</ul>
      : <Empty icon="groups" title={query || state ? 'No matching services' : 'No published services'} />}
    {index.size > 0 && <div className="section-foot public-tree-foot">
      <HistoryLegend />
      <span className="muted public-foot-note">
        {failedCount > 0
          ? <button type="button" className="text-link public-retry" onClick={onRetryFailed}>Retry {plural(failedCount, 'failed row')}</button>
          : 'Mixed bars show each state’s share of the bucket'}
      </span>
    </div>}
  </section>;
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
  const [rangeHours, setRangeHours] = useState(24);
  const [bucketMode, setBucketMode] = useState('auto');
  const [retryTick, setRetryTick] = useState(0);
  const [sync, setSync] = useState({ revision: 0, fetchHours: 24 });
  const rangeRef = useRef(rangeHours);
  rangeRef.current = rangeHours;

  const query = useQuery(addressError ? null : 'public-probe', signal => demo ? demoPublicSnapshot : getSnapshot(connection, { publicView: true, signal }), sync.revision);
  const snapshot = query.data;
  const index = useMemo(() => resourceIndex(snapshot), [snapshot]);
  const entries = usePublicHistories(snapshot, index, sync.fetchHours, sync.revision, retryTick);
  const resource = index.get(id);
  const health = snapshot && healthSummary(index.values());
  const error = addressError || query.error;

  useEffect(() => {
    const changed = () => { setID(selection()); window.scrollTo(0, 0); };
    window.addEventListener('hashchange', changed);
    const timer = demo ? null : setInterval(() => {
      setSync(prev => ({ revision: prev.revision + 1, fetchHours: rangeRef.current }));
    }, 60_000);
    return () => { window.removeEventListener('hashchange', changed); clearInterval(timer); };
  }, []);

  function changeRange(next) {
    setRangeHours(next);
    setSync(prev => next > prev.fetchHours ? { ...prev, fetchHours: next } : prev);
  }

  return <div className="public-shell">
    <header className="public-top"><a href="#/" aria-label="Risu public status home"><Brand /></a>
      {demo ? <span className="connection-chip demo-chip"><i className="connection-dot dot-demo" />Demo mode</span> : <span className="label-chip">Public status</span>}
    </header>
    <main className="public-main">
      {error ? <><PageHead title="Public status" /><section className="panel"><Empty icon="alert" title="Status is unavailable"
        description={error.status === 404 ? 'This probe does not have a public status page enabled.' : errorMessage(error)}>
        <button className="button" onClick={() => setSync(prev => ({ ...prev, revision: prev.revision + 1 }))}><Icon name="refresh" />Try again</button>
      </Empty></section></> : !snapshot ? <div className="loading" role="status">Loading service status…</div>
        : resource ? <PublicDetails key={id} resource={resource} index={index} generatedAt={snapshot.generated_at} revision={sync.revision} />
          : id ? <section className="panel"><Empty title="Service unavailable" description="This service is unavailable on the public status page."><a className="button" href="#/">All services</a></Empty></section>
            : <>
              <PageHead title="Public status" subtitle={snapshot.probe.name || snapshot.probe.id} />
              <section className="health-hero public-hero" aria-label="Current service health"><div className="health-content">
                <div className="eyebrow hero-eyebrow"><span className={`signal signal-${stateInfo(health.state).tone}`} />SERVICE HEALTH</div>
                <h2>{health.title}</h2><p>{health.description}</p>
              </div></section>
              <PublicTree snapshot={snapshot} index={index} rangeHours={rangeHours} onRangeChange={changeRange}
                bucketMode={bucketMode} setBucketMode={setBucketMode} entries={entries} onRetryFailed={() => setRetryTick(value => value + 1)} />
            </>}
      <footer className="footer"><span><Icon name="pulse" /> Risu Uptime</span>{snapshot && <span>Updated {dateLabel(snapshot.generated_at)}</span>}</footer>
    </main>
  </div>;
}

createRoot(document.getElementById('root')).render(<PublicPage />);
