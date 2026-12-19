package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// rollupBase is the fixed origin of every rollup test. No clock is consulted by
// the rollup APIs (D23), so the timestamps below are exactly the stored ones.
var rollupBase = time.Date(2026, 10, 20, 6, 0, 0, 0, time.UTC)

func hourAt(i int) time.Time { return rollupBase.Add(time.Duration(i) * time.Hour) }

// 1. Round trip: every column comes back unchanged, for the resource and kind
// that were asked about and no other (§8.2, D-RUP).
func TestRollupRoundTrip(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	rows := []Rollup{
		{
			ResourceKind:       model.KindMonitor,
			ResourceID:         "api",
			BucketStart:        hourAt(0),
			BucketSeconds:      3600,
			UpSeconds:          3000,
			DownSeconds:        500,
			UnknownSeconds:     100,
			MaxGapSeconds:      30,
			Observations:       120,
			FirstObservationAt: hourAt(0).Add(time.Minute),
			LastObservationAt:  hourAt(0).Add(30 * time.Minute),
		},
		{
			ResourceKind:       model.KindMonitor,
			ResourceID:         "api",
			BucketStart:        hourAt(1),
			BucketSeconds:      3600,
			UpSeconds:          3600,
			MaxGapSeconds:      3600,
			Observations:       1,
			FirstObservationAt: hourAt(1).Add(5 * time.Minute),
			LastObservationAt:  hourAt(1).Add(5 * time.Minute),
		},
		{
			ResourceKind:   model.KindGroup,
			ResourceID:     "core",
			BucketStart:    hourAt(0),
			BucketSeconds:  3600,
			UpSeconds:      600,
			DownSeconds:    1800,
			UnknownSeconds: 1200,
			MaxGapSeconds:  60,
			Observations:   60,
		},
	}
	if err := db.WriteRollups(ctx, rows); err != nil {
		t.Fatalf("WriteRollups: %v", err)
	}

	got, err := db.Rollups(ctx, model.KindMonitor, "api", hourAt(0), hourAt(2), 10)
	if err != nil {
		t.Fatalf("Rollups: %v", err)
	}
	want := rows[:2]
	if len(got) != len(want) {
		t.Fatalf("Rollups returned %d rows, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if !got[i].BucketStart.Equal(want[i].BucketStart) {
			t.Errorf("row %d BucketStart = %s, want %s", i, got[i].BucketStart, want[i].BucketStart)
		}
		if !got[i].FirstObservationAt.Equal(want[i].FirstObservationAt) {
			t.Errorf("row %d FirstObservationAt = %s, want %s",
				i, got[i].FirstObservationAt, want[i].FirstObservationAt)
		}
		if !got[i].LastObservationAt.Equal(want[i].LastObservationAt) {
			t.Errorf("row %d LastObservationAt = %s, want %s",
				i, got[i].LastObservationAt, want[i].LastObservationAt)
		}
		// Equal instants compare unevenly via ==; compare the parsed values as
		// the same time.Time values.
		got[i].BucketStart = want[i].BucketStart
		got[i].FirstObservationAt = want[i].FirstObservationAt
		got[i].LastObservationAt = want[i].LastObservationAt
		if got[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// The group's identical bucket_start does not leak into the monitor read and
	// vice versa: the kind is part of the lookup.
	groups, err := db.Rollups(ctx, model.KindGroup, "core", hourAt(0), hourAt(2), 10)
	if err != nil {
		t.Fatalf("Rollups(group core): %v", err)
	}
	if len(groups) != 1 || groups[0].ResourceKind != model.KindGroup {
		t.Fatalf("group rollups = %+v, want one group row", groups)
	}
	missing, err := db.Rollups(ctx, model.KindMonitor, "core", hourAt(0), hourAt(2), 10)
	if err != nil {
		t.Fatalf("Rollups(monitor core): %v", err)
	}
	if len(missing) != 0 {
		t.Errorf("monitor core rollups = %+v, want none", missing)
	}
}

// 2. Upsert idempotence: the same rows written twice are one row per identity,
// and a later write of an existing bucket replaces its values (D-RUP).
func TestRollupUpsertIsIdempotent(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	row := Rollup{
		ResourceKind:       model.KindMonitor,
		ResourceID:         "api",
		BucketStart:        hourAt(0),
		BucketSeconds:      3600,
		UpSeconds:          1800,
		DownSeconds:        1800,
		MaxGapSeconds:      30,
		Observations:       60,
		FirstObservationAt: hourAt(0).Add(time.Minute),
		LastObservationAt:  hourAt(0).Add(59 * time.Minute),
	}
	if err := db.WriteRollups(ctx, []Rollup{row}); err != nil {
		t.Fatalf("first WriteRollups: %v", err)
	}
	if err := db.WriteRollups(ctx, []Rollup{row}); err != nil {
		t.Fatalf("second WriteRollups: %v", err)
	}
	if n := countRows(t, db, "rollups"); n != 1 {
		t.Fatalf("rollups rows after rewriting the same bucket = %d, want 1", n)
	}

	// A re-roll of the same bucket (a catch-up rerun) overwrites, never duplicates.
	row.UpSeconds = 3000
	row.DownSeconds = 0
	row.UnknownSeconds = 600
	row.Observations = 120
	row.LastObservationAt = hourAt(0).Add(59*time.Minute + 30*time.Second)
	if err := db.WriteRollups(ctx, []Rollup{row}); err != nil {
		t.Fatalf("rewrite WriteRollups: %v", err)
	}
	if n := countRows(t, db, "rollups"); n != 1 {
		t.Fatalf("rollups rows after changed rewrite = %d, want 1", n)
	}
	got, err := db.Rollups(ctx, model.KindMonitor, "api", hourAt(0), hourAt(1), 10)
	if err != nil {
		t.Fatalf("Rollups: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Rollups returned %d rows, want 1", len(got))
	}
	if got[0].UpSeconds != 3000 || got[0].DownSeconds != 0 ||
		got[0].UnknownSeconds != 600 || got[0].Observations != 120 {
		t.Errorf("rewritten row = %+v, want up 3000 down 0 unknown 600 observations 120", got[0])
	}
	if !got[0].LastObservationAt.Equal(row.LastObservationAt) {
		t.Errorf("rewritten LastObservationAt = %s, want %s",
			got[0].LastObservationAt, row.LastObservationAt)
	}
}

// The upsert writes NULL for a row without boundary times, so a re-roll of a
// bucket whose source instants aged out replaces stale edges with absence
// instead of keeping them (finding 6).
func TestRollupUpsertClearsBoundaryTimes(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	row := Rollup{
		ResourceKind:       model.KindMonitor,
		ResourceID:         "api",
		BucketStart:        hourAt(0),
		BucketSeconds:      3600,
		UpSeconds:          3600,
		MaxGapSeconds:      30,
		Observations:       2,
		FirstObservationAt: hourAt(0).Add(time.Minute),
		LastObservationAt:  hourAt(0).Add(2 * time.Minute),
	}
	if err := db.WriteRollups(ctx, []Rollup{row}); err != nil {
		t.Fatalf("write row with boundaries: %v", err)
	}

	row.FirstObservationAt = time.Time{}
	row.LastObservationAt = time.Time{}
	if err := db.WriteRollups(ctx, []Rollup{row}); err != nil {
		t.Fatalf("rewrite row without boundaries: %v", err)
	}
	got, err := db.Rollups(ctx, model.KindMonitor, "api", hourAt(0), hourAt(1), 10)
	if err != nil {
		t.Fatalf("Rollups: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Rollups returned %d rows, want 1", len(got))
	}
	if !got[0].FirstObservationAt.IsZero() || !got[0].LastObservationAt.IsZero() {
		t.Errorf("boundary times = %s..%s, want zero after rewrite",
			got[0].FirstObservationAt, got[0].LastObservationAt)
	}
}

// 3. Chunking: more rows than one transaction carries are all committed, and a
// rerun adds no duplicates (D-RUP).
func TestRollupWriteChunks(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	rows := make([]Rollup, 0, rollupWriteChunk+1)
	for i := 0; i < rollupWriteChunk+1; i++ {
		rows = append(rows, Rollup{
			ResourceKind:  model.KindMonitor,
			ResourceID:    "api",
			BucketStart:   hourAt(i),
			BucketSeconds: 3600,
			UpSeconds:     3600,
			MaxGapSeconds: 3600,
		})
	}
	if err := db.WriteRollups(ctx, rows); err != nil {
		t.Fatalf("WriteRollups(%d rows): %v", len(rows), err)
	}
	if n := countRows(t, db, "rollups"); n != len(rows) {
		t.Fatalf("rollups rows = %d, want %d", n, len(rows))
	}
	if err := db.WriteRollups(ctx, rows); err != nil {
		t.Fatalf("rerun WriteRollups: %v", err)
	}
	if n := countRows(t, db, "rollups"); n != len(rows) {
		t.Errorf("rollups rows after rerun = %d, want %d", n, len(rows))
	}
}

// 4. Bounded read: the window is half-open, the order is oldest first, and the
// limit caps the result without loading more (§8.4).
func TestRollupReadIsBounded(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	rows := make([]Rollup, 0, 5)
	for i := 0; i < 5; i++ {
		rows = append(rows, Rollup{
			ResourceKind:  model.KindMonitor,
			ResourceID:    "api",
			BucketStart:   hourAt(i),
			BucketSeconds: 3600,
			UpSeconds:     int64(i),
			MaxGapSeconds: 3600,
		})
	}
	if err := db.WriteRollups(ctx, rows); err != nil {
		t.Fatalf("WriteRollups: %v", err)
	}

	got, err := db.Rollups(ctx, model.KindMonitor, "api", hourAt(1), hourAt(4), 10)
	if err != nil {
		t.Fatalf("Rollups: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("Rollups [1h,4h) returned %d rows, want 3: %+v", len(got), got)
	}
	for i, r := range got {
		if want := hourAt(1 + i); !r.BucketStart.Equal(want) {
			t.Errorf("row %d BucketStart = %s, want %s", i, r.BucketStart, want)
		}
	}

	capped, err := db.Rollups(ctx, model.KindMonitor, "api", hourAt(0), hourAt(5), 2)
	if err != nil {
		t.Fatalf("Rollups(limit 2): %v", err)
	}
	if len(capped) != 2 || !capped[0].BucketStart.Equal(hourAt(0)) || !capped[1].BucketStart.Equal(hourAt(1)) {
		t.Errorf("Rollups(limit 2) = %+v, want the two oldest buckets", capped)
	}

	none, err := db.Rollups(ctx, model.KindMonitor, "api", hourAt(0), hourAt(5), 0)
	if err != nil {
		t.Fatalf("Rollups(limit 0): %v", err)
	}
	if len(none) != 0 {
		t.Errorf("Rollups(limit 0) returned %d rows, want none", len(none))
	}
}

// The empty window allocates a page, not the fetch limit: Rollups used to
// preallocate `limit` (2,001 rows for the hourly route), which is a memory
// surface for a window that holds nothing (§8.4).
func TestRollupReadAllocatesForRowsNotForLimit(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	// Rows outside the window, so the warm tier is not empty but the answer is.
	for i := 0; i < 4; i++ {
		if err := db.WriteRollups(ctx, []Rollup{{
			ResourceKind:  model.KindMonitor,
			ResourceID:    "api",
			BucketStart:   hourAt(i),
			BucketSeconds: 3600,
			UpSeconds:     3600,
			MaxGapSeconds: 3600,
		}}); err != nil {
			t.Fatalf("WriteRollups: %v", err)
		}
	}

	got, err := db.Rollups(ctx, model.KindMonitor, "api", hourAt(10), hourAt(11), 2001)
	if err != nil {
		t.Fatalf("Rollups(empty window): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("Rollups(empty window) = %d rows, want 0", len(got))
	}
	// historyPageHint is 32; 64 leaves room for a doubled page and never admits
	// a capacity derived from the fetch limit.
	if capacity := cap(got); capacity > 64 {
		t.Errorf("Rollups(empty window) cap = %d, want <= 64: capacity must not be derived from the fetch limit", capacity)
	}
}

// A database written before migration 12 keeps its rollup rows: the new columns
// are nullable, are not backfilled, and read as "no boundary times" while the
// aggregate columns stay valid (finding 6).
func TestRollupObservationBoundariesAfterV12Migration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")

	saved := schemaMigrations
	defer func() { schemaMigrations = saved }()
	var upToV11 []migration
	for _, m := range saved {
		if m.version <= 11 {
			upToV11 = append(upToV11, m)
		}
	}
	schemaMigrations = upToV11

	old, err := Open(path)
	if err != nil {
		t.Fatalf("open v11 database: %v", err)
	}
	if v, err := old.SchemaVersion(ctx); err != nil || v != 11 {
		t.Fatalf("v11 SchemaVersion = %d (%v), want 11", v, err)
	}
	if err := old.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO rollups
				(resource_id, resource_kind, bucket_start, bucket_seconds,
				 up_seconds, down_seconds, unknown_seconds, max_gap_seconds,
				 observations)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			"api", string(model.KindMonitor), FormatTime(hourAt(0)), 3600,
			3600, 0, 0, 30, 2)
		return err
	}); err != nil {
		t.Fatalf("insert v11 rollup: %v", err)
	}
	if err := old.Close(); err != nil {
		t.Fatalf("close v11 database: %v", err)
	}

	schemaMigrations = saved
	db, err := Open(path)
	if err != nil {
		t.Fatalf("upgrade to v12: %v", err)
	}
	defer db.Close()

	got, err := db.Rollups(ctx, model.KindMonitor, "api", hourAt(0), hourAt(1), 10)
	if err != nil {
		t.Fatalf("Rollups after upgrade: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Rollups after upgrade returned %d rows, want 1", len(got))
	}
	if !got[0].FirstObservationAt.IsZero() || !got[0].LastObservationAt.IsZero() {
		t.Errorf("pre-migration boundary times = %s..%s, want zero",
			got[0].FirstObservationAt, got[0].LastObservationAt)
	}
	if got[0].Observations != 2 || got[0].MaxGapSeconds != 30 {
		t.Errorf("pre-migration aggregates = %+v, want observations 2, max gap 30", got[0])
	}

	// The upgraded schema accepts boundary times on the next write.
	row := Rollup{
		ResourceKind:       model.KindMonitor,
		ResourceID:         "api",
		BucketStart:        hourAt(1),
		BucketSeconds:      3600,
		UpSeconds:          3600,
		MaxGapSeconds:      30,
		Observations:       2,
		FirstObservationAt: hourAt(1).Add(time.Minute),
		LastObservationAt:  hourAt(1).Add(2 * time.Minute),
	}
	if err := db.WriteRollups(ctx, []Rollup{row}); err != nil {
		t.Fatalf("WriteRollups after upgrade: %v", err)
	}
	got, err = db.Rollups(ctx, model.KindMonitor, "api", hourAt(1), hourAt(2), 10)
	if err != nil {
		t.Fatalf("Rollups after post-upgrade write: %v", err)
	}
	if len(got) != 1 || !got[0].FirstObservationAt.Equal(row.FirstObservationAt) ||
		!got[0].LastObservationAt.Equal(row.LastObservationAt) {
		t.Errorf("post-upgrade row = %+v, want boundary times %s..%s",
			got, row.FirstObservationAt, row.LastObservationAt)
	}
}

// 5. Watermark: absent until set, then round-trips and is replaced, never
// duplicated (D-RUP).
func TestRollupWatermark(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	got, ok, err := db.RollupWatermark(ctx)
	if err != nil {
		t.Fatalf("RollupWatermark on fresh DB: %v", err)
	}
	if ok || !got.IsZero() {
		t.Fatalf("RollupWatermark on fresh DB = (%s, %v), want (zero, false)", got, ok)
	}

	want := rollupBase.Add(90 * time.Minute)
	if err := db.SetRollupWatermark(ctx, want); err != nil {
		t.Fatalf("SetRollupWatermark: %v", err)
	}
	got, ok, err = db.RollupWatermark(ctx)
	if err != nil {
		t.Fatalf("RollupWatermark: %v", err)
	}
	if !ok || !got.Equal(want) {
		t.Fatalf("RollupWatermark = (%s, %v), want (%s, true)", got, ok, want)
	}

	later := want.Add(time.Hour)
	if err := db.SetRollupWatermark(ctx, later); err != nil {
		t.Fatalf("SetRollupWatermark(later): %v", err)
	}
	got, ok, err = db.RollupWatermark(ctx)
	if err != nil {
		t.Fatalf("RollupWatermark after update: %v", err)
	}
	if !ok || !got.Equal(later) {
		t.Errorf("RollupWatermark after update = (%s, %v), want (%s, true)", got, ok, later)
	}

	// The watermark lives in metadata under one key, not as a row per write.
	var n int
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT count(*) FROM metadata WHERE key = 'rollup_watermark'`).Scan(&n); err != nil {
		t.Fatalf("count watermark rows: %v", err)
	}
	if n != 1 {
		t.Errorf("rollup_watermark rows = %d, want 1", n)
	}
}

// 6. Bucket width: absent until recorded, then round-trips beside the
// watermark. SetRollupWatermark moves only the instant; SetRollupState moves
// both atomically (D-RUP).
func TestRollupBucketState(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	if got, ok, err := db.RollupBucket(ctx); err != nil {
		t.Fatalf("RollupBucket on fresh DB: %v", err)
	} else if ok || got != 0 {
		t.Fatalf("RollupBucket on fresh DB = (%s, %v), want (0, false)", got, ok)
	}

	wm := rollupBase.Add(2 * time.Hour)
	if err := db.SetRollupState(ctx, wm, 30*time.Minute); err != nil {
		t.Fatalf("SetRollupState: %v", err)
	}
	gotWM, ok, err := db.RollupWatermark(ctx)
	if err != nil {
		t.Fatalf("RollupWatermark: %v", err)
	}
	if !ok || !gotWM.Equal(wm) {
		t.Fatalf("RollupWatermark = (%s, %v), want (%s, true)", gotWM, ok, wm)
	}
	gotBucket, ok, err := db.RollupBucket(ctx)
	if err != nil {
		t.Fatalf("RollupBucket: %v", err)
	}
	if !ok || gotBucket != 30*time.Minute {
		t.Fatalf("RollupBucket = (%s, %v), want (30m, true)", gotBucket, ok)
	}

	// A plain watermark rewind keeps the width the warm rows were written with.
	later := wm.Add(time.Hour)
	if err := db.SetRollupWatermark(ctx, later); err != nil {
		t.Fatalf("SetRollupWatermark: %v", err)
	}
	if gotBucket, ok, err = db.RollupBucket(ctx); err != nil {
		t.Fatalf("RollupBucket after rewind: %v", err)
	} else if !ok || gotBucket != 30*time.Minute {
		t.Fatalf("RollupBucket after rewind = (%s, %v), want (30m, true)", gotBucket, ok)
	}

	// SetRollupState replaces both.
	if err := db.SetRollupState(ctx, later, time.Hour); err != nil {
		t.Fatalf("SetRollupState(width change): %v", err)
	}
	if gotBucket, ok, err = db.RollupBucket(ctx); err != nil {
		t.Fatalf("RollupBucket after width change: %v", err)
	} else if !ok || gotBucket != time.Hour {
		t.Fatalf("RollupBucket after width change = (%s, %v), want (1h, true)", gotBucket, ok)
	}
	if gotWM, ok, err = db.RollupWatermark(ctx); err != nil {
		t.Fatalf("RollupWatermark after width change: %v", err)
	} else if !ok || !gotWM.Equal(later) {
		t.Fatalf("RollupWatermark after width change = (%s, %v), want (%s, true)", gotWM, ok, later)
	}

	// Widths rollup rows could not represent are rejected.
	for _, bad := range []time.Duration{0, -time.Hour, time.Second + time.Millisecond} {
		if err := db.SetRollupState(ctx, later, bad); err == nil {
			t.Errorf("SetRollupState(%s) succeeded, want error", bad)
		}
	}

	var n int
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT count(*) FROM metadata WHERE key = 'rollup_bucket_seconds'`).Scan(&n); err != nil {
		t.Fatalf("count bucket rows: %v", err)
	}
	if n != 1 {
		t.Errorf("rollup_bucket_seconds rows = %d, want 1", n)
	}
}

// 7. ClearRollups removes every width and kind in bounded chunks, leaves the
// watermark metadata alone, and is a no-op on an empty table (D-RUP).
func TestClearRollups(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	rows := make([]Rollup, 0, pruneChunkSize+1)
	for i := 0; i < pruneChunkSize+1; i++ {
		rows = append(rows, Rollup{
			ResourceKind:  model.KindMonitor,
			ResourceID:    "api",
			BucketStart:   hourAt(i),
			BucketSeconds: 3600,
			UpSeconds:     3600,
			MaxGapSeconds: 3600,
		})
	}
	if err := db.WriteRollups(ctx, rows); err != nil {
		t.Fatalf("WriteRollups: %v", err)
	}
	if err := db.SetRollupState(ctx, hourAt(0), time.Hour); err != nil {
		t.Fatalf("SetRollupState: %v", err)
	}

	n, err := db.ClearRollups(ctx)
	if err != nil {
		t.Fatalf("ClearRollups: %v", err)
	}
	if n != int64(len(rows)) {
		t.Errorf("ClearRollups deleted %d rows, want %d", n, len(rows))
	}
	if got := countRows(t, db, "rollups"); got != 0 {
		t.Errorf("rollups after clear = %d, want 0", got)
	}

	// The metadata survives so the caller can reseed deliberately.
	if wm, ok, err := db.RollupWatermark(ctx); err != nil {
		t.Fatalf("RollupWatermark after clear: %v", err)
	} else if !ok || !wm.Equal(hourAt(0)) {
		t.Errorf("watermark after clear = (%s, %v), want (%s, true)", wm, ok, hourAt(0))
	}
	if bucket, ok, err := db.RollupBucket(ctx); err != nil {
		t.Fatalf("RollupBucket after clear: %v", err)
	} else if !ok || bucket != time.Hour {
		t.Errorf("bucket after clear = (%s, %v), want (1h, true)", bucket, ok)
	}

	n, err = db.ClearRollups(ctx)
	if err != nil {
		t.Fatalf("ClearRollups on empty table: %v", err)
	}
	if n != 0 {
		t.Errorf("ClearRollups on empty table deleted %d rows, want 0", n)
	}
}

// 8. Invalid rows are rejected before anything is written, so a bad batch
// cannot leave a partial set behind.
func TestRollupWriteValidates(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	cases := []struct {
		name string
		row  Rollup
	}{
		{"empty kind", Rollup{ResourceID: "api", BucketSeconds: 3600}},
		{"empty id", Rollup{ResourceKind: model.KindMonitor, BucketSeconds: 3600}},
		{"zero bucket", Rollup{ResourceKind: model.KindMonitor, ResourceID: "api"}},
		{"negative bucket", Rollup{ResourceKind: model.KindMonitor, ResourceID: "api", BucketSeconds: -1}},
	}
	for _, tc := range cases {
		if err := db.WriteRollups(ctx, []Rollup{tc.row}); err == nil {
			t.Errorf("%s: WriteRollups succeeded, want error", tc.name)
		}
	}
	if n := countRows(t, db, "rollups"); n != 0 {
		t.Errorf("rollups rows after rejected writes = %d, want 0", n)
	}
}
