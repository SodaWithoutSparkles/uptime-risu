package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/api"
	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/maintenance"
	"github.com/sodawithoutsparkles/uptime-risu/internal/notify"
	"github.com/sodawithoutsparkles/uptime-risu/internal/reload"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
	"github.com/sodawithoutsparkles/uptime-risu/panel"
)

// risudUsage is §19.1's synopsis, which cli.md repeats.
const risudUsage = "usage: risud [-config PATH] [-listen ADDR] [-data DIR] [-log-level LEVEL] [-check] [-version]\n"

// DatabaseFile is the SQLite database's name inside the data directory
// (cli.md's backup section names it: "copying a WAL-mode database file alone
// produces a corrupt backup", and the file it names is risu.db).
const DatabaseFile = "risu.db"

// defaultListen is the bind address when neither -listen nor `risu.listen` says
// otherwise. It is loopback only: §10.4 requires the probe to support binding
// to loopback and to explicitly configured interfaces, and a daemon that
// exposed itself on every interface by default would be the wrong default for
// an authenticated, configuration-driven API.
const defaultListen = "127.0.0.1:8080"

// shutdownTimeout bounds how long the HTTP server is given to drain after a
// shutdown signal (§3.2). The engine's own drain is bounded by the checks'
// contexts, which the cancellation aborts.
const shutdownTimeout = 5 * time.Second

// daemonSignalsContext returns the context that is cancelled when the daemon
// should stop, plus its release func. It is a package-level variable so a test
// can drive the shutdown path without signalling the test binary.
var daemonSignalsContext = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// listenTCP binds the daemon's socket. It is a package-level variable so a test
// can inject a listener whose Accept fails, exercising the Serve failure path
// without inventing a kernel fault.
var listenTCP = net.Listen

// risud is the daemon entrypoint (§19.1). It is flag-driven and takes no
// subcommands.
//
// -version prints and exits; -check validates through the shared loader and
// exits without binding a port or opening the database (§19.1, D19). Without
// either, the daemon runs: it loads the configuration, opens the database,
// restores state, schedules checks, serves the API, reloads atomically on
// SIGHUP and shuts down cleanly on SIGINT/SIGTERM (§3.2, §4.2). A reload is
// rejected without touching the running daemon when the file is structurally
// invalid or changes a restart-only field; otherwise it applies under the
// runtime's lock.
//
// Retention and warm rollups run in-process on their own goroutine (§8.2–§8.4,
// D-RET, D-RUP), through the store's single writer, so cleanup never blocks a
// check. The policy is read from the runtime once per cycle: a reloaded
// `retention:` block — including `cleanup_interval` and `rollup_bucket` — takes
// effect on the next cycle without restarting the daemon.
func risud(e env, args []string) int {
	fs := flag.NewFlagSet("risud", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), risudUsage) }

	var (
		configPath string
		listen     string
		data       string
		logLevel   string
		check      bool
		version    bool
	)
	fs.StringVar(&configPath, "config", "", "configuration file or directory (default: the cli.md discovery order)")
	// cli.md's flag table writes the default as `probe.listen`. The spec keys
	// that block as `risu:` (§4.5, §3.1), so risu.listen is what is read and
	// `probe.*` is never consulted; docs/development/cli.md has the stale name.
	fs.StringVar(&listen, "listen", "", "bind address (default: risu.listen from the configuration)")
	fs.StringVar(&data, "data", "", "database and state directory (default: $RISU_DATA, then "+DefaultDataDir+")")
	fs.StringVar(&logLevel, "log-level", "info", "debug, info, warn, error")
	fs.BoolVar(&check, "check", false, "validate the configuration, print diagnostics, exit without binding a port or opening the database")
	fs.BoolVar(&version, "version", false, "print version and exit")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			// The usage request was fulfilled, so it is not a usage error.
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(e.stderr, "risud: unexpected argument %q\n%s", fs.Arg(0), risudUsage)
		return ExitUsage
	}

	if version {
		fmt.Fprintf(e.stdout, "risud %s\n", BuildVersion())
		return ExitOK
	}
	if check {
		return risudCheck(e, configPath)
	}

	level, ok := parseLogLevel(logLevel)
	if !ok {
		fmt.Fprintf(e.stderr, "risud: unknown log level %q; want debug, info, warn or error\n", logLevel)
		return ExitUsage
	}
	log := slog.New(slog.NewTextHandler(e.stderr, &slog.HandlerOptions{Level: level}))

	return risudRun(e, risudOptions{
		configPath: configPath,
		listen:     listen,
		dataDir:    e.dataDir(data),
		log:        log,
	})
}

// risudOptions is what the running daemon resolves from the flags and the
// configuration. It exists so the entrypoint and the runtime can be read
// separately.
type risudOptions struct {
	configPath string
	listen     string
	dataDir    string
	log        *slog.Logger
}

// newHTTPServer builds the daemon's HTTP server from the resolved inbound
// timeouts (§4.5).
//
// The header budget is fixed at ReadHeaderTimeout and is deliberately not a
// configuration key: net/http's read deadline covers the headers too, and
// Risu.Networking.ReadTimeout is validated to be at least that long, so the two
// can never cross. Both timeouts are restart-only, so the server is built once
// at startup and a reload that changes either is rejected before it is applied.
func newHTTPServer(cfg *config.Config, h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: config.ReadHeaderTimeout,
		ReadTimeout:       cfg.Risu.Networking.ReadTimeout,
		IdleTimeout:       cfg.Risu.Networking.IdleTimeout,
		// The connection's actual read deadline is what the outer handler's
		// history body bound caps itself at; ConnContext is where the wrapped
		// conn reaches the request without exposing the socket.
		ConnContext: withReadDeadlineTracker,
	}
}

// daemonHandler composes what the daemon serves: the API owns every path under
// /api/ and the panel answers the rest.
//
// The API is mounted under the /api/ prefix, so an undeclared route falls
// through to the API handler's own 404 and never to the panel's index.html
// fallback — a missing endpoint must not become an HTML 200. api.Handler adds
// bearer authentication to every protected route and serves the anonymous
// public status route under the same prefix. The panel is a static, read-only
// client: it carries no permission check of its own and never answers an /api/
// path.
//
// The anonymous history route's body-cleanup bound sits outside the mux. The
// mux answers a dot segment or a duplicate slash with its own redirect before
// any route runs, and the API handler's guard only covers requests that reach
// it, so a bound applied inside api.Handler leaves exactly those spellings on
// the server's global read timeout — configurable up to ten minutes. readTimeout
// is the resolved risu.networking.read_timeout, used only when the connection's
// own remaining deadline is not observable; the bound caps its fresh 5s at
// whichever is earlier (§4.4, D9.3).
func daemonHandler(apiServer *api.Server, readTimeout time.Duration) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/api/", apiServer.Handler())
	mux.Handle("/", panel.Handler())
	return withHistoryBodyBound(mux, readTimeout)
}

// risudRun is the daemon runtime: configuration, store, engine, API and signal
// handling. It returns the process exit code.
func risudRun(e env, opts risudOptions) int {
	path, err := e.discoverConfig(opts.configPath)
	if err != nil {
		fmt.Fprintf(e.stderr, "risud: %v\n", err)
		return ExitUsage
	}

	// §4.2: a structurally invalid configuration is not applied. The daemon
	// reports the same diagnostics `-check` does — one loader, one rendering
	// (D19) — and exits 2 rather than starting on a configuration the operator
	// has not seen.
	cfg, diags := config.Load(path, config.Options{})
	if cfg == nil || diags.HasErrors() {
		renderDiagnostics(e.stdout, checkSummary(path, diags), diags)
		fmt.Fprintf(e.stderr, "risud: %s is not a valid configuration; nothing was started\n", path)
		return ExitUsage
	}

	// §3.2/3e: bind the listener before creating any artifact. A daemon that
	// cannot serve must fail before it creates a database or announces an engine:
	// otherwise a bind failure leaves a store the operator has to reason about.
	addr := opts.listen
	if addr == "" {
		addr = cfg.Risu.Listen
	}
	if addr == "" {
		addr = defaultListen
	}
	ln, err := listenTCP("tcp", addr)
	if err != nil {
		fmt.Fprintf(e.stderr, "risud: listen on %s: %v\n", addr, err)
		return ExitFailure
	}
	// Every later startup failure and the shutdown path close the listener.
	// server.Shutdown also closes it; Close is idempotent.
	defer func() { _ = ln.Close() }()

	// The data directory is created when it is missing: cli.md documents
	// `-data DIR` as "Database and state directory", and a supervisor starting
	// a daemon on a fresh host should not need a separate mkdir step. The store
	// itself never creates directories (store.Open documents that).
	if err := os.MkdirAll(opts.dataDir, 0o750); err != nil {
		fmt.Fprintf(e.stderr, "risud: create data directory %s: %v\n", opts.dataDir, err)
		return ExitFailure
	}

	// 3f: claim the data directory before the store opens. A second daemon that
	// shares it must refuse rather than open the same database, and the same
	// advisory lock is what `risu db rebuild-intervals` holds for its rebuild.
	lock, err := acquireDaemonLock(opts.dataDir)
	if err != nil {
		fmt.Fprintln(e.stderr, err)
		return ExitFailure
	}
	defer lock.Release()

	clk := clock.Real()
	dbPath := filepath.Join(opts.dataDir, DatabaseFile)
	st, err := store.OpenWithClock(dbPath, clk)
	if err != nil {
		fmt.Fprintf(e.stderr, "risud: open database %s: %v\n", dbPath, err)
		return ExitFailure
	}

	// The database and its sidecars hold check results and state, so they are
	// owner-only. A filesystem without chmod must not stop the daemon: warn and
	// keep monitoring.
	for _, name := range []string{DatabaseFile, DatabaseFile + "-wal", DatabaseFile + "-shm"} {
		path := filepath.Join(opts.dataDir, name)
		if err := restrictFileMode(path); err != nil {
			opts.log.Warn("restrict database file mode", "path", path, "error", err)
		}
	}

	b := bus.New()

	// §5.4.4 "Boot": New ages persisted observations before its first snapshot,
	// and those transitions are as real as any check's. Build the incident
	// manager first and hand it to the engine, so a boot-aged UNKNOWN or
	// DOWN/deadline opens an incident and queues its notification jobs. The
	// runtime installs a manager for the dispatcher generation at Start, after
	// these transitions have been recorded; swapping the sink does not replay
	// them, so nothing is delivered twice.
	bootSink := notify.NewManager(cfg, st, clk, opts.log)
	eng, err := engine.New(cfg, st, b, clk, opts.log, engine.WithTransitionSink(bootSink))
	if err != nil {
		fmt.Fprintf(e.stderr, "risud: %v\n", err)
		_ = st.Close()
		return ExitFailure
	}

	// §9.1/§9.3: the incident lifecycle and the dispatcher are owned by the
	// daemon runtime. Start installs the manager for the dispatcher generation
	// (replacing the boot sink installed above) and a reload swaps it when the
	// notification configuration changes (D-REL).
	//
	// The API is served through authz.Router, which carries the permission
	// check of every route (D25). The resolver sits behind a Swapper, so a
	// reload can install a new credential set without changing the API wiring;
	// Handler adds bearer authentication and the anonymous public status route
	// (§11.5, §11.6, §12.1).
	resolver := authz.NewResolver(cfg.AuthzResolverConfig())
	access := authz.NewSwapper(resolver)
	apiServer := api.New(api.Deps{
		Provider:      eng,
		Authorizer:    access,
		Authenticator: access,
		Access:        access,
		PublicStatus:  cfg.Access.PublicStatus,
		Bus:           b,
		Transitions:   st,
		History:       st,
		Incidents:     st,
		Silences:      st,
		Push:          eng,
		Warnings:      eng,
		Config:        cfg,
		Log:           opts.log,
	})

	ctx, stop := daemonSignalsContext()
	defer stop()

	// The engine runs on a context derived from the signal context, so an
	// unexpected Serve failure can stop it too: a daemon that keeps monitoring
	// with no API is not a usable daemon (§3.2).
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	// D-REL: the runtime owns every swappable piece. bootSink already covers
	// the boot transitions; from here the runtime installs the manager that
	// owns the dispatcher generation, before the engine starts, so no
	// transition committed by Run or by a reload can miss it.
	rt := newDaemonRuntime(cfg, eng, st, clk, access, apiServer, opts.log,
		notificationStarter(st, clk, opts.log))
	rt.Start(runCtx)

	// §8.2–§8.4/D-RET/D-RUP: retention and warm rollups run in-process on
	// their own goroutine and through the store's single writer, so a cycle
	// never blocks a check for longer than one bounded chunk. The policy
	// function reads the runtime's current configuration once per cycle, so
	// a reloaded `retention:` block applies without restarting the runner.
	// The window wrapper holds the late-commit lag across a shrink, so a
	// removed slow monitor's in-flight check is still covered (D11.7). The
	// runtime observes every applied configuration on the same window (D12.6),
	// so a monitor absent by the time the next cycle asks is not missed.
	runner := maintenance.New(st, clk, func() maintenance.Policy {
		return rt.window.policy(rt.Current())
	}, opts.log)
	maintenanceDone := make(chan struct{})
	go func() {
		defer close(maintenanceDone)
		runner.Run(runCtx)
	}()

	// §4.2: SIGHUP reloads the configuration. The supervisor debounces a
	// burst, loads through the one shared loader (D19), and rejects a
	// structurally invalid file or a change to a field that requires a
	// restart (the listen address, the data directory, the two concurrency
	// budgets and the two inbound timeouts). Environmental warnings do not
	// reject a reload.
	// Every rejected path keeps the last-known-good configuration running;
	// an accepted one is installed atomically by rt.Apply.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	supervisor := reload.New(path, reloadDebounce, rt, opts.log)
	go supervisor.Run(runCtx, hup)

	server := newHTTPServer(cfg, daemonHandler(apiServer, cfg.Risu.Networking.ReadTimeout))
	serveErr := make(chan error, 1)
	go func() {
		// The listener is wrapped so the history body bound can read the
		// connection's actual remaining read deadline (withReadDeadlineTracker).
		err := server.Serve(trackingListener{Listener: ln})
		serveErr <- err
		// Serve only returns before shutdown if it could not serve at all.
		// ErrServerClosed is the result of our own Shutdown, which happens
		// after Run has returned; every other value means the API is gone
		// while checks are still running (§3.2).
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			opts.log.Error("http server stopped unexpectedly; shutting down", "error", err)
			cancelRun()
		}
	}()

	// §19.1/§7: the resolved address is reported on startup, so an operator
	// (and the address a supervisor must health-check) is not a guess.
	opts.log.Info("listening", "address", ln.Addr().String(), "config", path, "data", opts.dataDir)

	// Run blocks until a shutdown signal or an unexpected Serve failure, then
	// drains the checks in flight.
	if err := eng.Run(runCtx); err != nil {
		opts.log.Error("scheduler stopped", "error", err)
	}

	// §3.2: stop accepting, let in-flight requests finish within a bounded
	// period, then close the store — the store must outlive every handler.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		opts.log.Warn("http server did not shut down cleanly", "error", err)
	}
	// The dispatcher's final drain runs on the cancelled run context, so it is
	// joined here, before the bus and the store are closed: jobs are durable, but
	// a delivery in flight should finish rather than be abandoned mid-attempt.
	rt.Stop()
	// The maintenance loop reads and writes the same store. Cancel it and join
	// before the store closes, so no cycle can run against a closing database.
	cancelRun()
	<-maintenanceDone
	b.Close()
	if err := st.Close(); err != nil {
		opts.log.Error("close database", "error", err)
		return ExitFailure
	}

	// Serve has returned by now: Shutdown closes the listener it was accepting
	// on. A value other than ErrServerClosed is a runtime failure (§3.2,
	// cli.md "Exit codes"), already logged by the goroutine that saw it.
	if serve := <-serveErr; serve != nil && !errors.Is(serve, http.ErrServerClosed) {
		return ExitFailure
	}
	opts.log.Info("stopped")
	return ExitOK
}

// parseLogLevel maps cli.md's four level names to slog levels.
func parseLogLevel(name string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "debug":
		return slog.LevelDebug, true
	case "info":
		return slog.LevelInfo, true
	case "warn":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	default:
		return 0, false
	}
}

// risudCheck is `risud -check`: §19.1's daemon-side equivalent of
// `risu config validate`.
//
// It loads through the same config.Load — §19.2 and D19 forbid a second
// validation path that could drift — and it binds no port and opens no database
// (§19.1). It prints the diagnostics `risu config validate` prints, under
// cli.md's `risud -check` summary line.
func risudCheck(e env, configPath string) int {
	path, err := e.discoverConfig(configPath)
	if err != nil {
		fmt.Fprintf(e.stderr, "risud: %v\n", err)
		return ExitUsage
	}
	_, diags := config.Load(path, config.Options{})
	renderDiagnostics(e.stdout, checkSummary(path, diags), diags)
	return checkExit(diags)
}
