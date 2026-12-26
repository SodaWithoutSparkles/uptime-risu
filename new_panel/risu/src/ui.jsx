import { useEffect, useEffectEvent, useRef, useState } from 'react';
import { age, barVisualShares, checkType, dateLabel, displayName, duration, historyBars, latency, STATE_ORDER, stateInfo } from './model.js';
import { errorMessage } from './api.js';

export function Icon({ name, className = '' }) {
  return <span className={`icon i-${name} ${className}`} aria-hidden="true" />;
}

export function Brand() {
  return <span className="brand"><span className="brand-mark"><Icon name="pulse" /></span><span>risu<span className="brand-period">.</span></span></span>;
}

export function Status({ state }) {
  const { label, tone } = stateInfo(state);
  return <span className={`status status-${tone}`}><i aria-hidden="true" />{label}</span>;
}

export function SectionHead({ title, subtitle, children }) {
  return <div className="section-head">
    <div><h2>{title}</h2>{subtitle && <p>{subtitle}</p>}</div>{children}
  </div>;
}

export function PageHead({ title, subtitle, children }) {
  return <header className="page-head">
    <div><h1>{title}</h1>{subtitle && <p>{subtitle}</p>}</div>
    {children && <div className="head-actions">{children}</div>}
  </header>;
}

export function Empty({ title, description, icon = 'monitor', children }) {
  return <div className="empty"><span className="empty-icon"><Icon name={icon} /></span>
    <h3>{title}</h3>{description && <p>{description}</p>}{children}
  </div>;
}

export function QueryMessage({ query, empty, icon, children }) {
  if (query.error) return <Empty icon="alert" title="Couldn’t load this view" description={errorMessage(query.error)} />;
  if (!query.data) return <div className="loading" role="status">Loading…</div>;
  if (empty) return <Empty icon={icon} title={empty} />;
  return children;
}

export function useQuery(key, load, revision = 0) {
  const [result, setResult] = useState(null);
  const read = useEffectEvent(load);
  useEffect(() => {
    if (!key) return;
    const controller = new AbortController();
    Promise.resolve().then(() => read(controller.signal)).then(data => {
      if (!controller.signal.aborted) setResult({ key, data });
    }).catch(error => {
      if (!controller.signal.aborted) setResult({ key, error });
    });
    return () => controller.abort();
  }, [key, revision]);
  return key && result?.key === key ? result : {};
}

export function Search({ value, onChange, placeholder }) {
  return <label className="search-box"><Icon name="search" />
    <input type="search" value={value} onChange={event => onChange(event.target.value)} aria-label={placeholder} placeholder={placeholder} />
  </label>;
}

export function StateFilter({ value, onChange }) {
  return <label className="select-box"><Icon name="filter" />
    <select aria-label="Filter by state" value={value} onChange={event => onChange(event.target.value)}>
      <option value="">All statuses</option>
      {['UP', 'DOWN', 'DEGRADED', 'UNKNOWN', 'EXCLUDED'].map(state => <option key={state} value={state}>{stateInfo(state).label}</option>)}
    </select>
  </label>;
}

export function ResourceName({ resource, kind = resource.kind || 'monitor', href, subtitle = true }) {
  const [type, icon] = kind === 'group' ? ['Group', 'groups'] : checkType(resource);
  const text = <><span className="resource-icon"><Icon name={icon} /></span><span className="resource-text">
    <strong>{displayName(resource)}</strong>{subtitle && <small>{resource.id}</small>}
  </span></>;
  return href ? <a className="resource-name" href={href} title={`${displayName(resource)} · ${type}`}>{text}</a> : <span className="resource-name">{text}</span>;
}

function mixedBarStyle(bin) {
  if (!bin.shares || bin.states.length <= 1) return undefined;
  const stops = [];
  let offset = 0;
  for (const [state, share] of barVisualShares(bin.shares)) {
    const start = (offset * 100).toFixed(2);
    offset += share;
    const end = (offset * 100).toFixed(2);
    stops.push(`var(--bar-${stateInfo(state).tone}) ${start}% ${end}%`);
  }
  return { background: `linear-gradient(to top, ${stops.join(', ')})` };
}

function barTitle(bin) {
  const range = `${dateLabel(bin.from)} – ${dateLabel(bin.to)}`;
  if (!bin.shares) return `${range} · ${bin.states.map(state => stateInfo(state).label).join(', ') || 'Unknown'}`;
  const parts = STATE_ORDER.filter(state => bin.counts[state] > 0).map(state => {
    const pct = (bin.shares[state] * 100).toFixed(bin.shares[state] < 0.01 ? 2 : 1);
    return `${stateInfo(state).label} ${duration(Math.max(1, Math.round(bin.counts[state] / 1000)))} (${pct}%)`;
  });
  return `${range} · ${parts.join(', ') || 'Unknown'}`;
}

export function HistoryStrip({ history, bins: providedBins, compact = false, pills = false }) {
  const bins = providedBins || historyBars(history, compact ? 24 : 48);
  const from = bins[0]?.from ?? history?.window?.from;
  const to = bins.at(-1)?.to ?? history?.window?.to;
  return <div className={`history-strip${compact ? ' compact' : ''}${pills ? ' pills' : ''}`} role="img"
    aria-label={`Status history from ${dateLabel(from)} to ${dateLabel(to)}`}>
    {bins.map(bin => {
      const style = mixedBarStyle(bin);
      return <span key={bin.from} className={`history-bar${style ? '' : ` bar-${stateInfo(bin.state).tone}`}`}
        style={style} title={barTitle(bin)} />;
    })}
  </div>;
}

export function HistoryLegend() {
  return <div className="history-legend">{['UP', 'DEGRADED', 'DOWN', 'UNKNOWN'].map(state => <span key={state}><i className={`bar-${stateInfo(state).tone}`} />{stateInfo(state).label}</span>)}</div>;
}

export function LatencyChart({ results = [], dark = false, label = 'Latency plot' }) {
  const canvas = useRef(null);
  const samples = results.map(row => ({ at: Date.parse(row.at), value: row.latency_ms > 0 ? row.latency_ms : null }))
    .filter(row => Number.isFinite(row.at)).sort((left, right) => left.at - right.at);
  const points = samples.filter(row => row.value !== null);
  const start = samples[0]?.at || 0;
  const end = samples.at(-1)?.at || start;
  const max = Math.max(1, ...points.map(row => row.value)) * 1.13;
  const latest = points.at(-1);
  const [active, setActive] = useState(null);
  const marker = active == null ? null : points[active];
  const paint = useEffectEvent((width, height) => {
    const ratio = window.devicePixelRatio || 1;
    const el = canvas.current;
    if (!el || !width || !height) return;
    el.width = width * ratio;
    el.height = height * ratio;
    const ctx = el.getContext('2d');
    if (!ctx) return;
    ctx.scale(ratio, ratio);
    const left = 5;
    const floor = height - 7;
    const x = time => left + (end === start ? 0.5 : (time - start) / (end - start)) * (width - left * 2);
    const y = value => floor - value / max * (height - 13);
    ctx.strokeStyle = dark ? '#ffffff20' : '#dce3d9';
    ctx.lineWidth = 1;
    ctx.setLineDash([3, 5]);
    for (const line of [0.25, 0.55, 0.85]) {
      ctx.beginPath(); ctx.moveTo(0, height * line); ctx.lineTo(width, height * line); ctx.stroke();
    }
    ctx.setLineDash([]);
    const stroke = dark ? '#c7f883' : '#3b8155';
    const fill = ctx.createLinearGradient(0, 0, 0, height);
    fill.addColorStop(0, dark ? '#c7f88345' : '#3b815535');
    fill.addColorStop(1, dark ? '#c7f88302' : '#3b815502');
    const runs = [[]];
    for (const item of samples) {
      if (item.value === null) {
        if (runs.at(-1).length) runs.push([]);
      } else runs.at(-1).push(item);
    }
    for (const run of runs) {
      if (run.length < 2) continue;
      ctx.beginPath();
      for (const point of run) ctx.lineTo(x(point.at), y(point.value));
      ctx.lineTo(x(run.at(-1).at), floor); ctx.lineTo(x(run[0].at), floor); ctx.closePath();
      ctx.fillStyle = fill; ctx.fill();
      ctx.beginPath();
      for (const point of run) ctx.lineTo(x(point.at), y(point.value));
      ctx.strokeStyle = stroke; ctx.lineWidth = 1.9; ctx.lineJoin = 'round'; ctx.stroke();
    }
    for (const point of runs.filter(run => run.length === 1).map(run => run[0])) {
      ctx.beginPath(); ctx.arc(x(point.at), y(point.value), 2.6, 0, 2 * Math.PI); ctx.fillStyle = stroke; ctx.fill();
    }
    const point = marker || latest;
    if (point) {
      ctx.beginPath(); ctx.arc(x(point.at), y(point.value), 4.1, 0, 2 * Math.PI);
      ctx.fillStyle = stroke; ctx.fill();
      ctx.strokeStyle = dark ? '#23392d' : '#ffffff'; ctx.lineWidth = 1.5; ctx.stroke();
    }
  });
  useEffect(() => {
    const el = canvas.current;
    if (!el) return;
    const observer = new ResizeObserver(() => paint(el.clientWidth, el.clientHeight));
    observer.observe(el);
    return () => observer.disconnect();
  }, []);
  useEffect(() => {
    const el = canvas.current;
    if (el) paint(el.clientWidth, el.clientHeight);
  }, [results, active, dark]);

  return <div className={`latency-chart${dark ? ' chart-dark' : ''}`}>
    <canvas ref={canvas} role="img" aria-label={`${label}. ${points.length ? `${points.length} measurements. Latest ${latency(latest.value)}.` : 'No measurements.'}`}
      onPointerLeave={() => setActive(null)} onPointerMove={event => {
        if (!points.length) return;
        const bounds = event.currentTarget.getBoundingClientRect();
        const fraction = (event.clientX - bounds.left - 5) / (bounds.width - 10);
        const target = start + fraction * (end - start);
        const best = points.reduce((index, point, candidate) => Math.abs(point.at - target) < Math.abs(points[index].at - target) ? candidate : index, 0);
        setActive(best);
      }} />
    {marker && <span className="chart-tooltip">{latency(marker.value)} · {age(new Date(marker.at).toISOString())}</span>}
    {!points.length && <span className="chart-empty">No latency measurements</span>}
  </div>;
}

export function Modal({ title, description, onClose, children }) {
  const ref = useRef(null);
  useEffect(() => {
    const dialog = ref.current;
    dialog.showModal();
    return () => { if (dialog.open) dialog.close(); };
  }, []);
  return <dialog ref={ref} className="modal" aria-label={title} onCancel={event => { event.preventDefault(); onClose(); }}
    onClick={event => { if (event.target === event.currentTarget) onClose(); }}>
    <div className="modal-content">
      <div className="modal-head"><div><h2>{title}</h2>{description && <p>{description}</p>}</div>
        <button className="icon-button" type="button" onClick={onClose} aria-label="Close dialog"><Icon name="close" /></button>
      </div>{children}
    </div>
  </dialog>;
}
