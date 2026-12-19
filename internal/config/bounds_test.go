package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Phase 2 value bounds are structural errors at load, each with a stable
// identifier (§3 of the action plan). The identifiers are the contract, so they
// are spelled out here rather than keyed off constants the implementation has
// not declared yet: a wrong identifier fails one test with a readable diff
// instead of breaking the package build for every other test.
const (
	testIDRisuConcurrencyOutOfRange         = "risu.concurrency_out_of_range"
	testIDMonitorIntervalOutOfRange         = "monitor.interval_out_of_range"
	testIDMonitorTimeoutOutOfRange          = "monitor.timeout_out_of_range"
	testIDMonitorTimeoutExceedsInterval     = "monitor.timeout_exceeds_interval"
	testIDNotificationMaxAttemptsOutOfRange = "notification.max_attempts_out_of_range"
	testIDMonitorICMPCountOutOfRange        = "monitor.icmp_count_out_of_range"
)

// monitorFields builds the smallest valid HTTP monitor around the extra
// monitor-level keys a case sets. They are already indented for the list item.
func monitorFields(fields string) string {
	return "monitors:\n  - id: api\n    type: http\n    url: https://example.com/healthz\n" + fields
}

// icmpWithCount builds an ICMP monitor whose count is the value under test.
func icmpWithCount(count string) string {
	return "monitors:\n  - id: ping\n    type: icmp\n    target: 10.0.0.1\n    count: " + count + "\n"
}

// TestValueBounds walks each bounded key at the boundary and one step outside
// it (§3 of the action plan). An out-of-range row must be a structural error
// with the key's identifier; an in-range row must load with no errors at all.
//
// The timeout case sets an interval large enough that a bounded timeout cannot
// also trip timeout_exceeds_interval, so each row tests one rule.
func TestValueBounds(t *testing.T) {
	tests := []struct {
		name   string
		src    string
		wantID string
	}{
		// risu.concurrency is 1–64.
		{
			name:   "risu.concurrency below minimum",
			src:    "risu:\n  concurrency: 0\n" + monitorFields(""),
			wantID: testIDRisuConcurrencyOutOfRange,
		},
		{
			name:   "risu.concurrency above maximum",
			src:    "risu:\n  concurrency: 65\n" + monitorFields(""),
			wantID: testIDRisuConcurrencyOutOfRange,
		},
		{name: "risu.concurrency minimum", src: "risu:\n  concurrency: 1\n" + monitorFields("")},
		{name: "risu.concurrency maximum", src: "risu:\n  concurrency: 64\n" + monitorFields("")},

		// monitor interval is 1s–24h. The 1s floor case lowers timeout so the
		// timeout/interval ordering rule is not what the row is testing.
		{
			name:   "monitor interval below minimum",
			src:    monitorFields("    interval: 500ms\n"),
			wantID: testIDMonitorIntervalOutOfRange,
		},
		{
			name:   "monitor interval above maximum",
			src:    monitorFields("    interval: 25h\n"),
			wantID: testIDMonitorIntervalOutOfRange,
		},
		{name: "monitor interval minimum", src: monitorFields("    interval: 1s\n    timeout: 1ms\n")},
		{name: "monitor interval maximum", src: monitorFields("    interval: 24h\n")},

		// monitor timeout is 1ms–1h. The interval is 24h so a 1h timeout is
		// inside the ordering rule and only the timeout bound is at issue.
		{
			name:   "monitor timeout above maximum",
			src:    monitorFields("    interval: 24h\n    timeout: 2h\n"),
			wantID: testIDMonitorTimeoutOutOfRange,
		},
		{name: "monitor timeout minimum", src: monitorFields("    timeout: 1ms\n")},
		{name: "monitor timeout maximum", src: monitorFields("    interval: 24h\n    timeout: 1h\n")},

		// timeout must not exceed interval (push monitors excepted by type).
		{
			name:   "monitor timeout exceeds interval",
			src:    monitorFields("    interval: 1m\n    timeout: 2m\n"),
			wantID: testIDMonitorTimeoutExceedsInterval,
		},
		{name: "monitor timeout below interval", src: monitorFields("    interval: 5m\n    timeout: 2m\n")},
		{name: "monitor timeout equals interval", src: monitorFields("    interval: 2m\n    timeout: 2m\n")},

		// notifications.max_attempts is 1–10.
		{
			name:   "notifications max_attempts below minimum",
			src:    monitorFields("") + "notifications:\n  max_attempts: 0\n",
			wantID: testIDNotificationMaxAttemptsOutOfRange,
		},
		{
			name:   "notifications max_attempts above maximum",
			src:    monitorFields("") + "notifications:\n  max_attempts: 11\n",
			wantID: testIDNotificationMaxAttemptsOutOfRange,
		},
		{name: "notifications max_attempts minimum", src: monitorFields("") + "notifications:\n  max_attempts: 1\n"},
		{name: "notifications max_attempts maximum", src: monitorFields("") + "notifications:\n  max_attempts: 10\n"},

		// A destination override carries the same bound.
		{
			name: "destination max_attempts below minimum",
			src: monitorFields("") + `notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://example.com/hook
      max_attempts: 0
`,
			wantID: testIDNotificationMaxAttemptsOutOfRange,
		},
		{
			name: "destination max_attempts above maximum",
			src: monitorFields("") + `notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://example.com/hook
      max_attempts: 11
`,
			wantID: testIDNotificationMaxAttemptsOutOfRange,
		},
		{
			name: "destination max_attempts minimum",
			src: monitorFields("") + `notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://example.com/hook
      max_attempts: 1
`,
		},
		{
			name: "destination max_attempts maximum",
			src: monitorFields("") + `notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://example.com/hook
      max_attempts: 10
`,
		},

		// icmp count is 1–20.
		{
			name:   "icmp count below minimum",
			src:    icmpWithCount("0"),
			wantID: testIDMonitorICMPCountOutOfRange,
		},
		{
			name:   "icmp count above maximum",
			src:    icmpWithCount("21"),
			wantID: testIDMonitorICMPCountOutOfRange,
		},
		{name: "icmp count minimum", src: icmpWithCount("1")},
		{name: "icmp count maximum", src: icmpWithCount("20")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)

			if tt.wantID == "" {
				if diags.HasErrors() {
					t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
				}
				if cfg == nil {
					t.Fatal("Config is nil with no errors")
				}
				return
			}

			if cfg != nil {
				t.Fatalf("Config must be nil when a value is out of range (§4.2); errors: %v", errorIDs(diags))
			}
			if !hasID(errorIDs(diags), tt.wantID) {
				t.Fatalf("error ids = %v, want one of them to be %s (%v)",
					errorIDs(diags), tt.wantID, messages(diags.Errors))
			}
			// The diagnostic must point at the offending key, not at the file.
			if d := findDiagnostic(t, diags.Errors, tt.wantID); strings.TrimSpace(d.Path) == "" {
				t.Errorf("diagnostic %s has an empty path", tt.wantID)
			}
		})
	}
}

// TestDefaultsValueBounds pins the same bounds at `defaults:` resolution: a
// defaults value is the effective value of every monitor that omits the key, so
// an out-of-range default is rejected at its own key, with the monitor-level
// identifier and a `defaults.*` path. Without this, a monitor that sets neither
// key would silently run with an out-of-range effective value.
func TestDefaultsValueBounds(t *testing.T) {
	tests := []struct {
		name   string
		src    string
		wantID string
	}{
		{
			name:   "defaults interval below minimum",
			src:    "defaults:\n  interval: 500ms\n" + monitorFields(""),
			wantID: testIDMonitorIntervalOutOfRange,
		},
		{
			name:   "defaults interval above maximum",
			src:    "defaults:\n  interval: 25h\n" + monitorFields(""),
			wantID: testIDMonitorIntervalOutOfRange,
		},
		{
			name:   "defaults timeout below minimum",
			src:    "defaults:\n  timeout: 500us\n" + monitorFields(""),
			wantID: testIDMonitorTimeoutOutOfRange,
		},
		{
			name:   "defaults timeout above maximum",
			src:    "defaults:\n  interval: 24h\n  timeout: 2h\n" + monitorFields(""),
			wantID: testIDMonitorTimeoutOutOfRange,
		},
		{
			name:   "defaults timeout exceeds interval",
			src:    "defaults:\n  interval: 1m\n  timeout: 2m\n" + monitorFields(""),
			wantID: testIDMonitorTimeoutExceedsInterval,
		},
		{name: "defaults interval minimum", src: "defaults:\n  interval: 1s\n  timeout: 1ms\n" + monitorFields("")},
		{name: "defaults interval maximum", src: "defaults:\n  interval: 24h\n  timeout: 1h\n" + monitorFields("")},
		{
			name: "defaults interval only may be below the default timeout when monitors override it",
			src:  "defaults:\n  interval: 5s\n" + monitorFields("    timeout: 1s\n"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)

			if tt.wantID == "" {
				if diags.HasErrors() {
					t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
				}
				if cfg == nil {
					t.Fatal("Config is nil with no errors")
				}
				return
			}

			if cfg != nil {
				t.Fatalf("Config must be nil when a defaults value is out of range (§4.2); errors: %v", errorIDs(diags))
			}
			d := findDiagnostic(t, diags.Errors, tt.wantID)
			if want := "defaults."; !strings.HasPrefix(d.Path, want) {
				t.Errorf("diagnostic path = %q, want a %s* path, not a monitor path", d.Path, want)
			}
			// One mistake, one diagnostic: a monitor that inherits both merged
			// values must not repeat the defaults error against a value the
			// operator never wrote.
			if got := errorIDs(diags); len(got) != 1 || got[0] != tt.wantID {
				t.Errorf("error ids = %v, want exactly [%s]", got, tt.wantID)
			}
		})
	}
}

// TestDefaultsBoundsAcrossMergedFiles covers the directory merge: a defaults
// value from an earlier file constrains a monitor declared later. The
// diagnostic must point at defaults.interval in the file that declared it, not
// at a phantom `monitors[0].interval` that the operator never wrote.
func TestDefaultsBoundsAcrossMergedFiles(t *testing.T) {
	dir := t.TempDir()
	defaultsPath := filepath.Join(dir, "00-defaults.yaml")
	if err := os.WriteFile(defaultsPath, []byte("defaults:\n  interval: 500ms\n  timeout: 100ms\n"), 0o600); err != nil {
		t.Fatalf("write defaults file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "10-monitors.yaml"), []byte(monitorFields("")), 0o600); err != nil {
		t.Fatalf("write monitors file: %v", err)
	}

	cfg, diags := Load(dir, Options{})
	if cfg != nil {
		t.Fatal("Config must be nil when a merged defaults value is out of range (§4.2)")
	}
	d := findDiagnostic(t, diags.Errors, ErrMonitorIntervalOutOfRange)
	if d.Path != "defaults.interval" {
		t.Errorf("path = %q, want defaults.interval", d.Path)
	}
	if d.File != defaultsPath {
		t.Errorf("file = %q, want %q (the declaring file)", d.File, defaultsPath)
	}
	for _, id := range errorIDs(diags) {
		if id != ErrMonitorIntervalOutOfRange {
			t.Errorf("unexpected extra error %s: %v", id, messages(diags.Errors))
		}
	}
}

// TestDefaultsIntervalOnlyOrderingReportedAtMonitor covers the merged origin of
// an ordering rule that the defaults block alone cannot decide: defaults.interval
// is set, defaults.timeout keeps its fallback, and a monitor sets neither key.
// The violation exists only in the merged result, so the diagnostic names the
// monitor's effective timeout rather than inventing a `defaults.timeout` the
// operator never wrote.
func TestDefaultsIntervalOnlyOrderingReportedAtMonitor(t *testing.T) {
	cfg, diags := loadString(t, "defaults:\n  interval: 5s\n"+monitorFields(""))

	if cfg != nil {
		t.Fatalf("Config must be nil when a merged timeout exceeds interval; errors: %v", errorIDs(diags))
	}
	d := findDiagnostic(t, diags.Errors, ErrMonitorTimeoutExceedsInterval)
	if d.Path != "monitors[0].timeout" {
		t.Errorf("path = %q, want monitors[0].timeout (the merged origin)", d.Path)
	}
	if got := errorIDs(diags); len(got) != 1 || got[0] != ErrMonitorTimeoutExceedsInterval {
		t.Errorf("error ids = %v, want exactly [%s]", got, ErrMonitorTimeoutExceedsInterval)
	}
}

// The defaults-level ordering rule is about the effective runtime of the
// monitors, so it is deferred until the monitors are known. These three cases
// pin the boundary: a push-only configuration never runs a check and is exempt;
// an active monitor that inherits both values runs with the invalid ordering and
// is rejected once, at defaults.timeout; an active monitor that overrides either
// value is checked on its own merged values instead.

func TestDefaultsOrderingPushOnlyIsAllowed(t *testing.T) {
	cfg, diags := loadString(t, `defaults:
  interval: 30s
  timeout: 2m
monitors:
  - id: heartbeat
    type: push
    push:
      token: push-token-heartbeat-0123456789ab
`)

	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
	}
	if cfg == nil {
		t.Fatal("Config is nil with no errors")
	}
}

func TestDefaultsOrderingActiveInheritorIsRejected(t *testing.T) {
	cfg, diags := loadString(t, "defaults:\n  interval: 30s\n  timeout: 2m\n"+monitorFields(""))

	if cfg != nil {
		t.Fatalf("Config must be nil when an active monitor inherits an invalid ordering; errors: %v", errorIDs(diags))
	}
	d := findDiagnostic(t, diags.Errors, ErrMonitorTimeoutExceedsInterval)
	if d.Path != "defaults.timeout" {
		t.Errorf("path = %q, want defaults.timeout (the declared origin)", d.Path)
	}
	// The inheriting monitor must not repeat the error at monitors[0].timeout.
	if got := errorIDs(diags); len(got) != 1 || got[0] != ErrMonitorTimeoutExceedsInterval {
		t.Errorf("error ids = %v, want exactly [%s]", got, ErrMonitorTimeoutExceedsInterval)
	}
}

func TestDefaultsOrderingActiveOverrideIsAllowed(t *testing.T) {
	cfg, diags := loadString(t, "defaults:\n  interval: 30s\n  timeout: 2m\n"+monitorFields("    timeout: 10s\n"))

	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
	}
	if cfg == nil {
		t.Fatal("Config is nil with no errors")
	}
	if got := errorIDs(diags); len(got) != 0 {
		t.Errorf("error ids = %v, want none: every active monitor overrides the defaults block", got)
	}
}
