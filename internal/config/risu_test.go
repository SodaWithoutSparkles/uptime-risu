package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"gopkg.in/yaml.v3"
)

// TestRisuConcurrencyDefaults pins §3.1's defaults: a `risu:` block that omits
// concurrency and script_concurrency must load with no structural error, and
// both resolve to the documented MVP defaults. This is the regression for the
// bug where an absent key was reported as "must be an integer, got a ".
func TestRisuConcurrencyDefaults(t *testing.T) {
	cfg, diags := loadFixture(t, "valid/risu_defaults.yaml")

	if diags.HasErrors() {
		t.Fatalf("omitting risu.concurrency and risu.script_concurrency produced errors: %v", errorIDs(diags))
	}
	if cfg.Risu.Name != "edge-1" {
		t.Errorf("Risu.Name = %q, want the declared name", cfg.Risu.Name)
	}
	if cfg.Risu.Concurrency != DefaultConcurrency {
		t.Errorf("Risu.Concurrency = %d, want DefaultConcurrency (%d)", cfg.Risu.Concurrency, DefaultConcurrency)
	}
	if cfg.Risu.ScriptConcurrency != DefaultScriptConcurrency {
		t.Errorf("Risu.ScriptConcurrency = %d, want DefaultScriptConcurrency (%d)", cfg.Risu.ScriptConcurrency, DefaultScriptConcurrency)
	}
	// Pin the documented numbers, so a silent change to a constant is caught.
	if cfg.Risu.Concurrency != 8 || cfg.Risu.ScriptConcurrency != 2 {
		t.Errorf("defaults resolved to %d/%d, want the documented 8/2 (§3.1)",
			cfg.Risu.Concurrency, cfg.Risu.ScriptConcurrency)
	}
}

// TestRisuConcurrencyRejectsInvalidValues keeps the genuine rejections: an
// explicit zero, a negative count and a non-integer are malformed, not a
// request for the default.
func TestRisuConcurrencyRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		key     string
		value   string
		wantID  string
		wantMsg string
	}{
		{key: "concurrency", value: "0", wantID: ErrRisuConcurrencyOutOfRange, wantMsg: "must be between 1 and 64"},
		{key: "concurrency", value: "-1", wantID: ErrRisuConcurrencyOutOfRange, wantMsg: "must be between 1 and 64"},
		{key: "concurrency", value: "many", wantID: ErrInvalidValue, wantMsg: `must be an integer, got "many"`},
		{key: "script_concurrency", value: "0", wantID: ErrInvalidValue, wantMsg: "must be greater than zero"},
		{key: "script_concurrency", value: "-1", wantID: ErrInvalidValue, wantMsg: "must be greater than zero"},
		{key: "script_concurrency", value: "many", wantID: ErrInvalidValue, wantMsg: `must be an integer, got "many"`},
	}

	for _, tt := range tests {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			cfg, diags := loadString(t, fmt.Sprintf(`
risu:
  %s: %s
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`, tt.key, tt.value))

			if cfg != nil {
				t.Fatalf("Config must be nil for risu.%s=%s (§4.2)", tt.key, tt.value)
			}
			if got := errorIDs(diags); !hasID(got, tt.wantID) {
				t.Fatalf("errors = %v, want %s", got, tt.wantID)
			}
			d := findDiagnostic(t, diags.Errors, tt.wantID)
			if wantPath := "risu." + tt.key; d.Path != wantPath {
				t.Errorf("Path = %q, want %q", d.Path, wantPath)
			}
			if !strings.Contains(d.Message, tt.wantMsg) {
				t.Errorf("message %q should contain %q", d.Message, tt.wantMsg)
			}
			if strings.Contains(d.Message, "got a ") || strings.HasSuffix(d.Message, "got a") {
				t.Errorf("message %q has a dangling node tag", d.Message)
			}
		})
	}
}

// TestRisuConcurrencyExplicitValueWins checks that an explicit value overrides
// the default rather than being merged with it.
func TestRisuConcurrencyExplicitValueWins(t *testing.T) {
	cfg, diags := loadString(t, `
risu:
  concurrency: 16
  script_concurrency: 4
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if cfg.Risu.Concurrency != 16 || cfg.Risu.ScriptConcurrency != 4 {
		t.Errorf("Risu = %+v, want the explicit 16/4", cfg.Risu)
	}
}

// TestRisuOverdueGrace pins the §12.2 grace: an omitted key resolves to the 5s
// default, an explicit zero disables it (rather than falling back to the
// default), and the documented 0..1h range is enforced.
func TestRisuOverdueGrace(t *testing.T) {
	tests := []struct {
		name string
		key  string // empty means the key is omitted
		want time.Duration
	}{
		{name: "omitted uses the default", want: DefaultOverdueGrace},
		{name: "explicit zero disables", key: "0", want: 0},
		{name: "duration string", key: "12s", want: 12 * time.Second},
		{name: "bare integer is seconds", key: "7", want: 7 * time.Second},
		{name: "upper bound", key: "1h", want: time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			risu := "risu:\n  name: edge-1\n"
			if tt.key != "" {
				risu += fmt.Sprintf("  overdue_grace: %s\n", tt.key)
			}
			cfg, diags := loadString(t, risu+`
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if cfg.Risu.OverdueGrace != tt.want {
				t.Errorf("Risu.OverdueGrace = %s, want %s", cfg.Risu.OverdueGrace, tt.want)
			}
		})
	}

	if DefaultOverdueGrace != 5*time.Second {
		t.Errorf("DefaultOverdueGrace = %s, want the documented 5s (§12.2)", DefaultOverdueGrace)
	}
}

func TestRisuOverdueGraceRejectsOutOfRange(t *testing.T) {
	tests := []struct {
		value   string
		wantMsg string
	}{
		{value: "-1s", wantMsg: "must be between 0 and 1h0m0s"},
		{value: "2h", wantMsg: "must be between 0 and 1h0m0s"},
		{value: "many", wantMsg: `must be a duration such as 30s, got "many"`},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			cfg, diags := loadString(t, fmt.Sprintf(`
risu:
  overdue_grace: %s
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`, tt.value))
			if cfg != nil {
				t.Fatalf("Config must be nil for risu.overdue_grace=%s", tt.value)
			}
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if d.Path != "risu.overdue_grace" {
				t.Errorf("Path = %q, want risu.overdue_grace", d.Path)
			}
			if !strings.Contains(d.Message, tt.wantMsg) {
				t.Errorf("message %q should contain %q", d.Message, tt.wantMsg)
			}
		})
	}
}

// TestOptionalFieldsMayBeOmitted is the over-requirement sweep: every field the
// spec makes optional — the rest of `risu:`, all of `defaults:`, the per-monitor
// optional fields and the per-group optional fields — is left out here, and the
// configuration must still load with no structural error. It is the same class
// of bug as the concurrency one, so it guards the whole class rather than one
// key.
func TestOptionalFieldsMayBeOmitted(t *testing.T) {
	cfg, diags := loadString(t, `
risu:
  name: minimal-probe

monitors:
  - id: http-min
    type: http
    url: https://example.com/healthz
  - id: tcp-min
    type: tcp
    target: 127.0.0.1
    port: 5432
  - id: icmp-min
    type: icmp
    target: 1.1.1.1
  - id: script-min
    type: script
    command: /bin/true

groups:
  - id: web
    policy: all
    members: [http-min, tcp-min]
  - id: cluster
    policy: quorum
    quorum_threshold: 1
    members: [http-min, tcp-min]
  - id: weighted
    policy: weighted
    quorum_threshold: 1
    members: [http-min, tcp-min]
`)

	if diags.HasErrors() {
		t.Fatalf("omitting optional fields produced errors: %v", errorIDs(diags))
	}

	if cfg.Risu.Concurrency != DefaultConcurrency || cfg.Risu.ScriptConcurrency != DefaultScriptConcurrency {
		t.Errorf("Risu = %+v, want the §3.1 defaults", cfg.Risu)
	}
	if cfg.Defaults != (Defaults{Interval: DefaultInterval, Timeout: DefaultTimeout, MaxAge: 90 * time.Second}) {
		t.Errorf("Defaults = %+v, want the §5.4.2/§5.4.4 fallbacks", cfg.Defaults)
	}

	http := cfg.MonitorByID["http-min"]
	if http == nil {
		t.Fatal("http-min was not resolved")
	}
	if http.HTTP.Method != "GET" || http.HTTP.Headers != nil || http.HTTP.ExpectStatus != nil || http.HTTP.ExpectBody != "" {
		t.Errorf("http-min HTTP = %+v, want the omitted optional fields to stay unset", http.HTTP)
	}
	if http.RichMetadata != RichMetadataOff || http.FailureThreshold != DefaultFailureThreshold || http.RecoveryThreshold != DefaultRecoveryThreshold {
		t.Errorf("http-min = %+v, want the §5.1/§5.4.2 defaults", http)
	}
	if !http.Enabled || http.Published {
		t.Errorf("http-min Enabled=%v Published=%v, want true/false by default (§5.1)", http.Enabled, http.Published)
	}
	if http.Name != "http-min" {
		t.Errorf("http-min.Name = %q, want the id fallback", http.Name)
	}
	if http.Interval != DefaultInterval || http.Timeout != DefaultTimeout || http.MaxAge != 90*time.Second {
		t.Errorf("http-min timings = %s/%s/%s, want the defaults", http.Interval, http.Timeout, http.MaxAge)
	}

	icmp := cfg.MonitorByID["icmp-min"]
	if icmp == nil || icmp.ICMP == nil {
		t.Fatalf("icmp-min = %+v, want an icmp monitor", icmp)
	}
	if icmp.ICMP.Count != 0 {
		t.Errorf("icmp-min.ICMP.Count = %d, want 0 for an omitted count (§5.2)", icmp.ICMP.Count)
	}

	script := cfg.MonitorByID["script-min"]
	if script == nil || script.Script == nil {
		t.Fatalf("script-min = %+v, want a script monitor", script)
	}
	if script.Script.Args != nil {
		t.Errorf("script-min.Args = %v, want nil for omitted args", script.Script.Args)
	}

	web := cfg.GroupByID["web"]
	if web == nil {
		t.Fatal("group web was not resolved")
	}
	// ALL derives its floor and quorum from the enabled member count (§6.2.1).
	if web.DegradedFloor != 2 || web.QuorumThreshold != 2 {
		t.Errorf("web thresholds = quorum %d floor %d, want the derived 2/2 (§6.2.1)", web.QuorumThreshold, web.DegradedFloor)
	}
	if web.TolerateDegraded != nil {
		t.Errorf("web.TolerateDegraded = %v, want nil (unlimited, §6.4)", *web.TolerateDegraded)
	}
	for _, id := range []string{"cluster", "weighted"} {
		g := cfg.GroupByID[id]
		if g == nil {
			t.Fatalf("group %s was not resolved", id)
		}
		if g.DegradedFloor != DefaultDegradedFloor {
			t.Errorf("%s.DegradedFloor = %d, want %d by default (§6.2.1)", id, g.DegradedFloor, DefaultDegradedFloor)
		}
	}
	if weighted := cfg.GroupByID["weighted"]; weighted != nil {
		want := []Member{
			{ID: "http-min", Kind: model.KindMonitor, Weight: 1, Enabled: true},
			{ID: "tcp-min", Kind: model.KindMonitor, Weight: 1, Enabled: true},
		}
		if !slices.Equal(weighted.Members, want) {
			t.Errorf("weighted.Members = %+v, want weight 1 for omitted weights (§6.2)", weighted.Members)
		}
	}
}

// TestNodeShapeOfAbsentNode pins the diagnostic-message fix: an absent key is
// the zero yaml.Node, which has no tag, and must not be rendered as "a ".
func TestNodeShapeOfAbsentNode(t *testing.T) {
	var absent yaml.Node
	tests := []struct {
		name string
		node *yaml.Node
		want string
	}{
		{name: "nil", node: nil, want: "nothing"},
		{name: "absent key", node: &absent, want: "nothing"},
		{name: "mapping", node: &yaml.Node{Kind: yaml.MappingNode}, want: "a mapping"},
		{name: "sequence", node: &yaml.Node{Kind: yaml.SequenceNode}, want: "a sequence"},
		{name: "alias", node: &yaml.Node{Kind: yaml.AliasNode}, want: "an alias"},
		{name: "integer scalar", node: &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int"}, want: "a int"},
		{name: "untagged scalar", node: &yaml.Node{Kind: yaml.ScalarNode}, want: "a scalar"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := nodeShape(tt.node)
			if got != tt.want {
				t.Errorf("nodeShape = %q, want %q", got, tt.want)
			}
			if strings.TrimSpace(got) == "a" {
				t.Errorf("nodeShape = %q, a dangling tag", got)
			}
		})
	}
}

// corsConfig wraps an origin list in a minimal valid configuration.
func corsConfig(origins ...string) string {
	list := ""
	for i, o := range origins {
		if i > 0 {
			list += ", "
		}
		list += fmt.Sprintf("%q", o)
	}
	return fmt.Sprintf(`
risu:
  cors_origins: [%s]
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`, list)
}

// TestRisuCORSOriginsNormalizes pins the canonical form: an origin is stored as
// scheme://host[:port], with the scheme and host lowercased, the scheme's
// default port dropped and a trailing slash stripped. Two spellings of the same
// origin must compare equal for the duplicate check and the future middleware.
func TestRisuCORSOriginsNormalizes(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "https://Panel.Example.com/", want: "https://panel.example.com"},
		{in: "https://PANEL.example.com", want: "https://panel.example.com"},
		{in: "http://host:80", want: "http://host"},
		{in: "http://HOST:80/", want: "http://host"},
		{in: "https://host:443", want: "https://host"},
		{in: "HTTPS://Host:443/", want: "https://host"},
		{in: "https://host:8443", want: "https://host:8443"},
		{in: "http://host:443", want: "http://host:443"},
		{in: "http://127.0.0.1:8080", want: "http://127.0.0.1:8080"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			cfg, diags := loadString(t, corsConfig(tt.in))
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if got := cfg.Risu.CORSOrigins; !slices.Equal(got, []string{tt.want}) {
				t.Errorf("CORSOrigins = %v, want [%s]", got, tt.want)
			}
		})
	}
}

// TestRisuCORSOriginsRejectsInvalidEntries keeps the transport contract strict:
// an origin is exactly scheme://host[:port]. Anything a browser would not send
// as an Origin header, or a pattern the matcher cannot compare exactly, is a
// structural error rather than a silently dead permission.
func TestRisuCORSOriginsRejectsInvalidEntries(t *testing.T) {
	tests := []struct {
		in      string
		wantMsg string
	}{
		{in: "ftp://host", wantMsg: "scheme must be http or https"},
		{in: "https://", wantMsg: "must include a host"},
		{in: "https://host/path", wantMsg: "must not contain a path"},
		{in: "https://host/path/", wantMsg: "must not contain a path"},
		{in: "https://host?x=1", wantMsg: "must not contain a query"},
		{in: "https://host/?", wantMsg: "must not contain a query"},
		{in: "https://host#frag", wantMsg: "must not contain a fragment"},
		{in: "https://host/#", wantMsg: "must not contain a fragment"},
		{in: "https://user@host", wantMsg: "must not contain user information"},
		{in: "https://host:", wantMsg: "must not end with an empty port"},
		{in: "*", wantMsg: "wildcards are not allowed"},
		{in: "https://*.example.com", wantMsg: "wildcards are not allowed"},
		{in: "host.example.com", wantMsg: "scheme must be http or https"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			cfg, diags := loadString(t, corsConfig(tt.in))
			if cfg != nil {
				t.Fatalf("Load returned a Config for an invalid risu.cors_origins entry %q (§4.2)", tt.in)
			}
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if want := "risu.cors_origins"; d.Path != want {
				t.Errorf("Path = %q, want %q", d.Path, want)
			}
			if !strings.Contains(d.Message, tt.wantMsg) {
				t.Errorf("message %q should contain %q", d.Message, tt.wantMsg)
			}
			// The entry is not repeated (§4.5, §14.2): an origin-shaped typo can
			// carry userinfo or a query token, and url.Parse's error quotes it.
			if strings.Contains(d.Message, tt.in) {
				t.Errorf("message %q should not repeat the offending entry %q", d.Message, tt.in)
			}
		})
	}
}

// TestRisuCORSOriginsRejectsDuplicatesAfterNormalization covers the case where
// two spellings of one origin would otherwise become two identical permissions.
func TestRisuCORSOriginsRejectsDuplicatesAfterNormalization(t *testing.T) {
	cfg, diags := loadString(t, corsConfig("https://Host.example.com", "https://host.example.com:443/"))
	if cfg != nil {
		t.Fatal("Load returned a Config for duplicate risu.cors_origins entries")
	}
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if want := "risu.cors_origins"; d.Path != want {
		t.Errorf("Path = %q, want %q", d.Path, want)
	}
	if !strings.Contains(d.Message, "duplicate") || !strings.Contains(d.Message, "https://host.example.com:443/") {
		t.Errorf("duplicate message %q should name the duplicate entry", d.Message)
	}
}

// TestRisuCORSOriginsEmptyMeansNoCORS pins the absent/empty equivalence: no
// configured origins means no CORS headers, so a same-origin deployment is
// unchanged and both spellings resolve to nil.
func TestRisuCORSOriginsEmptyMeansNoCORS(t *testing.T) {
	omitted, diags := loadString(t, `
risu:
  name: minimal
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if omitted.Risu.CORSOrigins != nil {
		t.Errorf("omitted CORSOrigins = %v, want nil", omitted.Risu.CORSOrigins)
	}

	empty, diags := loadString(t, corsConfig())
	if diags.HasErrors() {
		t.Fatalf("unexpected errors for an empty list: %v", errorIDs(diags))
	}
	if empty.Risu.CORSOrigins != nil {
		t.Errorf("explicit empty CORSOrigins = %v, want nil", empty.Risu.CORSOrigins)
	}
}

// TestRisuCORSOriginsBounds pins the input caps: at most MaxCORSOrigins entries
// and MaxCORSOriginLength characters per normalized origin. Both are checked on
// the canonical form, so a long spelling that normalizes shorter is measured by
// what the middleware would compare against.
func TestRisuCORSOriginsBounds(t *testing.T) {
	// Exactly at the 512-character limit: 8 for "https://" plus 504 host bytes.
	long512 := "https://" + strings.Repeat("a", 504)
	long513 := "https://" + strings.Repeat("a", 505)
	if len(long512) != MaxCORSOriginLength || len(long513) != MaxCORSOriginLength+1 {
		t.Fatalf("fixtures are %d/%d characters, want %d/%d", len(long512), len(long513), MaxCORSOriginLength, MaxCORSOriginLength+1)
	}

	unique := func(n int, extra ...string) []string {
		out := append([]string(nil), extra...)
		for i := len(out); i < n; i++ {
			out = append(out, fmt.Sprintf("https://host-%02d.example.com", i))
		}
		return out
	}

	tests := []struct {
		name    string
		origins []string
		wantErr bool
		wantMsg string
	}{
		{
			name:    "33 origins rejected",
			origins: unique(MaxCORSOrigins + 1),
			wantErr: true,
			wantMsg: "at most 32 are allowed",
		},
		{
			name:    "513 character origin rejected",
			origins: []string{long513},
			wantErr: true,
			wantMsg: "the limit is 512",
		},
		{
			// The raw spelling is over the limit even though dropping the
			// default port and slash would make the canonical form shorter.
			name:    "long raw spelling rejected before normalization",
			origins: []string{"https://" + strings.Repeat("a", 500) + ":443/"},
			wantErr: true,
			wantMsg: "the limit is 512",
		},
		{
			name:    "32 origins including a 512 character origin accepted",
			origins: unique(MaxCORSOrigins, long512),
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, corsConfig(tt.origins...))
			if !tt.wantErr {
				if diags.HasErrors() {
					t.Fatalf("unexpected errors for %d valid origins: %v", len(tt.origins), errorIDs(diags))
				}
				if got := len(cfg.Risu.CORSOrigins); got != MaxCORSOrigins {
					t.Fatalf("resolved %d origins, want %d", got, MaxCORSOrigins)
				}
				if got := cfg.Risu.CORSOrigins[0]; got != long512 {
					t.Errorf("longest origin = %d characters, want the accepted %d-character value", len(got), MaxCORSOriginLength)
				}
				return
			}
			if cfg != nil {
				t.Fatalf("Load returned a Config for an out-of-bounds cors_origins list")
			}
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if want := "risu.cors_origins"; d.Path != want {
				t.Errorf("Path = %q, want %q", d.Path, want)
			}
			if !strings.Contains(d.Message, tt.wantMsg) {
				t.Errorf("message %q should contain %q", d.Message, tt.wantMsg)
			}
		})
	}
}

// publicURLConfig is one configuration with the given risu.public_url.
func publicURLConfig(raw string) string {
	return fmt.Sprintf(`
risu:
  public_url: %s
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`, raw)
}

// TestRisuPublicURLNormalizes pins the canonical form of risu.public_url: a
// scheme plus host and optional port, lowercased with the default port dropped
// and a trailing slash stripped, exactly like an origin.
func TestRisuPublicURLNormalizes(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: `"https://Probe.Example.com/"`, want: "https://probe.example.com"},
		{in: `"HTTPS://Probe.Example.com:443"`, want: "https://probe.example.com"},
		{in: `"http://probe.example.com:80/"`, want: "http://probe.example.com"},
		{in: `"https://probe.example.com:8443"`, want: "https://probe.example.com:8443"},
		{in: `"http://127.0.0.1:8080"`, want: "http://127.0.0.1:8080"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			cfg, diags := loadString(t, publicURLConfig(tt.in))
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if got := cfg.Risu.PublicURL; got != tt.want {
				t.Errorf("PublicURL = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRisuPublicURLRejectsInvalidValues keeps the advertised base URL strict:
// an origin is what the snapshot can link to, so a path, query, fragment,
// userinfo, wildcard or non-http scheme is a structural error at
// risu.public_url.
func TestRisuPublicURLRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantMsg string
	}{
		{name: "path", in: `"https://probe.example.com/api"`, wantMsg: "must not contain a path"},
		{name: "query", in: `"https://probe.example.com?x=1"`, wantMsg: "must not contain a query"},
		{name: "empty query", in: `"https://probe.example.com/?"`, wantMsg: "must not contain a query"},
		{name: "fragment", in: `"https://probe.example.com#top"`, wantMsg: "must not contain a fragment"},
		{name: "empty fragment", in: `"https://probe.example.com/#"`, wantMsg: "must not contain a fragment"},
		{name: "scheme", in: `"ftp://probe.example.com"`, wantMsg: "scheme must be http or https"},
		{name: "userinfo", in: `"https://user:pass@probe.example.com"`, wantMsg: "must not contain user information"},
		{name: "wildcard", in: `"https://*.example.com"`, wantMsg: "wildcards are not allowed"},
		{name: "no host", in: `"https://"`, wantMsg: "must include a host"},
		{name: "too long", in: fmt.Sprintf("%q", "https://probe.example.com/"+strings.Repeat("x", MaxPublicURLLength)), wantMsg: "limit is 512"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, publicURLConfig(tt.in))
			if cfg != nil {
				t.Fatalf("Load returned a Config for an invalid risu.public_url (%s)", tt.name)
			}
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if want := "risu.public_url"; d.Path != want {
				t.Errorf("Path = %q, want %q", d.Path, want)
			}
			if !strings.Contains(d.Message, tt.wantMsg) {
				t.Errorf("message %q should contain %q", d.Message, tt.wantMsg)
			}
		})
	}
}

// TestRisuPublicURLEmptyMeansNotConfigured pins the absent/empty equivalence:
// both resolve to the empty string, which the snapshot renders by omitting the
// field.
func TestRisuPublicURLEmptyMeansNotConfigured(t *testing.T) {
	omitted, diags := loadString(t, `
risu:
  name: edge-1
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if omitted.Risu.PublicURL != "" {
		t.Errorf("omitted PublicURL = %q, want empty", omitted.Risu.PublicURL)
	}

	empty, diags := loadString(t, publicURLConfig(`""`))
	if diags.HasErrors() {
		t.Fatalf("unexpected errors for an empty public_url: %v", errorIDs(diags))
	}
	if empty.Risu.PublicURL != "" {
		t.Errorf("explicit empty PublicURL = %q, want empty", empty.Risu.PublicURL)
	}
}
