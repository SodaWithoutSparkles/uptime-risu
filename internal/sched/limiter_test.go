package sched

import (
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
)

// assertInUse fails the test unless occupancy is exactly wantAll, wantSub.
func assertInUse(t *testing.T, l *Limiter, wantAll, wantSub int) {
	t.Helper()
	if all, sub := l.InUse(); all != wantAll || sub != wantSub {
		t.Fatalf("InUse() = (%d, %d), want (%d, %d)", all, sub, wantAll, wantSub)
	}
}

// TestNewPanicsOnNonPositiveCaps: both caps must be >= 1. Anything else is a
// programming error, because config validation guarantees the values (§4) and
// a zero cap would refuse every check forever.
func TestNewPanicsOnNonPositiveCaps(t *testing.T) {
	cases := []struct {
		name       string
		total, sub int
	}{
		{"zero total", 0, 1},
		{"negative total", -1, 1},
		{"zero subprocess", 1, 0},
		{"negative subprocess", 1, -1},
		{"both zero", 0, 0},
		{"both negative", -5, -5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("New(%d, %d) did not panic", tc.total, tc.sub)
				}
			}()
			New(tc.total, tc.sub)
		})
	}
}

// TestTotalCap: total slots can be occupied; the next acquisition is refused;
// releasing one makes exactly one slot available again. The acquisitions are
// non-subprocess, so the subprocess count must stay at zero throughout.
func TestTotalCap(t *testing.T) {
	l := New(3, 2)

	releases := make([]func(), 0, 3)
	for i := 0; i < 3; i++ {
		release, ok := l.TryAcquire(false)
		if !ok {
			t.Fatalf("acquisition %d: TryAcquire(false) = false, want true", i)
		}
		releases = append(releases, release)
	}
	assertInUse(t, l, 3, 0)

	if release, ok := l.TryAcquire(false); ok {
		release()
		t.Fatal("TryAcquire(false) succeeded at the total cap, want refusal")
	}
	// A refused acquisition must not leave a count behind.
	assertInUse(t, l, 3, 0)

	releases[0]()
	assertInUse(t, l, 2, 0)

	if release, ok := l.TryAcquire(false); !ok {
		t.Fatal("TryAcquire(false) = false after a release, want true")
	} else {
		release()
	}
	assertInUse(t, l, 2, 0)
}

// TestSubprocessCap: the subprocess cap binds the child-spawning subset even
// while global slots remain, and a non-subprocess acquisition still succeeds
// against the same budget. The second cap does not reserve slots out of the
// first (§3.1).
func TestSubprocessCap(t *testing.T) {
	l := New(10, 2)

	release1, ok := l.TryAcquire(true)
	if !ok {
		t.Fatal("first subprocess acquisition refused")
	}
	release2, ok := l.TryAcquire(true)
	if !ok {
		t.Fatal("second subprocess acquisition refused")
	}
	assertInUse(t, l, 2, 2)

	if release, ok := l.TryAcquire(true); ok {
		release()
		t.Fatal("third subprocess acquisition succeeded at the subprocess cap, want refusal")
	}
	assertInUse(t, l, 2, 2)

	release3, ok := l.TryAcquire(false)
	if !ok {
		t.Fatal("non-subprocess acquisition refused while global slots remain")
	}
	assertInUse(t, l, 3, 2)

	release3()
	release2()
	release1()
	assertInUse(t, l, 0, 0)

	// With both child slots back, subprocess acquisitions succeed again.
	release4, ok := l.TryAcquire(true)
	if !ok {
		t.Fatal("subprocess acquisition refused after releases")
	}
	release4()
	assertInUse(t, l, 0, 0)
}

// TestSubprocessAcquisitionRequiresBothCaps: a subprocess acquisition fails
// when the global cap is full even though the subprocess cap has room. The
// check is atomic, not "take whichever budget is free".
func TestSubprocessAcquisitionRequiresBothCaps(t *testing.T) {
	l := New(3, 3)

	releases := make([]func(), 0, 3)
	for i := 0; i < 3; i++ {
		release, ok := l.TryAcquire(false)
		if !ok {
			t.Fatalf("acquisition %d: TryAcquire(false) = false, want true", i)
		}
		releases = append(releases, release)
	}
	assertInUse(t, l, 3, 0)

	if release, ok := l.TryAcquire(true); ok {
		release()
		t.Fatal("subprocess acquisition succeeded with the global cap full, want refusal")
	}
	// The failed attempt must not have consumed a subprocess slot.
	assertInUse(t, l, 3, 0)

	releases[0]()
	release, ok := l.TryAcquire(true)
	if !ok {
		t.Fatal("subprocess acquisition refused after a global slot was released")
	}
	assertInUse(t, l, 3, 1)
	release()
	assertInUse(t, l, 2, 0)
}

// TestReleaseIsIdempotent: releasing twice decrements once, so occupancy never
// goes negative and a double release cannot admit extra work. Releasing from a
// defer after a manual call is the case this protects.
func TestReleaseIsIdempotent(t *testing.T) {
	l := New(1, 1)

	release, ok := l.TryAcquire(true)
	if !ok {
		t.Fatal("subprocess acquisition refused")
	}
	assertInUse(t, l, 1, 1)

	release()
	release()
	release()
	assertInUse(t, l, 0, 0)

	// The over-release must not have loosened either cap.
	again, ok := l.TryAcquire(true)
	if !ok {
		t.Fatal("acquisition refused after release, want true")
	}
	assertInUse(t, l, 1, 1)
	if extra, ok := l.TryAcquire(false); ok {
		extra()
		t.Fatal("acquisition succeeded past the total cap after a double release")
	}
	again()
	assertInUse(t, l, 0, 0)

	// Same for a non-subprocess acquisition: its release must not touch the
	// subprocess count.
	l = New(2, 2)
	releaseA, ok := l.TryAcquire(false)
	if !ok {
		t.Fatal("non-subprocess acquisition refused")
	}
	releaseA()
	releaseA()
	assertInUse(t, l, 0, 0)

	releaseB, ok := l.TryAcquire(true)
	if !ok {
		t.Fatal("subprocess acquisition refused after non-subprocess release")
	}
	releaseC, ok := l.TryAcquire(true)
	if !ok {
		t.Fatal("second subprocess acquisition refused; release touched the wrong counter")
	}
	releaseB()
	releaseC()
	assertInUse(t, l, 0, 0)
}

// atomicMax records v as the new maximum if it is larger than the current one.
func atomicMax(dst *atomic.Int64, v int) {
	v64 := int64(v)
	for {
		cur := dst.Load()
		if v64 <= cur || dst.CompareAndSwap(cur, v64) {
			return
		}
	}
}

// TestConcurrentStress: 100 goroutines acquire and release a mix of
// subprocess and non-subprocess slots. The observed maxima must never exceed
// either cap, every release must be accounted for, and occupancy must be
// (0, 0) when the dust settles. Run with -race.
func TestConcurrentStress(t *testing.T) {
	const (
		goroutines = 100
		iterations = 200
		totalCap   = 8
		subCap     = 3
	)

	l := New(totalCap, subCap)

	var (
		maxAll atomic.Int64
		maxSub atomic.Int64
		wg     sync.WaitGroup
	)

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()

			rng := rand.New(rand.NewSource(seed))

			for i := 0; i < iterations; i++ {
				wantSub := rng.Intn(2) == 0

				release, ok := l.TryAcquire(wantSub)
				if !ok {
					// Refusal is a valid outcome; the caller would pick
					// another monitor. Nothing to release.
					continue
				}

				all, sub := l.InUse()
				atomicMax(&maxAll, all)
				atomicMax(&maxSub, sub)
				if all > totalCap {
					t.Errorf("InUse() all = %d exceeds total cap %d", all, totalCap)
				}
				if sub > subCap {
					t.Errorf("InUse() subprocess = %d exceeds subprocess cap %d", sub, subCap)
				}
				if wantSub && sub < 1 {
					t.Errorf("subprocess acquisition not counted in subprocess occupancy: %d", sub)
				}

				release()
				if rng.Intn(10) == 0 {
					// A defer after a manual call must be harmless.
					release()
				}
			}
		}(int64(g))
	}

	wg.Wait()
	assertInUse(t, l, 0, 0)

	if got := maxAll.Load(); got > totalCap {
		t.Fatalf("max observed total occupancy = %d, want <= %d", got, totalCap)
	}
	if got := maxSub.Load(); got > subCap {
		t.Fatalf("max observed subprocess occupancy = %d, want <= %d", got, subCap)
	}
	// The stress must actually have admitted work, or it proves nothing.
	if maxAll.Load() == 0 {
		t.Fatal("no acquisition ever succeeded; the stress exercised nothing")
	}
}
