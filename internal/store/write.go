package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

const (
	ResultSuperseded    = "superseded"
	ResultAfterDeadline = "after_deadline"
)

// CheckResult is one completed check execution: the unit of hot history (§8.2).
//
// It records what was observed, not what state the resource is in. Only
// ApplyTransition writes state, and only the engine decides when a result
// implies a transition (§3.2, §5.4.6 invariant 2): a store that derived state
// from a result would be a second state machine, and the two would eventually
// disagree.
type CheckResult struct {
	// MonitorID is the monitor's stable identifier (§4.4).
	MonitorID string
	// At is the execution time in UTC. It is truncated to whole seconds by
	// FormatTime on the way into the database (§10.1).
	At time.Time
	// LatencyMS is the observed check duration in milliseconds.
	LatencyMS int64
	// Class is the §5.4.3 diagnostic classification; it never alters state.
	Class model.ResultClass
	// OK reports whether every assertion passed.
	OK bool
	// Err is a bounded diagnostic, "" when the check succeeded.
	Err string
	// Metadata is rich metadata JSON (§5.5), "" when there is none.
	Metadata string
	// ConfigGeneration is the configuration generation the check was admitted
	// under (D12.2), 0 for a row written before the column existed.
	//
	// It is what attributes an observation to a configuration. A check admitted
	// before a reload can complete after it: its row's id is above the reload's
	// watermark and its truncated at can fall in the reload's wall second, so
	// only this value proves the result describes the previous configuration.
	ConfigGeneration int64
	// Disposition is empty for ordinary observations. Superseded checks
	// stay in history only. A first report after a deadline starts a new run.
	Disposition string
}

// RecordCheck appends one results row: hot, full-resolution history (§8.2).
//
// It changes no state. The rows it writes are what the snapshot joins onto a
// monitor for result_class, latency_ms and error (§10.2); they are not a state
// record, and deleting them (retention, §8.2) leaves state intact.
func (db *DB) RecordCheck(ctx context.Context, r CheckResult) error {
	if r.MonitorID == "" {
		return errors.New("store: record check: empty monitor id")
	}
	if r.Class == "" {
		return errors.New("store: record check: empty result class")
	}
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO results
				(monitor_id, at, latency_ms, result_class, ok, error, metadata, config_generation, disposition)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.MonitorID, FormatTime(r.At), r.LatencyMS, string(r.Class),
			boolInt(r.OK), nullIfEmpty(r.Err), nullIfEmpty(r.Metadata), r.ConfigGeneration, nullIfEmpty(r.Disposition)); err != nil {
			return fmt.Errorf("store: insert result for %s: %w", r.MonitorID, err)
		}
		return nil
	})
}

// ApplyTransition writes the transition row and the state_intervals row(s) it
// implies in ONE transaction (§8.1), then returns the new transitions.id.
//
// That id is the SSE event ID (§6.6, D14) and is allocated here and nowhere
// else: callers take it from the return value rather than reading the row back,
// so there is exactly one event counter in the system.
//
// Interval bookkeeping (§8.1):
//
//   - If the resource has an open interval, it is closed at the transition's at.
//   - A new interval opens at that same at with the new state.
//   - A resource observed for the first time has no open interval, so it gets an
//     open one with no close.
//
// Both statements use the transition's at, never a clock reading: the interval
// boundary is the observation time, and using "now" would put the boundary
// later than the observation it belongs to. The transition and both interval
// operations commit together, so no reader can see the transition log claim a
// change the interval table does not reflect, or vice versa (§8.1).
//
// Nothing is published here. Publication is commit-driven and belongs to the
// caller (§10.3): the engine publishes after this returns successfully, so a
// rolled-back transaction cannot produce an event.
//
// ApplyTransition writes no durable sink work. Callers that only write history
// (tests, tools, retention fixtures) use it; the engine uses
// ApplyTransitionWithSinkWork when a sink is installed.
func (db *DB) ApplyTransition(ctx context.Context, t model.Transition) (int64, error) {
	return db.applyTransition(ctx, t, nil)
}

// SinkWork is the observation context a committed transition carries to the
// incident manager. ResultClass and Diagnostic are both empty for a group
// transition, which has no observation to describe.
type SinkWork struct {
	ResultClass model.ResultClass
	Diagnostic  string
}

// ApplyTransitionWithSinkWork writes the transition, its interval rows and one
// durable pending_sink_transitions row in ONE transaction, then returns the new
// transitions.id.
//
// The pending row is the promise that the sink call still owes this transition:
// if the process stops after the commit, boot delivers the work again. It is
// written in the same transaction as the transition so a committed transition
// that has not reached the sink is always discoverable, and a rolled-back write
// leaves no phantom work behind.
//
// The transition, interval bookkeeping and validation are identical to
// ApplyTransition (§8.1); only the extra row differs.
func (db *DB) ApplyTransitionWithSinkWork(ctx context.Context, t model.Transition, work SinkWork) (int64, error) {
	return db.applyTransition(ctx, t, &work)
}

// applyTransition is the shared writer of ApplyTransition and
// ApplyTransitionWithSinkWork. work is nil when no sink is installed at the time
// of the transition, which is what keeps the pending table empty in that case.
func (db *DB) applyTransition(ctx context.Context, t model.Transition, work *SinkWork) (int64, error) {
	if err := validateTransition(t); err != nil {
		return 0, err
	}

	at := FormatTime(t.At)
	kind := string(t.ResourceKind)

	var id int64
	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO transitions
				(resource_kind, resource_id, from_state, to_state, at, config_generation, cause)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			kind, t.ResourceID, nullIfEmpty(string(t.FromState)), string(t.ToState),
			at, t.ConfigGeneration, string(t.Cause))
		if err != nil {
			return fmt.Errorf("store: insert transition for %s %s: %w", kind, t.ResourceID, err)
		}
		// LastInsertId is the new transitions.id: AUTOINCREMENT guarantees it
		// is above every ID ever issued, including across a retention delete
		// that emptied the table (§6.6, D14).
		id, err = res.LastInsertId()
		if err != nil {
			return fmt.Errorf("store: transition id for %s %s: %w", kind, t.ResourceID, err)
		}

		if _, err := tx.ExecContext(ctx,
			`UPDATE state_intervals
			    SET end_at = ?
			  WHERE resource_kind = ? AND resource_id = ? AND end_at IS NULL`,
			at, kind, t.ResourceID); err != nil {
			return fmt.Errorf("store: close interval for %s %s: %w", kind, t.ResourceID, err)
		}

		// The new interval carries the transition's config_generation: it is
		// the generation under which this state was observed (§6.6). The
		// interval just closed keeps the generation that opened it — closing is
		// not an observation.
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO state_intervals
				(resource_kind, resource_id, state, start_at, end_at, config_generation)
			 VALUES (?, ?, ?, ?, NULL, ?)`,
			kind, t.ResourceID, string(t.ToState), at, t.ConfigGeneration); err != nil {
			return fmt.Errorf("store: open interval for %s %s: %w", kind, t.ResourceID, err)
		}

		// The durable sink promise, in the same transaction as the transition it
		// names: a committed transition that still owes the sink a delivery is
		// never invisible. result_class and diagnostic are NOT NULL; the empty
		// string is the documented "no observation" value for a group
		// transition.
		if work != nil {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO pending_sink_transitions
					(transition_id, resource_kind, resource_id, result_class, diagnostic)
				 VALUES (?, ?, ?, ?, ?)`,
				id, kind, t.ResourceID, string(work.ResultClass), work.Diagnostic); err != nil {
				return fmt.Errorf("store: insert pending sink work for %s %s: %w", kind, t.ResourceID, err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// validateTransition rejects a transition the schema cannot represent.
//
// to_state is required by the task's contract and by the schema: state_intervals
// is NOT NULL in state, and a transition with no to_state would open an empty
// interval. The remaining checks mirror the other NOT NULL columns; an empty
// enum value is a programming error, not an observation, and rejecting it here
// keeps it out of the durable log rather than surfacing as a mystery row later.
func validateTransition(t model.Transition) error {
	switch {
	case t.ToState == "":
		return errors.New("store: apply transition: empty to_state")
	case t.ResourceKind == "":
		return errors.New("store: apply transition: empty resource_kind")
	case t.ResourceID == "":
		return errors.New("store: apply transition: empty resource_id")
	case t.Cause == "":
		return errors.New("store: apply transition: empty cause")
	}
	return nil
}

// SetConfigGeneration stores the global configuration generation counter
// (§6.6). The counter is a single global value for the whole process, not one
// per resource: grouping history by generation (§8.3) needs one axis, and
// per-resource counters would not be comparable across resources. It is
// incremented by the engine when an applied configuration changed something
// that could alter evaluation or history; ConfigGeneration reads it back.
func (db *DB) SetConfigGeneration(ctx context.Context, gen int64) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE metadata SET value = ? WHERE key = ?`,
			strconv.FormatInt(gen, 10), keyConfigGeneration)
		if err != nil {
			return fmt.Errorf("store: set config_generation: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: set config_generation: %w", err)
		}
		// The row is seeded by the initial schema, so zero rows means the
		// database is not what this code thinks it is; reporting success would
		// hide that.
		if n != 1 {
			return fmt.Errorf("store: set config_generation: updated %d rows, want 1", n)
		}
		return nil
	})
}

// SetConfigState stores the configuration generation and the fingerprint of
// the configuration that produced it in ONE writer transaction (D-REL). A
// reader can therefore never see the new generation paired with the previous
// configuration's fingerprint: either both rows move or neither does.
//
// It deliberately leaves the generation boundary (D11.2) — the start instant
// and the result-id watermark — untouched: it is used where the generation does
// NOT start — adopting a fingerprint on an upgrade, or normalising the seeded
// generation 0 — so rewriting the boundary there would date the generation at a
// restart that did not start one. SetConfigStateStarted writes the boundary when
// a generation really starts.
//
// The rows are upserted rather than updated: config_generation is seeded by the
// schema, but config_fingerprint is absent on a database written before the
// reload phase, and the first accepted reload is what creates it.
func (db *DB) SetConfigState(ctx context.Context, gen int64, fingerprint string) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		upsert := func(key, value string) error {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO metadata (key, value) VALUES (?, ?)
				 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
				key, value); err != nil {
				return fmt.Errorf("store: set config state (%s): %w", key, err)
			}
			return nil
		}
		if err := upsert(keyConfigGeneration, strconv.FormatInt(gen, 10)); err != nil {
			return err
		}
		return upsert(keyConfigFingerprint, fingerprint)
	})
}

// SetConfigStateStarted stores the configuration generation, the fingerprint
// that produced it, and the generation boundary — the instant the generation
// started and the insertion watermark of the results that already existed — in
// ONE writer transaction (D-REL, D11.2).
//
// It is the writer for a generation that actually starts: a semantic reload, a
// semantic change detected at boot, or the first time a database acquires a
// boundary at all. All four rows move together, so a reader can never pair a
// generation with another generation's fingerprint, timestamp or watermark. A
// later restart uses max(interval start, boundary) plus the watermark to keep
// exactly the hysteresis counters that results observed under this generation
// established.
//
// resultID is the largest results.id the caller observed at the start, or 0
// when it saw none. The write takes the larger of that value and the MAX(id)
// read inside this same transaction: the writer serialises every result insert
// (§8.4), so a row committed between the caller's read and this write is
// included in the boundary rather than slipping past it as "new" evidence.
func (db *DB) SetConfigStateStarted(ctx context.Context, gen int64, fingerprint string, startedAt time.Time, resultID int64) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// A row committed before this transaction is at or below the watermark;
		// one committed after it gets a greater id. Reading here, on the single
		// writer, is what makes that boundary exact.
		var current int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(id), 0) FROM results`).Scan(&current); err != nil {
			return fmt.Errorf("store: read result watermark: %w", err)
		}
		if current > resultID {
			resultID = current
		}

		upsert := func(key, value string) error {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO metadata (key, value) VALUES (?, ?)
				 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
				key, value); err != nil {
				return fmt.Errorf("store: set config state (%s): %w", key, err)
			}
			return nil
		}
		if err := upsert(keyConfigGeneration, strconv.FormatInt(gen, 10)); err != nil {
			return err
		}
		if err := upsert(keyConfigFingerprint, fingerprint); err != nil {
			return err
		}
		if err := upsert(keyConfigGenerationStartedAt, FormatTime(startedAt)); err != nil {
			return err
		}
		return upsert(keyConfigGenerationResultID, strconv.FormatInt(resultID, 10))
	})
}

// boolInt maps a Go bool to the 0/1 integers SQLite stores.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// nullIfEmpty maps an "absent" empty string to SQL NULL, so a column can
// distinguish "no value" from "a value that happens to be empty" where a reader
// ever needs to.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
