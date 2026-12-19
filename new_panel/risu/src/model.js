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

// Use the worst represented state in each bin. Uncovered time stays unknown.
export function historyBars(history, count) {
  const start = Date.parse(history.window.from);
  const end = Date.parse(history.window.to);
  const width = (end - start) / count;
  const precedence = ['DOWN', 'DEGRADED', 'UNKNOWN', 'UP'];
  const evidence = Array.from({ length: count }, () => ({}));
  if (width > 0) {
    for (const interval of history.intervals || []) {
      const from = Math.max(start, Date.parse(interval.from));
      const to = Math.min(end, Date.parse(interval.to));
      if (!(to > from)) continue;
      const first = Math.floor((from - start) / width);
      const last = Math.min(count - 1, Math.ceil((to - start) / width) - 1);
      for (let index = first; index <= last; index += 1) {
        const bin = evidence[index];
        const overlap = Math.min(to, start + (index + 1) * width) - Math.max(from, start + index * width);
        const state = precedence.includes(interval.state) ? interval.state : 'UNKNOWN';
        bin[state] = (bin[state] || 0) + overlap;
      }
    }
  }
  return evidence.map((bin, index) => {
    const covered = Object.values(bin).reduce((sum, amount) => sum + amount, 0);
    const states = precedence.filter(state => bin[state] > 0 || (state === 'UNKNOWN' && covered < width - 1));
    return { from: start + index * width, to: start + (index + 1) * width, state: states[0] || 'UNKNOWN', states };
  });
}
