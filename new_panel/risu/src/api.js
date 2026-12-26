const ORIGIN_KEY = 'risu-panel-origin';
const SESSION_KEY = 'risu-panel-session';

function storage(kind, operation, ...args) {
  try {
    return window[kind][operation](...args);
  } catch {
    return null;
  }
}

export function probeOrigin(input) {
  const url = new URL(input.trim() || window.location.origin);
  if (!['http:', 'https:'].includes(url.protocol) || url.username || url.password ||
      url.pathname !== '/' || url.search || url.hash) {
    throw new Error('Enter an HTTP or HTTPS origin such as https://risu.example.net.');
  }
  return url.origin;
}

export function savedConnection() {
  const storedOrigin = storage('localStorage', 'getItem', ORIGIN_KEY);
  try {
    const saved = JSON.parse(storage('sessionStorage', 'getItem', SESSION_KEY));
    if (saved?.origin && typeof saved.token === 'string') {
      return { origin: probeOrigin(saved.origin), token: saved.token };
    }
  } catch {
    // A cleared or invalid session starts on the connection screen.
  }
  return { origin: storedOrigin || window.location.origin, token: null };
}

export function saveConnection({ origin, token }) {
  storage('localStorage', 'setItem', ORIGIN_KEY, origin);
  storage('sessionStorage', 'setItem', SESSION_KEY, JSON.stringify({ origin, token }));
}

export function forgetSession() {
  storage('sessionStorage', 'removeItem', SESSION_KEY);
}

export class ApiError extends Error {
  constructor(status, message) {
    super(message || `The probe returned HTTP ${status}.`);
    this.status = status;
  }
}

export function errorMessage(error) {
  if (error?.status === 401) return 'The probe requires a valid access token.';
  if (error?.status === 403) return 'Your token does not have permission for this view.';
  if (error?.name === 'TimeoutError') return 'The probe took too long to respond.';
  if (error instanceof TypeError) return 'Could not reach the probe. Check the URL and the probe’s CORS settings.';
  return error?.message || 'Could not load data from the probe.';
}

function endpoint(origin, path, params) {
  const url = new URL(`/api/v1/${path}`, origin);
  for (const [key, value] of Object.entries(params || {})) {
    if (value !== undefined && value !== null && value !== '') url.searchParams.set(key, value);
  }
  return url;
}

async function request(connection, path, { params, method = 'GET', body, signal, stream = false } = {}) {
  const headers = { Accept: stream ? 'text/event-stream' : 'application/json' };
  if (connection.token) headers.Authorization = `Bearer ${connection.token}`;
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  const timeout = !stream && AbortSignal.timeout(15_000);
  const response = await fetch(endpoint(connection.origin, path, params), {
    headers, method, credentials: 'omit', cache: 'no-store', redirect: 'error',
    signal: timeout ? (signal ? AbortSignal.any([signal, timeout]) : timeout) : signal,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!response.ok) {
    const raw = (await response.text()).trim();
    let message = raw && !raw.startsWith('<') ? raw.slice(0, 240) : '';
    try { message = JSON.parse(raw)?.error?.message || message; } catch { /* Plain-text error. */ }
    throw new ApiError(response.status, message);
  }
  if (stream) {
    if (!response.headers.get('Content-Type')?.startsWith('text/event-stream') || !response.body) {
      throw new Error('The probe did not return an event stream.');
    }
    return response;
  }
  if (response.status === 204) return null;
  if (!response.headers.get('Content-Type')?.includes('application/json')) {
    throw new Error('This address did not return a Risu API response.');
  }
  return response.json();
}

export function isSnapshot(value) {
  return value?.probe && Array.isArray(value.monitors) && Array.isArray(value.groups);
}

export async function getSnapshot(connection, { publicView = false, signal } = {}) {
  const doc = await request(connection, publicView ? 'status' : 'state', { signal });
  if (!isSnapshot(doc)) throw new Error('This server did not return a Risu probe snapshot.');
  return doc;
}

export function history(connection, { kind, id, hours, results, now = Date.now(), publicView, signal }) {
  const path = publicView ? `status/${encodeURIComponent(id)}/history` : 'history';
  const params = {
    kind: publicView ? undefined : kind,
    resource: publicView ? undefined : id,
    from: new Date(now - hours * 3_600_000).toISOString(),
    to: new Date(now).toISOString(),
    include: results ? 'results' : undefined,
    limit: results || undefined,
  };
  return request(connection, path, { params, signal });
}

export function bulkPublicHistory(connection, { window = '24h', signal } = {}) {
  return request(connection, 'status/history', { params: { window }, signal });
}

export function incidents(connection, { kind, id, status, limit = 50, publicView, signal } = {}) {
  const path = publicView ? `status/${encodeURIComponent(id)}/incidents` : 'incidents';
  const params = publicView ? { limit } : { kind, resource: id, state: status, limit };
  return request(connection, path, { params, signal });
}

export const acknowledge = (connection, id) => request(connection, `incidents/${id}/acknowledge`, { method: 'POST' });
export const silences = (connection, active, signal) => request(connection, 'alerts/silences', { params: { active, limit: 200 }, signal });
export const createSilence = (connection, body) => request(connection, 'alerts/silence', { method: 'POST', body });
export const deleteSilence = (connection, id) => request(connection, `alerts/silences/${id}`, { method: 'DELETE' });
export const warnings = (connection, signal) => request(connection, 'warnings', { signal });

export async function readEvents(connection, { cursor, signal, onOpen, onEvent }) {
  const watchdog = new AbortController();
  let timer;
  function heartbeat() {
    clearTimeout(timer);
    timer = setTimeout(() => watchdog.abort(), 45_000);
  }
  heartbeat();
  let reader;
  try {
    const response = await request(connection, 'events', {
      params: { include: 'results', last_event_id: cursor },
      signal: AbortSignal.any([signal, watchdog.signal]), stream: true,
    });
    reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
    onOpen();
    let buffer = '';
    let frame = {};
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      heartbeat();
      buffer += value;
      const lines = buffer.split('\n');
      buffer = lines.pop();
      for (const raw of lines) {
        const line = raw.replace(/\r$/, '');
        if (!line) {
          if (frame.data && frame.event) {
            let data;
            try { data = JSON.parse(frame.data); } catch { /* Ignore malformed frames. */ }
            if (data) onEvent(frame.event, data, frame.id);
          }
          frame = {};
        } else if (line.startsWith('event:')) frame.event = line.slice(6).trim();
        else if (line.startsWith('id:')) frame.id = line.slice(3).trim();
        else if (line.startsWith('data:')) frame.data = `${frame.data || ''}${line.slice(5).trimStart()}\n`;
      }
      if (buffer.length > 64_000 || (frame.data?.length || 0) > 64_000) {
        throw new Error('The event stream sent an oversized frame.');
      }
    }
  } finally {
    clearTimeout(timer);
    await reader?.cancel().catch(() => {});
  }
}

export const incident = (connection, id, signal) => request(connection, `incidents/${id}`, { signal });
