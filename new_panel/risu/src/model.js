export const STATES = {
  UP: { label: 'Operational', tone: 'green', icon: 'check' },
  DOWN: { label: 'Down', tone: 'red', icon: 'alert' },
  DEGRADED: { label: 'Degraded', tone: 'amber', icon: 'alert' },
  UNKNOWN: { label: 'Unknown', tone: 'gray', icon: 'clock' },
  EXCLUDED: { label: 'Disabled', tone: 'gray', icon: 'minus' },
};

export const CHECK_TYPES = {
  http: ['HTTP', 'globe'], tcp: ['TCP', 'server'], dns: ['DNS', 'dns'],
  icmp: ['ICMP', 'pulse'], tls: ['TLS', 'lock'], script: ['Script', 'terminal'],
  push: ['Push', 'bolt'],
};

export const HOUR = 3_600_000;
export const historyRanges = [[1, '1 hour'], [24, '24 hours'], [168, '7 days'], [720, '30 days']];
export const publicHistoryRanges = [[1, '1 hour'], [6, '6 hours'], [24, '24 hours'], [168, '7 days'], [720, '30 days']];
export const historyGroupings = [
  ['auto', 'Auto'],
  ['finest', 'Finest'],
  ['60000', '1 min'],
  ['300000', '5 min'],
  ['900000', '15 min'],
  ['3600000', '1 hour'],
  ['21600000', '6 hours'],
  ['86400000', '1 day'],
];
export const STATE_ORDER = ['UP', 'DEGRADED', 'DOWN', 'UNKNOWN'];
const STATE_WORST_ORDER = ['DOWN', 'DEGRADED', 'UNKNOWN', 'UP'];
export const stateInfo = state => STATES[state] || STATES.UNKNOWN;
export const displayName = resource => resource.name || resource.id;
export const checkType = resource => CHECK_TYPES[resource.type] || [resource.type || 'Monitor', 'pulse'];
export const humanize = value => value ? value.replaceAll('_', ' ').replace(/^./, letter => letter.toUpperCase()) : '—';
export const percentage = value => Number.isFinite(value) ? `${(value * 100).toFixed(2)}%` : '—';
export const latency = ms => ms > 0 ? `${Math.round(ms).toLocaleString()} ms` : '—';
export const plural = (number, singular, multiple = `${singular}s`) => `${number} ${number === 1 ? singular : multiple}`;
export const resourceLink = (kind, id) => `#/${kind}/${encodeURIComponent(id)}`;
export const dateLabel = time => time ? new Date(time).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' }) : '—';
export const timeLabel = time => time ? new Date(time).toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit', second: '2-digit' }) : '—';

export function duration(seconds) {
  if (!Number.isFinite(seconds)) return '—';
  const units = [[86_400, 'd'], [3_600, 'h'], [60, 'm'], [1, 's']];
  const parts = [];
  for (const [divisor, label] of units) {
    const amount = Math.floor(seconds / divisor);
    if (amount) parts.push(`${amount}${label}`);
    seconds %= divisor;
  }
  return parts.slice(0, 2).join(' ') || '0s';
}

export function age(time, now = Date.now()) {
  if (!time) return '—';
  const seconds = Math.max(0, Math.floor((now - Date.parse(time)) / 1_000));
  return seconds < 5 ? 'Just now' : `${duration(seconds)} ago`;
}

export function isOverdue(monitor, now, grace) {
  return monitor.enabled !== false && monitor.type !== 'push' && monitor.next_check_at &&
    Date.parse(monitor.next_check_at) + (grace || 0) < now;
}

export function healthSummary(resources) {
  const counts = { UP: 0, DOWN: 0, DEGRADED: 0, UNKNOWN: 0, EXCLUDED: 0 };
  for (const resource of resources) {
    const state = Object.hasOwn(counts, resource.state) ? resource.state : 'UNKNOWN';
    counts[state] += 1;
  }
  if (counts.DOWN) return { counts, state: 'DOWN', title: 'Service disruption', description: `${plural(counts.DOWN, 'service')} ${counts.DOWN === 1 ? 'is' : 'are'} down.` };
  if (counts.DEGRADED) return { counts, state: 'DEGRADED', title: 'Reduced redundancy', description: `${plural(counts.DEGRADED, 'service')} ${counts.DEGRADED === 1 ? 'is' : 'are'} degraded.` };
  if (counts.UNKNOWN) return { counts, state: 'UNKNOWN', title: 'Monitoring in progress', description: `${plural(counts.UNKNOWN, 'service')} ${counts.UNKNOWN === 1 ? 'has' : 'have'} an unknown state.` };
  if (counts.UP) return { counts, state: 'UP', title: 'All systems operational', description: counts.UP === 1 ? 'The active service is operational.' : `All ${plural(counts.UP, 'active service')} are operational.` };
  return { counts, state: 'UNKNOWN', title: 'Waiting for monitored services', description: 'No active services are visible on this probe.' };
}

export function resourceIndex(snapshot) {
  return new Map([
    ...(snapshot?.groups || []).map(group => [group.id, { kind: 'group', ...group }]),
    ...(snapshot?.monitors || []).map(monitor => [monitor.id, { kind: 'monitor', ...monitor }]),
  ]);
}

export function indexParents(groups) {
  const parents = new Map();
  for (const group of groups) {
    for (const child of group.children || []) {
      if (!parents.has(child)) parents.set(child, []);
      parents.get(child).push(group);
    }
  }
  return parents;
}

export const degradedTolerance = group => group.tolerate_degraded ?? (group.policy === 'any' ? 0 : null);

export function groupDecision(group) {
  if (group.policy === undefined || group.state === 'EXCLUDED') return null;
  if (group.withheld_children > 0) return 'Some inputs to the group evaluation are outside your scope.';
  const weighted = group.policy === 'weighted';
  const available = weighted ? group.available_weight : group.up_children + group.degraded_children;
  const unknown = weighted ? group.unknown_weight : group.unknown_children;
  const budget = degradedTolerance(group);
  if (group.state === 'DOWN') {
    if (group.up_children + group.degraded_children + group.down_children + group.unknown_children === 0) {
      return 'The group has no enabled members.';
    }
    return weighted ? 'Available weight falls below the required floor.' : 'Available members fall below the required floor.';
  }
  if (group.state === 'UNKNOWN') {
    if (group.policy === 'all') return 'The policy needs a known state from every enabled member.';
    if (group.policy !== 'any' && available + unknown >= group.quorum_threshold) {
      return 'Quorum depends on members whose state is unknown.';
    }
    return 'Meeting the degraded floor depends on members whose state is unknown.';
  }
  if (group.state === 'DEGRADED' && available < group.quorum_threshold) {
    return 'The degraded floor is met with reduced redundancy.';
  }
  if (group.state === 'DEGRADED' && budget != null && group.degraded_children > budget) {
    return 'Degraded members exceed the group’s tolerance.';
  }
  if (group.state === 'UP' && group.degraded_children > 0) {
    return `The group is absorbing ${plural(group.degraded_children, 'degraded member')}.`;
  }
  return group.state === 'UP' ? 'The group meets its availability policy.' : null;
}

export function fitBarCount(width, { min = 8, max = 40, barWidth = 6, gap = 2 } = {}) {
  if (!(width > 0)) return max;
  return Math.max(min, Math.min(max, Math.floor((width + gap) / (barWidth + gap))));
}

export function inferIntervalMs(results) {
  if (!Array.isArray(results) || results.length < 2) return 0;
  const times = [...new Set(results.map(row => Date.parse(row.at)).filter(Number.isFinite))].sort((a, b) => a - b);
  const deltas = [];
  for (let i = 1; i < times.length; i += 1) {
    const gap = times[i] - times[i - 1];
    if (gap >= 1_000) deltas.push(gap);
  }
  if (!deltas.length) return 0;
  deltas.sort((a, b) => a - b);
  const mid = Math.floor(deltas.length / 2);
  const median = deltas.length % 2 ? deltas[mid] : (deltas[mid - 1] + deltas[mid]) / 2;
  return Math.max(1_000, Math.round(median / 1_000) * 1_000);
}

// Lift tiny non-zero state slices so brief outages stay visible inside coarse bars.
export function barVisualShares(shares, minSlice = 0.14) {
  const present = STATE_ORDER.filter(state => shares[state] > 0);
  if (present.length <= 1) return present.map(state => [state, 1]);
  const total = present.reduce((sum, state) => sum + shares[state], 0);
  const pinned = new Set();
  while (pinned.size < present.length) {
    const free = present.filter(state => !pinned.has(state));
    const freeTotal = free.reduce((sum, state) => sum + shares[state], 0);
    const remaining = 1 - pinned.size * minSlice;
    let added = false;
    for (const state of free) {
      if ((shares[state] / (freeTotal || total)) * remaining < minSlice) {
        pinned.add(state);
        added = true;
      }
    }
    if (!added) break;
  }
  const free = present.filter(state => !pinned.has(state));
  const freeTotal = free.reduce((sum, state) => sum + shares[state], 0);
  const remaining = Math.max(0, 1 - pinned.size * minSlice);
  return present.map(state => [
    state,
    pinned.has(state) ? minSlice : (shares[state] / (freeTotal || total)) * remaining,
  ]);
}

function buildBucketSpans(from, to, { bucketMs = 0, maxBars = 48, calendarDay = false, anchorEnd = 0 } = {}) {
  if (!(to > from) || maxBars < 1) return [];
  const spans = [];
  if (calendarDay) {
    const start = new Date(from);
    start.setHours(0, 0, 0, 0);
    let cursor = new Date(start);
    while (cursor.getTime() < to) {
      const next = new Date(cursor.getFullYear(), cursor.getMonth(), cursor.getDate() + 1);
      spans.push([cursor.getTime(), next.getTime()]);
      cursor = next;
    }
  } else if (bucketMs > 0) {
    const end = anchorEnd > from ? Math.min(anchorEnd, to) : to;
    const first = anchorEnd > from
      ? end - Math.min(maxBars, Math.max(1, Math.ceil((end - from) / bucketMs))) * bucketMs
      : Math.floor((end - 1) / bucketMs) * bucketMs - (maxBars - 1) * bucketMs;
    const aligned = anchorEnd > from ? first : Math.max(Math.floor(from / bucketMs) * bucketMs, first);
    for (let cursor = aligned; cursor < end; cursor += bucketMs) {
      spans.push([cursor, cursor + bucketMs]);
    }
  } else {
    const width = (to - from) / maxBars;
    for (let index = 0; index < maxBars; index += 1) {
      spans.push([from + index * width, from + (index + 1) * width]);
    }
  }
  return spans
    .slice(-maxBars)
    .map(([start, end]) => [Math.max(start, from), Math.min(end, to)])
    .filter(([start, end]) => end > start);
}

// Compute exact state durations per bucket; uncovered time is UNKNOWN.
export function historyBuckets(history, options = {}) {
  const winStart = Date.parse(history.window.from);
  const winEnd = Date.parse(history.window.to);
  const from = Math.max(winStart, options.from ?? winStart);
  const to = Math.min(winEnd, options.to ?? winEnd);
  const spans = buildBucketSpans(from, to, options);
  if (!spans.length) return [];

  const intervals = [];
  for (const interval of history.intervals || []) {
    const ivFrom = Math.max(spans[0][0], Date.parse(interval.from));
    const ivTo = Math.min(spans.at(-1)[1], Date.parse(interval.to));
    if (!(ivTo > ivFrom)) continue;
    const state = STATE_WORST_ORDER.includes(interval.state) ? interval.state : 'UNKNOWN';
    intervals.push([ivFrom, ivTo, state]);
  }

  let cursor = 0;
  return spans.map(([binFrom, binTo]) => {
    const span = binTo - binFrom;
    const counts = { UP: 0, DEGRADED: 0, DOWN: 0, UNKNOWN: 0 };
    while (cursor < intervals.length && intervals[cursor][1] <= binFrom) cursor += 1;
    let covered = 0;
    for (let i = cursor; i < intervals.length && intervals[i][0] < binTo; i += 1) {
      const overlap = Math.min(binTo, intervals[i][1]) - Math.max(binFrom, intervals[i][0]);
      if (overlap > 0) {
        counts[intervals[i][2]] += overlap;
        covered += overlap;
      }
    }
    if (covered < span - 1) counts.UNKNOWN += span - covered;
    const total = Object.values(counts).reduce((sum, amount) => sum + amount, 0) || span;
    const shares = Object.fromEntries(STATE_ORDER.map(state => [state, counts[state] / total]));
    const states = STATE_WORST_ORDER.filter(state => counts[state] > 0);
    return { from: binFrom, to: binTo, span, counts, shares, state: states[0] || 'UNKNOWN', states };
  });
}

export function sliceAvailability(history, from, to) {
  const winStart = Date.parse(history.window.from);
  const winEnd = Date.parse(history.window.to);
  if (from <= winStart && to >= winEnd && history.availability !== undefined) return history.availability;
  const effFrom = Math.max(winStart, from);
  const effTo = Math.min(winEnd, to);
  if (!(effTo > effFrom)) return null;
  let available = 0;
  let covered = 0;
  for (const interval of history.intervals || []) {
    const overlap = Math.min(effTo, Date.parse(interval.to)) - Math.max(effFrom, Date.parse(interval.from));
    if (!(overlap > 0)) continue;
    if (interval.state === 'UP' || interval.state === 'DEGRADED') {
      available += overlap;
      covered += overlap;
    } else if (interval.state === 'DOWN') {
      covered += overlap;
    }
  }
  return covered > 0 ? available / covered : null;
}

export function historyBars(history, count) {
  return historyBuckets(history, { maxBars: count });
}
