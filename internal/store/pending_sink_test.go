package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// TestApplyTransitionWithSinkWorkRoundTrip covers finding 1's store contract: the
// transition, its interval rows and one pending-sink row commit together, and the
// pending row carries every field the sink call needs. ApplyTransition writes no
// pending row.
func TestApplyTransitionWithSinkWorkRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTempDB(t)
	at := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	id, err := db.ApplyTransitionWithSinkWork(ctx, model.Transition{
		ResourceKind:     model.KindMonitor,
		ResourceID:       "web",
		FromState:        model.StateUp,
		ToState:          model.StateDown,
		At:               at,
		ConfigGeneration: 7,
		Cause:            model.CauseCheck,
	}, SinkWork{ResultClass: model.ResultTimeout, Diagnostic: "check timed out"})
	if err != nil {
		t.Fatalf("ApplyTransitionWithSinkWork: %v", err)
	}

	pending, err := db.PendingSinkTransitions(ctx)
	if err != nil {
		t.Fatalf("PendingSinkTransitions: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending = %+v, want exactly one entry", pending)
	}
	got := pending[0]
	if got.ID != id {
		t.Errorf("pending id = %d, want %d", got.ID, id)
	}
	if got.Missing {
		t.Errorf("pending entry is marked missing for a live transition")
	}
	want := model.Transition{
		ID:               id,
		ResourceKind:     model.KindMonitor,
		ResourceID:       "web",
		FromState:        model.StateUp,
		ToState:          model.StateDown,
		At:               at,
		ConfigGeneration: 7,
		Cause:            model.CauseCheck,
	}
	if got.Transition != want {
		t.Errorf("pending transition = %+v, want %+v", got.Transition, want)
	}
	if got.ResultClass != model.ResultTimeout || got.Diagnostic != "check timed out" {
		t.Errorf("pending context = %q/%q, want timeout/check timed out", got.ResultClass, got.Diagnostic)
	}

	// The plain writer does not queue sink work.
	if _, err := db.ApplyTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		ToState:      model.StateUp,
		At:           at,
		Cause:        model.CauseCheck,
	}); err != nil {
		t.Fatalf("ApplyTransition: %v", err)
	}
	after, err := db.PendingSinkTransitions(ctx)
	if err != nil {
		t.Fatalf("PendingSinkTransitions after ApplyTransition: %v", err)
	}
	if len(after) != 1 || after[0].ID != id {
		t.Errorf("pending after ApplyTransition = %+v, want only the first entry", after)
	}
}

// TestPendingSinkTransitionsLowestFirst covers the order the incident manager's
// per-resource id-order assumption depends on.
func TestPendingSinkTransitionsLowestFirst(t *testing.T) {
	ctx := context.Background()
	db := openTempDB(t)
	at := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	var ids []int64
	for _, resource := range []string{"web", "api", "web"} {
		id, err := db.ApplyTransitionWithSinkWork(ctx, model.Transition{
			ResourceKind: model.KindMonitor,
			ResourceID:   resource,
			ToState:      model.StateDown,
			At:           at,
			Cause:        model.CauseCheck,
		}, SinkWork{ResultClass: model.ResultUnreachable})
		if err != nil {
			t.Fatalf("ApplyTransitionWithSinkWork(%s): %v", resource, err)
		}
		ids = append(ids, id)
	}

	pending, err := db.PendingSinkTransitions(ctx)
	if err != nil {
		t.Fatalf("PendingSinkTransitions: %v", err)
	}
	var got []int64
	for _, p := range pending {
		got = append(got, p.ID)
	}
	if !slices.Equal(got, ids) {
		t.Errorf("pending order = %v, want %v (lowest id first)", got, ids)
	}
}

// TestPendingSinkTransitionWithMissingTransition covers the retention edge: the
// pending row survives, the transition is absent, and the entry says so.
func TestPendingSinkTransitionWithMissingTransition(t *testing.T) {
	ctx := context.Background()
	db := openTempDB(t)
	at := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	id, err := db.ApplyTransitionWithSinkWork(ctx, model.Transition{
		ResourceKind: model.KindMonitor,
		ResourceID:   "web",
		ToState:      model.StateUp,
		At:           at,
		Cause:        model.CauseCheck,
	}, SinkWork{})
	if err != nil {
		t.Fatalf("ApplyTransitionWithSinkWork: %v", err)
	}
	// Simulate retention pruning the transition while its delivery is pending.
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM transitions WHERE id = ?`, id)
		return err
	}); err != nil {
		t.Fatalf("delete transition: %v", err)
	}

	pending, err := db.PendingSinkTransitions(ctx)
	if err != nil {
		t.Fatalf("PendingSinkTransitions: %v", err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending = %+v, want one orphan entry", pending)
	}
	got := pending[0]
	if !got.Missing {
		t.Errorf("pending entry = %+v, want Missing for a pruned transition", got)
	}
	if got.ID != id || got.Transition.ResourceID != "web" {
		t.Errorf("orphan entry = %+v, want id %d and resource web", got, id)
	}
}

// TestCompleteSinkTransitionIsIdempotent covers the retry path: deleting a row
// that is already gone is the goal, not an error.
func TestCompleteSinkTransitionIsIdempotent(t *testing.T) {
	ctx := context.Background()
	db := openTempDB(t)

	id, err := db.ApplyTransitionWithSinkWork(ctx, model.Transition{
		ResourceKind: model.KindMonitor,
		ResourceID:   "web",
		ToState:      model.StateUp,
		At:           time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC),
		Cause:        model.CauseCheck,
	}, SinkWork{})
	if err != nil {
		t.Fatalf("ApplyTransitionWithSinkWork: %v", err)
	}

	if err := db.CompleteSinkTransition(ctx, id); err != nil {
		t.Fatalf("first CompleteSinkTransition: %v", err)
	}
	if err := db.CompleteSinkTransition(ctx, id); err != nil {
		t.Errorf("second CompleteSinkTransition = %v, want no error for a missing row", err)
	}
	if pending, err := db.PendingSinkTransitions(ctx); err != nil || len(pending) != 0 {
		t.Errorf("pending after delete = (%+v, %v), want empty", pending, err)
	}
}

// TestMigration11DurableSinkWork covers finding 1's migration on a new database
// and on a database upgraded from version 10.
func TestMigration11DurableSinkWork(t *testing.T) {
	ctx := context.Background()

	t.Run("new database", func(t *testing.T) {
		db := openTempDB(t)
		if got := countRows(t, db, "schema_migrations"); got != len(schemaMigrations) {
			t.Errorf("schema_migrations rows = %d, want %d", got, len(schemaMigrations))
		}
		cols := columns(t, db, "pending_sink_transitions")
		want := []string{"transition_id", "resource_kind", "resource_id", "result_class", "diagnostic"}
		if !slices.Equal(cols, want) {
			t.Errorf("pending_sink_transitions columns = %v, want %v", cols, want)
		}
	})

	t.Run("upgraded from version 10", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "risu.db")
		openV10 := func() (*DB, error) {
			all := schemaMigrations
			schemaMigrations = all[:10]
			defer func() { schemaMigrations = all }()
			return Open(path)
		}
		old, err := openV10()
		if err != nil {
			t.Fatalf("Open v10: %v", err)
		}
		if tables := schemaNames(t, old, "table"); tables["pending_sink_transitions"] {
			t.Errorf("v10 database already has pending_sink_transitions: %v", keys(tables))
		}
		if err := old.Close(); err != nil {
			t.Fatalf("Close v10: %v", err)
		}

		db, err := Open(path)
		if err != nil {
			t.Fatalf("upgrade to v11: %v", err)
		}
		defer db.Close()
		if version, err := db.SchemaVersion(ctx); err != nil || version != len(schemaMigrations) {
			t.Fatalf("SchemaVersion = %d (%v), want %d", version, err, len(schemaMigrations))
		}
		cols := columns(t, db, "pending_sink_transitions")
		want := []string{"transition_id", "resource_kind", "resource_id", "result_class", "diagnostic"}
		if !slices.Equal(cols, want) {
			t.Errorf("pending_sink_transitions columns after upgrade = %v, want %v", cols, want)
		}
	})
}
