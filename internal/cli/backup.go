package cli

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	_ "modernc.org/sqlite" // the "sqlite" driver, pure Go (no cgo)
)

// risuBackupUsage is `risu backup`'s synopsis.
const risuBackupUsage = "usage: risu backup --output PATH [--data DIR] [--config PATH]\n"

// risuBackup implements `risu backup --output PATH` (D-BKP, §8.4): a WAL-safe
// copy made with VACUUM INTO against a read-only connection.
//
// The source is opened read-only on purpose: store.Open migrates and writes, so
// a backup taken through it would change the database it is supposed to
// preserve. VACUUM INTO reads every committed page, including those still in the
// WAL, so the single output file is complete without the source's -wal/-shm.
func risuBackup(e env, args []string) int {
	fs := flag.NewFlagSet("risu backup", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), risuBackupUsage) }

	var output, data, configPath string
	fs.StringVar(&output, "output", "", "backup file to create (required)")
	fs.StringVar(&data, "data", "", "database and state directory (default: $RISU_DATA, then risu.data_dir, then "+DefaultDataDir+")")
	fs.StringVar(&configPath, "config", "", "configuration file used for risu.data_dir (default: the cli.md discovery order)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			// Asking for help is not a usage error.
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(e.stderr, "risu: unexpected argument %q\n%s", fs.Arg(0), risuBackupUsage)
		return ExitUsage
	}
	if output == "" {
		fmt.Fprintf(e.stderr, "risu: backup requires --output PATH\n%s", risuBackupUsage)
		return ExitUsage
	}

	target, err := filepath.Abs(output)
	if err != nil {
		fmt.Fprintf(e.stderr, "risu: resolve output %s: %v\n", output, err)
		return ExitFailure
	}

	// Create the output before any other step. The exclusive create is the
	// only guard against an overwrite, and it is atomic. VACUUM INTO does not
	// protect an existing file: it overwrites one that holds a single byte and
	// fails on a larger one with "file is not a database". The mode is
	// owner-only from the first byte, and SQLite reuses the file without
	// changing its mode, so the backup is never readable by group or other
	// users, not even while the vacuum runs. No umask is used here: it would be
	// inherited by child processes (see filemode.go).
	if err := createBackupOutput(target); err != nil {
		if errors.Is(err, os.ErrExist) {
			fmt.Fprintf(e.stderr, "risu: refusing to overwrite %s\n", output)
			return ExitFailure
		}
		fmt.Fprintf(e.stderr, "risu: backup to %s: %v\n", output, err)
		return ExitFailure
	}

	// Every failure from here on removes the file this command created, so a
	// failed run leaves no output behind. A process killed between the create
	// and the vacuum leaves an empty file, which the next run refuses to
	// overwrite; an empty file is clearly not a backup.
	fail := func(format string, args ...any) int {
		_ = os.Remove(target)
		fmt.Fprintf(e.stderr, format, args...)
		return ExitFailure
	}

	dataDir, err := e.dbDataDir(data, configPath)
	if err != nil {
		return fail("risu: %v\n", err)
	}
	dbPath := filepath.Join(dataDir, DatabaseFile)
	if info, err := e.stat(dbPath); err != nil || info.IsDir() {
		return fail("risu: no database at %s\n", dbPath)
	}

	src, err := openBackupReadOnly(dbPath)
	if err != nil {
		return fail("risu: open database %s: %v\n", dbPath, err)
	}
	defer src.Close()

	if err := vacuumIntoBackup(src, target); err != nil {
		return fail("risu: backup to %s: %v\n", output, err)
	}

	// The backup holds the same data as the database, so it is owner-only too.
	// The create already set the mode; this call also covers a driver that
	// rewrote it. Unlike the daemon, this command fails rather than shipping a
	// backup with group/other permissions.
	if err := restrictFileMode(target); err != nil {
		return fail("risu: restrict backup file mode %s: %v\n", output, err)
	}

	monitors, rows, err := verifyBackup(target)
	if err != nil {
		return fail("risu: verify backup %s: %v\n", output, err)
	}
	info, err := os.Stat(target)
	if err != nil {
		return fail("risu: backup to %s: %v\n", output, err)
	}

	fmt.Fprintf(e.stdout, "risu: backup written (%s, %d monitors, %d check rows)\n",
		humanSize(info.Size()), monitors, rows)
	return ExitOK
}

// createBackupOutput creates path exclusively with owner-only permissions and
// closes it at once. It runs before VACUUM INTO, which then writes into the
// existing file. O_EXCL is what makes the refusal atomic: it fails whether the
// path is a file or a directory, and an error satisfying os.ErrExist means
// "nothing was touched". One small function so a test can call it directly.
//
// A close failure removes the file this call created, so the empty file does
// not survive to block the next run. The close error is still returned.
func createBackupOutput(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := closeBackupOutput(f); err != nil {
		_ = os.Remove(path) // best effort: the close error is what matters
		return err
	}
	return nil
}

// closeBackupOutput is a variable so a test can make the close fail. It is
// only reached after the exclusive create succeeded, so a remove here can
// never touch a path that existed before the command.
var closeBackupOutput = func(f *os.File) error { return f.Close() }

// vacuumIntoBackup writes the backup into target. It is a variable so a test
// can substitute a failing or a non-database writer without a source database.
//
// VACUUM INTO's target is a filename token, not a bind parameter, so the path
// is written as a SQL string literal. Doubling the single quote is the whole of
// SQLite's literal escaping: backslashes are ordinary characters.
var vacuumIntoBackup = func(src *sql.DB, target string) error {
	_, err := src.ExecContext(context.Background(),
		"VACUUM INTO "+sqliteStringLiteral(filepath.ToSlash(target)))
	return err
}

// sqliteStringLiteral renders s as a SQLite string literal.
func sqliteStringLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// openBackupReadOnly opens path with mode=ro and a busy timeout. It never
// creates the file: a missing database is an error, not an empty one.
func openBackupReadOnly(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("_busy_timeout", strconv.Itoa(5000))
	u.RawQuery = q.Encode()

	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	// One connection: the integrity check and both counts must see the same
	// snapshot, and a backup file is never written by this process.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// verifyBackup opens the copy read-only, runs PRAGMA integrity_check and
// returns the distinct monitor count and the result row count.
func verifyBackup(path string) (monitors, rows int64, err error) {
	db, err := openBackupReadOnly(path)
	if err != nil {
		return 0, 0, err
	}
	defer db.Close()

	var integrity string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
		return 0, 0, fmt.Errorf("integrity_check: %w", err)
	}
	if integrity != "ok" {
		return 0, 0, fmt.Errorf("integrity_check: %s", integrity)
	}
	if err := db.QueryRow("SELECT count(DISTINCT monitor_id) FROM results").Scan(&monitors); err != nil {
		return 0, 0, fmt.Errorf("count monitors: %w", err)
	}
	if err := db.QueryRow("SELECT count(*) FROM results").Scan(&rows); err != nil {
		return 0, 0, fmt.Errorf("count results: %w", err)
	}
	return monitors, rows, nil
}

// humanSize renders a byte count for the backup line: one decimal, MiB above a
// MiB and KiB below it (cli.md's example uses MiB).
func humanSize(n int64) string {
	const mib = 1024 * 1024
	if n >= mib {
		return fmt.Sprintf("%.1f MiB", float64(n)/mib)
	}
	return fmt.Sprintf("%.1f KiB", float64(n)/1024)
}
