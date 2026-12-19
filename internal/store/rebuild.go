package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// rebuildChunkSize bounds how many transitions of one resource are held in
// memory at a time during a rebuild. The rebuild is per resource anyway; the
// chunk keeps a resource with a very long history from being loaded whole.
const rebuildChunkSize = 1000

// RebuildReport counts what one RebuildIntervals call processed.
type RebuildReport struct {
	// Resources is the number of resources rebuilt, including resources that
	// had intervals but no transitions left (their intervals are removed).
	Resources int64
	// Intervals is the number of state_intervals rows written.
	Intervals int64
}

// rebuildTarget identifies one resource's rows in the two history tables.
type rebuildTarget struct {
	kind string // stored form of model.ResourceKind
	id   string
}

// RebuildIntervals reconstructs state_intervals from the transition log
// (D-RBI, §8.2): state_intervals is an index over transitions, not an
// independent record, so it must always be derivable from them.
//
// Each resource is rebuilt in one writer transaction: its interval rows are
// deleted, its transitions are replayed in id order, and the implied intervals
// are written — one closed interval per transition (closed at the next
// transition's at) plus the final open interval, whose state and generation come
// from the latest transition. Because the delete and the rewrite commit
// together, a reader on the read pool sees either the old interval set or the
// new one, never an empty one.
//
// The target set is the union of the resources named in transitions and in
// state_intervals. A resource with no transitions ends with no interval at all:
// an interval without a transition that opened it is unreconstructable, so
// keeping it would leave a state the log cannot justify.
//
// Resumability is per resource: a failure or a cancelled context between
// resources leaves every completed resource rebuilt and every pending one
// untouched, so a second run converges. Rebuilding an already-correct resource
// rewrites the same rows and is a no-op in content.
//
// Memory is bounded by rebuildChunkSize transitions per resource and by one
// resource in flight, not by the size of the history.
func (db *DB) RebuildIntervals(ctx context.Context) (RebuildReport, error) {
	var rep RebuildReport

	targets, err := db.rebuildTargets(ctx)
	if err != nil {
		return rep, err
	}

	for _, tgt := range targets {
		// Cancellation is honoured between resources: one resource is rebuilt
		// atomically, and its transaction only commits if the whole replay
		// succeeds.
		if err := ctx.Err(); err != nil {
			return rep, fmt.Errorf("store: rebuild intervals: %w", err)
		}
		n, err := db.rebuildResource(ctx, tgt)
		if err != nil {
			return rep, err
		}
		rep.Resources++
		rep.Intervals += n
	}
	return rep, nil
}

// rebuildTargets lists every resource with history, ordered so a rerun walks the
// same sequence. The read runs on the read pool: listing is a read, and the
// writer is needed only for the per-resource rewrite.
func (db *DB) rebuildTargets(ctx context.Context) ([]rebuildTarget, error) {
	rows, err := db.rdb.QueryContext(ctx, `
		SELECT resource_kind, resource_id FROM transitions
		UNION
		SELECT resource_kind, resource_id FROM state_intervals
		ORDER BY resource_kind, resource_id`)
	if err != nil {
		return nil, fmt.Errorf("store: rebuild intervals: list resources: %w", err)
	}
	defer rows.Close()

	var out []rebuildTarget
	for rows.Next() {
		var tgt rebuildTarget
		if err := rows.Scan(&tgt.kind, &tgt.id); err != nil {
			return nil, fmt.Errorf("store: rebuild intervals: list resources: %w", err)
		}
		out = append(out, tgt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: rebuild intervals: list resources: %w", err)
	}
	return out, nil
}

// rebuildResource deletes and rebuilds one resource's intervals in one writer
// transaction and returns the number of interval rows written.
func (db *DB) rebuildResource(ctx context.Context, tgt rebuildTarget) (int64, error) {
	var inserted int64

	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM state_intervals WHERE resource_kind = ? AND resource_id = ?`,
			tgt.kind, tgt.id); err != nil {
			return fmt.Errorf("store: rebuild intervals for %s %s: delete: %w", tgt.kind, tgt.id, err)
		}
		inserted = 0

		insert := func(t model.Transition, end any) error {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO state_intervals
					(resource_kind, resource_id, state, start_at, end_at, config_generation)
				 VALUES (?, ?, ?, ?, ?, ?)`,
				tgt.kind, tgt.id, string(t.ToState), FormatTime(t.At), end,
				t.ConfigGeneration); err != nil {
				return fmt.Errorf("store: rebuild intervals for %s %s: insert: %w", tgt.kind, tgt.id, err)
			}
			inserted++
			return nil
		}

		var (
			lastID   int64
			prev     model.Transition
			havePrev bool
		)
		for {
			batch, err := readTransitionChunk(ctx, tx, tgt, lastID)
			if err != nil {
				return err
			}
			for _, t := range batch {
				// The previous transition's interval ends where this one
				// begins, exactly as ApplyTransition closes it: the boundary is
				// the later observation time, not a clock reading.
				if havePrev {
					if err := insert(prev, FormatTime(t.At)); err != nil {
						return err
					}
				}
				prev, havePrev = t, true
				lastID = t.ID
			}
			if len(batch) < rebuildChunkSize {
				break
			}
		}

		if havePrev {
			// The latest transition opens the resource's current interval: its
			// to_state is the state, its at the start, its generation the
			// generation under which that state was observed (§6.6, §8.1).
			if err := insert(prev, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return inserted, nil
}

// readTransitionChunk reads the next rebuildChunkSize transitions of one
// resource after afterID, in id order — the log's only ordering authority
// (§6.6).
//
// The rows are fully decoded and closed before the caller writes the intervals
// they imply: a transaction holds one connection, and interleaving a write with
// an open cursor on it is not something SQLite's single connection tolerates
// reliably.
func readTransitionChunk(ctx context.Context, tx *sql.Tx, tgt rebuildTarget, afterID int64) ([]model.Transition, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, resource_kind, resource_id, from_state, to_state, at,
		       config_generation, cause
		  FROM transitions
		 WHERE resource_kind = ? AND resource_id = ? AND id > ?
		 ORDER BY id ASC
		 LIMIT ?`, tgt.kind, tgt.id, afterID, rebuildChunkSize)
	if err != nil {
		return nil, fmt.Errorf("store: rebuild intervals for %s %s: read: %w", tgt.kind, tgt.id, err)
	}
	defer rows.Close()

	out := make([]model.Transition, 0, rebuildChunkSize)
	for rows.Next() {
		t, err := scanTransition(rows)
		if err != nil {
			return nil, fmt.Errorf("store: rebuild intervals for %s %s: read: %w", tgt.kind, tgt.id, err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: rebuild intervals for %s %s: read: %w", tgt.kind, tgt.id, err)
	}
	return out, nil
}
