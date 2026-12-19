import { useMemo, useState } from 'react'
import { StateBadge } from './Badge.jsx'
import { filterTree, isPush, nodeOpen, overdue, scheduleFresh } from './store.js'

/**
 * The service tree (§12.1).
 *
 * Membership comes from the groups' `children`, so a resource with more than one
 * parent is rendered once per parent and each rendering names its additional
 * parents: a shared dependency never looks like a second instance (§6.1).
 * Expansion is a real button with aria-expanded, so the tree is keyboard
 * navigable without a keymap layer.
 */
export default function Tree({ roots, search, selection, onSelect, now, snapshotAgeMS, overdueGraceMS = 0 }) {
  const filter = useMemo(() => filterTree(roots, search), [roots, search])
  // One map for explicit user intent; the default (`depth < 2`) is what makes a
  // first paint show the aggregates and their immediate children.
  const [toggled, setToggled] = useState({})

  // A filter wins over a collapsed node (§4.3); the toggles are not cleared, so
  // clearing the filter restores the previous expansion.
  const isOpen = (key, depth) => nodeOpen(key, depth, toggled, filter)
  const toggle = (key, open) => setToggled((m) => ({ ...m, [key]: !open }))

  const visible = filter.query
    ? roots.filter((n) => filter.matched.has(n.key) || filter.context.has(n.key))
    : roots

  if (visible.length === 0) {
    return <p className="muted empty-tree">{filter.query ? 'No resource matches the filter.' : 'No resources.'}</p>
  }

  return (
    <ul className="tree" role="tree" aria-label="service tree">
      {visible.map((node) => (
        <Node
          key={node.key}
          node={node}
          depth={0}
          parentId={null}
          ancestors={new Set()}
          filter={filter}
          isOpen={isOpen}
          onToggle={toggle}
          selection={selection}
          onSelect={onSelect}
          now={now}
          snapshotAgeMS={snapshotAgeMS}
          overdueGraceMS={overdueGraceMS}
        />
      ))}
    </ul>
  )
}

function Node({ node, depth, parentId, ancestors, filter, isOpen, onToggle, selection, onSelect, now, snapshotAgeMS, overdueGraceMS }) {
  const hasChildren = node.children.length > 0 || node.dangling.length > 0
  const open = isOpen(node.key, depth)
  const isSelected = Boolean(selection) && selection.id === node.id && selection.kind === node.kind
  const row = node.monitor || node.group
  const scheduleKnown = node.monitor ? scheduleFresh(node.monitor, snapshotAgeMS) : true
  const late = node.monitor && scheduleKnown ? overdue(node.monitor, now, overdueGraceMS, snapshotAgeMS) : null
  const hidden = Boolean(filter.query) && !filter.matched.has(node.key)

  return (
    <li
      role="treeitem"
      aria-expanded={hasChildren ? open : undefined}
      aria-selected={isSelected}
      className={hidden ? 'dimmed' : undefined}
    >
      <div className={`tree-row${isSelected ? ' is-selected' : ''}`} style={{ paddingLeft: `${6 + depth * 14}px` }}>
        {hasChildren ? (
          <button
            type="button"
            className="twisty"
            aria-label={`${open ? 'collapse' : 'expand'} ${node.id}`}
            aria-expanded={open}
            onClick={() => onToggle(node.key, open)}
          >
            {open ? '▾' : '▸'}
          </button>
        ) : (
          <span className="twisty twisty-empty" aria-hidden="true" />
        )}

        <button type="button" className="tree-label" onClick={() => onSelect({ kind: node.kind, id: node.id })}>
          <StateBadge
            state={node.enabled === false ? 'EXCLUDED' : node.state}
            row={row}
            title={node.enabled === false ? 'disabled: excluded from group evaluation (§5.4.5)' : undefined}
          />
          <span className={`kind kind-${node.kind}`}>{node.kind === 'group' ? 'G' : 'M'}</span>
          <span className="node-name">{node.name}</span>
          {node.name !== node.id ? <span className="node-id">{node.id}</span> : null}
          {late ? <span className="tag tag-overdue" title={`next check was due ${late.nextAt}`}>overdue</span> : null}
          {node.monitor && !isPush(node.monitor) && node.monitor.next_check_at && !scheduleKnown ? (
            <span className="tag tag-stale" title="the snapshot is too old to judge this monitor's schedule (§12.2)">
              schedule?
            </span>
          ) : null}
          {node.kind === 'monitor' && node.monitor && node.monitor.published ? (
            <span className="tag tag-published" title="published: appears in the public status view (§5.1)">pub</span>
          ) : null}
          {node.kind === 'monitor' && node.enabled === false ? (
            <span className="tag" title="disabled: excluded from group evaluation (§5.4.5)">disabled</span>
          ) : null}
          {node.group && node.group.degraded_children > 0 ? (
            <span
              className="tag tag-degraded"
              title={`${node.group.degraded_children} degraded child(ren) (§6.4)`}
            >
              degraded {node.group.degraded_children}
            </span>
          ) : null}
          {node.group && Number(node.group.withheld_children) > 0 ? (
            <span
              className="tag tag-withheld"
              title="children not visible to this token (count only, §11.4)"
            >
              {node.group.withheld_children} withheld
            </span>
          ) : null}
          {node.parents.length > 1 ? <SharedMarker node={node} parentId={parentId} /> : null}
          {node.cyclic ? <span className="tag tag-error" title="group membership cycle">cycle</span> : null}
          {node.synthetic ? (
            <span className="tag tag-error" title="reachable only through a cycle; shown as a root">unreachable</span>
          ) : null}
        </button>
      </div>

      {open && hasChildren ? (
        <ul role="group">
          {node.children.map((child) => {
            const loop = ancestors.has(child.key)
            if (loop) {
              return (
                <li role="treeitem" key={`${node.key}>${child.key}`} className="cycle-back">
                  <div className="tree-row" style={{ paddingLeft: `${6 + (depth + 1) * 14}px` }}>
                    <span className="twisty twisty-empty" aria-hidden="true" />
                    <span className="muted">
                      {child.id} — cycle back to a node shown above
                    </span>
                  </div>
                </li>
              )
            }
            const next = new Set(ancestors)
            next.add(node.key)
            return (
              <Node
                key={`${node.key}>${child.key}`}
                node={child}
                depth={depth + 1}
                parentId={node.id}
                ancestors={next}
                filter={filter}
                isOpen={isOpen}
                onToggle={onToggle}
                selection={selection}
                onSelect={onSelect}
                now={now}
                snapshotAgeMS={snapshotAgeMS}
                overdueGraceMS={overdueGraceMS}
              />
            )
          })}
          {node.dangling.map((id) => (
            <li role="treeitem" key={`${node.key}>?${id}`} className="cycle-back">
              <div className="tree-row" style={{ paddingLeft: `${6 + (depth + 1) * 14}px` }}>
                <span className="twisty twisty-empty" aria-hidden="true" />
                <span className="muted">member {id} is not in the snapshot</span>
              </div>
            </li>
          ))}
        </ul>
      ) : null}
    </li>
  )
}

/**
 * The shared-dependency marker: how many parents, and which ones are not the
 * branch this copy is rendered under (§6.1, §12.1).
 */
function SharedMarker({ node, parentId }) {
  const others = node.parents.map((p) => p.id).filter((id) => id !== parentId)
  const all = node.parents.map((p) => p.id)
  return (
    <span className="tag tag-shared" title={`rendered once per parent; all parents: ${all.join(', ')}`}>
      shared ×{node.parents.length}
      {others.length > 0 ? ` · also in ${others.join(', ')}` : ''}
    </span>
  )
}
