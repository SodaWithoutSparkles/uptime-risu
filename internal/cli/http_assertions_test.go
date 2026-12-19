// Phase 6: `risu config show` must render the HTTP assertion keys it resolved,
// not silently drop the ones added in this phase. The text output is YAML, so
// the test decodes it and pins both the rendered values and their shapes: a
// single code stays an integer, a range stays a "lo-hi" string.
package cli

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestHTTPAssertionsConfigShow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "risu.yaml")
	src := `risu:
  name: edge-1

monitors:
  - id: web
    type: http
    url: https://example.com/health
    expect_status: [200, "204-299"]
    expect_body: ok
    expect_body_regex: "ok:\\s+\\d+"
    follow_redirects: false
    max_redirects: 3
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

	out := h.stdoutText()
	var doc struct {
		Monitors []struct {
			ExpectStatus    []any  `yaml:"expect_status"`
			ExpectBodyRegex string `yaml:"expect_body_regex"`
			FollowRedirects *bool  `yaml:"follow_redirects"`
			MaxRedirects    *int   `yaml:"max_redirects"`
		} `yaml:"monitors"`
	}
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("config show did not render YAML: %v\n%s", err, out)
	}
	if len(doc.Monitors) != 1 {
		t.Fatalf("got %d monitors, want 1:\n%s", len(doc.Monitors), out)
	}
	m := doc.Monitors[0]

	if len(m.ExpectStatus) != 2 {
		t.Fatalf("expect_status = %v, want 2 entries", m.ExpectStatus)
	}
	if code, ok := m.ExpectStatus[0].(int); !ok || code != 200 {
		t.Errorf("expect_status[0] = %#v, want the integer 200", m.ExpectStatus[0])
	}
	if rng, ok := m.ExpectStatus[1].(string); !ok || rng != "204-299" {
		t.Errorf("expect_status[1] = %#v, want the string \"204-299\"", m.ExpectStatus[1])
	}

	if m.ExpectBodyRegex != redactedValue {
		t.Errorf("expect_body_regex = %q, want %q", m.ExpectBodyRegex, redactedValue)
	}

	if m.FollowRedirects == nil {
		t.Error("follow_redirects is missing, want the configured false")
	} else if *m.FollowRedirects {
		t.Error("follow_redirects = true, want the configured false")
	}

	if m.MaxRedirects == nil {
		t.Error("max_redirects is missing, want the configured 3")
	} else if *m.MaxRedirects != 3 {
		t.Errorf("max_redirects = %d, want the configured 3", *m.MaxRedirects)
	}
}
