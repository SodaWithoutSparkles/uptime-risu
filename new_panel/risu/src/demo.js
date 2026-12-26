import { HOUR } from './model.js';

const now = Date.now();
const ago = (hours = 0) => new Date(now - hours * HOUR).toISOString();
export const demoNow = now;

const fixture = [
  ['primary-api', 'Primary API', 'http', 'UP', 42, 12],
  ['web-dashboard', 'Web Dashboard', 'http', 'UP', 86, 18],
  ['primary-db', 'Primary Database', 'tcp', 'UP', 12, 23],
  ['edge-dns', 'Edge DNS', 'dns', 'UP', 24, 9],
  ['background-jobs', 'Background Jobs', 'push', 'DOWN', 0, 3080],
  ['tls-certificate', 'TLS Certificate', 'tls', 'UP', 63, 33],
  ['object-storage', 'Object Storage', 'http', 'UP', 115, 10],
  ['webhook-delivery', 'Webhook Delivery', 'script', 'UNKNOWN', 0, null],
];

const monitors = fixture.map(([id, name, type, state, latency_ms, seconds]) => ({
  id, name, type, state, latency_ms, published: id !== 'webhook-delivery', enabled: true,
  result_class: state === 'UP' ? 'ok' : state === 'DOWN' ? 'timeout' : '',
  last_check_at: seconds === null ? null : ago(seconds / 3600),
  next_check_at: type === 'push' ? null : ago(-(60 - (seconds || 0)) / 3600),
  interval_ms: type === 'push' ? 300_000 : 60_000,
  max_age_ms: type === 'push' ? 600_000 : 180_000,
  scheduler_lag_ms: 0,
  error: state === 'DOWN' ? 'Heartbeat deadline exceeded.' : '',
}));

const groups = [
  { id: 'production', name: 'Production', policy: 'all', state: 'DEGRADED', children: ['core-services', 'edge-network', 'background-systems'], up_children: 2, degraded_children: 1, tolerate_degraded: 0, quorum_threshold: 3, degraded_floor: 3 },
  { id: 'core-services', name: 'Core services', policy: 'all', state: 'UP', children: ['primary-api', 'web-dashboard', 'primary-db'], up_children: 3, quorum_threshold: 3, degraded_floor: 3 },
  { id: 'edge-network', name: 'Edge network', policy: 'all', state: 'UP', children: ['edge-dns', 'tls-certificate', 'web-dashboard'], up_children: 3, quorum_threshold: 3, degraded_floor: 3 },
  { id: 'background-systems', name: 'Background systems', policy: 'any', state: 'DEGRADED', children: ['background-jobs', 'object-storage', 'webhook-delivery'], up_children: 1, down_children: 1, unknown_children: 1, quorum_threshold: 3, degraded_floor: 1 },
].map(group => ({
  down_children: 0, unknown_children: 0, degraded_children: 0, tolerate_degraded: null,
  config_generation: 1, withheld_children: 0, published: true, ...group,
}));

export const demoSnapshot = {
  probe: { id: 'demo', name: 'Demo probe', overdue_grace_ms: 15_000 },
  generated_at: ago(), monitors, groups,
};

export const demoIncidents = [
  { id: 1028, resource: { kind: 'monitor', id: 'background-jobs' }, open: true, opened_at: ago(0.7), resolved_at: null, acknowledged_at: null, result_class: 'timeout', cause: 'Heartbeat deadline exceeded', duration_seconds: 2520 },
  { id: 1027, resource: { kind: 'monitor', id: 'edge-dns' }, open: false, opened_at: ago(5.7), resolved_at: ago(5.57), acknowledged_at: null, result_class: 'timeout', cause: 'DNS lookup timed out', duration_seconds: 468 },
  { id: 1026, resource: { kind: 'monitor', id: 'web-dashboard' }, open: false, opened_at: ago(19), resolved_at: ago(18.85), acknowledged_at: null, result_class: 'assertion_failed', cause: 'HTTP status assertion failed', duration_seconds: 540 },
];

const changes = {
  'primary-api': [[8, 'UNKNOWN'], [7.91, 'UP']],
  'web-dashboard': [[19, 'DOWN'], [18.85, 'UP']],
  'edge-dns': [[5.7, 'DOWN'], [5.57, 'UP']],
  'background-jobs': [[0.7, 'DOWN']],
  'webhook-delivery': [[3.5, 'UNKNOWN']],
  'background-systems': [[3.5, 'DEGRADED']],
  production: [[3.5, 'DEGRADED']],
};

export function demoHistory({ kind, id, hours, results }) {
  const resource = [...monitors, ...groups].find(entry => entry.id === id);
  const transitions = changes[id] || [];
  let state = transitions.filter(([hour]) => hour >= hours).at(-1)?.[1] || 'UP';
  let from = hours;
  let available = 0;
  let covered = 0;
  let maxGap = 0;
  const intervals = [];
  for (const [hour, next] of [...transitions.filter(([hour]) => hour < hours), [0, state]]) {
    const seconds = (from - hour) * 3600;
    if (state === 'UP' || state === 'DEGRADED') available += seconds;
    if (state === 'UNKNOWN') maxGap = Math.max(maxGap, seconds);
    else covered += seconds;
    intervals.push({ state, from: ago(from), to: ago(hour) });
    from = hour;
    state = next;
  }
  const result = {
    resource: { kind, id }, window: { from: ago(hours), to: ago() }, intervals,
    availability: covered ? available / covered : null, coverage: covered / (hours * 3600),
    max_observation_gap_seconds: Math.round(maxGap), covered_seconds: Math.round(covered),
    observations: Math.floor(covered / 60),
  };
  if (results) {
    const period = resource.interval_ms / HOUR;
    const count = Math.min(results, Math.floor(hours / period));
    result.results = Array.from({ length: count }, (_, index) => {
      const offset = (count - index) * period;
      const ok = !transitions.some(([hour, value]) => hour >= offset && value === 'DOWN' &&
        !transitions.some(([later, laterValue]) => later < hour && later >= offset && laterValue === 'UP'));
      const wave = Math.sin(index * 1.05) * 0.18 + Math.cos(index * 0.29) * 0.22;
      const spikes = index % 13 === 8 ? 0.66 : 0;
      return {
        at: ago(offset), ok, latency_ms: ok ? Math.round(resource.latency_ms * (1 + wave + spikes)) : 0,
        result_class: ok ? 'ok' : 'timeout', error: ok ? '' : resource.error,
      };
    });
  }
  return result;
}

export const demoPublicSnapshot = {
  probe: demoSnapshot.probe, generated_at: demoSnapshot.generated_at,
  monitors: monitors.filter(item => item.published).map(({ id, name, state }) => ({ id, name, state })),
  groups: groups.map(({ id, name, state, children }) => ({
    id, name, state, children: children.filter(child => child !== 'webhook-delivery'),
    withheld_children: children.includes('webhook-delivery') ? 1 : 0,
  })),
};

export function demoPublicBulkHistory(hours) {
  const items = {};
  for (const group of groups) {
    const doc = demoHistory({ kind: 'group', id: group.id, hours });
    items[group.id] = {
      resource: doc.resource,
      availability: doc.availability,
      covered_seconds: doc.covered_seconds,
      coverage: doc.coverage,
      downsampled: false,
      interval_bucket_seconds: 0,
      intervals: doc.intervals,
    };
  }
  for (const monitor of monitors.filter(item => item.published)) {
    const doc = demoHistory({ kind: 'monitor', id: monitor.id, hours });
    items[monitor.id] = {
      resource: doc.resource,
      interval_ms: monitor.interval_ms,
      availability: doc.availability,
      covered_seconds: doc.covered_seconds,
      coverage: doc.coverage,
      downsampled: false,
      interval_bucket_seconds: 0,
      intervals: doc.intervals,
    };
  }
  return { window: { from: ago(hours), to: ago() }, cache_ttl_seconds: 30, items };
}

export const demoWarnings = [{
  id: 'stale.max_age_below_runtime', resource: 'webhook-delivery',
  path: 'monitors[7].max_age', message: 'The check can expire before the next result arrives.', suppressed: false,
}];
