//go:build resource

package engine_test

// Phase 7 §14.3 resource evidence. This file is behind the `resource` build tag
// because it is the slow, whole-system harness: 100 monitors against a real
// HTTP target, 50 concurrent SSE clients through the real API, and a mass
// execution-error storm through the real notification lifecycle. `go test ./...`
// does not compile it.
//
// Run it with:
//
//	go test -run TestPhase7Resource -tags resource -v ./internal/engine
//
// The process writes its own RSS and its cgroup's memory.peak to the test log
// at the end; the documentation in docs/development/benchmarks.md records those numbers and
// how the process was constrained (a systemd user scope with MemoryMax=100M).

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/api"
	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/notify"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

const (
	resourceMonitorCount = 100
	resourceInterval     = 30 * time.Second
	resourceConcurrency  = 8
	resourceSSEClients   = 50
	resourceSSEHeartbeat = 15 * time.Second // api.defaultHeartbeat, unexported
)

// resourceBase is a fixed instant so every run drives the same schedule.
var resourceBase = time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)

func resourceLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// waitFor polls cond until it holds or d elapses, then fails with what.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", d, what)
}

func loadResourceConfig(t *testing.T, yaml string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	cfg, diags := config.Load(path, config.Options{})
	for _, d := range diags.Errors {
		t.Errorf("fixture configuration error: %s: %s", d.Path, d.Message)
	}
	if cfg == nil {
		t.Fatalf("fixture configuration did not load: %+v", diags)
	}
	return cfg
}

// TestPhase7Resource is the whole §14.3 resource harness. Subtests share one
// process so the memory figures describe the sum of the workloads.
func TestPhase7Resource(t *testing.T) {
	t.Run("Monitors100", testResourceMonitors)
	t.Run("SSE50", testResourceSSE)
	t.Run("NotificationStorm", testResourceNotificationStorm)

	logProcessMemory(t)
}

// target is the HTTP target all 100 monitors check. It can block every request
// on a gate (to prove the scheduler skips rather than queues) and count
// per-monitor concurrency (to prove a monitor never runs twice at once).
type target struct {
	gate chan struct{}

	counts   []atomic.Int64 // executions per monitor
	inFlight []atomic.Int64 // concurrent executions per monitor
	total    atomic.Int64
	blocked  atomic.Int64
	active   atomic.Int64
	maxTotal atomic.Int64
	fail     atomic.Bool // when set, every response is 500
}

func newTarget(n int) *target {
	return &target{
		gate:     make(chan struct{}),
		counts:   make([]atomic.Int64, n),
		inFlight: make([]atomic.Int64, n),
	}
}

func (tg *target) release() {
	select {
	case <-tg.gate:
	default:
		close(tg.gate)
	}
}

func (tg *target) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := -1
		if rest, ok := strings.CutPrefix(r.URL.Path, "/mon-"); ok {
			if n, err := strconv.Atoi(rest); err == nil && n >= 0 && n < len(tg.counts) {
				idx = n
			}
		}
		tg.total.Add(1)
		if idx >= 0 {
			tg.counts[idx].Add(1)
			tg.inFlight[idx].Add(1)
			defer tg.inFlight[idx].Add(-1)
		}
		cur := tg.active.Add(1)
		defer tg.active.Add(-1)
		for {
			old := tg.maxTotal.Load()
			if cur <= old || tg.maxTotal.CompareAndSwap(old, cur) {
				break
			}
		}

		select {
		case <-tg.gate:
		default:
			tg.blocked.Add(1)
			<-tg.gate
		}

		if tg.fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}

func monitorsYAML(url string) string {
	var sb strings.Builder
	sb.WriteString("risu:\n  name: phase7-resource\n")
	sb.WriteString(fmt.Sprintf("  concurrency: %d\n  script_concurrency: %d\n", resourceConcurrency, resourceConcurrency))
	sb.WriteString("defaults:\n  interval: 30s\n  timeout: 5s\n")
	sb.WriteString("monitors:\n")
	for i := 0; i < resourceMonitorCount; i++ {
		sb.WriteString(fmt.Sprintf("  - id: mon-%02d\n    type: http\n    url: %s/mon-%02d\n    allow_private: true\n", i, url, i))
	}
	return sb.String()
}

// testResourceMonitors proves three things about the 100-monitor workload:
//
//  1. the engine runs every monitor at boot;
//  2. a monitor that is due while its previous execution is in flight is
//     SKIPPED, not queued: ten intervals pass while all slots are occupied and
//     not one extra execution is started, and after the gate opens each monitor
//     runs exactly once (no catch-up burst);
//  3. memory stays bounded across eleven intervals of steady state.
func testResourceMonitors(t *testing.T) {
	clk := clock.NewFake(resourceBase)
	tg := newTarget(resourceMonitorCount)
	srv := httptest.NewServer(tg.handler())
	defer srv.Close()

	cfg := loadResourceConfig(t, monitorsYAML(srv.URL))
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()

	b := bus.New()
	eng, err := engine.New(cfg, db, b, clk, resourceLogger())
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- eng.Run(ctx) }()

	// Phase A: all slots occupied, all requests blocked on the gate.
	waitFor(t, 10*time.Second, "the 8 concurrency slots to fill", func() bool {
		return tg.total.Load() == resourceConcurrency
	})
	if got := tg.blocked.Load(); got != resourceConcurrency {
		t.Fatalf("blocked checks = %d, want %d", got, resourceConcurrency)
	}

	// Ten intervals pass while every slot is busy. A queueing scheduler would
	// record ~100 pending executions per interval; the engine must start none.
	for i := 0; i < 10; i++ {
		clk.Advance(resourceInterval)
	}
	time.Sleep(50 * time.Millisecond) // let each timer wake settle
	if got := tg.total.Load(); got != resourceConcurrency {
		t.Fatalf("executions while saturated = %d, want %d: due checks were queued, not skipped", got, resourceConcurrency)
	}

	// Open the gate. The eight monitors whose execution was in flight during the
	// ten missed intervals run ONCE more, late (the documented §7 "runs late —
	// once" rule); the other 92 run exactly once. What must not happen is a
	// replay of every missed interval: 100×(1+10) executions.
	tg.release()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && tg.total.Load() != int64(resourceMonitorCount+resourceConcurrency) {
		time.Sleep(2 * time.Millisecond)
	}
	// Give a queueing scheduler time to reveal itself before asserting.
	time.Sleep(100 * time.Millisecond)
	if got := tg.total.Load(); got != int64(resourceMonitorCount+resourceConcurrency) {
		// Include the engine's view: how many monitors it still considers
		// running, and what next_check_at says, tells whether the loop stalled
		// or the HTTP requests are stuck.
		snap, _ := eng.Snapshot(context.Background())
		var unknown int
		for _, m := range snap.Monitors {
			if m.State != model.StateUp {
				unknown++
			}
		}
		t.Fatalf("executions after release = %d (active=%d blocked=%d snapped monitors=%d not-UP=%d), want %d = 100 first runs + 8 late-once runs",
			got, tg.active.Load(), tg.blocked.Load(), len(snap.Monitors), unknown,
			resourceMonitorCount+resourceConcurrency)
	}
	baseCounts := make([]int64, resourceMonitorCount)
	late := 0
	for i := 0; i < resourceMonitorCount; i++ {
		baseCounts[i] = tg.counts[i].Load()
		switch baseCounts[i] {
		case 1:
		case 2:
			late++
		default:
			t.Fatalf("monitor %d executions = %d after the saturated interval, want 1 (late once) or 2 (was in flight): a skipped interval was replayed",
				i, baseCounts[i])
		}
	}
	if late != resourceConcurrency {
		t.Fatalf("monitors that ran late once = %d, want %d (exactly the in-flight batch)", late, resourceConcurrency)
	}
	if got := tg.maxTotal.Load(); got > resourceConcurrency {
		t.Fatalf("peak concurrent executions = %d, want at most %d", got, resourceConcurrency)
	}

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	goroutinesBefore := runtime.NumGoroutine()

	// Phase B: ten healthy intervals. After each advance every monitor must run
	// exactly once more.
	for round := 1; round <= 10; round++ {
		next := clk.Now().Add(resourceInterval)
		waitFor(t, 10*time.Second, fmt.Sprintf("round %d timer", round), func() bool {
			return clk.HasTimerAt(next)
		})
		clk.Advance(resourceInterval)
		waitFor(t, 30*time.Second, fmt.Sprintf("round %d to complete", round), func() bool {
			return tg.total.Load() == int64(resourceMonitorCount*(round+1)+resourceConcurrency)
		})
		for i := 0; i < resourceMonitorCount; i++ {
			if got, want := tg.counts[i].Load(), baseCounts[i]+int64(round); got != want {
				t.Fatalf("round %d: monitor %d executions = %d, want %d", round, i, got, want)
			}
		}
	}
	if got := tg.maxTotal.Load(); got > resourceConcurrency {
		t.Fatalf("peak concurrent executions = %d, want at most %d", got, resourceConcurrency)
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	growth := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("heap: before=%0.1f MiB after=%0.1f MiB growth=%0.1f MiB; goroutines before=%d after=%d; peak concurrent checks=%d",
		float64(before.HeapAlloc)/(1<<20), float64(after.HeapAlloc)/(1<<20),
		float64(growth)/(1<<20), goroutinesBefore, runtime.NumGoroutine(), tg.maxTotal.Load())
	if growth > 64<<20 {
		t.Fatalf("heap grew by %0.1f MiB over 10 steady intervals, want < 64 MiB: memory is not bounded", float64(growth)/(1<<20))
	}
	if after.HeapAlloc > 128<<20 {
		t.Fatalf("heap after steady state = %0.1f MiB, want < 128 MiB", float64(after.HeapAlloc)/(1<<20))
	}
	// 100 monitors × 11 results + 100 first transitions at most.
	if snap, err := eng.Snapshot(context.Background()); err != nil {
		t.Fatalf("Snapshot: %v", err)
	} else if len(snap.Monitors) != resourceMonitorCount {
		t.Fatalf("snapshot monitors = %d, want %d", len(snap.Monitors), resourceMonitorCount)
	}

	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run returned %v, want nil on cancellation", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("engine did not stop within 15s")
	}
}

// sseClient is one subscriber reading frames from the real SSE handler.
type sseClient struct {
	cancel     context.CancelFunc
	subscribed chan struct{}
	done       chan struct{}
	sawEvent   atomic.Bool
	sawBeat    atomic.Bool
	err        error
}

func startSSEClients(t *testing.T, url string, n int) []*sseClient {
	t.Helper()
	clients := make([]*sseClient, n)
	var wg sync.WaitGroup
	for i := range clients {
		reqCtx, cancel := context.WithCancel(context.Background())
		c := &sseClient{cancel: cancel, subscribed: make(chan struct{}), done: make(chan struct{})}
		clients[i] = c
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(c.done)

			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url+"/api/v1/events", nil)
			if err != nil {
				c.err = err
				close(c.subscribed)
				return
			}
			resp, err := (&http.Client{}).Do(req)
			if err != nil {
				c.err = err
				close(c.subscribed)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
				c.err = fmt.Errorf("status %d: %s", resp.StatusCode, body)
				close(c.subscribed)
				return
			}
			// The handler subscribes before writing its headers, so once Do
			// returns the subscription exists and no event can be missed.
			close(c.subscribed)
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				switch line := sc.Text(); {
				case line == ": heartbeat":
					c.sawBeat.Store(true)
				case strings.HasPrefix(line, "event: transition"):
					c.sawEvent.Store(true)
				}
			}
			if err := sc.Err(); err != nil && reqCtx.Err() == nil {
				c.err = err
			}
		}()
	}
	t.Cleanup(func() {
		for _, c := range clients {
			c.cancel()
		}
		wg.Wait()
	})
	return clients
}

// testResourceSSE drives 50 concurrent SSE connections through the real router
// and httptest server: each one subscribes, receives a real committed
// transition, receives a heartbeat, and disconnects cleanly.
func testResourceSSE(t *testing.T) {
	clk := clock.NewFake(resourceBase)
	tg := newTarget(resourceMonitorCount)
	srv := httptest.NewServer(tg.handler())
	defer srv.Close()
	tg.release() // no blocking in this scenario

	cfg := loadResourceConfig(t, monitorsYAML(srv.URL))
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()

	b := bus.New()
	eng, err := engine.New(cfg, db, b, clk, resourceLogger())
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	apiSrv := api.New(api.Deps{
		Provider:      eng,
		Authorizer:    allowAllAuthorizer{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Bus:           b,
		Transitions:   db,
		History:       db,
		Config:        cfg,
		Log:           resourceLogger(),
	})
	httpSrv := httptest.NewServer(apiSrv.Handler())
	defer httpSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- eng.Run(ctx) }()

	waitFor(t, 15*time.Second, "all monitors to report UP", func() bool {
		snap, err := eng.Snapshot(context.Background())
		if err != nil || len(snap.Monitors) != resourceMonitorCount {
			return false
		}
		for _, m := range snap.Monitors {
			if m.State != model.StateUp {
				return false
			}
		}
		return true
	})

	goroutinesBefore := runtime.NumGoroutine()
	clients := startSSEClients(t, httpSrv.URL, resourceSSEClients)
	for i, c := range clients {
		select {
		case <-c.subscribed:
		case <-time.After(10 * time.Second):
			t.Fatalf("SSE client %d did not subscribe within 10s", i)
		}
		if c.err != nil {
			t.Fatalf("SSE client %d failed to subscribe: %v", i, c.err)
		}
	}

	// One real transition: monitor 0 starts failing, the clock reaches its next
	// slot, the engine commits the transition and publishes it.
	next := clk.Now().Add(resourceInterval)
	waitFor(t, 10*time.Second, "next check timer", func() bool {
		return clk.HasTimerAt(next)
	})
	tg.fail.Store(true)
	clk.Advance(resourceInterval)
	waitFor(t, 20*time.Second, "every SSE client to receive the transition event", func() bool {
		for _, c := range clients {
			if !c.sawEvent.Load() {
				return false
			}
		}
		return true
	})
	waitFor(t, resourceSSEHeartbeat+10*time.Second, "every SSE client to receive a heartbeat", func() bool {
		for _, c := range clients {
			if !c.sawBeat.Load() {
				return false
			}
		}
		return true
	})

	// Clean disconnect: cancel every request and let the handlers return.
	for _, c := range clients {
		c.cancel()
	}
	for i, c := range clients {
		select {
		case <-c.done:
		case <-time.After(10 * time.Second):
			t.Fatalf("SSE client %d did not disconnect within 10s", i)
		}
		if c.err != nil {
			t.Errorf("SSE client %d ended with error: %v", i, c.err)
		}
	}
	if got := b.Dropped(); got != 0 {
		t.Errorf("bus dropped %d events during a 50-client single-transition test, want 0", got)
	}

	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("engine did not stop within 15s")
	}

	waitFor(t, 10*time.Second, "SSE handler goroutines to exit", func() bool {
		return runtime.NumGoroutine() <= goroutinesBefore+5
	})
	t.Logf("goroutines before SSE=%d after disconnect=%d", goroutinesBefore, runtime.NumGoroutine())
}

// allowAllAuthorizer grants every permission; the real router still runs every
// declared check, so the SSE route's authorization path is exercised.
type allowAllAuthorizer struct{}

func (allowAllAuthorizer) Authorize(context.Context, authz.Principal, authz.Permission, authz.ResourceRef) error {
	return nil
}

// testResourceNotificationStorm is the §14.3 storm: 100 script monitors fail in
// the same instant with two configured destinations. The assertion is the
// storm bound: deliveries are destinations × coalescing windows (2), not
// monitors × destinations (200).
func testResourceNotificationStorm(t *testing.T) {
	clk := clock.NewFake(resourceBase)

	var destA, destB atomic.Int64
	hook := func(counter *atomic.Int64) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			counter.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}))
	}
	srvA := hook(&destA)
	defer srvA.Close()
	srvB := hook(&destB)
	defer srvB.Close()

	script := filepath.Join(t.TempDir(), "fail.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write failing script: %v", err)
	}

	var sb strings.Builder
	sb.WriteString("risu:\n  name: phase7-storm\n")
	sb.WriteString(fmt.Sprintf("  concurrency: %d\n  script_concurrency: %d\n", resourceConcurrency, resourceConcurrency))
	sb.WriteString("defaults:\n  interval: 30s\n  timeout: 5s\n")
	sb.WriteString("monitors:\n")
	for i := 0; i < resourceMonitorCount; i++ {
		sb.WriteString(fmt.Sprintf("  - id: job-%02d\n    type: script\n    command: %s\n", i, script))
	}
	sb.WriteString("notifications:\n  coalesce_window: 10s\n")
	sb.WriteString(fmt.Sprintf("  rate_limit: %d\n  rate_limit_window: 60s\n", resourceMonitorCount*2))
	sb.WriteString("  destinations:\n")
	sb.WriteString(fmt.Sprintf("    - id: pager\n      type: webhook\n      url: %s\n      allow_private: true\n", srvA.URL))
	sb.WriteString(fmt.Sprintf("    - id: audit\n      type: webhook\n      url: %s\n      allow_private: true\n", srvB.URL))

	cfg := loadResourceConfig(t, sb.String())
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()

	b := bus.New()
	eng, err := engine.New(cfg, db, b, clk, resourceLogger())
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	manager := notify.NewManager(cfg, db, clk, resourceLogger())
	eng.SetTransitionSink(manager)
	dispatcher := notify.NewDispatcher(cfg, db, clk, resourceLogger())

	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- eng.Run(ctx) }()

	// Every monitor's first check fails, so all 100 open an incident at once.
	waitFor(t, 60*time.Second, "100 DOWN transitions and 200 queued jobs", func() bool {
		jobs, err := db.PendingJobs(context.Background(), resourceBase, 1000)
		return err == nil && len(jobs) == resourceMonitorCount*2
	})
	select {
	case err := <-runErr:
		t.Fatalf("engine stopped while the storm was running: %v", err)
	default:
	}

	// Pre-window: nothing may be delivered before the job has been queued for
	// the whole coalescing window (D28).
	if err := dispatcher.Tick(context.Background(), resourceBase); err != nil {
		t.Fatalf("pre-window Tick: %v", err)
	}
	if got := destA.Load() + destB.Load(); got != 0 {
		t.Fatalf("deliveries before the coalescing window = %d, want 0", got)
	}

	// One window later: one delivery per destination, the other 198 jobs are
	// coalesced. This is the bound under test. Tick's argument is only the
	// due-job label; the coalescing window reads the clock, so move it with the
	// label or every job stays inside its window.
	now := resourceBase.Add(10 * time.Second)
	clk.SetWall(now)
	if err := dispatcher.Tick(context.Background(), now); err != nil {
		t.Fatalf("window Tick: %v", err)
	}
	deliveries := destA.Load() + destB.Load()
	if deliveries != 2 {
		t.Fatalf("deliveries after one window = %d (pager %d, audit %d), want 2 = destinations × window", deliveries, destA.Load(), destB.Load())
	}
	if destA.Load() != 1 || destB.Load() != 1 {
		t.Fatalf("deliveries per destination = pager %d, audit %d, want exactly 1 each", destA.Load(), destB.Load())
	}
	if jobs := len(pendingJobs(t, db, now)); jobs != 0 {
		t.Fatalf("pending jobs after the window = %d, want 0: coalesced jobs must be terminal, not deferred", jobs)
	}

	var coalesced int
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM notification_jobs WHERE state = ?`, store.JobCoalesced).Scan(&coalesced); err != nil {
		t.Fatalf("count coalesced jobs: %v", err)
	}
	if want := resourceMonitorCount*2 - 2; coalesced != want {
		t.Fatalf("coalesced jobs = %d, want %d", coalesced, want)
	}
	t.Logf("storm: monitors=%d destinations=2 deliveries=%d coalesced=%d (bound = destinations × window = 2)",
		resourceMonitorCount, deliveries, coalesced)

	cancel()
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("engine did not stop within 15s")
	}
}

func pendingJobs(t *testing.T, db *store.DB, now time.Time) []store.NotificationJob {
	t.Helper()
	jobs, err := db.PendingJobs(context.Background(), now, 1000)
	if err != nil {
		t.Fatalf("PendingJobs: %v", err)
	}
	return jobs
}

// logProcessMemory reports the process RSS and the peak of its cgroup, read
// from the kernel rather than estimated. When the process is not in a
// constrained cgroup, memory.max is "max" and memory.peak is the peak of a
// shared ancestor: the log says so instead of pretending otherwise.
func logProcessMemory(t *testing.T) {
	t.Helper()
	t.Logf("process: VmRSS=%s VmHWM=%s", procStatusKB("VmRSS"), procStatusKB("VmHWM"))

	path, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Logf("cgroup: unavailable: %v", err)
		return
	}
	rel := ""
	for _, line := range strings.Split(strings.TrimSpace(string(path)), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			rel = rest
			break
		}
	}
	if rel == "" {
		t.Logf("cgroup: no v2 entry in /proc/self/cgroup")
		return
	}
	dir := filepath.Join("/sys/fs/cgroup", rel)
	peak, peakErr := readCgroupNumber(filepath.Join(dir, "memory.peak"))
	current, curErr := readCgroupNumber(filepath.Join(dir, "memory.current"))
	maxRaw, maxErr := os.ReadFile(filepath.Join(dir, "memory.max"))
	switch {
	case peakErr != nil || curErr != nil || maxErr != nil:
		t.Logf("cgroup %s: memory files unreadable (peak=%v current=%v max=%v)", rel, peakErr, curErr, maxErr)
	default:
		max := strings.TrimSpace(string(maxRaw))
		t.Logf("cgroup %s: memory.max=%s memory.current=%.1f MiB memory.peak=%.1f MiB", rel, max,
			float64(current)/(1<<20), float64(peak)/(1<<20))
		if max == "max" {
			t.Logf("cgroup: memory.peak is the shared ancestor's peak, NOT a per-process figure (memory.max=max)")
		}
	}
}

func procStatusKB(field string) string {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "unavailable(" + err.Error() + ")"
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, field+":"); ok {
			return strings.TrimSpace(v)
		}
	}
	return "absent"
}

func readCgroupNumber(path string) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
}
