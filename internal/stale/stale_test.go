package stale

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
)

var base = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

// TestExpired pins the pure boundary: stale iff elapsed > maxAge, and a
// non-positive maxAge disables staleness entirely (§5.4.2, §5.4.4).
func TestExpired(t *testing.T) {
	const maxAge = time.Minute
	tests := []struct {
		name    string
		elapsed time.Duration
		maxAge  time.Duration
		want    bool
	}{
		{"zero max age disables staleness", time.Hour, 0, false},
		{"negative max age disables staleness", time.Hour, -maxAge, false},
		{"elapsed zero", 0, maxAge, false},
		{"elapsed below boundary", maxAge - time.Nanosecond, maxAge, false},
		{"elapsed exactly at boundary is not stale", maxAge, maxAge, false},
		{"elapsed just past boundary", maxAge + time.Nanosecond, maxAge, true},
		{"elapsed well past boundary", 2 * maxAge, maxAge, true},
		{"negative elapsed is not stale", -maxAge, maxAge, false},
		{"negative elapsed with disabled staleness", -maxAge, 0, false},
		{"negative elapsed and negative max age", -maxAge, -maxAge, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Expired(tc.elapsed, tc.maxAge); got != tc.want {
				t.Errorf("Expired(%v, %v) = %v, want %v", tc.elapsed, tc.maxAge, got, tc.want)
			}
		})
	}
}

// signalClock wraps a Fake and reports each After registration after the timer
// exists. That lets a test advance the fake clock without a scheduling sleep:
// once the signal is received, the timer it is about to drive is registered.
type signalClock struct {
	*clock.Fake
	after chan time.Duration
}

func newSignalClock(wall time.Time) *signalClock {
	return &signalClock{Fake: clock.NewFake(wall), after: make(chan time.Duration, 16)}
}

func (c *signalClock) After(d time.Duration) <-chan time.Time {
	ch := c.Fake.After(d)
	c.after <- d
	return ch
}

// recorder records each sweep's wall-time argument and signals completion.
type recorder struct {
	mu    sync.Mutex
	calls []time.Time
	due   chan time.Time
}

func newRecorder() *recorder { return &recorder{due: make(chan time.Time, 16)} }

func (r *recorder) sweep(_ context.Context, now time.Time) int {
	r.mu.Lock()
	r.calls = append(r.calls, now)
	r.mu.Unlock()
	r.due <- now
	return 1
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func waitAfter(t *testing.T, ch <-chan time.Duration) time.Duration {
	t.Helper()
	select {
	case d := <-ch:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the pass to register a timer")
		return 0
	}
}

func waitSweep(t *testing.T, ch <-chan time.Time) time.Time {
	t.Helper()
	select {
	case now := <-ch:
		return now
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a sweep")
		return time.Time{}
	}
}

func assertNoSweep(t *testing.T, r *recorder, wantCount int, when string) {
	t.Helper()
	select {
	case got := <-r.due:
		t.Fatalf("sweep ran %s at %v", when, got)
	default:
	}
	if n := r.count(); n != wantCount {
		t.Fatalf("sweep count %s = %d, want %d", when, n, wantCount)
	}
}

// TestPassRunsOncePerCadence drives the pass with a Fake clock: partial
// cadences never fire, one sweep fires per full cadence, and the wall-time
// argument is the fake clock's UTC Now at that moment.
func TestPassRunsOncePerCadence(t *testing.T) {
	clk := newSignalClock(base)
	rec := newRecorder()
	p := New(clk, nil, rec.sweep)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	if d := waitAfter(t, clk.after); d != Cadence {
		t.Fatalf("first timer = %v, want Cadence %v", d, Cadence)
	}

	// A quarter cadence at a time: no sweep before the boundary.
	clk.Advance(Cadence / 4)
	assertNoSweep(t, rec, 0, "after one quarter cadence")
	clk.Advance(Cadence / 4)
	assertNoSweep(t, rec, 0, "after half a cadence")
	clk.Advance(Cadence / 4)
	assertNoSweep(t, rec, 0, "after three quarters of a cadence")

	// Reaching exactly one cadence fires exactly once.
	clk.Advance(Cadence / 4)
	got := waitSweep(t, rec.due)
	if want := base.Add(Cadence); !got.Equal(want) {
		t.Errorf("first sweep wall time = %v, want %v", got, want)
	}
	if got.Location() != time.UTC {
		t.Errorf("first sweep location = %v, want UTC", got.Location())
	}
	if n := rec.count(); n != 1 {
		t.Fatalf("sweep count after one cadence = %d, want 1", n)
	}

	// A wall-clock step alone must neither fire the timer nor move the age
	// axis; the next sweep still needs a full cadence of Advance.
	if d := waitAfter(t, clk.after); d != Cadence {
		t.Fatalf("second timer = %v, want Cadence %v", d, Cadence)
	}
	stepped := base.Add(time.Hour)
	clk.SetWall(stepped)
	assertNoSweep(t, rec, 1, "after a wall-clock step")

	clk.Advance(Cadence / 2)
	assertNoSweep(t, rec, 1, "half a cadence after the wall step")
	clk.Advance(Cadence / 2)
	got = waitSweep(t, rec.due)
	if want := stepped.Add(Cadence); !got.Equal(want) {
		t.Errorf("second sweep wall time = %v, want %v", got, want)
	}
	if got.Location() != time.UTC {
		t.Errorf("second sweep location = %v, want UTC", got.Location())
	}
	if n := rec.count(); n != 2 {
		t.Fatalf("sweep count after two cadences = %d, want 2", n)
	}
}

// TestPassStopsOnCancel asserts Run returns promptly on cancellation and that
// advancing the fake clock afterwards produces no further sweeps.
func TestPassStopsOnCancel(t *testing.T) {
	clk := newSignalClock(base)
	rec := newRecorder()
	p := New(clk, nil, rec.sweep)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()

	waitAfter(t, clk.after)
	clk.Advance(Cadence)
	waitSweep(t, rec.due)
	waitAfter(t, clk.after)

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}

	clk.Advance(10 * Cadence)
	select {
	case got := <-rec.due:
		t.Fatalf("sweep ran after cancellation at %v", got)
	default:
	}
	if n := rec.count(); n != 1 {
		t.Fatalf("sweep count after cancellation = %d, want 1", n)
	}
}

// TestPassDoesNotSweepWhenCancelAndTimerRace asserts the guard that wins when
// ctx.Done and the cadence timer become ready together: cancellation wins.
func TestPassDoesNotSweepWhenCancelAndTimerRace(t *testing.T) {
	clk := newSignalClock(base)
	rec := newRecorder()
	p := New(clk, nil, rec.sweep)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()

	waitAfter(t, clk.after)
	cancel()
	// Fire the already-registered timer before Run has necessarily observed
	// the cancellation, forcing the select to choose between two ready cases.
	clk.Advance(Cadence)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	if n := rec.count(); n != 0 {
		t.Fatalf("sweep count = %d, want 0: no sweep may run after ctx is done", n)
	}
}

// TestNewRequiresSweep asserts a pass without a sweep is a programming error,
// not a silent no-op.
func TestNewRequiresSweep(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("New with a nil sweep did not panic")
		}
	}()
	New(clock.NewFake(base), nil, nil)
}

// TestNewRequiresClock asserts a pass without a clock is a programming error.
func TestNewRequiresClock(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("New with a nil clock did not panic")
		}
	}()
	New(nil, nil, func(context.Context, time.Time) int { return 0 })
}

// TestNewAcceptsNilLog asserts logging is optional.
func TestNewAcceptsNilLog(t *testing.T) {
	p := New(clock.NewFake(base), nil, func(context.Context, time.Time) int { return 0 })
	if p.log == nil {
		t.Fatal("New(nil log) left a nil logger")
	}
}
