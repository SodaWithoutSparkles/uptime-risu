package clock

// Clock-step detection (§5.4.4). The daemon's age decisions already use the
// monotonic axis, so a wall-clock step can never move a monitor's state
// (invariant 9). There is still value in reporting the step: an operator who
// sees timestamps jump should not have to guess whether the probe noticed. The
// detector below measures the divergence between the two axes without claiming
// a cause and without touching any state.

import "time"

const (
	// StepThreshold is the material divergence that counts as a clock step:
	// |Δwall − Δmono| >= 2s. Ordinary oscillator drift and NTP slew stay well
	// below it, while a manual change, a suspend/resume or an NTP correction
	// large enough to matter to an operator does not.
	StepThreshold = 2 * time.Second

	// StepReportInterval is the diagnostic rate limit: at most one report per
	// five minutes. The window is measured on the monotonic axis, so the step
	// being reported cannot extend its own suppression.
	StepReportInterval = 5 * time.Minute
)

// Step is one measured clock discontinuity. Delta is wall-clock movement minus
// monotonic movement: positive is a forward step, negative a backward one. It
// is the measurement, not an explanation.
type Step struct {
	Delta time.Duration
}

// Forward reports whether the wall clock moved ahead of the monotonic clock.
func (s Step) Forward() bool { return s.Delta > 0 }

// StepDetector measures divergence between samples of the wall clock and the
// monotonic elapsed time. It is not safe for concurrent use: the daemon samples
// it from the single staleness-pass goroutine.
//
// Every sample re-baselines. The comparison is therefore per interval, and a
// reported offset is measured once rather than re-reported on every following
// tick (which the rate limit would hide anyway).
type StepDetector struct {
	have bool
	// wall and mono are the previous sample, the baseline for the next one.
	wall time.Time
	mono time.Duration
	// reported and lastReport implement the monotonic rate limit.
	reported   bool
	lastReport time.Duration
}

// NewStepDetector returns an empty detector. The first Sample only establishes a
// baseline and never reports.
func NewStepDetector() *StepDetector { return &StepDetector{} }

// Sample feeds one (wall, monotonic) pair and reports a material divergence.
//
// The divergence is Δwall − Δmono, where each delta is measured against the
// previous sample. It is reported when |divergence| >= StepThreshold, at most
// once per StepReportInterval. A nil detector is valid and reports nothing, so
// the engine can treat it as an optional diagnostic.
//
// Both inputs must be readings from the same clock: wall is the wall clock in
// UTC and mono is elapsed monotonic time from that clock's origin (the daemon
// passes Clock.Monotonic().Since(Mono{})).
func (d *StepDetector) Sample(wall time.Time, mono time.Duration) (Step, bool) {
	if d == nil {
		return Step{}, false
	}
	if !d.have {
		d.have = true
		d.wall, d.mono = wall, mono
		return Step{}, false
	}

	divergence := wall.Sub(d.wall) - (mono - d.mono)
	// Re-baseline unconditionally: see the type comment.
	d.wall, d.mono = wall, mono

	abs := divergence
	if abs < 0 {
		abs = -abs
	}
	if abs < StepThreshold {
		return Step{}, false
	}

	if d.reported && mono-d.lastReport < StepReportInterval {
		return Step{}, false
	}
	d.reported = true
	d.lastReport = mono
	return Step{Delta: divergence}, true
}
