package store

// Independent Phase 4 store verification (§8.4, §9.1, §9.3). It exercises the
// real SQLite database: migration 2, incident/job atomicity, and the durable
// payload's incident id. It is additive and edits nothing.

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

var pvStoreBase = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

// 7a. A fresh database applies migration 2 after migration 1; reopening it is a
// no-op (no re-application, timestamp preserved).
func TestPVMigration2FreshAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")
	pinned := pvStoreBase

	db := openClockDBAt(t, path, clock.NewFake(pinned))
	if v, err := db.SchemaVersion(ctx); err != nil || v != len(schemaMigrations) {
		t.Fatalf("SchemaVersion = %d (%v), want %d", v, err, len(schemaMigrations))
	}
	if n := countRows(t, db, "schema_migrations"); n != len(schemaMigrations) {
		t.Fatalf("schema_migrations rows = %d, want %d", n, len(schemaMigrations))
	}
	appliedBefore := migrationAppliedAt(t, db)
	if appliedBefore != FormatTime(pinned) {
		t.Errorf("migration 2 applied_at = %q, want injected clock %q", appliedBefore, FormatTime(pinned))
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen much later: nothing may be re-applied.
	db = openClockDBAt(t, path, clock.NewFake(pinned.Add(48*time.Hour)))
	if v, err := db.SchemaVersion(ctx); err != nil || v != len(schemaMigrations) {
		t.Fatalf("SchemaVersion after reopen = %d (%v), want %d", v, err, len(schemaMigrations))
	}
	if n := countRows(t, db, "schema_migrations"); n != len(schemaMigrations) {
		t.Errorf("schema_migrations rows after reopen = %d, want %d", n, len(schemaMigrations))
	}
	if again := migrationAppliedAt(t, db); again != appliedBefore {
		t.Errorf("migration 2 applied_at changed on reopen: %q -> %q", appliedBefore, again)
	}
}

// 7b. The incident row and its jobs are one transaction: forcing the job INSERT
// to fail leaves no incident behind.
func TestPVOpenIncidentAtomicOnJobFailure(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`CREATE TRIGGER pv_force_job_failure BEFORE INSERT ON notification_jobs
			 BEGIN SELECT RAISE(ABORT, 'pv forced failure'); END`)
		return err
	}); err != nil {
		t.Fatalf("install failure trigger: %v", err)
	}

	_, err := db.OpenIncident(ctx, Incident{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		OpenedAt:     pvStoreBase,
	}, []NotificationJob{{Destination: "hooks", Event: "opened"}})
	if err == nil {
		t.Fatal("OpenIncident succeeded while the job INSERT was forced to fail")
	}
	if !strings.Contains(err.Error(), "pv forced failure") {
		t.Fatalf("OpenIncident failed for the wrong reason: %v", err)
	}
	if n := countRows(t, db, "incidents"); n != 0 {
		t.Errorf("incidents rows = %d, want 0 (partial commit leaked)", n)
	}
	if n := countRows(t, db, "notification_jobs"); n != 0 {
		t.Errorf("notification_jobs rows = %d, want 0", n)
	}
}

// 7c. A persisted `opened` job payload carries the real incident id, even though
// the lifecycle built it before the id existed.
func TestPVOpenedPayloadCarriesRealIncidentID(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	// The lifecycle encodes an opened payload with incident_id 0.
	payload := `{"event":"opened","incident_id":0,"resource":{"id":"api","kind":"monitor","name":"api"},` +
		`"previous_state":"UP","new_state":"DOWN","at":"2026-10-19T12:00:00Z",` +
		`"result_class":"unreachable","class":"target_unreachable","diagnostic":"refused",` +
		`"probe":{"id":"probe-1","name":"probe-1"}}`

	id, err := db.OpenIncident(ctx, Incident{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		OpenedAt:     pvStoreBase,
		ResultClass:  model.ResultUnreachable,
	}, []NotificationJob{{Destination: "hooks", Event: "opened", Payload: payload}})
	if err != nil {
		t.Fatalf("OpenIncident: %v", err)
	}

	var stored string
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT payload FROM notification_jobs WHERE incident_id = ?`, id).Scan(&stored); err != nil {
		t.Fatalf("read stored payload: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(stored), &obj); err != nil {
		t.Fatalf("stored payload is not JSON: %v (%s)", err, stored)
	}
	gotID, ok := obj["incident_id"].(float64)
	if !ok {
		t.Fatalf("stored payload has no numeric incident_id: %s", stored)
	}
	if int64(gotID) != id {
		t.Errorf("payload incident_id = %d, want the job's incident id %d", int64(gotID), id)
	}
}
