package phase7verify

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/notify"
	"github.com/sodawithoutsparkles/uptime-risu/internal/reload"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// TestVerifyRemovedDestinationIsTerminal covers D-REL: a queued job whose
// destination no longer exists is dead with zero recorded attempts (N3: no
// provider was contacted), with the `unknown destination` diagnostic, and is
// never returned again.
func TestVerifyRemovedDestinationIsTerminal(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(at(0))
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	payload, err := json.Marshal(map[string]any{
		"event": "opened",
		"resource": map[string]any{
			"id": "m", "kind": "monitor", "name": "m",
		},
		"previous_state": "UP",
		"new_state":      "DOWN",
		"at":             at(0).Format(time.RFC3339),
		"result_class":   string(model.ResultUnreachable),
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	incidentID, err := db.OpenIncident(ctx, store.Incident{
		ResourceKind: model.KindMonitor,
		ResourceID:   "m",
		OpenedAt:     at(0),
		ResultClass:  model.ResultUnreachable,
	}, []store.NotificationJob{{
		Destination: "gone",
		Event:       "opened",
		CreatedAt:   at(0),
		ResultClass: model.ResultUnreachable,
		Payload:     string(payload),
	}})
	if err != nil {
		t.Fatalf("OpenIncident: %v", err)
	}

	cfg := writeConfig(t, `
risu:
  name: verify
defaults:
  interval: 1h
  timeout: 1s
monitors:
  - id: m
    type: http
    url: http://127.0.0.1:1/
`)
	d := notify.NewDispatcher(cfg, db, clk, discardLogger())
	if err := d.Tick(ctx, at(0)); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	var state, lastError string
	var attempts int
	var next any
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT state, attempts, last_error, next_attempt_at FROM notification_jobs WHERE incident_id = ?`,
		incidentID).Scan(&state, &attempts, &lastError, &next); err != nil {
		t.Fatalf("read job: %v", err)
	}
	if state != "dead" || attempts != 0 || next != nil {
		t.Errorf("job = state %q attempts %d next %v, want dead/0/nil", state, attempts, next)
	}
	if !strings.Contains(lastError, "unknown destination") {
		t.Errorf("last_error = %q, want it to mention unknown destination", lastError)
	}

	jobs, err := db.PendingJobs(ctx, at(time.Hour), 10)
	if err != nil {
		t.Fatalf("PendingJobs: %v", err)
	}
	if len(jobs) != 0 {
		t.Errorf("pending jobs after terminal finalisation = %d, want 0", len(jobs))
	}
	if err := d.Tick(ctx, at(time.Hour)); err != nil {
		t.Fatalf("second Tick: %v", err)
	}
	if err := db.ReadDB().QueryRowContext(ctx,
		`SELECT state, attempts FROM notification_jobs WHERE incident_id = ?`, incidentID).
		Scan(&state, &attempts); err != nil {
		t.Fatalf("read job after second tick: %v", err)
	}
	if state != "dead" || attempts != 0 {
		t.Errorf("job after second tick = %q/%d, want dead/0 (no attempt, no retry)", state, attempts)
	}
}

// verifyApplier counts Apply calls and can hold the first one open so a signal
// that lands during a reload can be observed.
type verifyApplier struct {
	mu       sync.Mutex
	count    int
	cfg      *config.Config
	block    bool
	entered  chan struct{}
	release  chan struct{}
	enterOne sync.Once
}

func (a *verifyApplier) Apply(_ context.Context, cfg *config.Config) error {
	a.mu.Lock()
	a.count++
	n := a.count
	a.mu.Unlock()
	if n == 1 && a.block {
		a.enterOne.Do(func() { close(a.entered) })
		<-a.release
	}
	a.mu.Lock()
	a.cfg = cfg
	a.mu.Unlock()
	return nil
}

func (a *verifyApplier) Current() *config.Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg
}

func (a *verifyApplier) applied() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.count
}

func writeMinimalConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "risu.yaml")
	text := `
risu:
  name: verify
defaults:
  interval: 1h
  timeout: 1s
monitors:
  - id: m
    type: http
    url: http://127.0.0.1:1/
`
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// TestVerifyReloadDebounceBurst: a rapid burst yields one Apply.
func TestVerifyReloadDebounceBurst(t *testing.T) {
	path := writeMinimalConfig(t)
	app := &verifyApplier{}
	sup := reload.New(path, 100*time.Millisecond, app, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hup := make(chan os.Signal, 32)
	done := make(chan struct{})
	go func() { sup.Run(ctx, hup); close(done) }()

	for i := 0; i < 12; i++ {
		hup <- syscall.SIGHUP
	}
	waitFor(t, "first apply", func() bool { return app.applied() == 1 })
	time.Sleep(400 * time.Millisecond)
	if got := app.applied(); got != 1 {
		t.Errorf("applies after a 12-signal burst = %d, want 1", got)
	}
	cancel()
	<-done
}

// TestVerifyReloadSignalDuringApplySchedulesOneMore: signals during an active
// reload coalesce into exactly one additional apply.
func TestVerifyReloadSignalDuringApplySchedulesOneMore(t *testing.T) {
	path := writeMinimalConfig(t)
	app := &verifyApplier{
		block:   true,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	sup := reload.New(path, 50*time.Millisecond, app, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hup := make(chan os.Signal, 32)
	done := make(chan struct{})
	go func() { sup.Run(ctx, hup); close(done) }()

	for i := 0; i < 5; i++ {
		hup <- syscall.SIGHUP
	}
	select {
	case <-app.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first Apply never started")
	}
	// These land while Apply is blocked: they must open exactly one more
	// debounce window, not one per signal.
	for i := 0; i < 8; i++ {
		hup <- syscall.SIGHUP
	}
	time.Sleep(120 * time.Millisecond) // let the debounce timer fire while Apply is held
	close(app.release)
	waitFor(t, "second apply", func() bool { return app.applied() == 2 })
	time.Sleep(300 * time.Millisecond)
	if got := app.applied(); got != 2 {
		t.Errorf("applies = %d, want exactly 2 (burst + one follow-up)", got)
	}
	cancel()
	<-done
}
