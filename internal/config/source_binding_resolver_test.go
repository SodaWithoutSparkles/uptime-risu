package config

// Tests for the source-binding loopback-resolver warning: a configured
// outbound source address cannot be used through a loopback stub resolver such
// as systemd-resolved, so the loader reports it as an environmental warning.
// The resolver file is injectable so the expectations do not depend on the
// host's /etc/resolv.conf.

import (
	"os"
	"path/filepath"
	"testing"
)

const loopbackResolverGlobalSourceYAML = `
risu:
  networking:
    outbound_source_address: 10.8.0.2
monitors:
  - id: web
    type: http
    url: https://example.com/health
`

const loopbackResolverMonitorSourceYAML = `
monitors:
  - id: web
    type: http
    url: https://example.com/health
    source_address: 10.8.0.2
`

const loopbackResolverNoSourceYAML = `
monitors:
  - id: web
    type: http
    url: https://example.com/health
`

const loopbackResolverLoopbackGlobalSourceYAML = `
risu:
  networking:
    outbound_source_address: 127.0.0.1
monitors:
  - id: web
    type: http
    url: https://example.com/health
`

const loopbackResolverLoopbackMonitorSourceYAML = `
monitors:
  - id: web
    type: http
    url: https://example.com/health
    source_address: 127.0.0.2
`

// loopbackResolverMixedMonitorSourcesYAML has one loopback and one LAN source,
// both on monitors: the LAN one makes the warning fire, while the location is
// the first effective source, as with any other diagnostic.
const loopbackResolverMixedMonitorSourcesYAML = `
monitors:
  - id: local
    type: http
    url: https://example.com/health
    source_address: 127.0.0.2
  - id: lan
    type: http
    url: https://example.com/health
    source_address: 10.8.0.2
`

// loopbackResolverLoopbackGlobalLANMonitorYAML has a loopback global default and
// a monitor override on the LAN. The global key wins the location because it is
// the first effective source, exactly as before this predicate was narrowed.
const loopbackResolverLoopbackGlobalLANMonitorYAML = `
risu:
  networking:
    outbound_source_address: 127.0.0.1
monitors:
  - id: web
    type: http
    url: https://example.com/health
    source_address: 10.8.0.2
`

// loadWithResolverConf writes the configuration and, when resolvConf is not
// empty, the resolver configuration beside it. An empty resolvConf leaves the
// path unreadable on purpose: the loader cannot inspect it and must stay quiet.
func loadWithResolverConf(t *testing.T, configuration, resolvConf string) (*Config, Diagnostics, string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "risu.yaml")
	if err := os.WriteFile(cfgPath, []byte(configuration), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	resolvPath := filepath.Join(dir, "resolv.conf")
	if resolvConf != "" {
		if err := os.WriteFile(resolvPath, []byte(resolvConf), 0o600); err != nil {
			t.Fatalf("write resolv.conf: %v", err)
		}
	}
	cfg, diags := Load(cfgPath, Options{resolvConfPath: resolvPath})
	return cfg, diags, cfgPath
}

// TestLoopbackResolverWarning pins the trigger: at least one effective source
// address is configured and is not a loopback address, and every nameserver the
// host resolver file lists is a loopback address. A loopback stub accepts
// loopback-sourced queries, so loopback-only sources are safe and stay silent.
// The configuration still loads; only the environmental warning is recorded, at
// the key that configured the first source.
func TestLoopbackResolverWarning(t *testing.T) {
	tests := []struct {
		name       string
		config     string
		resolvConf string
		wantPath   string
	}{
		{
			name:       "global source, every nameserver loopback",
			config:     loopbackResolverGlobalSourceYAML,
			resolvConf: "nameserver 127.0.0.53\nnameserver ::1\n",
			wantPath:   "risu.networking.outbound_source_address",
		},
		{
			name:       "monitor override, every nameserver loopback",
			config:     loopbackResolverMonitorSourceYAML,
			resolvConf: "nameserver 127.0.0.53 # systemd-resolved stub\n",
			wantPath:   "monitors[0].source_address",
		},
		{
			name:       "loopback global source, every nameserver loopback",
			config:     loopbackResolverLoopbackGlobalSourceYAML,
			resolvConf: "nameserver 127.0.0.53\n",
		},
		{
			name:       "loopback monitor source, every nameserver loopback",
			config:     loopbackResolverLoopbackMonitorSourceYAML,
			resolvConf: "nameserver 127.0.0.53\n",
		},
		{
			name:       "mixed loopback and LAN monitor sources",
			config:     loopbackResolverMixedMonitorSourcesYAML,
			resolvConf: "nameserver 127.0.0.53\n",
			wantPath:   "monitors[0].source_address",
		},
		{
			name:       "loopback global source with a LAN monitor override",
			config:     loopbackResolverLoopbackGlobalLANMonitorYAML,
			resolvConf: "nameserver 127.0.0.53\n",
			wantPath:   "risu.networking.outbound_source_address",
		},
		{
			name:       "mixed loopback and non-loopback nameservers",
			config:     loopbackResolverGlobalSourceYAML,
			resolvConf: "nameserver 127.0.0.53\nnameserver 1.1.1.1\n",
		},
		{
			name:       "only non-loopback nameservers",
			config:     loopbackResolverGlobalSourceYAML,
			resolvConf: "nameserver 1.1.1.1\nnameserver 9.9.9.9\n",
		},
		{
			name:       "no configured source",
			config:     loopbackResolverNoSourceYAML,
			resolvConf: "nameserver 127.0.0.1\n",
		},
		{
			name:       "resolver file unreadable",
			config:     loopbackResolverGlobalSourceYAML,
			resolvConf: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags, cfgPath := loadWithResolverConf(t, tt.config, tt.resolvConf)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if cfg == nil {
				t.Fatal("Config is nil for a warning-only configuration")
			}

			if tt.wantPath == "" {
				if hasID(warningIDs(diags), WarnSourceBindingLoopbackResolver) {
					t.Fatalf("warnings = %v, want no %s", warningIDs(diags), WarnSourceBindingLoopbackResolver)
				}
				return
			}

			d := findDiagnostic(t, diags.Warnings, WarnSourceBindingLoopbackResolver)
			if d.Severity != SeverityWarning {
				t.Errorf("severity = %q, want warning", d.Severity)
			}
			if d.Path != tt.wantPath {
				t.Errorf("Path = %q, want %q", d.Path, tt.wantPath)
			}
			if d.File != cfgPath {
				t.Errorf("File = %q, want %q", d.File, cfgPath)
			}
			if d.Message != loopbackResolverMessage {
				t.Errorf("Message = %q, want %q", d.Message, loopbackResolverMessage)
			}
			if d.Suppressed {
				t.Error("warning is suppressed without a warnings.suppressed entry")
			}
			if !d.NodeLevel {
				t.Error("NodeLevel = false, want true: the warning describes the node, so the API projection omits the local location")
			}
			if len(cfg.Warnings) != len(diags.Warnings) {
				t.Errorf("Config.Warnings = %d entries, Diagnostics.Warnings = %d", len(cfg.Warnings), len(diags.Warnings))
			}
		})
	}
}

// TestLoopbackResolverWarningIsNotSuppressible pins the warning's class: like
// config.data_dir_unwritable it describes the host at load time, so it is not in
// the closed set warnings.suppressed accepts.
func TestLoopbackResolverWarningIsNotSuppressible(t *testing.T) {
	const src = `
warnings:
  suppressed: [networking.source_binding_loopback_resolver]
risu:
  networking:
    outbound_source_address: 10.8.0.2
`
	_, diags, _ := loadWithResolverConf(t, src, "nameserver 127.0.0.1\n")
	if IsKnownWarningID(WarnSourceBindingLoopbackResolver) {
		t.Fatal("the loopback-resolver warning must not be a suppressible warning id")
	}
	if !hasID(errorIDs(diags), ErrSuppressionUnknownID) {
		t.Fatalf("errors = %v, want %s", errorIDs(diags), ErrSuppressionUnknownID)
	}
}
