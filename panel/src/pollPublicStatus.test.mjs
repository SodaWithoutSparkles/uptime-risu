import test from 'node:test'
import assert from 'node:assert/strict'
import { pollPublicStatus } from './pollPublicStatus.js'

function fakeClock() {
  return {
    setInterval(fn, ms) {
      assert.equal(ms, 15000)
      this.tick = fn
      return fn
    },
    clearInterval(fn) {
      assert.equal(fn, this.tick)
      this.tick = null
    },
    setTimeout(fn) {
      this.timeout = fn
      return fn
    },
    clearTimeout(fn) {
      assert.equal(fn, this.timeout)
      this.timeout = null
    },
  }
}

const up = { kind: 'ok', data: { monitors: [{ id: 'api', state: 'UP' }] } }
const down = { kind: 'ok', data: { monitors: [{ id: 'api', state: 'DOWN' }] } }

test('public overview keeps the tree during refresh, warns on failure and recovers', async () => {
  const clock = fakeClock()
  const views = []
  const replies = [up, { kind: 'error', status: 503, error: 'offline' }, down]
  const poll = pollPublicStatus(async () => replies.shift(), (v) => views.push(v), clock)
  await Promise.resolve()
  assert.deepEqual(views, [{ status: 'ready', data: up.data, error: '' }])
  const tick = clock.tick()
  assert.equal(views.length, 1)
  await tick
  assert.deepEqual(views[1], { status: 'ready', data: up.data, error: 'offline' })
  await poll.refresh()
  assert.deepEqual(views[2], { status: 'ready', data: down.data, error: '' })
  poll.stop()
  assert.equal(clock.tick, null)
})

test('revoked or disabled status immediately clears the previous document', async () => {
  for (const status of [401, 403, 404]) {
    const clock = fakeClock()
    const replies = [up, { kind: 'error', status }, { kind: 'error', status: 503 }]
    let view
    const poll = pollPublicStatus(async () => replies.shift(), (v) => { view = v }, clock)
    await Promise.resolve()
    assert.equal(view.data, up.data)
    await clock.tick()
    assert.equal(view.status, status === 404 ? 'disabled' : 'error')
    assert.equal(view.data, null)
    await clock.tick()
    assert.equal(view.data, null)
    poll.stop()
  }
})

test('polling and retry share one request and ignore completion after unmount', async () => {
  const clock = fakeClock()
  const signals = []
  const views = []
  let finish
  const poll = pollPublicStatus((signal) => {
    signals.push(signal)
    return new Promise((resolve) => { finish = resolve })
  }, (v) => views.push(v), clock)
  await clock.tick()
  await poll.refresh()
  assert.equal(signals.length, 1)
  poll.stop()
  assert.equal(signals[0].aborted, true)
  finish(up)
  await Promise.resolve()
  assert.equal(clock.timeout, null)
  assert.deepEqual(views, [])
})

test('a hung request times out and the next tick can retry', async () => {
  const clock = fakeClock()
  const views = []
  const poll = pollPublicStatus((signal) => {
    if (views.length) return up
    return new Promise((_, reject) => signal.addEventListener('abort', () => reject(new Error('aborted'))))
  }, (v) => views.push(v), clock)
  clock.timeout()
  await Promise.resolve()
  assert.equal(views[0].status, 'error')
  await clock.tick()
  assert.equal(views[1].data, up.data)
  poll.stop()
})
