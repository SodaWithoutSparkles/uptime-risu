package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// This file owns the durable half of finding 1: a transition whose sink call
// has not completed. The row is written by ApplyTransitionWithSinkWork in the
// same transaction as the transition, read whole at boot, retried by the engine,
// and deleted once the sink has accepted the transition. The table is small on
// purpose: it holds only undelivered work, so no index is needed.

// PendingSinkTransition is one undelivered transition, with the observation
// context the sink call needs.
//
// Missing is true when the transitions row no longer exists — retention removed
// it while the work was still pending. The transition itself is then absent;
// only the pending row's own fields (ID, resource, class, diagnostic) survive.
// The engine drops such an entry: there is nothing left to deliver.
type PendingSinkTransition struct {
	ID          int64
	Transition  model.Transition
	ResultClass model.ResultClass
	Diagnostic  string
	Missing     bool
}

// PendingSinkTransitions returns every undelivered transition, lowest id first.
//
// The engine needs the ascending order: the incident manager is safe under a
// repeated delivery only when the transitions of one resource arrive in id
// order, and this list is also the boot recovery order. The join is a LEFT JOIN
// so a pending row whose transition retention removed still comes back — marked
// Missing — and the caller can delete it instead of retrying forever.
//
// The read runs on the read-only pool, so boot can load the work without
// touching the writer.
func (db *DB) PendingSinkTransitions(ctx context.Context) ([]PendingSinkTransition, error) {
	rows, err := db.rdb.QueryContext(ctx, `
		SELECT p.transition_id, p.resource_kind, p.resource_id, p.result_class, p.diagnostic,
		       t.from_state, t.to_state, t.at, t.config_generation, t.cause
		  FROM pending_sink_transitions p
		  LEFT JOIN transitions t ON t.id = p.transition_id
		 ORDER BY p.transition_id`)
	if err != nil {
		return nil, fmt.Errorf("store: read pending sink transitions: %w", err)
	}
	defer rows.Close()

	var pending []PendingSinkTransition
	for rows.Next() {
		var (
			id                  int64
			kind, resourceID    string
			class, diagnostic   string
			from, to, at, cause sql.NullString
			configGeneration    sql.NullInt64
		)
		if err := rows.Scan(
			&id, &kind, &resourceID, &class, &diagnostic,
			&from, &to, &at, &configGeneration, &cause,
		); err != nil {
			return nil, fmt.Errorf("store: scan pending sink transition: %w", err)
		}

		entry := PendingSinkTransition{
			ID:          id,
			ResultClass: model.ResultClass(class),
			Diagnostic:  diagnostic,
			Transition: model.Transition{
				ID:           id,
				ResourceKind: model.ResourceKind(kind),
				ResourceID:   resourceID,
			},
		}
		// to_state is NOT NULL on a real transition, so its presence tells a live
		// transition from one that retention removed.
		if to.Valid {
			entry.Transition.FromState = model.State(from.String)
			entry.Transition.ToState = model.State(to.String)
			entry.Transition.ConfigGeneration = configGeneration.Int64
			entry.Transition.Cause = model.Cause(cause.String)
			if at.Valid {
				ts, err := ParseTime(at.String)
				if err != nil {
					return nil, fmt.Errorf("store: parse pending sink transition %d time: %w", id, err)
				}
				entry.Transition.At = ts
			}
		} else {
			entry.Missing = true
		}
		pending = append(pending, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read pending sink transitions: %w", err)
	}
	return pending, nil
}

// CompleteSinkTransition drops the durable promise for one transition. Deleting
// an id that is not pending is not an error: a retry and a boot recovery can
// race the same row, and "already gone" is the goal.
func (db *DB) CompleteSinkTransition(ctx context.Context, transitionID int64) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM pending_sink_transitions WHERE transition_id = ?`, transitionID); err != nil {
			return fmt.Errorf("store: complete sink transition %d: %w", transitionID, err)
		}
		return nil
	})
}
