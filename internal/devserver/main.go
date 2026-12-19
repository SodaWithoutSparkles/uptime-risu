//go:build devtools

// Command devserver is a development-only harness for verifying the embedded
// panel against the real engine.
//
// It wires the same pieces risud does — the shared configuration loader, the
// store, the bus, the engine and the composed API+panel handler — and differs in
// exactly one place: it authenticates and authorizes every request as an admin
// (authz.AllowAll) instead of validating bearer tokens. That lets the panel read
// /api/v1/state, /api/v1/history and /api/v1/events against the real engine
// without configuring a token. The reserved permissions are still denied, as
// §11.3 requires.
//
// The `devtools` build tag keeps it out of production: `go build ./...` and
// `go build ./cmd/...` never include this package, and it is built explicitly
// with `go build -tags devtools ./internal/devserver`.
package main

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
	"syscall"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/api"
	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/notify"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
	"github.com/sodawithoutsparkles/uptime-risu/panel"
)

// shutdownTimeout matches risud's drain bound (§3.2).
const shutdownTimeout = 5 * time.Second

func main() {
	configPath := flag.String("config", "", "configuration file or directory (required)")
	listenAddr := flag.String("listen", "127.0.0.1:18080", "bind address")
	dataDir := flag.String("data", "", "database and state directory (default: a temporary directory)")
	seed := flag.Duration("seed", 0, "run for this long after starting, then shut down (0 = until SIGINT/SIGTERM)")

	flag.Parse()

	if *configPath == "" {
		fmt.Fprintln(os.Stderr, "devserver: -config is required")
		os.Exit(2)
	}
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "devserver: unexpected argument %q\n", flag.Arg(0))
		os.Exit(2)
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))

	cfg, diags := config.Load(*configPath, config.Options{})
	if cfg == nil || diags.HasErrors() {
		for _, d := range diags.Errors {
			fmt.Fprintf(os.Stderr, "devserver: error %s: %s\n", d.Path, d.Message)
		}
		fmt.Fprintf(os.Stderr, "devserver: %s is not a valid configuration\n", *configPath)
		os.Exit(2)
	}

	if *dataDir == "" {
		dir, err := os.MkdirTemp("", "risu-devserver-")
		if err != nil {
			fmt.Fprintf(os.Stderr, "devserver: create temporary data directory: %v\n", err)
			os.Exit(1)
		}
		*dataDir = dir
	}
	if err := os.MkdirAll(*dataDir, 0o750); err != nil {
		fmt.Fprintf(os.Stderr, "devserver: create data directory %s: %v\n", *dataDir, err)
		os.Exit(1)
	}

	clk := clock.Real()
	dbPath := filepath.Join(*dataDir, "risu.db")
	st, err := store.OpenWithClock(dbPath, clk)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devserver: open database %s: %v\n", dbPath, err)
		os.Exit(1)
	}

	b := bus.New()

	// Same composition as risud: the incident lifecycle records incidents and
	// jobs after a committed transition, and the dispatcher drains them on its
	// own goroutine. The manager is built before boot so boot-aged transitions
	// (§5.4.4 "Boot") open incidents and queue jobs too.
	manager := notify.NewManager(cfg, st, clk, log)
	eng, err := engine.New(cfg, st, b, clk, log, engine.WithTransitionSink(manager))
	if err != nil {
		fmt.Fprintf(os.Stderr, "devserver: %v\n", err)
		_ = st.Close()
		os.Exit(1)
	}

	dispatcher := notify.NewDispatcher(cfg, st, clk, log)

	apiServer := api.New(api.Deps{
		Provider:      eng,
		Authorizer:    authz.AllowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		PublicStatus:  cfg.Access.PublicStatus,
		Bus:           b,
		Transitions:   st,
		History:       st,
		Incidents:     st,
		Silences:      st,
		Push:          eng,
		Config:        cfg,
		Log:           log,
	})

	// This is risud's composition: the API handler owns /api/ (including the
	// anonymous public status route), the panel owns everything else. Keep it
	// in step with cli.daemonHandler. The inbound timeouts come from the
	// resolved `risu.networking` block exactly as cli.newHTTPServer wires them;
	// keep the two in step, since the devserver deliberately duplicates the
	// composition rather than importing internal/cli.
	mux := http.NewServeMux()
	mux.Handle("/api/", apiServer.Handler())
	mux.Handle("/", panel.Handler())
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: config.ReadHeaderTimeout,
		ReadTimeout:       cfg.Risu.Networking.ReadTimeout,
		IdleTimeout:       cfg.Risu.Networking.IdleTimeout,
	}

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "devserver: listen on %s: %v\n", *listenAddr, err)
		_ = st.Close()
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	dispatchDone := make(chan struct{})
	go func() {
		defer close(dispatchDone)
		dispatcher.Run(runCtx)
	}()

	// -seed is a bounded run, not synthetic data: a fixture configuration's
	// monitors produce real results, so waiting for a duration is enough to give
	// the panel something to show.
	if *seed > 0 {
		go func() {
			select {
			case <-time.After(*seed):
				cancelRun()
			case <-runCtx.Done():
			}
		}()
	}

	go func() {
		err := server.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server stopped unexpectedly; shutting down", "error", err)
			cancelRun()
		}
	}()

	log.Info("listening", "address", ln.Addr().String(), "config", *configPath, "data", *dataDir)

	if err := eng.Run(runCtx); err != nil {
		log.Error("scheduler stopped", "error", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Warn("http server did not shut down cleanly", "error", err)
	}
	cancelRun()
	<-dispatchDone
	b.Close()
	if err := st.Close(); err != nil {
		log.Error("close database", "error", err)
		os.Exit(1)
	}
	log.Info("stopped")
}
