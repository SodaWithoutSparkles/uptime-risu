package cli

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/maintenance"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// retentionText appends a `retention:` block to one of runtimeConfig's
// configurations.
func retentionText(retention string) string {
	return runtimeConfig("retention", "mon", testAccessToken, false, "") + retention
}

// TestMaintenancePolicyMapsRetention pins the config.Retention →
// maintenance.Policy mapping, including the loader's defaults when the section
// is absent and the nil-configuration case that disables maintenance.
func TestMaintenancePolicyMapsRetention(t *testing.T) {
	// runtimeConfig's monitor uses `defaults.timeout: 5s`, so the lag covers 5s.
	defaults := maintenance.Policy{
		Results:          config.DefaultResultsRetention,
		Intervals:        config.DefaultIntervalsRetention,
		Rollups:          config.DefaultRollupsRetention,
		Transitions:      config.DefaultTransitionsRetention,
		Incidents:        config.DefaultIncidentsRetention,
		Silences:         config.DefaultSilencesRetention,
		CleanupInterval:  config.DefaultCleanupInterval,
		Bucket:           config.DefaultRollupBucket,
		LateCommitWindow: 5 * time.Second,
		AttemptsWindow:   config.DefaultRateLimitWindow,
	}
	if got := maintenancePolicy(nil); got != (maintenance.Policy{}) {
		t.Errorf("maintenancePolicy(nil) = %+v, want the zero policy (disabled)", got)
	}
	if got := maintenancePolicy(loadRuntimeConfig(t, retentionText(""))); got != defaults {
		t.Errorf("maintenancePolicy(defaults) = %+v, want %+v", got, defaults)
	}

	custom := loadRuntimeConfig(t, retentionText(`
retention:
  results: 2h
  intervals: 3h
  rollups: 48h
  transitions: 24h
  incidents: 12h
  silences: 72h
  cleanup_interval: 30s
  rollup_bucket: 15m
`))
	want := maintenance.Policy{
		Results:          2 * time.Hour,
		Intervals:        3 * time.Hour,
		Rollups:          48 * time.Hour,
		Transitions:      24 * time.Hour,
		Incidents:        12 * time.Hour,
		Silences:         72 * time.Hour,
		CleanupInterval:  30 * time.Second,
		Bucket:           15 * time.Minute,
		LateCommitWindow: 5 * time.Second,
		AttemptsWindow:   config.DefaultRateLimitWindow,
	}
	if got := maintenancePolicy(custom); got != want {
		t.Errorf("maintenancePolicy(custom) = %+v, want %+v", got, want)
	}
}

// TestMaintenancePolicyAttemptsWindow covers the ledger retention window: an
// enabled rate limit retains its own window, so an attempt the active budget
// still counts can never be pruned. With the limit disabled the ledger is
// unused, and a fixed day bounds its growth.
func TestMaintenancePolicyAttemptsWindow(t *testing.T) {
	cfg := loadRuntimeConfig(t, runtimeConfig("ledger", "mon", testAccessToken, false, "")+`
notifications:
  rate_limit: 4
  rate_limit_window: 45s
`)
	if got := maintenancePolicy(cfg).AttemptsWindow; got != 45*time.Second {
		t.Errorf("AttemptsWindow = %s, want the rate-limit window 45s", got)
	}

	for _, c := range []struct {
		name string
		cfg  *config.Config
	}{
		{"zero limit", &config.Config{Notifications: &config.Notifications{RateLimit: 0, RateLimitWindow: time.Minute}}},
		{"no notifications block", &config.Config{}},
	} {
		if got := maintenancePolicy(c.cfg).AttemptsWindow; got != 24*time.Hour {
			t.Errorf("%s: AttemptsWindow = %s, want the 24h fallback", c.name, got)
		}
	}
}

// TestMaintenancePolicyLateCommitWindow pins the lag's source: the widest
// enabled, non-push monitor timeout. A check that starts inside a closed bucket
// can commit its transition that much later, so the warm-tier watermark has to
// lag that far behind to re-roll the bucket it lands in. Push monitors run no
// check and disabled monitors are not evaluated, so neither widens the lag.
func TestMaintenancePolicyLateCommitWindow(t *testing.T) {
	cfg := loadRuntimeConfig(t, `
risu:
  name: lateness
  listen: 127.0.0.1:0

defaults:
  interval: 4h
  timeout: 5s

monitors:
  - id: quick
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    timeout: 30s
  - id: slow
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    timeout: 10m
  - id: off
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    timeout: 30m
    enabled: false
  - id: heartbeat
    type: push
    interval: 1h
    timeout: 45m
    push:
      token: push-heartbeat-token-0123456789abcdef

access:
  tokens:
    - name: admin
      role: admin
      token: access-token-0123456789abcdef0123
`)
	if got := maintenancePolicy(cfg).LateCommitWindow; got != 10*time.Minute {
		t.Errorf("LateCommitWindow = %s, want the widest enabled check timeout, 10m", got)
	}

	// A configuration without an enabled check has no late-commit window: one
	// bucket alone is the lag.
	if got := maintenancePolicy(loadRuntimeConfig(t, `
risu:
  name: no-checks
  listen: 127.0.0.1:0

monitors:
  - id: dashboard
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    enabled: false
`)).LateCommitWindow; got != 0 {
		t.Errorf("LateCommitWindow without an enabled check = %s, want 0", got)
	}
}

// repairWindowConfig renders a configuration with an optional HTTP monitor of
// the given timeout and the given results retention. An empty timeout removes
// the monitor: the widest enabled check timeout is then zero.
func repairWindowConfig(timeout, results string) string {
	monitors := ""
	if timeout != "" {
		monitors = fmt.Sprintf(`
monitors:
  - id: slow
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    interval: 1h
    timeout: %s
`, timeout)
	}
	return fmt.Sprintf(`risu:
  name: repair-window
  listen: 127.0.0.1:0

retention:
  results: %s
%s
access:
  tokens:
    - name: admin
      role: admin
      token: access-token-0123456789abcdef0123
`, results, monitors)
}

// TestRepairWindowLateCommitHighWater pins D11.7: the maintenance policy's
// late-commit window is a high-water mark, not a pure function of the current
// configuration. A monitor removed (or disabled) while its check is in flight
// must not shrink the lag the runner needs to re-roll the bucket that check can
// still commit into. The hold is measured from the first moment the smaller
// configuration was seen, not from the last raise: a 30m window that shrinks
// 10m after the raise still holds for a full 30m from the shrink. A wider
// timeout applies at once.
func TestRepairWindowLateCommitHighWater(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC))
	w := newRepairWindow(clk)

	slow := loadRuntimeConfig(t, repairWindowConfig("30m", "2h"))
	medium := loadRuntimeConfig(t, repairWindowConfig("10m", "3h"))

	// t0: the first call adopts the configuration's window.
	if got := w.policy(slow).LateCommitWindow; got != 30*time.Minute {
		t.Fatalf("initial LateCommitWindow = %s, want 30m", got)
	}

	// t10: the 30m monitor is replaced by a 10m one, so the pure policy says
	// 10m, but the 30m monitor's check may still be in flight at t10. The hold
	// starts now. The rest of the policy is the current configuration's, so a
	// retention reload still applies while the window is held.
	clk.Advance(10 * time.Minute)
	held := w.policy(medium)
	if held.LateCommitWindow != 30*time.Minute {
		t.Errorf("LateCommitWindow after the shrink = %s, want the held 30m", held.LateCommitWindow)
	}
	if held.Results != 3*time.Hour {
		t.Errorf("held policy Results = %s, want the current 3h", held.Results)
	}

	// t29: still held, 19m after the shrink.
	clk.Advance(19 * time.Minute)
	if got := w.policy(medium).LateCommitWindow; got != 30*time.Minute {
		t.Errorf("LateCommitWindow 19m after the shrink = %s, want the held 30m", got)
	}

	// t39: 29m after the shrink, still held. A window measured from the raise
	// would have decayed at t30; this one must not.
	clk.Advance(10 * time.Minute)
	if got := w.policy(medium).LateCommitWindow; got != 30*time.Minute {
		t.Errorf("LateCommitWindow 29m after the shrink = %s, want the held 30m; the hold runs from the shrink, not the raise", got)
	}

	// t40: one full window after the shrink, no check started under 30m can
	// still commit, so the window follows the configuration again.
	clk.Advance(time.Minute)
	if got := w.policy(medium).LateCommitWindow; got != 10*time.Minute {
		t.Errorf("LateCommitWindow 30m after the shrink = %s, want the current 10m", got)
	}

	// t45-t46: a wider timeout applies immediately, and its hold starts here.
	clk.Advance(5 * time.Minute)
	if got := w.policy(slow).LateCommitWindow; got != 30*time.Minute {
		t.Errorf("LateCommitWindow after adding a 30m monitor = %s, want 30m at once", got)
	}

	// t55-t57: shrink, return to the held width, shrink again. The return is
	// not a shrink, so it ends the pending one; the second shrink starts a
	// fresh hold. Checks that started at t56 under the still-current 30m
	// timeout commit until t86, so the window must not decay at t85.
	clk.Advance(10 * time.Minute) // t56
	if got := w.policy(slow).LateCommitWindow; got != 30*time.Minute {
		t.Errorf("LateCommitWindow back at the held width = %s, want 30m", got)
	}
	clk.Advance(time.Minute) // t57
	if got := w.policy(medium).LateCommitWindow; got != 30*time.Minute {
		t.Errorf("LateCommitWindow after the second shrink = %s, want the held 30m", got)
	}
	clk.Advance(29 * time.Minute) // t86
	if got := w.policy(medium).LateCommitWindow; got != 30*time.Minute {
		t.Errorf("LateCommitWindow 29m after the second shrink = %s, want the held 30m; the hold restarted after the equal policy", got)
	}
	clk.Advance(time.Minute) // t87
	if got := w.policy(medium).LateCommitWindow; got != 10*time.Minute {
		t.Errorf("LateCommitWindow 30m after the second shrink = %s, want the current 10m", got)
	}
}

// TestRepairWindowObserveHoldsAcrossSilentShrink pins D12.6: a reload observes
// the window directly, so a monitor that is added and removed between two
// maintenance cycles still raises the high-water mark. The policy callback is
// not called between the two observations here, which is exactly the gap the
// old code could not see: the cycle only ever sampled the current
// configuration, and by then the slow monitor was already gone.
func TestRepairWindowObserveHoldsAcrossSilentShrink(t *testing.T) {
	start := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	clk := clock.NewFake(start)
	w := newRepairWindow(clk)

	slow := loadRuntimeConfig(t, repairWindowConfig("30m", "2h"))
	quiet := loadRuntimeConfig(t, repairWindowConfig("", "2h"))

	// t0: a reload applies a 30m monitor. Observe raises the window now, not
	// at the next policy call.
	w.Observe(slow, clk.Now())
	// t1: the next reload removes it. Still no policy call in between, so the
	// only way the hold can exist is the observation at reload time.
	clk.Advance(time.Minute)
	w.Observe(quiet, clk.Now())

	// t1: the first policy call after both reloads must already hold 30m. The
	// current configuration alone would say zero.
	if got := w.policy(quiet).LateCommitWindow; got != 30*time.Minute {
		t.Fatalf("LateCommitWindow after observe-only raise and shrink = %s, want the held 30m", got)
	}

	// t30: 29m after the shrink, still held.
	clk.Advance(29 * time.Minute)
	if got := w.policy(quiet).LateCommitWindow; got != 30*time.Minute {
		t.Errorf("LateCommitWindow 29m after the observed shrink = %s, want the held 30m", got)
	}

	// t31: a full window after the shrink, no check started under 30m can
	// still commit, so the window follows the configuration again.
	clk.Advance(time.Minute)
	if got := w.policy(quiet).LateCommitWindow; got != 0 {
		t.Errorf("LateCommitWindow 30m after the observed shrink = %s, want the current 0", got)
	}
}

// TestDaemonRuntimeApplyObservesRepairWindow pins the wiring: Apply observes
// every configuration it installs, so the maintenance cycle sees the raise even
// when it never asked for a policy while the slow monitor was configured.
func TestDaemonRuntimeApplyObservesRepairWindow(t *testing.T) {
	slow := loadRuntimeConfig(t, repairWindowConfig("30m", "2h"))
	quiet := loadRuntimeConfig(t, repairWindowConfig("", "2h"))
	f := newRuntimeFixture(t, quiet)

	// The fixture starts with a window of zero. Both reloads happen at the same
	// fake instant, and neither calls policy: only Apply's observation can
	// raise the held mark.
	if err := f.rt.Apply(context.Background(), slow); err != nil {
		t.Fatalf("Apply(slow): %v", err)
	}
	if err := f.rt.Apply(context.Background(), quiet); err != nil {
		t.Fatalf("Apply(quiet): %v", err)
	}

	if got := f.rt.window.policy(f.rt.Current()).LateCommitWindow; got != 30*time.Minute {
		t.Fatalf("LateCommitWindow after reloads that removed the slow monitor = %s, want the held 30m", got)
	}

	// The hold is still measured from the shrink, so the full window must pass
	// before it decays.
	f.clk.Advance(29 * time.Minute)
	if got := f.rt.window.policy(f.rt.Current()).LateCommitWindow; got != 30*time.Minute {
		t.Errorf("LateCommitWindow 29m after the shrink = %s, want the held 30m", got)
	}
	f.clk.Advance(time.Minute)
	if got := f.rt.window.policy(f.rt.Current()).LateCommitWindow; got != 0 {
		t.Errorf("LateCommitWindow 30m after the shrink = %s, want the current 0", got)
	}
}

// TestDaemonRuntimeCurrentRetentionFollowsReload proves the policy function's
// source moves with a successful Apply, and that Current stays readable after
// Stop (the maintenance goroutine joins during shutdown).
func TestDaemonRuntimeCurrentRetentionFollowsReload(t *testing.T) {
	first := loadRuntimeConfig(t, retentionText(`
retention:
  results: 1h
  silences: 10h
  cleanup_interval: 5m
`))
	f := newRuntimeFixture(t, first)

	if got := maintenancePolicy(f.rt.Current()).Results; got != time.Hour {
		t.Fatalf("initial retention.results = %s, want 1h", got)
	}
	if got := maintenancePolicy(f.rt.Current()).Silences; got != 10*time.Hour {
		t.Fatalf("initial retention.silences = %s, want 10h", got)
	}

	second := loadRuntimeConfig(t, retentionText(`
retention:
  results: 2s
  intervals: 3s
  silences: 45s
  cleanup_interval: 200ms
  rollup_bucket: 2h
`))
	if err := f.rt.Apply(context.Background(), second); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	got := maintenancePolicy(f.rt.Current())
	want := maintenance.Policy{
		Results:          2 * time.Second,
		Intervals:        3 * time.Second,
		Rollups:          config.DefaultRollupsRetention,
		Transitions:      config.DefaultTransitionsRetention,
		Incidents:        config.DefaultIncidentsRetention,
		Silences:         45 * time.Second,
		CleanupInterval:  200 * time.Millisecond,
		Bucket:           2 * time.Hour,
		LateCommitWindow: 5 * time.Second,
		AttemptsWindow:   config.DefaultRateLimitWindow,
	}
	if got != want {
		t.Errorf("policy after reload = %+v, want %+v", got, want)
	}

	f.rt.Stop()
	if f.rt.Current() != second {
		t.Error("Current after Stop did not return the last applied configuration")
	}
}

// TestRisudDaemonPrunesExpiredResults is the daemon-level proof that the
// maintenance runner is wired in: an old result row is deleted by the boot
// cleanup under a one-second retention and a 200 ms cleanup interval. It polls
// a read-only connection instead of sleeping for a fixed period, so a slow
// machine fails by deadline rather than by a race.
func TestRisudDaemonPrunesExpiredResults(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	dir := t.TempDir()
	dataDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatalf("create data directory: %v", err)
	}
	dbPath := filepath.Join(dataDir, DatabaseFile)

	// Seed a result from before the retention window, for a monitor the daemon
	// does not run, so the engine's own results cannot confuse the count. The
	// row is a whole hour old while the warm tier seeds two 1m buckets before
	// the current minute, so it is older than the seed: no rollup will ever need
	// it and the boot cleanup must delete it.
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	if err := db.RecordCheck(context.Background(), store.CheckResult{
		MonitorID: "stale",
		At:        time.Now().UTC().Add(-time.Hour),
		Class:     model.ResultOK,
		OK:        true,
	}); err != nil {
		t.Fatalf("seed old result: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}

	cfgPath := filepath.Join(dir, "risu.yaml")
	configText := fmt.Sprintf(`
risu:
  name: retention
  listen: 127.0.0.1:0

defaults:
  interval: 1h
  timeout: 2s

monitors:
  - id: web
    type: http
    url: %s
    allow_private: true

retention:
  results: 1s
  cleanup_interval: 200ms
  rollup_bucket: 1m

access:
  tokens:
    - name: admin
      role: admin
      token: access-token-0123456789abcdef0123
`, target.URL)
	if err := os.WriteFile(cfgPath, []byte(configText), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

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
	_ = waitForAddress(t, stderr)

	deadline := time.Now().Add(2 * time.Second)
	for {
		if staleResults(t, dbPath) == 0 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-code
			t.Fatalf("the old result was not pruned within 2s; stderr=%q", stderr.String())
		}
		time.Sleep(50 * time.Millisecond)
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

// staleResults counts the seeded monitor's rows through a read-only connection,
// so polling never runs a migration or contends with the daemon's writer.
func staleResults(t *testing.T, dbPath string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatalf("open read-only database: %v", err)
	}
	defer db.Close()

	var n int
	if err := db.QueryRow(`SELECT count(*) FROM results WHERE monitor_id = 'stale'`).Scan(&n); err != nil {
		t.Fatalf("count stale results: %v", err)
	}
	return n
}
