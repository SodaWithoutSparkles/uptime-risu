package config

// Independent Phase 4 configuration verification (§9.1–§9.3, §4.3): defaults,
// structural rejections, the environmental script warning, and counts.routes.

import (
	"errors"
	"testing"
)

const pvConfigBase = `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
groups:
  - id: edge
    policy: all
    members: [api]
`

// 10a. With no notifications section, every documented default is present and
// the block is non-nil.
func TestPVNotificationsDefaultsWhenAbsent(t *testing.T) {
	cfg, diags := loadString(t, pvConfigBase)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if cfg == nil || cfg.Notifications == nil {
		t.Fatal("Config.Notifications must be non-nil after a successful load")
	}
	n := cfg.Notifications
	if n.CoalesceWindow != DefaultCoalesceWindow {
		t.Errorf("CoalesceWindow = %s, want %s", n.CoalesceWindow, DefaultCoalesceWindow)
	}
	if n.RateLimit != DefaultRateLimit {
		t.Errorf("RateLimit = %d, want %d", n.RateLimit, DefaultRateLimit)
	}
	if n.RateLimitWindow != DefaultRateLimitWindow {
		t.Errorf("RateLimitWindow = %s, want %s", n.RateLimitWindow, DefaultRateLimitWindow)
	}
	if n.MaxAttempts != DefaultNotificationAttempts {
		t.Errorf("MaxAttempts = %d, want %d", n.MaxAttempts, DefaultNotificationAttempts)
	}
	if n.RetryDelay != DefaultNotificationRetryDelay {
		t.Errorf("RetryDelay = %s, want %s", n.RetryDelay, DefaultNotificationRetryDelay)
	}
	if len(n.Destinations) != 0 {
		t.Errorf("Destinations = %d, want 0", len(n.Destinations))
	}
	want := IncidentRules{Monitors: true, Groups: true, Degraded: false, Unknown: true}
	if n.Incidents != want {
		t.Errorf("Incidents = %+v, want %+v", n.Incidents, want)
	}
	if diags.Counts.Routes != 0 || cfg.Counts().Routes != 0 {
		t.Errorf("routes = %d/%d, want 0/0", diags.Counts.Routes, cfg.Counts().Routes)
	}
}

// 10b. Structural rejections: duplicate id, unknown type, unknown resource,
// unknown event.
func TestPVNotificationRejections(t *testing.T) {
	cases := []struct {
		name   string
		block  string
		wantID string
	}{
		{
			name: "duplicate id",
			block: `
  destinations:
    - id: hooks
      type: webhook
      url: https://example.com/a
    - id: hooks
      type: webhook
      url: https://example.com/b
`,
			wantID: ErrNotificationDuplicateID,
		},
		{
			name: "unknown type",
			block: `
  destinations:
    - id: hooks
      type: carrier-pigeon
`,
			wantID: ErrNotificationUnknownType,
		},
		{
			name: "unknown resource",
			block: `
  destinations:
    - id: hooks
      type: webhook
      url: https://example.com/a
      resources: [ghost]
`,
			wantID: ErrNotificationUnknownResource,
		},
		{
			name: "unknown event",
			block: `
  destinations:
    - id: hooks
      type: webhook
      url: https://example.com/a
      events: [flapped]
`,
			wantID: ErrNotificationUnknownEvent,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, diags := loadString(t, pvConfigBase+"notifications:\n"+c.block)
			if !diags.HasErrors() {
				t.Fatalf("no structural error reported; warnings=%v", warningIDs(diags))
			}
			if cfg != nil {
				t.Errorf("Config = %+v, want nil on a structural error", cfg)
			}
			if !hasID(errorIDs(diags), c.wantID) {
				t.Errorf("errors = %v, want %s", errorIDs(diags), c.wantID)
			}
		})
	}
}

// 10c. A script destination whose executable is absent is an environmental
// warning, not a structural error (D21, §4.3).
func TestPVMissingScriptExecutableIsWarning(t *testing.T) {
	src := pvConfigBase + `
notifications:
  destinations:
    - id: pages
      type: script
      command: pv-command-that-does-not-exist
      args: ["{{.Event}}"]
`
	cfg, diags := loadStringWithOptions(t, src, Options{
		lookPath: func(string) (string, error) {
			return "", errors.New("executable file not found in $PATH")
		},
	})
	if diags.HasErrors() {
		t.Fatalf("unexpected structural errors: %v", errorIDs(diags))
	}
	if cfg == nil || cfg.Notifications == nil {
		t.Fatal("Config must be non-nil with only an environmental warning")
	}
	if !hasID(warningIDs(diags), WarnExecMissingDependency) {
		t.Errorf("warnings = %v, want %s", warningIDs(diags), WarnExecMissingDependency)
	}
	if len(cfg.Notifications.Destinations) != 1 {
		t.Errorf("Destinations = %d, want 1", len(cfg.Notifications.Destinations))
	}
}

// 10d. counts.routes is the number of declared destinations.
func TestPVCountsRoutesReflectsDestinations(t *testing.T) {
	src := pvConfigBase + `
notifications:
  destinations:
    - id: a
      type: webhook
      url: https://example.com/a
    - id: b
      type: webhook
      url: https://example.com/b
    - id: c
      type: webhook
      url: https://example.com/c
`
	cfg, diags := loadString(t, src)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if got := diags.Counts.Routes; got != 3 {
		t.Errorf("Diagnostics.Counts.Routes = %d, want 3", got)
	}
	if got := cfg.Counts().Routes; got != 3 {
		t.Errorf("Config.Counts().Routes = %d, want 3", got)
	}
	if got := len(cfg.Notifications.Destinations); got != 3 {
		t.Errorf("Destinations = %d, want 3", got)
	}
	// Sanity: the defaults themselves are not zero-valued.
	if DefaultCoalesceWindow <= 0 || DefaultRateLimit <= 0 || DefaultNotificationAttempts <= 0 {
		t.Errorf("exported defaults are not positive: %s/%d/%d",
			DefaultCoalesceWindow, DefaultRateLimit, DefaultNotificationAttempts)
	}
}
