package config

import (
	"strings"
	"testing"
)

// Phase 10 W2 (#2): a null monitor entry is a structural error, never a panic.
//
// `defaults:` is resolved before `monitors:` (§4.2, cli.md), so the defaults
// ordering pass runs on the raw `[]*rawMonitor` before resolveMonitors has had a
// chance to report the null entry. It must tolerate the same nil entry that
// resolveMonitors diagnoses: otherwise a reload crashes the daemon instead of
// keeping the last-known-good configuration.
func TestNullMonitorDoesNotPanicDuringDefaultsResolution(t *testing.T) {
	cases := []struct {
		name string
		src  string
		path string
	}{
		{
			// The reported repro: the ordering rule fires on an all-defaults
			// monitor, so the scan must reach the null entry.
			name: "null entry is the only monitor",
			src: `defaults:
  interval: 1s
  timeout: 2s
monitors:
  - null
`,
			path: "monitors[0]",
		},
		{
			// The scan reaches the null entry only after skipping a monitor
			// that overrides both inherited values.
			name: "null entry after an overriding monitor",
			src: `defaults:
  interval: 1s
  timeout: 2s
monitors:
  - id: api
    type: http
    url: https://example.com
    interval: 5s
    timeout: 1s
  - null
`,
			path: "monitors[1]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cfg *Config
			var diags Diagnostics
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("Load panicked on a null monitor entry: %v", r)
					}
				}()
				cfg, diags = loadString(t, tc.src)
			}()

			if cfg != nil {
				t.Error("Config must be nil when a structural error is present (§4.2)")
			}
			if !diags.HasErrors() {
				t.Fatalf("no structural errors, want %s at %s", ErrInvalidValue, tc.path)
			}
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if d.Path != tc.path {
				t.Errorf("path of %s = %q, want %q", ErrInvalidValue, d.Path, tc.path)
			}
			if want := tc.path + " must be a mapping"; !strings.Contains(d.Message, want) {
				t.Errorf("message of %s = %q, want it to contain %q", ErrInvalidValue, d.Message, want)
			}
		})
	}
}
