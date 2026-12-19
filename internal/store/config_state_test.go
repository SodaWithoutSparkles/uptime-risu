package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// TestConfigStateEmptyStore pins the upgrade signal: a fresh database has the
// seeded generation 0 but no fingerprint, so boot knows it must adopt the
// current configuration without bumping anything.
func TestConfigStateEmptyStore(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	gen, fingerprint, has, err := db.ConfigState(ctx)
	if err != nil {
		t.Fatalf("ConfigState: %v", err)
	}
	if gen != 0 || fingerprint != "" || has {
		t.Errorf("ConfigState = (%d, %q, %t), want (0, \"\", false)", gen, fingerprint, has)
	}

	// ConfigGeneration stays compatible with the old reader.
	if got, err := db.ConfigGeneration(ctx); err != nil || got != 0 {
		t.Errorf("ConfigGeneration = (%d, %v), want (0, nil)", got, err)
	}
}

// TestSetConfigStateIsAtomicAndSurvivesReopen writes both metadata keys through
// the single-writer transaction and reopens the database to prove they persist
// together.
func TestSetConfigStateIsAtomicAndSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.Real()
	db := openClockDBAt(t, path, clk)
	ctx := context.Background()

	if err := db.SetConfigState(ctx, 7, "fingerprint-seven"); err != nil {
		t.Fatalf("SetConfigState: %v", err)
	}
	gen, fingerprint, has, err := db.ConfigState(ctx)
	if err != nil {
		t.Fatalf("ConfigState: %v", err)
	}
	if gen != 7 || fingerprint != "fingerprint-seven" || !has {
		t.Fatalf("ConfigState = (%d, %q, %t), want (7, %q, true)", gen, fingerprint, has, "fingerprint-seven")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened := openClockDBAt(t, path, clk)
	t.Cleanup(func() { _ = reopened.Close() })
	gen, fingerprint, has, err = reopened.ConfigState(ctx)
	if err != nil {
		t.Fatalf("ConfigState after reopen: %v", err)
	}
	if gen != 7 || fingerprint != "fingerprint-seven" || !has {
		t.Errorf("reopened ConfigState = (%d, %q, %t), want (7, %q, true)", gen, fingerprint, has, "fingerprint-seven")
	}

	// A second call replaces both values; SetConfigGeneration remains the
	// compatibility writer for the generation alone.
	if err := reopened.SetConfigState(ctx, 8, "fingerprint-eight"); err != nil {
		t.Fatalf("SetConfigState (second): %v", err)
	}
	if gen, fingerprint, has, err = reopened.ConfigState(ctx); err != nil || gen != 8 || fingerprint != "fingerprint-eight" || !has {
		t.Errorf("ConfigState after second write = (%d, %q, %t, %v), want (8, %q, true, nil)", gen, fingerprint, has, err, "fingerprint-eight")
	}
	if err := reopened.SetConfigGeneration(ctx, 9); err != nil {
		t.Fatalf("SetConfigGeneration: %v", err)
	}
	gen, fingerprint, has, err = reopened.ConfigState(ctx)
	if err != nil {
		t.Fatalf("ConfigState after SetConfigGeneration: %v", err)
	}
	if gen != 9 || fingerprint != "fingerprint-eight" || !has {
		t.Errorf("ConfigState = (%d, %q, %t), want (9, %q, true): the fingerprint must be untouched", gen, fingerprint, has, "fingerprint-eight")
	}
}

// TestSetConfigStateFailureWritesNeitherKey asserts the all-or-nothing
// property a reload depends on: a failed write cannot leave a new generation
// paired with the previous fingerprint.
func TestSetConfigStateFailureWritesNeitherKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	db := openClockDBAt(t, path, clock.Real())
	ctx := context.Background()

	if err := db.SetConfigState(ctx, 2, "before"); err != nil {
		t.Fatalf("SetConfigState: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := db.SetConfigState(ctx, 3, "after"); err == nil {
		t.Fatal("SetConfigState on a closed database = nil error, want failure")
	}

	reopened := openClockDBAt(t, path, clock.Real())
	t.Cleanup(func() { _ = reopened.Close() })
	gen, fingerprint, has, err := reopened.ConfigState(ctx)
	if err != nil {
		t.Fatalf("ConfigState after failed write: %v", err)
	}
	if gen != 2 || fingerprint != "before" || !has {
		t.Errorf("ConfigState after failed write = (%d, %q, %t), want (2, %q, true)", gen, fingerprint, has, "before")
	}
}

// TestConfigGenerationBoundary covers the D11.2 boundary: a fresh database has
// none (the upgrade signal), a generation write records both the instant and the
// result insertion watermark, an ordinary state write preserves both, a new
// generation moves both, and the pair is durable across a restart.
func TestConfigGenerationBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	db := openClockDBAt(t, path, clock.Real())
	ctx := context.Background()

	if started, id, ok, err := db.ConfigGenerationBoundary(ctx); err != nil || ok || !started.IsZero() || id != 0 {
		t.Fatalf("fresh ConfigGenerationBoundary = (%s, %d, %t, %v), want (zero, 0, false, nil)", started, id, ok, err)
	}

	started := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	if err := db.SetConfigStateStarted(ctx, 4, "fingerprint-four", started, 12); err != nil {
		t.Fatalf("SetConfigStateStarted: %v", err)
	}
	if gen, fingerprint, has, err := db.ConfigState(ctx); err != nil || gen != 4 || fingerprint != "fingerprint-four" || !has {
		t.Fatalf("ConfigState = (%d, %q, %t, %v), want (4, %q, true, nil)",
			gen, fingerprint, has, err, "fingerprint-four")
	}
	gotStarted, gotID, ok, err := db.ConfigGenerationBoundary(ctx)
	if err != nil || !ok || !gotStarted.Equal(started) || gotID != 12 {
		t.Fatalf("ConfigGenerationBoundary = (%s, %d, %t, %v), want (%s, 12, true, nil)",
			gotStarted, gotID, ok, err, started)
	}

	// Adopting a fingerprint (the upgrade path) is not a generation start: it
	// must not move either half of the boundary.
	if err := db.SetConfigState(ctx, 4, "fingerprint-four-adopted"); err != nil {
		t.Fatalf("SetConfigState: %v", err)
	}
	if gotStarted, gotID, ok, err := db.ConfigGenerationBoundary(ctx); err != nil || !ok ||
		!gotStarted.Equal(started) || gotID != 12 {
		t.Errorf("ConfigGenerationBoundary after SetConfigState = (%s, %d, %t, %v), want (%s, 12, true, nil)",
			gotStarted, gotID, ok, err, started)
	}

	// A bump moves both in the same transaction as the generation.
	bumped := started.Add(time.Hour)
	if err := db.SetConfigStateStarted(ctx, 5, "fingerprint-five", bumped, 0); err != nil {
		t.Fatalf("SetConfigStateStarted (bump): %v", err)
	}
	if gotStarted, gotID, ok, err := db.ConfigGenerationBoundary(ctx); err != nil || !ok ||
		!gotStarted.Equal(bumped) || gotID != 0 {
		t.Errorf("ConfigGenerationBoundary after a bump = (%s, %d, %t, %v), want (%s, 0, true, nil)",
			gotStarted, gotID, ok, err, bumped)
	}
	if gen, fingerprint, has, err := db.ConfigState(ctx); err != nil || gen != 5 || fingerprint != "fingerprint-five" || !has {
		t.Errorf("ConfigState after a bump = (%d, %q, %t, %v), want (5, %q, true, nil)",
			gen, fingerprint, has, err, "fingerprint-five")
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// It is durable across a restart: that is the whole point.
	reopened := openClockDBAt(t, path, clock.Real())
	t.Cleanup(func() { _ = reopened.Close() })
	if gotStarted, gotID, ok, err := reopened.ConfigGenerationBoundary(ctx); err != nil || !ok ||
		!gotStarted.Equal(bumped) || gotID != 0 {
		t.Errorf("ConfigGenerationBoundary after reopen = (%s, %d, %t, %v), want (%s, 0, true, nil)",
			gotStarted, gotID, ok, err, bumped)
	}
}

// TestSetConfigStateStartedFloorsWatermark pins the transaction's own watermark
// read: even a caller that passes 0 (or a value stale by the rows committed
// since it looked) gets a boundary that includes every result committed before
// the write, so those rows cannot later be mistaken for post-boundary evidence.
func TestSetConfigStateStartedFloorsWatermark(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if err := db.RecordCheck(ctx, CheckResult{
			MonitorID: "web",
			At:        time.Date(2026, 11, 17, 10, 0, i, 0, time.UTC),
			Class:     model.ResultOK,
			OK:        true,
		}); err != nil {
			t.Fatalf("RecordCheck: %v", err)
		}
	}
	maxID, err := db.MaxResultID(ctx)
	if err != nil || maxID != 3 {
		t.Fatalf("MaxResultID = (%d, %v), want (3, nil)", maxID, err)
	}

	started := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	if err := db.SetConfigStateStarted(ctx, 1, "fingerprint", started, 0); err != nil {
		t.Fatalf("SetConfigStateStarted: %v", err)
	}
	if _, id, ok, err := db.ConfigGenerationBoundary(ctx); err != nil || !ok || id != maxID {
		t.Errorf("boundary watermark = %d (%t, %v), want the in-transaction max %d", id, ok, err, maxID)
	}
}

// TestConfigGenerationBoundaryNeedsBothHalves pins the upgrade signal: a
// boundary is only usable as a timestamp/watermark pair, so a half-written one
// (a database from before the watermark existed, or an interrupted hand edit)
// reads as absent and boot stamps it once.
func TestConfigGenerationBoundaryNeedsBothHalves(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	started := FormatTime(time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC))
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO metadata (key, value) VALUES (?, ?)`, keyConfigGenerationStartedAt, started)
		return err
	}); err != nil {
		t.Fatalf("seed half boundary: %v", err)
	}
	if got, id, ok, err := db.ConfigGenerationBoundary(ctx); err != nil || ok || !got.IsZero() || id != 0 {
		t.Errorf("half boundary = (%s, %d, %t, %v), want absent", got, id, ok, err)
	}

	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO metadata (key, value) VALUES (?, ?)`, keyConfigGenerationResultID, "not-an-id")
		return err
	}); err != nil {
		t.Fatalf("seed malformed watermark: %v", err)
	}
	if _, _, _, err := db.ConfigGenerationBoundary(ctx); err == nil {
		t.Error("malformed watermark = nil error, want an error")
	}
}

// TestSetConfigStateStartedFailureWritesNothing keeps the all-or-nothing
// property of the boundary write: a failed transaction leaves the previous
// generation, fingerprint, timestamp and watermark intact.
func TestSetConfigStateStartedFailureWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	db := openClockDBAt(t, path, clock.Real())
	ctx := context.Background()

	started := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	if err := db.SetConfigStateStarted(ctx, 2, "before", started, 7); err != nil {
		t.Fatalf("SetConfigStateStarted: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := db.SetConfigStateStarted(ctx, 3, "after", started.Add(time.Hour), 9); err == nil {
		t.Fatal("SetConfigStateStarted on a closed database = nil error, want failure")
	}

	reopened := openClockDBAt(t, path, clock.Real())
	t.Cleanup(func() { _ = reopened.Close() })
	if gen, fingerprint, has, err := reopened.ConfigState(ctx); err != nil || gen != 2 || fingerprint != "before" || !has {
		t.Errorf("ConfigState after failed write = (%d, %q, %t, %v), want (2, %q, true, nil)",
			gen, fingerprint, has, err, "before")
	}
	if got, id, ok, err := reopened.ConfigGenerationBoundary(ctx); err != nil || !ok || !got.Equal(started) || id != 7 {
		t.Errorf("ConfigGenerationBoundary after failed write = (%s, %d, %t, %v), want (%s, 7, true, nil)",
			got, id, ok, err, started)
	}
}
