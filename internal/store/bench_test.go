package store

// Phase 7 §14.3 resource evidence: write, read and retention benchmarks.
//
// The benchmarks here answer one question — what does the storage layer cost at
// the workload §14.3 names (≈2,000,000 result rows and ≈100,000 transitions)?
// They are benchmark-only: `go test ./...` never executes them, so the heavy
// dataset is opt-in by selecting a benchmark (`go test -bench . ./internal/store`).
//
// Everything goes through the REAL writer seam (db.write and the goroutine
// behind it): the single SQLite connection, WAL mode, synchronous=NORMAL, one
// transaction per request. Bulk seeding composes many rows into one write
// request — one INSERT statement per batch — because 2,000,000 individual
// RecordCheck requests would spend the whole budget in commit round-trips. The
// per-row production path is measured separately by BenchmarkRecordCheck.
//
// Where a benchmark is one logical operation over a dataset (Snapshot, a Prune
// of 1,000,000 rows), the setup that builds that dataset runs with the timer
// stopped, so the reported number is the operation, not the seed.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

const (
	// Nominal logical payload of one row of each kind, used for MB/s. They are
	// the bytes the values occupy (ids, RFC 3339 timestamps, integers, enums),
	// not the SQLite page footprint; the seed log reports the on-disk bytes per
	// row separately so the two figures can be compared.
	benchResultRowBytes     = 40
	benchTransitionRowBytes = 72

	// benchBatchRows is how many rows one seeding write request carries. It is
	// bounded by SQLITE_MAX_VARIABLE_NUMBER (32766 in this driver), not by a
	// production limit: 1000 rows × 7 columns is well inside it.
	benchBatchRows = 1000

	// Dataset shape: 1000 monitors × 2000 results at a 30s cadence covers
	// 16h40m of history, the §14.3 workload at hot resolution.
	benchMonitorCount = 1000
	benchRowsPerMon   = 2000
	benchInterval     = 30 * time.Second
	// One transition every 20 results → 100 transitions per monitor.
	benchTransitionEvery = 20

	// Prune dataset: 1,000,000 expired rows followed by 100,000 retained rows.
	// The bulk seed keeps old rows first so the chunked DELETE's `at < cutoff`
	// scan does not walk the retained tail on every chunk.
	benchPruneExpired = 1_000_000
	benchPruneKeep    = 100_000
)

// benchBase is a fixed instant: the dataset must be identical run to run.
var benchBase = time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)

// benchRoot is the directory that owns every database file this file creates.
// RISU_BENCH_DIR overrides it (use a real filesystem: /tmp is tmpfs on WSL and a
// 300 MB database there would be RAM, not disk). When unset a temporary
// directory is created and removed by TestMain.
var (
	benchRootOnce sync.Once
	benchRootDir  string
	benchRootErr  error
)

func benchRoot(b *testing.B) string {
	b.Helper()
	benchRootOnce.Do(func() {
		if dir := os.Getenv("RISU_BENCH_DIR"); dir != "" {
			benchRootErr = os.MkdirAll(dir, 0o755)
			benchRootDir = dir
			return
		}
		benchRootDir, benchRootErr = os.MkdirTemp("", "risu-bench-*")
	})
	if benchRootErr != nil {
		b.Fatalf("benchmark directory: %v", benchRootErr)
	}
	return benchRootDir
}

// TestMain removes the temporary benchmark directory (only when this file
// created it; RISU_BENCH_DIR belongs to the caller). Ordinary `go test` runs
// never create one, so this is a no-op for them.
func TestMain(m *testing.M) {
	code := m.Run()
	if large != nil {
		_ = large.db.Close()
	}
	if benchRootDir != "" && os.Getenv("RISU_BENCH_DIR") == "" {
		_ = os.RemoveAll(benchRootDir)
	}
	os.Exit(code)
}

// openBenchDB opens one benchmark database under the benchmark root. The file is
// removed when the benchmark ends (the large dataset is removed by TestMain).
func openBenchDB(b *testing.B, name string) *DB {
	b.Helper()
	path := filepath.Join(benchRoot(b), name)
	db, err := Open(path)
	if err != nil {
		b.Fatalf("open benchmark database %s: %v", name, err)
	}
	b.Cleanup(func() {
		if err := db.Close(); err != nil {
			b.Errorf("close benchmark database: %v", err)
		}
		_ = os.Remove(path)
		_ = os.Remove(path + "-wal")
		_ = os.Remove(path + "-shm")
	})
	return db
}

// benchMonitorID is the stable id of monitor i.
func benchMonitorID(i int) string { return fmt.Sprintf("mon-%04d", i) }

// benchBulkResults inserts n results for monitorID through ONE writer request,
// using one multi-row INSERT statement. It is the seeding primitive; the
// per-row production path is BenchmarkRecordCheck.
func benchBulkResults(ctx context.Context, db *DB, monitorID string, at []string, class model.ResultClass, latencyMS int64, ok bool) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var (
			sb   strings.Builder
			args = make([]any, 0, len(at)*7)
		)
		sb.WriteString(`INSERT INTO results
			(monitor_id, at, latency_ms, result_class, ok, error, metadata) VALUES `)
		for i, ts := range at {
			if i > 0 {
				sb.WriteString(",")
			}
			sb.WriteString("(?,?,?,?,?,NULL,NULL)")
			args = append(args, monitorID, ts, latencyMS, string(class), boolInt(ok))
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return fmt.Errorf("bulk insert results for %s: %w", monitorID, err)
		}
		return nil
	})
}

// benchBulkTransitions inserts n transitions for one monitor through one writer
// request.
func benchBulkTransitions(ctx context.Context, db *DB, kind model.ResourceKind, id string, at []string) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var (
			sb   strings.Builder
			args = make([]any, 0, len(at)*7)
		)
		sb.WriteString(`INSERT INTO transitions
			(resource_kind, resource_id, from_state, to_state, at, config_generation, cause) VALUES `)
		for i, ts := range at {
			if i > 0 {
				sb.WriteString(",")
			}
			// Alternate the direction so the log looks like a flapping monitor
			// rather than 100 identical rows.
			from, to := string(model.StateUp), string(model.StateDown)
			if i%2 == 1 {
				from, to = to, from
			}
			sb.WriteString("(?,?,?,?,?,?,?)")
			args = append(args, string(kind), id, from, to, ts, int64(1), string(model.CauseCheck))
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return fmt.Errorf("bulk insert transitions for %s: %w", id, err)
		}
		return nil
	})
}

// benchBulkOpenIntervals opens one state interval per monitor, so the snapshot
// join has the rows a running probe would have.
func benchBulkOpenIntervals(ctx context.Context, db *DB, ids []string) error {
	return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var (
			sb   strings.Builder
			args = make([]any, 0, len(ids)*4)
		)
		sb.WriteString(`INSERT INTO state_intervals
			(resource_kind, resource_id, state, start_at, end_at, config_generation) VALUES `)
		for i, id := range ids {
			if i > 0 {
				sb.WriteString(",")
			}
			sb.WriteString("(?,?,?,?,NULL,?)")
			args = append(args, string(model.KindMonitor), id, string(model.StateUp),
				FormatTime(benchBase.Add(-time.Duration(benchRowsPerMon)*benchInterval)), int64(1))
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return fmt.Errorf("bulk open intervals: %w", err)
		}
		return nil
	})
}

// benchDataset is the seeded large dataset the read benchmarks share.
type benchDataset struct {
	db          *DB
	monitors    int
	results     int
	transitions int
	seedFor     time.Duration
	diskBytes   int64
}

var (
	largeOnce sync.Once
	large     *benchDataset
	largeErr  error
)

// largeDataset seeds the 2,000,000-row dataset once per benchmark process and
// reuses it for every read benchmark. The seed runs with the caller's timer
// stopped.
func largeDataset(b *testing.B) *benchDataset {
	b.Helper()
	_ = benchRoot(b) // initialise benchRootDir before seedLargeDataset uses it
	largeOnce.Do(func() { large, largeErr = seedLargeDataset() })
	if largeErr != nil {
		b.Fatalf("seed large dataset: %v", largeErr)
	}
	b.Logf("large dataset: %d results + %d transitions over %d monitors seeded in %s (%.1f MB on disk, %s)",
		large.results, large.transitions, large.monitors, large.seedFor.Round(time.Millisecond),
		float64(large.diskBytes)/(1<<20), humanBytes(float64(large.diskBytes)/float64(large.results)))
	return large
}

func seedLargeDataset() (*benchDataset, error) {
	dir := benchRootDir
	if dir == "" {
		// largeDataset is only reachable from a benchmark, which always calls
		// benchRoot first; keep the failure explicit rather than write to CWD.
		return nil, fmt.Errorf("benchmark root is not initialised")
	}
	return seedLargeDatasetAt(filepath.Join(dir, "large.db"))
}

// seedLargeDatasetAt builds the §14.3 dataset at path through the real writer.
func seedLargeDatasetAt(path string) (*benchDataset, error) {
	ctx := context.Background()
	_ = os.Remove(path)
	_ = os.Remove(path + "-wal")
	_ = os.Remove(path + "-shm")
	db, err := Open(path)
	if err != nil {
		return nil, err
	}

	ids := make([]string, benchMonitorCount)
	for i := range ids {
		ids[i] = benchMonitorID(i)
	}

	start := time.Now()

	// Results: per monitor, rowsPerMon timestamps ending at benchBase.
	timestamps := make([]string, benchRowsPerMon)
	for i := range timestamps {
		at := benchBase.Add(-time.Duration(benchRowsPerMon-1-i) * benchInterval)
		timestamps[i] = FormatTime(at)
	}
	for _, id := range ids {
		for from := 0; from < benchRowsPerMon; from += benchBatchRows {
			to := min(from+benchBatchRows, benchRowsPerMon)
			if err := benchBulkResults(ctx, db, id, timestamps[from:to],
				model.ResultOK, int64(20+len(id)), true); err != nil {
				db.Close()
				return nil, err
			}
		}
	}

	// Transitions: one every benchTransitionEvery results, 100 per monitor.
	var transitionRows int
	for _, id := range ids {
		at := make([]string, 0, benchRowsPerMon/benchTransitionEvery)
		for i := benchTransitionEvery; i <= benchRowsPerMon; i += benchTransitionEvery {
			at = append(at, timestamps[i-1])
		}
		if len(at) > 0 {
			if err := benchBulkTransitions(ctx, db, model.KindMonitor, id, at); err != nil {
				db.Close()
				return nil, err
			}
			transitionRows += len(at)
		}
	}

	if err := benchBulkOpenIntervals(ctx, db, ids); err != nil {
		db.Close()
		return nil, err
	}

	seedFor := time.Since(start)

	var disk int64
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if fi, err := os.Stat(path + suffix); err == nil {
			disk += fi.Size()
		}
	}

	return &benchDataset{
		db:          db,
		monitors:    benchMonitorCount,
		results:     benchMonitorCount * benchRowsPerMon,
		transitions: transitionRows,
		seedFor:     seedFor,
		diskBytes:   disk,
	}, nil
}

// humanBytes renders an average row size for the seed log.
func humanBytes(f float64) string {
	switch {
	case f >= 1<<20:
		return fmt.Sprintf("%.1f MiB/row", f/(1<<20))
	case f >= 1<<10:
		return fmt.Sprintf("%.1f KiB/row", f/(1<<10))
	default:
		return fmt.Sprintf("%.0f B/row", f)
	}
}

// BenchmarkRecordCheck is the production write path: one result row per writer
// transaction, exactly as engine.applyOutcome writes it.
func BenchmarkRecordCheck(b *testing.B) {
	db := openBenchDB(b, "record-check.db")
	ctx := context.Background()
	at := benchBase

	b.ResetTimer()
	b.SetBytes(benchResultRowBytes)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := db.RecordCheck(ctx, CheckResult{
			MonitorID: "mon-bench",
			At:        at.Add(time.Duration(i) * benchInterval),
			LatencyMS: 42,
			Class:     model.ResultOK,
			OK:        true,
		}); err != nil {
			b.Fatalf("RecordCheck: %v", err)
		}
	}
}

// BenchmarkApplyTransition is the production transition path: the transition
// row plus the interval close/open, one transaction.
func BenchmarkApplyTransition(b *testing.B) {
	db := openBenchDB(b, "apply-transition.db")
	ctx := context.Background()
	at := benchBase
	// Seed the open interval ApplyTransition closes, so every iteration does the
	// same three statements.
	if _, err := db.ApplyTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor, ResourceID: "mon-bench",
		ToState: model.StateUp, At: at, Cause: model.CauseCheck,
	}); err != nil {
		b.Fatalf("seed transition: %v", err)
	}

	b.ResetTimer()
	b.SetBytes(benchTransitionRowBytes)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		from, to := model.StateUp, model.StateDown
		if i%2 == 1 {
			from, to = to, from
		}
		if _, err := db.ApplyTransition(ctx, model.Transition{
			ResourceKind: model.KindMonitor, ResourceID: "mon-bench",
			FromState: from, ToState: to,
			At:    at.Add(time.Duration(i+1) * benchInterval),
			Cause: model.CauseCheck,
		}); err != nil {
			b.Fatalf("ApplyTransition: %v", err)
		}
	}
}

// BenchmarkBulkInsertResults measures the seeding primitive: benchBatchRows rows
// per writer transaction. b.SetBytes is per row, so the MB/s figure is the raw
// insert throughput a bulk backfill can expect.
func BenchmarkBulkInsertResults(b *testing.B) {
	db := openBenchDB(b, "bulk-insert.db")
	ctx := context.Background()
	at := make([]string, benchBatchRows)
	for i := range at {
		at[i] = FormatTime(benchBase.Add(time.Duration(i) * benchInterval))
	}

	b.ResetTimer()
	b.SetBytes(int64(benchBatchRows) * benchResultRowBytes)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := benchBulkResults(ctx, db, benchMonitorID(i%1000), at,
			model.ResultOK, 42, true); err != nil {
			b.Fatalf("bulk insert: %v", err)
		}
	}
}

// BenchmarkSeedLargeDataset measures deliverable (a) end to end: all
// 2,000,000 result rows and 100,000 transitions written through the real writer.
// The dataset is then deleted; it is not the shared read dataset.
func BenchmarkSeedLargeDataset(b *testing.B) {
	dir := benchRoot(b)
	b.SetBytes(int64(benchMonitorCount * benchRowsPerMon * benchResultRowBytes))
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		path := filepath.Join(dir, fmt.Sprintf("seed-%d.db", i))
		b.ResetTimer()
		b.StartTimer()
		ds, err := seedLargeDatasetAt(path)
		if err != nil {
			b.Fatalf("seed dataset: %v", err)
		}
		if ds.results != benchMonitorCount*benchRowsPerMon || ds.transitions != benchMonitorCount*benchRowsPerMon/benchTransitionEvery {
			b.Fatalf("seed wrote %d results and %d transitions, want %d and %d",
				ds.results, ds.transitions, benchMonitorCount*benchRowsPerMon,
				benchMonitorCount*benchRowsPerMon/benchTransitionEvery)
		}
		b.StopTimer()
		if err := ds.db.Close(); err != nil {
			b.Fatalf("close seeded database: %v", err)
		}
		_ = os.Remove(path)
		_ = os.Remove(path + "-wal")
		_ = os.Remove(path + "-shm")
		b.StartTimer()
	}
}

// BenchmarkHistoryQueries runs every bounded read §8.2/§10.3 exposes against the
// 2,000,000-row dataset. The window sizes are the ones a panel asks for: a
// one-hour chart, a 50-row recent list, and a full replay page.
func BenchmarkHistoryQueries(b *testing.B) {
	b.StopTimer()
	ds := largeDataset(b)
	db := ds.db
	ctx := context.Background()
	id := benchMonitorID(benchMonitorCount / 2)
	from := benchBase.Add(-time.Hour)
	to := benchBase

	b.Run("Snapshot", func(b *testing.B) {
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			states, err := db.Snapshot(ctx)
			if err != nil {
				b.Fatalf("Snapshot: %v", err)
			}
			if len(states) != ds.monitors {
				b.Fatalf("Snapshot rows = %d, want %d", len(states), ds.monitors)
			}
			b.SetBytes(int64(len(states)) * 96)
		}
	})

	b.Run("RecentResults50", func(b *testing.B) {
		b.ResetTimer()
		b.ReportAllocs()
		b.SetBytes(50 * benchResultRowBytes)
		for i := 0; i < b.N; i++ {
			rows, err := db.RecentResults(ctx, id, 50)
			if err != nil {
				b.Fatalf("RecentResults: %v", err)
			}
			if len(rows) != 50 {
				b.Fatalf("RecentResults rows = %d, want 50", len(rows))
			}
		}
	})

	b.Run("ObservationsBetween1h", func(b *testing.B) {
		b.ResetTimer()
		b.ReportAllocs()
		// 1h at 30s, both window bounds inclusive: 121 timestamps.
		b.SetBytes(121 * 20)
		for i := 0; i < b.N; i++ {
			rows, err := db.ObservationsBetween(ctx, id, from, to, 10_000)
			if err != nil {
				b.Fatalf("ObservationsBetween: %v", err)
			}
			if len(rows) != 121 {
				b.Fatalf("ObservationsBetween rows = %d, want 121 (inclusive bounds)", len(rows))
			}
		}
	})

	b.Run("ResultsBetween100", func(b *testing.B) {
		b.ResetTimer()
		b.ReportAllocs()
		b.SetBytes(100 * benchResultRowBytes)
		for i := 0; i < b.N; i++ {
			rows, err := db.ResultsBetween(ctx, id, from, to, 100)
			if err != nil {
				b.Fatalf("ResultsBetween: %v", err)
			}
			if len(rows) != 100 {
				b.Fatalf("ResultsBetween rows = %d, want 100", len(rows))
			}
		}
	})

	b.Run("TransitionsBetween", func(b *testing.B) {
		b.ResetTimer()
		b.ReportAllocs()
		// All 100 transitions of one monitor, the whole covered span.
		b.SetBytes(100 * benchTransitionRowBytes)
		for i := 0; i < b.N; i++ {
			rows, err := db.TransitionsBetween(ctx, model.KindMonitor, id,
				benchBase.Add(-24*time.Hour), benchBase, 1000)
			if err != nil {
				b.Fatalf("TransitionsBetween: %v", err)
			}
			if len(rows) != 100 {
				b.Fatalf("TransitionsBetween rows = %d, want 100", len(rows))
			}
		}
	})

	b.Run("TransitionsAfter1000", func(b *testing.B) {
		b.ResetTimer()
		b.ReportAllocs()
		b.SetBytes(1000 * benchTransitionRowBytes)
		for i := 0; i < b.N; i++ {
			rows, err := db.TransitionsAfter(ctx, 0, 1000)
			if err != nil {
				b.Fatalf("TransitionsAfter: %v", err)
			}
			if len(rows) != 1000 {
				b.Fatalf("TransitionsAfter rows = %d, want 1000", len(rows))
			}
		}
	})

	b.Run("LastTransitionBefore", func(b *testing.B) {
		b.ResetTimer()
		b.ReportAllocs()
		b.SetBytes(benchTransitionRowBytes)
		for i := 0; i < b.N; i++ {
			row, err := db.LastTransitionBefore(ctx, model.KindMonitor, id, benchBase)
			if err != nil {
				b.Fatalf("LastTransitionBefore: %v", err)
			}
			if row == nil {
				b.Fatal("LastTransitionBefore = nil, want a row")
			}
		}
	})

	b.Run("OldestTransitionID", func(b *testing.B) {
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, _, err := db.OldestTransitionID(ctx); err != nil {
				b.Fatalf("OldestTransitionID: %v", err)
			}
		}
	})
}

// BenchmarkPruneResults measures one full Prune of a 1,000,000-row expired set
// out of a 1,100,000-row results table: 1,000,000 rows deleted in 1000-row
// chunks, each chunk its own writer transaction. The re-seed between iterations
// runs with the timer stopped, so the reported number is the prune.
func BenchmarkPruneResults(b *testing.B) {
	db := openBenchDB(b, "prune.db")
	ctx := context.Background()
	cutoff := benchBase.Add(-time.Duration(benchPruneKeep/2) * benchInterval)

	// seed inserts expired rows first, then retained rows. Retained rows use
	// timestamps above the cutoff so they survive.
	seed := func(b *testing.B) {
		b.Helper()
		expired := make([]string, benchBatchRows)
		kept := make([]string, benchBatchRows)
		step := benchInterval
		for i := range expired {
			expired[i] = FormatTime(cutoff.Add(-time.Duration(benchPruneExpired-i) * step))
			kept[i] = FormatTime(cutoff.Add(time.Duration(i+1) * step))
		}
		for from := 0; from < benchPruneExpired; from += benchBatchRows {
			if err := benchBulkResults(ctx, db, benchMonitorID(from/benchRowsPerMon),
				expired, model.ResultOK, 10, true); err != nil {
				b.Fatalf("seed expired rows: %v", err)
			}
		}
		for from := 0; from < benchPruneKeep; from += benchBatchRows {
			if err := benchBulkResults(ctx, db, benchMonitorID(from/benchRowsPerMon),
				kept, model.ResultOK, 10, true); err != nil {
				b.Fatalf("seed retained rows: %v", err)
			}
		}
	}

	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if i > 0 {
			// The previous iteration deleted the expired set; put it back. The
			// delete goes through the writer seam like every other write.
			if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `DELETE FROM results`)
				return err
			}); err != nil {
				b.Fatalf("reset table: %v", err)
			}
		}
		seed(b)
		// ResetTimer does not restart a stopped timer; StartTimer must follow.
		b.ResetTimer()
		b.StartTimer()
		b.SetBytes(int64(benchPruneExpired) * benchResultRowBytes)

		rep, err := db.Prune(ctx, PrunePolicy{ResultsBefore: cutoff})
		if err != nil {
			b.Fatalf("Prune: %v", err)
		}
		if rep.Results != benchPruneExpired {
			b.Fatalf("pruned %d rows, want %d", rep.Results, benchPruneExpired)
		}
		// The timer deliberately stays running here: the framework discards the
		// measurement of a loop that ends with the timer stopped.
	}
}
