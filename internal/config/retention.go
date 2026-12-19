package config

import (
	"time"

	"gopkg.in/yaml.v3"
)

// Defaults for the `retention:` block (§8.1, D-RET, D-RUP). They are exported so
// the maintenance goroutine and the tests can agree on the numbers without
// restating them.
const (
	// DefaultResultsRetention keeps high-resolution check results for 7 days.
	DefaultResultsRetention = 7 * 24 * time.Hour
	// DefaultIntervalsRetention keeps the derived interval cache for 7 days,
	// pruned on the same schedule as results (§8.1).
	DefaultIntervalsRetention = 7 * 24 * time.Hour
	// DefaultRollupsRetention keeps the warm hourly tier for 90 days (§8.2).
	DefaultRollupsRetention = 90 * 24 * time.Hour
	// DefaultTransitionsRetention and DefaultIncidentsRetention are zero:
	// transitions and incidents are kept indefinitely unless the operator sets
	// a non-zero retention (§8.2, D-RET).
	DefaultTransitionsRetention = 0
	DefaultIncidentsRetention   = 0
	// DefaultSilencesRetention keeps expired silences for 30 days: a silence
	// that has ended is history, but recent history is still useful when
	// investigating why an alert was suppressed (§8.2).
	DefaultSilencesRetention = 30 * 24 * time.Hour
	// DefaultCleanupInterval runs cleanup once an hour (§8.4).
	DefaultCleanupInterval = time.Hour
	// DefaultRollupBucket writes one rollup row per hour (D-RUP).
	DefaultRollupBucket = time.Hour
)

// Retention is the resolved `retention:` block (§8.1–§8.4, D-RET, D-RUP).
//
// Every field is a duration. A zero period means "keep forever", which is the
// default for transitions and incidents; it is a deliberate setting, not an
// omitted one. Silences default to 30 days because an expired silence is only
// useful as recent history. CleanupInterval and RollupBucket must be positive and are
// validated here. RollupBucket may exceed Rollups: that is legal and simply
// produces no rollup bucket inside the retained window.
type Retention struct {
	// Results is the retention of high-resolution check results.
	Results time.Duration
	// Intervals is the retention of the derived interval cache. Open intervals
	// are never deleted regardless of this value (§8.1).
	Intervals time.Duration
	// Rollups is the retention of the warm rollup tier (D-RUP).
	Rollups time.Duration
	// Transitions and Incidents are zero by default: kept indefinitely.
	Transitions time.Duration
	Incidents   time.Duration
	// Silences is the retention of expired silences: deleted 30 days after
	// they expire by default.
	Silences time.Duration
	// CleanupInterval is how often the chunked cleanup pass runs (§8.4).
	CleanupInterval time.Duration
	// RollupBucket is the width of one warm rollup bucket (D-RUP).
	RollupBucket time.Duration
}

// rawRetention is the YAML shape of `retention:` before resolution and merging.
// Durations are yaml.Node values for the same reason every other duration in
// this package is: this package, not the decoder, decides what a bad value
// means and reports it with a configuration path.
type rawRetention struct {
	Results         yaml.Node `yaml:"results"`
	Intervals       yaml.Node `yaml:"intervals"`
	Rollups         yaml.Node `yaml:"rollups"`
	Transitions     yaml.Node `yaml:"transitions"`
	Incidents       yaml.Node `yaml:"incidents"`
	Silences        yaml.Node `yaml:"silences"`
	CleanupInterval yaml.Node `yaml:"cleanup_interval"`
	RollupBucket    yaml.Node `yaml:"rollup_bucket"`

	src  *yaml.Node
	file string
}

// mergeRetention applies "later file overrides scalar, per key" (§2.3) to
// `retention:`, so one file can override the cleanup interval without
// restating every retention period. Each overridden value node is re-registered
// with its own file: the yaml.Node is copied by value, so the merged field is
// not the node in the later file's document tree.
func mergeRetention(l *loader, dst, src *rawRetention) {
	if present(&src.Results) {
		dst.Results = src.Results
		l.noteSource(&dst.Results, src.file)
	}
	if present(&src.Intervals) {
		dst.Intervals = src.Intervals
		l.noteSource(&dst.Intervals, src.file)
	}
	if present(&src.Rollups) {
		dst.Rollups = src.Rollups
		l.noteSource(&dst.Rollups, src.file)
	}
	if present(&src.Transitions) {
		dst.Transitions = src.Transitions
		l.noteSource(&dst.Transitions, src.file)
	}
	if present(&src.Incidents) {
		dst.Incidents = src.Incidents
		l.noteSource(&dst.Incidents, src.file)
	}
	if present(&src.Silences) {
		dst.Silences = src.Silences
		l.noteSource(&dst.Silences, src.file)
	}
	if present(&src.CleanupInterval) {
		dst.CleanupInterval = src.CleanupInterval
		l.noteSource(&dst.CleanupInterval, src.file)
	}
	if present(&src.RollupBucket) {
		dst.RollupBucket = src.RollupBucket
		l.noteSource(&dst.RollupBucket, src.file)
	}
}

// resolveRetention resolves `retention:` (§8.1, D-RET). It always returns the
// documented defaults for keys the configuration omits, including an absent
// section: the daemon always has a retention policy.
func (l *loader) resolveRetention() Retention {
	r := Retention{
		Results:         DefaultResultsRetention,
		Intervals:       DefaultIntervalsRetention,
		Rollups:         DefaultRollupsRetention,
		Transitions:     DefaultTransitionsRetention,
		Incidents:       DefaultIncidentsRetention,
		Silences:        DefaultSilencesRetention,
		CleanupInterval: DefaultCleanupInterval,
		RollupBucket:    DefaultRollupBucket,
	}
	raw := l.raw.Retention
	if raw == nil {
		return r
	}

	// Zero is a legal period: it means keep forever (§8.2). Only negative
	// values are rejected.
	if present(&raw.Results) {
		if v, ok := l.nonNegativeDuration(&raw.Results, refIn(&raw.Results, "retention.results", "", raw.file), "results"); ok {
			r.Results = v
		}
	}
	if present(&raw.Intervals) {
		if v, ok := l.nonNegativeDuration(&raw.Intervals, refIn(&raw.Intervals, "retention.intervals", "", raw.file), "intervals"); ok {
			r.Intervals = v
		}
	}
	if present(&raw.Rollups) {
		if v, ok := l.nonNegativeDuration(&raw.Rollups, refIn(&raw.Rollups, "retention.rollups", "", raw.file), "rollups"); ok {
			r.Rollups = v
		}
	}
	if present(&raw.Transitions) {
		if v, ok := l.nonNegativeDuration(&raw.Transitions, refIn(&raw.Transitions, "retention.transitions", "", raw.file), "transitions"); ok {
			r.Transitions = v
		}
	}
	if present(&raw.Incidents) {
		if v, ok := l.nonNegativeDuration(&raw.Incidents, refIn(&raw.Incidents, "retention.incidents", "", raw.file), "incidents"); ok {
			r.Incidents = v
		}
	}
	if present(&raw.Silences) {
		if v, ok := l.nonNegativeDuration(&raw.Silences, refIn(&raw.Silences, "retention.silences", "", raw.file), "silences"); ok {
			r.Silences = v
		}
	}

	// Cleanup runs on its own schedule, so an explicit non-positive value
	// would disable a mechanism the spec requires (§8.4).
	if present(&raw.CleanupInterval) {
		if v, ok := l.positiveDuration(&raw.CleanupInterval, refIn(&raw.CleanupInterval, "retention.cleanup_interval", "", raw.file), "cleanup_interval"); ok {
			r.CleanupInterval = v
		}
	}

	// A bucket of zero or less has no meaning, and a bucket that is not a
	// whole number of minutes does not align with the minute-based rollup
	// columns (D-RUP).
	if present(&raw.RollupBucket) {
		ref := refIn(&raw.RollupBucket, "retention.rollup_bucket", "", raw.file)
		if v, ok := l.positiveDuration(&raw.RollupBucket, ref, "rollup_bucket"); ok {
			if v%time.Minute != 0 {
				l.errAt(ErrInvalidValue, ref, "rollup_bucket must be a whole number of minutes, got %s", v)
			} else {
				r.RollupBucket = v
			}
		}
	}

	// rollup_bucket > rollups is deliberately allowed: every bucket in the
	// retained window is simply incomplete, so there is nothing to roll up.
	return r
}
