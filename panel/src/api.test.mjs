// api.test.mjs — the token and server plumbing of §16 Phase 6, checked without a browser.
//
// The tests load a fresh panel API module for each tab and supply storage and
// fetch fakes. The stream is a plain `fetch` response body, so an
// in-memory `ReadableStream` is enough to exercise its SSE parser.

import test from 'node:test'
import assert from 'node:assert/strict'

import {
  API_BASE_KEY,
  DEFAULT_UPDATE_MODE,
  TOKEN_KEY,
  UPDATE_MODE_KEY,
  UPDATE_MODES,
  getUpdateMode,
  resolveApiBase,
  resolvePublicOrigin,
  resolveUpdateMode,
  setUpdateMode,
} from './api.js'

let api
let loadCount = 0

function loadTab() {
  return import(`./api.js?tab=${loadCount++}`)
}

test.beforeEach(async () => {
  api = await loadTab()
})

const originals = {
  fetch: globalThis.fetch,
  sessionStorage: globalThis.sessionStorage,
  localStorage: globalThis.localStorage,
  window: globalThis.window,
}

function memoryStorage(initial = {}) {
  const map = new Map(Object.entries(initial))
  return {
    getItem: (key) => (map.has(key) ? map.get(key) : null),
    setItem: (key, value) => map.set(key, String(value)),
    removeItem: (key) => map.delete(key),
  }
}

/** A page stand-in: the panel resolves relative API bases against its location. */
function fakeWindow(href = 'https://panel.example/status') {
  globalThis.window = { location: { href, origin: new URL(href).origin } }
}

function response(status, body = '') {
  return {
    status,
    ok: status >= 200 && status < 300,
    text: async () => body,
    json: async () => JSON.parse(body),
  }
}

/** A saved token record, already bound to `origin` (default: the fake page). */
function storedToken(token, origin = 'https://panel.example') {
  return { 'risu.token': JSON.stringify({ origin, token }) }
}

/**
 * A fetch stand-in that answers with an SSE body carrying `chunks`. The body
 * stays open, so a test ends it by calling the stream's `close()`, which aborts
 * the request and errors the pending read.
 */
function streamFetch(chunks, calls = []) {
  return (url, init) => {
    calls.push({ url, init })
    const encoder = new TextEncoder()
    let controller
    const body = new ReadableStream({
      start(c) {
        controller = c
        for (const chunk of chunks) c.enqueue(encoder.encode(chunk))
      },
    })
    const signal = init && init.signal
    if (signal) {
      signal.addEventListener('abort', () => {
        try {
          controller.error(new Error('aborted'))
        } catch (err) {
          // The stream already ended.
        }
      })
    }
    return Promise.resolve({ status: 200, headers: new Headers({ 'Content-Type': 'text/event-stream' }), body })
  }
}

/**
 * A fetch stand-in whose SSE body carries `chunks` and then ends. A daemon can
 * close a stream right after a frame body, before the blank-line separator.
 */
function endingStreamFetch(chunks, calls = []) {
  return (url, init) => {
    calls.push({ url, init })
    const encoder = new TextEncoder()
    return Promise.resolve({
      status: 200,
      headers: new Headers({ 'Content-Type': 'text/event-stream; charset=utf-8' }),
      body: new ReadableStream({
        start(controller) {
          for (const chunk of chunks) controller.enqueue(encoder.encode(chunk))
          controller.close()
        },
      }),
    })
  }
}

/** Let the stream's async read loop run. */
function flushStream() {
  return new Promise((resolve) => setTimeout(resolve, 20))
}

function restore() {
  for (const key of ['fetch', 'sessionStorage', 'localStorage', 'window']) {
    if (originals[key] === undefined) delete globalThis[key]
    else globalThis[key] = originals[key]
  }
}

test('a saved token is attached as a Bearer header to every fetch, and can be cleared', async () => {
  const calls = []
  try {
    globalThis.sessionStorage = memoryStorage()
    assert.equal(api.getToken(), null, 'no token means no header')
    assert.equal(api.saveConnection('', '  s3cret  '), true)
    assert.equal(api.getToken(), 's3cret', 'the stored token is trimmed')

    globalThis.fetch = async (url, init) => {
      calls.push({ url, init })
      return response(200, '{"probe":{}}')
    }

    assert.equal((await api.fetchSnapshot()).kind, 'ok')
    assert.equal((await api.fetchPublicStatus()).kind, 'ok')
    assert.equal((await api.ackIncident('inc 1')).kind, 'ok')

    assert.equal(calls[0].url, '/api/v1/state')
    assert.equal(calls[1].url, '/api/v1/status')
    for (const call of calls) {
      assert.equal(
        new Headers(call.init.headers).get('authorization'),
        'Bearer s3cret',
        `${call.url} must carry the bearer token`,
      )
    }

    api.clearToken()
    assert.equal(api.getToken(), null)
    calls.length = 0
    await api.fetchSnapshot()
    assert.equal(new Headers(calls[0].init.headers).get('authorization'), null)
  } finally {
    restore()
  }
})

test('the token is stored in the documented sessionStorage key, bound to the current origin', () => {
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow('https://panel.example/status')

    api.saveConnection('', '  abc  ')
    assert.equal(TOKEN_KEY, 'risu.token')
    assert.deepEqual(
      JSON.parse(globalThis.sessionStorage.getItem('risu.token')),
      { origin: 'https://panel.example', token: 'abc' },
      'the record is JSON with the normalised origin and the trimmed token',
    )

    api.saveConnection('https://risu.example.com', 'remote')
    assert.deepEqual(JSON.parse(globalThis.sessionStorage.getItem('risu.token')), {
      origin: 'https://risu.example.com',
      token: 'remote',
    })

    api.clearToken()
    assert.equal(globalThis.sessionStorage.getItem('risu.token'), null, 'clearing removes the key')
  } finally {
    restore()
  }
})

test('a token is sent only to the origin it is bound to', async () => {
  const calls = []
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow('https://panel.example/status')
    globalThis.fetch = async (url, init) => {
      calls.push({ url, init })
      return response(200, '{}')
    }

    api.saveConnection('https://a.example', 'a-token')
    await api.fetchSnapshot()
    assert.equal(calls[0].url, 'https://a.example/api/v1/state')
    assert.equal(new Headers(calls[0].init.headers).get('authorization'), 'Bearer a-token')
    assert.equal(api.getToken(), 'a-token', 'the current origin may read it')

    // A sibling tab can update the shared setting. This tab stays on A.
    globalThis.localStorage.setItem(API_BASE_KEY, 'https://b.example')
    assert.equal(api.getToken(), 'a-token')
    await api.fetchSnapshot()
    assert.equal(calls[1].url, 'https://a.example/api/v1/state')
    assert.equal(new Headers(calls[1].init.headers).get('authorization'), 'Bearer a-token')

    const reloaded = await loadTab()
    assert.equal(reloaded.getToken(), null)
    await reloaded.fetchSnapshot()
    assert.equal(calls[2].url, 'https://b.example/api/v1/state')
    assert.equal(new Headers(calls[2].init.headers).get('authorization'), null)
  } finally {
    restore()
  }
})

test('a legacy raw token or a record without a valid origin is ignored, not sent', async () => {
  const calls = []
  try {
    globalThis.localStorage = memoryStorage()
    fakeWindow('https://panel.example/status')
    globalThis.localStorage.setItem(API_BASE_KEY, 'https://a.example')
    globalThis.fetch = async (url, init) => {
      calls.push({ url, init })
      return response(200, '{}')
    }

    const unbound = [
      'legacy-raw-token',
      JSON.stringify('just-a-string'),
      JSON.stringify({ token: 'no-origin' }),
      JSON.stringify({ origin: '', token: 'empty-origin' }),
      JSON.stringify({ origin: 'not a url', token: 'bad-origin' }),
      JSON.stringify({ origin: 'https://a.example/', token: 'unnormalised' }),
      JSON.stringify({ origin: 'https://a.example' }),
      '{"token":',
    ]
    for (const raw of unbound) {
      globalThis.sessionStorage = memoryStorage({ 'risu.token': raw })
      assert.equal(api.getToken(), null, `${raw} is not an origin-bound record`)
      calls.length = 0
      await api.fetchSnapshot()
      assert.equal(new Headers(calls[0].init.headers).get('authorization'), null, `${raw} must not be sent`)
    }

    globalThis.sessionStorage = memoryStorage({ 'risu.token': 'legacy-raw-token' })
    await api.fetchSnapshot()
    assert.equal(
      globalThis.sessionStorage.getItem('risu.token'),
      'legacy-raw-token',
      'an ignored legacy value is left alone so signing in can replace it',
    )
  } finally {
    restore()
  }
})

test('a late snapshot cannot undo a completed refresh while a newer poll is in flight', async () => {
  const replies = []
  try {
    globalThis.fetch = () => new Promise((resolve) => replies.push(resolve))
    const slow = api.fetchSnapshot()
    const refresh = api.fetchSnapshot()
    const poll = api.fetchSnapshot()
    replies[1](response(200, '{"probe":{"id":"new"}}'))
    assert.equal((await refresh).data.probe.id, 'new')
    replies[0](response(200, '{"probe":{"id":"old"}}'))
    assert.equal((await slow).kind, 'superseded')
    replies[2](response(403))
    assert.equal((await poll).kind, 'denied')
  } finally {
    restore()
  }
})

test('401 is unauthenticated and 403 is denied: distinct remedies, distinct kinds', async () => {
  try {
    globalThis.sessionStorage = memoryStorage({ 'risu.token': 'unknown' })

    globalThis.fetch = async () => response(401, 'unauthorized\n')
    const unauth = await api.fetchSnapshot()
    assert.equal(unauth.kind, 'unauthenticated')
    assert.equal(unauth.status, 401)

    globalThis.fetch = async () => response(403, 'forbidden\n')
    const denied = await api.fetchSnapshot()
    assert.equal(denied.kind, 'denied')
    assert.equal(denied.status, 403)
  } finally {
    restore()
  }
})

test('a 404 from the public status route is an error kind the classifier can recognise', async () => {
  try {
    globalThis.sessionStorage = memoryStorage()
    globalThis.fetch = async () => response(404, 'not found\n')
    const result = await api.fetchPublicStatus()
    assert.equal(result.kind, 'error')
    assert.equal(result.status, 404)
  } finally {
    restore()
  }
})

test('with no stored server the API stays same-origin and push URLs use the page origin', async () => {
  const calls = []
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()

    assert.equal(api.getApiBase(), '/api/v1')
    assert.equal(api.getServerLabel(), '')
    assert.equal(
      api.pushEndpoint('mon 1'),
      'https://panel.example/api/v1/push/mon%201',
      'the default push URL is exactly the page origin plus the API path',
    )

    globalThis.fetch = async (url) => {
      calls.push(url)
      return response(200, '{}')
    }
    await api.fetchSnapshot()
    await api.fetchPublicStatus()
    await api.ackIncident('inc 1')

    assert.deepEqual(calls, [
      '/api/v1/state',
      '/api/v1/status',
      '/api/v1/incidents/inc%201/acknowledge',
    ])
  } finally {
    restore()
  }
})

test('a configured server moves every request to that daemon', async () => {
  const calls = []
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage({ 'risu.token': 'tok' })
    fakeWindow()

    globalThis.localStorage.setItem(API_BASE_KEY, 'https://risu.example.com')
    assert.equal(api.getApiBase(), 'https://risu.example.com/api/v1')
    assert.equal(api.getServerLabel(), 'https://risu.example.com')

    globalThis.fetch = async (url) => {
      calls.push(url)
      return response(200, '{}')
    }
    await api.fetchSnapshot()
    await api.fetchPublicStatus()
    await api.ackIncident('inc 1')

    assert.deepEqual(calls, [
      'https://risu.example.com/api/v1/state',
      'https://risu.example.com/api/v1/status',
      'https://risu.example.com/api/v1/incidents/inc%201/acknowledge',
    ])

    assert.equal(api.pushEndpoint('mon 1'), 'https://risu.example.com/api/v1/push/mon%201')
  } finally {
    restore()
  }
})

test('the stored server normalises trailing slashes and an existing /api/v1 suffix', async () => {
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    for (const [label, base] of [
      ['  https://risu.example.com/  ', 'https://risu.example.com/api/v1'],
      ['https://risu.example.com:8080/api/v1', 'https://risu.example.com:8080/api/v1'],
      ['https://risu.example.com:8080/api/v1/', 'https://risu.example.com:8080/api/v1'],
      ['https://risu.example.com///', 'https://risu.example.com/api/v1'],
    ]) {
      assert.equal(api.saveConnection(label, ''), true)
      const reloaded = await loadTab()
      assert.equal(reloaded.getApiBase(), base)
      assert.equal(reloaded.getServerLabel(), label.trim())
    }
  } finally {
    restore()
  }
})

test('a tampered or non-server value is rejected in favour of the same-origin default', async () => {
  const rejected = [
    'javascript:alert(1)',
    'data:text/html,x',
    '//evil.example',
    'https://user:pass@host',
    'https://host/path/other',
    'ftp://host',
    'not a url',
    'https://host/?q=1',
    'https://host/#frag',
    'https://host/api/v2',
  ]
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage(storedToken('s3cret'))
    fakeWindow()

    for (const value of rejected) {
      assert.equal(resolveApiBase(value), null, `${value} must not become an API base`)
      globalThis.localStorage.setItem(API_BASE_KEY, value)
      const reloaded = await loadTab()
      assert.equal(reloaded.getApiBase(), '/api/v1', `${value} in storage must fall back to the default`)
      assert.equal(reloaded.getToken(), null)
    }

    // The token never follows a tampered value: requests and the push template
    // both resolve against the page's own origin.
    const calls = []
    globalThis.fetch = async (url, init) => {
      calls.push({ url, authorization: new Headers(init.headers).get('authorization') })
      return response(200, '{}')
    }
    globalThis.localStorage.setItem(API_BASE_KEY, 'https://user:pass@evil.example')
    await api.fetchSnapshot()
    await api.ackIncident('inc 1')
    assert.deepEqual(calls, [
      { url: '/api/v1/state', authorization: null },
      { url: '/api/v1/incidents/inc%201/acknowledge', authorization: null },
    ])
    assert.equal(api.pushEndpoint('mon'), 'https://panel.example/api/v1/push/mon')
    assert.equal(api.getServerLabel(), 'https://user:pass@evil.example', 'the form still shows what was stored')
  } finally {
    restore()
  }
})

test('resolveApiBase accepts only bare http(s) server URLs and normalises them', () => {
  const accepted = [
    ['https://host', 'https://host/api/v1'],
    ['http://host:8080/', 'http://host:8080/api/v1'],
    ['https://host/api/v1', 'https://host/api/v1'],
    ['  https://host/api/v1//  ', 'https://host/api/v1'],
    ['', '/api/v1'],
  ]
  for (const [stored, want] of accepted) {
    assert.equal(resolveApiBase(stored), want, `${stored} -> ${want}`)
  }
})

test('clearing the server restores the same-origin default', async () => {
  const calls = []
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()

    globalThis.localStorage.setItem(API_BASE_KEY, 'https://risu.example.com')
    assert.notEqual(api.getApiBase(), '/api/v1')

    api.saveConnection('', '')
    api = await loadTab()
    assert.equal(api.getApiBase(), '/api/v1')
    assert.equal(api.getServerLabel(), '')
    assert.equal(globalThis.localStorage.getItem(API_BASE_KEY), null, 'clearing removes the key')

    globalThis.fetch = async (url) => {
      calls.push(url)
      return response(200, '{}')
    }
    await api.fetchSnapshot()
    assert.deepEqual(calls, ['/api/v1/state'])
    assert.equal(api.pushEndpoint('mon'), 'https://panel.example/api/v1/push/mon')
  } finally {
    restore()
  }
})

test('the stream sends Authorization over fetch and never puts the token in the URL', async () => {
  const calls = []
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()
    api.saveConnection('', 'tok en/?')
    globalThis.fetch = streamFetch([], calls)

    const stream = api.openStream({ lastEventId: 7 })
    await flushStream()

    assert.equal(calls.length, 1)
    // Default: a root-absolute path the page's own origin resolves.
    const url = new URL(calls[0].url, 'https://panel.example/')
    assert.equal(url.pathname, '/api/v1/events')
    assert.equal(url.searchParams.get('last_event_id'), '7')
    assert.equal(url.searchParams.get('access_token'), null, 'the token must never be in the URL')
    assert.equal(new Headers(calls[0].init.headers).get('authorization'), 'Bearer tok en/?')
    stream.close()

    // Configured: the stream follows the daemon, but the page-origin token does
    // not follow it, and the cursor alone stays in the query.
    globalThis.localStorage.setItem(API_BASE_KEY, 'https://risu.example.com')
    calls.length = 0
    const reloaded = await loadTab()
    const upstream = reloaded.openStream({ lastEventId: 9 })
    await flushStream()
    const remote = new URL(calls[0].url)
    assert.equal(remote.origin, 'https://risu.example.com')
    assert.equal(remote.pathname, '/api/v1/events')
    assert.equal(remote.searchParams.get('last_event_id'), '9')
    assert.equal(remote.searchParams.get('access_token'), null)
    assert.equal(new Headers(calls[0].init.headers).get('authorization'), null, 'a token bound elsewhere is not sent')
    upstream.close()
  } finally {
    restore()
  }
})

test('the stream carries no Authorization when no bound token is saved', async () => {
  const calls = []
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage({ 'risu.token': 'legacy-raw' })
    fakeWindow()
    globalThis.fetch = streamFetch([], calls)

    const stream = api.openStream({ lastEventId: 0 })
    await flushStream()
    assert.equal(calls.length, 1)
    assert.equal(new Headers(calls[0].init.headers).get('authorization'), null)
    stream.close()
  } finally {
    restore()
  }
})

test('the fetch stream parses SSE frames: comments, multi-line data and every event kind', async () => {
  const events = []
  const results = []
  let opened = 0
  const frames = [
    // A heartbeat comment is keepalive, not an event.
    ': heartbeat\n\n',
    // Split mid-JSON and mid-frame: the parser must buffer, not panic.
    'id: 12\nevent: transition\ndata: {"id":12,\n',
    'data: "resource_id":"web"}\n\n',
    'event: resync\ndata: {"reason":"replay_unavailable"}\n\n',
    'event: result\ndata: {"monitor_id":"m1","at":"2026-11-02T00:00:00Z","latency_ms":12}\n\n',
    ': heartbeat\n\n',
  ]
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()
    globalThis.fetch = streamFetch(frames)

    const stream = api.openStream({
      onOpen: () => opened++,
      onEvent: (message) => events.push(message),
      onResult: (result) => results.push(result),
    })
    await flushStream()

    assert.equal(opened, 1, 'the stream reports one open')
    assert.deepEqual(events, [
      { event: 'transition', id: 12, data: { id: 12, resource_id: 'web' } },
      { event: 'resync', id: null, data: { reason: 'replay_unavailable' } },
    ])
    assert.deepEqual(results, [{ monitor_id: 'm1', at: '2026-11-02T00:00:00Z', latency_ms: 12 }])
    stream.close()
  } finally {
    restore()
  }
})

test('a pending frame at EOF is dispatched before the reconnect', async () => {
  const results = []
  const events = []
  const opened = []
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()

    // A live-only result frame with no trailing blank line.
    globalThis.fetch = endingStreamFetch(['event: result\ndata: {"latency_ms":1}\n'])
    let stream = api.openStream({
      retryMs: 60_000,
      onOpen: () => opened.push(1),
      onEvent: (message) => events.push(message),
      onResult: (result) => results.push(result),
    })
    try {
      await flushStream()
      assert.equal(opened.length, 1, 'the stream opened')
      assert.deepEqual(results, [{ latency_ms: 1 }], 'the final result is not lost')
    } finally {
      stream.close()
    }

    // The final line has no trailing newline at all.
    results.length = 0
    globalThis.fetch = endingStreamFetch(['event: result\ndata: {"latency_ms":2}'])
    stream = api.openStream({ retryMs: 60_000, onResult: (result) => results.push(result) })
    try {
      await flushStream()
      assert.deepEqual(results, [{ latency_ms: 2 }], 'a final line without a newline is still a line')
    } finally {
      stream.close()
    }

    // A keepalive comment at EOF is not an event, so nothing is dispatched.
    results.length = 0
    events.length = 0
    globalThis.fetch = endingStreamFetch([': keepalive'])
    stream = api.openStream({
      retryMs: 60_000,
      onEvent: (message) => events.push(message),
      onResult: (result) => results.push(result),
    })
    try {
      await flushStream()
      assert.deepEqual(results, [], 'a comment-only tail emits no result')
      assert.deepEqual(events, [], 'a comment-only tail emits no event')
    } finally {
      stream.close()
    }

    // An event name alone is not a payload: it must not call the handler with
    // an empty body parsed as null.
    results.length = 0
    events.length = 0
    globalThis.fetch = endingStreamFetch(['event: result\n'])
    stream = api.openStream({
      retryMs: 60_000,
      onEvent: (message) => events.push(message),
      onResult: (result) => results.push(result),
    })
    try {
      await flushStream()
      assert.deepEqual(results, [], 'a bare event name at EOF emits no result')
      assert.deepEqual(events, [], 'a bare event name at EOF emits no event')
    } finally {
      stream.close()
    }
  } finally {
    restore()
  }
})

test('a final transition frame at EOF preserves its id as the reconnect cursor', async () => {
  const calls = []
  const events = []
  let cursor = 0
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()

    const first = endingStreamFetch(['id: 7\nevent: transition\ndata: {"id":7}\n'], calls)
    const later = streamFetch([], calls)
    globalThis.fetch = (url, init) => (calls.length === 0 ? first(url, init) : later(url, init))

    const stream = api.openStream({
      retryMs: 10,
      cursor: () => cursor,
      onEvent: (message) => {
        events.push(message)
        cursor = message.id
      },
    })
    try {
      await flushStream()

      assert.deepEqual(events, [{ event: 'transition', id: 7, data: { id: 7 } }], 'the final transition is applied')
      assert.ok(calls.length >= 2, 'the stream reconnects after EOF')
      const retry = new URL(calls[1].url, 'https://panel.example/')
      assert.equal(retry.searchParams.get('last_event_id'), '7', 'the reconnect resumes from the flushed id')
    } finally {
      stream.close()
    }
  } finally {
    restore()
  }
})

test('include=results asks for the projection and ignores a stray result without a handler', async () => {
  const calls = []
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()
    globalThis.fetch = streamFetch(['event: result\ndata: {"monitor_id":"m1"}\n\n'], calls)

    const stream = api.openStream({ includeResults: true, lastEventId: 4 })
    await flushStream()
    const url = new URL(calls[0].url, 'https://panel.example/')
    assert.equal(url.searchParams.get('include'), 'results')
    assert.equal(url.searchParams.get('last_event_id'), '4', 'the transition cursor is unchanged')
    stream.close()

    // The default tier does not ask for results.
    calls.length = 0
    globalThis.fetch = streamFetch([], calls)
    const plain = api.openStream({ lastEventId: 0 })
    await flushStream()
    const plainUrl = new URL(calls[0].url, 'https://panel.example/')
    assert.equal(plainUrl.searchParams.get('include'), null)
    plain.close()
  } finally {
    restore()
  }
})

test('a failed connection reconnects at the current cursor and reports onError(2)', async () => {
  const calls = []
  const errors = []
  let cursor = 3
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()
    globalThis.fetch = (url, init) => {
      calls.push({ url, init })
      if (calls.length === 1) {
        // A non-2xx response is a failed connection, exactly like a network error.
        return Promise.resolve({ status: 503, ok: false, body: null, text: async () => 'unavailable' })
      }
      return streamFetch([': heartbeat\n\n'])(url, init)
    }

    const stream = api.openStream({
      cursor: () => cursor,
      retryMs: 10,
      onError: (code) => {
        errors.push(code)
        cursor = 11
      },
    })
    await flushStream()

    assert.ok(calls.length >= 2, 'the stream retries after retryMs')
    const first = new URL(calls[0].url, 'https://panel.example/')
    const second = new URL(calls[1].url, 'https://panel.example/')
    assert.equal(first.searchParams.get('last_event_id'), '3', 'the first open uses the saved cursor')
    assert.equal(second.searchParams.get('last_event_id'), '11', 'the retry resumes from the current cursor')
    assert.deepEqual(errors, [2])
    stream.close()
  } finally {
    restore()
  }
})

test('a network error schedules the same reconnect', async () => {
  const calls = []
  const errors = []
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()
    globalThis.fetch = (url, init) => {
      calls.push({ url, init })
      if (calls.length === 1) return Promise.reject(new Error('connection refused'))
      return streamFetch([': heartbeat\n\n'])(url, init)
    }

    const stream = api.openStream({ retryMs: 10, onError: (code) => errors.push(code) })
    await flushStream()

    assert.ok(calls.length >= 2, 'a rejected fetch retries after retryMs')
    assert.deepEqual(errors, [2])
    stream.close()
  } finally {
    restore()
  }
})

test('close() aborts the request and stops reconnecting', async () => {
  const calls = []
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()
    globalThis.fetch = streamFetch([], calls)

    const stream = api.openStream({ retryMs: 10 })
    await flushStream()
    assert.equal(calls.length, 1)

    const signal = calls[0].init.signal
    assert.equal(signal.aborted, false)
    stream.close()
    assert.equal(signal.aborted, true, 'close() aborts the in-flight request')

    await new Promise((resolve) => setTimeout(resolve, 40))
    assert.equal(calls.length, 1, 'no reconnect is scheduled after close')
  } finally {
    restore()
  }
})

// ---------------------------------------------------------------------------
// Update tier preference
// ---------------------------------------------------------------------------

test('the update tier defaults to transitions, round-trips, and rejects untrusted values', () => {
  try {
    globalThis.localStorage = memoryStorage()

    assert.equal(DEFAULT_UPDATE_MODE, 'transitions')
    assert.equal(getUpdateMode(), 'transitions', 'nothing stored means the default')
    assert.deepEqual(UPDATE_MODES, ['results', 'transitions', 'polling'])

    for (const mode of UPDATE_MODES) {
      setUpdateMode(mode)
      assert.equal(getUpdateMode(), mode)
      assert.equal(globalThis.localStorage.getItem(UPDATE_MODE_KEY), mode, 'the tier is persisted')
    }

    // A tampered value is untrusted input, not a crash.
    for (const value of ['bogus', '', 'RESULTS', 'results ', null, 42, undefined]) {
      assert.equal(resolveUpdateMode(value), 'transitions', `${value} resolves to the default`)
    }
    globalThis.localStorage.setItem(UPDATE_MODE_KEY, 'live')
    assert.equal(getUpdateMode(), 'transitions', 'a stored junk value falls back to the default')

    setUpdateMode('bogus')
    assert.equal(globalThis.localStorage.getItem(UPDATE_MODE_KEY), null, 'an invalid write clears the key')
    assert.equal(getUpdateMode(), 'transitions')
  } finally {
    restore()
  }
})

test('the update tier degrades to the default when storage is unavailable', () => {
  try {
    delete globalThis.localStorage
    assert.equal(getUpdateMode(), 'transitions')
    assert.doesNotThrow(() => setUpdateMode('results'))
    assert.equal(getUpdateMode(), 'transitions')
  } finally {
    restore()
  }
})

// ---------------------------------------------------------------------------
// risu.public_url
// ---------------------------------------------------------------------------

test('a valid public_url origin replaces the API origin in the push endpoint', () => {
  try {
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow('https://panel.example/status')
    globalThis.localStorage.setItem(API_BASE_KEY, 'https://api.example.com')

    assert.equal(resolvePublicOrigin('https://public.example.com'), 'https://public.example.com')
    assert.equal(resolvePublicOrigin('https://public.example.com/'), 'https://public.example.com')
    assert.equal(resolvePublicOrigin('https://public.example.com:8443'), 'https://public.example.com:8443')

    assert.equal(
      api.pushEndpoint('mon 1', 'https://public.example.com'),
      'https://public.example.com/api/v1/push/mon%201',
    )
    assert.equal(
      api.pushEndpoint('mon', 'https://public.example.com:8443/'),
      'https://public.example.com:8443/api/v1/push/mon',
      'a port and trailing slash are preserved/normalised',
    )

    // Everything else keeps the configured API origin.
    const rejected = [
      'https://public.example.com/risu',
      // Only '' or exactly '/' is an origin: extra slashes are a path.
      'https://public.example.com///',
      'http://public.example.com:8443///',
      'https://user:pass@public.example.com',
      'https://public.example.com/?q=1',
      'https://public.example.com/#frag',
      // A bare delimiter leaves `search`/`hash` empty in URL, but the daemon
      // rejects them and an origin cannot contain either character.
      'https://public.example.com/?',
      'https://public.example.com/#',
      'javascript:alert(1)',
      '//evil.example',
      'not a url',
      '',
      null,
      undefined,
    ]
    for (const value of rejected) {
      assert.equal(resolvePublicOrigin(value), null, `${value} is not an origin`)
      assert.equal(
        api.pushEndpoint('mon', value),
        'https://api.example.com/api/v1/push/mon',
        `${value} falls back to the API origin`,
      )
    }
  } finally {
    restore()
  }
})

// ---------------------------------------------------------------------------
// Warnings view (§4.7)
// ---------------------------------------------------------------------------

// fetchWarnings is new for Phase 4, so import it inside the tests: a missing
// export then reports as a failed test instead of breaking this whole file.
async function warningsApi() {
  return api
}

test('fetchWarnings GETs <base>/warnings and passes the requestJSON result through (§4.7)', async () => {
  const calls = []
  try {
    const { fetchWarnings } = await warningsApi()
    assert.equal(typeof fetchWarnings, 'function', 'api.js must export fetchWarnings')

    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage(storedToken('tok'))
    fakeWindow()

    const payload = {
      warnings: [
        { id: 'exec.missing_dependency', severity: 'warning', path: 'monitors[0]', message: 'not found in PATH' },
      ],
    }
    globalThis.fetch = async (url, init) => {
      calls.push({ url, init })
      return response(200, JSON.stringify(payload))
    }

    const result = await fetchWarnings()

    assert.equal(calls.length, 1)
    assert.equal(calls[0].url, '/api/v1/warnings', 'the warnings route hangs off the API base')
    const method = calls[0].init && calls[0].init.method
    assert.ok(method === undefined || method === 'GET', `fetchWarnings must send GET, got ${method}`)
    assert.equal(
      new Headers(calls[0].init.headers).get('authorization'),
      'Bearer tok',
      'the warnings request carries the bearer token like every other fetch',
    )
    assert.deepEqual(result, { kind: 'ok', status: 200, data: payload }, 'the requestJSON result is passed through unchanged')
  } finally {
    restore()
  }
})

test('fetchWarnings maps 403 to denied and 401 to unauthenticated (§4.7)', async () => {
  try {
    const { fetchWarnings } = await warningsApi()
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()

    globalThis.fetch = async () => response(403, 'forbidden\n')
    const denied = await fetchWarnings()
    assert.equal(denied.kind, 'denied')
    assert.equal(denied.status, 403)

    globalThis.fetch = async () => response(401, 'unauthorized\n')
    const unauthenticated = await fetchWarnings()
    assert.equal(unauthenticated.kind, 'unauthenticated')
    assert.equal(unauthenticated.status, 401)
  } finally {
    restore()
  }
})

// warningRows lives in warnings.js: it is presentation logic for the new
// warnings view, not panel state, so keeping it out of store.js leaves the store
// focused on snapshot/delta handling. It takes the endpoint document
// (`{ warnings: [...] }`, §10.2) and returns the rows in render order.
async function warningsModule() {
  return import('./warnings.js')
}

test('warningRows sorts errors before warnings and stays stable by id then path (§4.7)', async () => {
  const { warningRows } = await warningsModule()
  assert.equal(typeof warningRows, 'function', 'warnings.js must export warningRows')

  const data = {
    warnings: [
      { id: 'w2', severity: 'warning', path: 'monitors.b', message: 'warn b' },
      { id: 'w1', severity: 'error', path: 'monitors.b', message: 'err b' },
      { id: 'w1', severity: 'error', path: 'monitors.a', message: 'err a' },
      { id: 'w9', severity: 'error', path: 'p', message: 'first' },
      { id: 'w3', severity: 'warning', path: 'monitors.a', message: 'warn a' },
      { id: 'w9', severity: 'error', path: 'p', message: 'second' },
    ],
  }
  const originalOrder = data.warnings.map((w) => `${w.id}/${w.message}`)

  const rows = warningRows(data)

  assert.deepEqual(
    rows.map((r) => `${r.severity}/${r.id}/${r.path}/${r.message}`),
    [
      'error/w1/monitors.a/err a',
      'error/w1/monitors.b/err b',
      'error/w9/p/first',
      'error/w9/p/second',
      'warning/w2/monitors.b/warn b',
      'warning/w3/monitors.a/warn a',
    ],
    'errors first, then id, then path; equal keys keep their original order',
  )
  assert.deepEqual(
    data.warnings.map((w) => `${w.id}/${w.message}`),
    originalOrder,
    'the helper is pure: it does not reorder the input document',
  )
})

test('warningRows tolerates missing fields and returns [] for empty or malformed input (§4.7)', async () => {
  const { warningRows } = await warningsModule()

  const rows = warningRows({
    warnings: [
      { message: 'no id, path or severity' },
      { id: 'a', severity: 'error' },
      { path: 'monitors[2]', severity: 'warning' },
      { id: 'c', severity: 'warning', path: 'p' },
    ],
  })
  assert.equal(rows.length, 4, 'a row with missing fields is still a row')
  assert.equal(rows[0].severity, 'error')
  assert.equal(rows[1].severity, 'error')
  assert.equal(rows[2].severity, 'warning')
  assert.equal(rows[3].severity, 'warning')

  for (const bad of [undefined, null, {}, { warnings: null }, { warnings: {} }, { warnings: 'nope' }, 'nope', 42, []]) {
    assert.deepEqual(warningRows(bad), [], `${JSON.stringify(bad)} has no warning rows`)
  }
  assert.deepEqual(warningRows({ warnings: [] }), [])
})

// ---------------------------------------------------------------------------
// Phase 9: public drill-down, silence management and the global incident list
// ---------------------------------------------------------------------------
//
// These modules are new for Phase 9, so they are imported per test: a missing
// export then reports as one failed test instead of a module-link crash that
// would hide every other row.

async function phase9Api() {
  return api
}

test('fetchPublicResource GETs the published detail route with an encoded id (§9b)', async () => {
  const calls = []
  try {
    const { fetchPublicResource } = await phase9Api()
    assert.equal(typeof fetchPublicResource, 'function', 'api.js must export fetchPublicResource')

    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()

    const payload = {
      resource: { kind: 'monitor', id: 'a b', name: 'A b', state: 'UP', published: true },
    }
    globalThis.fetch = async (url, init) => {
      calls.push({ url, init })
      return response(200, JSON.stringify(payload))
    }

    const result = await fetchPublicResource('a b')

    assert.equal(calls.length, 1)
    assert.equal(calls[0].url, '/api/v1/status/a%20b', 'the id is percent-encoded')
    const method = calls[0].init && calls[0].init.method
    assert.ok(method === undefined || method === 'GET', `fetchPublicResource must send GET, got ${method}`)
    assert.deepEqual(result, { kind: 'ok', status: 200, data: payload }, 'the document is passed through unchanged')
  } finally {
    restore()
  }
})

test('fetchPublicHistory sends only from and never include/kind (§9b)', async () => {
  const calls = []
  try {
    const { fetchPublicHistory } = await phase9Api()
    assert.equal(typeof fetchPublicHistory, 'function', 'api.js must export fetchPublicHistory')

    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()
    globalThis.fetch = async (url) => {
      calls.push(url)
      return response(200, '{}')
    }

    const before = Date.now()
    await fetchPublicHistory('mon/1', 3600)
    const after = Date.now()

    const url = new URL(calls[0], 'http://panel.invalid')
    assert.equal(url.pathname, '/api/v1/status/mon%2F1/history', 'a slash in the id is encoded')
    assert.deepEqual([...url.searchParams.keys()], ['from'], 'the public history query has no include, kind, to or limit')
    const from = Date.parse(url.searchParams.get('from'))
    assert.ok(Number.isFinite(from), 'from is an RFC 3339 timestamp')
    assert.ok(
      from >= before - 3_600_000 - 1000 && from <= after - 3_600_000 + 1000,
      `from must be now - rangeSeconds, got ${url.searchParams.get('from')}`,
    )

    // The default range is the authenticated view's 24 h default.
    const defaultBefore = Date.now()
    await fetchPublicHistory('web')
    const defaultUrl = new URL(calls[1], 'http://panel.invalid')
    assert.equal(defaultUrl.pathname, '/api/v1/status/web/history')
    assert.deepEqual([...defaultUrl.searchParams.keys()], ['from'])
    const defaultFrom = Date.parse(defaultUrl.searchParams.get('from'))
    assert.ok(defaultFrom >= defaultBefore - 86_400_000 - 1000 && defaultFrom <= Date.now() - 86_400_000 + 1000)
  } finally {
    restore()
  }
})

test('fetchPublicIncidents defaults to limit=50 and accepts a bound (§9b)', async () => {
  const calls = []
  try {
    const { fetchPublicIncidents } = await phase9Api()
    assert.equal(typeof fetchPublicIncidents, 'function', 'api.js must export fetchPublicIncidents')

    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()
    globalThis.fetch = async (url) => {
      calls.push(url)
      return response(200, '{"incidents":[]}')
    }

    await fetchPublicIncidents('group 1')
    await fetchPublicIncidents('web', 5)

    assert.deepEqual(calls, [
      '/api/v1/status/group%201/incidents?limit=50',
      '/api/v1/status/web/incidents?limit=5',
    ])
  } finally {
    restore()
  }
})

test('fetchSilences asks for the active set with a bounded limit (§9c)', async () => {
  const calls = []
  try {
    const { fetchSilences } = await phase9Api()
    assert.equal(typeof fetchSilences, 'function', 'api.js must export fetchSilences')

    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()
    globalThis.fetch = async (url) => {
      calls.push(url)
      return response(200, '{"silences":[]}')
    }

    await fetchSilences()
    await fetchSilences(7)

    assert.equal(calls[0], '/api/v1/alerts/silences?active=true&limit=100')
    assert.equal(calls[1], '/api/v1/alerts/silences?active=true&limit=7')
  } finally {
    restore()
  }
})

test('createSilence POSTs the exact silence body and passes the 201 row through (§9c)', async () => {
  const calls = []
  try {
    const { createSilence } = await phase9Api()
    assert.equal(typeof createSilence, 'function', 'api.js must export createSilence')

    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()

    const created = {
      id: 9,
      resource: { id: 'cluster eu', kind: 'group' },
      created_at: '2026-11-17T10:00:00Z',
      until: '2026-11-17T11:30:00Z',
      reason: 'maintenance',
      active: true,
    }
    globalThis.fetch = async (url, init) => {
      calls.push({ url, init })
      return response(201, JSON.stringify(created))
    }

    const result = await createSilence({ kind: 'group', id: 'cluster eu', minutes: 90, reason: 'maintenance' })

    assert.equal(calls.length, 1)
    assert.equal(calls[0].url, '/api/v1/alerts/silence')
    assert.equal(calls[0].init.method, 'POST')
    assert.equal(new Headers(calls[0].init.headers).get('content-type'), 'application/json')
    const body = JSON.parse(calls[0].init.body)
    assert.deepEqual(body, {
      resource: 'cluster eu',
      kind: 'group',
      duration: '90m',
      reason: 'maintenance',
    })
    assert.deepEqual(Object.keys(body).sort(), ['duration', 'kind', 'reason', 'resource'], 'no extra request keys')
    assert.deepEqual(result, { kind: 'ok', status: 201, data: created })

    // An absent reason is sent as the empty string, not omitted or null.
    await createSilence({ kind: 'monitor', id: 'api', minutes: 1 })
    assert.deepEqual(JSON.parse(calls[1].init.body), {
      resource: 'api',
      kind: 'monitor',
      duration: '1m',
      reason: '',
    })
  } finally {
    restore()
  }
})

test('deleteSilence sends DELETE, treats 204 as ok, and never parses a body (§9c)', async () => {
  const calls = []
  try {
    const { deleteSilence } = await phase9Api()
    assert.equal(typeof deleteSilence, 'function', 'api.js must export deleteSilence')

    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage(storedToken('tok'))
    fakeWindow()

    globalThis.fetch = async (url, init) => {
      calls.push({ url, init })
      return {
        status: 204,
        ok: true,
        text: async () => '',
        json: async () => {
          throw new Error('deleteSilence must not parse a response body')
        },
      }
    }

    const result = await deleteSilence(42)
    assert.equal(calls[0].url, '/api/v1/alerts/silences/42')
    assert.equal(calls[0].init.method, 'DELETE')
    assert.equal(new Headers(calls[0].init.headers).get('authorization'), 'Bearer tok')
    assert.deepEqual(result, { kind: 'ok', status: 204 })

    const encoded = await deleteSilence('a/b')
    assert.equal(calls[1].url, '/api/v1/alerts/silences/a%2Fb', 'the id is percent-encoded')
    assert.equal(encoded.kind, 'ok')
  } finally {
    restore()
  }
})

test('the new authenticated and public calls map 401/403/404 exactly like requestJSON (§9b, §9c)', async () => {
  try {
    const { createSilence, deleteSilence, fetchPublicIncidents, fetchPublicResource, fetchSilences } = await phase9Api()
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()

    const cases = [
      ['fetchPublicResource', () => fetchPublicResource('web')],
      ['fetchPublicIncidents', () => fetchPublicIncidents('web')],
      ['fetchSilences', () => fetchSilences()],
      ['createSilence', () => createSilence({ kind: 'monitor', id: 'web', minutes: 10 })],
      ['deleteSilence', () => deleteSilence(1)],
    ]

    globalThis.fetch = async () => response(401, 'unauthorized\n')
    for (const [name, call] of cases) {
      const result = await call()
      assert.equal(result.kind, 'unauthenticated', `${name} maps 401`)
      assert.equal(result.status, 401)
    }

    globalThis.fetch = async () => response(403, 'forbidden\n')
    for (const [name, call] of cases) {
      const result = await call()
      assert.equal(result.kind, 'denied', `${name} maps 403`)
      assert.equal(result.status, 403)
    }

    globalThis.fetch = async () => response(404, 'not found\n')
    for (const [name, call] of cases) {
      const result = await call()
      assert.equal(result.kind, 'error', `${name} maps 404 to error`)
      assert.equal(result.status, 404, `${name} keeps the 404 status for the not-published state`)
    }

    globalThis.fetch = async () => {
      throw new Error('connection refused')
    }
    const network = await deleteSilence(1)
    assert.equal(network.kind, 'error')
    assert.equal(network.status, 0)
  } finally {
    restore()
  }
})

test('fetchIncidents adds the optional state filter without changing the existing query (§9d)', async () => {
  const calls = []
  try {
    const { fetchIncidents } = await phase9Api()
    globalThis.localStorage = memoryStorage()
    globalThis.sessionStorage = memoryStorage()
    fakeWindow()
    globalThis.fetch = async (url) => {
      calls.push(url)
      return response(200, '{"incidents":[]}')
    }

    await fetchIncidents({ state: 'open' })
    await fetchIncidents({ kind: 'monitor', id: 'api', state: 'resolved', limit: 5 })
    await fetchIncidents({ kind: 'monitor', id: 'api' })

    assert.equal(calls[0], '/api/v1/incidents?state=open&limit=100')
    assert.equal(calls[1], '/api/v1/incidents?resource=api&kind=monitor&state=resolved&limit=5')
    assert.equal(calls[2], '/api/v1/incidents?resource=api&kind=monitor&limit=100', 'all states sends no state param')
  } finally {
    restore()
  }
})
