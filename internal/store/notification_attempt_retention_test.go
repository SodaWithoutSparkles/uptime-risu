package store

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// seedAttempts inserts n attempt events, all at at.
func seedAttempts(t *testing.T, db *DB, n int, at time.Time) {
	t.Helper()
	ctx := context.Background()
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO notification_attempts (destination, result_class, at) VALUES ('hooks', 'config_error', ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := 0; i < n; i++ {
			if _, err := stmt.ExecContext(ctx, FormatTime(at)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed %d notification attempts: %v", n, err)
	}
}

// TestPruneAttemptsUsesItsOwnCutoff covers the independent ledger cutoff: the
// incident cutoff never deletes attempts (it can be far shorter than the
// rate-limit window), and the attempt cutoff deletes exactly its expired rows.
func TestPruneAttemptsUsesItsOwnCutoff(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	expired := retentionBase.Add(-time.Hour)
	fresh := retentionBase.Add(time.Hour)
	seedAttempts(t, db, 1, expired)
	seedAttempts(t, db, 1, fresh)

	// IncidentsBefore alone must not touch the ledger, however old it is.
	rep, err := db.Prune(ctx, PrunePolicy{IncidentsBefore: retentionBase.Add(-48 * time.Hour)})
	if err != nil {
		t.Fatalf("Prune(incidents only): %v", err)
	}
	if rep != (PruneReport{}) {
		t.Errorf("Prune(incidents only) report = %+v, want empty", rep)
	}
	if n := countRows(t, db, "notification_attempts"); n != 2 {
		t.Fatalf("attempts after an incident-only prune = %d, want 2 (the ledger is not tied to incidents)", n)
	}

	// Its own cutoff deletes the expired event and keeps the fresh one.
	if _, err := db.Prune(ctx, PrunePolicy{AttemptsBefore: retentionBase}); err != nil {
		t.Fatalf("Prune(attempts): %v", err)
	}
	if n := scalarCount(t, db,
		`SELECT count(*) FROM notification_attempts WHERE at < ?`, FormatTime(retentionBase)); n != 0 {
		t.Errorf("expired notification attempts = %d, want 0", n)
	}
	if n := scalarCount(t, db,
		`SELECT count(*) FROM notification_attempts WHERE at >= ?`, FormatTime(retentionBase)); n != 1 {
		t.Errorf("fresh notification attempts = %d, want 1 (the newer attempt must survive)", n)
	}

	// A rerun deletes nothing.
	if _, err := db.Prune(ctx, PrunePolicy{AttemptsBefore: retentionBase}); err != nil {
		t.Fatalf("second Prune: %v", err)
	}
	if n := countRows(t, db, "notification_attempts"); n != 1 {
		t.Errorf("notification_attempts rows after rerun = %d, want 1", n)
	}
}

// TestPruneAttemptsChunked proves the ledger prune loops until no expired row
// remains: more than one pruneChunkSize is deleted in a single call, and the
// fresh row survives.
func TestPruneAttemptsChunked(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	expired := 2*pruneChunkSize + 7
	seedAttempts(t, db, expired, retentionBase.Add(-time.Hour))
	seedAttempts(t, db, 1, retentionBase.Add(time.Hour))

	if _, err := db.Prune(ctx, PrunePolicy{AttemptsBefore: retentionBase}); err != nil {
		t.Fatalf("Prune(attempts): %v", err)
	}
	if n := scalarCount(t, db,
		`SELECT count(*) FROM notification_attempts WHERE at < ?`, FormatTime(retentionBase)); n != 0 {
		t.Errorf("expired notification attempts left = %d, want 0 after %d rows", n, expired)
	}
	if n := countRows(t, db, "notification_attempts"); n != 1 {
		t.Errorf("notification_attempts rows = %d, want the 1 fresh row", n)
	}
}
