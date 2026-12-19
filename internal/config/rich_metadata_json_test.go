package config

import "testing"

// idRichMetadataCSVUnsupported is spelled as a literal because it is the
// stable diagnostic id the CLI and its JSON output key on (§4.3, §5.5).
const idRichMetadataCSVUnsupported = "monitor.rich_metadata_csv_unsupported"

// TestRichMetadataJSONAcceptedForHTTPAndScript covers §5.5: json is the generic
// text extractor, so it is accepted only on the two monitor types that produce
// a body or stdout for it to parse.
func TestRichMetadataJSONAcceptedForHTTPAndScript(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "http",
			src: `
monitors:
  - id: web
    type: http
    url: https://example.com/healthz
    rich_metadata: json
`,
		},
		{
			name: "script",
			src: `
monitors:
  - id: job
    type: script
    command: /bin/sh
    rich_metadata: json
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)
			if diags.HasErrors() {
				t.Fatalf("rich_metadata: json rejected on %s: %v", tc.name, messages(diags.Errors))
			}
			if cfg == nil {
				t.Fatal("Config must not be nil for a valid input")
			}
		})
	}
}

// TestRichMetadataJSONUnsupportedForOtherTypes covers the other half of the
// rule: json has no extractor for icmp, dns, tls or push, so declaring it is a
// structural error rather than a declaration that records nothing (§5.1, §5.5).
func TestRichMetadataJSONUnsupportedForOtherTypes(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "icmp",
			src: `
monitors:
  - id: ping
    type: icmp
    target: 127.0.0.1
    rich_metadata: json
`,
		},
		{
			name: "dns",
			src: `
monitors:
  - id: resolver
    type: dns
    target: example.com
    rich_metadata: json
`,
		},
		{
			name: "tls",
			src: `
monitors:
  - id: cert
    type: tls
    target: example.com
    rich_metadata: json
`,
		},
		{
			name: "push",
			src: `
monitors:
  - id: heartbeat
    type: push
    interval: 1m
    rich_metadata: json
    push:
      token: push-token-0123456789abcdef0123456789
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)
			if cfg != nil {
				t.Error("Config must be nil when a structural error is present (§4.2)")
			}
			findDiagnostic(t, diags.Errors, idRichMetadataUnsupported)
			if hasID(errorIDs(diags), idRichMetadataCSVUnsupported) {
				t.Errorf("json produced the csv diagnostic: %v", errorIDs(diags))
			}
		})
	}
}

// TestRichMetadataCSVRejectedForEveryType covers §5.5's decision to reject csv
// until its contract is designed: no monitor type may accept it, and the
// dedicated id is the one diagnostic (the generic unsupported id and the push
// rule must not also fire).
func TestRichMetadataCSVRejectedForEveryType(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "http",
			src: `
monitors:
  - id: web
    type: http
    url: https://example.com/healthz
    rich_metadata: csv
`,
		},
		{
			name: "script",
			src: `
monitors:
  - id: job
    type: script
    command: /bin/sh
    rich_metadata: csv
`,
		},
		{
			name: "icmp",
			src: `
monitors:
  - id: ping
    type: icmp
    target: 127.0.0.1
    rich_metadata: csv
`,
		},
		{
			name: "dns",
			src: `
monitors:
  - id: resolver
    type: dns
    target: example.com
    rich_metadata: csv
`,
		},
		{
			name: "tls",
			src: `
monitors:
  - id: cert
    type: tls
    target: example.com
    rich_metadata: csv
`,
		},
		{
			name: "tcp",
			src: `
monitors:
  - id: port
    type: tcp
    target: 127.0.0.1
    port: 443
    rich_metadata: csv
`,
		},
		{
			name: "push",
			src: `
monitors:
  - id: heartbeat
    type: push
    interval: 1m
    rich_metadata: csv
    push:
      token: push-token-0123456789abcdef0123456789
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)
			if cfg != nil {
				t.Error("Config must be nil when a structural error is present (§4.2)")
			}
			findDiagnostic(t, diags.Errors, idRichMetadataCSVUnsupported)
			if hasID(errorIDs(diags), idRichMetadataUnsupported) {
				t.Errorf("csv also produced %s: %v", idRichMetadataUnsupported, errorIDs(diags))
			}
			if hasID(errorIDs(diags), ErrMonitorPushRichMetadata) {
				t.Errorf("csv on push also produced %s: %v", ErrMonitorPushRichMetadata, errorIDs(diags))
			}
		})
	}
}
