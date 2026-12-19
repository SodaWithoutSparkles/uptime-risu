package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// retentionBase is a minimal valid configuration: retention tests care about the
// `retention:` block, not about the resources it sits beside.
const retentionBase = `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`

// TestRetentionDefaults pins the D-RET defaults: an absent section resolves to
// the documented numbers rather than leaving a zero policy behind.
func TestRetentionDefaults(t *testing.T) {
	cfg, diags := loadString(t, retentionBase)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}

	want := Retention{
		Results:         7 * 24 * time.Hour,
		Intervals:       7 * 24 * time.Hour,
		Rollups:         90 * 24 * time.Hour,
		Transitions:     0,
		Incidents:       0,
		Silences:        30 * 24 * time.Hour,
		CleanupInterval: time.Hour,
		RollupBucket:    time.Hour,
	}
	if cfg.Retention != want {
		t.Errorf("Retention = %+v, want %+v", cfg.Retention, want)
	}
	// Pin the numbers themselves so a silent constant change is caught.
	if cfg.Retention.Results != 168*time.Hour ||
		cfg.Retention.Intervals != 168*time.Hour ||
		cfg.Retention.Rollups != 2160*time.Hour ||
		cfg.Retention.Silences != 720*time.Hour {
		t.Errorf("defaults = %+v, want 168h/168h/2160h/720h (D-RET)", cfg.Retention)
	}
	if cfg.Retention.CleanupInterval != time.Hour || cfg.Retention.RollupBucket != time.Hour {
		t.Errorf("maintenance defaults = %s/%s, want 1h/1h (D-RET, D-RUP)",
			cfg.Retention.CleanupInterval, cfg.Retention.RollupBucket)
	}
}

// TestRetentionExplicitValues checks every key overrides its default.
func TestRetentionExplicitValues(t *testing.T) {
	cfg, diags := loadString(t, `
retention:
  results: 24h
  intervals: 48h
  rollups: 720h
  transitions: 360h
  incidents: 180h
  silences: 240h
  cleanup_interval: 15m
  rollup_bucket: 5m
`+retentionBase)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}

	want := Retention{
		Results:         24 * time.Hour,
		Intervals:       48 * time.Hour,
		Rollups:         720 * time.Hour,
		Transitions:     360 * time.Hour,
		Incidents:       180 * time.Hour,
		Silences:        240 * time.Hour,
		CleanupInterval: 15 * time.Minute,
		RollupBucket:    5 * time.Minute,
	}
	if cfg.Retention != want {
		t.Errorf("Retention = %+v, want %+v", cfg.Retention, want)
	}
}

// TestRetentionPartialSectionKeepsDefaults checks that one key does not reset
// the rest: an omitted key keeps its default rather than becoming zero.
func TestRetentionPartialSectionKeepsDefaults(t *testing.T) {
	cfg, diags := loadString(t, `
retention:
  results: 1h
`+retentionBase)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}

	if cfg.Retention.Results != time.Hour {
		t.Errorf("Results = %s, want the explicit 1h", cfg.Retention.Results)
	}
	if cfg.Retention.Intervals != DefaultIntervalsRetention ||
		cfg.Retention.Rollups != DefaultRollupsRetention ||
		cfg.Retention.Silences != DefaultSilencesRetention ||
		cfg.Retention.CleanupInterval != DefaultCleanupInterval ||
		cfg.Retention.RollupBucket != DefaultRollupBucket {
		t.Errorf("Retention = %+v, want the omitted keys at their defaults", cfg.Retention)
	}
}

// TestRetentionZeroMeansKeepForever pins §8.2: an explicit 0 on any of the six
// periods is valid and survives resolution as 0.
func TestRetentionZeroMeansKeepForever(t *testing.T) {
	cfg, diags := loadString(t, `
retention:
  results: 0
  intervals: 0
  rollups: 0
  transitions: 0
  incidents: 0
  silences: 0
`+retentionBase)
	if diags.HasErrors() {
		t.Fatalf("explicit 0 must be accepted as keep-forever: %v", errorIDs(diags))
	}

	if cfg.Retention.Results != 0 || cfg.Retention.Intervals != 0 || cfg.Retention.Rollups != 0 ||
		cfg.Retention.Transitions != 0 || cfg.Retention.Incidents != 0 || cfg.Retention.Silences != 0 {
		t.Errorf("Retention = %+v, want every period 0", cfg.Retention)
	}
	if cfg.Retention.CleanupInterval != DefaultCleanupInterval || cfg.Retention.RollupBucket != DefaultRollupBucket {
		t.Errorf("Retention = %+v, want the maintenance defaults untouched", cfg.Retention)
	}
}

// TestRetentionRejectsNegativePeriods: a negative period is malformed, not
// "keep forever".
func TestRetentionRejectsNegativePeriods(t *testing.T) {
	keys := []string{"results", "intervals", "rollups", "transitions", "incidents", "silences"}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			cfg, diags := loadString(t, fmt.Sprintf(`
retention:
  %s: -1h
`, key)+retentionBase)

			if cfg != nil {
				t.Fatalf("Config must be nil for retention.%s = -1h (§4.2)", key)
			}
			if got := errorIDs(diags); !hasID(got, ErrInvalidValue) {
				t.Fatalf("errors = %v, want %s", got, ErrInvalidValue)
			}
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if wantPath := "retention." + key; d.Path != wantPath {
				t.Errorf("Path = %q, want %q", d.Path, wantPath)
			}
			if !strings.Contains(d.Message, "must not be negative") {
				t.Errorf("message %q should say the value must not be negative", d.Message)
			}
		})
	}
}

// TestRetentionRejectsBadMaintenanceValues covers the two keys that must be
// positive, and the minute-alignment rule for the rollup bucket.
func TestRetentionRejectsBadMaintenanceValues(t *testing.T) {
	tests := []struct {
		key     string
		value   string
		wantMsg string
	}{
		{key: "cleanup_interval", value: "0", wantMsg: "must be greater than zero"},
		{key: "cleanup_interval", value: "-1h", wantMsg: "must be greater than zero"},
		{key: "rollup_bucket", value: "0", wantMsg: "must be greater than zero"},
		{key: "rollup_bucket", value: "-5m", wantMsg: "must be greater than zero"},
		{key: "rollup_bucket", value: "90s", wantMsg: "whole number of minutes"},
	}

	for _, tt := range tests {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			cfg, diags := loadString(t, fmt.Sprintf(`
retention:
  %s: %s
`, tt.key, tt.value)+retentionBase)

			if cfg != nil {
				t.Fatalf("Config must be nil for retention.%s = %s (§4.2)", tt.key, tt.value)
			}
			if got := errorIDs(diags); !hasID(got, ErrInvalidValue) {
				t.Fatalf("errors = %v, want %s", got, ErrInvalidValue)
			}
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if wantPath := "retention." + tt.key; d.Path != wantPath {
				t.Errorf("Path = %q, want %q", d.Path, wantPath)
			}
			if !strings.Contains(d.Message, tt.wantMsg) {
				t.Errorf("message %q should contain %q", d.Message, tt.wantMsg)
			}
		})
	}
}

// TestRetentionAcceptsMinuteAlignedBucket checks the positive half of the
// alignment rule (90s is one and a half minutes, so it is legal).
func TestRetentionAcceptsMinuteAlignedBucket(t *testing.T) {
	cfg, diags := loadString(t, `
retention:
  rollup_bucket: 2m
`+retentionBase)
	if diags.HasErrors() {
		t.Fatalf("a whole number of minutes must be accepted: %v", errorIDs(diags))
	}
	if cfg.Retention.RollupBucket != 2*time.Minute {
		t.Errorf("RollupBucket = %s, want 2m", cfg.Retention.RollupBucket)
	}
}

// TestRetentionBucketMayExceedRollups pins the explicit allowance: a bucket
// wider than the rollup window is legal and simply yields no buckets.
func TestRetentionBucketMayExceedRollups(t *testing.T) {
	cfg, diags := loadString(t, `
retention:
  rollups: 1h
  rollup_bucket: 2h
`+retentionBase)
	if diags.HasErrors() {
		t.Fatalf("rollup_bucket > rollups must be accepted: %v", errorIDs(diags))
	}
	if cfg.Retention.Rollups != time.Hour || cfg.Retention.RollupBucket != 2*time.Hour {
		t.Errorf("Retention = %+v, want rollups 1h and bucket 2h", cfg.Retention)
	}
}

// TestRetentionExcludedFromFingerprint pins the documented exclusion: retention
// controls how long rows are kept, not what the engine evaluates or records, so
// changing it must not bump config_generation.
func TestRetentionExcludedFromFingerprint(t *testing.T) {
	base := loadFingerprintConfig(t, fingerprintBase).Fingerprint()

	variant := fingerprintBase + `
retention:
  results: 1h
  rollups: 24h
  transitions: 720h
  incidents: 1h
  silences: 24h
  cleanup_interval: 5m
  rollup_bucket: 10m
`
	cfg := loadFingerprintConfig(t, variant)
	if cfg.Retention == (Retention{
		Results:         DefaultResultsRetention,
		Intervals:       DefaultIntervalsRetention,
		Rollups:         DefaultRollupsRetention,
		Transitions:     DefaultTransitionsRetention,
		Incidents:       DefaultIncidentsRetention,
		Silences:        DefaultSilencesRetention,
		CleanupInterval: DefaultCleanupInterval,
		RollupBucket:    DefaultRollupBucket,
	}) {
		t.Fatal("retention block did not resolve; test would be vacuous")
	}
	if got := cfg.Fingerprint(); got != base {
		t.Errorf("fingerprint = %s, want %s: retention must not be part of it", got, base)
	}

	// Mutating the resolved policy directly must not change the digest either.
	cfg.Retention.Results = 0
	cfg.Retention.Transitions = 0
	cfg.Retention.Silences = 0
	cfg.Retention.RollupBucket = 2 * time.Hour
	if got := cfg.Fingerprint(); got != base {
		t.Errorf("fingerprint = %s, want %s: Retention must stay excluded", got, base)
	}
}
