package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestNotificationsAbsentUsesDefaults pins the §9.1/§9.3 defaults: a
// configuration with no `notifications:` section still gets a non-nil block,
// no destinations, and incident rules that record monitor and group failures
// while leaving group DEGRADED opt-in.
func TestNotificationsAbsentUsesDefaults(t *testing.T) {
	cfg, diags := loadString(t, `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	n := cfg.Notifications
	if n == nil {
		t.Fatal("Config.Notifications must be non-nil after a successful load (§9)")
	}
	if n.CoalesceWindow != 10*time.Second {
		t.Errorf("CoalesceWindow = %s, want %s", n.CoalesceWindow, DefaultCoalesceWindow)
	}
	if n.RateLimit != 10 {
		t.Errorf("RateLimit = %d, want %d", n.RateLimit, DefaultRateLimit)
	}
	if n.RateLimitWindow != 60*time.Second {
		t.Errorf("RateLimitWindow = %s, want %s", n.RateLimitWindow, DefaultRateLimitWindow)
	}
	if n.MaxAttempts != 3 {
		t.Errorf("MaxAttempts = %d, want %d", n.MaxAttempts, DefaultNotificationAttempts)
	}
	if n.RetryDelay != 10*time.Second {
		t.Errorf("RetryDelay = %s, want %s", n.RetryDelay, DefaultNotificationRetryDelay)
	}
	if len(n.Destinations) != 0 {
		t.Errorf("Destinations = %d, want none", len(n.Destinations))
	}
	if want := (IncidentRules{Monitors: true, Groups: true, Degraded: false, Unknown: true}); n.Incidents != want {
		t.Errorf("Incidents = %+v, want %+v", n.Incidents, want)
	}
	if got := diags.Counts.Routes; got != 0 {
		t.Errorf("Diagnostics.Counts.Routes = %d, want 0", got)
	}
}

// TestNotificationDefaultConstants pins the exported defaults themselves, so a
// silent change is caught even when the resolution path happens to agree.
func TestNotificationDefaultConstants(t *testing.T) {
	if DefaultCoalesceWindow != 10*time.Second {
		t.Errorf("DefaultCoalesceWindow = %s, want 10s", DefaultCoalesceWindow)
	}
	if DefaultRateLimit != 10 {
		t.Errorf("DefaultRateLimit = %d, want 10", DefaultRateLimit)
	}
	if DefaultRateLimitWindow != 60*time.Second {
		t.Errorf("DefaultRateLimitWindow = %s, want 60s", DefaultRateLimitWindow)
	}
	if DefaultNotificationAttempts != 3 {
		t.Errorf("DefaultNotificationAttempts = %d, want 3", DefaultNotificationAttempts)
	}
	if DefaultNotificationRetryDelay != 10*time.Second {
		t.Errorf("DefaultNotificationRetryDelay = %s, want 10s", DefaultNotificationRetryDelay)
	}
	if DefaultNotificationTimeout != 10*time.Second {
		t.Errorf("DefaultNotificationTimeout = %s, want 10s", DefaultNotificationTimeout)
	}
}

// TestNotificationsResolvedWebhookAndScript covers the full block: global
// defaults, incident-rule overrides, a templated webhook, a templated script,
// per-destination overrides, and the resources/events filters (§9.1–§9.3).
func TestNotificationsResolvedWebhookAndScript(t *testing.T) {
	cfg, diags := loadStringWithOptions(t, `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
groups:
  - id: web-stack
    policy: all
    members: [api]
notifications:
  coalesce_window: 5s
  rate_limit: 4
  rate_limit_window: 30s
  max_attempts: 5
  retry_delay: 2s
  incidents:
    groups: false
    degraded: true
  destinations:
    - id: pager
      type: webhook
      url: https://hooks.example.com/{{.ResourceID}}
      token: secret
      headers:
        X-Event: "{{.Event}}"
      body: '{"event":"{{.Event}}"}'
      timeout: 3s
      resources: [api, web-stack]
      events: [opened, resolved]
    - id: notify
      type: script
      command: notify-send
      args: ["{{.Event}}", "{{.ResourceID}}"]
      max_attempts: 2
      retry_delay: 1s
`, Options{lookPath: func(string) (string, error) { return "/usr/bin/notify-send", nil }})
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	n := cfg.Notifications
	if n == nil {
		t.Fatal("Config.Notifications is nil")
	}
	if n.CoalesceWindow != 5*time.Second || n.RateLimit != 4 || n.RateLimitWindow != 30*time.Second {
		t.Errorf("global limits = %s/%d/%s, want 5s/4/30s", n.CoalesceWindow, n.RateLimit, n.RateLimitWindow)
	}
	if n.MaxAttempts != 5 || n.RetryDelay != 2*time.Second {
		t.Errorf("global retries = %d/%s, want 5/2s", n.MaxAttempts, n.RetryDelay)
	}
	if want := (IncidentRules{Monitors: true, Groups: false, Degraded: true, Unknown: true}); n.Incidents != want {
		t.Errorf("Incidents = %+v, want %+v", n.Incidents, want)
	}
	if len(n.Destinations) != 2 {
		t.Fatalf("Destinations = %d, want 2", len(n.Destinations))
	}

	pager := n.Destinations[0]
	if pager.ID != "pager" || pager.Type != DestinationTypeWebhook {
		t.Errorf("pager = %+v, want id pager and type webhook", pager)
	}
	if got, want := pager.URL, "https://hooks.example.com/{{.ResourceID}}"; got != want {
		t.Errorf("pager.URL = %q, want %q", got, want)
	}
	if pager.Token != "secret" {
		t.Errorf("pager.Token = %q, want the declared token", pager.Token)
	}
	if got, want := pager.Headers["X-Event"], "{{.Event}}"; got != want {
		t.Errorf("pager.Headers[X-Event] = %q, want %q", got, want)
	}
	if got, want := pager.Body, `{"event":"{{.Event}}"}`; got != want {
		t.Errorf("pager.Body = %q, want %q", got, want)
	}
	if pager.Timeout != 3*time.Second {
		t.Errorf("pager.Timeout = %s, want the explicit 3s", pager.Timeout)
	}
	if pager.MaxAttempts != 5 || pager.RetryDelay != 2*time.Second {
		t.Errorf("pager retries = %d/%s, want the global 5/2s", pager.MaxAttempts, pager.RetryDelay)
	}
	if want := []string{"api", "web-stack"}; !equalStringSlices(pager.Resources, want) {
		t.Errorf("pager.Resources = %v, want %v", pager.Resources, want)
	}
	if want := []string{"opened", "resolved"}; !equalStringSlices(pager.Events, want) {
		t.Errorf("pager.Events = %v, want %v", pager.Events, want)
	}

	script := n.Destinations[1]
	if script.ID != "notify" || script.Type != DestinationTypeScript {
		t.Errorf("script = %+v, want id notify and type script", script)
	}
	if script.Command != "notify-send" {
		t.Errorf("script.Command = %q", script.Command)
	}
	if want := []string{"{{.Event}}", "{{.ResourceID}}"}; !equalStringSlices(script.Args, want) {
		t.Errorf("script.Args = %v, want %v", script.Args, want)
	}
	if script.Timeout != 10*time.Second {
		t.Errorf("script.Timeout = %s, want the default 10s", script.Timeout)
	}
	if script.MaxAttempts != 2 || script.RetryDelay != 1*time.Second {
		t.Errorf("script retries = %d/%s, want the explicit 2/1s", script.MaxAttempts, script.RetryDelay)
	}
	if len(script.Resources) != 0 || len(script.Events) != 0 {
		t.Errorf("script filters = %v/%v, want empty (every resource and both events)", script.Resources, script.Events)
	}

	if diags.Counts.Routes != 2 {
		t.Errorf("Diagnostics.Counts.Routes = %d, want 2", diags.Counts.Routes)
	}
	if got := cfg.Counts().Routes; got != 2 {
		t.Errorf("Config.Counts().Routes = %d, want 2", got)
	}
}

// TestCoalesceWindowMustBePositive pins the one value that is not legal:
// coalescing is a required storm bound (§9.3, D28), so 0 would disable a
// mechanism the spec requires rather than configure it. retry_delay 0 stays
// legal (retry immediately).
func TestCoalesceWindowMustBePositive(t *testing.T) {
	cfg, diags := loadString(t, `
notifications:
  coalesce_window: 0
  retry_delay: 0
`)
	if cfg != nil {
		t.Fatalf("configuration loaded despite a zero coalesce_window: %+v", cfg.Notifications)
	}
	if !hasID(errorIDs(diags), ErrInvalidValue) {
		t.Fatalf("errors = %v, want %s", errorIDs(diags), ErrInvalidValue)
	}
}

// TestNotificationValidationErrors covers every structural rule the
// notifications block adds (§9.2, §9.3). Each case is otherwise valid, so the
// single expected diagnostic is the rule under test.
func TestNotificationValidationErrors(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantID   string
		wantPath string
	}{
		{
			name: "duplicate destination id",
			body: `
  destinations:
    - id: pager
      type: webhook
      url: https://example.com/one
    - id: pager
      type: webhook
      url: https://example.com/two
`,
			wantID:   ErrNotificationDuplicateID,
			wantPath: "notifications.destinations[1].id",
		},
		{
			name: "missing destination type",
			body: `
  destinations:
    - id: pager
      url: https://example.com/one
`,
			wantID:   ErrNotificationUnknownType,
			wantPath: "notifications.destinations[0].type",
		},
		{
			name: "unknown destination type",
			body: `
  destinations:
    - id: pager
      type: email
`,
			wantID:   ErrNotificationUnknownType,
			wantPath: "notifications.destinations[0].type",
		},
		{
			name: "webhook without url",
			body: `
  destinations:
    - id: pager
      type: webhook
`,
			wantID:   ErrInvalidValue,
			wantPath: "notifications.destinations[0].url",
		},
		{
			name: "webhook url is not http",
			body: `
  destinations:
    - id: pager
      type: webhook
      url: ftp://example.com/hook
`,
			wantID:   ErrInvalidValue,
			wantPath: "notifications.destinations[0].url",
		},
		{
			name: "malformed body template",
			body: `
  destinations:
    - id: pager
      type: webhook
      url: https://example.com/hook
      body: "{{.Event"
`,
			wantID:   ErrInvalidValue,
			wantPath: "notifications.destinations[0].body",
		},
		{
			name: "malformed header template",
			body: `
  destinations:
    - id: pager
      type: webhook
      url: https://example.com/hook
      headers:
        X-Event: "{{.Event"
`,
			wantID:   ErrInvalidValue,
			wantPath: "notifications.destinations[0].headers.X-Event",
		},
		{
			name: "invalid webhook header name",
			body: `
  destinations:
    - id: pager
      type: webhook
      url: https://example.com/hook
      headers:
        "X Event": "{{.Event}}"
`,
			wantID:   ErrInvalidValue,
			wantPath: "notifications.destinations[0].headers.X Event",
		},
		{
			name: "invalid webhook header value",
			body: `
  destinations:
    - id: pager
      type: webhook
      url: https://example.com/hook
      headers:
        X-Event: "opened\n{{.Event}}"
`,
			wantID:   ErrInvalidValue,
			wantPath: "notifications.destinations[0].headers.X-Event",
		},
		{
			name: "script without command",
			body: `
  destinations:
    - id: notify
      type: script
`,
			wantID:   ErrInvalidValue,
			wantPath: "notifications.destinations[0].command",
		},
		{
			name: "unknown resource",
			body: `
  destinations:
    - id: pager
      type: webhook
      url: https://example.com/hook
      resources: [api, typo]
`,
			wantID:   ErrNotificationUnknownResource,
			wantPath: "notifications.destinations[0].resources",
		},
		{
			name: "unknown event",
			body: `
  destinations:
    - id: pager
      type: webhook
      url: https://example.com/hook
      events: [opened, closed]
`,
			wantID:   ErrNotificationUnknownEvent,
			wantPath: "notifications.destinations[0].events",
		},
		{
			name:     "negative coalesce window",
			body:     "\n  coalesce_window: -1s\n",
			wantID:   ErrInvalidValue,
			wantPath: "notifications.coalesce_window",
		},
		{
			name:     "malformed coalesce window",
			body:     "\n  coalesce_window: soon\n",
			wantID:   ErrInvalidValue,
			wantPath: "notifications.coalesce_window",
		},
		{
			name:     "zero rate limit",
			body:     "\n  rate_limit: 0\n",
			wantID:   ErrInvalidValue,
			wantPath: "notifications.rate_limit",
		},
		{
			name:     "percentage rate limit",
			body:     "\n  rate_limit: 10%\n",
			wantID:   ErrInvalidValue,
			wantPath: "notifications.rate_limit",
		},
		{
			name:     "zero rate limit window",
			body:     "\n  rate_limit_window: 0s\n",
			wantID:   ErrInvalidValue,
			wantPath: "notifications.rate_limit_window",
		},
		{
			name:     "zero global max attempts",
			body:     "\n  max_attempts: 0\n",
			wantID:   ErrNotificationMaxAttemptsOutOfRange,
			wantPath: "notifications.max_attempts",
		},
		{
			name:     "negative retry delay",
			body:     "\n  retry_delay: -1s\n",
			wantID:   ErrInvalidValue,
			wantPath: "notifications.retry_delay",
		},
		{
			name: "zero destination timeout",
			body: `
  destinations:
    - id: pager
      type: webhook
      url: https://example.com/hook
      timeout: 0s
`,
			wantID:   ErrInvalidValue,
			wantPath: "notifications.destinations[0].timeout",
		},
		{
			name: "zero destination max attempts",
			body: `
  destinations:
    - id: pager
      type: webhook
      url: https://example.com/hook
      max_attempts: 0
`,
			wantID:   ErrNotificationMaxAttemptsOutOfRange,
			wantPath: "notifications.destinations[0].max_attempts",
		},
		{
			name: "negative destination retry delay",
			body: `
  destinations:
    - id: pager
      type: webhook
      url: https://example.com/hook
      retry_delay: -1s
`,
			wantID:   ErrInvalidValue,
			wantPath: "notifications.destinations[0].retry_delay",
		},
	}

	const base = `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
groups:
  - id: web-stack
    policy: all
    members: [api]
notifications:
`
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, base+tc.body)
			if cfg != nil {
				t.Fatal("Config must be nil for a structural notification error (§4.2)")
			}
			if got := errorIDs(diags); len(got) != 1 || got[0] != tc.wantID {
				t.Fatalf("errors = %v, want exactly [%s] (messages: %v)", got, tc.wantID, messages(diags.Errors))
			}
			d := diags.Errors[0]
			if d.Path != tc.wantPath {
				t.Errorf("Path = %q, want %q", d.Path, tc.wantPath)
			}
			if d.Message == "" {
				t.Error("diagnostic has an empty message")
			}
			if d.File == "" || d.Line == 0 {
				t.Errorf("diagnostic %+v has no source location", d)
			}
		})
	}
}

// TestScriptDestinationMissingExecutableIsWarning pins D21/§4.2 for script
// destinations: an executable absent from PATH accepts the configuration and
// records exec.missing_dependency, it does not block the reload.
func TestScriptDestinationMissingExecutableIsWarning(t *testing.T) {
	cfg, diags := loadStringWithOptions(t, `
notifications:
  destinations:
    - id: notify
      type: script
      command: risu-notify-not-installed
`, Options{lookPath: func(string) (string, error) { return "", fmt.Errorf("not found") }})
	if diags.HasErrors() {
		t.Fatalf("missing executable must be environmental, got errors: %v", errorIDs(diags))
	}
	if cfg == nil {
		t.Fatal("Config must be non-nil for an environmental warning (§4.2)")
	}
	if got := warningIDs(diags); len(got) != 1 || got[0] != WarnExecMissingDependency {
		t.Fatalf("warnings = %v, want [%s]", got, WarnExecMissingDependency)
	}
	d := findDiagnostic(t, diags.Warnings, WarnExecMissingDependency)
	if d.Resource != "notify" {
		t.Errorf("warning resource = %q, want the destination id", d.Resource)
	}
	if d.Path != "notifications.destinations[0].command" {
		t.Errorf("warning path = %q, want notifications.destinations[0].command", d.Path)
	}
	if !strings.Contains(d.Message, "not found in PATH: risu-notify-not-installed") {
		t.Errorf("message = %q, want cli.md's missing-dependency shape", d.Message)
	}
	if got := cfg.Notifications.Destinations[0].Command; got != "risu-notify-not-installed" {
		t.Errorf("resolved command = %q, want it preserved", got)
	}
}

// TestGroupRollUpDefaultsTrue covers the per-group roll-up switch (§9.3, D28):
// omitted is true, and an explicit false survives.
func TestGroupRollUpDefaultsTrue(t *testing.T) {
	cfg, diags := loadString(t, `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
groups:
  - id: parent
    policy: all
    members: [child]
    roll_up: false
  - id: child
    policy: all
    members: [api]
`)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if !cfg.GroupByID["child"].RollUp {
		t.Error("child.RollUp = false, want the default true")
	}
	if cfg.GroupByID["parent"].RollUp {
		t.Error("parent.RollUp = true, want the explicit false")
	}
}

// TestNotificationsMergeAcrossFiles pins §2.3 for the new section: destinations
// append in file order, scalar keys and incident rules are overridden per key
// by a later file, and the route count reflects the merged list.
func TestNotificationsMergeAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	first := `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
notifications:
  coalesce_window: 5s
  incidents:
    degraded: true
  destinations:
    - id: first
      type: webhook
      url: https://example.com/one
`
	second := `
notifications:
  rate_limit: 3
  incidents:
    groups: false
  destinations:
    - id: second
      type: webhook
      url: https://example.com/two
`
	if err := os.WriteFile(filepath.Join(dir, "10-base.yaml"), []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "20-overlay.yaml"), []byte(second), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, diags := Load(dir, Options{})
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	n := cfg.Notifications
	if n.CoalesceWindow != 5*time.Second {
		t.Errorf("CoalesceWindow = %s, want the first file's 5s", n.CoalesceWindow)
	}
	if n.RateLimit != 3 {
		t.Errorf("RateLimit = %d, want the later file's 3", n.RateLimit)
	}
	if want := (IncidentRules{Monitors: true, Groups: false, Degraded: true, Unknown: true}); n.Incidents != want {
		t.Errorf("Incidents = %+v, want %+v (per-key merge)", n.Incidents, want)
	}
	if len(n.Destinations) != 2 || n.Destinations[0].ID != "first" || n.Destinations[1].ID != "second" {
		t.Errorf("Destinations = %v, want first then second", destinationIDs(n.Destinations))
	}
	if diags.Counts.Routes != 2 {
		t.Errorf("Diagnostics.Counts.Routes = %d, want 2", diags.Counts.Routes)
	}
}

func destinationIDs(destinations []*Destination) []string {
	out := make([]string, 0, len(destinations))
	for _, d := range destinations {
		out = append(out, d.ID)
	}
	return out
}

func equalStringSlices(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
