// warnings.js — the presentation of `GET /api/v1/warnings` (§4.7).
//
// The endpoint document is `{ warnings: [...] }` (§10.2). The panel's only job
// is to put the rows in a stable, useful order: errors before warnings, then
// by the diagnostic's stable id, then by its path so two rows of the same kind
// do not swap places between renders. Equal keys keep the document's order,
// which is why the sort is stable and the input is never mutated.

/** Errors sort first. A missing severity is an error: silence is not reassurance. */
const SEVERITY_RANK = { error: 0, warning: 1 }

function rank(severity) {
  const value = SEVERITY_RANK[severity]
  return value === undefined ? 0 : value
}

function severityOf(warning) {
  return typeof warning.severity === 'string' && warning.severity !== '' ? warning.severity : 'error'
}

function stringOf(value) {
  return typeof value === 'string' ? value : ''
}

function compare(a, b) {
  if (a < b) return -1
  if (a > b) return 1
  return 0
}

/**
 * The rows of the warnings document in render order. Missing fields are
 * rendered as empty strings rather than dropped, because a diagnostic with no
 * path or id is still a diagnostic. Malformed documents (no `warnings` array)
 * are `[]`: there is nothing to show and nothing to apologise for.
 */
export function warningRows(data) {
  if (!data || typeof data !== 'object' || !Array.isArray(data.warnings)) return []
  const rows = []
  for (const warning of data.warnings) {
    if (!warning || typeof warning !== 'object' || Array.isArray(warning)) continue
    rows.push({
      ...warning,
      id: stringOf(warning.id),
      severity: severityOf(warning),
      path: stringOf(warning.path),
      message: stringOf(warning.message),
    })
  }
  return rows.sort((a, b) => {
    return rank(a.severity) - rank(b.severity) || compare(a.id, b.id) || compare(a.path, b.path)
  })
}
