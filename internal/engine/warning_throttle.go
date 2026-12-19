package engine

import (
	"sync"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
)

const (
	// warningLogInterval is how long a repeat of the same check warning on the
	// same monitor is suppressed after it was logged once.
	//
	// A warning is diagnostic, not health (§5.5), and it is produced on every
	// check until the operator fixes the configuration: on a monitor with a
	// short interval that is hundreds of identical lines an hour, which buries
	// every other log line. Five minutes keeps the condition visible without
	// making the log useless.
	warningLogInterval = 5 * time.Minute

	// warningLimiterPruneAt bounds the limiter's map. It only grows with new
	// (monitor, warning) pairs — a reload can introduce new monitor ids — so a
	// long-lived daemon that is reconfigured repeatedly would otherwise keep
	// one entry per pair forever. Expired entries are dropped once the map
	// passes this size.
	warningLimiterPruneAt = 1024
)

// warningKey identifies one repeated diagnostic: the monitor it belongs to and
// the stable warning id (§4.3). Two monitors warning about the same thing are
// separate conditions; one monitor warning about two things is also separate.
type warningKey struct {
	monitor string
	warning string
}

// warningLimiter throttles repeated per-check warning logs. The first
// occurrence of a key is always logged immediately; later ones are dropped
// until warningLogInterval has elapsed on the engine's monotonic clock.
//
// It carries its own mutex because runCheck logs before applyOutcome takes the
// engine mutex, and the two must not contend. It is safe for concurrent use.
type warningLimiter struct {
	mu   sync.Mutex
	last map[warningKey]clock.Mono
}

// allow reports whether the (monitor, warning) pair may be logged at now, and
// records now when it may. Elapsed time is measured on the monotonic axis, so
// a wall-clock step can neither replay nor extend the suppression (§5.4.4
// invariant 9 has the same reasoning for age).
func (l *warningLimiter) allow(now clock.Mono, monitor, warning string) bool {
	key := warningKey{monitor: monitor, warning: warning}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.last == nil {
		l.last = make(map[warningKey]clock.Mono)
	}
	if prev, ok := l.last[key]; ok && now.Since(prev) < warningLogInterval {
		return false
	}
	if _, known := l.last[key]; !known && len(l.last) >= warningLimiterPruneAt {
		l.pruneLocked(now)
	}
	l.last[key] = now
	return true
}

// pruneLocked drops keys whose suppression window has expired. Callers must
// hold l.mu.
func (l *warningLimiter) pruneLocked(now clock.Mono) {
	for key, at := range l.last {
		if now.Since(at) >= warningLogInterval {
			delete(l.last, key)
		}
	}
}
