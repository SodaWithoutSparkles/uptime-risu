package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// ResourceState is the persisted current state of one resource, monitor or
// group (§10.2).
//
// It is what the store knows, and nothing more. Scheduling figures —
// next_check_at, scheduler lag (§7, §10.2) — are deliberately absent: they are
// computed by the engine from the schedule and the time, are not durable state,
// and a snapshot that persisted them would report a stale schedule after every
// reload.
type ResourceState struct {
	// ResourceKind discriminates the two row owners: KindMonitor or KindGroup.
	ResourceKind model.ResourceKind
	// ResourceID is the resource's stable identifier (§4.4).
	ResourceID string
	// State is the state of the currently open interval (§5.4.1).
	State model.State
	// ResultClass is the class of the resource's most recent result (§5.4.3),
	// or "" when it has none — never checked, or its results were pruned by
	// retention while the interval survived (§8.2).
	ResultClass model.ResultClass
	// LastCheckAt survives pruning the result itself. The zero time means
	// no check time is known, even if an interval exists.
	LastCheckAt time.Time
	// LatencyMS is the most recent result's latency, 0 when there is none.
	LatencyMS int64
	// Error is the most recent result's bounded diagnostic, "" when there is
	// none or the check succeeded.
	Error string
	// ConfigGeneration is the generation under which the open interval was
	// opened (§6.6).
	ConfigGeneration int64
	// IntervalStartAt is when the currently open interval began: the at of the
	// transition that opened it, or of the first observation.
	IntervalStartAt time.Time
}

// visibleResultError projects diagnostic text written since sanitization.
// All queries that select result diagnostics use the alias r.
const visibleResultError = `CASE WHEN r.id > (
	SELECT CAST(value AS INTEGER) FROM metadata WHERE key = '` + keyLegacyResultDiagnosticID + `'
) THEN r.error END`

// Snapshot returns the persisted current state of every resource that has one:
// one row per open state_intervals row (§8.1).
//
// A resource with no open interval is simply absent — the store has no state
// for it yet, and the caller must not read absence as UNKNOWN. It is a
// read-only query on the read pool, so it never blocks the writer and cannot
// observe a partial transition (§8.1): the transition and its interval rows
// commit together.
//
// Monitors are joined with the latest non-superseded result. The join is a LEFT
// join because "no result" is a normal state, not an error: a group never has
// results, and a monitor may have had its results pruned by retention while its
// interval survived (§8.2). For both, the diagnostic fields come back empty
// rather than making the row disappear.
//
// Rows are ordered by (resource_kind, resource_id) so the output is stable:
// callers and tests must not depend on insertion or rowid order, which changes
// as intervals are closed and reopened.
func (db *DB) Snapshot(ctx context.Context) ([]ResourceState, error) {
	rows, err := db.rdb.QueryContext(ctx, `
		SELECT i.resource_kind, i.resource_id, i.state, i.start_at, i.config_generation,
		       r.result_class, COALESCE(r.at, p.at), r.latency_ms, `+visibleResultError+`
		  FROM state_intervals AS i
		  LEFT JOIN results AS r
		         ON i.resource_kind = ?
		        AND r.id = (SELECT id FROM results
		                     WHERE monitor_id = i.resource_id AND disposition IS NOT ?
		                     ORDER BY at DESC, id DESC
		                     LIMIT 1)
		  LEFT JOIN pruned_check_times AS p
		         ON i.resource_kind = ? AND p.monitor_id = i.resource_id
		 WHERE i.end_at IS NULL
		 ORDER BY i.resource_kind, i.resource_id`,
		string(model.KindMonitor), ResultSuperseded, string(model.KindMonitor))
	if err != nil {
		return nil, fmt.Errorf("store: read snapshot: %w", err)
	}
	defer rows.Close()

	states := make([]ResourceState, 0)
	for rows.Next() {
		var (
			st        ResourceState
			kind      string
			id        string
			state     string
			startAt   string
			class     sql.NullString
			lastAt    sql.NullString
			latencyMS sql.NullInt64
			errText   sql.NullString
		)
		if err := rows.Scan(&kind, &id, &state, &startAt, &st.ConfigGeneration,
			&class, &lastAt, &latencyMS, &errText); err != nil {
			return nil, fmt.Errorf("store: scan snapshot row: %w", err)
		}

		st.ResourceKind = model.ResourceKind(kind)
		st.ResourceID = id
		st.State = model.State(state)
		st.ResultClass = model.ResultClass(class.String)
		st.LatencyMS = latencyMS.Int64
		st.Error = errText.String

		if st.IntervalStartAt, err = ParseTime(startAt); err != nil {
			return nil, err
		}
		if lastAt.Valid {
			if st.LastCheckAt, err = ParseTime(lastAt.String); err != nil {
				return nil, err
			}
		}
		states = append(states, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read snapshot: %w", err)
	}
	return states, nil
}

// RecentResults returns up to limit of a monitor's most recent results, newest
// first, and an empty slice when the monitor has none.
//
// It exists for boot. The hysteresis counters of §5.4.2 are not a persisted
// object — §8.1 lists current monitor and group state, not counters — so a
// monitor restored from the store has its counters re-derived from the newest
// results rows rather than from a table the schema deliberately does not have.
//
// Ordering is by execution time and then by insertion order, so two results
// recorded within the same second still come back in the order they were
// written: the stored at has second precision (§10.1), and transitions.id is
// the only ordering authority for the durable log, not results.at.
//
// Like Snapshot, it reads through the read-only pool, so it never blocks the
// writer and cannot observe a partial result row.
func (db *DB) RecentResults(ctx context.Context, monitorID string, limit int) ([]CheckResult, error) {
	return db.RecentResultsSince(ctx, monitorID, time.Time{}, limit)
}

// MaxResultID returns the largest results.id currently stored, or 0 when the
// table is empty (D11.2). It is the insertion watermark of a generation
// boundary: results.id is AUTOINCREMENT, so every result written after this read
// has a strictly greater id (D14).
//
// It runs on the read-only pool. Callers take it immediately before writing a
// generation boundary, when no new check can be admitted: boot runs before Run,
// and a reload holds the engine mutex through the boundary write.
func (db *DB) MaxResultID(ctx context.Context) (int64, error) {
	var id int64
	if err := db.rdb.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(id), 0) FROM results`).Scan(&id); err != nil {
		return 0, fmt.Errorf("store: read max result id: %w", err)
	}
	return id, nil
}

// RecentResultsSince is RecentResults bounded to the results observed at or
// after since; a zero since means "no lower bound", which is exactly
// RecentResults.
//
// The bound exists for boot: the hysteresis counters describe the run that
// produced the open state interval, so a result from before that interval
// belongs to a previous run and must not be counted towards the next
// transition (§5.4.2, §5.4.4 "Boot", D10.6). The comparison is inclusive
// because an interval starts at the observation time: a result at exactly
// start_at is the observation that opened it.
//
// Ordering and the read-only pool are as documented on RecentResults.
func (db *DB) RecentResultsSince(ctx context.Context, monitorID string, since time.Time, limit int) ([]CheckResult, error) {
	return db.RecentResultsSinceID(ctx, monitorID, since, 0, limit)
}

// RecentResultsSinceID is RecentResultsSince with an insertion watermark: only
// results whose id is greater than afterID are returned, and a zero afterID
// means "no id bound". Boot passes the generation boundary's watermark (D11.2),
// because results.at has second precision and a failure recorded just before a
// reload in the same wall second would otherwise compare as post-reload
// evidence.
//
// Both bounds are inclusive of their own edge and exclusive of everything
// before it: a result at exactly start_at is the observation that opened the
// interval, and a result at exactly the watermark id is the last one recorded
// before the generation boundary.
//
// It is generation-agnostic; boot uses RecentResultsForGeneration, which is
// this read filtered to one configuration generation (D12.2).
func (db *DB) RecentResultsSinceID(ctx context.Context, monitorID string, since time.Time, afterID int64, limit int) ([]CheckResult, error) {
	return db.recentResults(ctx, monitorID, nil, since, afterID, limit)
}

// RecentResultsForGeneration is RecentResultsSinceID bounded to the results
// recorded under one configuration generation (D12.2): the rows boot may count
// towards the hysteresis counters of the configuration in force.
//
// Timestamp and id alone cannot distinguish a late check from a new one in
// the reload's wall second. Exclude superseded results even within the same
// generation, since a presentation change can also replace an in-flight check.
//
// A legacy row carries generation 0, so a current generation of 1 or more never
// matches it: an upgraded database starts its restored counters from zero once,
// exactly as the D11.2 upgrade path already bounds them.
func (db *DB) RecentResultsForGeneration(ctx context.Context, monitorID string, generation int64, since time.Time, afterID int64, limit int) ([]CheckResult, error) {
	return db.recentResults(ctx, monitorID, &generation, since, afterID, limit)
}

// recentResults is the shared read behind RecentResultsSinceID and
// RecentResultsForGeneration. A nil generation means "no generation filter".
func (db *DB) recentResults(ctx context.Context, monitorID string, generation *int64, since time.Time, afterID int64, limit int) ([]CheckResult, error) {
	if monitorID == "" {
		return nil, errors.New("store: recent results: empty monitor id")
	}
	if limit < 1 {
		return nil, nil
	}

	query := `
		SELECT monitor_id, at, latency_ms, result_class, ok, ` + visibleResultError + `, metadata, config_generation, COALESCE(disposition, '')
		  FROM results AS r
		 WHERE monitor_id = ?`
	args := []any{monitorID}
	if generation != nil {
		query += ` AND config_generation = ? AND disposition IS NOT ?`
		args = append(args, *generation, ResultSuperseded)
	}
	if !since.IsZero() {
		// The stored timestamp is RFC 3339 UTC at second precision, so a text
		// comparison is an instant comparison (§8.1, store.FormatTime).
		query += ` AND at >= ?`
		args = append(args, FormatTime(since))
	}
	if afterID > 0 {
		query += ` AND id > ?`
		args = append(args, afterID)
	}
	query += `
		 ORDER BY at DESC, id DESC
		 LIMIT ?`
	args = append(args, limit)

	rows, err := db.rdb.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: read recent results for %s: %w", monitorID, err)
	}
	defer rows.Close()

	out := make([]CheckResult, 0, limit)
	for rows.Next() {
		var (
			r        CheckResult
			at       string
			class    string
			ok       int
			errText  sql.NullString
			metadata sql.NullString
		)
		if err := rows.Scan(&r.MonitorID, &at, &r.LatencyMS, &class, &ok, &errText, &metadata,
			&r.ConfigGeneration, &r.Disposition); err != nil {
			return nil, fmt.Errorf("store: scan result row for %s: %w", monitorID, err)
		}
		if r.At, err = ParseTime(at); err != nil {
			return nil, err
		}
		r.Class = model.ResultClass(class)
		r.OK = ok != 0
		r.Err = errText.String
		r.Metadata = metadata.String
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read recent results for %s: %w", monitorID, err)
	}
	return out, nil
}
