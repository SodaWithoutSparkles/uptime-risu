package phase7verify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

func inflightConfig(url string, interval time.Duration, threshold int) string {
	return `
risu:
  name: verify
defaults:
  interval: 1s
  timeout: 1s
monitors:
  - id: m
    type: http
    url: ` + url + `
    allow_private: true
    interval: ` + interval.String() + `
    failure_threshold: ` + strconv.Itoa(threshold) + `
`
}

func drainEvents(ch <-chan bus.Event) int {
	n := 0
	for {
		select {
		case <-ch:
			n++
		default:
			return n
		}
	}
}

func runEngine(t *testing.T, eng *engine.Engine) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = eng.Run(ctx); close(done) }()
	return cancel, done
}

// TestVerifyInflightURLChange: a check held across a URL reload writes exactly
// one result row and adopts nothing; the next check hits the new URL.
func TestVerifyInflightURLChange(t *testing.T) {
	var aHits, bHits atomic.Int32
	releaseA := make(chan struct{})
	aStarted := make(chan struct{})
	var aOnce sync.Once
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aHits.Add(1)
		aOnce.Do(func() { close(aStarted) })
		<-releaseA
		w.WriteHeader(http.StatusOK)
	}))
	defer a.Close()

	bStarted := make(chan struct{})
	var bOnce sync.Once
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bHits.Add(1)
		bOnce.Do(func() { close(bStarted) })
		<-r.Context().Done()
	}))
	defer b.Close()

	db := openVerifyStore(t)
	bcfg := bus.New()
	cfg1 := writeConfig(t, inflightConfig(a.URL, time.Second, 1))
	eng, err := engine.New(cfg1, db, bcfg, clock.Real(), discardLogger())
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	_, events, unsubscribe := bcfg.Subscribe()
	defer unsubscribe()

	cancel, done := runEngine(t, eng)
	defer func() { cancel(); <-done }()

	select {
	case <-aStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first check never reached server A")
	}
	if got := scalarInt(t, db, `SELECT count(*) FROM results WHERE monitor_id = 'm'`); got != 0 {
		t.Fatalf("results before release = %d, want 0", got)
	}

	cfg2 := writeConfig(t, inflightConfig(b.URL, time.Second, 1))
	if _, err := eng.Reconfigure(context.Background(), cfg2); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	close(releaseA)

	select {
	case <-bStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("next check never reached server B")
	}
	// The second check is held at B, so the first check's result is the only
	// one that could have been written.
	if got := scalarInt(t, db, `SELECT count(*) FROM results WHERE monitor_id = 'm'`); got != 1 {
		t.Errorf("result rows after the held check = %d, want exactly 1", got)
	}
	if got := scalarInt(t, db, `SELECT count(*) FROM transitions`); got != 0 {
		t.Errorf("transitions after the held check = %d, want 0", got)
	}
	if got := drainEvents(events); got != 0 {
		t.Errorf("bus events after the held check = %d, want 0", got)
	}
	if bHits.Load() != 1 {
		t.Errorf("server B hits = %d, want 1: the next check must use the reloaded URL", bHits.Load())
	}
}

// TestVerifyInflightThresholdChange: a held failing check produced under
// failure_threshold=5 is discarded; the next check runs with the reloaded
// threshold=1 and moves UP to DOWN on a single failure.
func TestVerifyInflightThresholdChange(t *testing.T) {
	var hits atomic.Int32
	started2 := make(chan struct{})
	started3 := make(chan struct{})
	release2 := make(chan struct{})
	release3 := make(chan struct{})
	var once2, once3 sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1:
			w.WriteHeader(http.StatusOK)
		case 2:
			once2.Do(func() { close(started2) })
			<-release2
			w.WriteHeader(http.StatusInternalServerError)
		default:
			once3.Do(func() { close(started3) })
			<-release3
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	db := openVerifyStore(t)
	bc := bus.New()
	cfg1 := writeConfig(t, inflightConfig(srv.URL, time.Second, 5))
	eng, err := engine.New(cfg1, db, bc, clock.Real(), discardLogger())
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	_, events, unsubscribe := bc.Subscribe()
	defer unsubscribe()
	cancel, done := runEngine(t, eng)
	defer func() { cancel(); <-done }()

	// First check succeeds, establishing UP with one transition.
	waitFor(t, "initial UP transition", func() bool {
		return scalarInt(t, db, `SELECT count(*) FROM transitions`) == 1
	})
	select {
	case <-started2:
	case <-time.After(5 * time.Second):
		t.Fatal("second check never started")
	}
	if got := drainEvents(events); got != 1 {
		t.Fatalf("bus events before the held check = %d, want 1 (the initial UP)", got)
	}

	cfg2 := writeConfig(t, inflightConfig(srv.URL, time.Second, 1))
	if _, err := eng.Reconfigure(context.Background(), cfg2); err != nil {
		t.Fatalf("Reconfigure threshold: %v", err)
	}
	close(release2)

	select {
	case <-started3:
	case <-time.After(5 * time.Second):
		t.Fatal("third check never started under the new configuration")
	}
	if got := scalarInt(t, db, `SELECT count(*) FROM results WHERE monitor_id = 'm'`); got != 2 {
		t.Errorf("result rows after the held check = %d, want 2 (one new row only)", got)
	}
	if got := scalarInt(t, db, `SELECT count(*) FROM transitions`); got != 1 {
		t.Errorf("transitions after the held check = %d, want still 1", got)
	}
	if got := drainEvents(events); got != 0 {
		t.Errorf("bus events after the held check = %d, want 0", got)
	}

	close(release3)
	waitFor(t, "DOWN transition under threshold=1", func() bool {
		return scalarInt(t, db, `SELECT count(*) FROM transitions`) == 2
	})
	var to string
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT to_state FROM transitions ORDER BY id DESC LIMIT 1`).Scan(&to); err != nil {
		t.Fatalf("read latest transition: %v", err)
	}
	if to != string(model.StateDown) {
		t.Errorf("latest transition to_state = %q, want DOWN", to)
	}
	if got := drainEvents(events); got != 1 {
		t.Errorf("bus events after the DOWN transition = %d, want 1", got)
	}
}
