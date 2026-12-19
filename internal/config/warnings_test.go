package config

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// warningFixtures maps each fixture under testdata/warnings to the warning it
// must produce. Every §4.3 warning identifier appears here, which is what makes
// the set of six checkable: a new warning id in the code without a fixture
// fails TestEveryWarningIDHasAFixture.
var warningFixtures = map[string]string{
	"stale.max_age_below_runtime.yaml":   WarnStaleMaxAgeBelowRuntime,
	"stale.long_unknown_window.yaml":     WarnStaleLongUnknownWindow,
	"quorum.no_redundancy_headroom.yaml": WarnQuorumNoRedundancy,
	"any.no_failover_headroom.yaml":      WarnAnyNoFailoverHeadroom,
	"exec.missing_dependency.yaml":       WarnExecMissingDependency,
	"icmp.unknown_ping_dialect.yaml":     WarnICMPUnknownDialect,
	"push.interval_not_set.yaml":         WarnPushIntervalNotSet,
}

// TestWarningsAcceptTheConfiguration walks one targeted fixture per warning id.
// A warning never rejects the configuration: Config is non-nil and the warning
// is recorded (§4.2, §4.3).
func TestWarningsAcceptTheConfiguration(t *testing.T) {
	for fixture, want := range warningFixtures {
		t.Run(fixture, func(t *testing.T) {
			cfg, diags := loadFixture(t, "warnings/"+fixture)
			if cfg == nil {
				t.Fatal("Config is nil for a warning-only configuration")
			}
			if got := warningIDs(diags); !hasID(got, want) {
				t.Fatalf("warnings = %v, want %s", got, want)
			}
			d := findDiagnostic(t, diags.Warnings, want)
			if d.Severity != SeverityWarning {
				t.Errorf("severity = %q, want warning", d.Severity)
			}
			if d.Suppressed {
				t.Error("warning is suppressed without a warnings.suppressed entry")
			}
			if d.Resource == "" {
				t.Error("warning does not name its resource")
			}
			if !strings.HasPrefix(d.Path, "monitors[") && !strings.HasPrefix(d.Path, "groups[") {
				t.Errorf("Path = %q, want a monitors[i]/groups[i] path", d.Path)
			}
			if d.File == "" || d.Line == 0 {
				t.Errorf("warning %+v has no source location", d)
			}
			if d.NodeLevel {
				t.Errorf("NodeLevel = true for %s, want false: only the loopback-resolver warning is node-level", want)
			}
		})
	}
}

// TestEveryWarningIDHasAFixture keeps the warning table honest: the ids the
// package exports are exactly the ids the fixtures exercise.
func TestEveryWarningIDHasAFixture(t *testing.T) {
	if len(WarningIDs()) != 7 {
		t.Fatalf("WarningIDs() = %v, want the seven ids this phase defines", WarningIDs())
	}
	for _, id := range WarningIDs() {
		if id == "" {
			t.Error("empty warning id")
		}
		covered := false
		for _, fixtureID := range warningFixtures {
			if fixtureID == id {
				covered = true
			}
		}
		if !covered {
			t.Errorf("warning id %q has no fixture", id)
		}
	}
	for fixture, id := range warningFixtures {
		if !IsKnownWarningID(id) {
			t.Errorf("fixture %s expects %q, which is not a known warning id", fixture, id)
		}
	}
}

// TestUnknownWarningIDsAreRejected pins that the set is closed: an id that is
// not a known warning cannot be suppressed.
func TestUnknownWarningIDsAreRejected(t *testing.T) {
	for _, id := range []string{"", "stale.", "exec.missing_dependencies", "Stale.long_unknown_window"} {
		if IsKnownWarningID(id) {
			t.Errorf("IsKnownWarningID(%q) = true, want false", id)
		}
	}
}

// TestSuppressionFlagsButKeepsTheWarning pins §4.3: a suppressed warning is
// recorded and flagged, never hidden — in text and in JSON alike.
func TestSuppressionFlagsButKeepsTheWarning(t *testing.T) {
	src := `
warnings:
  suppressed: [stale.long_unknown_window, quorum.no_redundancy_headroom]
monitors:
  - id: weekly-audit
    type: http
    url: https://example.com/audit
    interval: 1h
    timeout: 10s
    max_age: 25h
  - id: db-a
    type: tcp
    target: 127.0.0.1
    port: 1
  - id: db-b
    type: tcp
    target: 127.0.0.1
    port: 2
groups:
  - id: db-cluster
    policy: quorum
    quorum_threshold: 2
    members: [db-a, db-b]
`
	cfg, diags := loadString(t, src)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if cfg == nil {
		t.Fatal("Config is nil")
	}
	if !slices.Equal(cfg.SuppressedWarnings, []string{WarnStaleLongUnknownWindow, WarnQuorumNoRedundancy}) {
		t.Errorf("SuppressedWarnings = %v", cfg.SuppressedWarnings)
	}

	// Both warnings are still present, and still reported.
	for _, id := range []string{WarnStaleLongUnknownWindow, WarnQuorumNoRedundancy} {
		d := findDiagnostic(t, diags.Warnings, id)
		if !d.Suppressed {
			t.Errorf("warning %s = %+v, want Suppressed true", id, d)
		}
	}
	if n := diags.SuppressedWarnings(); n != 2 {
		t.Errorf("SuppressedWarnings() = %d, want 2", n)
	}
	if len(diags.Warnings) != 2 {
		t.Errorf("warnings = %v, want both warnings still present", warningIDs(diags))
	}

	// An unsuppressed run of the same configuration is unaffected: the warning
	// is emitted either way, only the flag differs.
	_, plain := loadString(t, `
monitors:
  - id: weekly-audit
    type: http
    url: https://example.com/audit
    interval: 1h
    timeout: 10s
    max_age: 25h
`)
	d := findDiagnostic(t, plain.Warnings, WarnStaleLongUnknownWindow)
	if d.Suppressed {
		t.Error("a warning without a suppression entry must not be flagged suppressed")
	}
}

// TestSuppressedWarningSurvivesAStructuralError: warnings are reported
// alongside errors, which is what lets one `risu config validate` run show both
// (cli.md).
func TestSuppressedWarningSurvivesAStructuralError(t *testing.T) {
	src := `
warnings:
  suppressed: [stale.long_unknown_window]
monitors:
  - id: weekly-audit
    type: http
    url: https://example.com/audit
    interval: 1h
    timeout: 10s
    max_age: 25h
  - id: broken
    type: http
groups:
  - id: web
    policy: all
    members: [ghost]
`
	cfg, diags := loadString(t, src)
	if cfg != nil {
		t.Fatal("Config must be nil: the fixture has structural errors")
	}
	if !diags.HasErrors() {
		t.Fatal("no errors reported")
	}
	d := findDiagnostic(t, diags.Warnings, WarnStaleLongUnknownWindow)
	if !d.Suppressed {
		t.Errorf("warning = %+v, want it recorded and flagged", d)
	}
}

// TestStaleBoundaries pins the two staleness boundaries at exactly the value
// where the spec stops firing (§4.3, §5.4.4):
//
//	max_age < interval + timeout   warns; equal does not
//	max_age > 24h                  warns; equal does not
func TestStaleBoundaries(t *testing.T) {
	tests := []struct {
		name     string
		maxAge   string
		wantWarn []string
		why      string
	}{
		{
			name:   "just below interval+timeout",
			maxAge: "39s",
			wantWarn: []string{
				WarnStaleMaxAgeBelowRuntime,
			},
			why: "40s is interval 30s + timeout 10s; a check may expire before it completes",
		},
		{
			name:     "exactly interval+timeout",
			maxAge:   "40s",
			wantWarn: nil,
			why:      "the boundary is strict: max_age must be *below* interval+timeout to warn",
		},
		{
			name:     "exactly 24h",
			maxAge:   "24h",
			wantWarn: nil,
			why:      "the boundary is strict: max_age must be *above* 24h to warn",
		},
		{
			name:     "one second above 24h",
			maxAge:   "24h1s",
			wantWarn: []string{WarnStaleLongUnknownWindow},
		},
		{
			name:     "both warnings at once",
			maxAge:   "48h",
			wantWarn: []string{WarnStaleLongUnknownWindow},
			why:      "48h is above 24h but not below interval+timeout",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    interval: 30s
    timeout: 10s
    max_age: `+tt.maxAge+`
`)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			got := slices.Sorted(slices.Values(warningIDs(diags)))
			want := slices.Sorted(slices.Values(tt.wantWarn))
			if !slices.Equal(got, want) {
				t.Fatalf("warnings = %v, want %v (%s)", got, want, tt.why)
			}
			if wantMaxAge, err := time.ParseDuration(tt.maxAge); err != nil {
				t.Fatal(err)
			} else if cfg.MonitorByID["api"].MaxAge != wantMaxAge {
				t.Errorf("MaxAge = %s, want %s", cfg.MonitorByID["api"].MaxAge, wantMaxAge)
			}
		})
	}
}

// TestMaxAgeBelowRuntimeUsesEffectiveValues: the comparison is between the
// monitor's *effective* interval, timeout and max_age, including the global
// defaults (§5.4.4).
func TestMaxAgeBelowRuntimeUsesEffectiveValues(t *testing.T) {
	_, diags := loadString(t, `
defaults:
  interval: 5m
  timeout: 30s
  max_age: 2m
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`)
	if !hasID(warningIDs(diags), WarnStaleMaxAgeBelowRuntime) {
		t.Fatalf("warnings = %v, want %s (2m < 5m + 30s)", warningIDs(diags), WarnStaleMaxAgeBelowRuntime)
	}
}

// TestExecMissingDependencyMessage pins the message shape cli.md renders, for
// both the not-found and the not-executable case.
func TestExecMissingDependencyMessage(t *testing.T) {
	_, diags := loadString(t, `
monitors:
  - id: nag
    type: script
    command: /opt/risu/checks/nag.sh
`)
	d := findDiagnostic(t, diags.Warnings, WarnExecMissingDependency)
	if want := "not found in PATH: /opt/risu/checks/nag.sh"; d.Message != want {
		t.Errorf("Message = %q, want %q", d.Message, want)
	}
	if d.Path != "monitors[0]" || d.Resource != "nag" {
		t.Errorf("located at %s (%s), want monitors[0] (nag)", d.Path, d.Resource)
	}
}

// TestExecMissingDependencyIsNotStructural is the load-bearing half of §4.2: a
// broken script path must not block the reload of every other monitor.
func TestExecMissingDependencyIsNotStructural(t *testing.T) {
	cfg, diags := loadString(t, `
monitors:
  - id: nag
    type: script
    command: /opt/risu/checks/nag.sh
  - id: api
    type: http
    url: https://example.com/healthz
`)
	if cfg == nil || diags.HasErrors() {
		t.Fatalf("a missing executable must be a warning, not an error; errors: %v", errorIDs(diags))
	}
	if len(cfg.Monitors) != 2 {
		t.Errorf("Monitors = %v, want both resolved", monitorIDs(cfg.Monitors))
	}
}

// TestAllPoliciesFixtureWarnings pins the warnings the widest fixture produces:
// two quorum.no_redundancy_headroom (k equals the enabled members on db-quorum,
// T equals the total weight on weighted-stack) and the suppressed stale window
// for the daily script. Whether ping is present on the host decides whether the
// icmp pair also fires, so that part is asserted as "known ids only".
func TestAllPoliciesFixtureWarnings(t *testing.T) {
	_, diags := loadFixture(t, "valid/all_policies.yaml")

	for _, d := range diags.Warnings {
		if !IsKnownWarningID(d.ID) {
			t.Errorf("warning %q is not a known stable id (§4.3)", d.ID)
		}
	}

	var noRedundancy []string
	for _, d := range diags.Warnings {
		if d.ID == WarnQuorumNoRedundancy {
			noRedundancy = append(noRedundancy, d.Resource)
		}
	}
	if want := []string{"db-quorum", "weighted-stack"}; !slices.Equal(noRedundancy, want) {
		t.Errorf("quorum.no_redundancy_headroom on %v, want %v", noRedundancy, want)
	}

	d := findDiagnostic(t, diags.Warnings, WarnStaleLongUnknownWindow)
	if d.Resource != "nightly-backup" || !d.Suppressed {
		t.Errorf("stale.long_unknown_window = %+v, want it recorded for nightly-backup and flagged suppressed", d)
	}
	if n := diags.SuppressedWarnings(); n != 1 {
		t.Errorf("SuppressedWarnings() = %d, want 1", n)
	}
}

// pingOnPath is a fake executable lookup that always succeeds. Tests inject it
// so the icmp dialect expectations do not depend on whether the host ships
// `ping` (§5.2): the loader's production default stays exec.LookPath.
func pingOnPath(string) (string, error) { return "/usr/bin/ping", nil }

// TestICMPDialectWarnings covers the icmp.unknown_ping_dialect cases that load
// time can decide: an undeclared dialect, an unknown one, and a known one with
// ping present. The lookup is injected so a host without `ping` cannot make the
// known-dialect cases warn.
func TestICMPDialectWarnings(t *testing.T) {
	tests := []struct {
		name       string
		dialect    string
		wantWarned bool
	}{
		{"undeclared", "", true},
		{"unknown dialect", "fping", true},
		{"iputils", DialectIPUtils, false},
		{"busybox", DialectBusyBox, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := `
monitors:
  - id: icmp-edge
    type: icmp
    target: 1.1.1.1
    count: 4
    rich_metadata: icmp
`
			if tt.dialect != "" {
				src += "    icmp_dialect: " + tt.dialect + "\n"
			}
			_, diags := loadStringWithOptions(t, src, Options{lookPath: pingOnPath})
			got := hasID(warningIDs(diags), WarnICMPUnknownDialect)
			if got != tt.wantWarned {
				t.Fatalf("icmp.unknown_ping_dialect = %v, want %v (warnings: %v)", got, tt.wantWarned, warningIDs(diags))
			}
		})
	}
}

// TestKnownDialectWarnsWhenPingIsAbsent is the other half, made deterministic:
// with a known dialect declared but no ping on PATH, the warning is the host
// dependency, and it is reported as such.
func TestKnownDialectWarnsWhenPingIsAbsent(t *testing.T) {
	_, diags := loadStringWithOptions(t, `
monitors:
  - id: icmp-edge
    type: icmp
    target: 1.1.1.1
    count: 4
    rich_metadata: icmp
    icmp_dialect: iputils
`, Options{lookPath: func(string) (string, error) { return "", errors.New("not found") }})
	if !hasID(warningIDs(diags), WarnICMPUnknownDialect) {
		t.Fatalf("warnings = %v, want %s when ping is absent", warningIDs(diags), WarnICMPUnknownDialect)
	}
}

// TestICMPDialectOnlyCheckedForRichMetadata: an icmp monitor that extracts
// nothing needs no dialect (§5.2).
func TestICMPDialectOnlyCheckedForRichMetadata(t *testing.T) {
	_, diags := loadString(t, `
monitors:
  - id: icmp-plain
    type: icmp
    target: 1.1.1.1
    count: 4
`)
	if hasID(warningIDs(diags), WarnICMPUnknownDialect) {
		t.Fatalf("warnings = %v, want no dialect warning without rich_metadata: icmp", warningIDs(diags))
	}
}

// TestDNSWarnsWhenDigIsAbsent: the dns check shells out to dig, so a missing
// binary is environmental and reported as exec.missing_dependency (§4.2,
// §5.2). The lookup is injected so the expectation does not depend on the
// host.
func TestDNSWarnsWhenDigIsAbsent(t *testing.T) {
	_, diags := loadStringWithOptions(t, `
monitors:
  - id: resolver
    type: dns
    target: example.com
`, Options{lookPath: func(string) (string, error) { return "", errors.New("not found") }})

	d := findDiagnostic(t, diags.Warnings, WarnExecMissingDependency)
	if want := "not found in PATH: dig"; d.Message != want {
		t.Errorf("Message = %q, want %q", d.Message, want)
	}
	if d.Path != "monitors[0]" || d.Resource != "resolver" {
		t.Errorf("located at %s (%s), want monitors[0] (resolver)", d.Path, d.Resource)
	}
}

// TestDNSAcceptsWhenDigIsPresent is the other half: dig on PATH produces no
// dependency warning.
func TestDNSAcceptsWhenDigIsPresent(t *testing.T) {
	_, diags := loadStringWithOptions(t, `
monitors:
  - id: resolver
    type: dns
    target: example.com
`, Options{lookPath: func(string) (string, error) { return "/usr/bin/dig", nil }})
	if hasID(warningIDs(diags), WarnExecMissingDependency) {
		t.Fatalf("warnings = %v, want no exec.missing_dependency with dig present", warningIDs(diags))
	}
}

// TestNoRedundancyHeadroomForWeighted: WEIGHTED's T is a weight sum, so the
// warning compares it with the total weight of the enabled members (§4.3).
func TestNoRedundancyHeadroomForWeighted(t *testing.T) {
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
		name     string
		quorum   int
		wantWarn bool
	}{
		{"T equals the total weight", 3, true},
		{"T below the total weight", 2, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, diags := loadString(t, monitors+`
groups:
  - id: w
    policy: weighted
    quorum_threshold: `+strconv.Itoa(tt.quorum)+`
    members: [a, b]
    weights:
      a: 2
      b: 1
`)
			if got := hasID(warningIDs(diags), WarnQuorumNoRedundancy); got != tt.wantWarn {
				t.Fatalf("quorum.no_redundancy_headroom = %v, want %v (warnings: %v)", got, tt.wantWarn, warningIDs(diags))
			}
		})
	}
}

// TestNoRedundancyHeadroomIgnoresDerivedQuorums: ALL and ANY derive their
// quorum from the member count, so they never produce this warning — it would
// fire on every group and mean nothing (§4.3, §6.2.1).
func TestNoRedundancyHeadroomIgnoresDerivedQuorums(t *testing.T) {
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
	for _, policy := range []string{"all", "any"} {
		t.Run(policy, func(t *testing.T) {
			_, diags := loadString(t, monitors+`
groups:
  - id: g
    policy: `+policy+`
    members: [a, b]
`)
			if hasID(warningIDs(diags), WarnQuorumNoRedundancy) {
				t.Fatalf("warnings = %v, want no redundancy warning for a derived quorum", warningIDs(diags))
			}
		})
	}
}

// TestAnyNoFailoverHeadroomCountsEnabledChildren: a second, disabled member
// leaves the group without failover, and the warning must follow the enabled
// count (§5.4.5, §6.2).
func TestAnyNoFailoverHeadroomCountsEnabledChildren(t *testing.T) {
	src := `
monitors:
  - id: a
    type: tcp
    target: 127.0.0.1
    port: 1
  - id: b
    type: tcp
    target: 127.0.0.1
    port: 2
    enabled: false
groups:
  - id: y
    policy: any
    members: [a, b]
`
	_, diags := loadString(t, src)
	if !hasID(warningIDs(diags), WarnAnyNoFailoverHeadroom) {
		t.Fatalf("warnings = %v, want %s: only one member is enabled", warningIDs(diags), WarnAnyNoFailoverHeadroom)
	}
}

// TestConfigRetainsReportedWarnings pins that a successful load carries the
// resolved warnings with the generation (they are what GET /api/v1/warnings
// serves, §4.3). They are the same diagnostics the load reported, and a copy:
// mutating Diagnostics.Warnings afterwards must not mutate the configuration.
func TestConfigRetainsReportedWarnings(t *testing.T) {
	cfg, diags := loadFixture(t, "warnings/exec.missing_dependency.yaml")

	if len(cfg.Warnings) == 0 {
		t.Fatalf("Config.Warnings is empty; Diagnostics.Warnings = %v", warningIDs(diags))
	}
	if !slices.Equal(cfg.Warnings, diags.Warnings) {
		t.Errorf("Config.Warnings = %+v, want Diagnostics.Warnings = %+v", cfg.Warnings, diags.Warnings)
	}

	// The configuration owns its copy: a caller editing the diagnostics it was
	// handed cannot change what the generation reports.
	diags.Warnings[0].Message = "mutated"
	if cfg.Warnings[0].Message == "mutated" {
		t.Error("Config.Warnings aliases Diagnostics.Warnings")
	}
}

// TestConfigWarningsAreEmptyWithoutWarnings: a clean configuration carries no
// retained warnings, so the accessor cannot report a stale one.
func TestConfigWarningsAreEmptyWithoutWarnings(t *testing.T) {
	cfg, diags := loadFixture(t, "minimal.yaml")
	if len(diags.Warnings) != 0 {
		t.Fatalf("minimal.yaml produced warnings: %v", warningIDs(diags))
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("Config.Warnings = %+v, want empty", cfg.Warnings)
	}
}

// TestConfigRetainsSuppressedWarnings pins that suppression flags but does not
// hide: a suppressed warning is part of the retained list with
// Diagnostic.Suppressed set (§4.3).
func TestConfigRetainsSuppressedWarnings(t *testing.T) {
	src := `
warnings:
  suppressed: [stale.long_unknown_window]
monitors:
  - id: weekly-audit
    type: http
    url: https://example.com/audit
    interval: 1h
    timeout: 10s
    max_age: 25h
`
	cfg, diags := loadString(t, src)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if cfg == nil {
		t.Fatal("Config is nil")
	}
	d := findDiagnostic(t, cfg.Warnings, WarnStaleLongUnknownWindow)
	if !d.Suppressed {
		t.Errorf("Config.Warnings entry = %+v, want Suppressed true", d)
	}
	if !slices.Equal(cfg.Warnings, diags.Warnings) {
		t.Errorf("Config.Warnings = %+v, want Diagnostics.Warnings = %+v", cfg.Warnings, diags.Warnings)
	}
}

// TestWarningsDoNotAffectFingerprints pins the classification the fingerprints
// depend on (§6.6, D-REL): warnings are environment, not configuration content,
// so a different warning list must move neither digest. Otherwise a missing
// executable appearing on the host would bump config_generation on every reload.
func TestWarningsDoNotAffectFingerprints(t *testing.T) {
	cfg, diags := loadFixture(t, "warnings/exec.missing_dependency.yaml")
	if len(cfg.Warnings) == 0 {
		t.Fatalf("fixture produced no warnings: %v", warningIDs(diags))
	}
	fingerprint := cfg.Fingerprint()
	presentationFingerprint := cfg.PresentationFingerprint()

	cfg.Warnings = []Diagnostic{{
		ID:         WarnICMPUnknownDialect,
		Severity:   SeverityWarning,
		Path:       "monitors[9]",
		Message:    "a different environment",
		Suppressed: true,
	}}
	if got := cfg.Fingerprint(); got != fingerprint {
		t.Errorf("Fingerprint changed with Warnings: %s, want %s", got, fingerprint)
	}
	if got := cfg.PresentationFingerprint(); got != presentationFingerprint {
		t.Errorf("PresentationFingerprint changed with Warnings: %s, want %s", got, presentationFingerprint)
	}

	cfg.Warnings = nil
	if got := cfg.Fingerprint(); got != fingerprint {
		t.Errorf("Fingerprint changed with Warnings cleared: %s, want %s", got, fingerprint)
	}
}
