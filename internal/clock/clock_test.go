package clock

import (
	"testing"
	"time"
)

var base = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

// TestFakeSetWallForwardDoesNotAge asserts §5.4.4 / invariant 9 for a forward
// wall-clock step: SetWall moves what Now() reports but leaves monotonic age
// untouched, so it cannot make a fresh observation appear stale.
func TestFakeSetWallForwardDoesNotAge(t *testing.T) {
	f := NewFake(base)
	mark := f.Monotonic()

	f.SetWall(base.Add(time.Hour))

	if got := f.Monotonic().Since(mark); got != 0 {
		t.Errorf("monotonic age after a forward wall step = %v, want 0", got)
	}
	if got := f.Now(); !got.Equal(base.Add(time.Hour)) {
		t.Errorf("Now() = %v, want the stepped wall clock %v", got, base.Add(time.Hour))
	}
}

// TestFakeSetWallBackwardDoesNotAge asserts §5.4.4 / invariant 9 for a backward
// wall-clock step: it cannot make a stale observation appear fresh either.
func TestFakeSetWallBackwardDoesNotAge(t *testing.T) {
	f := NewFake(base)
	f.Advance(5 * time.Minute)
	mark := f.Monotonic()

	f.SetWall(base.Add(-time.Hour))

	if got := f.Monotonic().Since(mark); got != 0 {
		t.Errorf("monotonic age after a backward wall step = %v, want 0", got)
	}
	if got := f.Now(); !got.Equal(base.Add(-time.Hour)) {
		t.Errorf("Now() = %v, want the stepped wall clock %v", got, base.Add(-time.Hour))
	}
}

// TestFakeAdvanceAges asserts Advance moves the monotonic axis by exactly d.
func TestFakeAdvanceAges(t *testing.T) {
	f := NewFake(base)
	mark := f.Monotonic()

	f.Advance(24 * time.Hour)

	if got := f.Monotonic().Since(mark); got != 24*time.Hour {
		t.Errorf("monotonic age after Advance(24h) = %v, want 24h", got)
	}
	if got := f.Now(); !got.Equal(base.Add(24 * time.Hour)) {
		t.Errorf("Now() = %v, want %v", got, base.Add(24*time.Hour))
	}
}

// TestFakeAfterFiresOnAdvanceNotSetWall asserts a timer is driven by the
// monotonic axis only: Advance(d) fires it, SetWall(d) does not (§5.4.4).
func TestFakeAfterFiresOnAdvanceNotSetWall(t *testing.T) {
	f := NewFake(base)
	ch := f.After(time.Minute)

	f.SetWall(base.Add(time.Hour)) // wall moves alone; must not fire
	assertNotFired(t, ch)

	f.Advance(time.Minute) // monotonic time reaches the deadline
	assertFired(t, ch, base.Add(time.Hour).Add(time.Minute))
}

// TestFakeAgeAcrossFreshNowIsZero asserts an age taken across a fresh Now() with
// no Advance is zero and stays stable: Now() itself confers no age.
func TestFakeAgeAcrossFreshNowIsZero(t *testing.T) {
	f := NewFake(base)
	mark := f.Monotonic()

	for i := 0; i < 5; i++ {
		_ = f.Now()
		if got := f.Monotonic().Since(mark); got != 0 {
			t.Fatalf("age across fresh Now() call %d = %v, want 0", i, got)
		}
	}
}

// TestFakeSetWallAfterAdvanceKeepsAge asserts the two axes compose: after
// Advance the exact monotonic age is reported even once the wall clock has been
// stepped, and a later Advance moves the stepped wall forward.
func TestFakeSetWallAfterAdvanceKeepsAge(t *testing.T) {
	f := NewFake(base)
	mark := f.Monotonic()

	f.Advance(10 * time.Minute)
	f.SetWall(base.Add(-time.Hour)) // a backwards correction: wall is now base-1h

	if got := f.Monotonic().Since(mark); got != 10*time.Minute {
		t.Errorf("age = %v, want 10m unaffected by the wall step", got)
	}
	if got := f.Now(); !got.Equal(base.Add(-time.Hour)) {
		t.Errorf("Now() = %v, want the stepped wall clock %v", got, base.Add(-time.Hour))
	}

	f.Advance(5 * time.Minute)
	if got := f.Monotonic().Since(mark); got != 15*time.Minute {
		t.Errorf("age after further Advance = %v, want 15m", got)
	}
	if got := f.Now(); !got.Equal(base.Add(-time.Hour).Add(5 * time.Minute)) {
		t.Errorf("Now() after Advance = %v, want wall step plus 5m", got)
	}
}

// TestFakeZeroValue asserts the documented zero-value contract: first SetWall
// initializes the Fake.
func TestFakeZeroValue(t *testing.T) {
	var f Fake
	f.SetWall(base)
	mark := f.Monotonic()
	f.Advance(time.Minute)

	if got := f.Monotonic().Since(mark); got != time.Minute {
		t.Errorf("age = %v, want 1m", got)
	}
}

// TestFakeAfter asserts timers fire only when Advance reaches them, in order.
func TestFakeAfter(t *testing.T) {
	f := NewFake(base)
	late := f.After(2 * time.Minute)
	early := f.After(time.Minute)

	f.Advance(59 * time.Second)
	assertNotFired(t, early)
	assertNotFired(t, late)

	f.Advance(time.Second)
	assertFired(t, early, base.Add(time.Minute))
	assertNotFired(t, late)

	f.Advance(time.Minute)
	assertFired(t, late, base.Add(2*time.Minute))
}

// TestFakeAfterNonPositiveFiresImmediately asserts After(0) is usable as a timer
// that is already due.
func TestFakeAfterNonPositiveFiresImmediately(t *testing.T) {
	f := NewFake(base)
	assertFired(t, f.After(0), base)
}

// TestFakeAdvancePanicsOnNegative asserts a test bug is loud rather than silent.
func TestFakeAdvancePanicsOnNegative(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Advance(-1s) did not panic")
		}
	}()
	NewFake(base).Advance(-time.Second)
}

// TestRealNowKeepsMonotonicReading pins the deadline property of the production
// clock (§9.3): Now() must carry Go's monotonic reading, so a wall-clock step —
// backward in particular — cannot extend a context deadline built from it.
// Persistence is unaffected: store.FormatTime normalises to UTC when it writes
// (§10.1), so the reading is only observed in-process.
func TestRealNowKeepsMonotonicReading(t *testing.T) {
	got := Real().Now()
	// Round(0) strips the monotonic reading. A value that still differs from its
	// stripped copy is carrying one.
	if got.Round(0) == got {
		t.Fatalf("Real().Now() = %v carries no monotonic reading", got)
	}
	// The value is still the wall clock: it names the same instant time.Now()
	// does. Sub falls back to wall arithmetic because the UTC operand has no
	// monotonic reading.
	if d := got.Sub(time.Now().UTC()); d < -time.Second || d > time.Second {
		t.Errorf("Real().Now() is %v from the wall clock, want the same instant", d)
	}
}

// TestFakeNowIsStillAPlainWallClock asserts the fake stays deterministic: its
// Now() carries no monotonic reading, so a deadline taken from it is wall-only
// and a test can move it with SetWall; the fake still drives the deadlines it
// produced. Fake-driven deadlines therefore keep working unchanged.
func TestFakeNowIsStillAPlainWallClock(t *testing.T) {
	f := NewFake(base)
	if got := f.Now(); got.Round(0) != got {
		t.Errorf("Fake.Now() = %v carries a monotonic reading, want a plain wall clock", got)
	}

	deadline := f.Now().Add(time.Minute)
	f.Advance(time.Minute)
	if got := f.Now(); !got.Equal(deadline) {
		t.Errorf("Now() after Advance = %v, want the deadline %v", got, deadline)
	}
}

// TestRealMonotonicAdvancesAcrossSleep is a smoke test, not a determinism test:
// it asserts Real().Monotonic() is derived from the monotonic clock and advances
// across a real sleep. Real wall-clock steps cannot be injected here, so the
// wall-independence property itself is covered deterministically by the Fake
// tests above.
func TestRealMonotonicAdvancesAcrossSleep(t *testing.T) {
	c := Real()
	start := c.Monotonic()

	time.Sleep(20 * time.Millisecond)

	if d := c.Monotonic().Since(start); d <= 0 {
		t.Errorf("monotonic age across a 20ms sleep = %v, want > 0", d)
	}
	select {
	case <-c.After(0):
	case <-time.After(time.Second):
		t.Error("After(0) did not fire")
	}
}

func assertFired(t *testing.T, ch <-chan time.Time, want time.Time) {
	t.Helper()
	select {
	case got := <-ch:
		if !got.Equal(want) {
			t.Errorf("timer fired at %v, want %v", got, want)
		}
	default:
		t.Errorf("timer at %v did not fire", want)
	}
}

func assertNotFired(t *testing.T, ch <-chan time.Time) {
	t.Helper()
	select {
	case got := <-ch:
		t.Errorf("timer fired early at %v", got)
	default:
	}
}
