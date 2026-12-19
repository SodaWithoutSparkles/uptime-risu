// Package store owns the SQLite database: its schema, its migrations, the
// single-writer goroutine and the read-only connection pool.
//
// # Single writer (§8.4)
//
// SQLite allows exactly one writer at a time. Every write in this process is
// funnelled through a single batching writer goroutine that owns the write
// connection: a caller enqueues a function with write, and the goroutine runs
// that function on its own connection, inside one transaction. History queries
// run on separate read-only connections obtained from ReadDB. No other code
// writes to the database directly — not even the migration runner, which is
// applied through the same seam once the goroutine is up (see Open).
//
// # WAL
//
// The database is opened in WAL mode so that readers never block the writer.
// Every connection, write and read, is opened with the same pragmas
// (journal_mode=WAL, busy_timeout=5000, foreign_keys=ON, synchronous=NORMAL);
// see dsn.
//
// # Timestamps
//
// Every timestamp this package stores is RFC 3339 in UTC, second precision
// (§10.1); FormatTime is the single formatter and ParseTime its inverse. The
// reading itself comes from the injected clock (D23) — this package never calls
// time.Now(), so migration and retention bookkeeping are deterministic in tests.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"

	_ "modernc.org/sqlite" // the "sqlite" driver, pure Go (no cgo)
)

// ErrClosed is returned by write after Close.
var ErrClosed = errors.New("store: database is closed")

const (
	// openTimeout bounds the connection ping performed by Open.
	openTimeout = 10 * time.Second
	// busyTimeoutMS is the SQLite busy timeout for every connection. With a
	// single writer (§8.4) contention should be rare; the timeout exists so a
	// reader or a checkpoint never fails spuriously.
	busyTimeoutMS = 5000
	// readConns bounds the read-only pool. History queries are served from
	// here, never from the writer's connection.
	readConns = 4
)

// DB is a handle on one risu database: one write connection owned by the
// writer goroutine, plus a read-only pool for queries.
//
// DB is safe for concurrent use. Writes serialise behind writeCh; reads run in
// parallel on the read pool.
type DB struct {
	// wdb is the write pool. MaxOpenConns is 1, so the writer goroutine's
	// connection is the only writer this process has.
	wdb *sql.DB
	// rdb is the read-only pool behind ReadDB.
	rdb *sql.DB

	// clk is the injected time source (D23). Every timestamp this package
	// creates — currently schema_migrations.applied_at — is read from here.
	clk clock.Clock

	writeCh chan *writeRequest

	mu      sync.RWMutex // guards closed against concurrent enqueues
	closed  bool
	done    chan struct{}
	wg      sync.WaitGroup
	closeMu sync.Mutex
	closeEr error

	// testAfterCommit is a test seam: when non-nil it runs on the writer
	// goroutine after a transaction commits and before the request's result is
	// delivered. Tests use it to cancel a request's context in exactly the
	// window where the commit has happened but the caller has not observed the
	// outcome yet (§3.2, §10.3). It is nil in production.
	testAfterCommit func()
}

// writeRequest is one queued write: fn is applied by the writer goroutine on
// its own connection, inside one transaction.
type writeRequest struct {
	ctx  context.Context
	fn   func(ctx context.Context, tx *sql.Tx) error
	done chan struct{}
	err  error
}

// dsn builds the SQLite URI for path. readOnly connections are opened with
// mode=ro; the pragmas are identical on both, so a connection is never
// accidentally left with the defaults.
func dsn(path string, readOnly bool) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := url.Values{}
	q.Set("_busy_timeout", strconv.Itoa(busyTimeoutMS))
	q.Set("_foreign_keys", "ON")
	q.Set("_synchronous", "NORMAL")
	if readOnly {
		// mode is SQLite's own URI parameter, not a driver one.
		q.Set("mode", "ro")
	} else {
		// WAL is persistent in the database file; setting it on the writer is
		// what converts the file, and it must happen before the first write.
		q.Set("_journal_mode", "WAL")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// Open creates or opens the database at path, sets the pragmas, starts the
// single writer goroutine and applies any pending migrations.
//
// The parent directory must exist; Open never creates directories.
//
// Open is OpenWithClock with the real clock; use OpenWithClock for a
// deterministic one.
func Open(path string) (*DB, error) { return OpenWithClock(path, clock.Real()) }

// OpenWithClock is Open with an injectable time source (D23). Every timestamp
// the store creates comes from clk — schema_migrations.applied_at included — so
// a test can prove which clock was used instead of observing the machine's.
func OpenWithClock(path string, clk clock.Clock) (*DB, error) {
	if clk == nil {
		return nil, errors.New("store: nil clock")
	}
	if path == "" {
		return nil, errors.New("store: empty database path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("store: resolve %q: %w", path, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), openTimeout)
	defer cancel()

	wdb, err := openPool(ctx, dsn(abs, false), 1)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", abs, err)
	}

	db := &DB{
		wdb:     wdb,
		clk:     clk,
		writeCh: make(chan *writeRequest),
		done:    make(chan struct{}),
	}
	db.wg.Add(1)
	go db.writer()

	// Migrations are a write like any other, so they go through the seam
	// (§8.4). They run before any other caller can reach the DB.
	if err := db.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}

	rdb, err := openPool(ctx, dsn(abs, true), readConns)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("store: open read pool for %s: %w", abs, err)
	}
	db.rdb = rdb

	return db, nil
}

func openPool(ctx context.Context, dsn string, maxConns int) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	db.SetConnMaxLifetime(0)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Close stops the writer goroutine, closes the read pool and closes the
// database. It is idempotent: later calls return the first result.
func (db *DB) Close() error {
	db.closeMu.Lock()
	defer db.closeMu.Unlock()

	// Taking the write lock waits for every in-flight enqueue to be admitted;
	// afterwards no sender can enter the channel, so the writer is free to
	// drain and exit.
	db.mu.Lock()
	if db.closed {
		db.mu.Unlock()
		return db.closeEr
	}
	db.closed = true
	close(db.done)
	db.mu.Unlock()

	db.wg.Wait()

	var errs []error
	if db.rdb != nil {
		errs = append(errs, db.rdb.Close())
	}
	if db.wdb != nil {
		errs = append(errs, db.wdb.Close())
	}
	db.closeEr = errors.Join(errs...)
	return db.closeEr
}

// ReadDB returns the read-only connection pool: history and metadata queries
// run here, never on the writer's connection (§8.4). The pool is opened with
// mode=ro, so a write attempted through it fails with SQLITE_READONLY.
//
// ReadDB must not be used after Close.
func (db *DB) ReadDB() *sql.DB { return db.rdb }

// ConfigGeneration reads the global configuration generation counter (§6.6).
// It is a single counter for the whole process, not one per resource.
func (db *DB) ConfigGeneration(ctx context.Context) (int64, error) {
	gen, _, _, err := db.ConfigState(ctx)
	return gen, err
}

// ConfigState reads the configuration generation and, when present, the
// fingerprint of the configuration it was applied from (D-REL).
//
// hasFingerprint is false for a database written before the reload phase (the
// row is absent, not empty) and for one whose generation was written by
// SetConfigGeneration alone. That distinction is what lets a boot tell an
// upgrade apart from a changed configuration: an upgrade adopts the current
// fingerprint without bumping the generation, while a differing fingerprint is
// a real configuration change.
func (db *DB) ConfigState(ctx context.Context) (generation int64, fingerprint string, hasFingerprint bool, err error) {
	rows, err := db.rdb.QueryContext(ctx,
		`SELECT key, value FROM metadata WHERE key IN (?, ?)`,
		keyConfigGeneration, keyConfigFingerprint)
	if err != nil {
		return 0, "", false, fmt.Errorf("store: read config state: %w", err)
	}
	defer rows.Close()

	var raw string
	var hasGeneration bool
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return 0, "", false, fmt.Errorf("store: read config state: %w", err)
		}
		switch key {
		case keyConfigGeneration:
			raw, hasGeneration = value, true
		case keyConfigFingerprint:
			fingerprint, hasFingerprint = value, true
		}
	}
	if err := rows.Err(); err != nil {
		return 0, "", false, fmt.Errorf("store: read config state: %w", err)
	}
	if !hasGeneration {
		return 0, "", false, errors.New("store: read config state: metadata has no config_generation row")
	}
	generation, err = strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, "", false, fmt.Errorf("store: config_generation %q is not an integer: %w", raw, err)
	}
	return generation, fingerprint, hasFingerprint, nil
}

// ConfigGenerationBoundary reads the start of the semantic generation currently
// in force (D11.2): the instant it started and the insertion watermark — the
// largest results.id that existed at that instant, 0 when none did — and whether
// a boundary has been recorded.
//
// The two rows are written together by SetConfigStateStarted and are only
// usable as a pair, so a boundary with either half missing reads as absent. That
// absence is meaningful and must not be confused with the zero instant: boot
// treats it as "boundary unknown", stamps itself as the boundary, and starts the
// restored hysteresis counters at zero exactly once. A hand-written zero
// timestamp also reads as absent — no generation starts at the zero instant —
// while an unparseable value is an error, like every other stored timestamp.
func (db *DB) ConfigGenerationBoundary(ctx context.Context) (startedAt time.Time, resultID int64, ok bool, err error) {
	rows, err := db.rdb.QueryContext(ctx,
		`SELECT key, value FROM metadata WHERE key IN (?, ?)`,
		keyConfigGenerationStartedAt, keyConfigGenerationResultID)
	if err != nil {
		return time.Time{}, 0, false, fmt.Errorf("store: read config generation boundary: %w", err)
	}
	defer rows.Close()

	var startedRaw, resultRaw string
	var hasStarted, hasResult bool
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return time.Time{}, 0, false, fmt.Errorf("store: read config generation boundary: %w", err)
		}
		switch key {
		case keyConfigGenerationStartedAt:
			startedRaw, hasStarted = value, true
		case keyConfigGenerationResultID:
			resultRaw, hasResult = value, true
		}
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, 0, false, fmt.Errorf("store: read config generation boundary: %w", err)
	}
	if !hasStarted || !hasResult {
		// Not a boundary this release wrote: a pre-D11.2 database, or one whose
		// write was interrupted before the pair existed.
		return time.Time{}, 0, false, nil
	}

	startedAt, err = ParseTime(startedRaw)
	if err != nil {
		return time.Time{}, 0, false, err
	}
	if startedAt.IsZero() {
		return time.Time{}, 0, false, nil
	}
	resultID, err = strconv.ParseInt(resultRaw, 10, 64)
	if err != nil {
		return time.Time{}, 0, false, fmt.Errorf("store: config_generation_result_id %q is not an integer: %w", resultRaw, err)
	}
	if resultID < 0 {
		return time.Time{}, 0, false, fmt.Errorf("store: config_generation_result_id %d is negative", resultID)
	}
	return startedAt, resultID, true, nil
}

// SchemaVersion reports the highest applied migration version, or 0 for a
// database with no migrations applied.
func (db *DB) SchemaVersion(ctx context.Context) (int, error) {
	var version int
	err := db.rdb.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version)
	if err != nil {
		return 0, fmt.Errorf("store: read schema version: %w", err)
	}
	return version, nil
}

// write enqueues fn on the single writer goroutine and waits for it to commit.
// fn runs inside one transaction: either all of its statements are applied or
// none are.
//
// It is unexported on purpose: all SQL lives in this package, so this is the
// only place where a write can be composed, and there is no second code path
// into the database that could bypass the writer.
//
// fn must not block on other database work (calling back into write would
// deadlock: there is exactly one writer goroutine).
//
// Once the request has been handed to the writer, its outcome is authoritative:
// write waits for the transaction to finish and returns the writer's result,
// never ctx.Err(). The return value and the committed state therefore agree by
// construction (§3.2, §10.3): a caller that is told the write failed is looking
// at state where it did not commit, and a caller that is told it succeeded is
// looking at state where it did. Only a select that did not send a request may
// report ctx.Err() — then the request was never queued and could not commit.
func (db *DB) write(ctx context.Context, fn func(ctx context.Context, tx *sql.Tx) error) error {
	req := &writeRequest{ctx: ctx, fn: fn, done: make(chan struct{})}

	// The read lock keeps Close from closing done while a request is in flight,
	// and the writer goroutine lives until done is closed, so the send always
	// completes.
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.closed {
		return ErrClosed
	}

	select {
	case db.writeCh <- req:
		// Enqueued: the writer owns the outcome now. Waiting unconditionally,
		// with no ctx.Done case, is what prevents a committed write from being
		// reported as a cancellation when both channels became ready at once.
		<-req.done
		return req.err
	case <-ctx.Done():
		// Not enqueued — and the send and this case are mutually exclusive —
		// so no transaction can have been started for this request.
		return ctx.Err()
	}
}

// writer is the only goroutine that ever writes to the database (§8.4). It
// applies queued requests one after another on wdb.
//
// Each request gets its own transaction: requests come from independent
// producers, and draining several of them into one transaction would make them
// share a rollback. Batching here means back-to-back writes on one connection
// with no contention, which is what SQLite's single-writer rule needs; the
// coalescing of several requests into one transaction is a later optimisation
// and must not change request independence when it lands.
func (db *DB) writer() {
	defer db.wg.Done()
	for {
		select {
		case req := <-db.writeCh:
			db.apply(req)
		case <-db.done:
			return
		}
	}
}

func (db *DB) apply(req *writeRequest) {
	defer close(req.done)

	tx, err := db.wdb.BeginTx(req.ctx, nil)
	if err != nil {
		req.err = fmt.Errorf("store: begin write: %w", err)
		return
	}
	if err := req.fn(req.ctx, tx); err != nil {
		// Best effort: a rollback failure must not mask the write error.
		_ = tx.Rollback()
		req.err = err // fn describes its own failure; do not wrap it twice
		return
	}
	if err := tx.Commit(); err != nil {
		req.err = fmt.Errorf("store: commit write: %w", err)
		return
	}
	// The commit is durable from this point: the caller must be told it
	// succeeded even if its context is cancelled before it observes done.
	if db.testAfterCommit != nil {
		db.testAfterCommit()
	}
}
