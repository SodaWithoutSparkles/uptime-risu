// api.js — the daemon's panel interface (§10.2, §10.3).

/** The API path every route hangs off, and the embedded same-origin default. */
const API_PATH = '/api/v1'

/**
 * The daemon this panel talks to lives in localStorage rather than being baked
 * into the bundle: one static build serves both the embedded case (same origin
 * as the daemon, the default) and a panel hosted elsewhere (GitHub Pages, a
 * shared status page) pointed at a remote `risud`. The token stays in
 * sessionStorage; only the server URL is persisted here.
 */
export const API_BASE_KEY = 'risu.apiBase'

function readStored(key) {
  try {
    if (typeof localStorage === 'undefined') return ''
    const value = localStorage.getItem(key)
    return typeof value === 'string' ? value.trim() : ''
  } catch (err) {
    return ''
  }
}

function writeStored(key, value) {
  try {
    if (typeof localStorage === 'undefined') return
    if (value.length > 0) localStorage.setItem(key, value)
    else localStorage.removeItem(key)
  } catch (err) {
    // Storage can be unavailable (private mode); the panel then keeps talking
    // to its own origin for this session.
  }
}

let activeServer

function currentServer() {
  // All requests in a running tab use the daemon that supplied its data. The
  // shared preference can change while this tab is still showing that data.
  if (!activeServer) {
    const label = readStored(API_BASE_KEY)
    activeServer = { label, base: resolveApiBase(label) }
  }
  return activeServer
}

/** The tab's server as typed ('' when unset), for display and form prefill. */
export function getServerLabel() {
  return currentServer().label
}

/** The tab's API base, using the embedded default for an invalid preference. */
export function getApiBase() {
  return currentServer().base ?? API_PATH
}

/**
 * Normalise a server value into an API base. A blank value selects the
 * same-origin path and an invalid value returns null. Accepts `https://host`, `https://host/`,
 * `https://host:8080` and, tolerantly, `https://host/api/v1` (trailing
 * slashes allowed); the result always ends in exactly one `/api/v1`.
 *
 * Rejected — because they could send the token somewhere it does not belong:
 * non-http(s) schemes (`javascript:`, `data:`, `ftp:`), protocol-relative
 * values, embedded credentials, query strings, fragments, and any path other
 * than empty, `/`, or `/api/v1`. A malformed URL never throws.
 */
export function resolveApiBase(stored) {
  const value = typeof stored === 'string' ? stored.trim() : ''
  if (value.length === 0) return API_PATH
  if (value.includes('?') || value.includes('#')) return null

  let parsed
  try {
    parsed = new URL(value)
  } catch (err) {
    return null
  }

  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return null
  if (parsed.username !== '' || parsed.password !== '') return null

  const path = parsed.pathname.replace(/\/+$/, '')
  if (path !== '' && path !== API_PATH) return null

  return `${parsed.origin}${API_PATH}`
}

/**
 * The public origin a push endpoint advertises, or null when the stored value
 * is not one.
 *
 * `risu.public_url` comes from the probe's own configuration, but the panel
 * still treats it as untrusted input: it becomes text an operator copies into
 * an external script, so only a bare absolute http(s) origin is accepted. A
 * value with credentials, a query, a fragment, or any path — including an
 * extra-slash path such as `https://host///` — is refused. Only the empty path
 * (which `URL` reports as `/`) is an origin; the caller then falls back to the
 * configured API origin. A malformed URL never throws.
 */
export function resolvePublicOrigin(value) {
  const text = typeof value === 'string' ? value.trim() : ''
  if (text.length === 0) return null

  // A bare delimiter with nothing after it (`https://host/?`, `https://host/#`)
  // leaves `search`/`hash` empty, so the parsed fields cannot catch it. The
  // daemon rejects both, and an origin never contains either character: refuse
  // the raw value before parsing.
  if (text.includes('?') || text.includes('#')) return null

  let parsed
  try {
    parsed = new URL(text)
  } catch (err) {
    return null
  }

  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return null
  if (parsed.username !== '' || parsed.password !== '') return null
  if (parsed.search !== '' || parsed.hash !== '') return null
  // An origin has no path. `new URL('https://host')` and `.../host/` both
  // report `/`, so exactly that is allowed; `///` is not the same origin.
  if (parsed.pathname !== '' && parsed.pathname !== '/') return null

  return parsed.origin
}

/**
 * The push monitor's ingest URL. It is a template, never a credential (§5.4.4):
 * it names where the caller POSTs, and is absolute so it can be copied into an
 * external script.
 *
 * `publicUrl` is the probe's configured `risu.public_url`, the origin external
 * callers should use when it differs from the panel's own API origin. It is
 * validated at use time; an absent or unusable value keeps the existing
 * behaviour (same-origin by default, remote when a server is configured).
 */
export function pushEndpoint(id, publicUrl = null) {
  const origin = resolvePublicOrigin(publicUrl) || requestOrigin(getApiBase())
  return new URL(`${API_PATH}/push/${encodeURIComponent(id)}`, origin).toString()
}

/**
 * Which live-update tier the panel runs, persisted in localStorage. The three
 * tiers trade freshness against request volume:
 *
 *   `results`     — open the stream with `include=results`: transitions and
 *                   every live check result arrive over SSE.
 *   `transitions` — the default: open the stream for transitions only; the
 *                   snapshot poll keeps everything else current.
 *   `polling`     — open no stream at all: the snapshot poll is the only data
 *                   path, for origins where long-lived SSE is unusable.
 *
 * The stored value is untrusted (localStorage is script-writable), so anything
 * outside the three names resolves to the default instead of throwing.
 */
export const UPDATE_MODE_KEY = 'risu.updates'

/** Every valid update tier, in the order the topbar renders them. */
export const UPDATE_MODES = ['results', 'transitions', 'polling']

/** The tier used when nothing valid is stored. */
export const DEFAULT_UPDATE_MODE = 'transitions'

/** Normalise a stored tier to one of `UPDATE_MODES`, or the default. */
export function resolveUpdateMode(value) {
  return UPDATE_MODES.includes(value) ? value : DEFAULT_UPDATE_MODE
}

/** The saved update tier (default `transitions`). */
export function getUpdateMode() {
  return resolveUpdateMode(readStored(UPDATE_MODE_KEY))
}

/** Save the update tier; an invalid value clears the key back to the default. */
export function setUpdateMode(mode) {
  writeStored(UPDATE_MODE_KEY, UPDATE_MODES.includes(mode) ? mode : '')
}

/**
 * The bearer token lives in `sessionStorage` (§16 Phase 6): it is per-tab,
 * gone when the tab closes, and never written to a cookie or localStorage.
 *
 * A token is only meaningful for the daemon origin it was entered for. The
 * stored value is JSON — `{origin, token}` — and reads are origin-bound: a record
 * whose `origin` is absent, malformed, unnormalised, or simply not the origin
 * a request is about to reach is treated as no token at all. That covers the
 * legacy raw-token format too: it is not a record, so it is ignored and the
 * user signs in again. Nothing is rewritten on read, so the sign-in form can
 * replace it.
 */
export const TOKEN_KEY = 'risu.token'

/** The page URL, for resolving a relative request path to its real origin. */
function pageHref() {
  return typeof window !== 'undefined' && window.location && window.location.href
    ? window.location.href
    : 'http://localhost/'
}

/** The saved `{origin, token}` record, or null when the value is not one. */
function readToken() {
  try {
    if (typeof sessionStorage === 'undefined') return null
    const raw = sessionStorage.getItem(TOKEN_KEY)
    if (typeof raw !== 'string' || raw.length === 0) return null

    let saved
    try {
      saved = JSON.parse(raw)
    } catch (err) {
      return null
    }
    if (!saved || typeof saved !== 'object' || Array.isArray(saved)) return null
    if (typeof saved.token !== 'string' || saved.token.length === 0) return null
    if (typeof saved.origin !== 'string' || saved.origin.length === 0) return null

    // Only a normalised origin is a record this panel wrote. A trailing slash,
    // a path or credentials are not an origin, and must not match by accident.
    let origin
    try {
      origin = new URL(saved.origin).origin
    } catch (err) {
      return null
    }
    if (origin !== saved.origin) return null

    return { origin, token: saved.token }
  } catch (err) {
    return null
  }
}

/** The origin a URL actually reaches, or null when it cannot be parsed. */
function requestOrigin(url) {
  try {
    return new URL(url, pageHref()).origin
  } catch (err) {
    return null
  }
}

/** The saved token, but only while it is bound to the current daemon origin. */
export function getToken() {
  return tokenForRequest(getApiBase())
}

function writeToken(token, origin) {
  try {
    if (typeof sessionStorage === 'undefined') return
    if (token) {
      sessionStorage.setItem(TOKEN_KEY, JSON.stringify({ origin, token }))
    } else {
      sessionStorage.removeItem(TOKEN_KEY)
    }
  } catch (err) {
    // Storage can be unavailable (private mode); the request then goes out
    // without a token and the 401 path renders the public view.
  }
}

export function clearToken() {
  writeToken('')
}

/** Save the validated sign-in target and its credential for the next page load. */
export function saveConnection(server, token, keepToken) {
  const label = server.trim()
  const base = resolveApiBase(label)
  if (base === null) return false

  const origin = requestOrigin(base)
  const saved = keepToken ? readToken() : null
  const value = token.trim() || (saved?.origin === origin ? saved.token : '')
  writeStored(API_BASE_KEY, label)
  writeToken(value, origin)
  return true
}

/**
 * The token to attach to `url`: the saved one only when its bound origin is
 * exactly the origin this request will reach. Discard credentials on the
 * fallback path for an invalid legacy server preference.
 */
function tokenForRequest(url) {
  if (currentServer().base === null) return null
  const saved = readToken()
  if (!saved) return null
  return requestOrigin(url) === saved.origin ? saved.token : null
}

/** Add the origin-bound bearer token to a fetch's init, when one applies. */
function withAuth(url, init) {
  const token = tokenForRequest(url)
  if (!token) return init
  const headers = new Headers(init.headers || {})
  headers.set('Authorization', `Bearer ${token}`)
  return { ...init, headers }
}

/** The bounded diagnostic message the panel shows for a failed request (§13). */
const maxErrorLen = 200

function bounded(text) {
  if (!text) return ''
  const trimmed = text.trim()
  return trimmed.length > maxErrorLen ? `${trimmed.slice(0, maxErrorLen - 3)}...` : trimmed
}

/**
 * One fetch with bounded error reporting. A 401/403 is not a failure of the
 * panel: 401 means "authentication required" (the App renders the public
 * status view and the sign-in form), 403 keeps the explicit denied state
 * (§12.2). The two are distinct because the remedies differ.
 */
export async function requestJSON(url, options = {}) {
  let response
  try {
    response = await fetch(url, withAuth(url, { credentials: 'same-origin', ...options }))
  } catch (err) {
    return { kind: 'error', status: 0, error: bounded(err && err.message) || 'network error' }
  }
  if (response.status === 401) {
    return { kind: 'unauthenticated', status: 401, error: bounded(await safeText(response)) }
  }
  if (response.status === 403) {
    return { kind: 'denied', status: 403, error: bounded(await safeText(response)) }
  }
  if (!response.ok) {
    return { kind: 'error', status: response.status, error: bounded(await safeText(response)) }
  }
  try {
    return { kind: 'ok', status: response.status, data: await response.json() }
  } catch (err) {
    return { kind: 'error', status: response.status, error: 'malformed response from the probe' }
  }
}

async function safeText(response) {
  try {
    return await response.text()
  } catch (err) {
    return ''
  }
}

/**
 * One fetch that expects no response body (a 204), sharing `requestJSON`'s
 * status mapping exactly: 401 is "authentication required", 403 is "denied",
 * any other non-2xx is an error carrying the daemon's bounded text. The body is
 * never parsed — a DELETE has nothing to read and must not fail when it is
 * empty. `kind: 'ok'` carries the status so callers can assert the 204.
 */
async function requestNoContent(url, options = {}) {
  let response
  try {
    response = await fetch(url, withAuth(url, { credentials: 'same-origin', ...options }))
  } catch (err) {
    return { kind: 'error', status: 0, error: bounded(err && err.message) || 'network error' }
  }
  if (response.status === 401) {
    return { kind: 'unauthenticated', status: 401, error: bounded(await safeText(response)) }
  }
  if (response.status === 403) {
    return { kind: 'denied', status: 403, error: bounded(await safeText(response)) }
  }
  if (!response.ok) {
    return { kind: 'error', status: response.status, error: bounded(await safeText(response)) }
  }
  return { kind: 'ok', status: response.status }
}

// The tab's manual refresh, poll and stream resync can overlap. Only a
// completed request can supersede another, so slow polls still make progress.
let snapshotRequested = 0
let snapshotCompleted = 0

export async function fetchSnapshot() {
  const request = ++snapshotRequested
  const result = await requestJSON(`${getApiBase()}/state`)
  if (request < snapshotCompleted) return { kind: 'superseded' }
  snapshotCompleted = request
  return result
}

/**
 * GET /api/v1/warnings (§4.3, §10.2): the active configuration's environmental
 * diagnostics. It is read on demand by the warnings view — never as part of the
 * snapshot poll — and a 401/403 is the view's own permission state, not a
 * reason to eject the shell.
 */
export function fetchWarnings() {
  return requestJSON(`${getApiBase()}/warnings`)
}

/**
 * GET /api/v1/status — the anonymous public status document (§16 Phase 6).
 *
 * It is the only route served without authentication; 404 means the operator
 * has not enabled the public view, which the UI renders as a neutral state.
 */
export function fetchPublicStatus(signal) {
  return requestJSON(`${getApiBase()}/status`, { signal })
}

/**
 * GET /api/v1/status/{id} — the anonymous published-resource detail (§9b).
 *
 * Published-only by design (D9.1): the daemon answers 404 for an unpublished
 * or unknown resource, exactly like the public list, so the panel has no way to
 * probe for one it may not see. No token is needed; `requestJSON` attaches one
 * only when the operator has signed in, and the daemon ignores it here.
 */
export function fetchPublicResource(id) {
  return requestJSON(`${getApiBase()}/status/${encodeURIComponent(id)}`)
}

/**
 * GET /api/v1/status/{id}/history — the anonymous, published-only history.
 *
 * The public surface has no `include` and no `to`: it always returns the same
 * bounded window ending now, with the reduced latency projection the public
 * chart renders (D9.3). `rangeSeconds` is the window length the view selected.
 */
export function fetchPublicHistory(id, rangeSeconds = 86400) {
  const seconds = Number.isFinite(rangeSeconds) && rangeSeconds > 0 ? rangeSeconds : 86400
  const q = new URLSearchParams()
  q.set('from', new Date(Date.now() - seconds * 1000).toISOString())
  return requestJSON(`${getApiBase()}/status/${encodeURIComponent(id)}/history?${q.toString()}`)
}

/**
 * GET /api/v1/status/{id}/incidents — the anonymous incident list (D9.2).
 *
 * The rows carry no diagnostics: an id, a state, the two timestamps and the
 * duration. Free-text errors can name internal hosts and tokens, so they never
 * leave the authenticated API.
 */
export function fetchPublicIncidents(id, limit = 50) {
  const q = new URLSearchParams()
  q.set('limit', String(limit))
  return requestJSON(`${getApiBase()}/status/${encodeURIComponent(id)}/incidents?${q.toString()}`)
}

/** The bounded history query of §8.3.1 with the recent-check projection of §12.1. */
export function historyURL({ kind, id, from, to, includeResults = false, limit = null }) {
  const q = new URLSearchParams()
  q.set('resource', id)
  q.set('kind', kind)
  if (from) q.set('from', from)
  if (to) q.set('to', to)
  if (includeResults) q.set('include', 'results')
  if (limit !== null && limit !== undefined) q.set('limit', String(limit))
  return `${getApiBase()}/history?${q.toString()}`
}

export function fetchHistory(params) {
  return requestJSON(historyURL(params))
}

/**
 * GET /api/v1/incidents (§9, §12.1).
 *
 * Incidents belong to one resource, so the query names both its id and kind.
 * `limit` is bounded by the daemon (default 100); the panel asks for one page
 * and never paginates, because the timeline is a compact recent view.
 */
export function fetchIncidents({ kind, id, state, limit = 100 } = {}) {
  const q = new URLSearchParams()
  if (id) q.set('resource', id)
  if (kind) q.set('kind', kind)
  if (state) q.set('state', state)
  q.set('limit', String(limit))
  return requestJSON(`${getApiBase()}/incidents?${q.toString()}`)
}

/**
 * POST /api/v1/incidents/{id}/acknowledge (§9.1).
 *
 * Idempotent on the daemon: acknowledging an already acknowledged incident
 * returns it unchanged. A 401/403 is surfaced as `kind: 'denied'`, which the
 * timeline renders as a permission state rather than a failed page.
 */
export function ackIncident(id) {
  return requestJSON(`${getApiBase()}/incidents/${encodeURIComponent(id)}/acknowledge`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: '{}',
  })
}

/**
 * GET /api/v1/alerts/silences (§9.1, §9c).
 *
 * The listing defaults to the currently suppressing set (`active=true`); the
 * panel's silence view is about what is in force now, not the archive. The
 * route requires `alert.silence`, so a 403 is the view's permission state.
 */
export function fetchSilences(limit = 100) {
  const q = new URLSearchParams()
  q.set('active', 'true')
  q.set('limit', String(limit))
  return requestJSON(`${getApiBase()}/alerts/silences?${q.toString()}`)
}

/**
 * POST /api/v1/alerts/silence (§9.1, §9c).
 *
 * The body is exactly the daemon's `{resource, kind, duration, reason}`: the
 * form's minutes become the duration string (`90m`), and an empty reason is
 * sent as `""` rather than omitted. The 201 response is the created row, so the
 * caller can either use it or refetch the listing.
 */
export function createSilence({ kind, id, minutes, reason } = {}) {
  const body = {
    resource: id,
    kind,
    duration: `${minutes}m`,
    reason: typeof reason === 'string' ? reason : '',
  }
  return requestJSON(`${getApiBase()}/alerts/silence`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  })
}

/**
 * DELETE /api/v1/alerts/silences/{id} (§9.1, §9c).
 *
 * The daemon answers 204 with no body, so this uses the no-content helper: a
 * successful delete is `{kind: 'ok', status: 204}`, and 401/403/404 map exactly
 * as they do everywhere else (the view shows sign-in, denied, or "unknown
 * silence").
 */
export function deleteSilence(id) {
  return requestNoContent(`${getApiBase()}/alerts/silences/${encodeURIComponent(id)}`, {
    method: 'DELETE',
  })
}

const maxStreamLineLength = 64 * 1024
const maxStreamEventLength = 256 * 1024

/**
 * Open the event stream (§10.3) and report frames to the caller.
 *
 * The stream is a `fetch` response body read through `AbortController`, not an
 * `EventSource`: that is what lets the request carry `Authorization: Bearer`
 * as a header. A bearer token must never travel in a URL, where proxies and
 * access logs record it as a reusable credential. The URL keeps only the
 * non-secret `last_event_id` cursor.
 *
 * `cursor` is called whenever the stream opens — the first time and every
 * reconnect — and returns the highest transition id the panel has applied, or
 * null/undefined when it has applied none. It becomes the `last_event_id`
 * query parameter: the panel opens at 0 so the retained transition log is
 * replayed from the beginning (a transition committed while the snapshot was
 * being fetched is delivered rather than lost), and reconnects resume from the
 * cursor so the log is never replayed below a position the panel already holds.
 *
 * Reconnection is taken over here (rather than left to a browser retry that
 * would reuse the original URL) so each reopen carries the current cursor and
 * a freshly checked token. An invalid response or read error reports
 * `onError(2)` and schedules a retry after `retryMs`.
 *
 * SSE frames are parsed here: comment lines (the 15 s heartbeat, and anything
 * else starting with `:`) carry no event; `id:`, `event:` and multi-line
 * `data:` fields are joined until a blank line dispatches the frame. Only the
 * three documented event names are routed; anything else is ignored.
 *
 * `includeResults` asks the daemon for live `result` frames as well as
 * transitions. Those frames carry no `id:` line and are live-only (never
 * replayed), so they have no cursor of their own: `onResult` receives the
 * decoded data and nothing else. A status-only principal never gets them.
 */
export function openStream(handlers = {}) {
  const { onOpen, onEvent, onResult, onError, cursor, lastEventId = 0, includeResults = false, retryMs = 3000 } =
    handlers

  let controller = null
  let timer = null
  let closed = false

  const url = () => {
    const raw = cursor ? cursor() : lastEventId
    const value = raw === null || raw === undefined ? 0 : raw
    const q = new URLSearchParams()
    q.set('last_event_id', String(value))
    if (includeResults) q.set('include', 'results')
    return `${getApiBase()}/events?${q.toString()}`
  }

  const emit = (frame) => {
    if (frame.event === 'transition') {
      if (onEvent) onEvent({ event: 'transition', id: idFromFrame(frame.id), data: parse(frame.data.join('\n')) })
    } else if (frame.event === 'resync') {
      if (onEvent) onEvent({ event: 'resync', id: null, data: parse(frame.data.join('\n')) })
    } else if (frame.event === 'result') {
      if (onResult) onResult(parse(frame.data.join('\n')))
    }
  }

  const reconnect = () => {
    if (closed) return
    if (onError) onError(2)
    if (closed) return
    timer = setTimeout(connect, retryMs)
  }

  const connect = async () => {
    if (closed) return
    controller = new AbortController()
    const target = url()

    let reader
    try {
      const response = await fetch(
        target,
        withAuth(target, {
          credentials: 'same-origin',
          headers: { Accept: 'text/event-stream' },
          signal: controller.signal,
        }),
      )
      if (closed || response.status !== 200 || !response.body) return
      const mediaType = response.headers.get('content-type')?.split(';', 1)[0].trim().toLowerCase()
      if (mediaType !== 'text/event-stream') return

      reader = response.body.getReader()
      if (onOpen) onOpen()
      const decoder = new TextDecoder()
      let buffer = ''
      let frame = newFrame()
      const consume = (decoded) => {
        const input = buffer + decoded
        let start = 0
        let end
        while (!closed && (end = input.indexOf('\n', start)) !== -1) {
          if (end - start > maxStreamLineLength) throw new Error('event stream line too large')
          const line = input.slice(start, end).replace(/\r$/, '')
          start = end + 1
          if (line === '') {
            emit(frame)
            frame = newFrame()
          } else {
            readField(line, frame)
          }
        }
        if (closed) return
        if (input.length - start > maxStreamLineLength) throw new Error('event stream line too large')
        buffer = input.slice(start)
      }
      while (!closed) {
        const { value, done } = await reader.read()
        if (done) break
        consume(decoder.decode(value, { stream: true }))
      }
      if (closed) return

      // The daemon can close right after a frame body, without the blank-line
      // separator (a live-only result is written as it happens). Flush the
      // decoder, treat what is left as one final line, and dispatch the frame
      // if it carries anything. A keepalive comment or a whitespace-only tail
      // leaves the frame empty, so it emits nothing.
      consume(decoder.decode())
      if (buffer.length > 0) readField(buffer.replace(/\r$/, ''), frame)
      if (hasFrame(frame)) emit(frame)
    } catch (err) {
      // Connection and parser failures use the same retry path.
    } finally {
      controller.abort()
      reader?.releaseLock()
      reconnect()
    }
  }

  connect()

  return {
    close() {
      closed = true
      if (timer) clearTimeout(timer)
      if (controller) controller.abort()
    },
  }
}

function newFrame() {
  return { event: 'message', id: null, data: [], length: 0 }
}

/** Whether a pending frame carries a payload (or a cursor) worth dispatching at EOF. */
function hasFrame(frame) {
  return frame.data.length > 0 || frame.id !== null
}

/** Apply one SSE line to the frame being built; comments are ignored. */
function readField(line, frame) {
  if (line.startsWith(':')) return
  frame.length += line.length + 1
  if (frame.length > maxStreamEventLength) throw new Error('event stream frame too large')
  const colon = line.indexOf(':')
  const field = colon === -1 ? line : line.slice(0, colon)
  let value = colon === -1 ? '' : line.slice(colon + 1)
  if (value.startsWith(' ')) value = value.slice(1)
  if (field === 'event') frame.event = value || 'message'
  else if (field === 'data') frame.data.push(value)
  else if (field === 'id') frame.id = value
}

function idFromFrame(raw) {
  if (typeof raw !== 'string' || raw === '') return null
  const n = Number.parseInt(raw, 10)
  return Number.isFinite(n) ? n : null
}

function parse(raw) {
  try {
    return JSON.parse(raw)
  } catch (err) {
    return null
  }
}
