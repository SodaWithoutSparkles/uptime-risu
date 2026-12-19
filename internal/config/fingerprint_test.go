package config

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// fingerprintBase is a configuration that exercises every field Fingerprint
// claims to cover: all configured monitor types, every type block, a group
// with a weight, an explicit degraded floor and a degrade budget.
const fingerprintBase = `
risu:
  name: alpha
  concurrency: 4

defaults:
  interval: 30s
  timeout: 5s
  max_age: 2m

monitors:
  - id: web
    type: http
    url: https://example.com/health
    method: POST
    headers:
      X-B: two
      X-A: one
    body: '{"x":1}'
    expect_status: [200, 204]
    expect_body: ok
    published: true
    interval: 45s
    timeout: 3s
    max_age: 5m
    failure_threshold: 2
    recovery_threshold: 3
    rich_metadata: json
  - id: db
    type: tcp
    target: 127.0.0.1
    port: 5432
  - id: ping
    type: icmp
    target: 127.0.0.1
    count: 3
    icmp_dialect: iputils
  - id: job
    type: script
    command: /bin/true
    args: [one, two]
  - id: heartbeat
    type: push
    interval: 1h
    max_age: 2h
    push:
      token: push-heartbeat-token-0123456789abcdef
      extract: [msg]

groups:
  - id: edge
    policy: quorum
    quorum_threshold: 1
    degraded_floor: 1
    tolerate_degraded: 2
    roll_up: false
    published: true
    members: [web, db]
    weights:
      web: 2
      db: 1
`

func loadFingerprintConfig(t *testing.T, src string) *Config {
	t.Helper()
	cfg, diags := loadString(t, src)
	if diags.HasErrors() {
		t.Fatalf("fixture did not load: %v", errorIDs(diags))
	}
	return cfg
}

// TestFingerprintIgnoresOrderAndFileLayout pins the reload identity: the same
// resolved configuration must fingerprint identically no matter which order its
// resources were declared in or how many files contributed it.
func TestFingerprintIgnoresOrderAndFileLayout(t *testing.T) {
	base := loadFingerprintConfig(t, fingerprintBase).Fingerprint()

	reordered := `monitors:
  - id: job
    type: script
    command: /bin/true
    args: [one, two]
  - id: heartbeat
    type: push
    interval: 1h
    max_age: 2h
    push:
      token: push-heartbeat-token-0123456789abcdef
      extract: [msg]
  - id: ping
    type: icmp
    target: 127.0.0.1
    count: 3
    icmp_dialect: iputils
  - id: db
    type: tcp
    target: 127.0.0.1
    port: 5432
  - id: web
    type: http
    url: https://example.com/health
    method: POST
    headers:
      X-A: one
      X-B: two
    body: '{"x":1}'
    expect_status: [204, 200]
    expect_body: ok
    published: true
    interval: 45s
    timeout: 3s
    max_age: 5m
    failure_threshold: 2
    recovery_threshold: 3
    rich_metadata: json
groups:
  - id: edge
    policy: quorum
    quorum_threshold: 1
    degraded_floor: 1
    tolerate_degraded: 2
    roll_up: false
    published: true
    members: [web, db]
    weights:
      web: 2
      db: 1
defaults:
  interval: 30s
  timeout: 5s
  max_age: 2m
risu:
  name: alpha
  concurrency: 4
`
	if got := loadFingerprintConfig(t, reordered).Fingerprint(); got != base {
		t.Errorf("reordered configuration fingerprint = %s, want %s", got, base)
	}

	dir := t.TempDir()
	parts := map[string]string{
		"10-first.yaml": `
risu:
  name: alpha
  concurrency: 4
defaults:
  interval: 30s
  timeout: 5s
  max_age: 2m
monitors:
  - id: ping
    type: icmp
    target: 127.0.0.1
    count: 3
    icmp_dialect: iputils
  - id: db
    type: tcp
    target: 127.0.0.1
    port: 5432
groups:
  - id: edge
    policy: quorum
    quorum_threshold: 1
    degraded_floor: 1
    tolerate_degraded: 2
    roll_up: false
    published: true
    members: [web, db]
    weights:
      web: 2
      db: 1
`,
		"20-second.yaml": `
monitors:
  - id: job
    type: script
    command: /bin/true
    args: [one, two]
  - id: heartbeat
    type: push
    interval: 1h
    max_age: 2h
    push:
      token: push-heartbeat-token-0123456789abcdef
      extract: [msg]
  - id: web
    type: http
    url: https://example.com/health
    method: POST
    headers:
      X-B: two
      X-A: one
    body: '{"x":1}'
    expect_status: [200, 204]
    expect_body: ok
    published: true
    interval: 45s
    timeout: 3s
    max_age: 5m
    failure_threshold: 2
    recovery_threshold: 3
    rich_metadata: json
`,
	}
	for name, src := range parts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	merged, diags := Load(dir, Options{})
	if diags.HasErrors() {
		t.Fatalf("merged configuration did not load: %v", errorIDs(diags))
	}
	if got := merged.Fingerprint(); got != base {
		t.Errorf("multi-file fingerprint = %s, want %s", got, base)
	}
}

// TestFingerprintExcludesProvenance pins the fields Fingerprint must ignore:
// position in the configuration tree and source location are diagnostics, not
// content, and a directory merge may change them without changing anything an
// operator configured.
func TestFingerprintExcludesProvenance(t *testing.T) {
	base := loadFingerprintConfig(t, fingerprintBase).Fingerprint()
	cfg := loadFingerprintConfig(t, fingerprintBase)

	for _, m := range cfg.Monitors {
		m.Index += 10
		m.File = "elsewhere/" + m.ID + ".yaml"
		m.Line += 100
	}
	for _, g := range cfg.Groups {
		g.Index += 10
		g.File = "elsewhere/" + g.ID + ".yaml"
		g.Line += 100
	}
	if got := cfg.Fingerprint(); got != base {
		t.Errorf("fingerprint = %s, want %s: Index/File/Line must stay excluded", got, base)
	}
}

// TestFingerprintChangesWithEvaluationFields proves the digest is not
// accidentally constant: each mutation of an included field must change it.
func TestFingerprintChangesWithEvaluationFields(t *testing.T) {
	base := loadFingerprintConfig(t, fingerprintBase).Fingerprint()

	monitor := func(c *Config, id string) *Monitor { return c.MonitorByID[id] }
	group := func(c *Config) *Group { return c.GroupByID["edge"] }
	budget := func(v int) *int { return &v }

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"defaults interval", func(c *Config) { c.Defaults.Interval += time.Second }},
		{"defaults timeout", func(c *Config) { c.Defaults.Timeout += time.Second }},
		{"defaults max_age", func(c *Config) { c.Defaults.MaxAge += time.Second }},
		{"monitor id", func(c *Config) { monitor(c, "web").ID = "web-2" }},
		{"monitor type", func(c *Config) { monitor(c, "web").Type = MonitorTypeTCP }},
		{"monitor enabled", func(c *Config) { monitor(c, "web").Enabled = false }},
		{"monitor interval", func(c *Config) { monitor(c, "web").Interval += time.Second }},
		{"monitor timeout", func(c *Config) { monitor(c, "web").Timeout += time.Second }},
		{"monitor max_age", func(c *Config) { monitor(c, "web").MaxAge += time.Second }},
		{"monitor failure threshold", func(c *Config) { monitor(c, "web").FailureThreshold++ }},
		{"monitor recovery threshold", func(c *Config) { monitor(c, "web").RecoveryThreshold++ }},
		{"monitor rich metadata", func(c *Config) { monitor(c, "web").RichMetadata = RichMetadataOff }},
		{"monitor source_address", func(c *Config) { monitor(c, "web").SourceAddress = "127.0.0.2" }},
		{"http url", func(c *Config) { monitor(c, "web").HTTP.URL = "https://example.com/other" }},
		{"http method", func(c *Config) { monitor(c, "web").HTTP.Method = "GET" }},
		{"http header", func(c *Config) { monitor(c, "web").HTTP.Headers["X-A"] = "changed" }},
		{"http body", func(c *Config) { monitor(c, "web").HTTP.Body = "{}" }},
		{"http expect_status", func(c *Config) { monitor(c, "web").HTTP.ExpectStatus = []Range{{200, 200}} }},
		{"http expect_body", func(c *Config) { monitor(c, "web").HTTP.ExpectBody = "ready" }},
		{"http expect_body_regex", func(c *Config) { monitor(c, "web").HTTP.ExpectBodyRegex = regexp.MustCompile(`ok`) }},
		{"http follow_redirects", func(c *Config) { monitor(c, "web").HTTP.FollowRedirects = false }},
		{"http max_redirects", func(c *Config) { monitor(c, "web").HTTP.MaxRedirects = 5 }},
		{"tcp target", func(c *Config) { monitor(c, "db").TCP.Target = "127.0.0.2" }},
		{"tcp port", func(c *Config) { monitor(c, "db").TCP.Port = 5433 }},
		{"icmp target", func(c *Config) { monitor(c, "ping").ICMP.Target = "127.0.0.2" }},
		{"icmp count", func(c *Config) { monitor(c, "ping").ICMP.Count = 4 }},
		{"icmp dialect", func(c *Config) { monitor(c, "ping").ICMP.Dialect = DialectBusyBox }},
		{"script command", func(c *Config) { monitor(c, "job").Script.Command = "/bin/false" }},
		{"script args", func(c *Config) { monitor(c, "job").Script.Args = []string{"one"} }},
		{"push token source", func(c *Config) { monitor(c, "heartbeat").Push.Token.Source = SecretSourceEnv }},
		{"push extract", func(c *Config) { monitor(c, "heartbeat").Push.Extract = []string{"msg", "ping"} }},
		{"group policy", func(c *Config) { group(c).Policy = model.PolicyAny }},
		{"group enabled", func(c *Config) { group(c).Enabled = false }},
		{"group member weight", func(c *Config) { group(c).Members[0].Weight = 3 }},
		{"group member enabled", func(c *Config) { group(c).Members[0].Enabled = false }},
		{"group quorum", func(c *Config) { group(c).QuorumThreshold = 2 }},
		{"group degraded floor value", func(c *Config) { group(c).DegradedFloor = 2 }},
		{"group degraded floor set", func(c *Config) { group(c).DegradedFloorSet = false }},
		{"group tolerate degraded", func(c *Config) { group(c).TolerateDegraded = budget(0) }},
		{"group roll_up", func(c *Config) { group(c).RollUp = true }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadFingerprintConfig(t, fingerprintBase)
			tt.mutate(cfg)
			if got := cfg.Fingerprint(); got == base {
				t.Errorf("fingerprint did not change after %s", tt.name)
			}
		})
	}
}

// TestFingerprintChangesWithDNSFields proves the DNS block is part of the
// semantic identity: every field changes what the check asserts or records, so
// mutating any one of them must move the digest (§6.6, D-REL).
func TestFingerprintChangesWithDNSFields(t *testing.T) {
	const src = `
monitors:
  - id: resolver
    type: dns
    target: example.com
    record_type: A
    server: 1.1.1.1
    expect_rcode: NOERROR
    expect_answers: ["1.2.3.4"]
    min_answers: 1
`
	base := loadFingerprintConfig(t, src).Fingerprint()
	dns := func(c *Config) *DNS { return c.MonitorByID["resolver"].DNS }

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"dns target", func(c *Config) { dns(c).Target = "example.net" }},
		{"dns record_type", func(c *Config) { dns(c).RecordType = "AAAA" }},
		{"dns server", func(c *Config) { dns(c).Server = "8.8.8.8" }},
		{"dns expect_rcode", func(c *Config) { dns(c).ExpectRCode = "NXDOMAIN" }},
		{"dns expect_answers", func(c *Config) { dns(c).ExpectAnswers = []string{"1.2.3.5"} }},
		{"dns min_answers", func(c *Config) { dns(c).MinAnswers = 2 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadFingerprintConfig(t, src)
			tt.mutate(cfg)
			if got := cfg.Fingerprint(); got == base {
				t.Errorf("fingerprint did not change after %s", tt.name)
			}
		})
	}
}

// TestFingerprintChangesWithTLSFields proves the TLS block is part of the
// semantic identity: every field changes what the check connects to, asserts or
// records, so mutating any one of them must move the digest (§6.6, D-REL).
func TestFingerprintChangesWithTLSFields(t *testing.T) {
	const src = `
monitors:
  - id: cert
    type: tls
    target: api.example.com
    port: 443
    server_name: api.example.com
    min_days: 14
`
	base := loadFingerprintConfig(t, src).Fingerprint()
	tls := func(c *Config) *TLS { return c.MonitorByID["cert"].TLS }

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"tls target", func(c *Config) { tls(c).Target = "api.example.net" }},
		{"tls port", func(c *Config) { tls(c).Port = 8443 }},
		{"tls server_name", func(c *Config) { tls(c).ServerName = "api.internal.example.com" }},
		{"tls min_days", func(c *Config) { tls(c).MinDays = 30 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadFingerprintConfig(t, src)
			tt.mutate(cfg)
			if got := cfg.Fingerprint(); got == base {
				t.Errorf("fingerprint did not change after %s", tt.name)
			}
		})
	}
}

// TestFingerprintExcludesPresentationOnlyFields pins the §6.6 split: a
// presentation-only change (a rename, a published toggle) must apply without
// moving config_generation, so the semantic fingerprint must ignore it while
// PresentationFingerprint must see it.
func TestFingerprintExcludesPresentationOnlyFields(t *testing.T) {
	baseCfg := loadFingerprintConfig(t, fingerprintBase)
	semantic := baseCfg.Fingerprint()
	presentation := baseCfg.PresentationFingerprint()
	if semantic == presentation {
		t.Fatal("semantic and presentation fingerprints are equal; the fixtures must differ in some presentation field")
	}

	monitor := func(c *Config, id string) *Monitor { return c.MonitorByID[id] }
	group := func(c *Config) *Group { return c.GroupByID["edge"] }

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"monitor name", func(c *Config) { monitor(c, "web").Name = "renamed" }},
		{"monitor published", func(c *Config) { monitor(c, "web").Published = false }},
		{"group published", func(c *Config) { group(c).Published = false }},
		{"probe name", func(c *Config) { c.Risu.Name = "renamed-probe" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadFingerprintConfig(t, fingerprintBase)
			tt.mutate(cfg)
			if got := cfg.Fingerprint(); got != semantic {
				t.Errorf("semantic fingerprint changed after %s; presentation must not bump config_generation", tt.name)
			}
			if got := cfg.PresentationFingerprint(); got == presentation {
				t.Errorf("presentation fingerprint did not change after %s; the reload must still apply", tt.name)
			}
		})
	}
}

// TestPresentationFingerprintIncludesSemanticFields pins the other half of the
// split: every change that can alter evaluation or history changes both
// digests, so a semantic reload is never mistaken for a presentation-only one.
func TestPresentationFingerprintIncludesSemanticFields(t *testing.T) {
	base := loadFingerprintConfig(t, fingerprintBase).PresentationFingerprint()

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"defaults interval", func(c *Config) { c.Defaults.Interval += time.Second }},
		{"monitor url", func(c *Config) { c.MonitorByID["web"].HTTP.URL = "https://example.com/other" }},
		{"monitor threshold", func(c *Config) { c.MonitorByID["web"].FailureThreshold++ }},
		{"group policy", func(c *Config) { c.GroupByID["edge"].Policy = model.PolicyAny }},
		{"group member weight", func(c *Config) { c.GroupByID["edge"].Members[0].Weight = 3 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadFingerprintConfig(t, fingerprintBase)
			tt.mutate(cfg)
			if got := cfg.PresentationFingerprint(); got == base {
				t.Errorf("presentation fingerprint did not change after %s", tt.name)
			}
		})
	}
}

// TestPresentationFingerprintExcludesNonPresentedBlocks pins that the
// presentation digest is still the semantic digest plus the presented fields,
// not a digest of everything: subsystems with their own reload path (access,
// notifications, warnings, the rest of the risu block) stay excluded.
func TestPresentationFingerprintExcludesNonPresentedBlocks(t *testing.T) {
	base := loadFingerprintConfig(t, fingerprintBase).PresentationFingerprint()
	cfg := loadFingerprintConfig(t, fingerprintBase)
	cfg.Risu.Concurrency = 99
	cfg.SuppressedWarnings = []string{"another.warning"}
	if cfg.Notifications != nil {
		cfg.Notifications.RateLimit++
	}
	if got := cfg.PresentationFingerprint(); got != base {
		t.Errorf("presentation fingerprint = %s, want %s: risu concurrency, notifications and warnings must not be part of it", got, base)
	}
}

// TestFingerprintExcludesAccessNotificationsAndRisu pins the documented
// exclusion: those blocks change who reads, where alerts go and how the probe
// presents itself, never evaluation or history. A reload that changes only them
// is applied by its subsystem but does not bump config_generation.
func TestFingerprintExcludesAccessNotificationsAndRisu(t *testing.T) {
	baseCfg := loadFingerprintConfig(t, fingerprintBase)
	base := baseCfg.Fingerprint()

	variant := fingerprintBase + `
warnings:
  suppressed: [stale.long_unknown_window]

access:
  public_status: true
  tokens:
    - name: alice
      role: admin
      token: literal-secret-0123456789abcdef01234567
`
	cfg := loadFingerprintConfig(t, variant)
	if !cfg.Access.PublicStatus || len(cfg.Access.Tokens) != 1 {
		t.Fatalf("access block did not resolve; test would be vacuous: %+v", cfg.Access)
	}
	if cfg.Risu.Name != baseCfg.Risu.Name {
		t.Fatalf("fixture changed risu.name; the test wants only the excluded blocks to differ")
	}
	if got := cfg.Fingerprint(); got != base {
		t.Errorf("fingerprint = %s, want %s: access, warnings and risu must not be part of it", got, base)
	}

	// Risu values and notification settings are excluded too.
	cfg.Risu.Name = "beta"
	cfg.Risu.Concurrency = 99
	if cfg.Notifications != nil {
		cfg.Notifications.RateLimit++
		cfg.Notifications.CoalesceWindow += time.Second
	}
	cfg.SuppressedWarnings = []string{"another.warning"}
	if got := cfg.Fingerprint(); got != base {
		t.Errorf("fingerprint = %s, want %s: risu, notifications and warnings must not be part of it", got, base)
	}
}

// TestFingerprintExcludesCORSOrigins pins that the transport permission is not
// part of either digest. The Risu block is excluded wholesale, so a reload that
// changes only cors_origins applies (the runtime swaps the API configuration)
// without bumping config_generation and without rewriting the stored semantic
// fingerprint.
func TestFingerprintExcludesCORSOrigins(t *testing.T) {
	withCORS := func(origins string) string {
		return `
risu:
  name: alpha
  cors_origins: [` + origins + `]
monitors:
  - id: web
    type: http
    url: https://example.com/health
`
	}
	base := loadFingerprintConfig(t, withCORS("https://panel.example.com"))
	other := loadFingerprintConfig(t, withCORS("https://other.example.com, http://localhost:8080"))

	if !slices.Equal(other.Risu.CORSOrigins, []string{"https://other.example.com", "http://localhost:8080"}) {
		t.Fatalf("fixture did not resolve cors_origins: %v", other.Risu.CORSOrigins)
	}
	if got, want := other.Fingerprint(), base.Fingerprint(); got != want {
		t.Errorf("semantic fingerprint changed with cors_origins: %s != %s", got, want)
	}
	if got, want := other.PresentationFingerprint(), base.PresentationFingerprint(); got != want {
		t.Errorf("presentation fingerprint changed with cors_origins: %s != %s", got, want)
	}
}
