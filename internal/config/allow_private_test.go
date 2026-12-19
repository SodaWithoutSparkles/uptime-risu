// Tests for the allow_private configuration key and the ICMP dash rule.
//
// Every expectation is a transcription of the Phase 1 action plan's "Config
// schema" and "ICMP dash rejection" sections: the key resolves on the five
// outbound monitor types and webhook destinations, it is a structural error
// where no outbound connection is dialled, and an ICMP target beginning with
// "-" is rejected at load time.
package config

import (
	"slices"
	"testing"
)

// allowPrivateAbsentYAML exercises every resource that accepts the key without
// declaring it, so the default (false) is observed on each.
const allowPrivateAbsentYAML = `
monitors:
  - id: web
    type: http
    url: https://example.com/health
  - id: db
    type: tcp
    target: 10.0.0.9
    port: 5432
  - id: tls-api
    type: tls
    target: api.example.com
  - id: resolver
    type: dns
    target: example.com
  - id: ping
    type: icmp
    target: 1.1.1.1
notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://hooks.example.com/hook
`

// allowPrivateEnabledYAML is the same configuration with allow_private: true on
// every resource, so the opt-in is observed on each.
const allowPrivateEnabledYAML = `
monitors:
  - id: web
    type: http
    url: https://example.com/health
    allow_private: true
  - id: db
    type: tcp
    target: 10.0.0.9
    port: 5432
    allow_private: true
  - id: tls-api
    type: tls
    target: api.example.com
    allow_private: true
  - id: resolver
    type: dns
    target: example.com
    allow_private: true
  - id: ping
    type: icmp
    target: 1.1.1.1
    allow_private: true
notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://hooks.example.com/hook
      allow_private: true
`

// TestAllowPrivateResolution pins the YAML key on every resource that accepts
// it: absent defaults to false, true resolves to true. The same monitor ids are
// used in both documents, so the table reads as one checklist.
func TestAllowPrivateResolution(t *testing.T) {
	resources := []struct {
		name string
		get  func(*Config) bool
	}{
		{"http monitor", func(c *Config) bool { return c.MonitorByID["web"].AllowPrivate }},
		{"tcp monitor", func(c *Config) bool { return c.MonitorByID["db"].AllowPrivate }},
		{"tls monitor", func(c *Config) bool { return c.MonitorByID["tls-api"].AllowPrivate }},
		{"dns monitor", func(c *Config) bool { return c.MonitorByID["resolver"].AllowPrivate }},
		{"icmp monitor", func(c *Config) bool { return c.MonitorByID["ping"].AllowPrivate }},
		{"webhook destination", func(c *Config) bool { return c.Notifications.Destinations[0].AllowPrivate }},
	}

	documents := []struct {
		name string
		src  string
		want bool
	}{
		{"absent defaults to false", allowPrivateAbsentYAML, false},
		{"allow_private true", allowPrivateEnabledYAML, true},
	}

	for _, doc := range documents {
		cfg, diags := loadString(t, doc.src)
		if diags.HasErrors() {
			t.Fatalf("%s: unexpected errors: %v", doc.name, errorIDs(diags))
		}
		if cfg == nil {
			t.Fatalf("%s: Load returned a nil Config with no errors", doc.name)
		}
		if len(cfg.Monitors) != 5 {
			t.Fatalf("%s: monitors = %d, want 5", doc.name, len(cfg.Monitors))
		}
		if cfg.Notifications == nil || len(cfg.Notifications.Destinations) != 1 {
			t.Fatalf("%s: notifications did not resolve one destination", doc.name)
		}

		for _, r := range resources {
			t.Run(doc.name+"/"+r.name, func(t *testing.T) {
				if got := r.get(cfg); got != doc.want {
					t.Errorf("AllowPrivate = %v, want %v", got, doc.want)
				}
			})
		}
	}
}

// TestAllowPrivateUnsupported pins the explicit-over-silent rule: the key has
// no meaning where no outbound connection is dialled, so declaring it there is
// a structural error with the documented message.
func TestAllowPrivateUnsupported(t *testing.T) {
	cases := []struct {
		name   string
		src    string
		wantID string
	}{
		{
			name: "push monitor",
			src: `
monitors:
  - id: heartbeat
    type: push
    interval: 1h
    allow_private: true
    push:
      token: push-token-0123456789abcdef01234567
`,
			wantID: "monitor.allow_private_unsupported",
		},
		{
			name: "script monitor",
			src: `
monitors:
  - id: nightly
    type: script
    command: /bin/true
    allow_private: true
`,
			wantID: "monitor.allow_private_unsupported",
		},
		{
			name: "script destination",
			src: `
notifications:
  destinations:
    - id: notify
      type: script
      command: /bin/true
      allow_private: true
`,
			wantID: "notification.allow_private_unsupported",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)
			if cfg != nil {
				t.Fatal("Config must be nil when allow_private is unsupported (§4.2)")
			}

			got := slices.Sorted(slices.Values(errorIDs(diags)))
			want := []string{tc.wantID}
			if !slices.Equal(got, want) {
				t.Fatalf("error ids = %v, want %v (messages: %v)", got, want, messages(diags.Errors))
			}

			d := findDiagnostic(t, diags.Errors, tc.wantID)
			if wantMsg := ErrAllowPrivateUnsupported.Error(); d.Message != wantMsg {
				t.Errorf("message = %q, want %q", d.Message, wantMsg)
			}
		})
	}
}

// TestICMPRejectsDashTarget pins the load-time dash rule: a target beginning
// with "-" would be read by ping as an option, so it is a structural error
// mirroring the DNS/TLS target rules. The fixture name is the error id, which
// is also how TestStructuralErrorsRejectTheConfiguration checks it.
func TestICMPRejectsDashTarget(t *testing.T) {
	const fixture = "testdata/errors/monitor.icmp_target_leading_dash.yaml"

	cfg, diags := Load(fixture, Options{})
	if cfg != nil {
		t.Fatal("Config must be nil for an ICMP target beginning with '-' (§4.2)")
	}

	const wantID = "monitor.icmp_target_leading_dash"
	if !hasID(errorIDs(diags), wantID) {
		t.Fatalf("error ids = %v, want %q", errorIDs(diags), wantID)
	}
	d := findDiagnostic(t, diags.Errors, wantID)
	if d.Message == "" {
		t.Error("diagnostic has an empty message")
	}
	if d.Path != "monitors[0].target" {
		t.Errorf("Path = %q, want monitors[0].target", d.Path)
	}
}
