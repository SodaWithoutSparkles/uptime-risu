// Package clock is the single source of time for the whole daemon (D23).
//
// Time must never be read with time.Now() outside this package: staleness
// boundaries (§5.4.4), retention boundaries, failure and recovery thresholds,
// scheduler behaviour and incident duration all depend on controllable time,
// and retrofitting an injectable clock after those exist means touching most of
// the codebase.
//
// The two readings are deliberately distinct, and the type system keeps them
// apart:
//
//   - Now() is the wall clock, used for persisted timestamps — reporting and
//     retention only (§6.6, §10.1). It keeps Go's monotonic reading so a
//     deadline built from it cannot be extended by a wall-clock step; storage
//     normalises it to UTC when it writes.
//   - Monotonic() returns an opaque, in-process Mono instant, used for age
//     decisions. Age must not be computed by subtracting a stored wall-clock
//     timestamp from the current wall clock: a clock step must not make a fresh
//     observation appear stale nor a stale one appear fresh (§5.4.4,
//     invariant 9).
//
// A wall time.Time cannot faithfully carry a monotonic reading: .UTC() and
// serialization strip it, and Go's own monotonic field is private. Encoding an
// age decision inside a time.Time therefore forces a silent wall-clock fallback
// whenever the reading is lost. Mixing the two axes is instead a compile error:
// Clock has no Since(time.Time), and a Mono can only be compared with another
// Mono, so a persisted wall timestamp cannot be passed where a monotonic instant
// is required.
package clock

import (
	"sort"
	"sync"
	"time"
)

// Mono is an opaque, in-process monotonic instant. It has no wall-clock meaning,
// must never be persisted, and is the ONLY input to an age decision (§5.4.4).
//
// Persisting a Mono is meaningless: it is a reading from the current process's
// monotonic clock and means nothing to another process or a later run.
// Boot-time aging of a persisted observation therefore necessarily uses the
// stored wall timestamp (§5.4.4 "Boot") — that path is owned by Phase 2 and is
// deliberately not implemented here.
//
// The zero Mono is a valid instant; Since against it is only meaningful when
// both instants came from the same Clock.
type Mono struct {
	d time.Duration
}

// Since reports the monotonic elapsed time from the earlier instant to this one.
// Both instants must have come from the same Clock: a Mono from another Clock
// (or another process) is meaningless, because the axis has no shared origin.
func (m Mono) Since(earlier Mono) time.Duration { return m.d - earlier.d }

// Ago returns the instant d earlier than m on the same Clock's axis. It exists
// for the one place a Mono has to be reconstructed from a duration: boot aging
// of a persisted observation (§5.4.4 "Boot"), whose wall timestamp has no
// monotonic reading. Seeding observedMono with now.Ago(age) keeps the runtime
// age decision on the residual — a monitor whose persisted observation is
// already part of the way to max_age becomes stale after the rest of it, rather
// than restarting the whole window at boot.
//
// The result may precede the Clock's origin — the age of a persisted
// observation is normally larger than the process uptime — and a negative
// offset is a valid reading, not an error: only differences between two Mono
// values on the same Clock have meaning, and m.Since(m.Ago(d)) == d exactly.
// Both instants must come from the same Clock, as with Since.
func (m Mono) Ago(d time.Duration) Mono { return Mono{d: m.d - d} }

// Clock is the injectable time source (D23).
type Clock interface {
	// Now returns the current wall-clock time. It is for persisted
	// timestamps — reporting and retention — and must never be used for an age
	// decision; use Monotonic for that (§5.4.4, §10.1).
	//
	// The production value keeps Go's monotonic reading, so a deadline derived
	// from it is immune to a wall-clock step. Callers must not normalise it
	// with .UTC() before building a deadline: that strips the reading. Storage
	// normalises on write.
	Now() time.Time
	// Monotonic returns the current monotonic instant, for staleness decisions
	// (§5.4.4, invariant 9). The instant is in-process only and must not be
	// persisted.
	Monotonic() Mono
	// After returns a channel that receives the wall-clock time once d has
	// elapsed, for timers that tests must be able to drive.
	After(d time.Duration) <-chan time.Time
}

// Real returns the production Clock, backed by the time package.
func Real() Clock { return realClock{} }

type realClock struct{}

// processStart is read once at package initialization and carries a monotonic
// reading. It is the origin of the production monotonic axis.
var processStart = time.Now()

// Now returns the current wall clock. It keeps Go's monotonic reading: a
// deadline built from it (context.WithDeadline) is measured on the monotonic
// axis, so a wall-clock step — a backward NTP correction in particular — cannot
// extend it. Persistence is unaffected because store.FormatTime normalises to
// UTC on the way into the database (§10.1); the location of this value is
// therefore not part of its contract.
func (realClock) Now() time.Time { return time.Now() }

// Monotonic returns the elapsed process-monotonic time since processStart.
//
// It is derived from the monotonic clock, never from wall arithmetic: both
// processStart and time.Now() carry an OS monotonic reading, and time.Since
// subtracts those readings. A wall-clock step (NTP correction, manual change,
// suspend/resume) can therefore not move the result in either direction
// (§5.4.4, invariant 9).
func (realClock) Monotonic() Mono { return Mono{d: time.Since(processStart)} }

func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Fake is a deterministic Clock for tests (D23). Time never advances on its own:
// a test moves it with Advance or SetWall.
//
// The two axes move independently, exactly as §5.4.4 requires:
//
//   - Advance(d) moves BOTH axes forward by d: wall time and monotonic time
//     both pass. It is the only method that fires After timers.
//   - SetWall(t) sets the wall clock alone, modelling an NTP/step correction or
//     suspend/resume. It changes what Now() reports and never changes monotonic
//     elapsed time, so it can neither make a fresh observation stale nor a stale
//     one fresh (invariant 9), and it never fires an After timer.
//
// The Fake keeps two plain numbers — the wall origin and the monotonic elapsed
// time — plus the wall offset applied by SetWall. There are no identity maps, no
// *time.Location tricks and no wall-difference fallback: an age decision reads
// the monotonic number and nothing else.
type Fake struct {
	mu          sync.Mutex
	initialized bool
	origin      time.Time     // wall clock at monotonic zero, captured at init
	mono        time.Duration // elapsed monotonic time since origin
	offset      time.Duration // wall-clock steps applied by SetWall
	timers      []*fakeTimer
}

type fakeTimer struct {
	deadline time.Duration // in monotonic terms
	ch       chan time.Time
}

// NewFake returns a Fake Clock whose current time is wall.
func NewFake(wall time.Time) *Fake {
	f := &Fake{}
	f.SetWall(wall)
	return f
}

// SetWall sets the wall clock. On a zero-value Fake it initializes the Fake;
// afterwards it models a wall-clock step and does not change elapsed monotonic
// time (§5.4.4). It never fires After timers — use Advance for that.
func (f *Fake) SetWall(t time.Time) {
	t = t.UTC()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.initialized {
		f.initialized = true
		f.origin = t
		f.mono = 0
		f.offset = 0
		return
	}
	f.offset = t.Sub(f.origin.Add(f.mono))
}

// Advance moves elapsed time forward by d, moving both the wall and the
// monotonic axis, and fires the After timers it reaches. A negative duration is
// a test bug and panics.
func (f *Fake) Advance(d time.Duration) {
	if d < 0 {
		panic("clock: Fake.Advance called with a negative duration")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mono += d
	due := f.timers[:0]
	for _, t := range f.timers {
		if t.deadline <= f.mono {
			t.ch <- f.nowLocked()
			continue
		}
		due = append(due, t)
	}
	f.timers = due
	sort.SliceStable(f.timers, func(i, j int) bool { return f.timers[i].deadline < f.timers[j].deadline })
}

// Now returns the current wall-clock time in UTC. It is for persisted
// timestamps; use Monotonic for an age decision.
func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nowLocked()
}

// Monotonic returns the current monotonic instant. Only Advance moves it;
// SetWall does not (§5.4.4, invariant 9).
func (f *Fake) Monotonic() Mono {
	f.mu.Lock()
	defer f.mu.Unlock()
	return Mono{d: f.mono}
}

// After returns a channel that receives a value once Advance has moved elapsed
// time past d. SetWall never fires it. A non-positive d fires immediately.
func (f *Fake) After(d time.Duration) <-chan time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- f.nowLocked()
		return ch
	}
	f.timers = append(f.timers, &fakeTimer{deadline: f.mono + d, ch: ch})
	return ch
}

// HasTimerAt reports whether a pending After timer is scheduled for wall time t.
// Tests use it to ensure a goroutine has registered its timer before Advance
// jumps past the deadline.
func (f *Fake) HasTimerAt(t time.Time) bool {
	t = t.UTC()
	f.mu.Lock()
	defer f.mu.Unlock()
	target := t.Sub(f.origin.Add(f.offset))
	for _, tm := range f.timers {
		if tm.deadline == target {
			return true
		}
	}
	return false
}

// nowLocked returns the current wall clock. Callers must hold f.mu.
func (f *Fake) nowLocked() time.Time {
	return f.origin.Add(f.mono).Add(f.offset).UTC()
}
