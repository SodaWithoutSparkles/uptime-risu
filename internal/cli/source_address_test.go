package cli

// `risu config show` renders the resolved outbound source address and each
// monitor's effective value (Phase 19), so an operator can see what the checks
// and webhook deliveries will bind.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRisuConfigShowSourceAddress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	const src = `
risu:
  networking:
    outbound_source_address: 10.8.0.2
monitors:
  - id: web
    type: http
    url: https://example.com/health
    source_address: 10.9.0.3
  - id: db
    type: tcp
    target: 10.0.0.9
    port: 5432
  - id: job
    type: script
    command: /bin/true
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

	var doc struct {
		Risu struct {
			Networking struct {
				OutboundSourceAddress string `yaml:"outbound_source_address"`
			} `yaml:"networking"`
		} `yaml:"risu"`
		Monitors []struct {
			ID            string `yaml:"id"`
			SourceAddress string `yaml:"source_address"`
		} `yaml:"monitors"`
	}
	if err := yaml.Unmarshal([]byte(h.stdoutText()), &doc); err != nil {
		t.Fatalf("config show output is not YAML: %v\n%s", err, h.stdoutText())
	}

	if got := doc.Risu.Networking.OutboundSourceAddress; got != "10.8.0.2" {
		t.Errorf("risu.networking.outbound_source_address = %q, want 10.8.0.2", got)
	}
	effective := map[string]string{}
	for _, m := range doc.Monitors {
		effective[m.ID] = m.SourceAddress
	}
	if got := effective["web"]; got != "10.9.0.3" {
		t.Errorf("web source_address = %q, want the override 10.9.0.3", got)
	}
	if got := effective["db"]; got != "10.8.0.2" {
		t.Errorf("db source_address = %q, want the inherited 10.8.0.2", got)
	}
	if got := effective["job"]; got != "" {
		t.Errorf("job source_address = %q, want empty: script monitors cannot bind", got)
	}

	if !strings.Contains(h.stdoutText(), "    outbound_source_address: 10.8.0.2") {
		t.Errorf("output does not render the global source address:\n%s", h.stdoutText())
	}
}
