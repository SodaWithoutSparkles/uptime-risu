import { useCallback, useEffect, useMemo, useState } from 'react'
import { createSilence, deleteSilence, fetchSilences } from './api.js'
import { hashForSelection } from './router.js'
import { MAX_SILENCE_MINUTES, silenceRows, validateSilenceForm } from './silences.js'

/** The three duration presets, in minutes (custom minutes are also accepted). */
const DURATIONS = [
  { label: '1h', minutes: 60 },
  { label: '4h', minutes: 240 },
  { label: '24h', minutes: 1440 },
]

const EMPTY_SUBMIT = { pending: false, errors: {}, error: '', denied: false, unauthenticated: false }

/**
 * Silence management (§9c).
 *
 * A silence suppresses notification delivery only; it never changes a
 * resource's state (§9.1), which the header of the create form states so the
 * form is not mistaken for an acknowledgement. The list is the currently
 * suppressing set (`active=true`) and is refetched after a create or a delete:
 * the daemon is the authority on what is in force.
 *
 * Every outcome is stated. A 401 means "not signed in", not "no silences"; a
 * 403 names the permission the token is missing (`alert.silence`), because an
 * empty table would read as "nothing is silenced", which the panel cannot
 * claim from a denied fetch.
 *
 * The resource picker is built from the authenticated snapshot the App already
 * holds: an id the probe does not configure could never suppress anything, so
 * the form does not offer one.
 */
export default function Silences({ snapshot, now }) {
  const [list, setList] = useState({ status: 'loading', doc: null, error: '' })
  const [nonce, setNonce] = useState(0)
  const [pendingDelete, setPendingDelete] = useState(null)
  const [deleteError, setDeleteError] = useState('')
  const [form, setForm] = useState({ kind: 'monitor', id: '', minutes: '60', reason: '' })
  const [submit, setSubmit] = useState(EMPTY_SUBMIT)

  const refresh = useCallback(() => setNonce((n) => n + 1), [])

  useEffect(() => {
    let cancelled = false
    setList((s) => ({ ...s, status: 'loading', error: '' }))
    fetchSilences().then((result) => {
      if (cancelled) return
      if (result.kind === 'ok') {
        setList({ status: 'ready', doc: result.data, error: '' })
        return
      }
      if (result.kind === 'denied') {
        setList({
          status: 'denied',
          doc: null,
          error: result.error || 'the probe denied the silence request (403)',
        })
        return
      }
      if (result.kind === 'unauthenticated') {
        setList({
          status: 'unauthenticated',
          doc: null,
          error: result.error || 'authentication required (401)',
        })
        return
      }
      setList({
        status: 'error',
        doc: null,
        error: result.error || `silence request failed (${result.status})`,
      })
    })
    return () => {
      cancelled = true
    }
  }, [nonce])

  const resources = useMemo(() => {
    const key = form.kind === 'group' ? 'groups' : 'monitors'
    const list = snapshot && Array.isArray(snapshot[key]) ? snapshot[key] : []
    return list.map((r) => ({ id: r.id, name: r.name || r.id }))
  }, [snapshot, form.kind])

  // Use the probe's snapshot clock, so a fast browser clock cannot hide a
  // live silence. Refetch when an expiry frees a slot in the bounded list.
  const listed = silenceRows(list.doc, snapshot?.generated_at ?? now)
  const rows = listed.filter((row) => row.active)
  const expired = rows.length !== listed.length
  useEffect(() => {
    if (expired) refresh()
  }, [expired, refresh])

  const setField = useCallback((key, value) => {
    setForm((f) => ({ ...f, [key]: value }))
    setSubmit((s) => ({
      ...s,
      errors: { ...s.errors, [key]: undefined },
      error: '',
      denied: false,
      unauthenticated: false,
    }))
  }, [])

  // Changing the kind invalidates the chosen id: the two pickers list
  // different id spaces, so carrying it over would submit a resource of the
  // wrong kind.
  const changeKind = useCallback((kind) => {
    setForm((f) => ({ ...f, kind, id: '' }))
    setSubmit((s) => ({ ...s, errors: {}, error: '', denied: false, unauthenticated: false }))
  }, [])

  const submitForm = useCallback(
    async (event) => {
      event.preventDefault()
      const minutes = Number(form.minutes)
      const candidate = { kind: form.kind, id: form.id, minutes, reason: form.reason }
      const check = validateSilenceForm(candidate)
      if (!check.ok) {
        setSubmit((s) => ({ ...s, errors: check.errors, error: '', denied: false, unauthenticated: false }))
        return
      }

      setSubmit({ ...EMPTY_SUBMIT, pending: true })
      const result = await createSilence({
        kind: form.kind,
        id: form.id,
        minutes,
        reason: form.reason,
      })
      if (result.kind === 'ok') {
        setSubmit(EMPTY_SUBMIT)
        setForm((f) => ({ ...f, reason: '' }))
        refresh()
        return
      }
      if (result.kind === 'denied') {
        setSubmit({
          ...EMPTY_SUBMIT,
          denied: true,
          error: result.error || 'the probe denied the silence request (403)',
        })
        return
      }
      if (result.kind === 'unauthenticated') {
        setSubmit({
          ...EMPTY_SUBMIT,
          unauthenticated: true,
          error: result.error || 'authentication required (401)',
        })
        return
      }
      setSubmit({
        ...EMPTY_SUBMIT,
        error: result.error || `silence request failed (${result.status})`,
      })
    },
    [form, refresh],
  )

  const remove = useCallback(
    async (row) => {
      const question = `Delete silence ${row.id} on ${row.resourceKind} ${row.resourceId}?`
      if (typeof window !== 'undefined' && typeof window.confirm === 'function' && !window.confirm(question)) {
        return
      }
      setPendingDelete(row.id)
      setDeleteError('')
      const result = await deleteSilence(row.id)
      setPendingDelete(null)
      if (result.kind === 'ok') {
        refresh()
        return
      }
      if (result.kind === 'denied') {
        setDeleteError('delete denied: the probe requires alert.silence (403)')
        return
      }
      if (result.kind === 'unauthenticated') {
        setDeleteError('delete failed: authentication required (401)')
        return
      }
      setDeleteError(result.error || `delete failed (${result.status})`)
    },
    [refresh],
  )

  return (
    <section className="detail" aria-label="silences">
      <header className="detail-head">
        <h2>silences</h2>
        <span className="detail-kind">alerts</span>
      </header>

      <div className="section-head">
        <h3>active silences</h3>
        {list.status === 'ready' ? (
          <span className="muted">{rows.length} active</span>
        ) : (
          <span className="muted">currently suppressing notification delivery (limit 100)</span>
        )}
        <button type="button" className="range" onClick={refresh} disabled={list.status === 'loading'}>
          refresh
        </button>
      </div>

      {list.status === 'loading' ? <p className="muted">Loading silences…</p> : null}

      {list.status === 'unauthenticated' ? (
        <p className="notice notice-error">
          Not signed in: sign in to manage silences ({list.error}). A silence list that cannot be read is not an empty
          list.
        </p>
      ) : null}

      {list.status === 'denied' ? (
        <p className="notice notice-denied">
          not permitted (`alert.silence`): the probe denied the silence request ({list.error}). This is a permission
          state, not evidence that nothing is silenced.
        </p>
      ) : null}

      {list.status === 'error' ? (
        <p className="notice notice-error">{list.error || 'the silence request failed'}</p>
      ) : null}

      {deleteError ? <p className="notice notice-error">{deleteError}</p> : null}

      {list.status === 'ready' && rows.length === 0 ? (
        <p className="muted">No active silences.</p>
      ) : null}

      {list.status === 'ready' && rows.length > 0 ? (
        <table className="results silences-table">
          <thead>
            <tr>
              <th>id</th>
              <th>resource</th>
              <th>until</th>
              <th>reason</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {rows.map((row) => {
              const link = hashForSelection({ kind: row.resourceKind, id: row.resourceId })
              return (
                <tr key={row.id}>
                  <td>{row.id}</td>
                  <td>
                    {link ? <a href={link}>{row.resourceId}</a> : row.resourceId || '—'}
                    <span className="node-id"> {row.resourceKind}</span>
                  </td>
                  <td>{row.untilText}</td>
                  <td className="reason-cell">{row.reason || '—'}</td>
                  <td>
                    <button
                      type="button"
                      className="range silence-delete"
                      disabled={pendingDelete === row.id}
                      onClick={() => remove(row)}
                    >
                      {pendingDelete === row.id ? 'deleting…' : 'delete'}
                    </button>
                  </td>
                </tr>
              )
            })}
          </tbody>
        </table>
      ) : null}

      <form className="silence-form" onSubmit={submitForm}>
        <div className="section-head">
          <h3>create a silence</h3>
          <span className="muted">suppresses delivery only; resource state is unaffected (§9.1)</span>
        </div>

        <div className="form-row">
          <label htmlFor="silence-kind">kind</label>
          <select id="silence-kind" value={form.kind} onChange={(e) => changeKind(e.target.value)}>
            <option value="monitor">monitor</option>
            <option value="group">group</option>
          </select>
          {submit.errors.kind ? <span className="form-error">{submit.errors.kind}</span> : null}
        </div>

        <div className="form-row">
          <label htmlFor="silence-resource">resource</label>
          <select
            id="silence-resource"
            value={form.id}
            onChange={(e) => setField('id', e.target.value)}
          >
            <option value="">—</option>
            {resources.map((resource) => (
              <option key={resource.id} value={resource.id}>
                {resource.name}
                {resource.name !== resource.id ? ` (${resource.id})` : ''}
              </option>
            ))}
          </select>
          {resources.length === 0 ? <span className="muted">the snapshot lists no {form.kind}s</span> : null}
          {submit.errors.id ? <span className="form-error">{submit.errors.id}</span> : null}
        </div>

        <div className="form-row">
          <span className="muted">duration</span>
          <span className="ranges" role="group" aria-label="duration preset">
            {DURATIONS.map((preset) => (
              <button
                key={preset.minutes}
                type="button"
                className={`range${String(preset.minutes) === String(form.minutes) ? ' is-active' : ''}`}
                aria-pressed={String(preset.minutes) === String(form.minutes)}
                onClick={() => setField('minutes', String(preset.minutes))}
              >
                {preset.label}
              </button>
            ))}
          </span>
          <label htmlFor="silence-minutes">minutes</label>
          <input
            id="silence-minutes"
            type="number"
            min="1"
            max={MAX_SILENCE_MINUTES}
            step="1"
            value={form.minutes}
            onChange={(e) => setField('minutes', e.target.value)}
          />
          {submit.errors.minutes ? <span className="form-error">{submit.errors.minutes}</span> : null}
        </div>

        <div className="form-row">
          <label htmlFor="silence-reason">reason</label>
          <input
            id="silence-reason"
            type="text"
            value={form.reason}
            placeholder="optional"
            maxLength={200}
            onChange={(e) => setField('reason', e.target.value)}
          />
          {submit.errors.reason ? <span className="form-error">{submit.errors.reason}</span> : null}
        </div>

        {submit.denied ? (
          <p className="notice notice-denied">
            not permitted (`alert.silence`): the probe denied the create request. Nothing was recorded.
          </p>
        ) : null}
        {submit.unauthenticated ? (
          <p className="notice notice-error">Not signed in: sign in to create a silence. Nothing was recorded.</p>
        ) : null}
        {submit.error && !submit.denied && !submit.unauthenticated ? (
          <p className="notice notice-error">{submit.error}</p>
        ) : null}

        <div className="form-row">
          <button type="submit" className="range" disabled={submit.pending}>
            {submit.pending ? 'creating…' : 'create silence'}
          </button>
        </div>
      </form>
    </section>
  )
}
