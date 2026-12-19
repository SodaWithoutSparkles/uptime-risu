package cli

// Independent Phase 7 reload-ordering verification (tester).
//
// The fixture is a real engine/store/API plus a fake dispatcher whose stop
// blocks. While the reload is held between the old and new dispatcher, a real
// check commits a transition; the durable job must name the NEW destination.
// The stop modes pin that a reload passes drain=false (no final tick) while a
// shutdown passes drain=true.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

type p7vStop struct {
	drain bool
}

type p7vStarter struct {
	mu          sync.Mutex
	starts      int
	stops       []p7vStop
	entered     chan struct{}
	release     chan struct{}
	onceEnter   sync.Once
	onceRelease sync.Once
}

func newP7vStarter() *p7vStarter {
	return &p7vStarter{entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *p7vStarter) start(context.Context, *config.Config) func(bool) {
	s.mu.Lock()
	s.starts++
	s.mu.Unlock()
	return func(drain bool) {
		s.mu.Lock()
		s.stops = append(s.stops, p7vStop{drain: drain})
		s.mu.Unlock()
		s.onceEnter.Do(func() { close(s.entered) })
		<-s.release
	}
}

func (s *p7vStarter) startCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starts
}

func (s *p7vStarter) stopModes() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]bool, len(s.stops))
	for i, st := range s.stops {
		out[i] = st.drain
	}
	return out
}

func (s *p7vStarter) releaseAll() {
	s.onceRelease.Do(func() { close(s.release) })
}

func TestVerifyReloadSinkGapAndStopModes(t *testing.T) {
	first := loadRuntimeConfig(t, runtimeConfigWithDestination(
		"one", "mon", testAccessToken, false, "old", "http://127.0.0.1:1/old"))
	starter := newP7vStarter()
	f := newRuntimeFixtureWith(t, first, starter.start)
	t.Cleanup(starter.releaseAll) // runs before rt.Stop, so a failure cannot deadlock

	second := loadRuntimeConfig(t, runtimeConfigWithDestination(
		"one", "mon", testAccessToken, false, "hooks", "http://127.0.0.1:1/hooks"))

	applied := make(chan error, 1)
	go func() { applied <- f.rt.Apply(context.Background(), second) }()

	select {
	case <-starter.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("reload never reached the old dispatcher's stop")
	}
	if got := starter.startCount(); got != 1 {
		t.Fatalf("dispatcher starts before the old stop returned = %d, want 1", got)
	}

	// The old dispatcher is held. Run the real engine; its boot check fails and
	// commits a transition while the reload is in the sink-swap gap.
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
		t.Errorf("job destination in the gap = %q, want %q (the new manager must record it)",
			job.Destination, "hooks")
	}
	oldJobs, err := f.st.PendingJobs(context.Background(), f.clk.Now().Add(time.Hour), 10)
	if err != nil {
		t.Fatalf("PendingJobs: %v", err)
	}
	for _, j := range oldJobs {
		if j.Destination == "old" {
			t.Errorf("a job was recorded against the removed destination: %+v", j)
		}
	}

	starter.releaseAll()
	if err := <-applied; err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := starter.startCount(); got != 2 {
		t.Errorf("dispatcher starts after the reload = %d, want 2", got)
	}

	f.rt.Stop()
	modes := starter.stopModes()
	if len(modes) != 2 {
		t.Fatalf("stop modes = %v, want two stops", modes)
	}
	if modes[0] {
		t.Errorf("reload stop drain = true, want false: the old dispatcher must not run its final tick")
	}
	if !modes[1] {
		t.Errorf("shutdown stop drain = false, want true: shutdown keeps the final tick")
	}
}
