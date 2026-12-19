package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// networkingConfig builds a minimal valid configuration with the given
// `risu.networking` keys. The keys are already indented for the block.
func networkingConfig(keys string) string {
	return "risu:\n  networking:\n" + keys + `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`
}

// TestRisuNetworkingDefaults pins the documented inbound timeout defaults: an
// absent `networking:` block and an empty one both resolve to 30s read and 2m
// idle, so an existing configuration keeps working unchanged.
func TestRisuNetworkingDefaults(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{
			name: "omitted section",
			src: `
risu:
  name: edge-1
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`,
		},
		{name: "empty section", src: "risu:\n  networking: {}\n" + `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if cfg.Risu.Networking.ReadTimeout != DefaultReadTimeout {
				t.Errorf("Networking.ReadTimeout = %s, want DefaultReadTimeout (%s)",
					cfg.Risu.Networking.ReadTimeout, DefaultReadTimeout)
			}
			if cfg.Risu.Networking.IdleTimeout != DefaultIdleTimeout {
				t.Errorf("Networking.IdleTimeout = %s, want DefaultIdleTimeout (%s)",
					cfg.Risu.Networking.IdleTimeout, DefaultIdleTimeout)
			}
		})
	}

	// Pin the documented numbers, so a silent change to a constant is caught.
	if DefaultReadTimeout != 30*time.Second {
		t.Errorf("DefaultReadTimeout = %s, want the documented 30s", DefaultReadTimeout)
	}
	if DefaultIdleTimeout != 2*time.Minute {
		t.Errorf("DefaultIdleTimeout = %s, want the documented 2m", DefaultIdleTimeout)
	}
}

// TestRisuNetworkingExplicitValues checks that explicit values override the
// defaults per key, including when only one of the two keys is set.
func TestRisuNetworkingExplicitValues(t *testing.T) {
	tests := []struct {
		name string
		keys string
		want Networking
	}{
		{
			name: "both set",
			keys: "    read_timeout: 45s\n    idle_timeout: 90s\n",
			want: Networking{ReadTimeout: 45 * time.Second, IdleTimeout: 90 * time.Second},
		},
		{
			name: "only read set",
			keys: "    read_timeout: 45s\n",
			want: Networking{ReadTimeout: 45 * time.Second, IdleTimeout: DefaultIdleTimeout},
		},
		{
			name: "only idle set",
			keys: "    idle_timeout: 90s\n",
			want: Networking{ReadTimeout: DefaultReadTimeout, IdleTimeout: 90 * time.Second},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, networkingConfig(tt.keys))
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if cfg.Risu.Networking != tt.want {
				t.Errorf("Networking = %+v, want %+v", cfg.Risu.Networking, tt.want)
			}
		})
	}
}

// TestRisuNetworkingBoundsAccepted pins the inclusive bounds: read_timeout is
// 10s–10m because the lower edge is the daemon's fixed ReadHeaderTimeout, and
// idle_timeout is 5s–1h.
func TestRisuNetworkingBoundsAccepted(t *testing.T) {
	tests := []struct {
		name string
		keys string
		want Networking
	}{
		{
			name: "read minimum",
			keys: "    read_timeout: 10s\n",
			want: Networking{ReadTimeout: 10 * time.Second, IdleTimeout: DefaultIdleTimeout},
		},
		{
			name: "read maximum",
			keys: "    read_timeout: 10m\n",
			want: Networking{ReadTimeout: 10 * time.Minute, IdleTimeout: DefaultIdleTimeout},
		},
		{
			name: "idle minimum",
			keys: "    idle_timeout: 5s\n",
			want: Networking{ReadTimeout: DefaultReadTimeout, IdleTimeout: 5 * time.Second},
		},
		{
			name: "idle maximum",
			keys: "    idle_timeout: 1h\n",
			want: Networking{ReadTimeout: DefaultReadTimeout, IdleTimeout: time.Hour},
		},
		{
			name: "both at their bounds",
			keys: "    read_timeout: 10m\n    idle_timeout: 1h\n",
			want: Networking{ReadTimeout: 10 * time.Minute, IdleTimeout: time.Hour},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, networkingConfig(tt.keys))
			if diags.HasErrors() {
				t.Fatalf("a boundary value must be accepted: %v", errorIDs(diags))
			}
			if cfg.Risu.Networking != tt.want {
				t.Errorf("Networking = %+v, want %+v", cfg.Risu.Networking, tt.want)
			}
		})
	}
}

// TestRisuNetworkingRejectsOutOfRange keeps the bounds structural: a value one
// step outside either range is rejected with the key's own stable identifier and
// path, and the read_timeout message explains that the floor is the fixed
// header budget.
func TestRisuNetworkingRejectsOutOfRange(t *testing.T) {
	tests := []struct {
		name     string
		keys     string
		wantID   string
		wantPath string
		wantMsg  []string
	}{
		{
			name:     "read below the header budget",
			keys:     "    read_timeout: 9s\n",
			wantID:   ErrRisuReadTimeoutOutOfRange,
			wantPath: "risu.networking.read_timeout",
			wantMsg:  []string{"must be between 10s and 10m0s", "ReadHeaderTimeout", "got 9s"},
		},
		{
			name:     "read above maximum",
			keys:     "    read_timeout: 10m1ns\n",
			wantID:   ErrRisuReadTimeoutOutOfRange,
			wantPath: "risu.networking.read_timeout",
			wantMsg:  []string{"must be between 10s and 10m0s", "got 10m0.000000001s"},
		},
		{
			name:     "idle below minimum",
			keys:     "    idle_timeout: 4s\n",
			wantID:   ErrRisuIdleTimeoutOutOfRange,
			wantPath: "risu.networking.idle_timeout",
			wantMsg:  []string{"must be between 5s and 1h0m0s", "got 4s"},
		},
		{
			name:     "idle above maximum",
			keys:     "    idle_timeout: 1h1ns\n",
			wantID:   ErrRisuIdleTimeoutOutOfRange,
			wantPath: "risu.networking.idle_timeout",
			wantMsg:  []string{"must be between 5s and 1h0m0s", "got 1h0m0.000000001s"},
		},
		{
			name:     "read zero",
			keys:     "    read_timeout: 0\n",
			wantID:   ErrRisuReadTimeoutOutOfRange,
			wantPath: "risu.networking.read_timeout",
			wantMsg:  []string{"must be between 10s and 10m0s", "got 0s"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, networkingConfig(tt.keys))
			if cfg != nil {
				t.Fatalf("Load returned a Config for an out-of-range networking timeout")
			}
			if got := errorIDs(diags); !hasID(got, tt.wantID) {
				t.Fatalf("errors = %v, want %s", got, tt.wantID)
			}
			d := findDiagnostic(t, diags.Errors, tt.wantID)
			if d.Path != tt.wantPath {
				t.Errorf("Path = %q, want %q", d.Path, tt.wantPath)
			}
			for _, want := range tt.wantMsg {
				if !strings.Contains(d.Message, want) {
					t.Errorf("message %q should contain %q", d.Message, want)
				}
			}
		})
	}
}

// TestRisuNetworkingRejectsMalformedValues keeps the loader's fixed
// config.invalid_value reason for a value that is not a duration at all: only a
// well-formed but out-of-range value earns the key's own identifier.
func TestRisuNetworkingRejectsMalformedValues(t *testing.T) {
	tests := []struct {
		name     string
		keys     string
		wantPath string
		wantMsg  string
	}{
		{
			name:     "read not a duration",
			keys:     "    read_timeout: many\n",
			wantPath: "risu.networking.read_timeout",
			wantMsg:  `must be a duration such as 30s, got "many"`,
		},
		{
			name:     "idle not a duration",
			keys:     "    idle_timeout: soon\n",
			wantPath: "risu.networking.idle_timeout",
			wantMsg:  `must be a duration such as 30s, got "soon"`,
		},
		{
			name:     "read is a mapping",
			keys:     "    read_timeout:\n      seconds: 30\n",
			wantPath: "risu.networking.read_timeout",
			wantMsg:  "must be a duration such as 30s, got a mapping",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, networkingConfig(tt.keys))
			if cfg != nil {
				t.Fatalf("Load returned a Config for a malformed networking timeout")
			}
			if got := errorIDs(diags); !hasID(got, ErrInvalidValue) {
				t.Fatalf("errors = %v, want %s", got, ErrInvalidValue)
			}
			if got := errorIDs(diags); hasID(got, ErrRisuReadTimeoutOutOfRange) || hasID(got, ErrRisuIdleTimeoutOutOfRange) {
				t.Errorf("errors = %v, want the fixed config.invalid_value reason, not the range identifier", got)
			}
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if d.Path != tt.wantPath {
				t.Errorf("Path = %q, want %q", d.Path, tt.wantPath)
			}
			if !strings.Contains(d.Message, tt.wantMsg) {
				t.Errorf("message %q should contain %q", d.Message, tt.wantMsg)
			}
		})
	}
}

// TestRisuNetworkingUnknownKeyStaysStrict: the new block is still decoded
// strictly, so a misspelled timeout is an unknown field rather than silently
// ignored.
func TestRisuNetworkingUnknownKeyStaysStrict(t *testing.T) {
	_, diags := loadString(t, networkingConfig("    readtimeout: 30s\n"))
	if got := errorIDs(diags); !hasID(got, ErrUnknownField) {
		t.Fatalf("errors = %v, want %s for an unknown networking key", got, ErrUnknownField)
	}
}

// TestNetworkingBoundsStable pins the two new stable identifiers and the
// documented bounds: tooling keys on the identifiers, so their spelling is part
// of the contract.
func TestNetworkingBoundsStable(t *testing.T) {
	for want, got := range map[string]string{
		"risu.read_timeout_out_of_range": ErrRisuReadTimeoutOutOfRange,
		"risu.idle_timeout_out_of_range": ErrRisuIdleTimeoutOutOfRange,
	} {
		if got != want {
			t.Errorf("identifier = %q, want %q", got, want)
		}
	}
	if fmt.Sprint(MinReadTimeout) != "10s" || fmt.Sprint(MaxReadTimeout) != "10m0s" ||
		fmt.Sprint(MinIdleTimeout) != "5s" || fmt.Sprint(MaxIdleTimeout) != "1h0m0s" {
		t.Errorf("bounds = %s–%s read, %s–%s idle; want 10s–10m and 5s–1h",
			MinReadTimeout, MaxReadTimeout, MinIdleTimeout, MaxIdleTimeout)
	}
	if ReadHeaderTimeout != MinReadTimeout {
		t.Errorf("ReadHeaderTimeout = %s, want it to equal MinReadTimeout (%s): the read floor is the header budget",
			ReadHeaderTimeout, MinReadTimeout)
	}
}
