import { classifyPublicStatus } from './publicStatus.js'
import { SNAPSHOT_REFRESH_MS } from './store.js'

// Mount only on the anonymous overview. Manual retries and timer ticks share
// one request, and a refresh leaves the current tree in place until it settles.
export function pollPublicStatus(load, publish, clock = globalThis) {
  let stopped = false
  let pending = null
  let data = null

  async function refresh() {
    if (stopped || pending) return
    const request = new AbortController()
    pending = request
    const timeout = clock.setTimeout(() => request.abort(), SNAPSHOT_REFRESH_MS)
    let result
    try {
      result = await load(request.signal)
    } catch {
      result = null
    } finally {
      clock.clearTimeout(timeout)
      pending = null
    }
    if (stopped) return
    const next = classifyPublicStatus(result)
    // An explicit denial or disabled route withdraws the old public document.
    if (next.view === 'error' && data && ![401, 403].includes(next.status)) {
      publish({ status: 'ready', data, error: next.error })
      return
    }
    data = next.data || null
    publish({ status: next.view, data, error: next.error || '' })
  }

  refresh()
  const timer = clock.setInterval(() => {
    if (typeof document === 'undefined' || !document.hidden) return refresh()
  }, SNAPSHOT_REFRESH_MS)
  return {
    refresh,
    stop() {
      stopped = true
      clock.clearInterval(timer)
      pending?.abort()
    },
  }
}
