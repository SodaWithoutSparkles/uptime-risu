package reload

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// The tests use a 5 ms debounce: long enough that a burst is one window, short
// enough that a test waits microseconds, not a second.
const testDebounce = 5 * time.Millisecond

const baseConfig = `
risu:
  listen: 127.0.0.1:8080
monitors:
  - id: api
    type: http
    name: API
    url: https://example.com/healthz
`

// duplicateConfig is structurally invalid: history is attributed by monitor id,
// so two monitors may not share one (§4.4).
const duplicateConfig = `
risu:
  listen: 127.0.0.1:8080
monitors:
  - id: api
    type: http
    name: API
    url: https://example.com/healthz
  - id: api
    type: http
    name: API again
    url: https://example.com/other
`

const otherListenConfig = `
risu:
  listen: 127.0.0.1:9090
monitors:
  - id: api
    type: http
    name: API
    url: https://example.com/healthz
`

// accessOnlyConfig changes only `access:`, which Fingerprint deliberately
// excludes: the reload is applied by its subsystem but is not a new generation.
const accessOnlyConfig = `
risu:
  listen: 127.0.0.1:8080
access:
  public_status: true
  tokens:
    - name: alice
      role: admin
      token: literal-secret-0123456789abcdef01234567
monitors:
  - id: api
    type: http
    name: API
    url: https://example.com/healthz
`

// --- helpers ---------------------------------------------------------------

func writeConfig(t *testing.T, path, src string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
}

// syncBuffer is a slog sink safe to read while the supervisor goroutine writes.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func (b *syncBuffer) Contains(s string) bool { return strings.Contains(b.String(), s) }

// fakeApplier records every Apply attempt. A queued error makes the next
// attempt fail without changing Current, which is the Applier contract.
type fakeApplier struct {
	mu        sync.Mutex
	current   *config.Config
	applied   []*config.Config
	stamps    []time.Time
	errs      []error
	appliedCh chan *config.Config
}

func newFakeApplier() *fakeApplier {
	return &fakeApplier{appliedCh: make(chan *config.Config, 16)}
}

func (f *fakeApplier) Apply(_ context.Context, cfg *config.Config) error {
	f.mu.Lock()
	f.applied = append(f.applied, cfg)
	f.stamps = append(f.stamps, time.Now())
	var err error
	if len(f.errs) > 0 {
		err = f.errs[0]
		f.errs = f.errs[1:]
	}
	if err == nil {
		f.current = cfg
	}
	ch := f.appliedCh
	f.mu.Unlock()

	ch <- cfg
	return err
}

func (f *fakeApplier) Current() *config.Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current
}

func (f *fakeApplier) failNext(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs = append(f.errs, err)
}

func (f *fakeApplier) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.applied)
}

func (f *fakeApplier) at(i int) *config.Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applied[i]
}

// stampsFrom returns a copy of the start times of Applies from index from on.
func (f *fakeApplier) stampsFrom(from int) []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.stamps[from:]...)
}

type runningSupervisor struct {
	hup    chan os.Signal
	done   chan struct{}
	cancel context.CancelFunc
}

func startSupervisor(t *testing.T, path string, debounce time.Duration, app Applier, log *slog.Logger) *runningSupervisor {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &runningSupervisor{
		hup:    make(chan os.Signal, 16),
		done:   make(chan struct{}),
		cancel: cancel,
	}
	s := New(path, debounce, app, log)
	go func() {
		defer close(r.done)
		s.Run(ctx, r.hup)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(2 * time.Second):
			t.Error("Supervisor.Run did not return after cancel")
		}
	})
	return r
}

func waitApply(t *testing.T, f *fakeApplier) *config.Config {
	t.Helper()
	select {
	case cfg := <-f.appliedCh:
		return cfg
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Apply")
		return nil
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// --- tests -----------------------------------------------------------------

func TestOneSignalAppliesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	writeConfig(t, path, baseConfig)

	app := newFakeApplier()
	r := startSupervisor(t, path, testDebounce, app, nil)

	r.hup <- syscall.SIGHUP
	cfg := waitApply(t, app)

	if cfg.MonitorByID["api"] == nil {
		t.Fatalf("applied config has no monitor api: %+v", cfg.Monitors)
	}
	if len(cfg.Files) != 1 || cfg.Files[0] != path {
		t.Errorf("applied config Files = %v, want [%s]", cfg.Files, path)
	}
	waitFor(t, "one Apply", func() bool { return app.count() == 1 })
}

func TestBurstOfSignalsAppliesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	writeConfig(t, path, baseConfig)

	app := newFakeApplier()
	r := startSupervisor(t, path, testDebounce, app, nil)

	for i := 0; i < 5; i++ {
		r.hup <- syscall.SIGHUP
	}
	waitApply(t, app)

	// One debounce window plus scheduling slack: a second Apply would have
	// completed by now if the burst had not been absorbed.
	time.Sleep(10 * testDebounce)
	if got := app.count(); got != 1 {
		t.Fatalf("Apply called %d times for a burst of 5 signals, want 1", got)
	}
}

// TestSignalsAroundDebounceBoundaryApplyOncePerBurst stresses the race where a
// signal is still queued when the debounce timer fires: select may pick the
// timer first, and without draining the queue the same burst would produce a
// second load. Every signal here is sent before the first Apply of its
// iteration starts, so exactly one Apply is allowed per iteration. A later
// Apply is tolerated only if a signal was sent after the previous Apply had
// already started (a genuinely newer configuration); that is the documented
// behaviour, asserted rather than assumed.
func TestSignalsAroundDebounceBoundaryApplyOncePerBurst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	writeConfig(t, path, baseConfig)

	const (
		iterations = 100
		signals    = 4
		debounce   = 2 * time.Millisecond
		quiet      = 2 * debounce // lets a spurious extra Apply surface
	)

	app := newFakeApplier()
	r := startSupervisor(t, path, debounce, app, nil)

	// fakeApplier announces each Apply on a small channel that this stress test
	// does not wait on; consume it so Apply never blocks.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-app.appliedCh:
			case <-stop:
				return
			}
		}
	}()

	for i := 0; i < iterations; i++ {
		base := app.count()
		var sends []time.Time

		// The first signal opens the window. The others land close to its
		// close, where they can still be buffered when the timer becomes ready.
		send := func() {
			r.hup <- syscall.SIGHUP
			sends = append(sends, time.Now())
		}
		send()
		time.Sleep(debounce / 2)
		send()
		send()
		time.Sleep(debounce / 4)
		for j := 3; j < signals; j++ {
			send()
		}

		waitFor(t, "Apply", func() bool { return app.count() > base })
		time.Sleep(quiet)

		stamps := app.stampsFrom(base)
		if len(stamps) == 0 {
			t.Fatalf("iteration %d: no Apply recorded", i)
		}
		for k := 1; k < len(stamps); k++ {
			legit := false
			for _, sent := range sends {
				if sent.After(stamps[k-1]) {
					legit = true
					break
				}
			}
			if !legit {
				t.Fatalf("iteration %d: %d Applies for one burst of %d signals; Apply #%d started at %s but no signal arrived after the previous Apply at %s (sends: %v)",
					i, len(stamps), len(sends), k, stamps[k], stamps[k-1], sends)
			}
		}
	}
}

func TestSignalAfterCompletionAppliesAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	writeConfig(t, path, baseConfig)

	app := newFakeApplier()
	r := startSupervisor(t, path, testDebounce, app, nil)

	r.hup <- syscall.SIGHUP
	waitApply(t, app)
	r.hup <- syscall.SIGHUP
	waitApply(t, app)

	waitFor(t, "two Applies", func() bool { return app.count() == 2 })
}

func TestStructuralErrorRejectsAndKeepsCurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	writeConfig(t, path, baseConfig)

	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	app := newFakeApplier()
	r := startSupervisor(t, path, testDebounce, app, log)

	r.hup <- syscall.SIGHUP
	good := waitApply(t, app)
	if app.Current() != good {
		t.Fatalf("Current = %p, want the applied config %p", app.Current(), good)
	}

	writeConfig(t, path, duplicateConfig)
	r.hup <- syscall.SIGHUP
	// Wait for the diagnostic line too: logDiagnostics writes the summary and
	// then each finding as separate records, so the summary alone can be
	// observed before the finding exists.
	waitFor(t, "structural reject log", func() bool {
		return logs.Contains("reload rejected") && logs.Contains("duplicate monitor id")
	})

	if got := app.count(); got != 1 {
		t.Fatalf("Apply called %d times, want 1 (structural reject must not apply)", got)
	}
	if app.Current() != good {
		t.Fatalf("Current changed after a rejected reload: %p, want %p", app.Current(), good)
	}
	if !logs.Contains("duplicate monitor id") {
		t.Errorf("reject log does not name the diagnostic:\n%s", logs.String())
	}
}

func TestNonReloadableChangeIsRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	writeConfig(t, path, baseConfig)

	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	app := newFakeApplier()
	r := startSupervisor(t, path, testDebounce, app, log)

	r.hup <- syscall.SIGHUP
	good := waitApply(t, app)

	writeConfig(t, path, otherListenConfig)
	r.hup <- syscall.SIGHUP
	waitFor(t, "restart-required log", func() bool { return logs.Contains("risu.listen") })

	if got := app.count(); got != 1 {
		t.Fatalf("Apply called %d times, want 1 (restart-required change must not apply)", got)
	}
	if app.Current() != good {
		t.Fatalf("Current changed after a restart-required reload")
	}
	if !logs.Contains("reload rejected: restart required") {
		t.Errorf("reject log does not use the documented message:\n%s", logs.String())
	}
}

func TestApplyErrorKeepsSupervisorRunning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	writeConfig(t, path, baseConfig)

	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	app := newFakeApplier()
	app.failNext(errors.New("boom"))
	r := startSupervisor(t, path, testDebounce, app, log)

	r.hup <- syscall.SIGHUP
	waitApply(t, app)
	if app.Current() != nil {
		t.Fatalf("Current = %+v after a failed Apply, want nil", app.Current())
	}

	r.hup <- syscall.SIGHUP
	cfg := waitApply(t, app)
	if cfg == nil {
		t.Fatal("second Apply got a nil config")
	}
	if got := app.Current(); got != cfg {
		t.Fatalf("Current = %p after a successful Apply, want %p", got, cfg)
	}
	if got := app.count(); got != 2 {
		t.Fatalf("Apply called %d times, want 2", got)
	}
	if !logs.Contains("configuration reload failed") {
		t.Errorf("apply failure was not logged:\n%s", logs.String())
	}
}

func TestCancelStopsRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	writeConfig(t, path, baseConfig)

	t.Run("with signal channel", func(t *testing.T) {
		r := startSupervisor(t, path, testDebounce, newFakeApplier(), nil)
		r.cancel()
		select {
		case <-r.done:
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return after ctx cancel")
		}
	})

	t.Run("nil signal channel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			New(path, testDebounce, newFakeApplier(), nil).Run(ctx, nil)
		}()
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Run with a nil hup channel did not return after ctx cancel")
		}
	})
}

func TestAccessOnlyChangeIsApplied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	writeConfig(t, path, baseConfig)

	app := newFakeApplier()
	r := startSupervisor(t, path, testDebounce, app, nil)

	r.hup <- syscall.SIGHUP
	before := waitApply(t, app)

	writeConfig(t, path, accessOnlyConfig)
	r.hup <- syscall.SIGHUP
	after := waitApply(t, app)

	if before.Fingerprint() != after.Fingerprint() {
		t.Fatalf("test fixture also changed the fingerprint (%s -> %s); the access-only premise is broken",
			before.Fingerprint(), after.Fingerprint())
	}
	if !after.Access.PublicStatus || len(after.Access.Tokens) != 1 {
		t.Fatalf("access block did not resolve in the applied config: %+v", after.Access)
	}
	waitFor(t, "two Applies", func() bool { return app.count() == 2 })
}

// TestNonReloadableChangesAllowsCORSOrigins pins that risu.cors_origins is
// reloadable: the supervisor must apply a change to it, not reject the
// configuration as restart-required. It is read on every Apply, like the rest of
// the API configuration, not once at startup.
func TestNonReloadableChangesAllowsCORSOrigins(t *testing.T) {
	old := &config.Config{Risu: config.Risu{CORSOrigins: []string{"https://a.example.com"}}}
	next := &config.Config{Risu: config.Risu{CORSOrigins: []string{"https://b.example.com", "http://localhost:8080"}}}

	if changes := NonReloadableChanges(old, next); len(changes) != 0 {
		t.Fatalf("NonReloadableChanges = %v, want none for risu.cors_origins", changes)
	}
}

// TestNonReloadableChangesNetworkingTimeouts pins the two inbound timeouts as
// restart-only: the HTTP server is built once, so a reload that changes either
// one is rejected and the change is reported with both the old and the new
// value. A change to an unrelated field is not rejected.
func TestNonReloadableChangesNetworkingTimeouts(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{Risu: config.Risu{Networking: config.Networking{
			ReadTimeout: 30 * time.Second,
			IdleTimeout: 2 * time.Minute,
		}}}
	}

	tests := []struct {
		name    string
		mutate  func(*config.Config)
		wantKey string
		wantMsg string
	}{
		{
			name:    "read timeout changed",
			mutate:  func(c *config.Config) { c.Risu.Networking.ReadTimeout = 45 * time.Second },
			wantKey: "risu.networking.read_timeout",
			wantMsg: "30s -> 45s",
		},
		{
			name:    "idle timeout changed",
			mutate:  func(c *config.Config) { c.Risu.Networking.IdleTimeout = 90 * time.Second },
			wantKey: "risu.networking.idle_timeout",
			wantMsg: "2m0s -> 1m30s",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old, next := base(), base()
			tt.mutate(next)

			changes := NonReloadableChanges(old, next)
			if len(changes) != 1 {
				t.Fatalf("NonReloadableChanges = %v, want exactly one change", changes)
			}
			if !strings.Contains(changes[0], tt.wantKey) {
				t.Errorf("change = %q, want it to name %s", changes[0], tt.wantKey)
			}
			if !strings.Contains(changes[0], tt.wantMsg) {
				t.Errorf("change = %q, want it to carry %q", changes[0], tt.wantMsg)
			}
		})
	}

	t.Run("unrelated change is reloadable", func(t *testing.T) {
		old, next := base(), base()
		next.Risu.Name = "edge-2"
		next.Risu.CORSOrigins = []string{"https://panel.example"}

		if changes := NonReloadableChanges(old, next); len(changes) != 0 {
			t.Fatalf("NonReloadableChanges = %v, want none for an unrelated change", changes)
		}
	})
}
