package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/api"
	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// TestRisudVersion covers `-version`: print the version and exit 0 (cli.md,
// §19.1). It takes precedence over -check, so it works on a node with no
// configuration at all.
func TestRisudVersion(t *testing.T) {
	h := newHarness(t)
	h.env.stat = existsOnly()
	wantExit(t, risud(h.env, []string{"-version", "-check"}), ExitOK, h)

	if got, want := h.stdoutText(), "risud "+BuildVersion()+"\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if got := h.stderrText(); got != "" {
		t.Errorf("stderr = %q, want nothing", got)
	}
}

// TestRisudCheckCleanConfig covers the success path: the shared loader reports
// nothing, so `-check` exits 0 with only cli.md's summary line.
func TestRisudCheckCleanConfig(t *testing.T) {
	h := newHarness(t)
	path := fixture(t, "clean.yaml")

	wantExit(t, risud(h.env, []string{"-check", "-config", path}), ExitOK, h)

	want := "risu: configuration " + path + ": 0 errors, 0 warnings, 0 warnings suppressed\n"
	if got := h.stdoutText(); got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

// TestRisudCheckWarningsExitZero: cli.md's example exits 0 with four warnings
// and says why — an environmental fault is not a structural one (§4.2, §4.3).
// risud has no --strict, so warnings can never fail -check.
func TestRisudCheckWarningsExitZero(t *testing.T) {
	h := newHarness(t)
	path := fixture(t, "warnings.yaml")

	wantExit(t, risud(h.env, []string{"-check", "-config", path}), ExitOK, h)

	lines := h.lines()
	if len(lines) != 6 {
		t.Fatalf("got %d lines, want a summary line and 5 warnings:\n%s", len(lines), h.stdoutText())
	}
	want := "risu: configuration " + path + ": 0 errors, 5 warnings, 1 warning suppressed"
	if lines[0] != want {
		t.Errorf("summary = %q, want %q", lines[0], want)
	}
	if !strings.HasPrefix(lines[1], "  warning monitors[0] (slow): stale.max_age_below_runtime (") {
		t.Errorf("first warning line = %q", lines[1])
	}
	if !strings.HasSuffix(lines[2], " [suppressed]") {
		t.Errorf("suppressed warning line = %q, want a [suppressed] marker", lines[2])
	}
}

// TestRisudCheckStructuralError covers cli.md's exit 2 — "usage or
// configuration error" — for a configuration the daemon would reject (§4.2).
func TestRisudCheckStructuralError(t *testing.T) {
	h := newHarness(t)

	wantExit(t, risud(h.env, []string{"-check", "-config", fixture(t, "structural-error.yaml")}), ExitUsage, h)

	if got := h.firstLine(t); !strings.Contains(got, "1 error, 0 warnings") {
		t.Errorf("summary = %q, want an error count of 1", got)
	}
	lines := h.lines()
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want a summary line and 1 error:\n%s", len(lines), h.stdoutText())
	}
	if !strings.HasPrefix(lines[1], "  error   groups[0] (edge): members: ") {
		t.Errorf("error line = %q", lines[1])
	}
}

// TestRisudCheckNotFoundIsUsageError: with no configuration to find, the
// message names the search order and the exit code is 2 (cli.md).
func TestRisudCheckNotFoundIsUsageError(t *testing.T) {
	h := newHarness(t)
	h.env.stat = existsOnly()

	wantExit(t, risud(h.env, []string{"-check"}), ExitUsage, h)

	if got := h.stdoutText(); got != "" {
		t.Errorf("stdout = %q, want nothing", got)
	}
	for _, candidate := range []string{"--config", "$RISU_CONFIG", "$PWD/risu.yaml", "$PWD/risu.yml", etcConfig} {
		if !strings.Contains(h.stderrText(), candidate) {
			t.Errorf("stderr %q does not name the candidate %q", h.stderrText(), candidate)
		}
	}
}

// TestRisudCheckUnreadableExplicitPath: an explicit path that is not there is a
// usage error (2), and the loader's message is what says which path failed
// (internal/config documents that mapping for config.not_found).
func TestRisudCheckUnreadableExplicitPath(t *testing.T) {
	h := newHarness(t)
	missing := filepath.Join(t.TempDir(), "nope.yaml")

	wantExit(t, risud(h.env, []string{"-check", "-config", missing}), ExitUsage, h)

	if !strings.Contains(h.stdoutText(), "1 error") {
		t.Errorf("stdout = %q, want a summary reporting 1 error", h.stdoutText())
	}
	if !strings.Contains(h.stdoutText(), missing) {
		t.Errorf("stdout = %q, want the unreadable path %q", h.stdoutText(), missing)
	}
}

// TestRisudWithoutConfigurationIsUsageError: with no configuration to find, the
// daemon cannot start and exits 2, naming the search order (cli.md). Nothing is
// bound and nothing is opened: discovery runs before the data directory is
// touched.
func TestRisudWithoutConfigurationIsUsageError(t *testing.T) {
	h := newHarness(t)
	h.env.stat = existsOnly()
	h.setenv("RISU_DATA", "/srv/risu")

	wantExit(t, risud(h.env, nil), ExitUsage, h)

	if got := h.stdoutText(); got != "" {
		t.Errorf("stdout = %q, want nothing: no server is started", got)
	}
	if !strings.Contains(h.stderrText(), "no configuration file found") {
		t.Errorf("stderr = %q, want the discovery failure", h.stderrText())
	}
}

// TestRisudInvalidConfigurationIsUsageError covers §4.2: a structurally invalid
// configuration is not applied. The daemon prints the same diagnostics -check
// does (one loader, one rendering, D19) and exits 2 without binding a port or
// opening the database.
func TestRisudInvalidConfigurationIsUsageError(t *testing.T) {
	h := newHarness(t)
	h.setenv("RISU_DATA", "/srv/risu")

	wantExit(t, risud(h.env, []string{"-config", fixture(t, "structural-error.yaml")}), ExitUsage, h)

	if got := h.firstLine(t); !strings.Contains(got, "1 error, 0 warnings") {
		t.Errorf("summary = %q, want the -check summary line", got)
	}
	if !strings.Contains(h.stderrText(), "not a valid configuration") {
		t.Errorf("stderr = %q, want it to say nothing was started", h.stderrText())
	}
}

// TestRisudUnknownLogLevelIsUsageError: cli.md fixes the four level names, so
// anything else is a usage error rather than a silent fallback.
func TestRisudUnknownLogLevelIsUsageError(t *testing.T) {
	h := newHarness(t)

	wantExit(t, risud(h.env, []string{"-config", fixture(t, "clean.yaml"), "-log-level", "loud"}), ExitUsage, h)

	if !strings.Contains(h.stderrText(), `unknown log level "loud"`) {
		t.Errorf("stderr = %q, want the rejected level", h.stderrText())
	}
}

// TestRisudBadListenAddressFails: the address is bound before the daemon
// reports itself ready, and a bind failure is a runtime failure (exit 1), not a
// silent no-op. An address another process already holds is the realistic case:
// the daemon must return before any check runs, not keep monitoring with no API.
func TestRisudBadListenAddressFails(t *testing.T) {
	t.Run("malformed address", func(t *testing.T) {
		h := newHarness(t)

		wantExit(t, risud(h.env, []string{
			"-config", fixture(t, "clean.yaml"),
			"-data", t.TempDir(),
			"-listen", "not an address",
		}), ExitFailure, h)

		if !strings.Contains(h.stderrText(), "listen on not an address") {
			t.Errorf("stderr = %q, want the bind failure", h.stderrText())
		}
	})

	t.Run("already bound address", func(t *testing.T) {
		held, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("hold a port: %v", err)
		}
		defer held.Close()

		h := newHarness(t)
		dataDir := t.TempDir()
		wantExit(t, risud(h.env, []string{
			"-config", fixture(t, "clean.yaml"),
			"-data", dataDir,
			"-listen", held.Addr().String(),
		}), ExitFailure, h)

		if !strings.Contains(h.stderrText(), "listen on "+held.Addr().String()) {
			t.Errorf("stderr = %q, want the bind failure for %s", h.stderrText(), held.Addr())
		}

		// The listener is bound before the data directory is created or the
		// store is opened, so a bind failure leaves no database at all. The
		// process also never built the engine, so no "engine ready" line was
		// logged (Phase 3 action plan 3e).
		for _, name := range []string{DatabaseFile, DatabaseFile + "-wal", DatabaseFile + "-shm"} {
			path := filepath.Join(dataDir, name)
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("%s exists after a bind failure (stat error = %v): the store must not be opened before the bind", path, err)
			}
		}
		if strings.Contains(h.stderrText(), "engine ready") {
			t.Errorf("stderr = %q, want no engine-ready line after a bind failure", h.stderrText())
		}
	})
}

// failingListener is a real bound listener whose Accept always fails, so
// http.Server.Serve returns a non-ErrServerClosed error immediately.
type failingListener struct {
	net.Listener
	err error
}

func (l failingListener) Accept() (net.Conn, error) { return nil, l.err }

// TestRisudUnexpectedServeFailureStopsTheDaemon covers §3.2: when Serve returns
// unexpectedly, the daemon must not keep monitoring with no API. It logs the
// failure, stops the engine and exits 1 (cli.md's runtime-failure code).
func TestRisudUnexpectedServeFailureStopsTheDaemon(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("hold a port: %v", err)
	}
	defer held.Close()

	restoreListen := listenTCP
	listenTCP = func(string, string) (net.Listener, error) {
		return failingListener{Listener: held, err: errors.New("accept failed")}, nil
	}
	defer func() { listenTCP = restoreListen }()

	// A signal context that never fires: only the Serve failure may stop this
	// daemon, so the test proves the failure path initiates the shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	restoreSignals := daemonSignalsContext
	daemonSignalsContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	defer func() { daemonSignalsContext = restoreSignals }()

	h := newHarness(t)
	code := make(chan int, 1)
	go func() {
		code <- risud(h.env, []string{
			"-config", fixture(t, "clean.yaml"),
			"-data", t.TempDir(),
		})
	}()

	select {
	case got := <-code:
		if got != ExitFailure {
			t.Errorf("exit code = %d, want %d; stderr=%q", got, ExitFailure, h.stderrText())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon kept running after Serve failed: it must not monitor without an API")
	}
	if !strings.Contains(h.stderrText(), "http server stopped unexpectedly") {
		t.Errorf("stderr = %q, want the unexpected Serve failure to be logged", h.stderrText())
	}
}

// syncBuffer is a writer a test may read while another goroutine writes to it.
// The daemon logs from its own goroutines, so the harness's plain bytes.Buffer
// cannot be used for the running-daemon tests.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// addressRE extracts the address the daemon reported on startup.
var addressRE = regexp.MustCompile(`msg=listening address=(\S+)`)

func waitForAddress(t *testing.T, out *syncBuffer) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if m := addressRE.FindStringSubmatch(out.String()); m != nil {
			return m[1]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the daemon never reported its listen address; stderr=%q", out.String())
	return ""
}

// TestRisudDaemonServesStateAndShutsDown is the Phase 1 daemon smoke test: the
// real runtime starts against a real configuration and a real target, reports
// the address it resolved from `risu.listen`, serves the documented endpoint,
// and exits 0 on a shutdown signal with the store closed cleanly.
//
// Phase 6 authenticates every protected route: the configured admin token is
// required, an absent token is 401, and only an authenticated request reaches
// the router. A declared route answers 200 under the admin token; an undeclared
// one is 404 (D25).
func TestRisudDaemonServesStateAndShutsDown(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "risu.yaml")
	// `risu.listen: 127.0.0.1:0` exercises the documented fallback: with no
	// -listen flag the address comes from the configuration, and port 0 lets
	// the kernel pick a free one, which the daemon must then report.
	configText := fmt.Sprintf(`
risu:
  name: test
  listen: 127.0.0.1:0

defaults:
  interval: 1h
  timeout: 2s

monitors:
  - id: web
    type: http
    url: %s
    allow_private: true

access:
  tokens:
    - name: admin
      role: admin
      token: test-token-0123456789abcdef01234
`, target.URL)
	if err := os.WriteFile(cfgPath, []byte(configText), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	dataDir := filepath.Join(dir, "state")
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	e := env{
		stdout: stdout,
		stderr: stderr,
		getenv: func(string) string { return "" },
		getwd:  func() (string, error) { return dir, nil },
		stat:   os.Stat,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	restore := daemonSignalsContext
	daemonSignalsContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	defer func() { daemonSignalsContext = restore }()

	code := make(chan int, 1)
	go func() {
		code <- risud(e, []string{"-config", cfgPath, "-data", dataDir, "-log-level", "debug"})
	}()

	addr := waitForAddress(t, stderr)

	stateReq, err := http.NewRequest(http.MethodGet, "http://"+addr+"/api/v1/state", nil)
	if err != nil {
		t.Fatalf("build GET /api/v1/state: %v", err)
	}
	stateReq.Header.Set("Authorization", "Bearer test-token-0123456789abcdef01234")
	resp, err := http.DefaultClient.Do(stateReq)
	if err != nil {
		t.Fatalf("GET /api/v1/state: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /api/v1/state = %d, want 200 with the configured admin token", resp.StatusCode)
	}

	// No token is not authenticated, so the middleware answers before routing.
	unauth, err := http.Get("http://" + addr + "/api/v1/state")
	if err != nil {
		t.Fatalf("GET /api/v1/state without a token: %v", err)
	}
	defer unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /api/v1/state without a token = %d, want 401", unauth.StatusCode)
	}

	// An undeclared route does not exist, even on the running daemon (§14.2).
	missingReq, err := http.NewRequest(http.MethodGet, "http://"+addr+"/api/v1/nope", nil)
	if err != nil {
		t.Fatalf("build GET /api/v1/nope: %v", err)
	}
	missingReq.Header.Set("Authorization", "Bearer test-token-0123456789abcdef01234")
	missing, err := http.DefaultClient.Do(missingReq)
	if err != nil {
		t.Fatalf("GET /api/v1/nope: %v", err)
	}
	defer missing.Body.Close()
	if missing.StatusCode != http.StatusNotFound {
		t.Errorf("GET /api/v1/nope = %d, want 404", missing.StatusCode)
	}

	cancel()
	select {
	case got := <-code:
		if got != ExitOK {
			t.Errorf("exit code = %d, want %d; stderr=%q", got, ExitOK, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the daemon did not stop after cancellation; stderr=%q", stderr.String())
	}

	// The data directory was created and the store closed cleanly: reopening
	// the database the daemon wrote under -data proves the file is there and
	// usable (cli.md's backup section names it risu.db).
	dbPath := filepath.Join(dataDir, DatabaseFile)
	if _, err := os.Stat(dbPath); err != nil {
		t.Errorf("stat %s: %v", dbPath, err)
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen %s: %v", dbPath, err)
	}
	if err := db.Close(); err != nil {
		t.Errorf("close reopened database: %v", err)
	}
}

// TestRisudDaemonAppliesCORSAllowlist is the §4.5 transport-policy proof on a
// real daemon: the configured origin is echoed on an authenticated GET, an
// OPTIONS preflight on a protected route is answered 204 without a token, and a
// second, unlisted origin receives no CORS header on either method.
func TestRisudDaemonAppliesCORSAllowlist(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "risu.yaml")
	configText := fmt.Sprintf(`
risu:
  name: test
  listen: 127.0.0.1:0
  cors_origins:
    - https://panel.example

defaults:
  interval: 1h
  timeout: 2s

monitors:
  - id: web
    type: http
    url: %s
    allow_private: true

access:
  tokens:
    - name: admin
      role: admin
      token: test-token-0123456789abcdef01234
`, target.URL)
	if err := os.WriteFile(cfgPath, []byte(configText), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	dataDir := filepath.Join(dir, "state")
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	e := env{
		stdout: stdout,
		stderr: stderr,
		getenv: func(string) string { return "" },
		getwd:  func() (string, error) { return dir, nil },
		stat:   os.Stat,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	restore := daemonSignalsContext
	daemonSignalsContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	defer func() { daemonSignalsContext = restore }()

	code := make(chan int, 1)
	go func() {
		code <- risud(e, []string{"-config", cfgPath, "-data", dataDir, "-log-level", "debug"})
	}()

	addr := waitForAddress(t, stderr)

	do := func(method, path, origin, token string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+addr+path, nil)
		if err != nil {
			t.Fatalf("build %s %s: %v", method, path, err)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}

	const allowedOrigin = "https://panel.example"

	resp := do(http.MethodGet, "/api/v1/state", allowedOrigin, "test-token-0123456789abcdef01234")
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /api/v1/state = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != allowedOrigin {
		t.Errorf("GET Access-Control-Allow-Origin = %q, want %q", got, allowedOrigin)
	}

	// No token: the preflight is transport only and must not require one.
	resp = do(http.MethodOptions, "/api/v1/state", allowedOrigin, "")
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("OPTIONS /api/v1/state = %d, want 204", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != allowedOrigin {
		t.Errorf("OPTIONS Access-Control-Allow-Origin = %q, want %q", got, allowedOrigin)
	}
	if got := resp.Header.Get("Access-Control-Allow-Methods"); got == "" {
		t.Error("OPTIONS Access-Control-Allow-Methods is empty, want the allowed methods")
	}
	if got := resp.Header.Get("Access-Control-Allow-Headers"); got == "" {
		t.Error("OPTIONS Access-Control-Allow-Headers is empty, want the allowed headers")
	}

	const otherOrigin = "https://other.example"
	for _, method := range []string{http.MethodGet, http.MethodOptions} {
		token := ""
		if method == http.MethodGet {
			token = "test-token-0123456789abcdef01234"
		}
		resp := do(method, "/api/v1/state", otherOrigin, token)
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s for unlisted origin Access-Control-Allow-Origin = %q, want none", method, got)
		}
	}

	cancel()
	select {
	case got := <-code:
		if got != ExitOK {
			t.Errorf("exit code = %d, want %d; stderr=%q", got, ExitOK, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the daemon did not stop after cancellation; stderr=%q", stderr.String())
	}
}

// TestRisudDaemonServesResourceReadRoutes is the §10.2 spot test on a real
// daemon: the five read routes exist, answer under the admin token, and serve
// the configured resources and the warning the missing executable produced.
func TestRisudDaemonServesResourceReadRoutes(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "risu.yaml")
	configText := fmt.Sprintf(`
risu:
  name: test
  listen: 127.0.0.1:0

defaults:
  interval: 1h
  timeout: 2s

monitors:
  - id: web
    type: http
    url: %s
    allow_private: true
  - id: broken
    type: script
    command: /nonexistent/risu-missing-command

groups:
  - id: site
    policy: all
    members: [web, broken]

access:
  tokens:
    - name: admin
      role: admin
      token: test-token-0123456789abcdef01234
`, target.URL)
	if err := os.WriteFile(cfgPath, []byte(configText), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	dataDir := filepath.Join(dir, "state")
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	e := env{
		stdout: stdout,
		stderr: stderr,
		getenv: func(string) string { return "" },
		getwd:  func() (string, error) { return dir, nil },
		stat:   os.Stat,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	restore := daemonSignalsContext
	daemonSignalsContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	defer func() { daemonSignalsContext = restore }()

	code := make(chan int, 1)
	go func() {
		code <- risud(e, []string{"-config", cfgPath, "-data", dataDir, "-log-level", "debug"})
	}()

	addr := waitForAddress(t, stderr)

	fetch := func(path string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
		if err != nil {
			t.Fatalf("build GET %s: %v", path, err)
		}
		req.Header.Set("Authorization", "Bearer test-token-0123456789abcdef01234")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read GET %s: %v", path, err)
		}
		return resp.StatusCode, body
	}

	status, body := fetch("/api/v1/monitors")
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/monitors = %d, want 200; body=%q", status, body)
	}
	var monitors struct {
		Monitors []struct {
			ID string `json:"id"`
		} `json:"monitors"`
	}
	if err := json.Unmarshal(body, &monitors); err != nil {
		t.Fatalf("decode monitors: %v; body=%s", err, body)
	}
	var monitorIDs []string
	for _, m := range monitors.Monitors {
		monitorIDs = append(monitorIDs, m.ID)
	}
	if len(monitorIDs) != 2 || !containsString(monitorIDs, "web") || !containsString(monitorIDs, "broken") {
		t.Errorf("monitor ids = %v, want web and broken", monitorIDs)
	}

	status, body = fetch("/api/v1/monitors/web")
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/monitors/web = %d, want 200; body=%q", status, body)
	}
	var monitor struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &monitor); err != nil {
		t.Fatalf("decode monitor: %v; body=%s", err, body)
	}
	if monitor.ID != "web" {
		t.Errorf("monitor id = %q, want web", monitor.ID)
	}

	status, body = fetch("/api/v1/groups")
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/groups = %d, want 200; body=%q", status, body)
	}
	var groups struct {
		Groups []struct {
			ID string `json:"id"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(body, &groups); err != nil {
		t.Fatalf("decode groups: %v; body=%s", err, body)
	}
	var groupIDs []string
	for _, g := range groups.Groups {
		groupIDs = append(groupIDs, g.ID)
	}
	if len(groupIDs) != 1 || groupIDs[0] != "site" {
		t.Errorf("group ids = %v, want site", groupIDs)
	}

	status, body = fetch("/api/v1/groups/site")
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/groups/site = %d, want 200; body=%q", status, body)
	}
	var group struct {
		ID       string   `json:"id"`
		Children []string `json:"children"`
	}
	if err := json.Unmarshal(body, &group); err != nil {
		t.Fatalf("decode group: %v; body=%s", err, body)
	}
	if group.ID != "site" {
		t.Errorf("group id = %q, want site", group.ID)
	}
	if len(group.Children) != 2 || !containsString(group.Children, "web") || !containsString(group.Children, "broken") {
		t.Errorf("group children = %v, want web and broken", group.Children)
	}

	status, body = fetch("/api/v1/warnings")
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/warnings = %d, want 200; body=%q", status, body)
	}
	var warnings struct {
		Warnings []struct {
			ID       string `json:"id"`
			Resource string `json:"resource"`
		} `json:"warnings"`
	}
	if err := json.Unmarshal(body, &warnings); err != nil {
		t.Fatalf("decode warnings: %v; body=%s", err, body)
	}
	found := false
	for _, w := range warnings.Warnings {
		if w.ID == "exec.missing_dependency" && w.Resource == "broken" {
			found = true
		}
	}
	if !found {
		t.Errorf("warnings = %s, want exec.missing_dependency for broken", body)
	}

	cancel()
	select {
	case got := <-code:
		if got != ExitOK {
			t.Errorf("exit code = %d, want %d; stderr=%q", got, ExitOK, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the daemon did not stop after cancellation; stderr=%q", stderr.String())
	}
}

// containsString reports whether needle is in haystack.
func containsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// panelProvider satisfies api.Deps.Provider for the routing test. The
// deny-by-default Authorizer rejects the request before this is ever called.
type panelProvider struct{}

func (panelProvider) Snapshot(context.Context) (engine.Snapshot, error) {
	return engine.Snapshot{}, nil
}

// TestDaemonHandlerComposesAPIAndPanel covers the daemon's request routing: the
// panel answers / with its embedded index.html, while every /api/ path stays with
// the authz router — a declared route is 403 under DenyAll, and an undeclared one
// is 404 rather than the panel's SPA fallback.
func TestDaemonHandlerComposesAPIAndPanel(t *testing.T) {
	handler := daemonHandler(api.New(api.Deps{
		Provider:      panelProvider{},
		Authorizer:    authz.DenyAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
	}), config.DefaultReadTimeout)

	request := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	index := request("/")
	if index.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", index.Code)
	}
	if ct := index.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET / Content-Type = %q, want text/html", ct)
	}
	if body := index.Body.String(); !strings.Contains(body, "<!doctype html>") {
		t.Errorf("GET / = %q, want the panel's index.html", body)
	}

	// §14.2/D25: a declared route is gated by the Authorizer, and its response
	// is the API's — the panel must never answer for it.
	state := request("/api/v1/state")
	if state.Code != http.StatusForbidden {
		t.Errorf("GET /api/v1/state = %d, want 403 under DenyAll", state.Code)
	}
	if body := state.Body.String(); strings.Contains(body, "<!doctype html>") {
		t.Error("GET /api/v1/state was answered by the panel")
	}

	// An undeclared API route is the router's 404, never the SPA fallback.
	missing := request("/api/nope")
	if missing.Code != http.StatusNotFound {
		t.Errorf("GET /api/nope = %d, want 404", missing.Code)
	}
	if body := missing.Body.String(); strings.Contains(body, "<!doctype html>") {
		t.Error("GET /api/nope was answered by the panel")
	}
}

// readDeadlineRecorder is a ResponseWriter that carries the optional interface
// http.NewResponseController looks for, so a test can observe the read deadline
// the handler arms on the connection. A bare httptest.ResponseRecorder cannot:
// the controller reports ErrNotSupported there.
type readDeadlineRecorder struct {
	*httptest.ResponseRecorder

	mu            sync.Mutex
	readDeadlines []time.Time
}

// SetReadDeadline records the deadline in order. It never fails: the point is to
// observe the call, not to simulate a socket.
func (r *readDeadlineRecorder) SetReadDeadline(t time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.readDeadlines = append(r.readDeadlines, t)
	return nil
}

// recordedRead returns the read deadlines set so far, oldest first.
func (r *readDeadlineRecorder) recordedRead() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Time(nil), r.readDeadlines...)
}

// TestDaemonHandlerHistoryBodyBound covers the body-cleanup bound on the daemon's
// production outer handler. The API handler arms its own guard, but the outer
// mux answers a cleaned path with its own redirect before any API route runs, so
// a bound that only lives inside api.Handler leaves exactly those spellings on
// the server's global read timeout — configurable up to ten minutes (§4.4,
// D9.3).
//
// Every case goes through daemonHandler. A body-bearing request that resolves to
// the anonymous history path after percent decoding or cleaning must carry
// Connection: close and a non-zero read deadline that stays armed, whatever
// answers it (the handler's refusal, the mux's redirect, the CORS preflight).
// An unbound path and a bodyless request must not.
func TestDaemonHandlerHistoryBodyBound(t *testing.T) {
	apiServer := api.New(api.Deps{
		Provider:      panelProvider{},
		Authorizer:    authz.DenyAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		PublicStatus:  true,
	})
	handler := daemonHandler(apiServer, config.DefaultReadTimeout)

	withBody := func(method, target string) *http.Request {
		return httptest.NewRequest(method, target, strings.NewReader(`{"probe":1}`))
	}
	bodyless := func(method, target string) *http.Request {
		return httptest.NewRequest(method, target, nil)
	}

	cases := []struct {
		name       string
		request    *http.Request
		wantStatus int
		wantBound  bool
	}{
		{
			// ServeMux matches decoded segments, so the encoded literal reaches
			// the API handler, which refuses the body.
			name: "escaped route literal", request: withBody(http.MethodGet, "/api/v1/status/x/%68istory"),
			wantStatus: http.StatusBadRequest, wantBound: true,
		},
		{
			// The outer mux cleans the path and answers the redirect itself; the
			// API handler never runs.
			name: "dot segment", request: withBody(http.MethodGet, "/api/v1/status/x/../x/history"),
			wantStatus: http.StatusTemporaryRedirect, wantBound: true,
		},
		{
			name: "duplicate slashes", request: withBody(http.MethodGet, "/api/v1/status//x//history"),
			wantStatus: http.StatusTemporaryRedirect, wantBound: true,
		},
		{
			// A %2F in the id is one escaped segment, exactly as ServeMux sees
			// it, so the spelling reaches the history handler and must carry the
			// outer bound rather than the handler's uncapped one.
			name: "escaped slash in the id", request: withBody(http.MethodGet, "/api/v1/status/a%2Fb/history"),
			wantStatus: http.StatusBadRequest, wantBound: true,
		},
		{
			name:       "escaped slash in the id, duplicate slashes",
			request:    withBody(http.MethodGet, "/api/v1/status//a%2Fb//history"),
			wantStatus: http.StatusTemporaryRedirect, wantBound: true,
		},
		{
			name:       "escaped slash in the id, dot segment",
			request:    withBody(http.MethodGet, "/api/v1/status/x/../a%2Fb/history"),
			wantStatus: http.StatusTemporaryRedirect, wantBound: true,
		},
		{
			name:       "escaped slash in the id, trailing slash",
			request:    withBody(http.MethodGet, "/api/v1/status/a%2Fb/history/"),
			wantStatus: http.StatusNotFound, wantBound: true,
		},
		{
			// A trailing slash is not the anonymous route; it falls to the
			// authenticated prefix, which answers 404 for the undeclared path,
			// but the declared body still needs cleanup.
			name: "trailing slash", request: withBody(http.MethodGet, "/api/v1/status/x/history/"),
			wantStatus: http.StatusNotFound, wantBound: true,
		},
		{
			name: "OPTIONS preflight", request: withBody(http.MethodOptions, "/api/v1/status/x/history"),
			wantStatus: http.StatusNoContent, wantBound: true,
		},
		{
			// Public status is on but this test server has no history store, so
			// the route's own answer is 503. The point is that a bodyless
			// request carries no bound.
			name: "bodyless history", request: bodyless(http.MethodGet, "/api/v1/status/x/history"),
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "body on an unbound path", request: withBody(http.MethodGet, "/api/v1/state"),
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &readDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			before := time.Now()
			handler.ServeHTTP(rec, tc.request)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			deadlines := rec.recordedRead()
			connection := rec.Header().Get("Connection")
			if !tc.wantBound {
				if len(deadlines) != 0 {
					t.Errorf("read deadlines = %v, want none on an unbound request", deadlines)
				}
				if connection == "close" {
					t.Error("Connection = close on a request that needs no cleanup bound")
				}
				return
			}
			if connection != "close" {
				t.Errorf("Connection = %q, want close", connection)
			}
			if len(deadlines) == 0 {
				t.Fatal("no read deadline recorded; the body cleanup must be bounded")
			}
			// The fresh budget is 5s and the remaining global budget is
			// ReadTimeout-ReadHeaderTimeout, which is 20s by default.
			for i, deadline := range deadlines {
				if deadline.IsZero() {
					t.Errorf("read deadline %d was cleared; it must stay armed", i)
					continue
				}
				if until := deadline.Sub(before); until < 4*time.Second || until > 6*time.Second {
					t.Errorf("read deadline %d is %s away, want about 5s", i, until)
				}
			}
			if len(deadlines) != 1 {
				t.Errorf("read deadlines = %v, want exactly one", deadlines)
			}
		})
	}

	// The connection's actual remaining deadline caps the bound, and the API
	// handler's nested guard must not re-arm a fresh one over it. This path
	// carries an escaped slash, so the router matches it as one id segment and
	// only the outer matcher — splitting the escaped path — sees it; a second
	// deadline would mean the marker did not stop the inner guard, and a fresh
	// 5s would mean the request skipped the outer cap altogether.
	t.Run("connection deadline wins on the API path", func(t *testing.T) {
		early := time.Now().Add(700 * time.Millisecond)
		for _, target := range []string{
			"/api/v1/status/x/%68istory",
			"/api/v1/status/a%2Fb/history",
		} {
			req := withBody(http.MethodGet, target)
			req = req.WithContext(context.WithValue(req.Context(), readDeadlineKey{},
				fakeReadDeadlineTracker{deadline: early}))
			rec := &readDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400; body=%s", target, rec.Code, rec.Body.String())
			}
			deadlines := rec.recordedRead()
			if len(deadlines) != 1 {
				t.Fatalf("%s: read deadlines = %v, want exactly one: the API guard must not re-arm",
					target, deadlines)
			}
			if !deadlines[0].Equal(early) {
				t.Errorf("%s: read deadline = %s away, want the connection's %s away: a nearly spent deadline must not be extended",
					target, time.Until(deadlines[0]), time.Until(early))
			}
		}
	})

	// Every method that can answer the escaped-slash spelling must be bounded by
	// the production outer handler. Before the matcher read the escaped path,
	// OPTIONS and POST kept the global read timeout and GET/HEAD armed the
	// handler's uncapped budget.
	for _, method := range []string{http.MethodOptions, http.MethodGet, http.MethodPost, http.MethodHead} {
		t.Run("escaped slash in the id, "+method, func(t *testing.T) {
			wantStatus := map[string]int{
				http.MethodOptions: http.StatusNoContent,
				http.MethodGet:     http.StatusBadRequest,
				http.MethodHead:    http.StatusBadRequest,
				// The route is declared for GET (and so HEAD) only; a POST falls
				// to the authenticated prefix, whose router has no such route.
				http.MethodPost: http.StatusNotFound,
			}[method]
			rec := &readDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
			before := time.Now()
			handler.ServeHTTP(rec, withBody(method, "/api/v1/status/a%2Fb/history"))

			if rec.Code != wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, wantStatus, rec.Body.String())
			}
			if got := rec.Header().Get("Connection"); got != "close" {
				t.Errorf("Connection = %q, want close", got)
			}
			deadlines := rec.recordedRead()
			if len(deadlines) != 1 {
				t.Fatalf("read deadlines = %v, want exactly one", deadlines)
			}
			if until := deadlines[0].Sub(before); until < 4*time.Second || until > 6*time.Second {
				t.Errorf("read deadline is %s away, want about 5s", until)
			}
		})
	}

	// The fresh bound must never outlive the connection's remaining global
	// budget: net/http starts the read deadline at accept time, so after a slow
	// header read at most ReadTimeout-ReadHeaderTimeout remains. A 12s global
	// budget leaves 2s, and the bound is capped there instead of adding 5s.
	t.Run("capped at the remaining global budget", func(t *testing.T) {
		readTimeout := config.ReadHeaderTimeout + 2*time.Second
		capped := daemonHandler(apiServer, readTimeout)
		rec := &readDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		capped.ServeHTTP(rec, withBody(http.MethodGet, "/api/v1/status/x/../x/history"))

		if rec.Code != http.StatusTemporaryRedirect {
			t.Fatalf("status = %d, want 307; body=%s", rec.Code, rec.Body.String())
		}
		deadlines := rec.recordedRead()
		if len(deadlines) != 1 {
			t.Fatalf("read deadlines = %v, want exactly one", deadlines)
		}
		cap := before.Add(readTimeout - config.ReadHeaderTimeout)
		// The deadline is computed a scheduling instant after before; a small
		// tolerance keeps the assertion about the cap, not about scheduler jitter.
		if !deadlines[0].After(before) || deadlines[0].After(cap.Add(250*time.Millisecond)) {
			t.Errorf("read deadline is %s after the request, want no later than %s (the remaining global budget)",
				deadlines[0].Sub(before), cap.Sub(before))
		}
	})
}

// TestRisudUsageErrors covers cli.md's exit 2 for a usage error: an unknown
// flag and a stray positional argument.
func TestRisudUsageErrors(t *testing.T) {
	for _, args := range [][]string{{"-bogus"}, {"start"}, {"-check", "extra"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risud(h.env, args), ExitUsage, h)
			if h.stderrText() == "" {
				t.Error("stderr is empty, want a usage message")
			}
		})
	}
}

// TestRisudDaemonRecordsIncidentAndDeliversWebhook is the Phase 4 wiring proof
// at the daemon boundary: a failing monitor opens an incident and the
// dispatcher delivers its webhook, with no browser and no manual step. It reads
// the store after shutdown, so it asserts the durable incident too.
func TestRisudDaemonRecordsIncidentAndDeliversWebhook(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(target.Close)

	var (
		mu     sync.Mutex
		bodies []string
	)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(hook.Close)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "risu.yaml")
	configText := fmt.Sprintf(`
risu:
  name: phase4
  listen: 127.0.0.1:0

defaults:
  interval: 1s
  timeout: 1s
  max_age: 1h

monitors:
  - id: web
    type: http
    url: %s
    allow_private: true
    expect_status: [200]

notifications:
  coalesce_window: 200ms
  destinations:
    - id: hooks
      type: webhook
      url: %s
      allow_private: true
`, target.URL, hook.URL)
	if err := os.WriteFile(cfgPath, []byte(configText), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	dataDir := filepath.Join(dir, "state")
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	e := env{
		stdout: stdout,
		stderr: stderr,
		getenv: func(string) string { return "" },
		getwd:  func() (string, error) { return dir, nil },
		stat:   os.Stat,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	restore := daemonSignalsContext
	daemonSignalsContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	defer func() { daemonSignalsContext = restore }()

	code := make(chan int, 1)
	go func() {
		code <- risud(e, []string{"-config", cfgPath, "-data", dataDir, "-log-level", "info"})
	}()
	_ = waitForAddress(t, stderr)

	deadline := time.Now().Add(15 * time.Second)
	for {
		mu.Lock()
		n := len(bodies)
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("no webhook delivery within 15s; stderr=%q", stderr.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	cancel()
	select {
	case got := <-code:
		if got != ExitOK {
			t.Errorf("exit code = %d, want %d; stderr=%q", got, ExitOK, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the daemon did not stop after cancellation; stderr=%q", stderr.String())
	}

	mu.Lock()
	delivered := append([]string(nil), bodies...)
	mu.Unlock()
	if !strings.Contains(delivered[0], `"event":"opened"`) || !strings.Contains(delivered[0], `"new_state":"DOWN"`) {
		t.Errorf("first webhook body = %q, want an opened DOWN event", delivered[0])
	}
	if !strings.Contains(delivered[0], `"probe"`) || !strings.Contains(delivered[0], `"phase4"`) {
		t.Errorf("webhook body = %q, want the probe identity", delivered[0])
	}

	// The incident is durable: reopening the database the daemon wrote proves it.
	db, err := store.Open(filepath.Join(dataDir, DatabaseFile))
	if err != nil {
		t.Fatalf("reopen database: %v", err)
	}
	defer db.Close()
	incidents, err := db.Incidents(context.Background(), store.IncidentFilter{ResourceID: "web", Limit: 10})
	if err != nil {
		t.Fatalf("list incidents: %v", err)
	}
	if len(incidents) != 1 {
		t.Fatalf("incidents = %+v, want exactly one for web", incidents)
	}
	if incidents[0].Class != "target_unreachable" || incidents[0].ResourceKind != model.KindMonitor {
		t.Errorf("incident = %+v, want a target_unreachable monitor incident", incidents[0])
	}
}

// ---------------------------------------------------------------------------
// Phase 3 boot order and daemon liveness artifact
// ---------------------------------------------------------------------------

// phase3LockFile is the daemon's liveness artifact (Phase 3 action plan 3f):
// <data_dir>/risud.lock, written after a successful bind.
const phase3LockFile = "risud.lock"

// phase3Target serves 200 at every path, so a test daemon's initial check is
// fast and never leaves the machine.
func phase3Target(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// phase3DaemonConfig writes a minimal daemon configuration into dir and returns
// its path. The interval is long, so a running test daemon's checks do not race
// the assertions.
func phase3DaemonConfig(t *testing.T, dir, target string) string {
	t.Helper()
	configText := fmt.Sprintf(`
risu:
  name: phase3
  listen: 127.0.0.1:0

defaults:
  interval: 1h
  timeout: 1s

monitors:
  - id: web
    type: http
    url: %s
    allow_private: true
`, target)
	path := filepath.Join(dir, "risu.yaml")
	if err := os.WriteFile(path, []byte(configText), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	return path
}

// waitForFile polls for path to become a regular file.
func waitForFile(t *testing.T, path string, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// phase3Daemon is an in-process daemon a test may observe and stop.
type phase3Daemon struct {
	stdout, stderr *syncBuffer
	code           chan int
	cancel         context.CancelFunc
	dataDir        string
}

// launchPhase3Daemon starts risud in-process with ctx as its signal context and
// returns without waiting for the boot to finish. The injected context is the
// same SIGINT/SIGTERM seam daemonSignalsContext documents, so a test never
// signals the test binary itself.
func launchPhase3Daemon(t *testing.T, cfgPath, dataDir string, ctx context.Context, cancel context.CancelFunc) *phase3Daemon {
	t.Helper()
	restore := daemonSignalsContext
	daemonSignalsContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	t.Cleanup(func() { daemonSignalsContext = restore })

	d := &phase3Daemon{
		stdout:  &syncBuffer{},
		stderr:  &syncBuffer{},
		code:    make(chan int, 1),
		cancel:  cancel,
		dataDir: dataDir,
	}
	e := env{
		stdout: d.stdout,
		stderr: d.stderr,
		getenv: func(string) string { return "" },
		getwd:  func() (string, error) { return filepath.Dir(cfgPath), nil },
		stat:   os.Stat,
	}
	go func() {
		d.code <- risud(e, []string{"-config", cfgPath, "-data", dataDir, "-log-level", "debug"})
	}()
	return d
}

// stop cancels (SIGINT/SIGTERM) and joins the daemon, returning its exit code.
func (d *phase3Daemon) stop(t *testing.T) int {
	t.Helper()
	d.cancel()
	select {
	case code := <-d.code:
		return code
	case <-time.After(10 * time.Second):
		t.Fatalf("the daemon did not stop after cancellation; stderr=%q", d.stderr.String())
		return 0
	}
}

// TestRisudBindFailureCreatesNoStoreOrEngineReady pins Phase 3 action plan 3e:
// the listener is bound before the store is opened or the engine is built, so an
// address another process holds fails before any artifact exists. The existing
// TestRisudBadListenAddressFails still pins the old store-then-bind order; it is
// intentionally left for the implementer to update.
func TestRisudBindFailureCreatesNoStoreOrEngineReady(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("hold a port: %v", err)
	}
	defer held.Close()

	dataDir := t.TempDir()
	h := newHarness(t)
	wantExit(t, risud(h.env, []string{
		"-config", fixture(t, "clean.yaml"),
		"-data", dataDir,
		"-listen", held.Addr().String(),
	}), ExitFailure, h)

	stderr := h.stderrText()
	if !strings.Contains(stderr, "listen on "+held.Addr().String()) {
		t.Errorf("stderr = %q, want the existing bind-failure message for %s", stderr, held.Addr())
	}
	for _, name := range []string{DatabaseFile, DatabaseFile + "-wal", DatabaseFile + "-shm"} {
		path := filepath.Join(dataDir, name)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s exists after a bind failure (stat error = %v): the store must not be opened before the bind", path, err)
		}
	}
	if strings.Contains(stderr, "engine ready") {
		t.Errorf("stderr = %q, want no engine-ready line after a bind failure", stderr)
	}
}

// TestRisudCreatesStoreAfterSuccessfulBind: the same boot creates the database
// once the bind succeeds, so the ordering above does not skip the store on the
// success path.
func TestRisudCreatesStoreAfterSuccessfulBind(t *testing.T) {
	dir := t.TempDir()
	cfgPath := phase3DaemonConfig(t, dir, phase3Target(t))
	dataDir := filepath.Join(dir, "state")

	ctx, cancel := context.WithCancel(context.Background())
	d := launchPhase3Daemon(t, cfgPath, dataDir, ctx, cancel)
	waitForAddress(t, d.stderr)

	dbPath := filepath.Join(dataDir, DatabaseFile)
	if !waitForFile(t, dbPath, 10*time.Second) {
		t.Fatalf("the daemon never created %s after a successful bind; stderr=%q", dbPath, d.stderr.String())
	}

	// Finding 4: once the daemon has opened the store, the database and its
	// WAL sidecars are owner-only. They exist while the writer connection is
	// open, which is the whole daemon lifetime.
	for _, name := range []string{DatabaseFile, DatabaseFile + "-wal", DatabaseFile + "-shm"} {
		path := filepath.Join(dataDir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if got := info.Mode().Perm() & 0o077; got != 0 {
			t.Errorf("%s mode = %04o, want owner-only (group/other bits %04o)", path, info.Mode().Perm(), got)
		}
	}

	if code := d.stop(t); code != ExitOK {
		t.Errorf("exit code = %d, want %d; stderr=%q", code, ExitOK, d.stderr.String())
	}
}

// TestRisudWritesAndRemovesLockFile pins Phase 3 action plan 3f: a running
// daemon writes <data_dir>/risud.lock naming its PID after a successful bind,
// and a clean shutdown removes it.
func TestRisudWritesAndRemovesLockFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath := phase3DaemonConfig(t, dir, phase3Target(t))
	dataDir := filepath.Join(dir, "state")

	ctx, cancel := context.WithCancel(context.Background())
	d := launchPhase3Daemon(t, cfgPath, dataDir, ctx, cancel)
	waitForAddress(t, d.stderr)

	lockPath := filepath.Join(dataDir, phase3LockFile)
	if !waitForFile(t, lockPath, 5*time.Second) {
		t.Fatalf("the daemon never wrote %s; stderr=%q", lockPath, d.stderr.String())
	}
	content, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read %s: %v", lockPath, err)
	}
	if !strings.Contains(string(content), strconv.Itoa(os.Getpid())) {
		t.Errorf("lock file = %q, want the daemon PID %d", content, os.Getpid())
	}

	if code := d.stop(t); code != ExitOK {
		t.Errorf("exit code = %d, want %d; stderr=%q", code, ExitOK, d.stderr.String())
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Errorf("lock file survived a clean shutdown (stat error = %v)", err)
	}
}

// TestRisudSecondInstanceRefusesSameDataDir pins Phase 3 action plan 3f: the
// lock makes a second daemon on the same data directory refuse with a clear
// message instead of opening the same database.
func TestRisudSecondInstanceRefusesSameDataDir(t *testing.T) {
	dir := t.TempDir()
	cfgPath := phase3DaemonConfig(t, dir, phase3Target(t))
	dataDir := filepath.Join(dir, "state")

	ctx1, cancel1 := context.WithCancel(context.Background())
	first := launchPhase3Daemon(t, cfgPath, dataDir, ctx1, cancel1)
	defer first.stop(t)
	waitForAddress(t, first.stderr)

	ctx2, cancel2 := context.WithCancel(context.Background())
	second := launchPhase3Daemon(t, cfgPath, dataDir, ctx2, cancel2)

	select {
	case code := <-second.code:
		if code != ExitFailure {
			t.Errorf("exit code = %d, want %d; stderr=%q", code, ExitFailure, second.stderr.String())
		}
	case <-time.After(10 * time.Second):
		second.cancel()
		select {
		case <-second.code:
		case <-time.After(10 * time.Second):
		}
		t.Fatalf("the second daemon kept running on a data directory the first owns; stderr=%q",
			second.stderr.String())
	}

	if stderr := strings.ToLower(second.stderr.String()); !strings.Contains(stderr, "already running") {
		t.Errorf("stderr = %q, want a clear already-running message", second.stderr.String())
	}
}

// ---------------------------------------------------------------------------
// Inbound HTTP timeouts (risu.networking)
// ---------------------------------------------------------------------------

// networkingTestConfig is a synthetic resolved configuration with the given
// inbound timeouts. It bypasses validation on purpose: the behaviour under test
// is the server wiring, and a 1s value is outside the documented bounds.
func networkingTestConfig(read, idle time.Duration) *config.Config {
	return &config.Config{Risu: config.Risu{Networking: config.Networking{
		ReadTimeout: read,
		IdleTimeout: idle,
	}}}
}

// TestNewHTTPServerTimeouts pins the server wiring: the two resolved timeouts
// reach the http.Server and the header budget stays the fixed 10s that
// risu.networking.read_timeout is validated against.
func TestNewHTTPServerTimeouts(t *testing.T) {
	handler := http.NotFoundHandler()
	cfg := networkingTestConfig(45*time.Second, 90*time.Second)

	srv := newHTTPServer(cfg, handler)
	if srv == nil {
		t.Fatal("newHTTPServer returned nil")
	}
	if srv.Handler == nil {
		t.Error("Handler is nil, want the composed daemon handler")
	}
	if srv.ReadHeaderTimeout != config.ReadHeaderTimeout {
		t.Errorf("ReadHeaderTimeout = %s, want the fixed %s", srv.ReadHeaderTimeout, config.ReadHeaderTimeout)
	}
	if srv.ReadHeaderTimeout != 10*time.Second {
		t.Errorf("ReadHeaderTimeout = %s, want 10s", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != 45*time.Second {
		t.Errorf("ReadTimeout = %s, want the resolved 45s", srv.ReadTimeout)
	}
	if srv.IdleTimeout != 90*time.Second {
		t.Errorf("IdleTimeout = %s, want the resolved 90s", srv.IdleTimeout)
	}
}

// TestNewHTTPServerReadTimeoutCutsStalledBody is the behavioural proof that the
// read timeout reaches the wire: a client that sends headers and then stalls
// mid-body is cut, while a fast request through the same server succeeds. The
// 1s value is synthetic; validation accepts 10s and above.
//
// The client deadline is deliberately far longer than the server's read timeout
// and the elapsed time is asserted: without that, a server whose ReadTimeout is
// zero would still "pass" by failing the client's own read deadline.
func TestNewHTTPServerReadTimeoutCutsStalledBody(t *testing.T) {
	cfg := networkingTestConfig(time.Second, 2*time.Minute)
	srv := newHTTPServer(cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	ts := httptest.NewUnstartedServer(srv.Handler)
	ts.Config = srv
	ts.Start()
	defer ts.Close()

	// The fast request succeeds through the same server.
	fast, err := http.Post(ts.URL, "text/plain", strings.NewReader("hello"))
	if err != nil {
		t.Fatalf("fast POST: %v", err)
	}
	fast.Body.Close()
	if fast.StatusCode != http.StatusOK {
		t.Fatalf("fast POST = %d, want 200", fast.StatusCode)
	}

	// The stalled request announces ten body bytes, sends four, and waits. The
	// server's read deadline expires after 1s, so the handler's read fails and
	// the connection is cut well before the client's own deadline.
	const clientDeadline = 15 * time.Second
	const cutThreshold = 3 * time.Second
	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial server: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(clientDeadline)); err != nil {
		t.Fatalf("set client deadline: %v", err)
	}
	if _, err := fmt.Fprintf(conn, "POST /stall HTTP/1.1\r\nHost: example.test\r\nContent-Length: 10\r\n\r\n0123"); err != nil {
		t.Fatalf("write stalled request: %v", err)
	}

	start := time.Now()
	response, readErr := io.ReadAll(conn)
	elapsed := time.Since(start)

	// Cut means either the server dropped the connection (a read error) or it
	// answered with something other than success. Both are the timeout working.
	if readErr == nil && strings.Contains(string(response), "200 OK") {
		t.Fatalf("stalled request was answered 200; the read timeout did not cut it:\n%s", response)
	}
	if elapsed >= cutThreshold {
		t.Fatalf("stalled request survived %s (client deadline %s); the server's 1s read timeout did not cut it: response %q, error %v",
			elapsed, clientDeadline, response, readErr)
	}
}
