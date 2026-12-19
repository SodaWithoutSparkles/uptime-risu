package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// This file holds the Phase 3 history read APIs (§8.1, §8.2, §10.3). Every one
// of them is a pure read: each query runs on the read-only pool (db.rdb), never
// through the writer seam, so none of them can block the engine and none can
// observe a partially committed transition. The writer commits a transition and
// the interval rows it implies in one transaction (§8.1), and WAL mode lets
// these readers run against the last committed snapshot while it does.
//
// Two orderings appear here and they are not interchangeable. The durable
// history queries read in the (at, id) order of transitions_window_idx — time is
// the filter, and ordering the scan by the index lets a bounded window stop at
// the row cap — but the order TransitionsBetween returns is id, the log's
// ordering authority. The SSE replay path (TransitionsAfter) orders by id alone.
// transitions.id is the event counter and the only ordering authority for the
// log (§6.6, §10.3); at has second precision (§10.1) and so cannot order two
// rows written in the same second. Where the caller asks a time-windowed
// question, filtering is by at but the returned order is by id, so same-second
// rows keep the order they were written.
//
// As in Snapshot and RecentResults, timestamps are decoded with ParseTime and
// timestamps are never read from a clock here: the caller supplies the window,
// so a query is reproducible in tests (D23).

// historyPageHint is the initial capacity of a bounded history read. It is a
// small guess at the rows a window actually holds — never the fetch limit: the
// limits are 20,000 transitions and 300,000 observations (§8.3.1), and
// preallocating to them made an empty one-second window allocate megabytes for a
// few hundred bytes of document, which is a memory-exhaustion surface on the
// anonymous history route (§4.4, §8.4). append grows the slice from here, so a
// read costs the rows it found rather than the ceiling it was allowed.
const historyPageHint = 32

// lastTransitionBeforeQuery and transitionsBetweenQuery are package constants
// because the plan test runs them through EXPLAIN QUERY PLAN: the index they are
// supposed to use (transitions_window_idx, migration 7) is only proven used on
// the statement the read actually executes.
//
// Both statements order in the index's own key order: (resource_kind,
// resource_id, at) with the rowid — which is transitions.id — as the implicit
// last key. The predecessor asks at DESC, id DESC and is answered by a backward
// scan; the window reads at ASC, id ASC so the forward scan can stop at LIMIT
// instead of reading the whole range into a sorter. Only the window's returned
// slice is re-ordered by id afterwards, in Go, because id is the log's ordering
// authority for callers (§6.6, §8.2) and the oldest `limit` rows by at are the
// complete set whenever the caller is allowed to see it (the API refuses a
// window that returns the cap, so a returned set below it is exhaustive and the
// sort is exact).
const lastTransitionBeforeQuery = `
		SELECT id, resource_kind, resource_id, from_state, to_state, at,
		       config_generation, cause
		  FROM transitions
		 WHERE resource_kind = ? AND resource_id = ? AND at < ?
		 ORDER BY at DESC, id DESC
		 LIMIT 1`

const transitionsBetweenQuery = `
		SELECT id, resource_kind, resource_id, from_state, to_state, at,
		       config_generation, cause
		  FROM transitions
		 WHERE resource_kind = ? AND resource_id = ? AND at >= ? AND at <= ?
		 ORDER BY at ASC, id ASC
		 LIMIT ?`

// rowScanner is the Scan surface shared by *sql.Row and *sql.Rows, so one
// transition decoder serves the single-row and multi-row queries.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanTransition decodes one transitions row in declaration order
// (id, resource_kind, resource_id, from_state, to_state, at, config_generation,
// cause). from_state is the only nullable column: a resource observed for the
// first time has no previous state (§6.6).
func scanTransition(s rowScanner) (model.Transition, error) {
	var (
		t     model.Transition
		kind  string
		from  sql.NullString
		to    string
		at    string
		cause string
	)
	if err := s.Scan(&t.ID, &kind, &t.ResourceID, &from, &to, &at,
		&t.ConfigGeneration, &cause); err != nil {
		return model.Transition{}, err
	}
	t.ResourceKind = model.ResourceKind(kind)
	t.FromState = model.State(from.String)
	t.ToState = model.State(to)
	t.Cause = model.Cause(cause)
	parsed, err := ParseTime(at)
	if err != nil {
		return model.Transition{}, err
	}
	t.At = parsed
	return t, nil
}

// LastTransitionBefore returns the most recent transition of one resource
// strictly before at, ordered by at and then id; it returns nil when there is
// none.
//
// This is the "previous state" anchor of §8.2: a history window has to know what
// the resource was in when the window opened, and that evidence is the last
// transition before the window — the transitions inside the window only say
// what changed during it. Strictness matters: a transition at exactly `from`
// belongs to the window's rows, not to its predecessor, and returning it here as
// well would double-count the boundary segment.
//
// kind and id select one resource; both are required. The lookup is on the read
// pool and is a single indexed row.
func (db *DB) LastTransitionBefore(ctx context.Context, kind model.ResourceKind, id string, at time.Time) (*model.Transition, error) {
	if err := requireResource(kind, id, "last transition before"); err != nil {
		return nil, err
	}

	row := db.rdb.QueryRowContext(ctx, lastTransitionBeforeQuery,
		string(kind), id, FormatTime(at))

	t, err := scanTransition(row)
	if errors.Is(err, sql.ErrNoRows) {
		// No predecessor is a normal answer — the resource's first observation
		// may be inside the window — not an error.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: read last transition before %s %s: %w", kind, id, err)
	}
	return &t, nil
}

// TransitionsBetween returns the transitions of one resource with
// from <= at <= to, ordered by id ascending, at most limit rows.
//
// The bounds are inclusive on both ends. The filter is on at — the question is
// temporal — but the order is id, the log's ordering authority (§6.6): two
// transitions stored in the same second are distinct events with a true order,
// and at cannot express it.
//
// The SQL scans in the index's (at, id) order with LIMIT, so a dense window
// stops at the row cap instead of sorting every matching row; the returned
// slice is then sorted by id in Go to keep the contract. That sort is exact
// because a set below the cap is the whole window, and a window that fills the
// cap is refused upstream rather than served truncated.
//
// A limit of zero or less reads nothing rather than everything (§8.4: history
// queries must never load unbounded datasets), and a resource with no
// transitions in the window is an empty slice, not an error. Both kinds and ids
// are required.
func (db *DB) TransitionsBetween(ctx context.Context, kind model.ResourceKind, id string, from, to time.Time, limit int) ([]model.Transition, error) {
	if err := requireResource(kind, id, "transitions between"); err != nil {
		return nil, err
	}
	if limit < 1 {
		return []model.Transition{}, nil
	}

	rows, err := db.rdb.QueryContext(ctx, transitionsBetweenQuery,
		string(kind), id, FormatTime(from), FormatTime(to), limit)
	if err != nil {
		return nil, fmt.Errorf("store: read transitions between %s %s: %w", kind, id, err)
	}
	defer rows.Close()

	out := make([]model.Transition, 0, historyPageHint)
	for rows.Next() {
		t, err := scanTransition(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan transitions between %s %s: %w", kind, id, err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read transitions between %s %s: %w", kind, id, err)
	}

	// The scan order is the index's (at, id); callers get id order. Sorting in
	// Go rather than in SQL is what lets the scan stop at LIMIT on a dense
	// window (see the query comment).
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// TransitionsAfter returns every transition with id > afterID ordered by id
// ascending, at most limit rows. It is the SSE replay path (§10.3).
//
// The ordering authority here is transitions.id and never at: a client resuming
// from Last-Event-ID has seen every event up to some ID, and replay must hand
// back exactly the ones above it, in the same order they were emitted. at plays
// no part — two events in the same second would be delivered out of order — and
// AUTOINCREMENT keeps the IDs unique above every ID ever issued, across restarts
// and retention (§6.6, D14).
//
// It is not scoped to a resource: the event stream is one log for monitors and
// groups alike. A limit of zero or less reads nothing, which is what a caller
// with Last-Event-ID at the head of the log wants to hear back.
func (db *DB) TransitionsAfter(ctx context.Context, afterID int64, limit int) ([]model.Transition, error) {
	if limit < 1 {
		return []model.Transition{}, nil
	}

	rows, err := db.rdb.QueryContext(ctx, `
		SELECT id, resource_kind, resource_id, from_state, to_state, at,
		       config_generation, cause
		  FROM transitions
		 WHERE id > ?
		 ORDER BY id ASC
		 LIMIT ?`, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: read transitions after %d: %w", afterID, err)
	}
	defer rows.Close()

	out := make([]model.Transition, 0, historyPageHint)
	for rows.Next() {
		t, err := scanTransition(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan transitions after %d: %w", afterID, err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read transitions after %d: %w", afterID, err)
	}
	return out, nil
}

// OldestTransitionID returns the smallest retained transitions.id and whether
// the table is non-empty.
//
// A resuming SSE client (§10.3) whose Last-Event-ID predates the oldest retained
// ID has lost events the log can no longer replay — retention may have pruned
// them (§8.2) — and must be told to fetch a fresh snapshot instead of being
// silently served a gap. This reports the oldest retained id.
//
// MIN(id) is not sufficient on its own: retention keeps one anchor transition per
// resource, so the retained IDs are sparse and the oldest row can sit at or below
// the client's cursor while an interior event is gone (pruning [1,2,3,4] with
// anchors 1 and 3 leaves [1,3,4]). ReplayFloor is the companion read that closes
// that hole; the SSE handler consults both.
//
// The bool distinguishes "empty" from "the ID happens to be 0": IDs start at 1,
// so a zero return with false is the only representation of an empty table, and
// callers must not treat it as an ID.
func (db *DB) OldestTransitionID(ctx context.Context) (int64, bool, error) {
	var oldest sql.NullInt64
	if err := db.rdb.QueryRowContext(ctx,
		`SELECT MIN(id) FROM transitions`).Scan(&oldest); err != nil {
		return 0, false, fmt.Errorf("store: read oldest transition id: %w", err)
	}
	if !oldest.Valid {
		return 0, false, nil
	}
	return oldest.Int64, true, nil
}

// HighestIssuedTransitionID returns the highest transitions.id ever issued: the
// AUTOINCREMENT counter in sqlite_sequence, or 0 when no row has ever been
// inserted. It is an upper bound, not a retained-row read: MAX(id) is smaller
// when retention removed the newest rows and is 0 for an empty log, so neither
// can tell the SSE handler (§10.3) that a resuming client's cursor sits above
// every id this database has issued — the state left by restoring an older
// backup, where the live stream must start at the head rather than skip the ids
// issued after the restore.
//
// The spec forbids a second counter (AUTOINCREMENT and no separate sequence,
// §6.6); sqlite_sequence is SQLite's own. A missing row is 0, not an error: it
// means the table has never been written, so no id has been issued.
func (db *DB) HighestIssuedTransitionID(ctx context.Context) (int64, error) {
	var seq sql.NullInt64
	err := db.rdb.QueryRowContext(ctx,
		`SELECT seq FROM sqlite_sequence WHERE name = 'transitions'`).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: read highest issued transition id: %w", err)
	}
	if !seq.Valid {
		return 0, nil
	}
	return seq.Int64, nil
}

// ReplayFloor returns the highest transitions.id retention has ever deleted — 0
// when nothing has been deleted yet — and whether the floor row exists at all.
//
// It is the durable boundary a resuming SSE client is checked against (§10.3,
// §8.2): every transitions.id at or below the floor is unreplayable — either
// deleted, or a preserved anchor sitting below a deleted id — and every id above
// the floor is retained. A cursor at or above the floor can therefore be replayed
// exactly, and a cursor below it must be answered with resync.
//
// The floor exists because pruning keeps one anchor per resource and so leaves
// sparse IDs: with [1,3,4] retained, MIN(id) is 1 and a client resuming from 1
// would silently miss the deleted event 2 forever.
//
// A database created by this release seeds the row to 0 (migration 3), so a
// fresh database reports (0, true, nil) and no cursor is below the floor. An
// upgraded database is seeded from the AUTOINCREMENT high-water mark, which makes
// every cursor below the highest ID ever issued resync once. The bool stays for
// the absence case — a hand-built or partially upgraded database without the row
// — which is not the same as a real floor of 0. A malformed stored value is an
// error: treating it as 0 would under-resync every client.
func (db *DB) ReplayFloor(ctx context.Context) (int64, bool, error) {
	var raw string
	err := db.rdb.QueryRowContext(ctx,
		`SELECT value FROM metadata WHERE key = ?`, keyReplayFloor).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("store: read replay floor: %w", err)
	}
	floor, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("store: read replay floor %q: %w", raw, err)
	}
	if floor < 0 {
		return 0, false, fmt.Errorf("store: read replay floor: %d, want >= 0", floor)
	}
	return floor, true, nil
}

// ObservationsBetween returns the observation timestamps (results.at) of one
// monitor inside [from, to], ordered ascending, at most limit rows.
//
// These are the evidence points of an availability figure: §8.2 defines
// max_observation_gap as the longest interval between consecutive observations
// in the window, and it is computed from this list. The timestamps are
// execution times, not state changes — a check that produced no transition is
// still an observation, and dropping it would overstate the gap.
//
// Bounds are inclusive. A limit of zero or less reads nothing, and a monitor
// that is not in the table returns an empty slice. monitorID is required.
func (db *DB) ObservationsBetween(ctx context.Context, monitorID string, from, to time.Time, limit int) ([]time.Time, error) {
	if monitorID == "" {
		return nil, errors.New("store: observations between: empty monitor id")
	}
	if limit < 1 {
		return []time.Time{}, nil
	}

	rows, err := db.rdb.QueryContext(ctx, `
		SELECT at
		  FROM results
		 WHERE monitor_id = ? AND at >= ? AND at <= ?
		 ORDER BY at ASC, id ASC
		 LIMIT ?`, monitorID, FormatTime(from), FormatTime(to), limit)
	if err != nil {
		return nil, fmt.Errorf("store: read observations between for %s: %w", monitorID, err)
	}
	defer rows.Close()

	out := make([]time.Time, 0, historyPageHint)
	for rows.Next() {
		var at string
		if err := rows.Scan(&at); err != nil {
			return nil, fmt.Errorf("store: scan observation between for %s: %w", monitorID, err)
		}
		parsed, err := ParseTime(at)
		if err != nil {
			return nil, err
		}
		out = append(out, parsed)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read observations between for %s: %w", monitorID, err)
	}
	return out, nil
}

// ResultsBetween returns the monitor's result rows inside [from, to], newest
// first, at most limit rows: the panel's recent check history (§12.1).
//
// Ordering is by execution time and then insertion order, matching
// RecentResults: results.at has second precision (§10.1), so two checks in the
// same second are ordered by id, the order they were written. The bound is
// inclusive, and the error and metadata columns are nullable and come back as
// empty strings when absent (§5.4.3).
func (db *DB) ResultsBetween(ctx context.Context, monitorID string, from, to time.Time, limit int) ([]CheckResult, error) {
	if monitorID == "" {
		return nil, errors.New("store: results between: empty monitor id")
	}
	if limit < 1 {
		return []CheckResult{}, nil
	}

	rows, err := db.rdb.QueryContext(ctx, `
		SELECT monitor_id, at, latency_ms, result_class, ok, `+visibleResultError+`, metadata, config_generation, COALESCE(disposition, '')
		  FROM results AS r
		 WHERE monitor_id = ? AND at >= ? AND at <= ?
		 ORDER BY at DESC, id DESC
		 LIMIT ?`, monitorID, FormatTime(from), FormatTime(to), limit)
	if err != nil {
		return nil, fmt.Errorf("store: read results between for %s: %w", monitorID, err)
	}
	defer rows.Close()

	out := make([]CheckResult, 0, historyPageHint)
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
			return nil, fmt.Errorf("store: scan result between for %s: %w", monitorID, err)
		}
		parsed, err := ParseTime(at)
		if err != nil {
			return nil, err
		}
		r.At = parsed
		r.Class = model.ResultClass(class)
		r.OK = ok != 0
		r.Err = errText.String
		r.Metadata = metadata.String
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read results between for %s: %w", monitorID, err)
	}
	return out, nil
}

// requireResource rejects an empty kind or id for the queries that select one
// resource. An empty kind is not a wildcard: there is no resource it could name,
// and a query that silently matched nothing would look like empty history
// rather than the programming error it is.
func requireResource(kind model.ResourceKind, id, op string) error {
	switch {
	case kind == "":
		return fmt.Errorf("store: %s: empty resource kind", op)
	case id == "":
		return fmt.Errorf("store: %s: empty resource id", op)
	}
	return nil
}
