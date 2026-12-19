package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// --- helpers ---------------------------------------------------------------

// loadFixture loads a testdata fixture and fails when it produces a structural
// error: every fixture that is expected to be valid goes through here, so an
// accidental error anywhere in the merge, default or group code is caught by
// the fixture that should be clean.
func loadFixture(t *testing.T, name string) (*Config, Diagnostics) {
	t.Helper()
	cfg, diags := Load(filepath.Join("testdata", name), Options{})
	if diags.HasErrors() {
		t.Fatalf("Load(%s) reported unexpected errors: %v", name, errorIDs(diags))
	}
	if cfg == nil {
		t.Fatalf("Load(%s) returned a nil Config with no errors", name)
	}
	return cfg, diags
}

// loadString writes a configuration to a temporary file and loads it. It is for
// the cases small enough that a fixture file would be harder to read than the
// YAML beside the expectation.
func loadString(t *testing.T, src string) (*Config, Diagnostics) {
	t.Helper()
	return loadStringWithOptions(t, src, Options{})
}

// loadStringWithOptions is loadString with an explicit Options value, for the
// cases that need to inject the executable lookup (Options.lookPath) so the
// expectation does not depend on the host's PATH.
func loadStringWithOptions(t *testing.T, src string, opts Options) (*Config, Diagnostics) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write temporary configuration: %v", err)
	}
	return Load(path, opts)
}

func ids(diags []Diagnostic) []string {
	out := make([]string, 0, len(diags))
	for _, d := range diags {
		out = append(out, d.ID)
	}
	return out
}

func errorIDs(d Diagnostics) []string   { return ids(d.Errors) }
func warningIDs(d Diagnostics) []string { return ids(d.Warnings) }

func hasID(list []string, id string) bool { return slices.Contains(list, id) }

func findDiagnostic(t *testing.T, list []Diagnostic, id string) Diagnostic {
	t.Helper()
	for _, d := range list {
		if d.ID == id {
			return d
		}
	}
	t.Fatalf("no diagnostic with id %q in %v", id, ids(list))
	return Diagnostic{}
}

// --- valid configurations --------------------------------------------------

func TestLoadMinimalFile(t *testing.T) {
	cfg, diags := loadFixture(t, "minimal.yaml")

	if len(diags.Warnings) != 0 {
		t.Errorf("minimal.yaml produced warnings: %v", warningIDs(diags))
	}
	if len(diags.Errors) != 0 {
		t.Errorf("minimal.yaml produced errors: %v", errorIDs(diags))
	}
	if want := (Counts{Monitors: 1, Groups: 1}); diags.Counts != want {
		t.Errorf("Diagnostics.Counts = %+v, want %+v", diags.Counts, want)
	}
	if got := cfg.Counts(); got != (Counts{Monitors: 1, Groups: 1}) {
		t.Errorf("Config.Counts() = %+v", got)
	}
	if want := []string{filepath.Join("testdata", "minimal.yaml")}; !slices.Equal(cfg.Files, want) {
		t.Errorf("Config.Files = %v, want %v", cfg.Files, want)
	}

	if want := (Risu{
		Name:              "edge-1",
		Listen:            "127.0.0.1:8080",
		DataDir:           "/var/lib/risu",
		Concurrency:       16,
		ScriptConcurrency: 8,
		Timezone:          "UTC",
	}); !slices.Equal(cfg.Risu.CORSOrigins, want.CORSOrigins) ||
		cfg.Risu.Name != want.Name || cfg.Risu.Listen != want.Listen ||
		cfg.Risu.DataDir != want.DataDir || cfg.Risu.Concurrency != want.Concurrency ||
		cfg.Risu.ScriptConcurrency != want.ScriptConcurrency || cfg.Risu.Timezone != want.Timezone {
		t.Errorf("Config.Risu = %+v, want %+v", cfg.Risu, want)
	}

	api := cfg.MonitorByID["api"]
	if api == nil {
		t.Fatal("monitor api was not resolved")
	}
	if api.Type != MonitorTypeHTTP || api.HTTP == nil {
		t.Fatalf("api = %+v, want an http monitor", api)
	}
	if api.Name != "Public API" {
		t.Errorf("api.Name = %q, want the declared display name", api.Name)
	}
	if api.HTTP.Method != "GET" {
		t.Errorf("api.HTTP.Method = %q, want the GET default", api.HTTP.Method)
	}
	if !slices.Equal(api.HTTP.ExpectStatus, []Range{{200, 200}}) || api.HTTP.ExpectBody != "ok" {
		t.Errorf("api.HTTP = %+v", api.HTTP)
	}
	if api.Enabled != true || api.Published != false {
		t.Errorf("api Enabled=%v Published=%v, want true and false by default (§5.1)", api.Enabled, api.Published)
	}
	if api.FailureThreshold != 1 || api.RecoveryThreshold != 1 {
		t.Errorf("thresholds = %d/%d, want 1/1 by default (§5.4.2)", api.FailureThreshold, api.RecoveryThreshold)
	}
	if api.RichMetadata != RichMetadataOff {
		t.Errorf("api.RichMetadata = %q, want off by default", api.RichMetadata)
	}

	web := cfg.GroupByID["web-stack"]
	if web == nil {
		t.Fatal("group web-stack was not resolved")
	}
	if web.Policy != model.PolicyAll {
		t.Errorf("web.Policy = %q", web.Policy)
	}
	if web.QuorumThreshold != 1 || web.DegradedFloor != 1 {
		t.Errorf("web thresholds = quorum %d floor %d, want 1 and 1 (§6.2.1)", web.QuorumThreshold, web.DegradedFloor)
	}
	if web.TolerateDegraded != nil {
		t.Errorf("web.TolerateDegraded = %v, want nil (unlimited, §6.4)", *web.TolerateDegraded)
	}
	if want := []Member{{ID: "api", Kind: model.KindMonitor, Weight: 1, Enabled: true}}; !slices.Equal(web.Members, want) {
		t.Errorf("web.Members = %+v, want %+v", web.Members, want)
	}
}

// TestLoadDirectoryMergesFiles is the §2.3 test: a directory of files merges
// into one tree, later files override scalars per key, and sequences append in
// filename order.
func TestLoadDirectoryMergesFiles(t *testing.T) {
	cfg, diags := loadFixture(t, "merge")

	if len(diags.Warnings) != 0 {
		t.Errorf("merge fixture produced warnings: %v", warningIDs(diags))
	}

	wantFiles := []string{
		filepath.Join("testdata", "merge", "10-base.yaml"),
		filepath.Join("testdata", "merge", "20-overlay.yaml"),
	}
	if !slices.Equal(cfg.Files, wantFiles) {
		t.Errorf("Config.Files = %v, want %v", cfg.Files, wantFiles)
	}

	// Per-key override: `name` is replaced by the later file, `listen` and
	// `concurrency` are not declared there and survive from the first.
	if cfg.Risu.Name != "overlay" {
		t.Errorf("Risu.Name = %q, want the later file's value", cfg.Risu.Name)
	}
	if cfg.Risu.Listen != "127.0.0.1:8080" {
		t.Errorf("Risu.Listen = %q, want the first file's value", cfg.Risu.Listen)
	}
	if cfg.Risu.Concurrency != 4 {
		t.Errorf("Risu.Concurrency = %d, want 4 from the first file", cfg.Risu.Concurrency)
	}
	if cfg.Risu.ScriptConcurrency != 2 {
		t.Errorf("Risu.ScriptConcurrency = %d, want 2 from the later file", cfg.Risu.ScriptConcurrency)
	}
	// `networking:` merges per key like the rest of `risu:`.
	if cfg.Risu.Networking.ReadTimeout != 45*time.Second {
		t.Errorf("Risu.Networking.ReadTimeout = %s, want 45s from the first file", cfg.Risu.Networking.ReadTimeout)
	}
	if cfg.Risu.Networking.IdleTimeout != 3*time.Minute {
		t.Errorf("Risu.Networking.IdleTimeout = %s, want 3m from the later file", cfg.Risu.Networking.IdleTimeout)
	}

	// defaults merges per key too: interval from the first file, timeout added
	// by the second.
	if cfg.Defaults.Interval != 30*time.Second || cfg.Defaults.Timeout != 5*time.Second {
		t.Errorf("Defaults = %+v, want interval 30s and timeout 5s", cfg.Defaults)
	}
	if cfg.Defaults.MaxAge != 90*time.Second {
		t.Errorf("Defaults.MaxAge = %s, want max(3*30s, 60s) = 90s (§5.4.4)", cfg.Defaults.MaxAge)
	}

	// Sequences append in file order.
	if len(cfg.Monitors) != 2 || cfg.Monitors[0].ID != "api" || cfg.Monitors[1].ID != "db" {
		t.Fatalf("Monitors = %v, want [api db] appended in file order", monitorIDs(cfg.Monitors))
	}
	if cfg.Monitors[1].TCP == nil || cfg.Monitors[1].TCP.Port != 5432 {
		t.Errorf("db = %+v, want the tcp block from the later file", cfg.Monitors[1].TCP)
	}
	if len(cfg.Groups) != 2 || cfg.Groups[0].ID != "web" || cfg.Groups[1].ID != "db-cluster" {
		t.Fatalf("Groups = %v, want [web db-cluster] appended in file order", groupIDs(cfg.Groups))
	}

	// Indices follow the merged order, which is what diagnostic paths report.
	if cfg.Monitors[1].Index != 1 || cfg.Groups[1].Index != 1 {
		t.Errorf("indices = %d/%d, want 1/1", cfg.Monitors[1].Index, cfg.Groups[1].Index)
	}
}

func TestLoadDirectoryAcceptsYmlExtension(t *testing.T) {
	cfg, diags := loadFixture(t, "mixed")
	if diags.HasErrors() {
		t.Fatalf("errors: %v", errorIDs(diags))
	}
	if got := monitorIDs(cfg.Monitors); !slices.Equal(got, []string{"api", "db"}) {
		t.Errorf("Monitors = %v, want both files loaded in filename order", got)
	}
}

func monitorIDs(ms []*Monitor) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.ID)
	}
	return out
}

func groupIDs(gs []*Group) []string {
	out := make([]string, 0, len(gs))
	for _, g := range gs {
		out = append(out, g.ID)
	}
	return out
}

// --- defaults --------------------------------------------------------------

func TestDefaultsResolution(t *testing.T) {
	const httpMonitor = `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`

	tests := []struct {
		name            string
		src             string
		wantGlobal      Defaults
		wantInterval    time.Duration
		wantTimeout     time.Duration
		wantMaxAge      time.Duration
		wantDescription string
	}{
		{
			name:            "spec fallbacks when nothing is configured",
			src:             httpMonitor,
			wantGlobal:      Defaults{Interval: 30 * time.Second, Timeout: 10 * time.Second, MaxAge: 90 * time.Second},
			wantInterval:    30 * time.Second,
			wantTimeout:     10 * time.Second,
			wantMaxAge:      90 * time.Second,
			wantDescription: "interval 30s, timeout 10s, max_age max(3*30s, 60s) = 90s",
		},
		{
			name: "global interval and timeout, max_age derived with the 60s floor",
			src: httpMonitor + `
defaults:
  interval: 5s
  timeout: 1s
`,
			wantGlobal:      Defaults{Interval: 5 * time.Second, Timeout: time.Second, MaxAge: 60 * time.Second},
			wantInterval:    5 * time.Second,
			wantTimeout:     time.Second,
			wantMaxAge:      60 * time.Second,
			wantDescription: "3*5s is below the 60s floor, so the floor applies",
		},
		{
			name: "explicit global max_age is used verbatim",
			src: httpMonitor + `
defaults:
  interval: 5s
  timeout: 1s
  max_age: 10m
`,
			wantGlobal:   Defaults{Interval: 5 * time.Second, Timeout: time.Second, MaxAge: 10 * time.Minute},
			wantInterval: 5 * time.Second,
			wantTimeout:  time.Second,
			wantMaxAge:   10 * time.Minute,
		},
		{
			name: "monitor override leaves max_age derived from the global interval",
			src: `
defaults:
  interval: 5m
  timeout: 30s
` + httpMonitor,
			wantGlobal:   Defaults{Interval: 5 * time.Minute, Timeout: 30 * time.Second, MaxAge: 15 * time.Minute},
			wantInterval: 5 * time.Minute,
			wantTimeout:  30 * time.Second,
			wantMaxAge:   15 * time.Minute,
		},
		{
			name: "per-monitor interval derives that monitor's max_age",
			src: `
defaults:
  interval: 30s
  timeout: 10s
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    interval: 20s
`,
			wantGlobal:      Defaults{Interval: 30 * time.Second, Timeout: 10 * time.Second, MaxAge: 90 * time.Second},
			wantInterval:    20 * time.Second,
			wantTimeout:     10 * time.Second,
			wantMaxAge:      60 * time.Second,
			wantDescription: "max(3*20s, 60s) = 60s, from the monitor's own interval (§5.4.4)",
		},
		{
			name: "monitor max_age overrides the global default",
			src: `
defaults:
  interval: 30s
  timeout: 10s
  max_age: 5m
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    max_age: 48h
`,
			wantGlobal:   Defaults{Interval: 30 * time.Second, Timeout: 10 * time.Second, MaxAge: 5 * time.Minute},
			wantInterval: 30 * time.Second,
			wantTimeout:  10 * time.Second,
			wantMaxAge:   48 * time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if cfg.Defaults != tt.wantGlobal {
				t.Errorf("Defaults = %+v, want %+v (%s)", cfg.Defaults, tt.wantGlobal, tt.wantDescription)
			}
			m := cfg.MonitorByID["api"]
			if m.Interval != tt.wantInterval || m.Timeout != tt.wantTimeout || m.MaxAge != tt.wantMaxAge {
				t.Errorf("effective interval/timeout/max_age = %s/%s/%s, want %s/%s/%s (%s)",
					m.Interval, m.Timeout, m.MaxAge, tt.wantInterval, tt.wantTimeout, tt.wantMaxAge, tt.wantDescription)
			}
		})
	}
}

// TestMaxAgeZeroDisablesStaleness pins §5.4.2: `max_age: 0` is legal, resolves
// to zero, and produces no staleness warning.
func TestMaxAgeZeroDisablesStaleness(t *testing.T) {
	cfg, diags := loadFixture(t, "valid/max_age_zero.yaml")

	m := cfg.MonitorByID["legacy-appliance"]
	if m.MaxAge != 0 {
		t.Fatalf("MaxAge = %s, want 0 (staleness disabled)", m.MaxAge)
	}
	if got := warningIDs(diags); len(got) != 0 {
		t.Errorf("warnings = %v, want none: max_age 0 is a deliberate choice, not a warning", got)
	}
}

// TestGlobalMaxAgeZeroIsInherited covers the other way to disable staleness:
// a global default of 0 with nothing overriding it.
func TestGlobalMaxAgeZeroIsInherited(t *testing.T) {
	cfg, diags := loadString(t, `
defaults:
  interval: 30s
  timeout: 10s
  max_age: 0
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if got := cfg.MonitorByID["api"].MaxAge; got != 0 {
		t.Errorf("MaxAge = %s, want 0 inherited from the global default", got)
	}
	if got := warningIDs(diags); len(got) != 0 {
		t.Errorf("warnings = %v, want none", got)
	}
}

// --- counts, files and paths ----------------------------------------------

// TestCountsAreReportedForInvalidConfigurations pins the requirement the JSON
// output depends on: an invalid configuration still declares monitors and
// groups, and the counts come from the tree, not from the resolved Config
// (which is nil).
func TestCountsAreReportedForInvalidConfigurations(t *testing.T) {
	cfg, diags := Load(filepath.Join("testdata", "errors", "group.unknown_member.yaml"), Options{})
	if cfg != nil {
		t.Fatal("Config must be nil when a structural error is present (§4.2)")
	}
	if want := (Counts{Monitors: 1, Groups: 1}); diags.Counts != want {
		t.Errorf("Diagnostics.Counts = %+v, want %+v", diags.Counts, want)
	}
}

func TestDirectoryWithoutConfigFilesIsAnError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not a configuration"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, diags := Load(dir, Options{})
	if cfg != nil {
		t.Fatal("Config must be nil for a directory with no configuration files")
	}
	if got := errorIDs(diags); !slices.Equal(got, []string{ErrNotFound}) {
		t.Fatalf("errors = %v, want [%s]", got, ErrNotFound)
	}
}

func TestMissingPathIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "does-not-exist.yaml")
	cfg, diags := Load(path, Options{})
	if cfg != nil {
		t.Fatal("Config must be nil for a missing path")
	}
	if got := errorIDs(diags); !slices.Equal(got, []string{ErrNotFound}) {
		t.Fatalf("errors = %v, want [%s]", got, ErrNotFound)
	}
	if msg := diags.Errors[0].Message; !strings.Contains(msg, "does-not-exist.yaml") {
		t.Errorf("message %q should name the missing path", msg)
	}
}

// TestOptionsStrictDoesNotChangeLoading pins the frozen contract: --strict is
// the CLI's exit-code policy, and the loader behaves identically either way.
func TestOptionsStrictDoesNotChangeLoading(t *testing.T) {
	path := filepath.Join("testdata", "warnings", "stale.long_unknown_window.yaml")
	_, plain := Load(path, Options{})
	_, strict := Load(path, Options{Strict: true})

	if got, want := errorIDs(strict), errorIDs(plain); !slices.Equal(got, want) {
		t.Errorf("strict errors = %v, want the same as plain %v", got, want)
	}
	if got, want := warningIDs(strict), warningIDs(plain); !slices.Equal(got, want) {
		t.Errorf("strict warnings = %v, want the same as plain %v", got, want)
	}
}
