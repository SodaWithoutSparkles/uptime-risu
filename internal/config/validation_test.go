package config

import (
	"testing"
)

// Phase 3 action plan 3h: validation gaps in the `risu` block and in the HTTP
// and rich-metadata monitor fields. These identifiers are the contract the CLI
// and its JSON output key on, so they are spelled as literals here; the
// constants do not exist yet.
const (
	idListenInvalid           = "risu.listen_invalid"
	idTimezoneInvalid         = "risu.timezone_invalid"
	idDataDirUnwritable       = "config.data_dir_unwritable"
	idHTTPURLInvalid          = "monitor.http_url_invalid"
	idHTTPMethodInvalid       = "monitor.http_method_invalid"
	idRichMetadataUnsupported = "monitor.rich_metadata_unsupported"
)

// TestValidationGaps is the Phase 3 validation checklist from 3h: one boundary
// case per rule plus the valid inputs that must stay clean. Inline
// configurations only — no fixtures are added to testdata/errors.
func TestValidationGaps(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		wantID   string
		severity Severity
		clean    bool
	}{
		{
			name:     "listen not host:port",
			src:      "risu:\n  listen: not-an-addr\n",
			wantID:   idListenInvalid,
			severity: SeverityError,
		},
		{
			name:  "listen host optional",
			src:   "risu:\n  listen: \":8080\"\n",
			clean: true,
		},
		{
			name:  "listen loopback",
			src:   "risu:\n  listen: \"127.0.0.1:8080\"\n",
			clean: true,
		},
		{
			name:  "listen ephemeral port zero",
			src:   "risu:\n  listen: \"127.0.0.1:0\"\n",
			clean: true,
		},
		{
			name:     "listen port with a leading plus",
			src:      "risu:\n  listen: \"127.0.0.1:+8080\"\n",
			wantID:   idListenInvalid,
			severity: SeverityError,
		},
		{
			name:     "listen port negative",
			src:      "risu:\n  listen: \"127.0.0.1:-1\"\n",
			wantID:   idListenInvalid,
			severity: SeverityError,
		},
		{
			name:     "listen port with a leading space",
			src:      "risu:\n  listen: \"127.0.0.1: 8080\"\n",
			wantID:   idListenInvalid,
			severity: SeverityError,
		},
		{
			name:     "listen port out of range",
			src:      "risu:\n  listen: \"127.0.0.1:99999\"\n",
			wantID:   idListenInvalid,
			severity: SeverityError,
		},
		{
			name:     "timezone unknown",
			src:      "risu:\n  timezone: Mars/Phobos\n",
			wantID:   idTimezoneInvalid,
			severity: SeverityError,
		},
		{
			name:  "timezone valid",
			src:   "risu:\n  timezone: Asia/Hong_Kong\n",
			clean: true,
		},
		{
			name:     "data dir unwritable is a warning",
			src:      "risu:\n  data_dir: /proc/nope\n",
			wantID:   idDataDirUnwritable,
			severity: SeverityWarning,
		},
		{
			name: "http url scheme",
			src: `monitors:
  - id: web
    type: http
    url: "ftp://example.com/x"
`,
			wantID:   idHTTPURLInvalid,
			severity: SeverityError,
		},
		{
			name: "http url empty host",
			src: `monitors:
  - id: web
    type: http
    url: "https://"
`,
			wantID:   idHTTPURLInvalid,
			severity: SeverityError,
		},
		{
			name: "http method contains a space",
			src: `monitors:
  - id: web
    type: http
    url: "https://example.com/healthz"
    method: "GE T"
`,
			wantID:   idHTTPMethodInvalid,
			severity: SeverityError,
		},
		{
			name: "http method GET",
			src: `monitors:
  - id: web
    type: http
    url: "https://example.com/healthz"
    method: GET
`,
			clean: true,
		},
		{
			name: "http method PROPFIND",
			src: `monitors:
  - id: web
    type: http
    url: "https://example.com/healthz"
    method: PROPFIND
`,
			clean: true,
		},
		{
			name: "http method M2",
			src: `monitors:
  - id: web
    type: http
    url: "https://example.com/healthz"
    method: M2
`,
			clean: true,
		},
		{
			name: "dns monitor with tls extraction",
			src: `monitors:
  - id: resolver
    type: dns
    target: example.com
    rich_metadata: tls
`,
			wantID:   idRichMetadataUnsupported,
			severity: SeverityError,
		},
		{
			name: "tls monitor with tls extraction",
			src: `monitors:
  - id: cert
    type: tls
    target: api.example.com
    rich_metadata: tls
`,
			clean: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)

			if tc.clean {
				if diags.HasErrors() {
					t.Fatalf("unexpected errors for a valid input: %v (%v)", errorIDs(diags), messages(diags.Errors))
				}
				if cfg == nil {
					t.Fatal("Config must not be nil for a valid input")
				}
				return
			}

			switch tc.severity {
			case SeverityError:
				if cfg != nil {
					t.Error("Config must be nil when a structural error is present (§4.2)")
				}
				if !diags.HasErrors() {
					t.Fatalf("no errors, want %s: %v", tc.wantID, messages(diags.Errors))
				}
				d := findDiagnostic(t, diags.Errors, tc.wantID)
				if d.Severity != SeverityError {
					t.Errorf("severity of %s = %q, want %q", tc.wantID, d.Severity, SeverityError)
				}
			case SeverityWarning:
				if diags.HasErrors() {
					t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
				}
				if cfg == nil {
					t.Fatal("Config must load when the finding is only a warning")
				}
				d := findDiagnostic(t, diags.Warnings, tc.wantID)
				if d.Severity != SeverityWarning {
					t.Errorf("severity of %s = %q, want %q", tc.wantID, d.Severity, SeverityWarning)
				}
			default:
				t.Fatalf("invalid test case %q: severity %q", tc.name, tc.severity)
			}
		})
	}
}
