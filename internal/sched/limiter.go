package sched

import "sync"

// Limiter bounds concurrent check executions (§3.1, §7).
//
// It enforces two caps over one accounting: total checks in flight, and the
// subset of those that spawn a child process. A subprocess acquisition must
// satisfy both caps atomically, so the limiter can never admit more children
// than the subprocess budget even when global slots remain (see the package
// doc for why the caps are separate and why the second does not reserve slots
// out of the first).
//
// A Limiter is safe for concurrent use. Construct one with New; the zero
// Limiter is not usable because it would refuse every acquisition.
type Limiter struct {
	mu sync.Mutex

	total      int // risu.concurrency
	subprocess int // risu.script_concurrency

	all int // checks in flight
	sub int // checks in flight that spawn a child process
}

// New returns a limiter admitting at most total concurrent checks, of which at
// most subprocess may spawn a child process. Both must be >= 1; anything else
// is a programming error and panics (config validation guarantees the values).
//
// A subprocess cap larger than the total cap is accepted and is simply
// unreachable: the global cap is checked first.
func New(total, subprocess int) *Limiter {
	if total < 1 {
		panic("sched: New: total concurrency must be >= 1")
	}
	if subprocess < 1 {
		panic("sched: New: subprocess concurrency must be >= 1")
	}
	return &Limiter{total: total, subprocess: subprocess}
}

// TryAcquire is non-blocking. A subprocess acquisition must satisfy BOTH caps
// atomically: it fails unless all < total AND subprocess < subprocess cap.
// On success it returns an idempotent release function (safe to call twice or
// from a defer after a manual call). On failure it returns nil, false.
//
// A failed acquisition changes nothing. The release function decrements
// exactly the counters the acquisition incremented, so releasing a
// non-subprocess check never touches the subprocess count.
func (l *Limiter) TryAcquire(subprocess bool) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.all >= l.total {
		return nil, false
	}
	if subprocess && l.sub >= l.subprocess {
		return nil, false
	}

	l.all++
	if subprocess {
		l.sub++
	}

	// The release func may be called more than once, possibly after being
	// passed across goroutines; sync.Once makes the decrement happen exactly
	// once and keeps occupancy from going negative.
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()

			l.all--
			if subprocess {
				l.sub--
			}
		})
	}, true
}

// InUse reports the current occupancy, for tests and observability.
func (l *Limiter) InUse() (all, subprocess int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.all, l.sub
}
