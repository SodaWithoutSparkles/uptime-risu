package config

// Tests for `risu.networking.outbound_source_address` and the per-monitor
// `source_address` override (Phase 19). The effective value is resolved at load
// time onto config.Monitor, because the engine and the probe build the check
// structs from that plain string. A hostname is not an IP literal, a zone is only
// valid on IPv6, and script/push monitors cannot bind a source.

import (
	"slices"
	"strings"
	"testing"
)

const sourceAddressResolutionYAML = `
risu:
  networking:
    outbound_source_address: 10.8.0.2

monitors:
  - id: web
    type: http
    url: https://example.com/health
  - id: db
    type: tcp
    target: 10.0.0.9
    port: 5432
    source_address: 10.9.0.3
  - id: tls-api
    type: tls
    target: api.example.com
  - id: ping
    type: icmp
    target: 10.0.0.10
  - id: resolver
    type: dns
    target: example.com
  - id: nightly
    type: script
    command: /bin/true
  - id: heartbeat
    type: push
    interval: 1h
    push:
      token: push-token-0123456789abcdef01234567
`

func TestSourceAddressResolution(t *testing.T) {
	cfg, diags := loadString(t, sourceAddressResolutionYAML)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if cfg == nil {
		t.Fatal("Load returned a nil Config with no errors")
	}

	if got := cfg.Risu.Networking.OutboundSourceAddress; got != "10.8.0.2" {
		t.Errorf("global outbound_source_address = %q, want 10.8.0.2", got)
	}

	cases := []struct {
		id   string
		want string
	}{
		{"web", "10.8.0.2"},     // inherits the global
		{"db", "10.9.0.3"},      // override wins
		{"tls-api", "10.8.0.2"}, // inherits
		{"ping", "10.8.0.2"},    // inherits
		{"resolver", "10.8.0.2"},
		{"nightly", ""},   // script cannot bind
		{"heartbeat", ""}, // push cannot bind
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			m := cfg.MonitorByID[tc.id]
			if m == nil {
				t.Fatalf("monitor %q did not resolve", tc.id)
			}
			if m.SourceAddress != tc.want {
				t.Errorf("SourceAddress = %q, want %q", m.SourceAddress, tc.want)
			}
		})
	}
}

// TestSourceAddressEmptyInherits pins the empty-string meaning: the route
// default, not "bind to the unspecified address".
func TestSourceAddressEmptyInherits(t *testing.T) {
	const src = `
monitors:
  - id: web
    type: http
    url: https://example.com/health
    source_address: ""
  - id: db
    type: tcp
    target: 10.0.0.9
    port: 5432
`
	cfg, diags := loadString(t, src)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	for _, id := range []string{"web", "db"} {
		if got := cfg.MonitorByID[id].SourceAddress; got != "" {
			t.Errorf("%s SourceAddress = %q, want empty (route default)", id, got)
		}
	}
	if got := cfg.Risu.Networking.OutboundSourceAddress; got != "" {
		t.Errorf("global outbound_source_address = %q, want empty", got)
	}
}

// TestSourceAddressCanonical pins the resolved spelling: it comes from the
// parsed address, not from the input text.
func TestSourceAddressCanonical(t *testing.T) {
	const src = `
risu:
  networking:
    outbound_source_address: "2001:0db8:0000:0000:0000:0000:0000:0001"
monitors:
  - id: web
    type: http
    url: https://example.com/health
    source_address: "fe80::1%eth0"
  - id: db
    type: tcp
    target: 10.0.0.9
    port: 5432
`
	cfg, diags := loadString(t, src)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if got := cfg.Risu.Networking.OutboundSourceAddress; got != "2001:db8::1" {
		t.Errorf("global = %q, want the parsed spelling 2001:db8::1", got)
	}
	if got := cfg.MonitorByID["web"].SourceAddress; got != "fe80::1%eth0" {
		t.Errorf("web SourceAddress = %q, want fe80::1%%eth0", got)
	}
	if got := cfg.MonitorByID["db"].SourceAddress; got != "2001:db8::1" {
		t.Errorf("db SourceAddress = %q, want the inherited 2001:db8::1", got)
	}
}

func TestSourceAddressInvalid(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		wantID   string
		wantPath string
		wantEcho string
	}{
		{
			name: "global hostname",
			src: `
risu:
  networking:
    outbound_source_address: vpn.example.com
monitors:
  - id: web
    type: http
    url: https://example.com/health
`,
			wantID:   "risu.outbound_source_address_invalid",
			wantPath: "risu.networking.outbound_source_address",
			wantEcho: "vpn.example.com",
		},
		{
			name: "global IPv4 with a zone",
			src: `
risu:
  networking:
    outbound_source_address: 10.8.0.2%eth0
monitors:
  - id: web
    type: http
    url: https://example.com/health
`,
			wantID:   "risu.outbound_source_address_invalid",
			wantPath: "risu.networking.outbound_source_address",
			wantEcho: "10.8.0.2%eth0",
		},
		{
			name: "global empty IPv6 zone",
			src: `
risu:
  networking:
    outbound_source_address: "fe80::1%"
monitors:
  - id: web
    type: http
    url: https://example.com/health
`,
			wantID:   "risu.outbound_source_address_invalid",
			wantPath: "risu.networking.outbound_source_address",
			wantEcho: "fe80::1%",
		},
		{
			name: "global zone with whitespace",
			src: `
risu:
  networking:
    outbound_source_address: "fe80::1%eth 0"
monitors:
  - id: web
    type: http
    url: https://example.com/health
`,
			wantID:   "risu.outbound_source_address_invalid",
			wantPath: "risu.networking.outbound_source_address",
			wantEcho: "fe80::1%eth 0",
		},
		{
			name: "monitor hostname",
			src: `
monitors:
  - id: web
    type: http
    url: https://example.com/health
    source_address: relay.example.com
`,
			wantID:   "monitor.source_address_invalid",
			wantPath: "monitors[0].source_address",
			wantEcho: "relay.example.com",
		},
		{
			name: "monitor malformed literal",
			src: `
monitors:
  - id: db
    type: tcp
    target: 10.0.0.9
    port: 5432
    source_address: 999.1.1.1
`,
			wantID:   "monitor.source_address_invalid",
			wantPath: "monitors[0].source_address",
			wantEcho: "999.1.1.1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)
			if cfg != nil {
				t.Fatalf("Config must be nil for an invalid source address (§4.2)")
			}
			got := slices.Sorted(slices.Values(errorIDs(diags)))
			if !slices.Equal(got, []string{tc.wantID}) {
				t.Fatalf("error ids = %v, want [%s] (messages: %v)", got, tc.wantID, messages(diags.Errors))
			}
			d := findDiagnostic(t, diags.Errors, tc.wantID)
			if d.Path != tc.wantPath {
				t.Errorf("Path = %q, want %q", d.Path, tc.wantPath)
			}
			if d.Message == "" {
				t.Error("diagnostic has an empty message")
			}
			if strings.Contains(d.Message, tc.wantEcho) {
				t.Errorf("message %q echoes the configured value %q", d.Message, tc.wantEcho)
			}
		})
	}
}

// TestSourceAddressUnsupported pins the explicit-over-silent rule: a script or
// push monitor dials no source, so declaring one there is a structural error.
func TestSourceAddressUnsupported(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "push monitor",
			src: `
monitors:
  - id: heartbeat
    type: push
    interval: 1h
    source_address: 10.8.0.2
    push:
      token: push-token-0123456789abcdef01234567
`,
		},
		{
			name: "script monitor",
			src: `
monitors:
  - id: nightly
    type: script
    command: /bin/true
    source_address: 10.8.0.2
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)
			if cfg != nil {
				t.Fatal("Config must be nil when source_address is unsupported (§4.2)")
			}
			got := slices.Sorted(slices.Values(errorIDs(diags)))
			if !slices.Equal(got, []string{"monitor.source_address_unsupported"}) {
				t.Fatalf("error ids = %v, want [monitor.source_address_unsupported] (messages: %v)",
					got, messages(diags.Errors))
			}
			d := findDiagnostic(t, diags.Errors, "monitor.source_address_unsupported")
			if want := ErrSourceAddressUnsupported.Error(); d.Message != want {
				t.Errorf("message = %q, want %q", d.Message, want)
			}
		})
	}
}

// TestDNSMonitorRejectsZonedSource: dig's -b option cannot bind a scoped
// address, so a zoned source on a dns monitor (own or inherited) is a
// load-time configuration error rather than a check-time failure.
func TestDNSMonitorRejectsZonedSource(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		wantID   string
		wantPath string
	}{
		{
			name: "monitor override",
			src: `
monitors:
  - id: resolver
    type: dns
    target: example.com
    source_address: "fe80::1%eth0"
`,
			wantID:   "monitor.source_address_zone_unsupported",
			wantPath: "monitors[0].source_address",
		},
		{
			name: "inherited global",
			src: `
risu:
  networking:
    outbound_source_address: "fe80::1%eth0"
monitors:
  - id: web
    type: http
    url: https://example.com/health
  - id: resolver
    type: dns
    target: example.com
`,
			wantID:   "risu.outbound_source_address_zone_unsupported",
			wantPath: "risu.networking.outbound_source_address",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)
			if cfg != nil {
				t.Fatal("Config must be nil when a dns monitor's source is scoped (§4.2)")
			}
			got := slices.Sorted(slices.Values(errorIDs(diags)))
			if !slices.Equal(got, []string{tc.wantID}) {
				t.Fatalf("error ids = %v, want [%s] (messages: %v)", got, tc.wantID, messages(diags.Errors))
			}
			d := findDiagnostic(t, diags.Errors, tc.wantID)
			if d.Path != tc.wantPath {
				t.Errorf("Path = %q, want %q", d.Path, tc.wantPath)
			}
			if want := ErrSourceAddressZoneUnsupported.Error(); d.Message != want {
				t.Errorf("message = %q, want %q", d.Message, want)
			}
		})
	}
}
