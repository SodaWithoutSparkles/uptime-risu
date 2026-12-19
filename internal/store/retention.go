package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// pruneChunkSize bounds the rows one retention delete may remove: every chunk is
// its own transaction, so a kill mid-prune loses at most the chunk in flight and
// the next run continues where this one stopped (§8.4, D-RET).
const pruneChunkSize = 1000

// PrunePolicy selects what retention deletes and how far back it keeps data.
//
// Each field is a cutoff: rows strictly older than it are pruned. A zero time
// means "do not prune this table" — that is how transitions and incidents stay
// indefinite by default (§8.2, D-RET): the caller simply leaves them zero rather
// than passing a far-past sentinel that a clock change could make meaningful.
type PrunePolicy struct {
	// ResultsBefore prunes results rows with at < ResultsBefore (§8.2).
	ResultsBefore time.Time
	// IntervalsBefore prunes closed state_intervals rows with
	// end_at < IntervalsBefore. An open interval (end_at IS NULL) is never
	// pruned: it is the current state, not history.
	IntervalsBefore time.Time
	// RollupsBefore prunes rollups rows with bucket_start < RollupsBefore.
	RollupsBefore time.Time
	// TransitionsBefore prunes transitions rows with at < TransitionsBefore,
	// except each resource's newest such row: that row is the anchor a history
	// window opening at the cutoff needs (§8.2).
	TransitionsBefore time.Time
	// IncidentsBefore prunes resolved incidents with
	// resolved_at < IncidentsBefore together with their notification jobs.
	// Open incidents are never pruned.
	IncidentsBefore time.Time
	// SilencesBefore prunes silences with until_at < SilencesBefore. until_at
	// is the exclusive end of a silence, so an active silence is always later
	// than any past cutoff and is never pruned.
	SilencesBefore time.Time
	// AttemptsBefore prunes notification attempt events with at <
	// AttemptsBefore. It is deliberately unrelated to IncidentsBefore: the
	// ledger is the rate-limit window, which is usually far shorter than
	// incident retention, and an incident prune must never delete an attempt an
	// active budget still counts (§9.3).
	AttemptsBefore time.Time
}

// PruneReport counts the rows one Prune call deleted, per table. Jobs counts the
// notification jobs deleted along with their pruned incidents.
type PruneReport struct {
	Results     int64
	Intervals   int64
	Rollups     int64
	Transitions int64
	Incidents   int64
	Jobs        int64
	Silences    int64
}

// Prune deletes expired rows table by table, in chunks of at most
// pruneChunkSize rows, each chunk in its own writer transaction (§8.4, D-RET).
//
// Chunking is what makes retention safe to interrupt: a chunk that committed
// stays committed, a chunk that did not roll back whole, and the next Prune call
// simply starts from whatever is still older than the cutoff. Prune is therefore
// idempotent in the only sense that matters for cleanup — a rerun with the same
// policy converges on the same rows.
//
// The loop for one table stops when a chunk deletes fewer than pruneChunkSize
// rows. The first error, including context cancellation checked between chunks,
// stops the whole call and returns the partial report together with the error:
// the counts describe exactly the committed chunks, never the failed one.
//
// Deletes run through the single writer seam, so cleanup can never write while a
// check result or transition commits, and readers on the read pool are never
// blocked by it (§8.4).
func (db *DB) Prune(ctx context.Context, p PrunePolicy) (PruneReport, error) {
	var rep PruneReport

	if !p.ResultsBefore.IsZero() {
		cutoff := FormatTime(p.ResultsBefore)
		n, err := db.pruneChunks(ctx, "results", func(ctx context.Context, tx *sql.Tx) (int64, error) {
			return execDelete(ctx, tx,
				`DELETE FROM results
				  WHERE id IN (SELECT id FROM results WHERE at < ? LIMIT ?)`,
				cutoff, pruneChunkSize)
		})
		rep.Results = n
		if err != nil {
			return rep, err
		}
	}

	if !p.IntervalsBefore.IsZero() {
		cutoff := FormatTime(p.IntervalsBefore)
		n, err := db.pruneChunks(ctx, "state_intervals", func(ctx context.Context, tx *sql.Tx) (int64, error) {
			// end_at IS NOT NULL is the open-interval guard: the row without an
			// end is the resource's current state (§8.1) and is not history.
			return execDelete(ctx, tx,
				`DELETE FROM state_intervals
				  WHERE id IN (SELECT id FROM state_intervals
				                WHERE end_at IS NOT NULL AND end_at < ? LIMIT ?)`,
				cutoff, pruneChunkSize)
		})
		rep.Intervals = n
		if err != nil {
			return rep, err
		}
	}

	if !p.RollupsBefore.IsZero() {
		cutoff := FormatTime(p.RollupsBefore)
		n, err := db.pruneChunks(ctx, "rollups", func(ctx context.Context, tx *sql.Tx) (int64, error) {
			// rollups has no explicit id column; rowid is the row identity here
			// (the table is not WITHOUT ROWID), so a chunk addresses exactly the
			// rows it selected.
			return execDelete(ctx, tx,
				`DELETE FROM rollups
				  WHERE rowid IN (SELECT rowid FROM rollups WHERE bucket_start < ? LIMIT ?)`,
				cutoff, pruneChunkSize)
		})
		rep.Rollups = n
		if err != nil {
			return rep, err
		}
	}

	if !p.TransitionsBefore.IsZero() {
		cutoff := FormatTime(p.TransitionsBefore)

		// Every resource keeps its newest transition older than the cutoff.
		// That row is the anchor a history query from the cutoff needs to
		// reconstruct the state the retained window opened in (§8.2); without
		// it, pruning would leave the window's opening state undiscoverable.
		// The anchors are read once, before the chunk loop, so the chunk delete
		// does not recompute them per transaction.
		//
		// Anchors make the retained IDs sparse: pruning [1,2,3,4] with anchors 1
		// and 3 deletes 2 and leaves [1,3,4]. That is why MIN(id) alone cannot
		// tell an SSE client its cursor is stranded — the oldest retained row may
		// be at or below the cursor while an interior event is gone. Each chunk
		// therefore records the highest id it deleted as the durable replay floor
		// (keyReplayFloor) in the same transaction that commits the delete, so a
		// killed prune can never delete rows without moving the floor with them.
		anchors, err := db.transitionAnchors(ctx, cutoff)
		if err != nil {
			return rep, err
		}
		if len(anchors) > 0 {
			// One JSON parameter carries the whole anchor set: no unbounded
			// SQL parameter list, and no per-chunk scan to find the anchors.
			encoded, err := json.Marshal(anchors)
			if err != nil {
				return rep, fmt.Errorf("store: prune transitions: encode anchors: %w", err)
			}
			n, err := db.pruneChunks(ctx, "transitions", func(ctx context.Context, tx *sql.Tx) (int64, error) {
				return deleteTransitionChunk(ctx, tx, cutoff, string(encoded))
			})
			rep.Transitions = n
			if err != nil {
				return rep, err
			}
		}
	}

	if !p.IncidentsBefore.IsZero() {
		cutoff := FormatTime(p.IncidentsBefore)
		var jobs int64
		n, err := db.pruneChunks(ctx, "incidents", func(ctx context.Context, tx *sql.Tx) (int64, error) {
			ids, err := resolveExpiredIncidentIDs(ctx, tx, cutoff)
			if err != nil {
				return 0, err
			}
			if len(ids) == 0 {
				return 0, nil
			}
			args := make([]any, len(ids))
			for i, id := range ids {
				args[i] = id
			}
			in := `(` + strings.Repeat("?,", len(ids)-1) + `?)`

			jobRes, err := tx.ExecContext(ctx,
				`DELETE FROM notification_jobs WHERE incident_id IN `+in, args...)
			if err != nil {
				return 0, fmt.Errorf("delete notification jobs: %w", err)
			}
			deletedJobs, err := jobRes.RowsAffected()
			if err != nil {
				return 0, fmt.Errorf("delete notification jobs: %w", err)
			}

			incRes, err := tx.ExecContext(ctx,
				`DELETE FROM incidents WHERE id IN `+in, args...)
			if err != nil {
				return 0, fmt.Errorf("delete incidents: %w", err)
			}
			deletedIncidents, err := incRes.RowsAffected()
			if err != nil {
				return 0, fmt.Errorf("delete incidents: %w", err)
			}
			// Counted only after both deletes ran: if the transaction fails, the
			// jobs come back with it and must not be reported.
			jobs += deletedJobs
			return deletedIncidents, nil
		})
		rep.Incidents = n
		rep.Jobs = jobs
		if err != nil {
			return rep, err
		}
	}

	if !p.SilencesBefore.IsZero() {
		cutoff := FormatTime(p.SilencesBefore)
		n, err := db.pruneChunks(ctx, "silences", func(ctx context.Context, tx *sql.Tx) (int64, error) {
			return execDelete(ctx, tx,
				`DELETE FROM silences
				  WHERE id IN (SELECT id FROM silences WHERE until_at < ? LIMIT ?)`,
				cutoff, pruneChunkSize)
		})
		rep.Silences = n
		if err != nil {
			return rep, err
		}
	}

	if !p.AttemptsBefore.IsZero() {
		cutoff := FormatTime(p.AttemptsBefore)
		// The attempt ledger is the rate-limit window, not incident history, so
		// it has its own cutoff and its own chunk loop: an incident prune with a
		// shorter retention must not delete an attempt an active budget still
		// counts. The rows are not reported (PruneReport describes history
		// tables), but they are deleted in bounded chunks like every other table.
		if _, err := db.pruneChunks(ctx, "notification_attempts", func(ctx context.Context, tx *sql.Tx) (int64, error) {
			return execDelete(ctx, tx,
				`DELETE FROM notification_attempts
				  WHERE id IN (SELECT id FROM notification_attempts WHERE at < ? LIMIT ?)`,
				cutoff, pruneChunkSize)
		}); err != nil {
			return rep, err
		}
	}

	return rep, nil
}

// deleteTransitionChunk deletes one chunk of expired, non-anchor transitions
// and raises the durable replay floor to the highest id it removed, inside the
// same transaction.
//
// Selecting the ids first is what makes the floor trustworthy: the DELETE
// targets exactly the rows this statement read, so the floor written here is the
// highest id that is provably gone once the transaction commits. The DELETE and
// the floor upsert commit together, so an interrupted prune leaves a floor that
// is never behind the deletions it committed.
//
// ORDER BY id keeps deletion oldest-first, matching transitions.id AUTOINCREMENT:
// a client cursor below the deleted range is resynced by the floor rather than
// silently skipped over.
func deleteTransitionChunk(ctx context.Context, tx *sql.Tx, cutoff, anchorsJSON string) (int64, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM transitions
		  WHERE at < ?
		    AND id NOT IN (SELECT value FROM json_each(?))
		  ORDER BY id
		  LIMIT ?`, cutoff, anchorsJSON, pruneChunkSize)
	if err != nil {
		return 0, fmt.Errorf("select expired transitions: %w", err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, fmt.Errorf("select expired transitions: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("select expired transitions: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}

	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	in := `(` + strings.Repeat("?,", len(ids)-1) + `?)`

	deleted, err := execDelete(ctx, tx, `DELETE FROM transitions WHERE id IN `+in, args...)
	if err != nil {
		return 0, fmt.Errorf("delete transitions: %w", err)
	}
	if deleted == 0 {
		return 0, nil
	}

	// ids is ascending, so the last one is the highest id this chunk removed.
	// transitions.id is AUTOINCREMENT, so deleting the oldest rows cannot
	// reissue an ID a client has already seen (§6.6, D14).
	if err := raiseReplayFloor(ctx, tx, ids[len(ids)-1]); err != nil {
		return 0, err
	}
	return deleted, nil
}

// raiseReplayFloor records id as the replay floor unless a higher floor is
// already stored. It never lowers the floor: ids are never reissued, so a floor
// that has moved past a deleted event stays valid forever, and lowering it would
// tell a client its cursor can be replayed when the events under it are gone.
//
// The current value is read inside the transaction so a malformed stored value
// fails the prune loudly instead of being cast to 0 — silently lowering the
// floor is exactly the gap this metadata exists to close.
func raiseReplayFloor(ctx context.Context, tx *sql.Tx, id int64) error {
	var raw string
	err := tx.QueryRowContext(ctx,
		`SELECT value FROM metadata WHERE key = ?`, keyReplayFloor).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read replay floor: %w", err)
	}
	if err == nil {
		floor, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil {
			return fmt.Errorf("read replay floor %q: %w", raw, parseErr)
		}
		if floor >= id {
			return nil
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO metadata (key, value) VALUES (?, ?)
		 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		keyReplayFloor, strconv.FormatInt(id, 10)); err != nil {
		return fmt.Errorf("record replay floor: %w", err)
	}
	return nil
}

// resolveExpiredIncidentIDs selects one chunk of resolved incidents older than
// cutoff. The IDs are read first, inside the same transaction that deletes them,
// so the job delete and the incident delete are guaranteed to target the same
// set — an incident never loses its jobs while the incident survives and never
// survives without them.
func resolveExpiredIncidentIDs(ctx context.Context, tx *sql.Tx, cutoff string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM incidents
		  WHERE resolved_at IS NOT NULL AND resolved_at < ?
		  LIMIT ?`, cutoff, pruneChunkSize)
	if err != nil {
		return nil, fmt.Errorf("select expired incidents: %w", err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("select expired incidents: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("select expired incidents: %w", err)
	}
	return ids, nil
}

// transitionAnchors returns the newest transition older than cutoff for every
// resource. Those rows are the opening state of the retained history window and
// are never pruned (§8.2).
//
// "Newest" uses exactly the ordering LastTransitionBefore reads with —
// ORDER BY at DESC, id DESC — not MAX(id). A clock step can make an older
// timestamp arrive with a higher id, and selecting by id would then preserve a
// row history never uses while deleting the one it does, so the window would
// open in the wrong state.
//
// The query runs on the read pool like every other history read, so it cannot
// block the writer and never observes an uncommitted transition.
func (db *DB) transitionAnchors(ctx context.Context, cutoff string) ([]int64, error) {
	rows, err := db.rdb.QueryContext(ctx, `
		SELECT id FROM (
			SELECT id,
			       ROW_NUMBER() OVER (
			           PARTITION BY resource_kind, resource_id
			           ORDER BY at DESC, id DESC
			       ) AS rn
			  FROM transitions
			 WHERE at < ?
		) WHERE rn = 1`, cutoff)
	if err != nil {
		return nil, fmt.Errorf("store: prune transitions: read anchors: %w", err)
	}
	defer rows.Close()

	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: prune transitions: read anchors: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: prune transitions: read anchors: %w", err)
	}
	return ids, nil
}

// pruneChunks runs chunk transactions until one deletes fewer than
// pruneChunkSize rows, returning the rows deleted by the committed chunks.
//
// Context cancellation is checked between chunks, never inside one: a chunk that
// reached the writer commits or rolls back as a whole, and its outcome is
// authoritative. That is the same rule as write's, and it is what keeps the
// reported count equal to the committed state.
func (db *DB) pruneChunks(ctx context.Context, op string, chunk func(context.Context, *sql.Tx) (int64, error)) (int64, error) {
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, fmt.Errorf("store: prune %s: %w", op, err)
		}

		var n int64
		err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			var err error
			n, err = chunk(ctx, tx)
			return err
		})
		if err != nil {
			return total, fmt.Errorf("store: prune %s: %w", op, err)
		}
		total += n
		if n < pruneChunkSize {
			return total, nil
		}
	}
}

// execDelete runs one DELETE and returns its row count.
func execDelete(ctx context.Context, tx *sql.Tx, query string, args ...any) (int64, error) {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
