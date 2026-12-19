package notify

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// shellQuote single-quotes a path for a `sh -c` script in tests.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// TestDeliverScriptStdinAndEnv covers §9.2: the canonical payload on stdin and
// the RISU_* environment contract.
func TestDeliverScriptStdinAndEnv(t *testing.T) {
	dir := t.TempDir()
	stdinPath := filepath.Join(dir, "stdin")
	envPath := filepath.Join(dir, "env")

	dest := &config.Destination{
		ID:      "script",
		Type:    config.DestinationTypeScript,
		Command: "sh",
		Args:    []string{"-c", fmt.Sprintf("cat > %s; env > %s", shellQuote(stdinPath), shellQuote(envPath))},
		Timeout: 5 * time.Second,
	}
	data := testData(model.KindMonitor, "web", model.StateUp, model.StateDown)
	data.Event = "opened"
	data.IncidentID = 42
	payload := `{"event":"opened","incident_id":42}`

	d := &Dispatcher{log: discardLogger()}
	if err := d.deliverScript(context.Background(), delivery{destination: dest, data: data, payload: payload}); err != nil {
		t.Fatalf("deliverScript: %v", err)
	}

	stdin, err := os.ReadFile(stdinPath)
	if err != nil {
		t.Fatalf("read stdin file: %v", err)
	}
	if string(stdin) != payload {
		t.Errorf("stdin = %q, want %q", stdin, payload)
	}

	env, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	for _, want := range []string{
		"RISU_EVENT_JSON=" + payload,
		"RISU_EVENT=opened",
		"RISU_RESOURCE_ID=web",
		"RISU_INCIDENT_ID=42",
	} {
		if !strings.Contains(string(env), want) {
			t.Errorf("environment missing %q", want)
		}
	}
}

// TestScriptEnvironmentIsAllowlisted covers §4.6/§5.3 for notification scripts:
// the child environment is the monitor-script allowlist plus the RISU_* event
// variables, not the daemon's whole environment. A secret that happens to be
// exported in the daemon process (an AWS credential, or any operator marker) must
// not reach the operator-supplied script.
func TestScriptEnvironmentIsAllowlisted(t *testing.T) {
	// Secrets and a marker in the daemon's environment: none of these may cross
	// into the child. t.Setenv restores the process environment after the test.
	t.Setenv("RISU_QA_SECRET_MARKER", "leak-marker")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "leak-aws-secret")

	dir := t.TempDir()
	envPath := filepath.Join(dir, "env")

	dest := &config.Destination{
		ID:      "script",
		Type:    config.DestinationTypeScript,
		Command: "sh",
		// Sorted so the assertion is about membership, not OS ordering.
		Args:    []string{"-c", "env | sort > " + shellQuote(envPath)},
		Timeout: 5 * time.Second,
	}
	data := testData(model.KindMonitor, "web", model.StateUp, model.StateDown)
	data.Event = "opened"
	data.IncidentID = 7
	payload := `{"event":"opened","incident_id":7}`

	d := &Dispatcher{log: discardLogger()}
	if err := d.deliverScript(context.Background(), delivery{destination: dest, data: data, payload: payload}); err != nil {
		t.Fatalf("deliverScript: %v", err)
	}

	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	env := string(raw)

	// The names must be absent even in a `NAME=value` line, so search the whole
	// text: a leaked marker is a leak wherever it appears.
	for _, secret := range []string{"RISU_QA_SECRET_MARKER", "AWS_SECRET_ACCESS_KEY"} {
		if strings.Contains(env, secret) {
			t.Errorf("script environment leaked %s:\n%s", secret, env)
		}
	}

	// The allowlist and the RISU_* contract are present.
	lines := make(map[string]bool, 16)
	for _, line := range strings.Split(env, "\n") {
		if key, _, ok := strings.Cut(line, "="); ok {
			lines[key] = true
		}
	}
	for _, want := range []string{"PATH", "RISU_EVENT", "RISU_EVENT_JSON", "RISU_RESOURCE_ID", "RISU_INCIDENT_ID"} {
		if !lines[want] {
			t.Errorf("script environment missing %s:\n%s", want, env)
		}
	}
	if got, want := env, "RISU_EVENT=opened"; !strings.Contains(got, want) {
		t.Errorf("RISU_EVENT = %q, want %q", got, want)
	}
	if !strings.Contains(env, "RISU_EVENT_JSON="+payload) {
		t.Errorf("RISU_EVENT_JSON does not mirror the payload:\n%s", env)
	}
}

// TestDeliverScriptNonZeroFails covers the exit-code contract: non-zero is a
// failed attempt carrying bounded output.
func TestDeliverScriptNonZeroFails(t *testing.T) {
	dest := &config.Destination{
		ID:      "script",
		Type:    config.DestinationTypeScript,
		Command: "sh",
		Args:    []string{"-c", "echo boom >&2; exit 3"},
		Timeout: 5 * time.Second,
	}
	d := &Dispatcher{log: discardLogger()}
	err := d.deliverScript(context.Background(), delivery{destination: dest, data: testData(model.KindMonitor, "web", model.StateUp, model.StateDown), payload: `{}`})
	mustErr(t, err)
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("error = %v, want it to carry the bounded output", err)
	}
}

// TestDeliverScriptRenderingErrorIsFailure covers "rendering errors are
// delivery failures": the executable never runs.
func TestDeliverScriptRenderingErrorIsFailure(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "ran")
	dest := &config.Destination{
		ID:      "script",
		Type:    config.DestinationTypeScript,
		Command: "sh",
		Args:    []string{"-c", "touch " + shellQuote(sentinel), "{{.NotAVariable}}"},
		Timeout: 5 * time.Second,
	}
	d := &Dispatcher{log: discardLogger()}
	err := d.deliverScript(context.Background(), delivery{destination: dest, data: testData(model.KindMonitor, "web", model.StateUp, model.StateDown), payload: `{}`})
	mustErr(t, err)
	if _, statErr := os.Stat(sentinel); statErr == nil {
		t.Errorf("script ran despite a rendering error")
	}
}

// TestDeliverScriptTimeout covers the destination timeout.
func TestDeliverScriptTimeout(t *testing.T) {
	dest := &config.Destination{
		ID:      "script",
		Type:    config.DestinationTypeScript,
		Command: "sh",
		Args:    []string{"-c", "sleep 5"},
		Timeout: 100 * time.Millisecond,
	}
	d := &Dispatcher{log: discardLogger()}
	err := d.deliverScript(context.Background(), delivery{destination: dest, data: testData(model.KindMonitor, "web", model.StateUp, model.StateDown), payload: `{}`})
	mustErr(t, err)
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %v, want a timeout", err)
	}
}
