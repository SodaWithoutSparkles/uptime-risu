import { useEffect, useMemo, useRef, useState } from 'react'
import { fetchPublicStatus, getServerLabel, saveConnection } from './api.js'
import { StateBadge } from './Badge.jsx'
import { pollPublicStatus } from './pollPublicStatus.js'
import { publicStatusModel } from './publicStatus.js'
import { hashForSelection } from './router.js'

/**
 * The connect page (§16 Phase 6).
 *
 * `reason` says why the panel cannot use the daemon:
 *
 *   - `unauthenticated` (401): the probe is reachable but the caller is not
 *     signed in. The page is the public status view — published monitors and
 *     groups only, with withheld children reduced to a count (§11.4) — plus the
 *     form.
 *   - `error` (network, CORS, 5xx, a wrong URL) and `denied` (403): there is
 *     nothing to show and no other place to change the target, so the page is
 *     the connect form alone. Without this, an unreachable daemon left the
 *     panel in an error state with no URL control at all.
 *
 * The form stores the daemon URL in `localStorage` and the token in
 * `sessionStorage`, then reloads, so the whole shell starts again pointing at
 * the chosen daemon with credentials attached. The server field is what makes
 * one static build work both embedded (same origin, left empty) and hosted
 * elsewhere against a remote daemon. When the previous token was rejected (the
 * state request answered 401), the form says so explicitly: a rejected
 * credential is not the same as "not signed in".
 */
export default function PublicStatus({
  now,
  rejected,
  reason = 'unauthenticated',
  error = '',
  onSignIn,
}) {
  const [server, setServer] = useState(() => getServerLabel())
  const [token, setToken] = useState('')
  const [serverError, setServerError] = useState('')
  const [view, setView] = useState({ status: 'loading' })
  const poll = useRef(null)
  const connecting = reason !== 'unauthenticated'
  useEffect(() => {
    if (connecting) return
    const active = pollPublicStatus(fetchPublicStatus, setView)
    poll.current = active
    return () => {
      active.stop()
      poll.current = null
    }
  }, [connecting])
  const onRefresh = () => poll.current?.refresh()
  const model = useMemo(
    () => (view && view.status === 'ready' ? publicStatusModel(view.data, now) : null),
    [view, now],
  )

  const submit = (event) => {
    event.preventDefault()
    if (!saveConnection(server, token, !rejected)) {
      setServerError('Enter a probe origin such as https://risu.example.com, or leave the field empty.')
      return
    }
    onSignIn()
  }

  const form = (
    <form className="signin" onSubmit={submit}>
      <label htmlFor="risu-server">probe URL</label>
      <input
        id="risu-server"
        type="url"
        value={server}
        placeholder="https://risu.example.com"
        autoComplete="url"
        spellCheck={false}
        aria-invalid={serverError ? true : undefined}
        aria-describedby={serverError ? 'risu-server-error' : undefined}
        onChange={(e) => {
          setServer(e.target.value)
          setServerError('')
        }}
      />
      {serverError ? <span id="risu-server-error" role="alert" className="notice-error">{serverError}</span> : null}
      <label htmlFor="risu-token">token</label>
      <input
        id="risu-token"
        type="password"
        value={token}
        placeholder="access token"
        autoComplete="off"
        spellCheck={false}
        onChange={(e) => setToken(e.target.value)}
      />
      <button type="submit" className="range">
        {connecting ? 'Connect' : 'Sign in'}
      </button>
      <span className="muted">token kept in this tab's session storage</span>
      <span className="muted signin-hint">
        Leave the probe URL empty when the panel is served by the daemon; enter <code>http://host:port</code> for a
        hosted or dev panel.
      </span>
    </form>
  )

  return (
    <div className="public">
      <header className="topbar">
        <div className="brand">
          <span className="brand-mark">risu</span>
          <span className="probe">{connecting ? 'connect' : 'public status'}</span>
        </div>
        {!connecting && model ? (
          <div className="meta">
            <span className="muted">
              probe {model.probeName}
              {model.generatedAgeMS === null
                ? ''
                : ` · generated ${model.generatedAt} (${model.generatedAgeText})`}
            </span>
          </div>
        ) : null}
      </header>

      {connecting ? (
        <main className="public-body">
          <section className="public-note" aria-label="connect to the probe">
            <h2>Connect to a probe</h2>
            <p className={reason === 'denied' ? 'notice notice-denied' : 'notice notice-error'}>
              {reason === 'denied'
                ? 'The probe denied this token (403)'
                : `Not connected: ${error || 'the request to the probe failed'}`}
            </p>
          </section>
          {form}
        </main>
      ) : (
        <>
          <div className="banner banner-public">
            <strong>Public status view</strong>
            <span>
              {' '}
              Published resources only. Withheld children are reported as a count, never by name. Sign in for the full
              view.
            </span>
          </div>
          <main className="public-body">
            {!view || view.status === 'loading' ? <p className="muted">Loading the public status…</p> : null}

            {view && view.status === 'disabled' ? (
              <section className="public-note" aria-label="no public status">
                <h2>No public status</h2>
                <p className="muted">
                  This probe does not publish a public status view. Sign in with a token to see the full view.
                </p>
              </section>
            ) : null}

            {view && view.status === 'error' ? (
              <section className="public-note" aria-label="public status unavailable">
                <h2>Public status unavailable</h2>
                <p className="muted">{view.error || 'the public status request failed'}</p>
                <button type="button" className="range" onClick={onRefresh}>
                  retry
                </button>
              </section>
            ) : null}

            {model && view.error ? (
              <p role="status" className="notice notice-stale">
                Status may be stale. Refresh failed. {view.error}{' '}
                <button type="button" className="range" onClick={onRefresh}>retry</button>
              </p>
            ) : null}

            {model && model.empty ? <p className="muted public-note">No published resources.</p> : null}

            {model && !model.empty ? (
              <section aria-label="published resources">
                <div className="section-head">
                  <h3>published resources</h3>
                  <span className="muted">
                    {model.monitors.length} monitor{model.monitors.length === 1 ? '' : 's'} · {model.groups.length} group
                    {model.groups.length === 1 ? '' : 's'}
                  </span>
                </div>
                <ul className="tree public-tree" role="tree" aria-label="public status">
                  {model.roots.map((node) => (
                    <PublicNode key={node.key} node={node} depth={0} ancestors={new Set()} />
                  ))}
                </ul>
              </section>
            ) : null}

            {rejected ? (
              <p className="notice notice-warn">
                The saved token was rejected (401). Enter a valid token, or clear the field and sign in to stay on the
                public view.
              </p>
            ) : null}

            {form}
            <p className="muted">
              A panel hosted on another origin (for example GitHub Pages) needs the daemon's URL in{' '}
              <em>probe URL</em>. Leave it empty to use this page's own origin.
            </p>
          </main>
        </>
      )}
    </div>
  )
}

/**
 * One published resource. The public tree is fully expanded and each resource
 * label is a link to its anonymous drill-down; a cycle in a malformed document
 * is cut off rather than recursed forever.
 */
function PublicNode({ node, depth, ancestors }) {
  if (ancestors.has(node.key)) {
    return (
      <li className="cycle-back">
        <div className="tree-row" style={{ paddingLeft: `${6 + depth * 14}px` }}>
          <span className="muted">{node.id} — cycle back to a node shown above</span>
        </div>
      </li>
    )
  }
  const next = new Set(ancestors)
  next.add(node.key)
  const row = node.monitor || node.group
  const withheld = node.group && Number(node.group.withheld_children) > 0 ? Number(node.group.withheld_children) : 0

  return (
    <li role="treeitem" aria-expanded={node.children.length > 0 ? true : undefined}>
      <div className="tree-row" style={{ paddingLeft: `${6 + depth * 14}px` }}>
        <span className="twisty twisty-empty" aria-hidden="true" />
        <StateBadge state={node.state} row={row} />
        <span className={`kind kind-${node.kind}`}>{node.kind === 'group' ? 'G' : 'M'}</span>
        <a
          className="public-link"
          href={hashForSelection({ kind: 'public', resourceKind: node.kind, id: node.id })}
          title={`open ${node.kind} ${node.id}`}
        >
          <span className="node-name">{node.name}</span>
        </a>
        {node.name !== node.id ? <span className="node-id">{node.id}</span> : null}
        {withheld > 0 ? (
          <span className="tag tag-withheld" title="children hidden from the public status view (§11.4)">
            {withheld} unpublished {withheld === 1 ? 'resource' : 'resources'}
          </span>
        ) : null}
      </div>
      {node.children.length > 0 ? (
        <ul role="group">
          {node.children.map((child) => (
            <PublicNode key={`${node.key}>${child.key}`} node={child} depth={depth + 1} ancestors={next} />
          ))}
        </ul>
      ) : null}
      {node.dangling.length > 0 ? (
        <ul role="group">
          {node.dangling.map((id) => (
            <li key={`${node.key}>?${id}`} className="cycle-back">
              <div className="tree-row" style={{ paddingLeft: `${6 + (depth + 1) * 14}px` }}>
                <span className="muted">member {id} is not published</span>
              </div>
            </li>
          ))}
        </ul>
      ) : null}
    </li>
  )
}
