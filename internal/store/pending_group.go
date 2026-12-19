package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// This file owns the durable half of D11.3: a group evaluation whose transition
// write failed. The engine keeps the pending set in memory for the running
// process (it retries it on every staleness sweep), and mirrors it here so a
// restart does not forget the repair. The rows are a to-do list, not state: a
// pending row never changes the state a reader sees, and it is deleted as soon
// as the evaluation commits or produces no change.

// SetPendingGroup records that group id must be evaluated again with cause.
//
// It upserts: a second failure of the same group replaces the cause but keeps
// created_at, the instant the repair was first recorded. The row is a repair
// marker, not a failure log, so the first time is the useful one — it is when
// the state a reader sees stopped matching the graph.
//
// The write goes through the single writer (§8.4) and uses the injected clock
// (D23), so created_at is deterministic in tests like every other timestamp.
func (db *DB) SetPendingGroup(ctx context.Context, id string, cause model.Cause) error {
	if id == "" {
		return errors.New("store: set pending group: empty group id")
	}
	if cause == "" {
		return errors.New("store: set pending group: empty cause")
	}
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO pending_group_evaluations (group_id, cause, created_at)
			 VALUES (?, ?, ?)
			 ON CONFLICT (group_id) DO UPDATE SET cause = excluded.cause`,
			id, string(cause), FormatTime(db.clk.Now())); err != nil {
			return fmt.Errorf("store: set pending group %s: %w", id, err)
		}
		return nil
	})
}

// DeletePendingGroup drops a group's repair marker. Deleting an id that is not
// pending is not an error: the caller clears only groups it recorded, but a
// retry and a boot pass can race the same row and "already gone" is the goal.
func (db *DB) DeletePendingGroup(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("store: delete pending group: empty group id")
	}
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM pending_group_evaluations WHERE group_id = ?`, id); err != nil {
			return fmt.Errorf("store: delete pending group %s: %w", id, err)
		}
		return nil
	})
}

// PendingGroups returns every recorded group repair, keyed by group id, with
// the cause the failed pass carried. It is an empty map, never nil, when
// nothing is pending.
//
// The query runs on the read-only pool, so boot can load the set without
// touching the writer.
func (db *DB) PendingGroups(ctx context.Context) (map[string]model.Cause, error) {
	rows, err := db.rdb.QueryContext(ctx,
		`SELECT group_id, cause FROM pending_group_evaluations`)
	if err != nil {
		return nil, fmt.Errorf("store: read pending groups: %w", err)
	}
	defer rows.Close()

	pending := make(map[string]model.Cause)
	for rows.Next() {
		var (
			id    string
			cause string
		)
		if err := rows.Scan(&id, &cause); err != nil {
			return nil, fmt.Errorf("store: scan pending group: %w", err)
		}
		pending[id] = model.Cause(cause)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read pending groups: %w", err)
	}
	return pending, nil
}
