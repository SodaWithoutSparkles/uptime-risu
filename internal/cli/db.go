package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// dbUsage is the `risu db` subtree's synopsis.
const dbUsage = `usage: risu db <subcommand> [flags]
subcommands:
  rebuild-intervals [--data DIR] [--config PATH]
`

// dbRebuildUsage is `risu db rebuild-intervals`'s synopsis.
const dbRebuildUsage = "usage: risu db rebuild-intervals [--data DIR] [--config PATH]\n"

// risuDB is the `risu db` subtree: the operator commands that act on the
// database file directly (D-RBI, §8.2). They take no daemon and no API.
func risuDB(e env, args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(e.stderr, "risu: db expects a subcommand: rebuild-intervals\n%s", dbUsage)
		return ExitUsage
	}
	switch args[0] {
	case "rebuild-intervals":
		return risuDBRebuildIntervals(e, args[1:])
	}
	fmt.Fprintf(e.stderr, "risu: unknown subcommand %q for \"risu db\": expected rebuild-intervals\n%s", args[0], dbUsage)
	return ExitUsage
}

// risuDBRebuildIntervals implements `risu db rebuild-intervals` (D-RBI): the
// recovery path that reconstructs state_intervals from the transition log.
//
// The data directory is resolved as `risu backup` resolves it: --data, then
// $RISU_DATA, then the discovered configuration's risu.data_dir, then the
// default. The database file is the daemon's own name, so the command cannot
// operate on a file the daemon does not use.
//
// A missing database is refused rather than created: store.Open would create an
// empty database, which would leave the operator with a "successful" rebuild of
// nothing in place of their node's real state.
func risuDBRebuildIntervals(e env, args []string) int {
	fs := flag.NewFlagSet("risu db rebuild-intervals", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), dbRebuildUsage) }

	var data, configPath string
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
		fmt.Fprintf(e.stderr, "risu: unexpected argument %q\n%s", fs.Arg(0), dbRebuildUsage)
		return ExitUsage
	}

	dataDir, err := e.dbDataDir(data, configPath)
	if err != nil {
		fmt.Fprintf(e.stderr, "risu: %v\n", err)
		return ExitFailure
	}
	dbPath := filepath.Join(dataDir, DatabaseFile)

	if info, err := e.stat(dbPath); err != nil || info.IsDir() {
		fmt.Fprintf(e.stderr, "risu: no database at %s\n", dbPath)
		return ExitFailure
	}

	// The same advisory lock a daemon takes makes daemon-start and this rebuild
	// mutually exclusive in both directions: we hold it through the whole
	// rebuild, so a daemon cannot start under us, and a running daemon makes the
	// acquisition fail before the database is opened. A stale file left by a
	// crashed daemon has no holder and is simply acquired.
	lock, err := acquireDaemonLock(dataDir)
	if err != nil {
		var locked *LockedError
		if errors.As(err, &locked) {
			if locked.PID > 0 {
				fmt.Fprintf(e.stderr, "risud is running (pid %d); stop it before rebuilding intervals\n", locked.PID)
			} else {
				fmt.Fprintln(e.stderr, "risud is running; stop it before rebuilding intervals")
			}
			return ExitFailure
		}
		fmt.Fprintf(e.stderr, "risu: acquire daemon lock: %v\n", err)
		return ExitFailure
	}
	defer lock.Release()

	db, err := store.OpenWithClock(dbPath, clock.Real())
	if err != nil {
		fmt.Fprintf(e.stderr, "risu: open database %s: %v\n", dbPath, err)
		return ExitFailure
	}

	// Same owner-only policy as the daemon. This command has no logger, and a
	// filesystem without chmod must not block the rebuild, so a failure is a
	// warning on stderr.
	for _, name := range []string{DatabaseFile, DatabaseFile + "-wal", DatabaseFile + "-shm"} {
		path := filepath.Join(dataDir, name)
		if err := restrictFileMode(path); err != nil {
			fmt.Fprintf(e.stderr, "risu: restrict database file mode %s: %v\n", path, err)
		}
	}

	// The rebuild is per-resource transactional and resumable, so a failure
	// leaves the completed resources correct and the rest untouched (D-RBI).
	rep, rebuildErr := db.RebuildIntervals(context.Background())
	closeErr := db.Close()
	if rebuildErr != nil {
		fmt.Fprintf(e.stderr, "risu: rebuild intervals: %v\n", rebuildErr)
		return ExitFailure
	}
	if closeErr != nil {
		fmt.Fprintf(e.stderr, "risu: close database %s: %v\n", dbPath, closeErr)
		return ExitFailure
	}

	fmt.Fprintf(e.stdout, "risu: rebuilt %d intervals across %d resources\n", rep.Intervals, rep.Resources)
	return ExitOK
}

// dbDataDir resolves the directory `risu db` commands act on: --data, then
// $RISU_DATA, then the configuration's risu.data_dir, then the default
// (cli.md "Configuration discovery"). --data and $RISU_DATA win outright and
// skip the configuration.
//
// When no configuration file is found, the default is the answer: there is no
// risu.data_dir to consult. A file that is found but cannot be loaded is an
// error, whichever candidate named it (--config, $RISU_CONFIG or discovery):
// silent fall-through to the default would point a backup or a rebuild at a
// directory that may hold another node's database.
func (e env) dbDataDir(explicit, configPath string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if fromEnv := e.getenv("RISU_DATA"); fromEnv != "" {
		return fromEnv, nil
	}
	path, err := e.discoverConfig(configPath)
	if err != nil {
		// No configuration file anywhere: the default is the only candidate.
		return DefaultDataDir, nil
	}
	cfg, diags := config.Load(path, config.Options{})
	if cfg == nil {
		detail := "invalid configuration"
		if diags.HasErrors() {
			detail = diags.Errors[0].Message
		}
		return "", fmt.Errorf("load configuration %s: %s", path, detail)
	}
	if cfg.Risu.DataDir != "" {
		return cfg.Risu.DataDir, nil
	}
	return DefaultDataDir, nil
}
