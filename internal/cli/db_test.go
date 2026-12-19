package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// dbBase is the origin of the transition history the rebuild tests seed.
var dbBase = time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)

// seedDBHistory writes transitions through ApplyTransition, so the interval
// table is built by the same path the daemon uses (D-RBI).
func seedDBHistory(t *testing.T, db *store.DB) {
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
		{time.Minute, model.KindMonitor, "api", model.StateUp, model.StateDown, 2},
		{2 * time.Minute, model.KindGroup, "core", model.StateUp, model.StateDegraded, 2},
	}
	for _, ev := range events {
		if _, err := db.ApplyTransition(context.Background(), model.Transition{
			ResourceKind:     ev.kind,
			ResourceID:       ev.id,
			FromState:        ev.from,
			ToState:          ev.to,
			At:               dbBase.Add(ev.offset),
			ConfigGeneration: ev.gen,
			Cause:            model.CauseCheck,
		}); err != nil {
			t.Fatalf("ApplyTransition(%s %s %s->%s): %v", ev.kind, ev.id, ev.from, ev.to, err)
		}
	}
}

// dbIntervalRows renders the interval table as comparable strings. The row id is
// excluded: a rebuild may renumber rows without changing their content.
func dbIntervalRows(t *testing.T, db *store.DB) []string {
	t.Helper()

	rows, err := db.ReadDB().QueryContext(context.Background(), `
		SELECT resource_kind, resource_id, state, start_at,
		       COALESCE(end_at, ''), config_generation
		  FROM state_intervals
		 ORDER BY resource_kind, resource_id, start_at, end_at, state, config_generation`)
	if err != nil {
		t.Fatalf("query state_intervals: %v", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var kind, id, state, start, end string
		var gen int64
		if err := rows.Scan(&kind, &id, &state, &start, &end, &gen); err != nil {
			t.Fatalf("scan state_intervals: %v", err)
		}
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%s|%d", kind, id, state, start, end, gen))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate state_intervals: %v", err)
	}
	return out
}

// deleteIntervals removes every interval row through a plain connection: the
// store's own writer is unexported, and a rebuild test has to start from the
// loss the operator is recovering from.
func deleteIntervals(t *testing.T, path string) {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM state_intervals`); err != nil {
		t.Fatalf("delete intervals: %v", err)
	}
}

// seededIntervalCount reads the interval rows for seedDBHistory's resources
// through a read-only connection. A read-only connection proves the database
// was untouched without competing with a running daemon's writer.
func seededIntervalCount(t *testing.T, path string) int {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		t.Fatalf("open %s read-only: %v", path, err)
	}
	defer db.Close()

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM state_intervals WHERE resource_id IN ('api', 'core')`).Scan(&n); err != nil {
		t.Fatalf("count seeded intervals: %v", err)
	}
	return n
}

// TestDbRebuildRefusesWhileDaemonRunning pins Phase 3 action plan 3f: a live
// daemon's lock makes `db rebuild-intervals` refuse with exit 1 and a message
// naming the PID, before it opens the database. The intervals the rebuild would
// recreate stay deleted, which is what "untouched" means here.
func TestDbRebuildRefusesWhileDaemonRunning(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DatabaseFile)

	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	seedDBHistory(t, db)
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// A rebuild would reconstruct these four rows from the transition log, so
	// their continued absence proves the command never ran.
	deleteIntervals(t, path)

	cfgPath := phase3DaemonConfig(t, dir, phase3Target(t))
	ctx, cancel := context.WithCancel(context.Background())
	daemon := launchPhase3Daemon(t, cfgPath, dir, ctx, cancel)
	defer daemon.stop(t)
	waitForAddress(t, daemon.stderr)

	if got := seededIntervalCount(t, path); got != 0 {
		t.Fatalf("precondition: seeded intervals = %d, want 0 after deleteIntervals", got)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"db", "rebuild-intervals", "--data", dir}), ExitFailure, h)

	stderr := h.stderrText()
	if !strings.Contains(stderr, "risud is running") {
		t.Errorf("stderr = %q, want it to name the running daemon", stderr)
	}
	if !strings.Contains(stderr, strconv.Itoa(os.Getpid())) {
		t.Errorf("stderr = %q, want the daemon PID %d", stderr, os.Getpid())
	}
	if out := h.stdoutText(); strings.Contains(out, "rebuilt") {
		t.Errorf("stdout = %q, want no rebuild success line", out)
	}
	if got := seededIntervalCount(t, path); got != 0 {
		t.Errorf("seeded intervals = %d after the refused rebuild, want 0: the database was modified", got)
	}
}

// TestDbRebuildProceedsOnStaleLock: a lock whose PID is not alive describes a
// crashed daemon, so the rebuild proceeds (3f) rather than requiring manual
// cleanup.
func TestDbRebuildProceedsOnStaleLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DatabaseFile)

	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	seedDBHistory(t, db)
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	deleteIntervals(t, path)

	// 2147483647 exceeds Linux's maximum PID, so no process can own it.
	stale := []byte(`{"pid":2147483647,"started_at":"2026-11-13T00:00:00Z"}` + "\n")
	if err := os.WriteFile(filepath.Join(dir, phase3LockFile), stale, 0o600); err != nil {
		t.Fatalf("write stale lock: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"db", "rebuild-intervals", "--data", dir}), ExitOK, h)

	if got, want := h.stdoutText(), "risu: rebuilt 4 intervals across 2 resources\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if got := seededIntervalCount(t, path); got != 4 {
		t.Errorf("seeded intervals = %d after the rebuild, want 4", got)
	}
}

// TestRisuDBRebuildIntervals is the operator path of D-RBI: a seeded database
// with its interval rows deleted is rebuilt from the transition log, and the
// rebuilt rows match the ones ApplyTransition originally wrote.
func TestRisuDBRebuildIntervals(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()
	path := filepath.Join(dir, DatabaseFile)

	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	seedDBHistory(t, db)
	before := dbIntervalRows(t, db)
	if len(before) != 4 {
		t.Fatalf("seeded interval rows = %d, want 4", len(before))
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	deleteIntervals(t, path)

	wantExit(t, risu(h.env, []string{"db", "rebuild-intervals", "--data", dir}), ExitOK, h)
	if got, want := h.stdoutText(), "risu: rebuilt 4 intervals across 2 resources\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}

	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	after := dbIntervalRows(t, reopened)
	if !equalStrings(after, before) {
		t.Errorf("rebuilt rows differ from the transition-derived rows\n before: %v\n after:  %v", before, after)
	}
}

// TestRisuDBRebuildIntervalsUsesConfigDataDir: with no --data and no
// $RISU_DATA, the discovered configuration's risu.data_dir selects the database.
func TestRisuDBRebuildIntervalsUsesConfigDataDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DatabaseFile)

	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	seedDBHistory(t, db)
	before := dbIntervalRows(t, db)
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	deleteIntervals(t, path)

	cfgPath := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(cfgPath, []byte("risu:\n  data_dir: "+dir+"\n"), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"db", "rebuild-intervals", "--config", cfgPath}), ExitOK, h)

	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if after := dbIntervalRows(t, reopened); !equalStrings(after, before) {
		t.Errorf("rebuilt rows differ from the transition-derived rows\n before: %v\n after:  %v", before, after)
	}
}

// TestRisuDBRebuildIntervalsFailsOnUnloadableConfig pins finding 4 for
// `risu db rebuild-intervals`: a configuration file that is found but cannot be
// loaded stops the command before it opens the database. The file may come from
// --config, $RISU_CONFIG or discovery.
func TestRisuDBRebuildIntervalsFailsOnUnloadableConfig(t *testing.T) {
	dir := t.TempDir()
	absent := filepath.Join(dir, "absent.yaml")
	broken := filepath.Join(dir, "broken.yaml")
	if err := os.WriteFile(broken, []byte(malformedConfig), 0o600); err != nil {
		t.Fatalf("write malformed configuration: %v", err)
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, h *harness) (args []string, path string)
	}{
		{"explicit missing", func(t *testing.T, h *harness) ([]string, string) {
			return []string{"--config", absent}, absent
		}},
		{"explicit malformed", func(t *testing.T, h *harness) ([]string, string) {
			return []string{"--config", broken}, broken
		}},
		{"environment missing", func(t *testing.T, h *harness) ([]string, string) {
			h.setenv("RISU_CONFIG", absent)
			return nil, absent
		}},
		{"discovered malformed", func(t *testing.T, h *harness) ([]string, string) {
			path := filepath.Join(h.dir, "risu.yaml")
			if err := os.WriteFile(path, []byte(malformedConfig), 0o600); err != nil {
				t.Fatalf("write discovered configuration: %v", err)
			}
			return nil, path
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			args, path := tc.setup(t, h)

			wantExit(t, risu(h.env, append([]string{"db", "rebuild-intervals"}, args...)), ExitFailure, h)
			wantConfigFailure(t, h, path)
		})
	}
}

// TestRisuDBRebuildIntervalsNoConfigUsesDefaultDataDir: with no configuration
// file anywhere the default data directory is used, as before. The default
// directory's "database" is reported as a directory so the command stops at the
// existence check without opening anything on the host.
func TestRisuDBRebuildIntervalsNoConfigUsesDefaultDataDir(t *testing.T) {
	defaultDB := filepath.Join(DefaultDataDir, DatabaseFile)

	h := newHarness(t)
	h.env.stat = func(path string) (os.FileInfo, error) {
		if path == defaultDB {
			return testFileInfo{dir: true}, nil
		}
		return nil, os.ErrNotExist
	}

	wantExit(t, risu(h.env, []string{"db", "rebuild-intervals"}), ExitFailure, h)
	if got, want := h.stderrText(), "risu: no database at "+defaultDB+"\n"; got != want {
		t.Errorf("stderr = %q, want %q", got, want)
	}
}

// TestRisuDBRebuildIntervalsDataFlagWinsOverBrokenConfig: --data is resolved
// before the configuration, so an unloadable --config is never read.
func TestRisuDBRebuildIntervalsDataFlagWinsOverBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DatabaseFile)

	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	seedDBHistory(t, db)
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	deleteIntervals(t, path)

	broken := filepath.Join(dir, "broken.yaml")
	if err := os.WriteFile(broken, []byte(malformedConfig), 0o600); err != nil {
		t.Fatalf("write malformed configuration: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"db", "rebuild-intervals", "--data", dir, "--config", broken}), ExitOK, h)
	if got, want := h.stdoutText(), "risu: rebuilt 4 intervals across 2 resources\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

// TestRisuDBRebuildIntervalsEnvDataWinsOverBrokenConfig: $RISU_DATA is resolved
// before the configuration, so an unloadable --config is never read.
func TestRisuDBRebuildIntervalsEnvDataWinsOverBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, DatabaseFile)

	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	seedDBHistory(t, db)
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	deleteIntervals(t, path)

	broken := filepath.Join(dir, "broken.yaml")
	if err := os.WriteFile(broken, []byte(malformedConfig), 0o600); err != nil {
		t.Fatalf("write malformed configuration: %v", err)
	}

	h := newHarness(t)
	h.setenv("RISU_DATA", dir)
	wantExit(t, risu(h.env, []string{"db", "rebuild-intervals", "--config", broken}), ExitOK, h)
	if got, want := h.stdoutText(), "risu: rebuilt 4 intervals across 2 resources\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

// TestRisuDBRebuildIntervalsMissingDatabase: the command refuses to create a
// database, because a rebuild of an empty file would silently replace the
// recovery the operator asked for with a success message about nothing.
func TestRisuDBRebuildIntervalsMissingDatabase(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()
	path := filepath.Join(dir, DatabaseFile)

	wantExit(t, risu(h.env, []string{"db", "rebuild-intervals", "--data", dir}), ExitFailure, h)
	if got, want := h.stderrText(), "risu: no database at "+path+"\n"; got != want {
		t.Errorf("stderr = %q, want %q", got, want)
	}
	if got := h.stdoutText(); got != "" {
		t.Errorf("stdout = %q, want nothing", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("database file was created: stat error = %v", err)
	}
}

// TestRisuDBUsageErrors: `db` needs its one subcommand, and the rebuild command
// takes no positional arguments.
func TestRisuDBUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"missing sub":      {"db"},
		"unknown sub":      {"db", "bogus"},
		"stray argument":   {"db", "rebuild-intervals", "extra"},
		"unknown flag":     {"db", "rebuild-intervals", "--bogus"},
		"missing data arg": {"db", "rebuild-intervals", "--data"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risu(h.env, args), ExitUsage, h)
			if h.stderrText() == "" {
				t.Error("stderr is empty, want a usage message")
			}
		})
	}
}

// TestRisuDBHelp: the tree's help lists the new command, and the subcommand's
// own --help is a successful request rather than a usage error.
func TestRisuDBHelp(t *testing.T) {
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"--help"}), ExitOK, h)
	if !strings.Contains(h.stdoutText(), "db rebuild-intervals") {
		t.Errorf("usage = %q, want it to list db rebuild-intervals", h.stdoutText())
	}

	h = newHarness(t)
	wantExit(t, risu(h.env, []string{"db", "rebuild-intervals", "--help"}), ExitOK, h)
	if !strings.Contains(h.stderrText(), "usage: risu db rebuild-intervals") {
		t.Errorf("stderr = %q, want the subcommand usage", h.stderrText())
	}
}

// TestDbRebuildLockBlocksDaemonStart pins the other direction of 3f: while a
// rebuild holds the data directory's advisory lock, starting a daemon on that
// directory must refuse with the same already-running diagnostic. The lock is
// taken directly here, which is the state `risu db rebuild-intervals` holds for
// the duration of its rebuild.
func TestDbRebuildLockBlocksDaemonStart(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatalf("create data directory: %v", err)
	}
	cfgPath := phase3DaemonConfig(t, dir, phase3Target(t))

	lock, err := acquireDaemonLock(dataDir)
	if err != nil {
		t.Fatalf("acquire lock: %v", err)
	}
	defer lock.Release()

	ctx, cancel := context.WithCancel(context.Background())
	daemon := launchPhase3Daemon(t, cfgPath, dataDir, ctx, cancel)

	select {
	case code := <-daemon.code:
		if code != ExitFailure {
			t.Errorf("exit code = %d, want %d; stderr=%q", code, ExitFailure, daemon.stderr.String())
		}
	case <-time.After(10 * time.Second):
		daemon.cancel()
		t.Fatalf("the daemon kept running while the rebuild held the lock; stderr=%q", daemon.stderr.String())
	}

	if stderr := strings.ToLower(daemon.stderr.String()); !strings.Contains(stderr, "already running") {
		t.Errorf("stderr = %q, want a clear already-running message", daemon.stderr.String())
	}
}

// TestDaemonLockReleaseDoesNotRemoveReplacement: Release unlinks the path only
// while it still names the inode the lock holds. If another owner replaced the
// path while this lock was held, Release must not delete their file — the
// replacement document is the live owner's liveness artifact, and removing it
// would leave that owner holding the directory with no PID for operators to
// read.
func TestDaemonLockReleaseDoesNotRemoveReplacement(t *testing.T) {
	dataDir := t.TempDir()
	path := daemonLockPath(dataDir)

	lock, err := acquireDaemonLock(dataDir)
	if err != nil {
		t.Fatalf("acquire lock: %v", err)
	}

	// A successor replaces the path: unlink the inode the lock holds and create
	// a new file at the same name with different content.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove the held path: %v", err)
	}
	const replacement = "replacement owner's document\n"
	if err := os.WriteFile(path, []byte(replacement), 0o600); err != nil {
		t.Fatalf("write the replacement: %v", err)
	}

	lock.Release()

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("replacement was removed by Release: %v", err)
	}
	if string(got) != replacement {
		t.Errorf("replacement content = %q, want %q", got, replacement)
	}

	// Releasing the old inode must still drop its flock, so the path is usable.
	next, err := acquireDaemonLock(dataDir)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	next.Release()
}

// TestDaemonLockConcurrentAcquireHasOneWinner: the advisory lock is the whole
// mutual-exclusion mechanism, so N starters racing one fresh data directory must
// produce exactly one holder and N-1 *LockedError. Run under -race. The losers'
// errors are checked with errors.As because callers (the daemon, the rebuild
// command) branch on *LockedError to print the already-running diagnostic.
func TestDaemonLockConcurrentAcquireHasOneWinner(t *testing.T) {
	const racers = 32
	dataDir := t.TempDir()

	type outcome struct {
		lock *daemonLock
		err  error
	}
	start := make(chan struct{})
	outcomes := make(chan outcome, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lock, err := acquireDaemonLock(dataDir)
			outcomes <- outcome{lock: lock, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(outcomes)

	var winner *daemonLock
	winners := 0
	for out := range outcomes {
		if out.err == nil {
			winners++
			winner = out.lock
			continue
		}
		var locked *LockedError
		if !errors.As(out.err, &locked) {
			t.Errorf("loser error = %v, want *LockedError", out.err)
		}
	}
	if winners != 1 {
		t.Fatalf("winners = %d, want exactly 1 of %d racers", winners, racers)
	}
	if winner == nil {
		t.Fatal("the single winner returned a nil lock")
	}
	if winner.PID != os.Getpid() {
		t.Errorf("winner PID = %d, want %d", winner.PID, os.Getpid())
	}

	winner.Release()

	// The winner's release must free the directory for the next starter.
	fresh, err := acquireDaemonLock(dataDir)
	if err != nil {
		t.Fatalf("acquire after the winner released: %v", err)
	}
	fresh.Release()
}

// TestDaemonLockLeftoverFileIsReacquired: a crash leaves the lock file behind
// with the dead process's document. Acquisition is decided by flock, not by the
// document or the path's existence, so the leftover must be opened, locked and
// overwritten in place rather than refused.
func TestDaemonLockLeftoverFileIsReacquired(t *testing.T) {
	dataDir := t.TempDir()
	path := daemonLockPath(dataDir)

	const leftover = "leftover from a crashed holder: not a lock document\n"
	if err := os.WriteFile(path, []byte(leftover), 0o600); err != nil {
		t.Fatalf("write the leftover lock file: %v", err)
	}

	lock, err := acquireDaemonLock(dataDir)
	if err != nil {
		t.Fatalf("acquire over a leftover lock file: %v", err)
	}
	defer lock.Release()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the lock document: %v", err)
	}
	var doc daemonLock
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("lock document after acquire = %q, want the new holder's JSON: %v", raw, err)
	}
	if doc.PID != os.Getpid() {
		t.Errorf("lock document PID = %d, want %d (raw %q)", doc.PID, os.Getpid(), raw)
	}
	if doc.StartedAt == "" {
		t.Errorf("lock document has no started_at: %q", raw)
	}
}
