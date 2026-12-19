package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

func openTempDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "risu.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return db
}

// schemaNames lists the objects of one sqlite_master type.
func schemaNames(t *testing.T, db *DB, typ string) map[string]bool {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(),
		`SELECT name FROM sqlite_master WHERE type = ?`, typ)
	if err != nil {
		t.Fatalf("query sqlite_master: %v", err)
	}
	defer rows.Close()

	got := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan sqlite_master: %v", err)
		}
		got[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate sqlite_master: %v", err)
	}
	return got
}

func schemaDDL(t *testing.T, db *DB, typ, name string) string {
	t.Helper()
	var ddl sql.NullString
	err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT sql FROM sqlite_master WHERE type = ? AND name = ?`, typ, name).Scan(&ddl)
	if err != nil {
		t.Fatalf("read DDL of %s %s: %v", typ, name, err)
	}
	return ddl.String
}

// columns returns the column names of table in declaration order.
func columns(t *testing.T, db *DB, table string) []string {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(),
		`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatalf("table_info(%s): %v", table, err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table_info(%s): %v", table, err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table_info(%s): %v", table, err)
	}
	return names
}

// rowQuerier is satisfied by *sql.DB and *sql.Conn.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func pragmaInt(t *testing.T, pool rowQuerier, name string) int64 {
	t.Helper()
	var value int64
	if err := pool.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&value); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return value
}

func pragmaText(t *testing.T, pool rowQuerier, name string) string {
	t.Helper()
	var value string
	if err := pool.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&value); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return value
}

// insertTransition appends one check transition and returns its ID, which is
// the SSE event ID (§6.6).
func insertTransition(t *testing.T, db *DB, resourceID string, at time.Time) int64 {
	t.Helper()
	var id int64
	err := db.write(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO transitions
				(resource_kind, resource_id, from_state, to_state, at, config_generation, cause)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			string(model.KindMonitor), resourceID, nil, string(model.StateUp),
			at.UTC().Format(time.RFC3339), 0, string(model.CauseCheck))
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		t.Fatalf("insert transition: %v", err)
	}
	return id
}

func countRows(t *testing.T, db *DB, table string) int {
	t.Helper()
	var n int
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// 1. Open on a fresh path creates every table and index of §8.1.
func TestOpenCreatesSchema(t *testing.T) {
	db := openTempDB(t)

	tables := schemaNames(t, db, "table")
	for _, want := range []string{
		"transitions", "state_intervals", "results", "incidents",
		"notification_jobs", "rollups", "metadata", "schema_migrations",
	} {
		if !tables[want] {
			t.Errorf("table %q missing (have %v)", want, keys(tables))
		}
	}

	indexes := schemaNames(t, db, "index")
	for _, want := range []string{
		"transitions_resource_idx",
		"state_intervals_resource_start_idx",
		"state_intervals_open_uq",
		"results_monitor_at_idx",
		"incidents_resource_opened_idx",
	} {
		if !indexes[want] {
			t.Errorf("index %q missing (have %v)", want, keys(indexes))
		}
	}

	// The unified transition table must carry exactly the §6.6 columns, in
	// order, so both resource kinds and the SSE event ID are representable.
	wantTransitions := []string{
		"id", "resource_kind", "resource_id", "from_state", "to_state",
		"at", "config_generation", "cause",
	}
	if got := columns(t, db, "transitions"); !equal(got, wantTransitions) {
		t.Errorf("transitions columns = %v, want %v", got, wantTransitions)
	}
	wantIntervals := []string{
		"id", "resource_kind", "resource_id", "state", "start_at", "end_at",
		"config_generation",
	}
	if got := columns(t, db, "state_intervals"); !equal(got, wantIntervals) {
		t.Errorf("state_intervals columns = %v, want %v", got, wantIntervals)
	}

	// The open-interval guard must be a *partial unique* index (§8.1).
	openIdx := schemaDDL(t, db, "index", "state_intervals_open_uq")
	if !strings.Contains(openIdx, "UNIQUE") || !strings.Contains(openIdx, "WHERE end_at IS NULL") {
		t.Errorf("state_intervals_open_uq is not a partial unique index: %s", openIdx)
	}

	assertSeededMetadata(t, db)
}

func assertSeededMetadata(t *testing.T, db *DB) {
	t.Helper()
	want := []string{"config_generation", keyLegacyJobDiagnosticID, keyLegacyResultDiagnosticID, "replay_floor"}
	if got := rawStrings(t, db.ReadDB(), "SELECT key FROM metadata ORDER BY key"); !equal(got, want) {
		t.Errorf("metadata keys = %v, want %v", got, want)
	}
}

// 2. Reopening an up-to-date database neither errors nor re-applies anything.
func TestReopenIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	ctx := context.Background()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	first, err := db.SchemaVersion(ctx)
	if err != nil {
		t.Fatalf("SchemaVersion: %v", err)
	}
	if first != len(schemaMigrations) {
		t.Fatalf("SchemaVersion = %d, want %d", first, len(schemaMigrations))
	}
	var appliedAt string
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = 1`).Scan(&appliedAt); err != nil {
		t.Fatalf("read applied_at: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db.Close()

	second, err := db.SchemaVersion(ctx)
	if err != nil {
		t.Fatalf("SchemaVersion after reopen: %v", err)
	}
	if second != first {
		t.Errorf("SchemaVersion after reopen = %d, want %d", second, first)
	}
	if n := countRows(t, db, "schema_migrations"); n != len(schemaMigrations) {
		t.Errorf("schema_migrations rows = %d, want %d (migration re-applied?)", n, len(schemaMigrations))
	}
	var appliedAtAgain string
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT applied_at FROM schema_migrations WHERE version = 1`).Scan(&appliedAtAgain); err != nil {
		t.Fatalf("read applied_at after reopen: %v", err)
	}
	if appliedAtAgain != appliedAt {
		t.Errorf("applied_at changed on reopen: %q -> %q", appliedAt, appliedAtAgain)
	}
	// The seed inserts must not run twice either.
	assertSeededMetadata(t, db)
}

// 3. Every connection carries the §8.4 pragmas.
func TestPragmasEffective(t *testing.T) {
	db := openTempDB(t)

	pools := []struct {
		name string
		pool *sql.DB
	}{
		{"writer", db.wdb},
		{"reader", db.ReadDB()},
	}
	for _, p := range pools {
		if got := strings.ToLower(pragmaText(t, p.pool, "journal_mode")); got != "wal" {
			t.Errorf("%s journal_mode = %q, want wal", p.name, got)
		}
		if got := pragmaInt(t, p.pool, "foreign_keys"); got != 1 {
			t.Errorf("%s foreign_keys = %d, want 1", p.name, got)
		}
		if got := pragmaInt(t, p.pool, "busy_timeout"); got != busyTimeoutMS {
			t.Errorf("%s busy_timeout = %d, want %d", p.name, got, busyTimeoutMS)
		}
		if got := pragmaInt(t, p.pool, "synchronous"); got != 1 { // 1 = NORMAL
			t.Errorf("%s synchronous = %d, want 1 (NORMAL)", p.name, got)
		}
	}

	// The read pool is genuinely read-only (§8.4): the writer's connection is
	// the only one that can change the database.
	if _, err := db.ReadDB().ExecContext(context.Background(),
		`INSERT INTO metadata (key, value) VALUES ('rogue', '1')`); err == nil {
		t.Error("read pool accepted a write")
	}

	// Every connection in the pool, not just the first, carries the pragmas.
	// foreign_keys is connection-scoped, so a lazily opened connection that
	// missed the DSN pragmas would be invisible to a single-connection check.
	// The pool holds readConns connections, so this also proves the pool is
	// that large — and they are all released again, or the next caller would
	// wait forever for a free connection.
	conns := make([]*sql.Conn, 0, readConns)
	for i := 0; i < readConns; i++ {
		conn, err := db.ReadDB().Conn(context.Background())
		if err != nil {
			t.Fatalf("read pool Conn %d: %v", i, err)
		}
		conns = append(conns, conn)
		if got := pragmaInt(t, conn, "foreign_keys"); got != 1 {
			t.Errorf("read pool connection %d foreign_keys = %d, want 1", i, got)
		}
	}
	for i, conn := range conns {
		if err := conn.Close(); err != nil {
			t.Errorf("close read connection %d: %v", i, err)
		}
	}
	if err := db.ReadDB().PingContext(context.Background()); err != nil {
		t.Errorf("read pool unusable after all connections were returned: %v", err)
	}
}

// 4. AUTOINCREMENT, and the D14 guarantee: event IDs are never reused, even
// after retention empties the table (§6.6, §10.3).
func TestTransitionsAutoincrementNoReuse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	ctx := context.Background()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ddl := schemaDDL(t, db, "table", "transitions")
	if !strings.Contains(strings.ToUpper(ddl), "AUTOINCREMENT") {
		t.Fatalf("transitions.id is not AUTOINCREMENT: %s", ddl)
	}

	at := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	var maxID int64
	for i := 0; i < 3; i++ {
		if id := insertTransition(t, db, "api", at.Add(time.Duration(i)*time.Second)); id > maxID {
			maxID = id
		}
	}

	// Retention empties the table (§8.2). With a bare rowid the next ID would
	// restart at 1 and reuse IDs a client has already seen.
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM transitions`)
		return err
	}); err != nil {
		t.Fatalf("delete all transitions: %v", err)
	}
	if n := countRows(t, db, "transitions"); n != 0 {
		t.Fatalf("transitions rows after delete = %d, want 0", n)
	}

	after := insertTransition(t, db, "api", at.Add(time.Minute))
	if after <= maxID {
		t.Errorf("reused event ID after retention: got %d, previous max %d", after, maxID)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// The guarantee must also hold across a restart.
	db, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db.Close()
	if again := insertTransition(t, db, "api", at.Add(2*time.Minute)); again <= after {
		t.Errorf("event ID after restart = %d, want > %d", again, after)
	}
}

// 5. At most one open interval per resource (§8.1).
func TestOneOpenIntervalPerResource(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()

	insert := func(kind model.ResourceKind, id, state string, end any) error {
		return db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx,
				`INSERT INTO state_intervals
					(resource_kind, resource_id, state, start_at, end_at, config_generation)
				 VALUES (?, ?, ?, ?, ?, ?)`,
				string(kind), id, state, "2026-10-18T12:00:00Z", end, 0)
			return err
		})
	}

	if err := insert(model.KindMonitor, "api", string(model.StateUp), nil); err != nil {
		t.Fatalf("first open interval: %v", err)
	}
	if err := insert(model.KindMonitor, "api", string(model.StateDown), nil); err == nil {
		t.Error("second open interval for the same resource was accepted")
	}

	// A different resource, and the same ID under the other kind, are
	// independent resources.
	if err := insert(model.KindMonitor, "web", string(model.StateUp), nil); err != nil {
		t.Errorf("open interval for another resource: %v", err)
	}
	if err := insert(model.KindGroup, "api", string(model.StateUp), nil); err != nil {
		t.Errorf("open interval for another kind: %v", err)
	}

	// Closing the first interval frees the resource for a new open one.
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE state_intervals SET end_at = ? WHERE resource_id = ? AND end_at IS NULL`,
			"2026-10-18T12:05:00Z", "api")
		return err
	}); err != nil {
		t.Fatalf("close interval: %v", err)
	}
	if err := insert(model.KindMonitor, "api", string(model.StateDown), nil); err != nil {
		t.Errorf("open interval after closing the previous one: %v", err)
	}
}

// 6. config_generation round-trips through metadata (§6.6).
func TestConfigGenerationRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	ctx := context.Background()

	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	gen, err := db.ConfigGeneration(ctx)
	if err != nil {
		t.Fatalf("ConfigGeneration: %v", err)
	}
	if gen != 0 {
		t.Errorf("fresh config_generation = %d, want 0", gen)
	}

	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE metadata SET value = ? WHERE key = ?`, "7", keyConfigGeneration)
		return err
	}); err != nil {
		t.Fatalf("bump config_generation: %v", err)
	}
	if gen, err = db.ConfigGeneration(ctx); err != nil || gen != 7 {
		t.Fatalf("ConfigGeneration = %d (%v), want 7", gen, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// It is durable across restarts: the generation is what dates observed
	// history, so it must survive a restart (§6.6).
	db, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db.Close()
	if gen, err = db.ConfigGeneration(ctx); err != nil || gen != 7 {
		t.Fatalf("config_generation after reopen = %d (%v), want 7", gen, err)
	}
}

// 7. The single-writer seam: queued writes are applied, a failed write rolls
// back, concurrent writers serialise, Close is idempotent, later writes are
// refused and no goroutine is left behind (§8.4).
func TestWriterSeam(t *testing.T) {
	before := runtime.NumGoroutine()

	db, err := Open(filepath.Join(t.TempDir(), "risu.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()

	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO metadata (key, value) VALUES ('seam', 'applied')`)
		return err
	}); err != nil {
		t.Fatalf("write: %v", err)
	}
	var value string
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT value FROM metadata WHERE key = 'seam'`).Scan(&value); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if value != "applied" {
		t.Errorf("value = %q, want %q", value, "applied")
	}

	// A failing write must leave nothing behind: the update before the
	// conflicting insert must be rolled back.
	if err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE metadata SET value = '99' WHERE key = ?`, keyConfigGeneration); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO metadata (key, value) VALUES ('seam', 'dup')`)
		return err
	}); err == nil {
		t.Fatal("duplicate primary key write unexpectedly succeeded")
	}
	if gen, err := db.ConfigGeneration(ctx); err != nil || gen != 0 {
		t.Errorf("failed write was not rolled back: config_generation = %d (%v), want 0", gen, err)
	}

	// Concurrent producers all funnel through the one writer goroutine.
	const writers = 32
	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx,
					`INSERT INTO results (monitor_id, at, latency_ms, result_class, ok, error, metadata)
					 VALUES (?, ?, ?, ?, ?, ?, ?)`,
					"api", "2026-10-18T12:00:00Z", 12, string(model.ResultOK), 1, nil, nil)
				return err
			})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent write %d: %v", i, err)
		}
	}
	if n := countRows(t, db, "results"); n != writers {
		t.Errorf("results rows = %d, want %d", n, writers)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := db.write(ctx, func(context.Context, *sql.Tx) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Errorf("write after Close = %v, want ErrClosed", err)
	}
	waitNoGoroutineLeak(t, before)
}

// TestWriteCanceledAfterEnqueueReportsCommittedWrite covers the split-brain
// failure mode of §3.2/§10.3: a request that reached the writer and committed
// must be reported as success even if its context is cancelled before the caller
// observes the result. The test seam fires in exactly that window — after the
// transaction commits, before req.done is closed — so the race is deterministic
// rather than timing-dependent.
//
// The invariant asserted is the plain one: the returned error and the committed
// state never disagree.
func TestWriteCanceledAfterEnqueueReportsCommittedWrite(t *testing.T) {
	db := openTempDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db.testAfterCommit = cancel
	defer func() { db.testAfterCommit = nil }()

	err := db.write(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(txCtx,
			`INSERT INTO metadata (key, value) VALUES ('raced', 'committed')`)
		return err
	})
	if err != nil {
		t.Fatalf("write returned %v, want nil: the request was enqueued and its transaction committed", err)
	}
	if ctx.Err() == nil {
		t.Fatal("test did not cancel the context: the race was not exercised")
	}

	var value string
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT value FROM metadata WHERE key = 'raced'`).Scan(&value); err != nil {
		t.Fatalf("committed row is missing: %v", err)
	}
	if value != "committed" {
		t.Errorf("value = %q, want %q", value, "committed")
	}
}

// TestWriteCanceledBeforeEnqueueReturnsContextError covers the other half of the
// invariant: a request that was never handed to the writer may report
// context.Canceled, and it must leave no row behind. The writer is held inside a
// previous transaction, so the send cannot be selected — the cancellation case
// is the only ready one, deterministically.
func TestWriteCanceledBeforeEnqueueReturnsContextError(t *testing.T) {
	db := openTempDB(t)

	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	// Registered after openTempDB's cleanup, so it runs first: a failing
	// assertion must not leave the writer blocked and Close waiting on it.
	t.Cleanup(unblock)
	blocked := make(chan error, 1)
	go func() {
		blocked <- db.write(context.Background(), func(context.Context, *sql.Tx) error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started // the writer is now busy and cannot receive another request

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := db.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO metadata (key, value) VALUES ('raced', 'cancelled')`)
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("write returned %v, want context.Canceled: the request was never enqueued", err)
	}

	unblock()
	if err := <-blocked; err != nil {
		t.Fatalf("blocking write: %v", err)
	}

	assertSeededMetadata(t, db)
}

func waitNoGoroutineLeak(t *testing.T, before int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := runtime.NumGoroutine()
		if got <= before {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutine leak: %d before Open, %d after Close", before, got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
