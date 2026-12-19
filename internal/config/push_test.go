package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// TestPushExtractSemantics pins the no-tristate rule (§5.2): an absent list and
// an explicit empty list both record nothing, and ["*"] is the explicit
// capture-all spelling.
func TestPushExtractSemantics(t *testing.T) {
	cfg, diags := loadFixture(t, "valid/push_extract.yaml")
	if diags.HasErrors() {
		t.Fatalf("errors: %v", errorIDs(diags))
	}

	for _, id := range []string{"push-absent", "push-empty"} {
		m := cfg.MonitorByID[id]
		if m == nil || m.Push == nil {
			t.Fatalf("%s did not resolve a push block", id)
		}
		if m.Push.Extract != nil || len(m.Push.Extract) != 0 {
			t.Errorf("%s extract = %#v, want absent and empty both to record nothing", id, m.Push.Extract)
		}
	}

	all := cfg.MonitorByID["push-all"]
	if all == nil || all.Push == nil {
		t.Fatal("push-all did not resolve a push block")
	}
	if !slices.Equal(all.Push.Extract, []string{"*"}) {
		t.Errorf("push-all extract = %#v, want [*]", all.Push.Extract)
	}

	// Each monitor sets interval: 1h, so the push default max_age is 2h.
	const id = "push-all"
	if m := cfg.MonitorByID[id]; m.Interval != time.Hour || m.MaxAge != 2*time.Hour {
		t.Errorf("%s interval/max_age = %s/%s, want 1h/2h", id, m.Interval, m.MaxAge)
	}
}

// TestPushMaxAgeCascade pins the precedence (§5.4.4): an explicit max_age wins,
// then the global defaults block, and only then interval + 1h.
func TestPushMaxAgeCascade(t *testing.T) {
	cfg, diags := loadString(t, `
defaults:
  interval: 30s
  max_age: 3h

monitors:
  - id: explicit
    type: push
    interval: 1h
    max_age: 90m
    push:
      token: push-token-explicit-0123456789ab
  - id: global
    type: push
    interval: 1h
    push:
      token: push-token-global-0123456789abcd
`)
	if diags.HasErrors() {
		t.Fatalf("errors: %v", errorIDs(diags))
	}
	if got := cfg.MonitorByID["explicit"].MaxAge; got != 90*time.Minute {
		t.Errorf("explicit max_age = %s, want 90m", got)
	}
	if got := cfg.MonitorByID["global"].MaxAge; got != 3*time.Hour {
		t.Errorf("global max_age = %s, want the defaults value 3h", got)
	}
}

// TestPushIDCharsetOnlyAppliesToPush pins that the URL-safe id rule is a push
// rule (§5.2): existing monitor types keep unrestricted ids, and no regression
// is introduced for them.
func TestPushIDCharsetOnlyAppliesToPush(t *testing.T) {
	cfg, diags := loadString(t, `
monitors:
  - id: "metrics collector"
    type: http
    url: https://example.com/healthz
`)
	if diags.HasErrors() {
		t.Fatalf("http id was rejected: %v", errorIDs(diags))
	}
	if cfg.MonitorByID["metrics collector"] == nil {
		t.Fatal("http monitor with a space in its id did not resolve")
	}
}

// TestPushDotIDsAreRejected covers the one hole in the URL-safe class: "." and
// ".." match it but ServeMux canonicalises dot segments before routing, so no
// heartbeat could ever reach a monitor with that id. The diagnostic is the
// existing bad-id one.
func TestPushDotIDsAreRejected(t *testing.T) {
	for _, id := range []string{".", ".."} {
		t.Run(id, func(t *testing.T) {
			cfg, diags := loadString(t, `
monitors:
  - id: "`+id+`"
    type: push
    interval: 1h
    push:
      token: push-token-0123456789abcdef0123456789
`)
			if cfg != nil {
				t.Fatal("Config must be nil for an unusable push id")
			}
			if !diags.HasErrors() {
				t.Fatal("no diagnostic; want monitor.push_bad_id")
			}
			var found bool
			for _, d := range diags.Errors {
				if d.ID == ErrMonitorPushBadID {
					found = true
				}
			}
			if !found {
				t.Errorf("error ids = %v, want %s", errorIDs(diags), ErrMonitorPushBadID)
			}
		})
	}
}

// TestPushTokenLengthCountsCharacters pins that the minimum is a character
// count, not a byte count (§5.2): a 16-character multibyte token is 32 bytes
// but still too short, while 32 ASCII characters are accepted.
func TestPushTokenLengthCountsCharacters(t *testing.T) {
	pushConfig := func(token string) string {
		return `
monitors:
  - id: heartbeat
    type: push
    interval: 1h
    push:
      token: "` + token + `"
`
	}

	t.Run("32 ascii characters accepted", func(t *testing.T) {
		cfg, diags := loadString(t, pushConfig(strings.Repeat("a", MinPushTokenLength)))
		if diags.HasErrors() {
			t.Fatalf("errors: %v", errorIDs(diags))
		}
		if cfg.MonitorByID["heartbeat"] == nil {
			t.Fatal("push monitor did not resolve")
		}
	})

	t.Run("16 multibyte characters rejected", func(t *testing.T) {
		token := strings.Repeat("é", 16)
		if len(token) != MinPushTokenLength {
			t.Fatalf("fixture token is %d bytes, want %d", len(token), MinPushTokenLength)
		}
		if len(token) != 2*len([]rune(token)) {
			t.Fatalf("fixture token is not multibyte: %d bytes, %d runes", len(token), len([]rune(token)))
		}
		cfg, diags := loadString(t, pushConfig(token))
		if cfg != nil {
			t.Fatal("Config must be nil for a short push token")
		}
		if !hasID(errorIDs(diags), ErrMonitorPushShortToken) {
			t.Fatalf("error ids = %v, want %s", errorIDs(diags), ErrMonitorPushShortToken)
		}
	})
}

// TestPushRuntimeStaleWarningExempt pins that the "check may expire before it
// completes" warning is an active-probe premise (§5.4.4): a push monitor has no
// in-flight check, so its max_age is compared against interval alone. The same
// values on an http monitor still warn.
func TestPushRuntimeStaleWarningExempt(t *testing.T) {
	tests := []struct {
		name   string
		maxAge string
	}{
		{"max_age equals interval", "30s"},
		{"max_age above interval, below interval+timeout", "35s"},
	}
	for _, tt := range tests {
		t.Run("push "+tt.name, func(t *testing.T) {
			_, diags := loadString(t, `
monitors:
  - id: heartbeat
    type: push
    interval: 30s
    max_age: `+tt.maxAge+`
    push:
      token: push-token-0123456789abcdef0123456789
`)
			if diags.HasErrors() {
				t.Fatalf("errors: %v", errorIDs(diags))
			}
			if hasID(warningIDs(diags), WarnStaleMaxAgeBelowRuntime) {
				t.Errorf("warnings = %v, want no %s for a push monitor", warningIDs(diags), WarnStaleMaxAgeBelowRuntime)
			}
		})

		t.Run("http "+tt.name, func(t *testing.T) {
			_, diags := loadString(t, `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    interval: 30s
    timeout: 10s
    max_age: `+tt.maxAge+`
`)
			if !hasID(warningIDs(diags), WarnStaleMaxAgeBelowRuntime) {
				t.Errorf("warnings = %v, want %s for an active probe", warningIDs(diags), WarnStaleMaxAgeBelowRuntime)
			}
		})
	}
}

// TestPushMaxAgeZeroIsAnError pins the sentinel special case (§5.4.4): 0 means
// "staleness off" elsewhere but is forbidden for push, with its own message
// rather than the below-interval one.
func TestPushMaxAgeZeroIsAnError(t *testing.T) {
	cfg, diags := loadString(t, `
monitors:
  - id: heartbeat
    type: push
    interval: 30s
    max_age: 0
    push:
      token: push-token-0123456789abcdef0123456789
`)
	if cfg != nil {
		t.Fatal("Config must be nil for max_age: 0 on a push monitor")
	}
	if !hasID(errorIDs(diags), ErrMonitorPushMaxAgeZero) {
		t.Fatalf("error ids = %v, want %s", errorIDs(diags), ErrMonitorPushMaxAgeZero)
	}
	if hasID(errorIDs(diags), ErrMonitorPushMaxAgeBelowInterval) {
		t.Errorf("error ids = %v, want only the zero-specific diagnostic", errorIDs(diags))
	}
	d := findDiagnostic(t, diags.Errors, ErrMonitorPushMaxAgeZero)
	if !strings.Contains(d.Message, "max_age: 0 is not allowed") {
		t.Errorf("message %q does not name the max_age: 0 rule", d.Message)
	}
}

// TestPushIntervalWarning pins when the missing-cadence warning fires (§5.2): a
// monitor interval or a deliberate global `defaults.interval` is enough; only
// the complete absence of an interval warns.
func TestPushIntervalWarning(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want bool
	}{
		{
			name: "neither monitor nor defaults",
			src: `
monitors:
  - id: heartbeat
    type: push
    push:
      token: push-token-0123456789abcdef0123456789
`,
			want: true,
		},
		{
			name: "global defaults interval",
			src: `
defaults:
  interval: 2h
monitors:
  - id: heartbeat
    type: push
    push:
      token: push-token-0123456789abcdef0123456789
`,
			want: false,
		},
		{
			name: "monitor interval",
			src: `
monitors:
  - id: heartbeat
    type: push
    interval: 2h
    push:
      token: push-token-0123456789abcdef0123456789
`,
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, diags := loadString(t, tt.src)
			if diags.HasErrors() {
				t.Fatalf("errors: %v", errorIDs(diags))
			}
			if got := hasID(warningIDs(diags), WarnPushIntervalNotSet); got != tt.want {
				t.Errorf("warnings = %v, has %s = %v, want %v",
					warningIDs(diags), WarnPushIntervalNotSet, got, tt.want)
			}
		})
	}
}

// TestPushExtractInvalid pins the two malformed list shapes (§5.2): an empty
// key, and "*" combined with named keys.
func TestPushExtractInvalid(t *testing.T) {
	tests := []struct {
		name    string
		extract string
	}{
		{"empty key", `[""]`},
		{"star mixed with named keys", `["*", msg]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, `
monitors:
  - id: heartbeat
    type: push
    interval: 1h
    push:
      token: push-token-0123456789abcdef0123456789
      extract: `+tt.extract+`
`)
			if cfg != nil {
				t.Fatal("Config must be nil for an invalid push.extract")
			}
			if !hasID(errorIDs(diags), ErrMonitorPushExtractInvalid) {
				t.Fatalf("error ids = %v, want %s", errorIDs(diags), ErrMonitorPushExtractInvalid)
			}
		})
	}
}
