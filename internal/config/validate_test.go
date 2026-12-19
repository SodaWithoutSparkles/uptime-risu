package config

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// errorFixtureExpectations maps a fixture whose expected error id is not simply
// its filename (or that needs more than one) to the ids it must produce. It is
// deliberately explicit: a fixture added without an entry is checked against
// its own name, so the table cannot silently fall behind the directory.
var errorFixtureExpectations = map[string][]string{
	"group.duplicate_id_cross_kind.yaml":          {ErrGroupDuplicateID},
	"threshold.out_of_bounds_quorum.yaml":         {ErrThresholdOutOfBounds},
	"threshold.out_of_bounds_weighted_floor.yaml": {ErrThresholdOutOfBounds},
	// Push token sources reuse the access-secret resolver unchanged, so the
	// missing/multiple source cases report access.secret_invalid (§11.1).
	"monitor.push_missing_token.yaml": {ErrAccessSecretInvalid},
	"monitor.push_two_tokens.yaml":    {ErrAccessSecretInvalid},
	// "." and ".." already satisfy the URL-safe class, so this fixture reports
	// the same bad-id diagnostic under its own name.
	"monitor.push_dot_id.yaml": {ErrMonitorPushBadID},
	// DNS field failures all report config.invalid_value, but each fixture is
	// named for the field it exercises so the suite reads as a checklist.
	"monitor.dns_missing_target.yaml":          {ErrInvalidValue},
	"monitor.dns_target_leading_dash.yaml":     {ErrInvalidValue},
	"monitor.dns_target_server_prefix.yaml":    {ErrInvalidValue},
	"monitor.dns_target_whitespace.yaml":       {ErrInvalidValue},
	"monitor.dns_blank_target.yaml":            {ErrInvalidValue},
	"monitor.dns_bad_record_type.yaml":         {ErrInvalidValue},
	"monitor.dns_bad_server_dash.yaml":         {ErrInvalidValue},
	"monitor.dns_bad_server_whitespace.yaml":   {ErrInvalidValue},
	"monitor.dns_negative_min_answers.yaml":    {ErrInvalidValue},
	"monitor.dns_non_integer_min_answers.yaml": {ErrInvalidValue},
	"monitor.dns_empty_expect_answers.yaml":    {ErrInvalidValue},
	// TLS field failures likewise all report config.invalid_value, one fixture
	// per rule so the suite reads as a checklist.
	"monitor.tls_missing_target.yaml":       {ErrInvalidValue},
	"monitor.tls_target_scheme.yaml":        {ErrInvalidValue},
	"monitor.tls_target_path.yaml":          {ErrInvalidValue},
	"monitor.tls_target_colon.yaml":         {ErrInvalidValue},
	"monitor.tls_bad_port.yaml":             {ErrInvalidValue},
	"monitor.tls_bad_server_name.yaml":      {ErrInvalidValue},
	"monitor.tls_long_server_name.yaml":     {ErrInvalidValue},
	"monitor.tls_negative_min_days.yaml":    {ErrInvalidValue},
	"monitor.tls_oversized_min_days.yaml":   {ErrInvalidValue},
	"monitor.tls_non_integer_min_days.yaml": {ErrInvalidValue},
	// Header failures report config.invalid_value, one fixture per rule.
	"monitor.http_header_bad_name.yaml":  {ErrInvalidValue},
	"monitor.http_header_bad_value.yaml": {ErrInvalidValue},
}

// TestStructuralErrorsRejectTheConfiguration walks every structural error class
// in testdata/errors: each must produce exactly the expected error id, and a nil
// *Config — a reload is rejected and the last-known-good configuration is kept
// (§4.2, §4.3).
func TestStructuralErrorsRejectTheConfiguration(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join("testdata", "errors"))
	if err != nil {
		t.Fatalf("read testdata/errors: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("testdata/errors holds no fixtures")
	}

	for _, entry := range entries {
		name := entry.Name()
		expected := []string{strings.TrimSuffix(name, ".yaml")}
		if override, ok := errorFixtureExpectations[name]; ok {
			expected = override
		}

		t.Run(name, func(t *testing.T) {
			cfg, diags := Load(filepath.Join("testdata", "errors", name), Options{})
			if cfg != nil {
				t.Fatal("Config must be nil when a structural error is present (§4.2)")
			}
			got := slices.Sorted(slices.Values(errorIDs(diags)))
			want := slices.Sorted(slices.Values(expected))
			if !slices.Equal(got, want) {
				t.Fatalf("error ids = %v, want %v (messages: %v)", got, want, messages(diags.Errors))
			}
			for _, d := range diags.Errors {
				if d.Severity != SeverityError {
					t.Errorf("severity = %q, want error", d.Severity)
				}
				if d.Message == "" {
					t.Error("diagnostic has an empty message")
				}
				// An unknown-field diagnostic deliberately reports no path: a
				// decoder line can point at an anchor definition whose
				// ancestor keys are user-chosen. File and line still locate it.
				if d.Path == "" && d.ID != ErrUnknownField {
					t.Error("diagnostic has an empty path")
				}
				if d.File == "" || d.Line == 0 {
					t.Errorf("diagnostic %+v has no source location", d)
				}
			}
		})
	}
}

// TestHTTPHeaderNamePunctuationAccepted pins the RFC 7230 token class: every
// tchar is legal in a header name, including the punctuation a URL-safe class
// would reject. A horizontal tab in a value is legal too (§5.2).
func TestHTTPHeaderNamePunctuationAccepted(t *testing.T) {
	const src = "monitors:\n" +
		"  - id: api\n" +
		"    type: http\n" +
		"    url: https://example.com/healthz\n" +
		"    headers:\n" +
		"      \"!#$%&'*+-.^_`|~\": ok\n" +
		"      X-Tab: \"a\\tb\"\n"
	cfg, diags := loadString(t, src)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v (messages: %v)", errorIDs(diags), messages(diags.Errors))
	}
	if cfg == nil || len(cfg.Monitors) != 1 || cfg.Monitors[0].HTTP == nil {
		t.Fatalf("monitor with a punctuated header name did not load: %+v", cfg)
	}
	want := map[string]string{
		"!#$%&'*+-.^_`|~": "ok",
		"X-Tab":           "a\tb",
	}
	if got := cfg.Monitors[0].HTTP.Headers; !maps.Equal(got, want) {
		t.Errorf("Headers = %v, want %v", got, want)
	}
}

func messages(diags []Diagnostic) []string {
	out := make([]string, 0, len(diags))
	for _, d := range diags {
		out = append(out, d.Message)
	}
	return out
}

// TestDiagnosticShape checks the fields the CLI and the JSON output key on: the
// index-based path, the resource id, and a file and line that actually name the
// offending field (cli.md).
func TestDiagnosticShape(t *testing.T) {
	const fixture = "testdata/errors/group.unknown_member.yaml"
	_, diags := Load(fixture, Options{})

	d := findDiagnostic(t, diags.Errors, ErrGroupUnknownMember)
	if d.Path != "groups[0].members" {
		t.Errorf("Path = %q, want groups[0].members", d.Path)
	}
	if d.Resource != "edge" {
		t.Errorf("Resource = %q, want the group id", d.Resource)
	}
	if d.File != fixture {
		t.Errorf("File = %q, want %q", d.File, fixture)
	}
	if want := lineOf(t, fixture, "members:"); d.Line != want {
		t.Errorf("Line = %d, want %d (the members: key)", d.Line, want)
	}
	if !strings.Contains(d.Message, "edge-typo") {
		t.Errorf("message %q should name the offending member", d.Message)
	}
}

// lineOf returns the 1-based line number of the first line containing needle.
func lineOf(t *testing.T, path, needle string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, needle) {
			return i + 1
		}
	}
	t.Fatalf("%s has no line containing %q", path, needle)
	return 0
}

// TestStrictDecodingRejectsUnknownFields pins §4.2 step 2: an unknown key is a
// structural error, not a silently ignored key.
func TestStrictDecodingRejectsUnknownFields(t *testing.T) {
	cfg, diags := Load(filepath.Join("testdata", "errors", "config.unknown_field.yaml"), Options{})
	if cfg != nil {
		t.Fatal("Config must be nil for an unknown field")
	}
	d := findDiagnostic(t, diags.Errors, ErrUnknownField)
	if d.Message != "unknown field" {
		t.Errorf("message = %q, want the fixed reason %q", d.Message, "unknown field")
	}
	// No path is reported: a reconstructed path can include user-chosen keys,
	// and an anchor definition can put credential-looking ancestor keys on the
	// decoder's line. The identifier, file and line still locate the field.
	if d.Path != "" {
		t.Errorf("Path = %q, want no path for an unknown field", d.Path)
	}
	if d.File != "testdata/errors/config.unknown_field.yaml" {
		t.Errorf("File = %q", d.File)
	}
	if d.Line != lineOf(t, "testdata/errors/config.unknown_field.yaml", "interval_seconds:") {
		t.Errorf("Line = %d, want the line of the unknown key", d.Line)
	}

	// The same rule at the top level and for an unknown key inside a known
	// section.
	_, diags = loadString(t, `
telemetry:
  full_resolution_days: 7
`)
	if d := findDiagnostic(t, diags.Errors, ErrUnknownField); d.Path != "" {
		t.Errorf("Path = %q, want no path for an unknown field", d.Path)
	}

	_, diags = loadString(t, `
retention:
  full_resolution_days: 7
`)
	if d := findDiagnostic(t, diags.Errors, ErrUnknownField); d.Path != "" {
		t.Errorf("Path = %q, want no path for an unknown field", d.Path)
	}
}

// TestDNSPrefixTargetAndServerRejected pins §5.2 for "+": dig reads a leading
// "+" as an option (+trace, +nssearch, ...), so a value that looks like one is
// refused at load exactly like a leading "-" or "@" and never becomes an
// argument. The diagnostic must not present the prefix as a supported option.
func TestDNSPrefixTargetAndServerRejected(t *testing.T) {
	tests := []struct {
		name string
		src  string
		path string
	}{
		{
			name: "target",
			src: `
monitors:
  - id: resolver
    type: dns
    target: "+trace"
`,
			path: "monitors[0].target",
		},
		{
			name: "server",
			src: `
monitors:
  - id: resolver
    type: dns
    target: example.com
    server: "+nssearch"
`,
			path: "monitors[0].server",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			if cfg != nil {
				t.Fatal("Config must be nil for a dig-option-shaped value")
			}
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if d.Path != tt.path {
				t.Errorf("Path = %q, want %q", d.Path, tt.path)
			}
			if !strings.Contains(d.Message, `must not start with "+"`) {
				t.Errorf("message = %q, want it to reject the leading %q", d.Message, "+")
			}
			for _, wrong := range []string{"valid option", "supported option", "use +"} {
				if strings.Contains(d.Message, wrong) {
					t.Errorf("message = %q must not present %q as a legitimate option", d.Message, wrong)
				}
			}
		})
	}
}

// TestAccessIsSupported pins the Phase 6 change recorded in doc.go: `access:`
// is a supported section now, so it no longer produces
// config.unsupported_section, while an unknown top-level section stays
// config.unknown_field through strict decoding.
func TestAccessIsSupported(t *testing.T) {
	cfg, diags := loadString(t, `
access:
  public_status: true
  tokens:
    - name: alice
      role: admin
      token: literal-token-0123456789abcdef0123

monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`)
	if diags.HasErrors() {
		t.Fatalf("access: is supported since Phase 6, got errors: %v", errorIDs(diags))
	}
	if hasID(errorIDs(diags), ErrUnsupportedSection) {
		t.Error("access: must not be reported as an unsupported section")
	}
	if cfg == nil {
		t.Fatal("Config is nil with no errors")
	}
	if len(cfg.Access.Tokens) != 1 || !cfg.Access.PublicStatus {
		t.Fatalf("Access = %+v, want one token and public status", cfg.Access)
	}

	_, diags = loadString(t, `
retention:
  full_resolution_days: 7
`)
	if !hasID(errorIDs(diags), ErrUnknownField) {
		t.Errorf("unknown top-level section = %v, want %s", errorIDs(diags), ErrUnknownField)
	}
	if hasID(errorIDs(diags), ErrUnsupportedSection) {
		t.Errorf("%s must not be used for an unknown section; strict decoding reports %s", ErrUnsupportedSection, ErrUnknownField)
	}
}

// TestSuppressionUnknownIDIsAnError pins the other half of §4.3's suppression
// rule: a suppression that names nothing is a structural error, so it cannot
// quietly fail to suppress.
func TestSuppressionUnknownIDIsAnError(t *testing.T) {
	cfg, diags := Load(filepath.Join("testdata", "errors", "config.suppression_unknown_id.yaml"), Options{})
	if cfg != nil {
		t.Fatal("Config must be nil")
	}
	d := findDiagnostic(t, diags.Errors, ErrSuppressionUnknownID)
	for _, want := range []string{"stale.not_a_warning", WarnStaleMaxAgeBelowRuntime} {
		if !strings.Contains(d.Message, want) {
			t.Errorf("message %q should mention %q", d.Message, want)
		}
	}
}

// TestPercentageThresholdsRejectedEverywhere pins §6.2: k, T, f and F are
// absolute counts or weights, and a percentage is rejected explicitly — with
// its own id, not as a generic parse failure.
func TestPercentageThresholdsRejectedEverywhere(t *testing.T) {
	const monitors = `
monitors:
  - id: db-a
    type: tcp
    target: 127.0.0.1
    port: 1
  - id: db-b
    type: tcp
    target: 127.0.0.1
    port: 2
`
	tests := []struct {
		name string
		src  string
	}{
		{
			name: "monitor failure_threshold",
			src: `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    failure_threshold: "50%"
`,
		},
		{
			name: "quorum_threshold",
			src: monitors + `
groups:
  - id: q
    policy: quorum
    quorum_threshold: "50%"
    members: [db-a, db-b]
`,
		},
		{
			name: "degraded_floor",
			src: monitors + `
groups:
  - id: q
    policy: quorum
    quorum_threshold: 2
    degraded_floor: "50%"
    members: [db-a, db-b]
`,
		},
		{
			name: "tolerate_degraded",
			src: monitors + `
groups:
  - id: q
    policy: all
    tolerate_degraded: "50%"
    members: [db-a, db-b]
`,
		},
		{
			name: "child weight",
			src: monitors + `
groups:
  - id: w
    policy: weighted
    quorum_threshold: 1
    members: [db-a, db-b]
    weights:
      db-a: "50%"
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			if cfg != nil {
				t.Fatal("Config must be nil for a percentage threshold")
			}
			if got := errorIDs(diags); !slices.Equal(got, []string{ErrThresholdPercentage}) {
				t.Fatalf("errors = %v, want [%s]", got, ErrThresholdPercentage)
			}
		})
	}
}

// TestNoRootRequirement pins §4.3's "a resolved graph with no root is not an
// error". The loader adds no root rule of its own: several disconnected
// components, a monitor in no group, and a group in no group are all accepted,
// and cycles are rejected by cycle detection instead (§6.1).
func TestNoRootRequirement(t *testing.T) {
	cfg, diags := loadFixture(t, "valid/no_root.yaml")
	if len(diags.Warnings) != 0 {
		t.Errorf("warnings = %v, want none", warningIDs(diags))
	}
	for _, d := range append(append([]Diagnostic{}, diags.Errors...), diags.Warnings...) {
		if strings.Contains(strings.ToLower(d.Message), "root") {
			t.Errorf("diagnostic mentions a root requirement: %+v", d)
		}
	}

	// api belongs to no group at all, and `nested` is a group no one references.
	if cfg.MonitorByID["api"] == nil {
		t.Error("a monitor that is in no group must still load")
	}
	nested := cfg.GroupByID["nested"]
	if nested == nil {
		t.Fatal("a group that is in no other group must still load")
	}
	if want := []Member{{ID: "db-cluster", Kind: model.KindGroup, Weight: 1, Enabled: true}}; !slices.Equal(nested.Members, want) {
		t.Errorf("nested.Members = %+v, want %+v", nested.Members, want)
	}
}

// TestSharedMembershipAcrossGroupsIsLegal pins the other half of §6.1: a child
// may have more than one parent, and that is never a duplicate.
func TestSharedMembershipAcrossGroupsIsLegal(t *testing.T) {
	cfg, diags := loadFixture(t, "valid/shared_membership.yaml")
	if len(diags.Errors) != 0 {
		t.Fatalf("errors = %v, want none: shared membership is legal (§6.1)", errorIDs(diags))
	}

	worker := cfg.MonitorByID["worker"]
	if worker == nil {
		t.Fatal("worker was not resolved")
	}
	parents := 0
	for _, g := range cfg.Groups {
		for _, m := range g.Members {
			if m.ID == "worker" {
				parents++
			}
		}
	}
	if parents != 2 {
		t.Errorf("worker has %d parents, want 2", parents)
	}
	// The same child in two groups still resolves to the same value: the
	// evaluator receives identical inputs for both parents (§6.5).
	if cfg.GroupByID["web"].Members[1].Kind != cfg.GroupByID["batch"].Members[0].Kind {
		t.Error("a shared child resolved differently in two parents")
	}
}

// TestDuplicateMembershipInOneGroupIsRejected is the counterpart of the test
// above, called out separately because the two rules sit next to each other in
// §6.1 and are easy to conflate.
func TestDuplicateMembershipInOneGroupIsRejected(t *testing.T) {
	src := `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
groups:
  - id: web
    policy: all
    members: [api, api]
`
	cfg, diags := loadString(t, src)
	if cfg != nil {
		t.Fatal("Config must be nil")
	}
	if got := errorIDs(diags); !slices.Equal(got, []string{ErrGroupDuplicateMember}) {
		t.Fatalf("errors = %v, want [%s]", got, ErrGroupDuplicateMember)
	}
}

// TestCycleDetectionCoversEveryPolicy pins §6.1: the graph is acyclic for all
// four policies, so a cycle is rejected whichever policy the group declares.
func TestCycleDetectionCoversEveryPolicy(t *testing.T) {
	for _, policy := range []string{"all", "any", "quorum", "weighted"} {
		t.Run(policy, func(t *testing.T) {
			src := `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
groups:
  - id: left
    policy: ` + policy + `
    members: [right]
  - id: right
    policy: ` + policy + `
    members: [left]
`
			if policy == "quorum" {
				src = strings.Replace(src, "policy: quorum", "policy: quorum\n    quorum_threshold: 1", 2)
			}
			if policy == "weighted" {
				src = strings.Replace(src, "policy: weighted", "policy: weighted\n    quorum_threshold: 1", 2)
			}
			cfg, diags := loadString(t, src)
			if cfg != nil {
				t.Fatal("Config must be nil for a cyclic graph")
			}
			if !hasID(errorIDs(diags), ErrGroupCycle) {
				t.Fatalf("errors = %v, want %s", errorIDs(diags), ErrGroupCycle)
			}
		})
	}
}

// TestCycleThroughDisabledGroupIsRejected: disabling a resource is a runtime
// flag, not a way to make a cycle acceptable.
func TestCycleThroughDisabledGroupIsRejected(t *testing.T) {
	_, diags := loadString(t, `
groups:
  - id: left
    policy: all
    enabled: false
    members: [right]
  - id: right
    policy: all
    members: [left]
`)
	if !hasID(errorIDs(diags), ErrGroupCycle) {
		t.Fatalf("errors = %v, want %s", errorIDs(diags), ErrGroupCycle)
	}
}

// TestMalformedScalarsAreStructuralErrors covers the values that are not a
// threshold problem and not an unknown key: the config.invalid_value class.
func TestMalformedScalarsAreStructuralErrors(t *testing.T) {
	tests := []struct {
		name   string
		src    string
		expect string // substring of the message
	}{
		{
			name: "interval is a sequence",
			src: `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    interval: [30]
`,
			expect: "interval must be a duration",
		},
		{
			name: "zero interval",
			src: `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    interval: 0s
`,
			expect: "interval must be between 1s and 24h",
		},
		{
			name: "http without a url",
			src: `
monitors:
  - id: api
    type: http
`,
			expect: "requires url",
		},
		{
			name: "tcp without a port",
			src: `
monitors:
  - id: db
    type: tcp
    target: 127.0.0.1
`,
			expect: "requires port",
		},
		{
			name: "port out of range",
			src: `
monitors:
  - id: db
    type: tcp
    target: 127.0.0.1
    port: 70000
`,
			expect: "port must be between 1 and 65535",
		},
		{
			name: "icmp without a target",
			src: `
monitors:
  - id: probe
    type: icmp
`,
			expect: "requires target",
		},
		{
			name: "script without a command",
			src: `
monitors:
  - id: backup
    type: script
`,
			expect: "requires command",
		},
		{
			name: "negative max_age",
			src: `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    max_age: -1s
`,
			expect: "must not be negative",
		},
		{
			name: "unknown rich_metadata kind",
			src: `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    rich_metadata: prometheus
`,
			expect: "unknown rich_metadata",
		},
		{
			name: "monitor without an id",
			src: `
monitors:
  - type: http
    url: https://example.com/healthz
`,
			expect: "monitor id is required",
		},
		{
			name: "group without a policy",
			src: `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
groups:
  - id: web
    members: [api]
`,
			expect: "policy is required",
		},
		{
			name: "negative tolerate_degraded",
			src: `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
groups:
  - id: web
    policy: all
    tolerate_degraded: -1
    members: [api]
`,
			expect: "must not be negative",
		},
		{
			name: "weight for a non-member",
			src: `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
  - id: other
    type: http
    url: https://example.org/healthz
groups:
  - id: web
    policy: weighted
    quorum_threshold: 1
    members: [api]
    weights:
      other: 2
`,
			expect: "not a member of this group",
		},
		{
			name: "invalid yaml syntax",
			src: `
monitors: [
`,
			expect: "invalid YAML",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			if cfg != nil {
				t.Fatal("Config must be nil for a malformed value")
			}
			if !diags.HasErrors() {
				t.Fatal("no errors reported")
			}
			found := false
			for _, d := range diags.Errors {
				if strings.Contains(d.Message, tt.expect) {
					found = true
				}
			}
			if !found {
				t.Errorf("no message contains %q; got %v", tt.expect, messages(diags.Errors))
			}
		})
	}
}

// TestGroupThresholdBounds covers the remaining §6.2.1 arithmetic: k relative to
// the enabled member count, f relative to k, and a required threshold that is
// missing.
func TestGroupThresholdBounds(t *testing.T) {
	const monitors = `
monitors:
  - id: a
    type: tcp
    target: 127.0.0.1
    port: 1
  - id: b
    type: tcp
    target: 127.0.0.1
    port: 2
`
	tests := []struct {
		name       string
		src        string
		wantErrors []string
	}{
		{
			name: "quorum k above the enabled members",
			src: monitors + `
groups:
  - id: q
    policy: quorum
    quorum_threshold: 3
    members: [a, b]
`,
			wantErrors: []string{ErrThresholdOutOfBounds},
		},
		{
			name: "quorum k below one",
			src: monitors + `
groups:
  - id: q
    policy: quorum
    quorum_threshold: 0
    members: [a, b]
`,
			wantErrors: []string{ErrThresholdOutOfBounds},
		},
		{
			name: "quorum floor above k",
			src: monitors + `
groups:
  - id: q
    policy: quorum
    quorum_threshold: 2
    degraded_floor: 3
    members: [a, b]
`,
			wantErrors: []string{ErrThresholdOutOfBounds},
		},
		{
			name: "quorum without k",
			src: monitors + `
groups:
  - id: q
    policy: quorum
    members: [a, b]
`,
			wantErrors: []string{ErrThresholdOutOfBounds},
		},
		{
			name: "weighted without T",
			src: monitors + `
groups:
  - id: w
    policy: weighted
    members: [a, b]
`,
			wantErrors: []string{ErrThresholdOutOfBounds},
		},
		{
			name: "weighted T above the total weight",
			src: monitors + `
groups:
  - id: w
    policy: weighted
    quorum_threshold: 5
    members: [a, b]
`,
			wantErrors: []string{ErrThresholdOutOfBounds},
		},
		{
			name: "weighted T equal to the total weight is accepted",
			src: monitors + `
groups:
  - id: w
    policy: weighted
    quorum_threshold: 2
    members: [a, b]
`,
			wantErrors: nil,
		},
		{
			name: "any floor above the enabled members",
			src: monitors + `
groups:
  - id: y
    policy: any
    degraded_floor: 3
    members: [a, b]
`,
			wantErrors: []string{ErrThresholdOutOfBounds},
		},
		{
			name: "all floor above the enabled members",
			src: monitors + `
groups:
  - id: l
    policy: all
    degraded_floor: 5
    members: [a, b]
`,
			wantErrors: []string{ErrThresholdOutOfBounds},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			got := slices.Sorted(slices.Values(errorIDs(diags)))
			want := slices.Sorted(slices.Values(tt.wantErrors))
			if !slices.Equal(got, want) {
				t.Fatalf("errors = %v, want %v (%v)", got, want, messages(diags.Errors))
			}
			if len(tt.wantErrors) == 0 && cfg == nil {
				t.Fatal("Config is nil with no errors reported")
			}
		})
	}
}

// TestHysteresisBounds pins §5.4.2 on both counters.
func TestHysteresisBounds(t *testing.T) {
	for _, tc := range []struct {
		src    string
		errors int
	}{
		{"failure_threshold: 0", 1},
		{"failure_threshold: 1", 0},
		{"failure_threshold: 10", 0},
		{"failure_threshold: 11", 1},
		{"recovery_threshold: 0", 1},
		{"recovery_threshold: 10", 0},
		{"recovery_threshold: 11", 1},
	} {
		t.Run(tc.src, func(t *testing.T) {
			cfg, diags := loadString(t, `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    `+tc.src+`
`)
			if len(diags.Errors) != tc.errors {
				t.Fatalf("errors = %v, want %d", errorIDs(diags), tc.errors)
			}
			if tc.errors == 0 && cfg == nil {
				t.Fatal("Config is nil with no errors")
			}
		})
	}
}

// TestResolvedGroupFields checks the values the evaluator and `risu probe`
// depend on, on the widest fixture.
func TestResolvedGroupFields(t *testing.T) {
	cfg, _ := loadFixture(t, "valid/all_policies.yaml")

	tests := []struct {
		id       string
		policy   model.Policy
		quorum   int
		floor    int
		tolerate *int
		members  []string
	}{
		// db-c is disabled, so db-cluster has two enabled members and a derived
		// quorum of 2 (§6.2.1). The member list still contains the disabled
		// child: it is EXCLUDED at evaluation time, not absent from the
		// configuration (§5.4.5).
		{id: "db-cluster", policy: model.PolicyAny, quorum: 2, floor: 1, members: []string{"db-a", "db-b", "db-c"}},
		{id: "db-quorum", policy: model.PolicyQuorum, quorum: 2, floor: 1, members: []string{"db-a", "db-b", "db-c"}},
		{id: "weighted-stack", policy: model.PolicyWeighted, quorum: 3, floor: 2, members: []string{"db-a", "db-b"}},
		{id: "web-stack", policy: model.PolicyAll, quorum: 6, floor: 6, tolerate: ptr(0),
			members: []string{"api", "db-cluster", "db-quorum", "weighted-stack", "nightly-backup", "icmp-edge"}},
	}

	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			g := cfg.GroupByID[tt.id]
			if g == nil {
				t.Fatalf("group %s was not resolved", tt.id)
			}
			if g.Policy != tt.policy {
				t.Errorf("Policy = %q, want %q", g.Policy, tt.policy)
			}
			if g.QuorumThreshold != tt.quorum {
				t.Errorf("QuorumThreshold = %d, want %d", g.QuorumThreshold, tt.quorum)
			}
			if g.DegradedFloor != tt.floor {
				t.Errorf("DegradedFloor = %d, want %d", g.DegradedFloor, tt.floor)
			}
			switch {
			case tt.tolerate == nil && g.TolerateDegraded != nil:
				t.Errorf("TolerateDegraded = %d, want nil (unlimited)", *g.TolerateDegraded)
			case tt.tolerate != nil && (g.TolerateDegraded == nil || *g.TolerateDegraded != *tt.tolerate):
				t.Errorf("TolerateDegraded = %v, want %d", g.TolerateDegraded, *tt.tolerate)
			}
			if got := memberIDs(g.Members); !slices.Equal(got, tt.members) {
				t.Errorf("Members = %v, want %v", got, tt.members)
			}
		})
	}

	// Kind is resolved, so the evaluator never has to guess.
	if kind := cfg.GroupByID["web-stack"].Members[1].Kind; kind != model.KindGroup {
		t.Errorf("nested member kind = %q, want group", kind)
	}
	if kind := cfg.GroupByID["web-stack"].Members[0].Kind; kind != model.KindMonitor {
		t.Errorf("monitor member kind = %q, want monitor", kind)
	}
	// Configured weights resolve onto the member, with 1 as the unset default.
	if w := cfg.GroupByID["weighted-stack"].Members[0].Weight; w != 2 {
		t.Errorf("db-a weight = %d, want 2 from the weights map", w)
	}
	if w := cfg.GroupByID["weighted-stack"].Members[1].Weight; w != 1 {
		t.Errorf("db-b weight = %d, want 1", w)
	}
	if w := cfg.GroupByID["db-quorum"].Members[0].Weight; w != 1 {
		t.Errorf("weight outside a weighted group = %d, want the default 1", w)
	}
}

func memberIDs(ms []Member) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.ID)
	}
	return out
}

func ptr[T any](v T) *T { return &v }

// TestDiagnosticsAreAttributedToTheFileTheyCameFrom: after merging, an index
// says nothing about which file an entry came from, so the loader attributes
// each diagnostic while it still knows (cli.md: a file location where one is
// known).
func TestDiagnosticsAreAttributedToTheFileTheyCameFrom(t *testing.T) {
	const broken = "testdata/merge_errors/20-broken.yaml"
	cfg, diags := Load("testdata/merge_errors", Options{})
	if cfg != nil {
		t.Fatal("Config must be nil: the fixture has an unresolvable member")
	}
	d := findDiagnostic(t, diags.Errors, ErrGroupUnknownMember)
	if d.File != broken {
		t.Fatalf("File = %q, want %q", d.File, broken)
	}
	if want := lineOf(t, broken, "members:"); d.Line != want {
		t.Errorf("Line = %d, want %d", d.Line, want)
	}
}

// TestResolvedMonitorTypeBlocks checks that every type's block survives
// resolution with the fields the spec names (§5.1, §5.2).
func TestResolvedMonitorTypeBlocks(t *testing.T) {
	cfg, _ := loadFixture(t, "valid/all_policies.yaml")

	api := cfg.MonitorByID["api"]
	if api.HTTP == nil || api.HTTP.Method != "GET" || api.HTTP.URL != "https://example.com/healthz" {
		t.Errorf("api.HTTP = %+v", api.HTTP)
	}
	if !slices.Equal(api.HTTP.ExpectStatus, []Range{{200, 200}, {204, 204}}) || api.HTTP.ExpectBody != "ok" {
		t.Errorf("api assertions = %+v", api.HTTP)
	}
	if got := api.HTTP.Headers["X-Probe"]; got != "risu" {
		t.Errorf("api headers = %v", api.HTTP.Headers)
	}
	if !api.Published || api.RichMetadata != RichMetadataJSON {
		t.Errorf("api Published=%v RichMetadata=%q", api.Published, api.RichMetadata)
	}
	if api.MaxAge != 2*time.Minute {
		t.Errorf("api.MaxAge = %s, want the global 2m default", api.MaxAge)
	}

	if db := cfg.MonitorByID["db-a"]; db.TCP == nil || db.TCP.Target != "10.0.0.9" || db.TCP.Port != 5432 {
		t.Errorf("db-a.TCP = %+v", db.TCP)
	}
	if dbc := cfg.MonitorByID["db-c"]; dbc.Enabled {
		t.Error("db-c must be disabled")
	}
	if backup := cfg.MonitorByID["nightly-backup"]; backup.Script == nil ||
		backup.Script.Command != "sh" || !slices.Equal(backup.Script.Args, []string{"-c", "exit 0"}) {
		t.Errorf("nightly-backup.Script = %+v", backup.Script)
	} else if backup.Interval != 24*time.Hour || backup.MaxAge != 48*time.Hour {
		t.Errorf("nightly-backup interval/max_age = %s/%s", backup.Interval, backup.MaxAge)
	}
	icmp := cfg.MonitorByID["icmp-edge"]
	if icmp.ICMP == nil || icmp.ICMP.Count != 4 || icmp.ICMP.Dialect != DialectIPUtils {
		t.Errorf("icmp-edge.ICMP = %+v", icmp.ICMP)
	}
	if icmp.RichMetadata != RichMetadataICMP {
		t.Errorf("icmp-edge.RichMetadata = %q", icmp.RichMetadata)
	}

	dns := cfg.MonitorByID["dns-edge"]
	if dns.DNS == nil || dns.DNS.Target != "example.com" || dns.DNS.RecordType != "AAAA" ||
		dns.DNS.Server != "1.1.1.1" || dns.DNS.ExpectRCode != "NOERROR" ||
		!slices.Equal(dns.DNS.ExpectAnswers, []string{"2606:4700:4700::1111"}) || dns.DNS.MinAnswers != 2 {
		t.Errorf("dns-edge.DNS = %+v", dns.DNS)
	}
	if dns.RichMetadata != RichMetadataDNS {
		t.Errorf("dns-edge.RichMetadata = %q", dns.RichMetadata)
	}
	defaults := cfg.MonitorByID["dns-defaults"]
	if defaults.DNS == nil || defaults.DNS.RecordType != DefaultDNSRecordType ||
		defaults.DNS.ExpectRCode != DefaultDNSExpectRCode ||
		defaults.DNS.MinAnswers != DefaultDNSMinAnswers || defaults.DNS.Server != "" {
		t.Errorf("dns-defaults.DNS = %+v, want the omitted-key defaults", defaults.DNS)
	}

	tlsEdge := cfg.MonitorByID["tls-edge"]
	if tlsEdge.TLS == nil || tlsEdge.TLS.Target != "api.example.com" || tlsEdge.TLS.Port != 8443 ||
		tlsEdge.TLS.ServerName != "api.internal.example.com" || tlsEdge.TLS.MinDays != 30 {
		t.Errorf("tls-edge.TLS = %+v", tlsEdge.TLS)
	}
	if tlsEdge.RichMetadata != RichMetadataTLS {
		t.Errorf("tls-edge.RichMetadata = %q", tlsEdge.RichMetadata)
	}
	tlsDefaults := cfg.MonitorByID["tls-defaults"]
	if tlsDefaults.TLS == nil || tlsDefaults.TLS.Target != "192.0.2.10" ||
		tlsDefaults.TLS.Port != DefaultTLSPort || tlsDefaults.TLS.ServerName != "192.0.2.10" ||
		tlsDefaults.TLS.MinDays != DefaultTLSMinDays {
		t.Errorf("tls-defaults.TLS = %+v, want the omitted-key defaults", tlsDefaults.TLS)
	}

	push := cfg.MonitorByID["backup-push"]
	if push.Push == nil || push.Type != MonitorTypePush {
		t.Fatalf("backup-push.Push = %+v, want the push block", push.Push)
	}
	if got := push.Push.Token.Source; got != SecretSourceLiteral {
		t.Errorf("backup-push token source = %q, want literal", got)
	}
	if utf8.RuneCountInString(push.Push.Token.Secret) < MinPushTokenLength {
		t.Errorf("backup-push token = %d characters, want at least %d",
			utf8.RuneCountInString(push.Push.Token.Secret), MinPushTokenLength)
	}
	if !slices.Equal(push.Push.Extract, []string{"msg", "ping"}) {
		t.Errorf("backup-push extract = %v, want [msg ping]", push.Push.Extract)
	}
	// The global defaults.max_age (2m) applies before the push-specific
	// interval + 1h fallback, so this fixture sets max_age explicitly. The
	// fallback is asserted in TestPushExtractSemantics, where no global
	// default exists.
	if push.Interval != time.Hour || push.MaxAge != 2*time.Hour {
		t.Errorf("backup-push interval/max_age = %s/%s, want 1h/2h", push.Interval, push.MaxAge)
	}
}

// TestDNSResolveTrimsTarget: surrounding whitespace is not part of the name, so
// a valid target is stored trimmed; whitespace inside it is a structural error.
func TestDNSResolveTrimsTarget(t *testing.T) {
	cfg, diags := loadString(t, `
monitors:
  - id: resolver
    type: dns
    target: "  example.com  "
`)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if got := cfg.MonitorByID["resolver"].DNS.Target; got != "example.com" {
		t.Errorf("DNS.Target = %q, want the trimmed name", got)
	}
}

// TestTLSResolveTrimsNames: surrounding whitespace is not part of a name, so a
// valid target and server_name are stored trimmed; whitespace inside either is a
// structural error.
func TestTLSResolveTrimsNames(t *testing.T) {
	cfg, diags := loadString(t, `
monitors:
  - id: cert
    type: tls
    target: "  api.example.com  "
    server_name: "  api.internal.example.com  "
`)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	tls := cfg.MonitorByID["cert"].TLS
	if tls == nil || tls.Target != "api.example.com" || tls.ServerName != "api.internal.example.com" {
		t.Errorf("TLS = %+v, want the trimmed names", tls)
	}
}

// TestTLSResolveIPv6Targets: an IPv6 literal is an IP target, so its colons are
// not a host:port mix-up. The checker strips brackets and derives the
// verification name from Target, so the resolved pair matches that contract.
func TestTLSResolveIPv6Targets(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{"bare", `
monitors:
  - id: cert
    type: tls
    target: 2001:db8::1
`},
		{"bracketed", `
monitors:
  - id: cert
    type: tls
    target: "[2001:db8::1]"
`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			tls := cfg.MonitorByID["cert"].TLS
			if tls == nil || tls.Target != "2001:db8::1" || tls.ServerName != "" {
				t.Errorf("TLS = %+v, want target 2001:db8::1 and an empty server_name", tls)
			}
			if tls.Port != DefaultTLSPort || tls.MinDays != DefaultTLSMinDays {
				t.Errorf("TLS defaults = %+v, want port %d and min_days %d", tls, DefaultTLSPort, DefaultTLSMinDays)
			}
		})
	}
}

// TestTLSResolveRejectsHostPortTarget: a colon that is not part of a valid IPv6
// address is a host:port mix-up, not a usable target.
func TestTLSResolveRejectsHostPortTarget(t *testing.T) {
	_, diags := loadString(t, `
monitors:
  - id: cert
    type: tls
    target: "api.example.com:443"
`)
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if !strings.Contains(d.Message, "scheme, path or port") {
		t.Errorf("message = %q, want it to name the scheme/path/port rule", d.Message)
	}
}

// TestTLSResolveRejectsBackslashTarget: check.parseTCPTarget rejects a
// backslash in a host, so the loader must reject it too; otherwise the monitor
// loads and every check reports config_error.
func TestTLSResolveRejectsBackslashTarget(t *testing.T) {
	_, diags := loadString(t, `
monitors:
  - id: cert
    type: tls
    target: "api\\example.com"
`)
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if !strings.Contains(d.Message, "backslash") {
		t.Errorf("message = %q, want it to name the backslash rule", d.Message)
	}
}

// TestTLSDiagnosticsDoNotEchoConfiguredValue pins §5.2's redaction rule: the
// target and server_name refusals name the field and the rule, never the
// configured value. A signed URL pasted into `target` therefore cannot reach a
// reload log verbatim. Path, resource and line stay for local diagnosis.
func TestTLSDiagnosticsDoNotEchoConfiguredValue(t *testing.T) {
	const (
		signedURL  = "https://user:sekrit@secret-host.example/path?token=SEKRIT"
		secretName = "user:sekrit@secret-host.example/path?token=SEKRIT"
	)
	tests := []struct {
		name    string
		src     string
		field   string
		rule    string
		secrets []string
	}{
		{
			name: "target signed URL",
			src: `
monitors:
  - id: cert
    type: tls
    target: "` + signedURL + `"
`,
			field:   "target",
			rule:    "scheme, path or backslash",
			secrets: []string{"SEKRIT", "sekrit", "secret-host.example", "token=", "https://"},
		},
		{
			name: "target whitespace",
			src: `
monitors:
  - id: cert
    type: tls
    target: "api sekrit.example"
`,
			field:   "target",
			rule:    "whitespace",
			secrets: []string{"sekrit.example", "api sekrit"},
		},
		{
			name: "target leading option or userinfo",
			src: `
monitors:
  - id: cert
    type: tls
    target: "-sekrit.example"
`,
			field:   "target",
			rule:    "not an option",
			secrets: []string{"sekrit.example"},
		},
		{
			name: "server_name signed URL",
			src: `
monitors:
  - id: cert
    type: tls
    target: api.example.com
    server_name: "` + secretName + `"
`,
			field:   "server_name",
			rule:    "scheme, path or port",
			secrets: []string{"SEKRIT", "sekrit", "secret-host.example", "token=", "https://"},
		},
		{
			name: "server_name whitespace",
			src: `
monitors:
  - id: cert
    type: tls
    target: api.example.com
    server_name: "api sekrit.example"
`,
			field:   "server_name",
			rule:    "whitespace",
			secrets: []string{"sekrit.example", "api sekrit"},
		},
		{
			name: "server_name leading dash",
			src: `
monitors:
  - id: cert
    type: tls
    target: api.example.com
    server_name: "-sekrit.example"
`,
			field:   "server_name",
			rule:    "not start with",
			secrets: []string{"sekrit.example"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, diags := loadString(t, tt.src)
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if !strings.Contains(d.Message, tt.field) {
				t.Errorf("message = %q, want it to name %q", d.Message, tt.field)
			}
			if !strings.Contains(d.Message, tt.rule) {
				t.Errorf("message = %q, want it to name %q", d.Message, tt.rule)
			}
			for _, secret := range tt.secrets {
				if strings.Contains(d.Message, secret) {
					t.Errorf("message = %q echoes the configured value fragment %q", d.Message, secret)
				}
			}
			if d.Path == "" || d.Resource != "cert" || d.Line == 0 {
				t.Errorf("diagnostic = %+v, want the field path, resource and line kept", d)
			}
		})
	}
}

// TestNameDefaultsToID: §4.4 makes the id the stable identity and the name
// presentation, so an omitted name is not an error.
func TestNameDefaultsToID(t *testing.T) {
	cfg, diags := loadString(t, `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`)
	if diags.HasErrors() {
		t.Fatalf("errors: %v", errorIDs(diags))
	}
	if got := cfg.MonitorByID["api"].Name; got != "api" {
		t.Errorf("Name = %q, want the id", got)
	}
}

// TestRisuBlockIsOptional: the `risu:` block is optional, and so is every key
// in it. `concurrency` and `script_concurrency` resolve to their §3.1 defaults;
// `listen`, `data_dir` and `timezone` have no spec default and stay empty rather
// than being invented.
func TestRisuBlockIsOptional(t *testing.T) {
	cfg, diags := loadFixture(t, "valid/no_risu.yaml")
	if diags.HasErrors() {
		t.Fatalf("errors: %v", errorIDs(diags))
	}
	if cfg.Risu.Name != "" || cfg.Risu.Listen != "" || cfg.Risu.DataDir != "" || cfg.Risu.Timezone != "" {
		t.Errorf("Risu = %+v, want the keys with no spec default to stay empty", cfg.Risu)
	}
	if cfg.Risu.Concurrency != DefaultConcurrency || cfg.Risu.ScriptConcurrency != DefaultScriptConcurrency {
		t.Errorf("Risu = %+v, want the §3.1 defaults %d/%d",
			cfg.Risu, DefaultConcurrency, DefaultScriptConcurrency)
	}
	// The no-risu fixture also drives the raw==nil branch of resolveRisu: the
	// grace must default there too, not only when a `risu:` block exists.
	if cfg.Risu.OverdueGrace != DefaultOverdueGrace {
		t.Errorf("Risu.OverdueGrace = %s, want DefaultOverdueGrace (%s) with no risu block",
			cfg.Risu.OverdueGrace, DefaultOverdueGrace)
	}
}
