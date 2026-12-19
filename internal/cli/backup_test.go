package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// backupSeed creates a live WAL database with three result rows across two
// monitors and a non-zero config generation. The store stays open, so the rows
// are still in the WAL when the backup runs.
func backupSeed(t *testing.T, dataDir string) string {
	t.Helper()
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatalf("create data directory: %v", err)
	}
	path := filepath.Join(dataDir, DatabaseFile)
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("open source database: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	at := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	for i, r := range []store.CheckResult{
		{MonitorID: "api", At: at, LatencyMS: 12, Class: model.ResultOK, OK: true},
		{MonitorID: "api", At: at.Add(time.Second), LatencyMS: 13, Class: model.ResultOK, OK: true},
		{MonitorID: "db", At: at, LatencyMS: 4, Class: model.ResultOK, OK: true},
	} {
		r.At = r.At.Add(time.Duration(i) * time.Minute)
		if err := st.RecordCheck(ctx, r); err != nil {
			t.Fatalf("seed result %d: %v", i, err)
		}
	}
	if err := st.SetConfigGeneration(ctx, 7); err != nil {
		t.Fatalf("seed config generation: %v", err)
	}
	return path
}

// backupOpenReadOnly is an independent read-only opener: mode=ro makes any
// write fail, so the assertions cannot accidentally mutate what they inspect.
func backupOpenReadOnly(t *testing.T, path string) *sql.DB {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("_busy_timeout", "5000")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatalf("open %s read-only: %v", path, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// backupCounts opens a database read-only and returns the integrity check plus
// the counts the command reports.
func backupCounts(t *testing.T, path string) (string, int64, int64) {
	t.Helper()
	db := backupOpenReadOnly(t, path)
	var integrity string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
		t.Fatalf("integrity_check on %s: %v", path, err)
	}
	var monitors, rows int64
	if err := db.QueryRow("SELECT count(DISTINCT monitor_id) FROM results").Scan(&monitors); err != nil {
		t.Fatalf("count monitors on %s: %v", path, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM results").Scan(&rows); err != nil {
		t.Fatalf("count results on %s: %v", path, err)
	}
	return integrity, monitors, rows
}

// withUmask sets the process umask for one test and restores it afterwards.
// Tests in this package do not run in parallel, so the process-wide value is
// not observed by another test.
func withUmask(t *testing.T, mask int) {
	t.Helper()
	old := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(old) })
}

// TestBackupCreateOutputOwnerOnly: the file exists before the vacuum, so its
// mode is fixed at creation. Under umask 022, which would give 0644 to a file
// created by SQLite, the exclusive create must still yield exactly 0600.
func TestBackupCreateOutputOwnerOnly(t *testing.T) {
	withUmask(t, 0o022)
	path := filepath.Join(t.TempDir(), "backup.db")

	if err := createBackupOutput(path); err != nil {
		t.Fatalf("createBackupOutput: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat created output: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("created file mode = %04o, want 0600 exactly under umask 022", got)
	}
	if info.Size() != 0 {
		t.Errorf("created file size = %d, want an empty file", info.Size())
	}
}

// TestBackupCreateOutputRefusesExistingFileAndDir: O_EXCL is the only guard
// against overwriting the destination. It must report os.ErrExist for a file
// and for a directory, and leave both untouched.
func TestBackupCreateOutputRefusesExistingFileAndDir(t *testing.T) {
	dir := t.TempDir()
	const kept = "do not truncate me"

	file := filepath.Join(dir, "existing.db")
	if err := os.WriteFile(file, []byte(kept), 0o640); err != nil {
		t.Fatalf("write existing file: %v", err)
	}
	before, err := os.Stat(file)
	if err != nil {
		t.Fatalf("stat existing file: %v", err)
	}

	if err := createBackupOutput(file); !errors.Is(err, os.ErrExist) {
		t.Errorf("createBackupOutput(file) error = %v, want one satisfying os.ErrExist", err)
	}
	after, err := os.Stat(file)
	if err != nil {
		t.Fatalf("stat existing file after refusal: %v", err)
	}
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read existing file after refusal: %v", err)
	}
	if string(got) != kept || after.Mode() != before.Mode() {
		t.Errorf("existing file changed: content %q, mode %v; want %q, %v", got, after.Mode(), kept, before.Mode())
	}

	existingDir := filepath.Join(dir, "existing-dir")
	if err := os.Mkdir(existingDir, 0o750); err != nil {
		t.Fatalf("create existing directory: %v", err)
	}
	dirBefore, err := os.Stat(existingDir)
	if err != nil {
		t.Fatalf("stat existing directory: %v", err)
	}

	if err := createBackupOutput(existingDir); !errors.Is(err, os.ErrExist) {
		t.Errorf("createBackupOutput(dir) error = %v, want one satisfying os.ErrExist", err)
	}
	dirAfter, err := os.Stat(existingDir)
	if err != nil {
		t.Fatalf("stat existing directory after refusal: %v", err)
	}
	if !dirAfter.IsDir() || dirAfter.Mode() != dirBefore.Mode() {
		t.Errorf("existing directory changed: mode %v, dir %v; want %v, true", dirAfter.Mode(), dirAfter.IsDir(), dirBefore.Mode())
	}
}

// TestBackupCreateOutputRemovesFileWhenCloseFails: if closing the freshly
// created file fails, the call reports the error and must not leave an empty
// file that would block the next run.
func TestBackupCreateOutputRemovesFileWhenCloseFails(t *testing.T) {
	old := closeBackupOutput
	t.Cleanup(func() { closeBackupOutput = old })
	closeBackupOutput = func(f *os.File) error {
		_ = f.Close() // free the descriptor; the test only simulates the error
		return errors.New("close failed")
	}

	path := filepath.Join(t.TempDir(), "backup.db")
	if err := createBackupOutput(path); err == nil || err.Error() != "close failed" {
		t.Errorf("createBackupOutput error = %v, want the close failure", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("output exists after a failed close: stat error = %v", err)
	}
}

// TestRisuBackupLiveWALDatabase
func TestRisuBackupLiveWALDatabase(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	dbPath := backupSeed(t, dataDir)
	output := filepath.Join(dir, "backup.db")

	before, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat source before backup: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"backup", "--output", output, "--data", dataDir}), ExitOK, h)

	line := strings.TrimSpace(h.stdoutText())
	sizePattern := regexp.MustCompile(`^risu: backup written \(\d+\.\d (KiB|MiB), 2 monitors, 3 check rows\)$`)
	if !sizePattern.MatchString(line) {
		t.Errorf("stdout = %q, want the backup line with 2 monitors and 3 check rows", line)
	}

	if info, err := os.Stat(output); err != nil {
		t.Fatalf("backup was not written: %v", err)
	} else if got := info.Mode().Perm() & 0o077; got != 0 {
		t.Errorf("backup %s mode = %04o, want owner-only (group/other bits %04o)", output, info.Mode().Perm(), got)
	}

	integrity, monitors, rows := backupCounts(t, output)
	if integrity != "ok" {
		t.Errorf("backup integrity_check = %q, want ok", integrity)
	}
	if monitors != 2 || rows != 3 {
		t.Errorf("backup counts = %d monitors, %d rows; want 2, 3", monitors, rows)
	}

	// The copy is self-contained: moving only the main file, without any
	// -wal/-shm sidecar, still yields the same complete database.
	single := filepath.Join(dir, "single-file.db")
	raw, err := os.ReadFile(output)
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	if err := os.WriteFile(single, raw, 0o600); err != nil {
		t.Fatalf("write single-file copy: %v", err)
	}
	if _, m, r := backupCounts(t, single); m != 2 || r != 3 {
		t.Errorf("single-file copy counts = %d monitors, %d rows; want 2, 3", m, r)
	}

	// The source must be untouched: no migration, no generation bump, no row
	// deletion. The read-only connection can only have read it.
	after, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat source after backup: %v", err)
	}
	if before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Errorf("source database changed: size %d→%d, mtime %v→%v",
			before.Size(), after.Size(), before.ModTime(), after.ModTime())
	}
	src := backupOpenReadOnly(t, dbPath)
	var migrations int
	var generation string
	if err := src.QueryRow("SELECT count(*) FROM schema_migrations").Scan(&migrations); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if err := src.QueryRow("SELECT value FROM metadata WHERE key = 'config_generation'").Scan(&generation); err != nil {
		t.Fatalf("read config generation: %v", err)
	}
	if got := fmt.Sprint(migrations); got == "0" {
		t.Errorf("schema_migrations count = %s, want a migrated database", got)
	}
	if generation != "7" {
		t.Errorf("config_generation = %q, want 7 (the backup must not bump it)", generation)
	}
}

func TestRisuBackupRefusesExistingOutput(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	backupSeed(t, dataDir)
	output := filepath.Join(dir, "existing.db")
	const kept = "do not truncate me"
	if err := os.WriteFile(output, []byte(kept), 0o600); err != nil {
		t.Fatalf("write existing output: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"backup", "--output", output, "--data", dataDir}), ExitFailure, h)
	if !strings.Contains(h.stderrText(), "refusing to overwrite") {
		t.Errorf("stderr = %q, want a refusal to overwrite", h.stderrText())
	}
	got, err := os.ReadFile(output)
	if err != nil {
		t.Fatalf("read existing output: %v", err)
	}
	if string(got) != kept {
		t.Errorf("existing output = %q, want %q (it must not be truncated)", got, kept)
	}
}

// stubVacuum replaces the VACUUM INTO step for one test, so a failure can be
// simulated without a source database or a full disk.
func stubVacuum(t *testing.T, fn func(src *sql.DB, target string) error) {
	t.Helper()
	old := vacuumIntoBackup
	t.Cleanup(func() { vacuumIntoBackup = old })
	vacuumIntoBackup = fn
}

// TestRisuBackupRemovesOutputWhenVacuumFails: a failure after the create
// removes the file the command created, so the next run is not blocked by a
// partial output.
func TestRisuBackupRemovesOutputWhenVacuumFails(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	backupSeed(t, dataDir)
	output := filepath.Join(dir, "backup.db")
	stubVacuum(t, func(*sql.DB, string) error { return errors.New("disk full") })

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"backup", "--output", output, "--data", dataDir}), ExitFailure, h)
	if !strings.Contains(h.stderrText(), "disk full") {
		t.Errorf("stderr = %q, want the vacuum error", h.stderrText())
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("output exists after a failed vacuum: stat error = %v", err)
	}
}

// TestRisuBackupRemovesOutputWhenVerificationFails: a file that is not a
// database must not be left behind as if it were a backup.
func TestRisuBackupRemovesOutputWhenVerificationFails(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	backupSeed(t, dataDir)
	output := filepath.Join(dir, "backup.db")
	stubVacuum(t, func(_ *sql.DB, target string) error {
		return os.WriteFile(target, []byte("this is not a sqlite database"), 0o600)
	})

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"backup", "--output", output, "--data", dataDir}), ExitFailure, h)
	if !strings.Contains(h.stderrText(), "verify backup") {
		t.Errorf("stderr = %q, want a verification failure", h.stderrText())
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("output exists after failed verification: stat error = %v", err)
	}
}

func TestRisuBackupRequiresOutput(t *testing.T) {
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"backup"}), ExitUsage, h)
	if !strings.Contains(h.stderrText(), "usage: risu backup --output PATH") {
		t.Errorf("stderr = %q, want the backup usage line", h.stderrText())
	}
}

func TestRisuBackupMissingDatabase(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "backup.db")
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{
		"backup", "--output", output,
		"--data", filepath.Join(dir, "no-such-data"),
	}), ExitFailure, h)
	if !strings.Contains(h.stderrText(), "no database at") {
		t.Errorf("stderr = %q, want a missing-database diagnostic", h.stderrText())
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("output exists after a missing source database: stat error = %v", err)
	}
}

func TestRisuBackupQuotedOutputPath(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	backupSeed(t, dataDir)
	output := filepath.Join(dir, "operator's backup.db")

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"backup", "--output", output, "--data", dataDir}), ExitOK, h)
	if _, err := os.Stat(output); err != nil {
		t.Fatalf("backup with a quote in the filename was not written: %v", err)
	}
	if _, monitors, rows := backupCounts(t, output); monitors != 2 || rows != 3 {
		t.Errorf("backup counts = %d monitors, %d rows; want 2, 3", monitors, rows)
	}
}

func TestRisuBackupUsesConfiguredDataDir(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "from-config")
	backupSeed(t, dataDir)

	h := newHarness(t)
	cfg := fmt.Sprintf(`risu:
  data_dir: %s
defaults:
  interval: 30s
  timeout: 10s
monitors:
  - id: api
    type: http
    name: API
    url: https://example.com/health
`, dataDir)
	if err := os.WriteFile(filepath.Join(h.dir, "risu.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	output := filepath.Join(dir, "backup.db")
	wantExit(t, risu(h.env, []string{"backup", "--output", output}), ExitOK, h)
	if _, monitors, rows := backupCounts(t, output); monitors != 2 || rows != 3 {
		t.Errorf("backup counts = %d monitors, %d rows; want 2, 3", monitors, rows)
	}
}

// malformedConfig is YAML the loader rejects structurally: a syntax error is a
// SeverityError, so the file is found but cannot be loaded.
const malformedConfig = "risu: [\n"

// TestRisuBackupFailsOnUnloadableConfig pins finding 4 for `risu backup`: a
// configuration file that is found but cannot be loaded stops the command
// before it opens the source database or writes the output. The file may come
// from --config, $RISU_CONFIG or discovery.
func TestRisuBackupFailsOnUnloadableConfig(t *testing.T) {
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
			output := filepath.Join(t.TempDir(), "backup.db")
			h := newHarness(t)
			args, path := tc.setup(t, h)
			args = append([]string{"backup", "--output", output}, args...)

			wantExit(t, risu(h.env, args), ExitFailure, h)
			wantConfigFailure(t, h, path)
			if _, err := os.Stat(output); !os.IsNotExist(err) {
				t.Errorf("output exists after the failed run: stat error = %v", err)
			}
		})
	}
}

// TestRisuBackupNoConfigUsesDefaultDataDir: with no configuration file anywhere
// the default data directory is used, as before. The default directory's
// "database" is reported as a directory so the command stops at the existence
// check without opening anything on the host.
func TestRisuBackupNoConfigUsesDefaultDataDir(t *testing.T) {
	defaultDB := filepath.Join(DefaultDataDir, DatabaseFile)

	h := newHarness(t)
	h.env.stat = func(path string) (os.FileInfo, error) {
		if path == defaultDB {
			return testFileInfo{dir: true}, nil
		}
		return nil, os.ErrNotExist
	}

	wantExit(t, risu(h.env, []string{"backup", "--output", filepath.Join(t.TempDir(), "backup.db")}), ExitFailure, h)
	if got, want := h.stderrText(), "risu: no database at "+defaultDB+"\n"; got != want {
		t.Errorf("stderr = %q, want %q", got, want)
	}
}

// TestRisuBackupDataFlagWinsOverBrokenConfig: --data is resolved before the
// configuration, so an unloadable --config is never read.
func TestRisuBackupDataFlagWinsOverBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	backupSeed(t, dataDir)

	broken := filepath.Join(dir, "broken.yaml")
	if err := os.WriteFile(broken, []byte(malformedConfig), 0o600); err != nil {
		t.Fatalf("write malformed configuration: %v", err)
	}

	output := filepath.Join(dir, "backup.db")
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"backup", "--output", output, "--data", dataDir, "--config", broken}), ExitOK, h)
	if _, monitors, rows := backupCounts(t, output); monitors != 2 || rows != 3 {
		t.Errorf("backup counts = %d monitors, %d rows; want 2, 3", monitors, rows)
	}
}

// TestRisuBackupEnvDataWinsOverBrokenConfig: $RISU_DATA is resolved before the
// configuration, so an unloadable --config is never read.
func TestRisuBackupEnvDataWinsOverBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	backupSeed(t, dataDir)

	broken := filepath.Join(dir, "broken.yaml")
	if err := os.WriteFile(broken, []byte(malformedConfig), 0o600); err != nil {
		t.Fatalf("write malformed configuration: %v", err)
	}

	output := filepath.Join(dir, "backup.db")
	h := newHarness(t)
	h.setenv("RISU_DATA", dataDir)
	wantExit(t, risu(h.env, []string{"backup", "--output", output, "--config", broken}), ExitOK, h)
	if _, monitors, rows := backupCounts(t, output); monitors != 2 || rows != 3 {
		t.Errorf("backup counts = %d monitors, %d rows; want 2, 3", monitors, rows)
	}
}

// TestRisuBackupDataFlagWinsOverConfig: --data is resolved before the
// configuration, so the discovered risu.data_dir is never consulted.
func TestRisuBackupDataFlagWinsOverConfig(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "from-flag")
	backupSeed(t, dataDir)

	h := newHarness(t)
	cfg := fmt.Sprintf(`risu:
  data_dir: %s
defaults:
  interval: 30s
  timeout: 10s
monitors:
  - id: api
    type: http
    name: API
    url: https://example.com/health
`, filepath.Join(dir, "from-config"))
	if err := os.WriteFile(filepath.Join(h.dir, "risu.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	output := filepath.Join(dir, "backup.db")
	wantExit(t, risu(h.env, []string{"backup", "--output", output, "--data", dataDir}), ExitOK, h)
	if _, monitors, rows := backupCounts(t, output); monitors != 2 || rows != 3 {
		t.Errorf("backup counts = %d monitors, %d rows; want 2, 3", monitors, rows)
	}
}
