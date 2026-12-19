package store

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// rebuildBase is the origin of the realistic transition history below.
var rebuildBase = time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)

// seedRebuildHistory writes a realistic, interleaved history for two monitors
// and two groups through ApplyTransition, so the interval table is built by the
// same code path the engine uses (D-RBI, §8.1). The interleaving means a
// resource's transitions are not contiguous in ID order.
func seedRebuildHistory(t *testing.T, db *DB) {
	t.Helper()

	events := []struct {
		offset time.Duration
		kind   model.ResourceKind
		id     string
		from   model.State
		to     model.State
		gen    int64
	}{
		{0, model.KindMonitor, "api", "", model.StateUp, 1},
		{0, model.KindGroup, "core", "", model.StateUp, 1},
		{0, model.KindGroup, "edge", "", model.StateUnknown, 1},
		{time.Minute, model.KindMonitor, "web", "", model.StateUp, 1},
		{2 * time.Minute, model.KindGroup, "core", model.StateUp, model.StateDegraded, 1},
		{3 * time.Minute, model.KindGroup, "edge", model.StateUnknown, model.StateDown, 2},
		{5 * time.Minute, model.KindMonitor, "api", model.StateUp, model.StateDown, 2},
		{7 * time.Minute, model.KindGroup, "core", model.StateDegraded, model.StateUp, 2},
		{8 * time.Minute, model.KindGroup, "edge", model.StateDown, model.StateUnknown, 2},
		{10 * time.Minute, model.KindMonitor, "api", model.StateDown, model.StateUp, 2},
		{12 * time.Minute, model.KindGroup, "edge", model.StateUnknown, model.StateUp, 3},
		{15 * time.Minute, model.KindMonitor, "api", model.StateUp, model.StateDown, 3},
	}
	for _, e := range events {
		apply(t, db, e.kind, e.id, e.from, e.to, rebuildBase.Add(e.offset), e.gen)
	}
}

// intervalRows renders every interval row as a comparable string. The row id is
// deliberately excluded: it is not part of the reconstructed state, and a
// rebuild is free to renumber it.
func intervalRows(t *testing.T, db *DB) []string {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(), `
		SELECT resource_kind AS k, resource_id AS r, state AS s,
		       start_at AS st, COALESCE(end_at, '') AS en, config_generation AS g
		  FROM state_intervals
		 ORDER BY k, r, st, en, s, g`)
	if err != nil {
		t.Fatalf("query state_intervals: %v", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var k, r, s, st, en string
		var g int64
		if err := rows.Scan(&k, &r, &s, &st, &en, &g); err != nil {
			t.Fatalf("scan state_intervals: %v", err)
		}
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%s|%d", k, r, s, st, en, g))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate state_intervals: %v", err)
	}
	return out
}

// TestRebuildIntervalsMatchesTransitionLog is the equivalence contract of
// D-RBI: the rebuilt interval rows are byte-for-byte the ones ApplyTransition
// wrote, including the boundary times, the states and the generations; a second
// rebuild changes nothing; rebuilding from empty reproduces them again; and a
// resource with no transitions ends with no interval.
func TestRebuildIntervalsMatchesTransitionLog(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	seedRebuildHistory(t, db)

	before := intervalRows(t, db)
	if len(before) != 12 {
		t.Fatalf("seeded interval rows = %d, want 12 (one per transition)", len(before))
	}

	rep, err := db.RebuildIntervals(ctx)
	if err != nil {
		t.Fatalf("RebuildIntervals: %v", err)
	}
	if rep.Resources != 4 || rep.Intervals != 12 {
		t.Errorf("report = %+v, want {Resources:4 Intervals:12}", rep)
	}
	if after := intervalRows(t, db); !reflect.DeepEqual(after, before) {
		t.Errorf("rebuilt rows differ from the transition-derived rows\n before: %v\n after:  %v", before, after)
	}

	// Idempotent: a second rebuild produces the same rows and the same report.
	rep, err = db.RebuildIntervals(ctx)
	if err != nil {
		t.Fatalf("second RebuildIntervals: %v", err)
	}
	if rep.Resources != 4 || rep.Intervals != 12 {
		t.Errorf("second report = %+v, want {Resources:4 Intervals:12}", rep)
	}
	if after := intervalRows(t, db); !reflect.DeepEqual(after, before) {
		t.Errorf("second rebuild changed rows\n before: %v\n after:  %v", before, after)
	}

	// A resource with a single transition has exactly one open interval, in the
	// transition's state at the transition's time and generation.
	web := intervals(t, db, model.KindMonitor, "web")
	if len(web) != 1 {
		t.Fatalf("web intervals = %d, want 1", len(web))
	}
	if web[0].State != model.StateUp || !web[0].EndAt.IsZero() ||
		!web[0].StartAt.Equal(rebuildBase.Add(time.Minute)) || web[0].ConfigGeneration != 1 {
		t.Errorf("web interval = %+v, want one open UP interval at +1m, gen 1", web[0])
	}

	// Rebuilding from an empty interval table reconstructs the same rows.
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM state_intervals`)
		return err
	}); err != nil {
		t.Fatalf("delete intervals: %v", err)
	}
	if n := countRows(t, db, "state_intervals"); n != 0 {
		t.Fatalf("interval rows after delete = %d, want 0", n)
	}
	rep, err = db.RebuildIntervals(ctx)
	if err != nil {
		t.Fatalf("RebuildIntervals after delete: %v", err)
	}
	if rep.Resources != 4 || rep.Intervals != 12 {
		t.Errorf("report after delete = %+v, want {Resources:4 Intervals:12}", rep)
	}
	if after := intervalRows(t, db); !reflect.DeepEqual(after, before) {
		t.Errorf("rebuild after delete differs\n before: %v\n after:  %v", before, after)
	}

	// A resource with no transitions keeps no interval: an interval row whose
	// opening transition is gone is unreconstructable and must not survive.
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO state_intervals
				(resource_kind, resource_id, state, start_at, end_at, config_generation)
			 VALUES ('monitor', 'ghost', 'UP', ?, NULL, 1)`,
			FormatTime(rebuildBase))
		return err
	}); err != nil {
		t.Fatalf("insert orphan interval: %v", err)
	}
	rep, err = db.RebuildIntervals(ctx)
	if err != nil {
		t.Fatalf("RebuildIntervals with orphan: %v", err)
	}
	if rep.Resources != 5 {
		t.Errorf("report with orphan = %+v, want Resources:5", rep)
	}
	if n := scalarCount(t, db,
		`SELECT count(*) FROM state_intervals WHERE resource_id = 'ghost'`); n != 0 {
		t.Errorf("orphan interval rows = %d, want 0: a resource with no transitions keeps no interval", n)
	}
	if after := intervalRows(t, db); !reflect.DeepEqual(after, before) {
		t.Errorf("orphan cleanup changed the real rows\n before: %v\n after:  %v", before, after)
	}
}

// TestRebuildIntervalsResumesAfterFailure covers the recovery half of D-RBI: a
// failure in the middle of the rebuild leaves each completed resource rebuilt
// and the failed one untouched (its transaction rolled back), and a second run
// after the cause is removed converges on the pre-failure rows.
func TestRebuildIntervalsResumesAfterFailure(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	seedRebuildHistory(t, db)
	before := intervalRows(t, db)

	// group/edge is the second target in (kind, id) order, so group/core is
	// rebuilt and committed before the failure.
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`CREATE TRIGGER fail_edge BEFORE INSERT ON state_intervals
			 WHEN NEW.resource_id = 'edge'
			 BEGIN SELECT RAISE(ABORT, 'injected rebuild failure'); END`)
		return err
	}); err != nil {
		t.Fatalf("install failure trigger: %v", err)
	}

	rep, err := db.RebuildIntervals(ctx)
	if err == nil {
		t.Fatal("RebuildIntervals succeeded while every edge insert was forced to fail")
	}
	if !strings.Contains(err.Error(), "injected rebuild failure") {
		t.Fatalf("RebuildIntervals failed for the wrong reason: %v", err)
	}
	if rep.Resources != 1 {
		t.Errorf("partial report = %+v, want Resources:1 (only group/core committed)", rep)
	}
	// The failed resource's delete rolled back with its inserts: the table is
	// still complete, and the committed resource was rebuilt identically.
	if after := intervalRows(t, db); !reflect.DeepEqual(after, before) {
		t.Errorf("interrupted rebuild left a different interval table\n before: %v\n after:  %v", before, after)
	}

	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DROP TRIGGER fail_edge`)
		return err
	}); err != nil {
		t.Fatalf("drop failure trigger: %v", err)
	}

	rep, err = db.RebuildIntervals(ctx)
	if err != nil {
		t.Fatalf("RebuildIntervals after recovery: %v", err)
	}
	if rep.Resources != 4 || rep.Intervals != 12 {
		t.Errorf("recovery report = %+v, want {Resources:4 Intervals:12}", rep)
	}
	if after := intervalRows(t, db); !reflect.DeepEqual(after, before) {
		t.Errorf("recovery run differs\n before: %v\n after:  %v", before, after)
	}
}

// TestRebuildIntervalsChunksLongHistory exercises the chunked replay: a history
// longer than several chunks must produce the same intervals as one pass, with
// the boundary between chunk N and chunk N+1 closed at the right time.
func TestRebuildIntervalsChunksLongHistory(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	const n = 2500 // > 2 chunks, so a chunk boundary falls mid-history
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx,
			`INSERT INTO transitions
				(resource_kind, resource_id, from_state, to_state, at, config_generation, cause)
			 VALUES ('monitor', 'bulk', NULL, ?, ?, ?, 'check')`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := 0; i < n; i++ {
			state := string(model.StateUp)
			if i%2 == 1 {
				state = string(model.StateDown)
			}
			if _, err := stmt.ExecContext(ctx, state,
				FormatTime(rebuildBase.Add(time.Duration(i)*time.Second)),
				int64(i/1000)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed transitions: %v", err)
	}

	rep, err := db.RebuildIntervals(ctx)
	if err != nil {
		t.Fatalf("RebuildIntervals: %v", err)
	}
	if rep.Resources != 1 || rep.Intervals != n {
		t.Errorf("report = %+v, want {Resources:1 Intervals:%d}", rep, n)
	}

	if got := countRows(t, db, "state_intervals"); got != n {
		t.Fatalf("interval rows = %d, want %d", got, n)
	}
	if got := scalarCount(t, db,
		`SELECT count(*) FROM state_intervals WHERE end_at IS NULL`); got != 1 {
		t.Errorf("open intervals = %d, want 1", got)
	}
	// The first interval closes where the second transition begins; the last
	// interval is open at the last transition's time and state.
	if got := scalarCount(t, db,
		`SELECT count(*) FROM state_intervals
		  WHERE start_at = ? AND end_at = ? AND state = 'UP' AND config_generation = 0`,
		FormatTime(rebuildBase), FormatTime(rebuildBase.Add(time.Second))); got != 1 {
		t.Errorf("first interval rows = %d, want 1", got)
	}
	last := rebuildBase.Add(time.Duration(n-1) * time.Second)
	if got := scalarCount(t, db,
		`SELECT count(*) FROM state_intervals
		  WHERE start_at = ? AND end_at IS NULL AND state = 'DOWN' AND config_generation = 2`,
		FormatTime(last)); got != 1 {
		t.Errorf("open interval at the last transition = %d, want 1", got)
	}
}
