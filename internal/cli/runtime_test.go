package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/api"
	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// testAccessToken is a principal secret that satisfies the 32-character
// floor, shared by the CLI daemon tests.
const testAccessToken = "access-token-0123456789abcdef0123"

// runtimeConfig is one reloadable configuration: the probe name, the single
// monitor, the admin token, the public-status flag and an optional webhook
// destination. Two calls with a different monitor id produce a different engine
// fingerprint, so Apply bumps config_generation exactly once.
func runtimeConfig(name, monitor, token string, public bool, webhook string) string {
	return runtimeConfigWithDestination(name, monitor, token, public, "hooks", webhook)
}

// runtimeConfigWithDestination is runtimeConfig with a named destination, so a
// reload test can remove one destination id and add another.
func runtimeConfigWithDestination(name, monitor, token string, public bool, destID, webhook string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `risu:
  name: %s
  listen: 127.0.0.1:0

defaults:
  interval: 1h
  timeout: 5s

monitors:
  - id: %s
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    expect_status: [200]

access:
  public_status: %t
  tokens:
    - name: admin
      role: admin
      token: %s
`, name, monitor, public, token)
	if webhook != "" {
		fmt.Fprintf(&b, `
notifications:
  coalesce_window: 1s
  destinations:
    - id: %s
      type: webhook
      url: %s
      allow_private: true
`, destID, webhook)
	}
	return b.String()
}

// runtimeGroupConfig renders a configuration with two HTTP monitors and one
// group over the given members, plus a webhook destination. Monitors a and b
// keep their ids across a reload, so only the group membership, the destination
// and (when the caller varies them) the URLs change.
func runtimeGroupConfig(probe, urlA, urlB string, members []string, destID, webhook string) string {
	return fmt.Sprintf(`risu:
  name: %s
  listen: 127.0.0.1:0

defaults:
  interval: 1h
  timeout: 5s

monitors:
  - id: a
    type: http
    url: %s
    allow_private: true
    expect_status: [200]
  - id: b
    type: http
    url: %s
    allow_private: true
    expect_status: [200]

groups:
  - id: g
    policy: all
    members: [%s]

access:
  tokens:
    - name: admin
      role: admin
      token: access-token-0123456789abcdef0123

notifications:
  coalesce_window: 1s
  destinations:
    - id: %s
      type: webhook
      url: %s
      allow_private: true
`, probe, urlA, urlB, strings.Join(members, ", "), destID, webhook)
}

// runtimeNamedConfig renders one HTTP monitor with an explicit display name and
// a webhook destination, so a test can rename either the monitor or the probe.
func runtimeNamedConfig(probe, monitorName, destID, webhook string) string {
	return fmt.Sprintf(`risu:
  name: %s
  listen: 127.0.0.1:0

defaults:
  interval: 1h
  timeout: 5s

monitors:
  - id: mon
    name: %s
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    expect_status: [200]

access:
  tokens:
    - name: admin
      role: admin
      token: access-token-0123456789abcdef0123

notifications:
  coalesce_window: 1s
  destinations:
    - id: %s
      type: webhook
      url: %s
      allow_private: true
`, probe, monitorName, destID, webhook)
}

// runtimeGrantConfig renders a configuration with two HTTP monitors, one group
// over the given members, and three tokens: an admin, a viewer whose only grant
// is the group, and a status-only token whose resource grant is api. The
// status-only token makes the resolver's published set observable: a scope
// intersects its grants with that set, while the public route filters on the
// engine snapshot instead. publicStatus and api's published flag are explicit,
// so a reload test can change the group's membership or the published set while
// the resolved access block stays byte-identical.
func runtimeGrantConfig(members []string, publicStatus, monitorPublished bool) string {
	return fmt.Sprintf(`risu:
  name: one
  listen: 127.0.0.1:0

defaults:
  interval: 1h
  timeout: 5s

monitors:
  - id: api
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    expect_status: [200]
    published: %t
  - id: db
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    expect_status: [200]

groups:
  - id: g
    policy: all
    members: [%s]

access:
  public_status: %t
  tokens:
    - name: admin
      role: admin
      token: admin-token-0123456789abcdef01234
    - name: bob
      role: viewer
      token: bob-token-0123456789abcdef012345
      grants:
        - type: group
          id: g
    - name: sam
      role: status-only
      token: sam-token-0123456789abcdef012345
      grants:
        - type: resource
          kind: monitor
          id: api
`, monitorPublished, strings.Join(members, ", "), publicStatus)
}

// loadRuntimeConfig writes text to a temporary file and loads it through the
// same shared loader the daemon uses.
func loadRuntimeConfig(t *testing.T, text string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	cfg, diags := config.Load(path, config.Options{})
	if cfg == nil || diags.HasErrors() {
		t.Fatalf("load configuration: %+v", diags)
	}
	return cfg
}

// notificationRestarts records the runtime's dispatcher lifecycle calls so a
// test can assert a restart (stop then start) or its absence without running a
// real dispatcher.
type notificationRestarts struct {
	mu     sync.Mutex
	events []string
	seen   []*config.Config
	drains []bool
}

func (n *notificationRestarts) start(_ context.Context, cfg *config.Config) func(drain bool) {
	n.mu.Lock()
	n.events = append(n.events, "start")
	n.seen = append(n.seen, cfg)
	n.mu.Unlock()

	var once sync.Once
	return func(drain bool) {
		once.Do(func() {
			n.mu.Lock()
			n.events = append(n.events, "stop")
			n.drains = append(n.drains, drain)
			n.mu.Unlock()
		})
	}
}

func (n *notificationRestarts) snapshot() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.events...)
}

func (n *notificationRestarts) starts() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, event := range n.events {
		if event == "start" {
			count++
		}
	}
	return count
}

// drainModes returns the drain argument of each stop call, in order.
func (n *notificationRestarts) drainModes() []bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]bool(nil), n.drains...)
}

// startedConfigs returns the configuration passed to each start call, in order.
func (n *notificationRestarts) startedConfigs() []*config.Config {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]*config.Config(nil), n.seen...)
}

// blockingNotifications is a notification starter whose stop func announces
// that it has been called and then blocks until the test releases it. It holds
// a reload inside the sink-swap window so a test can observe what the engine
// does while the old dispatcher is still draining.
type blockingNotifications struct {
	mu          sync.Mutex
	events      []string
	entered     chan struct{}
	release     chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
}

func newBlockingNotifications() *blockingNotifications {
	return &blockingNotifications{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (b *blockingNotifications) start(_ context.Context, _ *config.Config) func(drain bool) {
	b.mu.Lock()
	b.events = append(b.events, "start")
	b.mu.Unlock()

	return func(bool) {
		// The first stop is the reload's join: announce it, then wait. A later
		// stop (the test's cleanup) returns immediately because release is
		// already closed.
		b.enterOnce.Do(func() { close(b.entered) })
		<-b.release
		b.mu.Lock()
		b.events = append(b.events, "stop")
		b.mu.Unlock()
	}
}

func (b *blockingNotifications) releaseStop() { b.releaseOnce.Do(func() { close(b.release) }) }

// runtimeFixture is a real engine, store, bus, clock and API server, plus a
// daemonRuntime built around them. Only the dispatcher is a fake, so the tests
// can observe reload decisions without shipping anything.
type runtimeFixture struct {
	rt     *daemonRuntime
	eng    *engine.Engine
	st     *store.DB
	clk    *clock.Fake
	access *authz.Swapper
	api    *api.Server
	start  *notificationRestarts
}

func newRuntimeFixture(t *testing.T, cfg *config.Config) *runtimeFixture {
	t.Helper()
	start := &notificationRestarts{}
	f := newRuntimeFixtureWith(t, cfg, start.start)
	f.start = start
	return f
}

// newRuntimeFixtureWith builds the same fixture but takes the notification
// starter, so a test can observe or block a dispatcher restart.
func newRuntimeFixtureWith(t *testing.T, cfg *config.Config, start func(context.Context, *config.Config) func(drain bool)) *runtimeFixture {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	clk := clock.NewFake(time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))

	st, err := store.OpenWithClock(filepath.Join(t.TempDir(), DatabaseFile), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	b := bus.New()
	eng, err := engine.New(cfg, st, b, clk, log)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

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
		Config:        cfg,
		Log:           log,
	})

	rt := newDaemonRuntime(cfg, eng, st, clk, access, apiServer, log, start)
	rt.Start(context.Background())
	t.Cleanup(rt.Stop)

	return &runtimeFixture{rt: rt, eng: eng, st: st, clk: clk, access: access, api: apiServer}
}

// request serves one request through the real API handler, optionally with a
// bearer token.
func request(t *testing.T, handler http.Handler, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// TestDaemonRuntimeApplySwapsEveryPiece is the D-REL happy path: one Apply
// changes the engine snapshot and generation, the access resolver, the API's
// configuration and the public-status switch. Reapplying the same configuration
// is a no-op and must not bump the generation again.
func TestDaemonRuntimeApplySwapsEveryPiece(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeConfig("one", "oldmon", "old-token-0123456789abcdef01234567", false, ""))
	f := newRuntimeFixture(t, first)
	handler := f.api.Handler()
	ctx := context.Background()

	// Baseline: the old token is valid, the new one does not exist, and the
	// anonymous status route is disabled.
	if got := request(t, handler, "/api/v1/state", "old-token-0123456789abcdef01234567").Code; got != http.StatusOK {
		t.Fatalf("state with old token = %d, want 200", got)
	}
	if got := request(t, handler, "/api/v1/state", "new-token-0123456789abcdef01234567").Code; got != http.StatusUnauthorized {
		t.Fatalf("state with new token = %d, want 401", got)
	}
	if got := request(t, handler, "/api/v1/status", "").Code; got != http.StatusNotFound {
		t.Fatalf("public status = %d, want 404 before the reload", got)
	}

	generation, err := f.st.ConfigGeneration(ctx)
	if err != nil {
		t.Fatalf("config generation: %v", err)
	}
	if generation != 1 {
		t.Fatalf("initial config_generation = %d, want 1", generation)
	}

	second := loadRuntimeConfig(t, runtimeConfig("two", "newmon", "new-token-0123456789abcdef01234567", true, ""))
	if err := f.rt.Apply(ctx, second); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	if generation, err = f.st.ConfigGeneration(ctx); err != nil {
		t.Fatalf("config generation after Apply: %v", err)
	}
	if generation != 2 {
		t.Errorf("config_generation after Apply = %d, want exactly one bump to 2", generation)
	}

	if got := request(t, handler, "/api/v1/state", "old-token-0123456789abcdef01234567").Code; got != http.StatusUnauthorized {
		t.Errorf("state with rotated-out token = %d, want 401", got)
	}
	state := request(t, handler, "/api/v1/state", "new-token-0123456789abcdef01234567")
	if state.Code != http.StatusOK {
		t.Fatalf("state with new token = %d, want 200; body=%s", state.Code, state.Body.String())
	}
	body := state.Body.String()
	if !strings.Contains(body, `"newmon"`) {
		t.Errorf("state document does not contain the new monitor: %s", body)
	}
	if !strings.Contains(body, `"two"`) {
		t.Errorf("state document does not contain the new probe name: %s", body)
	}
	if strings.Contains(body, `"oldmon"`) {
		t.Errorf("state document still contains the removed monitor: %s", body)
	}
	if got := request(t, handler, "/api/v1/status", "").Code; got != http.StatusOK {
		t.Errorf("public status after reload = %d, want 200", got)
	}

	// Idempotence: the same effective configuration changes nothing, not even
	// the generation.
	if err := f.rt.Apply(ctx, second); err != nil {
		t.Fatalf("re-Apply: %v", err)
	}
	if generation, err = f.st.ConfigGeneration(ctx); err != nil {
		t.Fatalf("config generation after re-Apply: %v", err)
	}
	if generation != 2 {
		t.Errorf("config_generation after re-Apply = %d, want 2: an identical reload must not bump", generation)
	}
	if f.rt.Current() != second {
		t.Errorf("Current() = %p, want the second configuration %p", f.rt.Current(), second)
	}

	// The applied reload restarts the dispatcher (a monitor changed, so the
	// configuration handed to it changed); the identical re-Apply does not.
	if starts := f.start.starts(); starts != 2 {
		t.Errorf("dispatcher starts = %d, want 2: exactly the applied reload restarts it", starts)
	}
	if got, want := f.start.snapshot(), []string{"start", "stop", "start"}; !equalStrings(got, want) {
		t.Errorf("dispatcher lifecycle = %v, want %v", got, want)
	}
}

// TestDaemonRuntimeApplyFailureIsAtomic: the store is the engine's persistence
// boundary, so its failure aborts the reload before any other piece changes.
// The last-known-good configuration keeps serving.
func TestDaemonRuntimeApplyFailureIsAtomic(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeConfig("one", "oldmon", "old-token-0123456789abcdef01234567", false, ""))
	f := newRuntimeFixture(t, first)
	handler := f.api.Handler()
	ctx := context.Background()

	if err := f.st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	second := loadRuntimeConfig(t, runtimeConfig("two", "newmon", "new-token-0123456789abcdef01234567", true, ""))
	if err := f.rt.Apply(ctx, second); err == nil {
		t.Fatal("Apply on a closed store = nil error, want the persistence failure")
	}

	if f.rt.Current() != first {
		t.Error("Current() changed after a failed Apply; the last-known-good configuration must stay current")
	}
	if got := request(t, handler, "/api/v1/state", "old-token-0123456789abcdef01234567").Code; got != http.StatusOK {
		t.Errorf("state with the old token = %d, want 200: the resolver must not have swapped", got)
	}
	if got := request(t, handler, "/api/v1/state", "new-token-0123456789abcdef01234567").Code; got != http.StatusUnauthorized {
		t.Errorf("state with the rejected token = %d, want 401", got)
	}
	if got := request(t, handler, "/api/v1/status", "").Code; got != http.StatusNotFound {
		t.Errorf("public status = %d, want 404: the flag must not have flipped", got)
	}

	snap, err := f.eng.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(snap.Monitors) != 1 || snap.Monitors[0].ID != "oldmon" {
		t.Errorf("snapshot monitors = %+v, want only the old monitor", snap.Monitors)
	}
}

// TestDaemonRuntimeRestartsDispatcherOnlyOnNotificationChange: notifications,
// access and name are not part of the engine fingerprint, so a notification-only
// reload applies with applied=false. The dispatcher must still be restarted,
// and the old one must be stopped before the new one starts.
func TestDaemonRuntimeRestartsDispatcherOnlyOnNotificationChange(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeConfig("one", "mon", testAccessToken, false, ""))
	f := newRuntimeFixture(t, first)
	ctx := context.Background()

	if got := f.start.snapshot(); len(got) != 1 || got[0] != "start" {
		t.Fatalf("initial lifecycle = %v, want [start]", got)
	}

	withHook := loadRuntimeConfig(t, runtimeConfig("one", "mon", testAccessToken, false, "http://127.0.0.1:1/hook"))
	if err := f.rt.Apply(ctx, withHook); err != nil {
		t.Fatalf("Apply notification change: %v", err)
	}

	if got, want := f.start.snapshot(), []string{"start", "stop", "start"}; !equalStrings(got, want) {
		t.Errorf("lifecycle after notification change = %v, want %v (old dispatcher joined before the new one starts)", got, want)
	}
	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 1 {
		t.Errorf("config_generation after notification-only reload = (%d, %v), want (1, nil): the notification block is not fingerprinted", generation, err)
	}

	// The same notification configuration again is not a change.
	if err := f.rt.Apply(ctx, withHook); err != nil {
		t.Fatalf("re-Apply identical configuration: %v", err)
	}
	if got, want := f.start.snapshot(), []string{"start", "stop", "start"}; !equalStrings(got, want) {
		t.Errorf("lifecycle after identical re-Apply = %v, want %v: an unchanged notification block must not restart", got, want)
	}
}

// TestDaemonRuntimeReloadDisablesDrainShutdownKeepsIt pins the two cancellation
// modes. A reload stops the old dispatcher without a final tick, because the
// new dispatcher with the new configuration owns the queue from that point; a
// shutdown keeps the final tick so a due job is still attempted once before the
// store closes.
func TestDaemonRuntimeReloadDisablesDrainShutdownKeepsIt(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeConfig("one", "mon", testAccessToken, false, ""))
	f := newRuntimeFixture(t, first)
	ctx := context.Background()

	if got := f.start.drainModes(); len(got) != 0 {
		t.Fatalf("stop modes before any stop = %v, want none", got)
	}

	withHook := loadRuntimeConfig(t, runtimeConfig("one", "mon", testAccessToken, false, "http://127.0.0.1:1/hook"))
	if err := f.rt.Apply(ctx, withHook); err != nil {
		t.Fatalf("Apply notification change: %v", err)
	}
	if got := f.start.drainModes(); len(got) != 1 || got[0] {
		t.Errorf("reload stop drain modes = %v, want [false]: the old dispatcher must not run a final tick", got)
	}

	f.rt.Stop()
	if got := f.start.drainModes(); len(got) != 2 || !got[1] {
		t.Errorf("shutdown stop drain modes = %v, want [false true]: shutdown keeps the final tick", got)
	}
}

// TestDaemonRuntimeSinkSwapPrecedesOldDispatcherStop pins the D-REL ordering of
// a notification-only reload. The new manager must be installed on the engine
// before the old dispatcher is stopped: a transition committed while the old
// dispatcher is still draining is then recorded with the new incident rules and
// destination, and its durable job is left for the new dispatcher. The test
// blocks the old dispatcher's stop, commits a real engine transition, and
// asserts the job names the new destination — not the removed one.
func TestDaemonRuntimeSinkSwapPrecedesOldDispatcherStop(t *testing.T) {
	// The two configurations differ only in the notification block: destination
	// "old" exists before the reload, "hooks" after it. The engine fingerprint
	// is unchanged, so this is exactly the notification-only path.
	first := loadRuntimeConfig(t, runtimeConfigWithDestination("one", "mon", testAccessToken, false, "old", "http://127.0.0.1:1/old"))
	blocking := newBlockingNotifications()
	f := newRuntimeFixtureWith(t, first, blocking.start)
	t.Cleanup(blocking.releaseStop) // before rt.Stop, so a failure cannot deadlock the join

	second := loadRuntimeConfig(t, runtimeConfigWithDestination("one", "mon", testAccessToken, false, "hooks", "http://127.0.0.1:1/hooks"))

	applied := make(chan error, 1)
	go func() { applied <- f.rt.Apply(context.Background(), second) }()

	select {
	case <-blocking.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("reload never reached the old dispatcher's stop")
	}

	// The old dispatcher is held in its drain. Run the engine now: its boot
	// check fails against 127.0.0.1:1 and commits a DOWN transition while the
	// reload is between the old and the new dispatcher.
	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = f.eng.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancelRun()
		<-runDone
	})

	job := awaitNotificationJob(t, f, 10*time.Second)
	if job.Destination != "hooks" {
		t.Errorf("job destination = %q, want %q: a transition committed while the old dispatcher drains must be recorded by the new manager",
			job.Destination, "hooks")
	}

	blocking.releaseStop()
	if err := <-applied; err != nil {
		t.Fatalf("Apply: %v", err)
	}
}

// awaitNotificationJob polls the durable queue until the engine's transition
// has produced a job. It is a bound, not a sleep: polling stops as soon as the
// job exists.
func awaitNotificationJob(t *testing.T, f *runtimeFixture, timeout time.Duration) store.NotificationJob {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		jobs, err := f.st.PendingJobs(context.Background(), f.clk.Now().Add(time.Hour), 10)
		if err != nil {
			t.Fatalf("list pending jobs: %v", err)
		}
		for _, job := range jobs {
			if job.Event == "opened" {
				return job
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no notification job appeared within %s", timeout)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestDaemonRuntimeCurrentOnlyAfterSuccess pins the ordering Current documents:
// it moves on a successful Apply and never on a rejected one.
func TestDaemonRuntimeCurrentOnlyAfterSuccess(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeConfig("one", "mon", testAccessToken, false, ""))
	f := newRuntimeFixture(t, first)
	ctx := context.Background()

	if f.rt.Current() != first {
		t.Fatal("Current() before Apply is not the construction-time configuration")
	}

	second := loadRuntimeConfig(t, runtimeConfig("one", "next", testAccessToken, false, ""))
	if err := f.rt.Apply(ctx, second); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if f.rt.Current() != second {
		t.Error("Current() did not move after a successful Apply")
	}

	if err := f.st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	failing := loadRuntimeConfig(t, runtimeConfig("one", "last", testAccessToken, false, ""))
	if err := f.rt.Apply(ctx, failing); err == nil {
		t.Fatal("Apply on a closed store succeeded, want an error")
	}
	if f.rt.Current() != second {
		t.Error("Current() moved on a failed Apply; it must only follow success")
	}
}

// TestDaemonRuntimeGroupReloadUsesNewManagerAndDestination is the regression for
// the reload's group-pass sink gap. One Apply changes a group's membership (a
// semantic change, so Reconfigure runs the child-before-parent pass) and the
// destination id. The group transition committed by that pass must be recorded
// by the manager built from the new configuration: its job must name "hooks",
// the destination that exists only after the reload, never the removed "old".
func TestDaemonRuntimeGroupReloadUsesNewManagerAndDestination(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	// Before the reload: a is UP and is the group's only member, so g is UP.
	// b is DOWN but not a member.
	first := loadRuntimeConfig(t, runtimeGroupConfig(
		"one", target.URL, "http://127.0.0.1:1/", []string{"a"},
		"old", "http://127.0.0.1:1/old"))
	f := newRuntimeFixture(t, first)
	ctx := context.Background()

	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = f.eng.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancelRun()
		<-runDone
	})

	// The group will only go DOWN during the reload if a is already UP and b is
	// already DOWN in the engine's runtime state.
	awaitStates(t, f, 10*time.Second, map[string]model.State{"a": model.StateUp, "b": model.StateDown})

	second := loadRuntimeConfig(t, runtimeGroupConfig(
		"one", target.URL, "http://127.0.0.1:1/", []string{"a", "b"},
		"hooks", "http://127.0.0.1:1/hooks"))
	if err := f.rt.Apply(ctx, second); err != nil {
		t.Fatalf("Apply group membership and destination change: %v", err)
	}

	job := awaitJobMatching(t, f, 10*time.Second, func(job store.NotificationJob) bool {
		id, kind := jobResource(job.Payload)
		return id == "g" && kind == string(model.KindGroup)
	})
	if job.Destination != "hooks" {
		t.Errorf("group job destination = %q, want %q: the group pass must use the new manager",
			job.Destination, "hooks")
	}
}

// TestDaemonRuntimeFailedReconfigureRestoresNotificationStack pins the failure
// branch of the reordered Apply. Reconfigure fails after the new manager was
// installed and the old dispatcher stopped, so the runtime must put the previous
// sink back and restart the old dispatcher; access, API and the current
// configuration must be untouched.
func TestDaemonRuntimeFailedReconfigureRestoresNotificationStack(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeConfigWithDestination(
		"one", "oldmon", "old-token-0123456789abcdef01234567", false, "old", "http://127.0.0.1:1/old"))
	f := newRuntimeFixture(t, first)
	handler := f.api.Handler()
	ctx := context.Background()

	if f.rt.sink == nil {
		t.Fatal("no manager installed at construction")
	}
	oldSink := f.rt.sink

	if err := f.st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	second := loadRuntimeConfig(t, runtimeConfigWithDestination(
		"two", "newmon", "new-token-0123456789abcdef01234567", true, "hooks", "http://127.0.0.1:1/hooks"))
	if err := f.rt.Apply(ctx, second); err == nil {
		t.Fatal("Apply on a closed store = nil error, want the persistence failure")
	}

	if f.rt.Current() != first {
		t.Error("Current() moved on a failed Apply")
	}
	if f.rt.sink != oldSink {
		t.Error("the previous transition sink was not restored after a failed Reconfigure")
	}
	if got, want := f.start.snapshot(), []string{"start", "stop", "start"}; !equalStrings(got, want) {
		t.Errorf("dispatcher lifecycle = %v, want %v: the old dispatcher must be restarted", got, want)
	}
	started := f.start.startedConfigs()
	if len(started) != 2 || started[1] != first {
		t.Errorf("restarted dispatcher configuration = %v, want the old configuration", started)
	}
	if got := request(t, handler, "/api/v1/state", "old-token-0123456789abcdef01234567").Code; got != http.StatusOK {
		t.Errorf("state with the old token = %d, want 200: access must not have swapped", got)
	}
	if got := request(t, handler, "/api/v1/state", "new-token-0123456789abcdef01234567").Code; got != http.StatusUnauthorized {
		t.Errorf("state with the rejected token = %d, want 401", got)
	}

	f.rt.Stop()
	if got := f.start.drainModes(); len(got) != 2 || got[0] || !got[1] {
		t.Errorf("stop drain modes = %v, want [false true]: reload without drain, shutdown with it", got)
	}
}

// TestDaemonRuntimeRenameRefreshesNotificationPayload pins the second reload
// bug: the notification manager (and therefore each job's payload) must be
// rebuilt for any applied change, not only a notification-block change. A
// monitor rename applies without a generation bump, and the next job carries
// the new name. A probe rename is presentation-only too, but it applies.
func TestDaemonRuntimeRenameRefreshesNotificationPayload(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeNamedConfig("one", "Original", "hooks", "http://127.0.0.1:1/hook"))
	f := newRuntimeFixture(t, first)
	ctx := context.Background()

	renamed := loadRuntimeConfig(t, runtimeNamedConfig("one", "Renamed", "hooks", "http://127.0.0.1:1/hook"))
	if err := f.rt.Apply(ctx, renamed); err != nil {
		t.Fatalf("Apply monitor rename: %v", err)
	}
	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 1 {
		t.Fatalf("config_generation after a monitor rename = (%d, %v), want (1, nil): a name is presentation only",
			generation, err)
	}

	// The monitor targets 127.0.0.1:1, so its first check commits DOWN and the
	// manager installed by the rename records the payload.
	runCtx, cancelRun := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = f.eng.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancelRun()
		<-runDone
	})

	job := awaitNotificationJob(t, f, 10*time.Second)
	var payload struct {
		Resource struct {
			Name string `json:"name"`
		} `json:"resource"`
	}
	if err := json.Unmarshal([]byte(job.Payload), &payload); err != nil {
		t.Fatalf("decode job payload: %v", err)
	}
	if payload.Resource.Name != "Renamed" {
		t.Errorf("job resource_name = %q, want %q: the manager must be rebuilt for an applied rename",
			payload.Resource.Name, "Renamed")
	}

	// A probe rename is presentation-only: it applies (the state view and the
	// next payload use it) but it does not bump the generation.
	reprobed := loadRuntimeConfig(t, runtimeNamedConfig("two", "Renamed", "hooks", "http://127.0.0.1:1/hook"))
	if err := f.rt.Apply(ctx, reprobed); err != nil {
		t.Fatalf("Apply probe rename: %v", err)
	}
	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 1 {
		t.Fatalf("config_generation after a probe rename = (%d, %v), want (1, nil): risu.name is presentation only",
			generation, err)
	}
	state := request(t, f.api.Handler(), "/api/v1/state", testAccessToken)
	if state.Code != http.StatusOK {
		t.Fatalf("state after probe rename = %d, want 200; body=%s", state.Code, state.Body.String())
	}
	if body := state.Body.String(); !strings.Contains(body, `"two"`) {
		t.Errorf("state after probe rename does not contain the new probe name: %s", body)
	}
}

// awaitStates polls the engine snapshot until every named monitor reports the
// wanted state. It is a bound, not a sleep.
func awaitStates(t *testing.T, f *runtimeFixture, timeout time.Duration, want map[string]model.State) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		snap, err := f.eng.Snapshot(context.Background())
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		states := make(map[string]model.State, len(snap.Monitors))
		for _, m := range snap.Monitors {
			states[m.ID] = m.State
		}
		ok := true
		for id, state := range want {
			if states[id] != state {
				ok = false
				break
			}
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("monitor states = %v, want %v within %s", states, want, timeout)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// awaitJobMatching polls the durable queue until a job satisfies match.
func awaitJobMatching(t *testing.T, f *runtimeFixture, timeout time.Duration, match func(store.NotificationJob) bool) store.NotificationJob {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		jobs, err := f.st.PendingJobs(context.Background(), f.clk.Now().Add(time.Hour), 50)
		if err != nil {
			t.Fatalf("list pending jobs: %v", err)
		}
		for _, job := range jobs {
			if match(job) {
				return job
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no matching notification job appeared within %s", timeout)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// documentMonitorIDs decodes the monitor ids of a state or public-status
// document, so a test asserts set membership rather than substring-matching an
// id that might also appear in another field.
func documentMonitorIDs(t *testing.T, rec *httptest.ResponseRecorder) map[string]bool {
	t.Helper()
	var doc struct {
		Monitors []struct {
			ID string `json:"id"`
		} `json:"monitors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode document: %v; body=%s", err, rec.Body.String())
	}
	ids := make(map[string]bool, len(doc.Monitors))
	for _, m := range doc.Monitors {
		ids[m.ID] = true
	}
	return ids
}

// statusOnlyScope resolves a token's scope through the runtime's live resolver,
// which is the one the API consults. A status-only scope is intersected with the
// resolver's cached published set, so it is where a stale publication shows.
func statusOnlyScope(t *testing.T, f *runtimeFixture, token string) authz.Scope {
	t.Helper()
	principal, ok := f.access.Authenticate(token)
	if !ok {
		t.Fatalf("authenticate %q: rejected by the live resolver", token)
	}
	scope, err := f.access.Scope(context.Background(), principal)
	if err != nil {
		t.Fatalf("scope for %q: %v", token, err)
	}
	return scope
}

// TestDaemonRuntimeApplyRefreshesGroupGrantDescendants is the regression for a
// stale resolver: the resolver expands a group grant once, in NewResolver, so
// reusing it after a membership reload would keep authorizing a monitor the
// group no longer contains. Here only the group's members change; the resolved
// Access block (including bob's grant) is byte-identical.
func TestDaemonRuntimeApplyRefreshesGroupGrantDescendants(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeGrantConfig([]string{"api", "db"}, false, false))
	f := newRuntimeFixture(t, first)
	handler := f.api.Handler()
	ctx := context.Background()

	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 1 {
		t.Fatalf("initial config_generation = (%d, %v), want (1, nil)", generation, err)
	}

	// Before the reload bob's group grant covers both members.
	if ids := documentMonitorIDs(t, request(t, handler, "/api/v1/state", "bob-token-0123456789abcdef012345")); !ids["db"] {
		t.Fatalf("viewer state before the reload = %v, want db: a group grant covers every member", ids)
	}

	// Same monitors, same tokens, same grant; only db leaves the group.
	second := loadRuntimeConfig(t, runtimeGrantConfig([]string{"api"}, false, false))
	if err := f.rt.Apply(ctx, second); err != nil {
		t.Fatalf("Apply group membership change: %v", err)
	}

	if ids := documentMonitorIDs(t, request(t, handler, "/api/v1/state", "bob-token-0123456789abcdef012345")); ids["db"] {
		t.Errorf("viewer state after the reload = %v, want no db: the resolver caches group descendants", ids)
	}
	if ids := documentMonitorIDs(t, request(t, handler, "/api/v1/state", "admin-token-0123456789abcdef01234")); !ids["db"] {
		t.Errorf("admin state after the reload = %v, want db: an admin sees every monitor", ids)
	}
	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 2 {
		t.Errorf("config_generation after the membership reload = (%d, %v), want (2, nil): exactly one bump", generation, err)
	}

	// An identical reload keeps the resolver: none of the three inputs changed.
	resolver := f.access.Load()
	if err := f.rt.Apply(ctx, second); err != nil {
		t.Fatalf("re-Apply identical configuration: %v", err)
	}
	if f.access.Load() != resolver {
		t.Error("the resolver was swapped for an identical reload")
	}
}

// TestDaemonRuntimeApplyRefreshesPublishedSet is the regression for the other
// half of the resolver's cached input: the published set. Unpublishing a monitor
// is presentation-only, so the reload applies without bumping config_generation,
// yet the anonymous status document must drop the monitor immediately and a
// status-only scope must stop containing it.
func TestDaemonRuntimeApplyRefreshesPublishedSet(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeGrantConfig([]string{"api", "db"}, true, true))
	f := newRuntimeFixture(t, first)
	handler := f.api.Handler()
	ctx := context.Background()

	status := request(t, handler, "/api/v1/status", "")
	if status.Code != http.StatusOK {
		t.Fatalf("public status before the reload = %d, want 200; body=%s", status.Code, status.Body.String())
	}
	if ids := documentMonitorIDs(t, status); !ids["api"] {
		t.Fatalf("public status before the reload = %v, want api: it is published", ids)
	}
	// The HTTP projections filter on the engine snapshot, so they cannot see the
	// resolver's cached set; the status-only scope is intersected with it.
	if scope := statusOnlyScope(t, f, "sam-token-0123456789abcdef012345"); !scope.Contains(model.KindMonitor, "api") {
		t.Fatalf("status-only scope before the reload = %+v, want api: it is published", scope)
	}

	second := loadRuntimeConfig(t, runtimeGrantConfig([]string{"api", "db"}, true, false))
	if err := f.rt.Apply(ctx, second); err != nil {
		t.Fatalf("Apply published change: %v", err)
	}

	status = request(t, handler, "/api/v1/status", "")
	if status.Code != http.StatusOK {
		t.Fatalf("public status after the reload = %d, want 200; body=%s", status.Code, status.Body.String())
	}
	if ids := documentMonitorIDs(t, status); ids["api"] {
		t.Errorf("public status after the reload = %v, want no api: the published set is stale", ids)
	}
	if scope := statusOnlyScope(t, f, "sam-token-0123456789abcdef012345"); scope.Contains(model.KindMonitor, "api") {
		t.Errorf("status-only scope after the reload = %+v, want no api: the resolver caches the published set", scope)
	}
	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 1 {
		t.Errorf("config_generation after the publication reload = (%d, %v), want (1, nil): published is presentation only", generation, err)
	}
}

// jobResource decodes the resource id and kind from a canonical job payload.
func jobResource(payload string) (id, kind string) {
	var doc struct {
		Resource struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"resource"`
	}
	if err := json.Unmarshal([]byte(payload), &doc); err != nil {
		return "", ""
	}
	return doc.Resource.ID, doc.Resource.Kind
}

// runtimePublicURLConfig is one reloadable configuration whose only varying
// field is risu.public_url, so a reload drives exactly the path a live daemon
// uses for a presentation-only key.
func runtimePublicURLConfig(publicURL string) string {
	return fmt.Sprintf(`risu:
  name: one
  listen: 127.0.0.1:0
  public_url: %s

defaults:
  interval: 1h
  timeout: 5s

monitors:
  - id: mon
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    expect_status: [200]

access:
  tokens:
    - name: admin
      role: admin
      token: access-token-0123456789abcdef0123
`, publicURL)
}

// TestDaemonRuntimeApplyReloadsPublicURL covers risu.public_url through the real
// reload path: Apply must deliver the new value to the API that serves /state,
// and because public_url is presentation only it must not bump the configuration
// generation.
func TestDaemonRuntimeApplyReloadsPublicURL(t *testing.T) {
	first := loadRuntimeConfig(t, runtimePublicURLConfig("https://one.example"))
	f := newRuntimeFixture(t, first)
	handler := f.api.Handler()
	ctx := context.Background()

	decodePublicURL := func() string {
		t.Helper()
		state := request(t, handler, "/api/v1/state", testAccessToken)
		if state.Code != http.StatusOK {
			t.Fatalf("state = %d, want 200; body=%s", state.Code, state.Body.String())
		}
		var doc struct {
			Probe struct {
				PublicURL string `json:"public_url"`
			} `json:"probe"`
		}
		if err := json.Unmarshal(state.Body.Bytes(), &doc); err != nil {
			t.Fatalf("decode state document: %v; body=%s", err, state.Body.String())
		}
		return doc.Probe.PublicURL
	}

	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 1 {
		t.Fatalf("initial config_generation = (%d, %v), want (1, nil)", generation, err)
	}
	if got := decodePublicURL(); got != "https://one.example" {
		t.Fatalf("probe.public_url before the reload = %q, want the configured value", got)
	}

	second := loadRuntimeConfig(t, runtimePublicURLConfig("https://two.example"))
	if err := f.rt.Apply(ctx, second); err != nil {
		t.Fatalf("Apply public_url change: %v", err)
	}

	if got := decodePublicURL(); got != "https://two.example" {
		t.Errorf("probe.public_url after the reload = %q, want the new value", got)
	}
	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 1 {
		t.Errorf("config_generation after the public_url reload = (%d, %v), want (1, nil): public_url must not bump it",
			generation, err)
	}
}

// runtimeOverdueGraceConfig is one reloadable configuration whose only varying
// field is risu.overdue_grace, so a reload drives the presentation-only path
// for the panel's overdue grace.
func runtimeOverdueGraceConfig(grace string) string {
	return fmt.Sprintf(`risu:
  name: one
  listen: 127.0.0.1:0
  overdue_grace: %s

defaults:
  interval: 1h
  timeout: 5s

monitors:
  - id: mon
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    expect_status: [200]

access:
  tokens:
    - name: admin
      role: admin
      token: access-token-0123456789abcdef0123
`, grace)
}

// runtimeDestinationAllowPrivateConfig is one monitor plus one webhook
// destination whose allow_private flag the caller sets. Everything else is
// identical, so a reload flips only the destination's private-target policy.
func runtimeDestinationAllowPrivateConfig(allowPrivate bool) string {
	return fmt.Sprintf(`risu:
  name: one
  listen: 127.0.0.1:0

defaults:
  interval: 1h
  timeout: 5s

monitors:
  - id: mon
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    expect_status: [200]

access:
  tokens:
    - name: admin
      role: admin
      token: access-token-0123456789abcdef0123

notifications:
  coalesce_window: 1s
  destinations:
    - id: hooks
      type: webhook
      url: http://127.0.0.1:1/hook
      allow_private: %t
`, allowPrivate)
}

// TestDaemonRuntimeApplyReloadsDestinationAllowPrivate proves a reload that
// flips only Destination.AllowPrivate reaches the next delivery: the
// notification stack is rebuilt from the new configuration, so the dispatcher
// that owns the durable queue sees the new destination policy. Notifications
// have their own swap path, so the semantic generation must not bump.
func TestDaemonRuntimeApplyReloadsDestinationAllowPrivate(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeDestinationAllowPrivateConfig(false))
	f := newRuntimeFixture(t, first)
	ctx := context.Background()

	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 1 {
		t.Fatalf("initial config_generation = (%d, %v), want (1, nil)", generation, err)
	}

	second := loadRuntimeConfig(t, runtimeDestinationAllowPrivateConfig(true))
	if err := f.rt.Apply(ctx, second); err != nil {
		t.Fatalf("Apply destination allow_private change: %v", err)
	}

	if f.rt.Current() != second {
		t.Error("Current() did not move to the reloaded configuration")
	}
	dest := f.rt.Current().Notifications.Destinations[0]
	if !dest.AllowPrivate {
		t.Errorf("Destination.AllowPrivate = false, want the reloaded true")
	}

	started := f.start.startedConfigs()
	if len(started) != 2 {
		t.Fatalf("dispatcher starts = %d, want 2: the reload must rebuild the notification stack", len(started))
	}
	if got := started[len(started)-1].Notifications.Destinations[0]; !got.AllowPrivate {
		t.Error("the restarted dispatcher received the old destination allow_private value")
	}

	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 1 {
		t.Errorf("config_generation after the destination reload = (%d, %v), want (1, nil): "+
			"notifications have their own swap path", generation, err)
	}
}

// TestDaemonRuntimeApplyReloadsOverdueGrace covers risu.overdue_grace through
// the real reload path: Apply must deliver the new value to the API that serves
// /state, and because the grace is presentation only it must not bump the
// configuration generation.
func TestDaemonRuntimeApplyReloadsOverdueGrace(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeOverdueGraceConfig("5s"))
	f := newRuntimeFixture(t, first)
	handler := f.api.Handler()
	ctx := context.Background()

	decodeGrace := func() int64 {
		t.Helper()
		state := request(t, handler, "/api/v1/state", testAccessToken)
		if state.Code != http.StatusOK {
			t.Fatalf("state = %d, want 200; body=%s", state.Code, state.Body.String())
		}
		var doc struct {
			Probe struct {
				OverdueGraceMS int64 `json:"overdue_grace_ms"`
			} `json:"probe"`
		}
		if err := json.Unmarshal(state.Body.Bytes(), &doc); err != nil {
			t.Fatalf("decode state document: %v; body=%s", err, state.Body.String())
		}
		return doc.Probe.OverdueGraceMS
	}

	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 1 {
		t.Fatalf("initial config_generation = (%d, %v), want (1, nil)", generation, err)
	}
	if got := decodeGrace(); got != 5000 {
		t.Fatalf("probe.overdue_grace_ms before the reload = %d, want 5000", got)
	}

	second := loadRuntimeConfig(t, runtimeOverdueGraceConfig("0"))
	if err := f.rt.Apply(ctx, second); err != nil {
		t.Fatalf("Apply overdue_grace change: %v", err)
	}

	if got := decodeGrace(); got != 0 {
		t.Errorf("probe.overdue_grace_ms after the reload = %d, want 0 (explicitly disabled)", got)
	}
	if generation, err := f.st.ConfigGeneration(ctx); err != nil || generation != 1 {
		t.Errorf("config_generation after the overdue_grace reload = (%d, %v), want (1, nil): the grace must not bump it",
			generation, err)
	}
}
