package store

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// §8.4: interrupted-migration tests. They exercise the migration runner through
// its test seam: a statement fails inside the migration transaction, the
// transaction rolls back, and the database is reopened as a later process would.

var errInjectedMigrationFailure = errors.New("test: injected migration failure")

// openV1Database opens path with only migration 1 visible, simulating a
// database written by a release that predates migration 2.
func openV1Database(t *testing.T, path string) *DB {
	t.Helper()
	saved := schemaMigrations
	schemaMigrations = saved[:1]
	defer func() { schemaMigrations = saved }()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open v1-only database: %v", err)
	}
	return db
}

// openV2Database opens path with only migrations up to version 2 visible,
// simulating a database written by the release that predates the replay-floor
// migration. It stops at v2 so the anchor-created gaps such a release could leave
// are still invisible to ReplayFloor.
func openV2Database(t *testing.T, path string) *DB {
	t.Helper()
	saved := schemaMigrations
	var upToV2 []migration
	for _, m := range saved {
		if m.version <= 2 {
			upToV2 = append(upToV2, m)
		}
	}
	schemaMigrations = upToV2
	defer func() { schemaMigrations = saved }()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("open v2-only database: %v", err)
	}
	return db
}

func TestLegacyDiagnosticsAfterV10Migration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "risu.db")
	at := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	queue := func(db *DB, monitor string) {
		t.Helper()
		mustOpenIncident(t, db, Incident{
			ResourceKind: model.KindMonitor, ResourceID: monitor, OpenedAt: at,
			ResultClass: model.ResultUnreachable, Cause: model.CauseCheck,
		}, []NotificationJob{{Destination: "hook", Event: "opened", CreatedAt: at}})
	}
	openV9 := func() (*DB, error) {
		all := schemaMigrations
		schemaMigrations = all[:9]
		defer func() { schemaMigrations = all }()
		return Open(path)
	}
	old, err := openV9()
	if err != nil {
		t.Fatalf("Open v9: %v", err)
	}
	defer old.Close()
	if err := old.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO results (monitor_id, at, latency_ms, result_class, ok, error)
			VALUES ('web', ?, 0, ?, 0, 'legacy diagnostic')`, FormatTime(at), model.ResultUnreachable)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	queue(old, "web")
	if _, err := old.ApplyTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor, ResourceID: "web", ToState: model.StateDown,
		At: at, Cause: model.CauseCheck,
	}); err != nil {
		t.Fatalf("ApplyTransition: %v", err)
	}
	if err := old.Close(); err != nil {
		t.Fatalf("Close v9: %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Upgrade to v10: %v", err)
	}
	defer db.Close()
	assertSnapshotDiagnostic := func(want string) {
		t.Helper()
		rows, err := db.Snapshot(ctx)
		if err != nil || len(rows) != 1 {
			t.Fatalf("Snapshot = %+v, %v, want one monitor", rows, err)
		}
		if rows[0].Error != want {
			t.Errorf("snapshot error = %q, want %q", rows[0].Error, want)
		}
	}
	assertSnapshotDiagnostic("")
	// The two results and jobs share timestamps. Their IDs determine which
	// diagnostic policy applies.
	if err := db.RecordCheck(ctx, CheckResult{
		MonitorID: "web", At: at, Class: model.ResultUnreachable, Err: "current diagnostic",
	}); err != nil {
		t.Fatal(err)
	}
	queue(db, "other")
	assertSnapshotDiagnostic("current diagnostic")

	assertResultDiagnostics := func(name string, rows []CheckResult, err error) {
		t.Helper()
		if err != nil || len(rows) != 2 {
			t.Fatalf("%s = %+v, %v, want two results", name, rows, err)
		}
		if rows[0].Err != "current diagnostic" || rows[1].Err != "" {
			t.Errorf("%s diagnostics = [%q, %q], want current then empty", name, rows[0].Err, rows[1].Err)
		}
	}
	recent, err := db.RecentResults(ctx, "web", 2)
	assertResultDiagnostics("RecentResults", recent, err)
	history, err := db.ResultsBetween(ctx, "web", at, at.Add(time.Second), 2)
	assertResultDiagnostics("ResultsBetween", history, err)

	jobs, err := db.PendingJobs(ctx, at, 2)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("PendingJobs = %+v, %v, want two jobs", jobs, err)
	}
	if !jobs[0].LegacyDiagnostic || jobs[1].LegacyDiagnostic {
		t.Errorf("LegacyDiagnostic = [%t, %t], want [true, false]", jobs[0].LegacyDiagnostic, jobs[1].LegacyDiagnostic)
	}
}

// interruptMigrationAfter makes the test seam fail once, immediately after
// statement index statement of migration version has been applied.
func interruptMigrationAfter(t *testing.T, version, statement int) {
	t.Helper()
	saved := testMigrateAfterStatement
	testMigrateAfterStatement = func(v, s int) error {
		if v == version && s == statement {
			return errInjectedMigrationFailure
		}
		return nil
	}
	t.Cleanup(func() { testMigrateAfterStatement = saved })
}

// openRawPool opens the database file directly, bypassing DB and its writer,
// so a test can inspect or corrupt what a failed Open left on disk.
func openRawPool(t *testing.T, path string, readOnly bool) *sql.DB {
	t.Helper()
	pool, err := sql.Open("sqlite", dsn(path, readOnly))
	if err != nil {
		t.Fatalf("open raw pool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := pool.PingContext(context.Background()); err != nil {
		t.Fatalf("ping raw pool: %v", err)
	}
	return pool
}

func rawStrings(t *testing.T, pool *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := pool.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var value sql.NullString
		if err := rows.Scan(&value); err != nil {
			t.Fatalf("scan %q: %v", query, err)
		}
		if value.Valid {
			out = append(out, value.String)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %q: %v", query, err)
	}
	return out
}

func rawInts(t *testing.T, pool *sql.DB, query string, args ...any) []int {
	t.Helper()
	rows, err := pool.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer rows.Close()

	var out []int
	for rows.Next() {
		var value int
		if err := rows.Scan(&value); err != nil {
			t.Fatalf("scan %q: %v", query, err)
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %q: %v", query, err)
	}
	return out
}

func rawColumns(t *testing.T, pool *sql.DB, table string) []string {
	t.Helper()
	return rawStrings(t, pool, `SELECT name FROM pragma_table_info(?)`, table)
}

func rawTables(t *testing.T, pool *sql.DB) []string {
	t.Helper()
	return rawStrings(t, pool, `SELECT name FROM sqlite_master WHERE type = 'table'`)
}

// schemaSignature is the full set of schema objects, used to prove a rerun
// neither duplicates nor drops anything.
func schemaSignature(t *testing.T, pool *sql.DB) []string {
	t.Helper()
	return rawStrings(t, pool,
		`SELECT type || ':' || name || ':' || COALESCE(tbl_name, '') FROM sqlite_master ORDER BY type, name`)
}

func appliedAtByVersion(t *testing.T, pool *sql.DB) map[int]string {
	t.Helper()
	rows, err := pool.QueryContext(context.Background(),
		`SELECT version, applied_at FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatalf("read applied migrations: %v", err)
	}
	defer rows.Close()

	out := map[int]string{}
	for rows.Next() {
		var version int
		var appliedAt string
		if err := rows.Scan(&version, &appliedAt); err != nil {
			t.Fatalf("scan applied migration: %v", err)
		}
		out[version] = appliedAt
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate applied migrations: %v", err)
	}
	return out
}

// copyDatabase copies a database and its WAL file, so the copy is exactly the
// state a killed process would leave behind. The -shm file is deliberately not
// copied: SQLite rebuilds it from the WAL.
func copyDatabase(t *testing.T, src, dst string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal"} {
		in, err := os.Open(src + suffix)
		if errors.Is(err, os.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatalf("open %s%s: %v", src, suffix, err)
		}
		out, err := os.Create(dst + suffix)
		if err != nil {
			in.Close()
			t.Fatalf("create %s%s: %v", dst, suffix, err)
		}
		_, copyErr := io.Copy(out, in)
		closeOutErr := out.Close()
		closeInErr := in.Close()
		if copyErr != nil {
			t.Fatalf("copy %s%s: %v", src, suffix, copyErr)
		}
		if closeOutErr != nil {
			t.Fatalf("close %s%s: %v", dst, suffix, closeOutErr)
		}
		if closeInErr != nil {
			t.Fatalf("close %s%s: %v", src, suffix, closeInErr)
		}
	}
}

func seedV1Data(t *testing.T, db *DB, at time.Time) {
	t.Helper()
	insertTransition(t, db, "api", at)
	if err := db.write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO results (monitor_id, at, latency_ms, result_class, ok, error, metadata)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			"api", FormatTime(at), 12, "ok", 1, nil, nil)
		return err
	}); err != nil {
		t.Fatalf("seed v1 result: %v", err)
	}
}

// TestMigrationFailureRollsBack covers §8.4: a migration that fails mid-way
// leaves no version row and no partial schema, and the next normal Open applies
// it cleanly without touching existing data.
func TestMigrationFailureRollsBack(t *testing.T) {
	t.Run("v1 interrupted on a fresh database", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "risu.db")
		interruptMigrationAfter(t, 1, 2) // transitions table and index already ran

		if _, err := Open(path); !errors.Is(err, errInjectedMigrationFailure) {
			t.Fatalf("Open error = %v, want injected migration failure", err)
		}

		pool := openRawPool(t, path, true)
		tables := rawTables(t, pool)
		for _, table := range []string{"schema_migrations", "transitions", "state_intervals", "results"} {
			if slices.Contains(tables, table) {
				t.Errorf("table %q exists after a rolled-back migration (tables: %v)", table, tables)
			}
		}

		testMigrateAfterStatement = nil
		db, err := Open(path)
		if err != nil {
			t.Fatalf("Open after interruption: %v", err)
		}
		defer db.Close()

		if version, err := db.SchemaVersion(context.Background()); err != nil || version != len(schemaMigrations) {
			t.Fatalf("SchemaVersion = %d (%v), want %d", version, err, len(schemaMigrations))
		}
		assertSeededMetadata(t, db)
	})

	t.Run("v2 interrupted keeps v1 data", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "risu.db")
		at := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

		db := openV1Database(t, path)
		seedV1Data(t, db, at)
		if err := db.Close(); err != nil {
			t.Fatalf("Close v1 database: %v", err)
		}

		// Fail after the first two notification_jobs ALTERs: enough partial
		// schema for a missing rollback to be visible.
		interruptMigrationAfter(t, 2, 2)
		if _, err := Open(path); !errors.Is(err, errInjectedMigrationFailure) {
			t.Fatalf("Open error = %v, want injected migration failure", err)
		}

		pool := openRawPool(t, path, true)
		if versions := rawInts(t, pool, `SELECT version FROM schema_migrations ORDER BY version`); !slices.Equal(versions, []int{1}) {
			t.Errorf("schema_migrations versions = %v, want [1]: the failed version must not be recorded", versions)
		}
		cols := rawColumns(t, pool, "notification_jobs")
		if slices.Contains(cols, "event") {
			t.Errorf("notification_jobs has event column after rollback: %v", cols)
		}
		if tables := rawTables(t, pool); slices.Contains(tables, "silences") {
			t.Errorf("silences table exists after rollback: %v", tables)
		}
		if n := countRowsRaw(t, pool, "transitions"); n != 1 {
			t.Errorf("transitions rows = %d, want 1: v1 data must survive", n)
		}

		testMigrateAfterStatement = nil
		db, err := Open(path)
		if err != nil {
			t.Fatalf("Open after interruption: %v", err)
		}
		defer db.Close()

		if versions := appliedVersions(t, db); !slices.Equal(versions, allMigrationVersions()) {
			t.Errorf("schema_migrations versions = %v, want %v", versions, allMigrationVersions())
		}
		if cols := columns(t, db, "notification_jobs"); !slices.Contains(cols, "event") {
			t.Errorf("notification_jobs is missing event after retry: %v", cols)
		}
		if tables := schemaNames(t, db, "table"); !tables["silences"] {
			t.Errorf("silences table missing after retry: %v", keys(tables))
		}
		if n := countRows(t, db, "transitions"); n != 1 {
			t.Errorf("transitions rows after retry = %d, want 1", n)
		}
	})
}

func TestInterruptedResultHistoryUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	all := schemaMigrations
	schemaMigrations = all[:12]
	old, err := Open(path)
	schemaMigrations = all
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	seedV1Data(t, old, at)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	interruptMigrationAfter(t, 14, 1)
	if _, err := Open(path); !errors.Is(err, errInjectedMigrationFailure) {
		t.Fatalf("interrupted upgrade = %v", err)
	}
	testMigrateAfterStatement = nil
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.RecentResultsForGeneration(t.Context(), "api", 0, at, 0, 1)
	if err != nil || len(rows) != 1 || !rows[0].OK || !rows[0].At.Equal(at) {
		t.Fatalf("legacy check lost after retry: %+v, %v", rows, err)
	}
}

// TestInterruptedUpgradeCrashRecovery simulates a process killed after a failed
// upgrade: the copy of the v1 database is opened again and must reach v2 with
// its v1 rows intact.
func TestInterruptedUpgradeCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "risu.db")
	at := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

	db := openV1Database(t, path)
	seedV1Data(t, db, at)
	if err := db.Close(); err != nil {
		t.Fatalf("Close v1 database: %v", err)
	}

	interruptMigrationAfter(t, 2, 1)
	if _, err := Open(path); !errors.Is(err, errInjectedMigrationFailure) {
		t.Fatalf("Open error = %v, want injected migration failure", err)
	}

	pool := openRawPool(t, path, true)
	if versions := rawInts(t, pool, `SELECT version FROM schema_migrations ORDER BY version`); !slices.Equal(versions, []int{1}) {
		t.Fatalf("versions after failed upgrade = %v, want [1]", versions)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("close inspection pool: %v", err)
	}

	crashed := filepath.Join(dir, "crashed.db")
	copyDatabase(t, path, crashed)

	testMigrateAfterStatement = nil
	restarted, err := Open(crashed)
	if err != nil {
		t.Fatalf("Open crashed copy: %v", err)
	}
	defer restarted.Close()

	ctx := context.Background()
	if version, err := restarted.SchemaVersion(ctx); err != nil || version != len(schemaMigrations) {
		t.Fatalf("SchemaVersion = %d (%v), want %d", version, err, len(schemaMigrations))
	}
	var integrity string
	if err := restarted.ReadDB().QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil {
		t.Fatalf("integrity_check: %v", err)
	}
	if integrity != "ok" {
		t.Errorf("integrity_check = %q, want ok", integrity)
	}
	if n := countRows(t, restarted, "transitions"); n != 1 {
		t.Errorf("transitions rows after recovery = %d, want 1", n)
	}
	if n := countRows(t, restarted, "results"); n != 1 {
		t.Errorf("results rows after recovery = %d, want 1", n)
	}
	if cols := columns(t, restarted, "notification_jobs"); !slices.Contains(cols, "event") {
		t.Errorf("notification_jobs is missing event after recovery: %v", cols)
	}
	if tables := schemaNames(t, restarted, "table"); !tables["silences"] {
		t.Errorf("silences table missing after recovery: %v", keys(tables))
	}
}

// TestInterruptedMigrationRerunIsIdempotent covers §8.4: after an interruption,
// opening the database twice applies the pending migration once and changes
// nothing on the second open.
func TestInterruptedMigrationRerunIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	db := openV1Database(t, path)
	seedV1Data(t, db, time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC))
	if err := db.Close(); err != nil {
		t.Fatalf("Close v1 database: %v", err)
	}

	interruptMigrationAfter(t, 2, 3)
	if _, err := Open(path); !errors.Is(err, errInjectedMigrationFailure) {
		t.Fatalf("Open error = %v, want injected migration failure", err)
	}
	testMigrateAfterStatement = nil

	first, err := Open(path)
	if err != nil {
		t.Fatalf("first Open after interruption: %v", err)
	}
	firstSignature := schemaSignature(t, first.ReadDB())
	firstVersions := appliedVersions(t, first)
	firstAppliedAt := appliedAtByVersion(t, first.ReadDB())
	firstRows := countRows(t, first, "transitions")
	if err := first.Close(); err != nil {
		t.Fatalf("Close first Open: %v", err)
	}

	second, err := Open(path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer second.Close()

	if got := schemaSignature(t, second.ReadDB()); !slices.Equal(got, firstSignature) {
		t.Errorf("schema changed on rerun:\n got %v\nwant %v", got, firstSignature)
	}
	if got := appliedVersions(t, second); !slices.Equal(got, firstVersions) || !slices.Equal(got, allMigrationVersions()) {
		t.Errorf("versions after rerun = %v, want %v", got, allMigrationVersions())
	}
	if got := appliedAtByVersion(t, second.ReadDB()); !mapsEqual(got, firstAppliedAt) {
		t.Errorf("applied_at changed on rerun: got %v, want %v", got, firstAppliedAt)
	}
	if got := countRows(t, second, "schema_migrations"); got != len(schemaMigrations) {
		t.Errorf("schema_migrations rows = %d, want %d (no duplicate version rows)", got, len(schemaMigrations))
	}
	if got := countRows(t, second, "transitions"); got != firstRows {
		t.Errorf("transitions rows = %d, want %d", got, firstRows)
	}
}

// TestUnknownFutureSchemaVersionRejected covers §8.4: a schema version this
// binary does not know is an error, and the failed Open must not delete or
// rewrite the newer version row.
func TestUnknownFutureSchemaVersionRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	seedV1Data(t, db, time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC))
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	raw := openRawPool(t, path, false)
	if _, err := raw.ExecContext(context.Background(),
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		99, "2099-01-01T00:00:00Z"); err != nil {
		t.Fatalf("insert future migration version: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw write pool: %v", err)
	}

	_, err = Open(path)
	if err == nil {
		t.Fatal("Open accepted an unknown future schema version")
	}
	if !strings.Contains(err.Error(), "99") {
		t.Errorf("Open error = %v, want it to name version 99", err)
	}

	pool := openRawPool(t, path, true)
	versions := rawInts(t, pool, `SELECT version FROM schema_migrations ORDER BY version`)
	wantVersions := append(allMigrationVersions(), 99)
	if !slices.Equal(versions, wantVersions) {
		t.Errorf("versions after rejected Open = %v, want %v (never silently downgraded)", versions, wantVersions)
	}
	if n := countRowsRaw(t, pool, "transitions"); n != 1 {
		t.Errorf("transitions rows = %d, want 1: a rejected Open must not touch data", n)
	}
}

func appliedVersions(t *testing.T, db *DB) []int {
	t.Helper()
	return rawInts(t, db.ReadDB(), `SELECT version FROM schema_migrations ORDER BY version`)
}

// allMigrationVersions returns every known migration version in application
// order: what schema_migrations holds after a database is fully migrated.
func allMigrationVersions() []int {
	out := make([]int, len(schemaMigrations))
	for i, m := range schemaMigrations {
		out[i] = m.version
	}
	return out
}

func countRowsRaw(t *testing.T, pool *sql.DB, table string) int {
	t.Helper()
	counts := rawInts(t, pool, `SELECT count(*) FROM `+table)
	if len(counts) != 1 {
		t.Fatalf("count %s returned %d rows, want 1", table, len(counts))
	}
	return counts[0]
}

func mapsEqual(a, b map[int]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
