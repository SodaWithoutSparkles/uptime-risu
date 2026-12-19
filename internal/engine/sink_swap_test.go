package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// swapRecordingSink records each transition it is handed, keyed by the fields
// that identify one publication. The engine's sink seam does not carry the
// transitions.id, so the key is the resource, the state change and the
// (fake-clock) observation instant.
type swapRecordingSink struct {
	mu   sync.Mutex
	seen map[string]int
}

func newSwapRecordingSink() *swapRecordingSink {
	return &swapRecordingSink{seen: make(map[string]int)}
}

func (s *swapRecordingSink) RecordTransition(_ context.Context, t model.Transition, _ model.ResultClass, _ string) error {
	key := fmt.Sprintf("%s|%s|%s|%s|%d", t.ResourceKind, t.ResourceID, t.FromState, t.ToState, t.At.UnixNano())
	s.mu.Lock()
	s.seen[key]++
	s.mu.Unlock()
	return nil
}

func (s *swapRecordingSink) snapshot() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.seen))
	for k, v := range s.seen {
		out[k] = v
	}
	return out
}

// TestTransitionSinkSwapWhileRunning is the D-REL reload contract for the sink:
// SetTransitionSink may be called while Run is active, a concurrent publication
// reaches exactly one sink, and continuous swapping neither duplicates nor
// drops a committed transition. The in-flight window is the documented one: a
// call already executing on the old sink finishes there; the next call loads
// the new pointer.
func TestTransitionSinkSwapWhileRunning(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Alternate OK and failure so every check produces a transition.
		if requests.Add(1)%2 == 0 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	yaml := fmt.Sprintf(`
risu:
  name: engine-sink-swap

defaults:
  interval: 1s
  timeout: 1s

monitors:
  - id: web
    name: web
    type: http
    url: %s
    allow_private: true
`, srv.URL)

	a, b := newSwapRecordingSink(), newSwapRecordingSink()
	h := newHarnessWith(t, yaml, func(e *Engine) { e.SetTransitionSink(a) })

	stop := make(chan struct{})
	var swapWG sync.WaitGroup
	swapWG.Add(1)
	go func() {
		defer swapWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				h.eng.SetTransitionSink(b)
			} else {
				h.eng.SetTransitionSink(a)
			}
			runtime.Gosched()
		}
	}()

	// Drive the scheduler through enough checks that the swap really races the
	// apply path, then drain every in-flight check before asserting.
	const checks = 12
	for i := 0; i < checks; i++ {
		want := h.resultCount() + 1
		h.tickUntil(func() bool { return h.resultCount() >= want })
	}
	close(stop)
	swapWG.Wait()
	h.stop()

	combined := make(map[string]int)
	for _, sink := range []*swapRecordingSink{a, b} {
		for key, n := range sink.snapshot() {
			combined[key] += n
		}
	}
	committed := queryInt(t, h.db, `SELECT COUNT(*) FROM transitions`)
	if len(combined) != committed {
		t.Errorf("sinks recorded %d distinct transitions, want %d (a swap must neither drop nor duplicate)", len(combined), committed)
	}
	for key, n := range combined {
		if n != 1 {
			t.Errorf("transition %s recorded %d times, want exactly 1", key, n)
		}
	}
}
