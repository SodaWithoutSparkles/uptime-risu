package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestRisuConfigPathFile: a single file is printed as given, one line, no
// decoration, so `$(risu config path)` is directly usable.
func TestRisuConfigPathFile(t *testing.T) {
	h := newHarness(t)
	path := fixture(t, "clean.yaml")

	wantExit(t, risu(h.env, []string{"config", "path", "--config", path}), ExitOK, h)

	if got, want := h.stdoutText(), path+"\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if got := h.stderrText(); got != "" {
		t.Errorf("stderr = %q, want nothing", got)
	}
}

// TestRisuConfigPathDirectory: a directory merge lists every *.yaml/*.yml file
// in the loader's order (sorted), so the operator sees exactly what was loaded.
func TestRisuConfigPathDirectory(t *testing.T) {
	dir := t.TempDir()
	// Written out of order on purpose: the output is sorted, not readdir order.
	for _, name := range []string{"b.yaml", "a.yml"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("risu:\n  name: edge-1\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	// A non-configuration file must not be listed.
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignored"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "path", "--config", dir}), ExitOK, h)

	want := []string{filepath.Join(dir, "a.yml"), filepath.Join(dir, "b.yaml")}
	sort.Strings(want)
	if got := h.lines(); !equalStrings(got, want) {
		t.Errorf("lines = %v, want %v", got, want)
	}
}

// TestRisuConfigPathNotFound: with nothing to discover, the path command uses
// the existing configuration-not-found diagnostic and exits 2, like validate.
func TestRisuConfigPathNotFound(t *testing.T) {
	h := newHarness(t)
	h.env.stat = existsOnly()

	wantExit(t, risu(h.env, []string{"config", "path"}), ExitUsage, h)

	if got := h.stdoutText(); got != "" {
		t.Errorf("stdout = %q, want nothing", got)
	}
	if !strings.Contains(h.stderrText(), "no configuration file found") {
		t.Errorf("stderr = %q, want the configuration-not-found diagnostic", h.stderrText())
	}
	for _, candidate := range []string{"--config", "$RISU_CONFIG", "$PWD/risu.yaml", "$PWD/risu.yml", etcConfig} {
		if !strings.Contains(h.stderrText(), candidate) {
			t.Errorf("stderr %q does not name the candidate %q", h.stderrText(), candidate)
		}
	}
}

// TestRisuConfigShowRedactsSecrets is the Phase 6 gate (§16): the resolved
// configuration is rendered as YAML, and every value the configuration knows to
// be a secret is replaced. The assertion is both local (each field's value) and
// global (no resolved secret substring survives anywhere in the document).
func TestRisuConfigShowRedactsSecrets(t *testing.T) {
	const (
		literalSecret       = "literal-access-secret-9d3f-0123456789abcdef"
		fileSecret          = "file-access-secret-8c2e-0123456789abcdef"
		envSecret           = "env-access-secret-7b1a-0123456789abcdef"
		notifToken          = "notification-token-secret-6a4d"
		urlPassword         = "url-password-secret-5f3c"
		notifHeaderSecret   = "notification-header-secret-4e2b"
		monitorHeaderSecret = "monitor-header-secret-3d1a"
		monitorURLPassword  = "monitor-url-password-secret-2c0f"
		monitorCookieSecret = "monitor-cookie-secret-1b9e"
		mixedCookieSecret   = "monitor-mixed-cookie-secret-0a8d"
		monitorXAuthSecret  = "monitor-xauth-secret-9f7c"
		monitorAPIKeySecret = "monitor-apikey-secret-8e6b"
		pushEnvSecret       = "env-push-secret-7b1a-0123456789abcdef"
		pushLiteralSecret   = "literal-push-secret-9d3f-0123456789abcdef"
		destCookieSecret    = "destination-cookie-secret-7d5a"
		destXAuthSecret     = "destination-xauth-secret-6c49"
		destAPIKeySecret    = "destination-apikey-secret-5b38"
	)

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "bob.token")
	if err := os.WriteFile(tokenFile, []byte(fileSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	t.Setenv("RISU_TEST_CAROL_TOKEN", envSecret)
	t.Setenv("RISU_TEST_PUSH_TOKEN", pushEnvSecret)

	path := filepath.Join(dir, "risu.yaml")
	cfg := fmt.Sprintf(`risu:
  name: edge-1
  listen: 127.0.0.1:8080
  data_dir: /var/lib/risu
  concurrency: 4
  script_concurrency: 1
  timezone: UTC

defaults:
  interval: 30s
  timeout: 10s

monitors:
  - id: api
    type: http
    name: Public API
    published: true
    url: https://example.com/healthz
    expect_status: [200, 204]
    expect_body: ok
    headers:
      Authorization: Bearer %s
      X-Event: ping
      cOoKiE: mixed=%s
  - id: db
    type: tcp
    target: 10.0.0.9
    port: 5432
  - id: ping
    type: icmp
    target: 10.0.0.10
    count: 3
    icmp_dialect: iputils
  - id: check
    type: script
    command: /bin/true
    args: ["--fast"]
  - id: secured
    type: http
    url: https://api-user:%s@api.example.test/health
    headers:
      Cookie: session=%s
      X-Auth: %s
      x-Api-Key: %s
      X-Trace: keep-me
  - id: heartbeat
    type: push
    interval: 1h
    push:
      token_env: RISU_TEST_PUSH_TOKEN
      extract: [msg, ping]
  - id: heartbeat-literal
    type: push
    interval: 1h
    push:
      token: %s

groups:
  - id: web
    policy: weighted
    published: true
    members: [api, db]
    quorum_threshold: 2
    degraded_floor: 1
    tolerate_degraded: 0
    roll_up: false
    weights:
      api: 2
      db: 1

notifications:
  coalesce_window: 5s
  destinations:
    - id: pager
      type: webhook
      url: https://bot:%s@hooks.example.com/notify
      token: %s
      allow_private: true
      headers:
        Authorization: Bearer %s
        Cookie: sid=%s
        X-Auth: %s
        ApiKey: %s
        X-Event: "{{.Event}}"
      body: '{"event":"{{.Event}}"}'
    - id: runner
      type: script
      command: /bin/true
    - id: useronly
      type: webhook
      url: https://webhook-user@hooks.example.com/notify

access:
  public_status: true
  tokens:
    - name: alice
      role: admin
      token: %s
    - name: bob
      role: viewer
      token_file: %s
      grants:
        - type: resource
          kind: monitor
          id: api
    - name: carol
      role: status-only
      token_env: RISU_TEST_CAROL_TOKEN
      grants:
        - type: group
          id: web
`,
		monitorHeaderSecret, mixedCookieSecret, monitorURLPassword, monitorCookieSecret,
		monitorXAuthSecret, monitorAPIKeySecret, pushLiteralSecret, urlPassword, notifToken, notifHeaderSecret,
		destCookieSecret, destXAuthSecret, destAPIKeySecret, literalSecret, tokenFile)

	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)
	out := h.stdoutText()

	// The document parses as YAML: `risu config show | yq` must work.
	var doc struct {
		Risu struct {
			Name              string `yaml:"name"`
			Listen            string `yaml:"listen"`
			DataDir           string `yaml:"data_dir"`
			Concurrency       int    `yaml:"concurrency"`
			ScriptConcurrency int    `yaml:"script_concurrency"`
			Timezone          string `yaml:"timezone"`
		} `yaml:"risu"`
		Defaults struct {
			Interval string `yaml:"interval"`
			Timeout  string `yaml:"timeout"`
			MaxAge   string `yaml:"max_age"`
		} `yaml:"defaults"`
		Monitors []struct {
			ID                string            `yaml:"id"`
			Type              string            `yaml:"type"`
			Name              string            `yaml:"name"`
			Enabled           bool              `yaml:"enabled"`
			Published         bool              `yaml:"published"`
			Interval          string            `yaml:"interval"`
			Timeout           string            `yaml:"timeout"`
			MaxAge            string            `yaml:"max_age"`
			FailureThreshold  int               `yaml:"failure_threshold"`
			RecoveryThreshold int               `yaml:"recovery_threshold"`
			RichMetadata      string            `yaml:"rich_metadata"`
			AllowPrivate      bool              `yaml:"allow_private"`
			URL               string            `yaml:"url"`
			ExpectStatus      []int             `yaml:"expect_status"`
			ExpectBody        string            `yaml:"expect_body"`
			Headers           map[string]string `yaml:"headers"`
			Target            string            `yaml:"target"`
			Port              int               `yaml:"port"`
			Count             int               `yaml:"count"`
			Dialect           string            `yaml:"dialect"`
			Command           string            `yaml:"command"`
			Args              []string          `yaml:"args"`
			Push              *struct {
				Source    string   `yaml:"source"`
				Token     string   `yaml:"token"`
				TokenFile string   `yaml:"token_file"`
				TokenEnv  string   `yaml:"token_env"`
				Extract   []string `yaml:"extract"`
			} `yaml:"push"`
		} `yaml:"monitors"`
		Groups []struct {
			ID               string         `yaml:"id"`
			Name             string         `yaml:"name"`
			Enabled          bool           `yaml:"enabled"`
			Published        bool           `yaml:"published"`
			Policy           string         `yaml:"policy"`
			Members          []string       `yaml:"members"`
			QuorumThreshold  int            `yaml:"quorum_threshold"`
			DegradedFloor    int            `yaml:"degraded_floor"`
			TolerateDegraded *int           `yaml:"tolerate_degraded"`
			Weights          map[string]int `yaml:"weights"`
			RollUp           bool           `yaml:"roll_up"`
		} `yaml:"groups"`
		Notifications struct {
			CoalesceWindow  string `yaml:"coalesce_window"`
			RateLimit       int    `yaml:"rate_limit"`
			RateLimitWindow string `yaml:"rate_limit_window"`
			MaxAttempts     int    `yaml:"max_attempts"`
			RetryDelay      string `yaml:"retry_delay"`
			Incidents       struct {
				Monitors bool `yaml:"monitors"`
				Groups   bool `yaml:"groups"`
				Degraded bool `yaml:"degraded"`
				Unknown  bool `yaml:"unknown"`
			} `yaml:"incidents"`
			Destinations []struct {
				ID           string            `yaml:"id"`
				Type         string            `yaml:"type"`
				URL          string            `yaml:"url"`
				Token        string            `yaml:"token"`
				Headers      map[string]string `yaml:"headers"`
				Command      string            `yaml:"command"`
				AllowPrivate bool              `yaml:"allow_private"`
			} `yaml:"destinations"`
		} `yaml:"notifications"`
		Access struct {
			PublicStatus bool `yaml:"public_status"`
			Tokens       []struct {
				Name      string `yaml:"name"`
				Role      string `yaml:"role"`
				Source    string `yaml:"source"`
				Token     string `yaml:"token"`
				TokenFile string `yaml:"token_file"`
				TokenEnv  string `yaml:"token_env"`
				Grants    []struct {
					Type string `yaml:"type"`
					Kind string `yaml:"kind"`
					ID   string `yaml:"id"`
				} `yaml:"grants"`
			} `yaml:"tokens"`
		} `yaml:"access"`
	}
	if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("config show did not render YAML: %v\n%s", err, out)
	}

	if doc.Risu.Name != "edge-1" || doc.Risu.Listen != "127.0.0.1:8080" ||
		doc.Risu.DataDir != "/var/lib/risu" || doc.Risu.Concurrency != 4 ||
		doc.Risu.ScriptConcurrency != 1 || doc.Risu.Timezone != "UTC" {
		t.Errorf("risu block = %+v, want the resolved values", doc.Risu)
	}
	if doc.Defaults.Interval != "30s" || doc.Defaults.Timeout != "10s" {
		t.Errorf("defaults = %+v, want Go duration strings", doc.Defaults)
	}

	if len(doc.Monitors) != 7 {
		t.Fatalf("got %d monitors, want 7:\n%s", len(doc.Monitors), out)
	}
	http := doc.Monitors[0]
	if http.ID != "api" || http.Type != "http" || http.Name != "Public API" ||
		!http.Enabled || !http.Published || http.Interval != "30s" ||
		http.FailureThreshold != 1 || http.RecoveryThreshold != 1 {
		t.Errorf("http monitor = %+v, want its resolved common fields", http)
	}
	if http.URL != "https://example.com/healthz" ||
		!equalInts(http.ExpectStatus, []int{200, 204}) || http.ExpectBody != redactedValue {
		t.Errorf("http block = %+v, want url, expect_status and redacted expect_body", http)
	}
	if http.AllowPrivate {
		t.Error("http monitor allow_private = true, want the default false rendered")
	}
	if http.Headers["Authorization"] != redactedValue {
		t.Errorf("monitor Authorization header = %q, want %q", http.Headers["Authorization"], redactedValue)
	}
	if got := http.Headers["cOoKiE"]; got != redactedValue {
		t.Errorf("monitor cOoKiE header = %q, want %q", got, redactedValue)
	}
	if http.Headers["X-Event"] != redactedValue {
		t.Errorf("monitor X-Event header = %q, want %q", http.Headers["X-Event"], redactedValue)
	}
	if doc.Monitors[1].Target != "10.0.0.9" || doc.Monitors[1].Port != 5432 {
		t.Errorf("tcp monitor = %+v, want target/port", doc.Monitors[1])
	}
	if doc.Monitors[2].Target != "10.0.0.10" || doc.Monitors[2].Count != 3 || doc.Monitors[2].Dialect != "iputils" {
		t.Errorf("icmp monitor = %+v, want target/count/dialect", doc.Monitors[2])
	}
	// The argv is withheld by default; the command itself is not a secret.
	if doc.Monitors[3].Command != "/bin/true" || !equalStrings(doc.Monitors[3].Args, []string{redactedValue}) {
		t.Errorf("script monitor = %+v, want command and redacted args", doc.Monitors[3])
	}

	// A monitor URL's userinfo password and every header value are redacted.
	secured := doc.Monitors[4]
	if got, want := secured.URL, "https://api-user:"+redactedValue+"@api.example.test/health"; got != want {
		t.Errorf("monitor url = %q, want %q", got, want)
	}
	for name, want := range map[string]string{
		"Cookie":    redactedValue,
		"X-Auth":    redactedValue,
		"x-Api-Key": redactedValue,
	} {
		if got := secured.Headers[name]; got != want {
			t.Errorf("monitor header %q = %q, want %q", name, got, want)
		}
	}
	if got, want := secured.Headers["X-Trace"], redactedValue; got != want {
		t.Errorf("monitor X-Trace header = %q, want %q", got, want)
	}

	// A push monitor renders its token source, never the token. An environment
	// source prints the variable name; a literal prints the redaction marker.
	push := doc.Monitors[5]
	if push.ID != "heartbeat" || push.Type != "push" || push.Push == nil {
		t.Fatalf("push monitor = %+v, want a push block", push)
	}
	if push.Push.Source != "env" || push.Push.TokenEnv != "RISU_TEST_PUSH_TOKEN" || push.Push.Token != "" {
		t.Errorf("env push = %+v, want source env and the variable name, no token", push.Push)
	}
	if !equalStrings(push.Push.Extract, []string{"msg", "ping"}) {
		t.Errorf("push extract = %v, want [msg ping]", push.Push.Extract)
	}
	pushLiteral := doc.Monitors[6]
	if pushLiteral.ID != "heartbeat-literal" || pushLiteral.Push == nil {
		t.Fatalf("literal push monitor = %+v, want a push block", pushLiteral)
	}
	if pushLiteral.Push.Source != "literal" || pushLiteral.Push.Token != redactedValue ||
		pushLiteral.Push.TokenFile != "" || pushLiteral.Push.TokenEnv != "" {
		t.Errorf("literal push = %+v, want token %q and no source reference", pushLiteral.Push, redactedValue)
	}

	if len(doc.Groups) != 1 {
		t.Fatalf("got %d groups, want 1", len(doc.Groups))
	}
	group := doc.Groups[0]
	if group.ID != "web" || group.Name != "web" || !group.Enabled || !group.Published ||
		group.Policy != "weighted" || group.QuorumThreshold != 2 || group.DegradedFloor != 1 ||
		group.RollUp {
		t.Errorf("group = %+v, want its resolved fields", group)
	}
	if !equalStrings(group.Members, []string{"api", "db"}) {
		t.Errorf("members = %v, want [api db]", group.Members)
	}
	if group.TolerateDegraded == nil || *group.TolerateDegraded != 0 {
		t.Errorf("tolerate_degraded = %v, want an explicit 0", group.TolerateDegraded)
	}
	if group.Weights["api"] != 2 || group.Weights["db"] != 1 {
		t.Errorf("weights = %v, want api:2 db:1", group.Weights)
	}

	if doc.Notifications.CoalesceWindow != "5s" || doc.Notifications.RateLimit != 10 {
		t.Errorf("notifications = %+v, want the defaults applied", doc.Notifications)
	}
	if !doc.Notifications.Incidents.Monitors || !doc.Notifications.Incidents.Groups ||
		doc.Notifications.Incidents.Degraded || !doc.Notifications.Incidents.Unknown {
		t.Errorf("incident rules = %+v, want the documented defaults", doc.Notifications.Incidents)
	}
	if len(doc.Notifications.Destinations) != 3 {
		t.Fatalf("got %d destinations, want 3", len(doc.Notifications.Destinations))
	}
	pager := doc.Notifications.Destinations[0]
	// A destination URL is withheld whole: a provider webhook secret can live in
	// the host, path or query, so no part of it is printed without --reveal.
	if got, want := pager.URL, redactedValue; got != want {
		t.Errorf("destination url = %q, want %q", got, want)
	}
	if pager.Token != redactedValue {
		t.Errorf("destination token = %q, want %q", pager.Token, redactedValue)
	}
	if !pager.AllowPrivate {
		t.Error("destination allow_private = false, want the configured true (displayed, not redacted)")
	}
	if doc.Notifications.Destinations[1].AllowPrivate {
		t.Error("script destination allow_private = true, want the default false")
	}
	if pager.Headers["Authorization"] != redactedValue {
		t.Errorf("destination Authorization = %q, want %q", pager.Headers["Authorization"], redactedValue)
	}
	if pager.Headers["X-Event"] != redactedValue {
		t.Errorf("destination X-Event = %q, want %q", pager.Headers["X-Event"], redactedValue)
	}
	for name, want := range map[string]string{
		"Cookie": redactedValue,
		"X-Auth": redactedValue,
		"ApiKey": redactedValue,
	} {
		if got := pager.Headers[name]; got != want {
			t.Errorf("destination header %q = %q, want %q", name, got, want)
		}
	}
	if doc.Notifications.Destinations[1].Command != "/bin/true" {
		t.Errorf("script destination = %+v, want its command", doc.Notifications.Destinations[1])
	}
	// A destination URL is withheld whole, even when it has no password: the
	// host itself can carry the secret.
	if got, want := doc.Notifications.Destinations[2].URL, redactedValue; got != want {
		t.Errorf("user-only destination url = %q, want %q", got, want)
	}

	if !doc.Access.PublicStatus {
		t.Error("public_status = false, want true")
	}
	if len(doc.Access.Tokens) != 3 {
		t.Fatalf("got %d tokens, want 3", len(doc.Access.Tokens))
	}
	alice, bob, carol := doc.Access.Tokens[0], doc.Access.Tokens[1], doc.Access.Tokens[2]
	if alice.Name != "alice" || alice.Role != "admin" || alice.Source != "literal" || alice.Token != redactedValue {
		t.Errorf("literal token = %+v, want token: <redacted> with source literal", alice)
	}
	if bob.Name != "bob" || bob.Source != "file" || bob.TokenFile != tokenFile || bob.Token != "" {
		t.Errorf("file token = %+v, want the path preserved and no token value", bob)
	}
	if len(bob.Grants) != 1 || bob.Grants[0].Type != "resource" || bob.Grants[0].Kind != "monitor" || bob.Grants[0].ID != "api" {
		t.Errorf("file token grants = %+v, want resource monitor api", bob.Grants)
	}
	if carol.Name != "carol" || carol.Source != "env" || carol.TokenEnv != "RISU_TEST_CAROL_TOKEN" || carol.Token != "" {
		t.Errorf("env token = %+v, want the variable name preserved and no token value", carol)
	}
	// A group grant prints its type but no kind: the kind is implied.
	if len(carol.Grants) != 1 || carol.Grants[0].Type != "group" || carol.Grants[0].Kind != "" || carol.Grants[0].ID != "web" {
		t.Errorf("env token grants = %+v, want group web with no kind", carol.Grants)
	}

	// The global assertion: no resolved secret survives anywhere, under any key.
	for _, secret := range []string{
		literalSecret, fileSecret, envSecret, notifToken, urlPassword,
		notifHeaderSecret, monitorHeaderSecret, monitorURLPassword,
		monitorCookieSecret, mixedCookieSecret, monitorXAuthSecret,
		monitorAPIKeySecret, pushEnvSecret, pushLiteralSecret,
		destCookieSecret, destXAuthSecret, destAPIKeySecret,
	} {
		if strings.Contains(out, secret) {
			t.Errorf("output contains the resolved secret %q:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, redactedValue) {
		t.Errorf("output contains no %q marker:\n%s", redactedValue, out)
	}
	// Token.Secret is never printed under any key, so no key is called secret
	// except the configured (non-secret) token_file/token_env selectors.
	if strings.Contains(out, "secret:") {
		t.Errorf("output has a key named secret:\n%s", out)
	}
}

// TestRisuConfigShowCORSOrigins: the reloadable transport permission is part of
// the explicit view, and an unset list renders as [] rather than null so that a
// YAML consumer always sees a list.
func TestRisuConfigShowCORSOrigins(t *testing.T) {
	dir := t.TempDir()

	t.Run("configured", func(t *testing.T) {
		path := filepath.Join(dir, "configured.yaml")
		src := `
risu:
  cors_origins:
    - https://Panel.Example.com/
    - http://localhost:8080
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write configuration: %v", err)
		}
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

		var doc struct {
			Risu struct {
				CORSOrigins []string `yaml:"cors_origins"`
			} `yaml:"risu"`
		}
		if err := yaml.Unmarshal([]byte(h.stdoutText()), &doc); err != nil {
			t.Fatalf("config show output is not YAML: %v\n%s", err, h.stdoutText())
		}
		want := []string{"https://panel.example.com", "http://localhost:8080"}
		if !equalStrings(doc.Risu.CORSOrigins, want) {
			t.Errorf("risu.cors_origins = %v, want %v (normalized)", doc.Risu.CORSOrigins, want)
		}
	})

	t.Run("unset", func(t *testing.T) {
		path := filepath.Join(dir, "unset.yaml")
		src := `
risu:
  name: edge-1
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write configuration: %v", err)
		}
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

		var doc struct {
			Risu struct {
				CORSOrigins []string `yaml:"cors_origins"`
			} `yaml:"risu"`
		}
		if err := yaml.Unmarshal([]byte(h.stdoutText()), &doc); err != nil {
			t.Fatalf("config show output is not YAML: %v\n%s", err, h.stdoutText())
		}
		if doc.Risu.CORSOrigins == nil {
			t.Errorf("risu.cors_origins = null, want an empty list")
		}
		if len(doc.Risu.CORSOrigins) != 0 {
			t.Errorf("risu.cors_origins = %v, want an empty list", doc.Risu.CORSOrigins)
		}
		if !strings.Contains(h.stdoutText(), "  cors_origins: []") {
			t.Errorf("output does not render an empty list as []:\n%s", h.stdoutText())
		}
	})
}

// TestRisuConfigShowDNSMonitor: the dns block renders with the same flat shape
// as the other type blocks, including the resolved defaults.
func TestRisuConfigShowDNSMonitor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dns.yaml")
	src := `
monitors:
  - id: resolver
    type: dns
    target: example.com
    record_type: AAAA
    server: 1.1.1.1
    expect_rcode: NOERROR
    expect_answers: ["2606:4700:4700::1111"]
    min_answers: 2
    rich_metadata: dns
  - id: resolver-defaults
    type: dns
    target: example.org
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

	var doc struct {
		Monitors []struct {
			ID            string   `yaml:"id"`
			Type          string   `yaml:"type"`
			RichMetadata  string   `yaml:"rich_metadata"`
			Target        string   `yaml:"target"`
			RecordType    string   `yaml:"record_type"`
			Server        string   `yaml:"server"`
			ExpectRCode   string   `yaml:"expect_rcode"`
			ExpectAnswers []string `yaml:"expect_answers"`
			MinAnswers    int      `yaml:"min_answers"`
		} `yaml:"monitors"`
	}
	if err := yaml.Unmarshal([]byte(h.stdoutText()), &doc); err != nil {
		t.Fatalf("config show output is not YAML: %v\n%s", err, h.stdoutText())
	}
	if len(doc.Monitors) != 2 {
		t.Fatalf("got %d monitors, want 2:\n%s", len(doc.Monitors), h.stdoutText())
	}

	dns := doc.Monitors[0]
	if dns.ID != "resolver" || dns.Type != "dns" || dns.RichMetadata != "dns" ||
		dns.Target != "example.com" || dns.RecordType != "AAAA" || dns.Server != "1.1.1.1" ||
		dns.ExpectRCode != "NOERROR" || !equalStrings(dns.ExpectAnswers, []string{"2606:4700:4700::1111"}) ||
		dns.MinAnswers != 2 {
		t.Errorf("dns monitor = %+v, want the configured block", dns)
	}

	defaults := doc.Monitors[1]
	if defaults.Target != "example.org" || defaults.RecordType != "A" ||
		defaults.ExpectRCode != "NOERROR" || defaults.Server != "" ||
		len(defaults.ExpectAnswers) != 0 || defaults.MinAnswers != 1 {
		t.Errorf("dns defaults monitor = %+v, want record_type A, expect_rcode NOERROR, min_answers 1", defaults)
	}
}

// TestRisuConfigShowTLSMonitor: the tls block renders with the same flat shape
// as the other type blocks, including the resolved defaults.
func TestRisuConfigShowTLSMonitor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tls.yaml")
	src := `
monitors:
  - id: cert
    type: tls
    target: api.example.com
    port: 8443
    server_name: api.internal.example.com
    min_days: 30
    rich_metadata: tls
  - id: cert-defaults
    type: tls
    target: 192.0.2.10
  - id: cert-zero
    type: tls
    target: 192.0.2.11
    min_days: 0
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

	var doc struct {
		Monitors []struct {
			ID           string `yaml:"id"`
			Type         string `yaml:"type"`
			RichMetadata string `yaml:"rich_metadata"`
			Target       string `yaml:"target"`
			Port         int    `yaml:"port"`
			ServerName   string `yaml:"server_name"`
			MinDays      int    `yaml:"min_days"`
		} `yaml:"monitors"`
	}
	if err := yaml.Unmarshal([]byte(h.stdoutText()), &doc); err != nil {
		t.Fatalf("config show output is not YAML: %v\n%s", err, h.stdoutText())
	}
	if len(doc.Monitors) != 3 {
		t.Fatalf("got %d monitors, want 3:\n%s", len(doc.Monitors), h.stdoutText())
	}

	cert := doc.Monitors[0]
	if cert.ID != "cert" || cert.Type != "tls" || cert.RichMetadata != "tls" ||
		cert.Target != "api.example.com" || cert.Port != 8443 ||
		cert.ServerName != "api.internal.example.com" || cert.MinDays != 30 {
		t.Errorf("tls monitor = %+v, want the configured block", cert)
	}

	defaults := doc.Monitors[1]
	if defaults.Target != "192.0.2.10" || defaults.Port != 443 ||
		defaults.ServerName != "192.0.2.10" || defaults.MinDays != 14 {
		t.Errorf("tls defaults monitor = %+v, want port 443, server_name = target, min_days 14", defaults)
	}

	// An explicit zero is a meaningful threshold, so it must render rather than
	// be swallowed by omitempty.
	if zero := doc.Monitors[2]; zero.MinDays != 0 ||
		!strings.Contains(h.stdoutText(), "min_days: 0") {
		t.Errorf("tls explicit-zero monitor = %+v, want min_days rendered as 0", zero)
	}
}

// TestRisuConfigShowTCPMonitor: a socket-mode tcp monitor renders `socket`
// and no target/port, while a target:port monitor renders exactly its pair and
// omits `socket`.
func TestRisuConfigShowTCPMonitor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tcp.yaml")
	src := `
monitors:
  - id: docker
    type: tcp
    socket: /var/run/docker.sock
  - id: db
    type: tcp
    target: 127.0.0.1
    allow_private: true
    port: 5432
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

	var doc struct {
		Monitors []struct {
			ID           string `yaml:"id"`
			Socket       string `yaml:"socket"`
			Target       string `yaml:"target"`
			Port         *int   `yaml:"port"`
			AllowPrivate bool   `yaml:"allow_private"`
		} `yaml:"monitors"`
	}
	if err := yaml.Unmarshal([]byte(h.stdoutText()), &doc); err != nil {
		t.Fatalf("config show output is not YAML: %v\n%s", err, h.stdoutText())
	}
	if len(doc.Monitors) != 2 {
		t.Fatalf("got %d monitors, want 2:\n%s", len(doc.Monitors), h.stdoutText())
	}

	sock := doc.Monitors[0]
	if sock.ID != "docker" || sock.Socket != "/var/run/docker.sock" || sock.Target != "" || sock.Port != nil {
		t.Errorf("socket monitor = %+v, want socket only", sock)
	}
	if sock.AllowPrivate {
		t.Error("socket monitor allow_private = true, want the default false rendered")
	}
	tcp := doc.Monitors[1]
	if tcp.ID != "db" || tcp.Socket != "" || tcp.Target != "127.0.0.1" || tcp.Port == nil || *tcp.Port != 5432 {
		t.Errorf("tcp monitor = %+v, want target:port only", tcp)
	}
	if !tcp.AllowPrivate {
		t.Error("tcp monitor allow_private = false, want the configured true")
	}
}

// TestRisuConfigShowStructuralError: an invalid configuration has no resolved
// document to render, so the command prints the validate diagnostics and exits
// 2 (the task asked for a configuration failure, not validate's 1).
func TestRisuConfigShowStructuralError(t *testing.T) {
	h := newHarness(t)

	wantExit(t, risu(h.env, []string{"config", "show", "--config", fixture(t, "structural-error.yaml")}), ExitUsage, h)

	if !strings.Contains(h.stdoutText(), "  error   ") {
		t.Errorf("stdout = %q, want the validate text diagnostics", h.stdoutText())
	}
	if !strings.Contains(h.stdoutText(), "groups[0] (edge)") {
		t.Errorf("stdout = %q, want the diagnostic location", h.stdoutText())
	}
}

// TestRisuConfigShowStructuralErrorDoesNotEchoCredentials: a rejected monitor
// URL with a malformed escape makes url.Parse quote its input, so the text
// diagnostics that `config show` prints must not repeat it. The text renderer
// prints an error's message without its identifier (cli.md), so the stable
// identifier is asserted through validate's JSON form, which is the tooling
// output that carries it.
func TestRisuConfigShowStructuralErrorDoesNotEchoCredentials(t *testing.T) {
	const raw = "http://user:password@example.com/%zz?token=sekrit"
	path := filepath.Join(t.TempDir(), "risu.yaml")
	src := "monitors:\n  - id: api\n    type: http\n    url: \"" + raw + "\"\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitUsage, h)

	out := h.stdoutText()
	if !strings.Contains(out, "invalid url") {
		t.Errorf("stdout = %q, want the url diagnostic", out)
	}
	// The field stays locatable without the value.
	if !strings.Contains(out, "monitors[0] (api): url") {
		t.Errorf("stdout = %q, want the url location and monitor id", out)
	}
	for _, fragment := range []string{"password", "sekrit", "user:", "%zz", raw} {
		if strings.Contains(out, fragment) {
			t.Errorf("stdout contains the credential fragment %q:\n%s", fragment, out)
		}
	}

	// The identifier is the stable tooling key; only the value is withheld.
	j := newHarness(t)
	wantExit(t, risu(j.env, []string{"config", "validate", "--config", path, "--format", "json"}), ExitFailure, j)
	if !strings.Contains(j.stdoutText(), "monitor.http_url_invalid") {
		t.Errorf("JSON validation lacks monitor.http_url_invalid:\n%s", j.stdoutText())
	}
	for _, fragment := range []string{"password", "sekrit", "user:", "%zz", raw} {
		if strings.Contains(j.stdoutText(), fragment) {
			t.Errorf("JSON validation contains the credential fragment %q:\n%s", fragment, j.stdoutText())
		}
	}
}

// TestRisuConfigShowUserinfoURLReveal pins the redaction/reveal contract for a
// URL that parses: a monitor URL keeps its shape with only the userinfo password
// replaced, a destination URL is withheld whole, and --reveal prints both
// configured URLs verbatim. This is the behaviour the diagnostics must match by
// never printing the value at all.
func TestRisuConfigShowUserinfoURLReveal(t *testing.T) {
	const (
		secret      = "url-password-secret-5f3c"
		monitorURL  = "https://api-user:" + secret + "@api.example.test/health"
		webhookURL  = "https://bot:" + secret + "@hooks.example.test/notify"
		redactedMon = "https://api-user:" + redactedValue + "@api.example.test/health"
		redactedWhk = redactedValue
	)
	path := filepath.Join(t.TempDir(), "risu.yaml")
	src := `
monitors:
  - id: api
    type: http
    url: "` + monitorURL + `"

notifications:
  destinations:
    - id: hook
      type: webhook
      url: "` + webhookURL + `"
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	t.Run("redacted", func(t *testing.T) {
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)
		out := h.stdoutText()
		for _, want := range []string{redactedMon, redactedWhk} {
			if !strings.Contains(out, want) {
				t.Errorf("output does not contain %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, secret) {
			t.Errorf("output contains the url password %q:\n%s", secret, out)
		}
	})

	t.Run("reveal", func(t *testing.T) {
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path, "--reveal"}), ExitOK, h)
		out := h.stdoutText()
		for _, want := range []string{monitorURL, webhookURL} {
			if !strings.Contains(out, want) {
				t.Errorf("--reveal output does not contain %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, redactedValue) {
			t.Errorf("--reveal output still contains %q:\n%s", redactedValue, out)
		}
	})
}

// TestRisuConfigShowPublicURLDoesNotEchoCredentials: a `risu.public_url` with a
// malformed escape is the same leak in the risu block — `config show` prints the
// loader's messages, so the message must not repeat the value.
func TestRisuConfigShowPublicURLDoesNotEchoCredentials(t *testing.T) {
	const raw = "https://user:password@example.com/%zz?token=sekrit"
	path := filepath.Join(t.TempDir(), "risu.yaml")
	src := "risu:\n  public_url: \"" + raw + "\"\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitUsage, h)

	out := h.stdoutText()
	if !strings.Contains(out, "invalid public_url") {
		t.Errorf("stdout = %q, want the public_url diagnostic", out)
	}
	if !strings.Contains(out, "risu.public_url") {
		t.Errorf("stdout = %q, want the field location", out)
	}
	for _, fragment := range []string{"password", "sekrit", "user:", "%zz", raw} {
		if strings.Contains(out, fragment) {
			t.Errorf("stdout contains the credential fragment %q:\n%s", fragment, out)
		}
	}
}

// TestRisuConfigShowUsageErrors: only --config is accepted, and a stray
// argument is a usage error (exit 2), never a partially rendered document.
func TestRisuConfigShowUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"config", "show", "extra"},
		{"config", "path", "extra"},
		{"config", "show", "--bogus"},
		{"config", "path", "--bogus"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risu(h.env, args), ExitUsage, h)
			if h.stderrText() == "" {
				t.Error("stderr is empty, want a usage message")
			}
			if h.stdoutText() != "" {
				t.Errorf("stdout = %q, want nothing", h.stdoutText())
			}
		})
	}
}

// TestRedactURLCredentialsForms pins the URL redactor's edge cases: the
// password is replaced, the rest of the URL survives, a user without a
// password is not mangled, and a URL url.Parse rejects is still scrubbed.
func TestRedactURLCredentialsForms(t *testing.T) {
	const secret = "url-password-secret-5f3c"
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "password and query",
			raw:  "https://user:" + secret + "@example.test/health?check=1#frag",
			want: "https://user:" + redactedValue + "@example.test/health?check=1#frag",
		},
		{
			name: "user only",
			raw:  "https://user@example.test/health",
			want: "https://user@example.test/health",
		},
		{
			name: "no userinfo",
			raw:  "https://example.test/health",
			want: "https://example.test/health",
		},
		{
			name: "empty password",
			raw:  "https://user:@example.test/health",
			want: "https://user:" + redactedValue + "@example.test/health",
		},
		{
			name: "malformed escape still scrubbed",
			raw:  "https://user:" + secret + "%zz@example.test/health",
			want: "https://user:" + redactedValue + "@example.test/health",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redactURLCredentials(tc.raw)
			if got != tc.want {
				t.Errorf("redactURLCredentials(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			if strings.Contains(got, secret) {
				t.Errorf("redactURLCredentials(%q) = %q, still contains the secret", tc.raw, got)
			}
		})
	}
}

// equalInts reports whether two int slices are equal, element by element.
func equalInts(got, want []int) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestRisuConfigShowOverdueGrace: the panel's overdue grace is part of the
// explicit view, rendered as a duration string, and an unset value shows the
// resolved 5s default rather than an empty string.
func TestRisuConfigShowOverdueGrace(t *testing.T) {
	dir := t.TempDir()

	t.Run("configured", func(t *testing.T) {
		path := filepath.Join(dir, "configured.yaml")
		src := `
risu:
  overdue_grace: 12s
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write configuration: %v", err)
		}
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

		var doc struct {
			Risu struct {
				OverdueGrace string `yaml:"overdue_grace"`
			} `yaml:"risu"`
		}
		if err := yaml.Unmarshal([]byte(h.stdoutText()), &doc); err != nil {
			t.Fatalf("config show output is not YAML: %v\n%s", err, h.stdoutText())
		}
		if doc.Risu.OverdueGrace != "12s" {
			t.Errorf("risu.overdue_grace = %q, want 12s", doc.Risu.OverdueGrace)
		}
	})

	t.Run("unset", func(t *testing.T) {
		path := filepath.Join(dir, "unset.yaml")
		src := `
risu:
  name: edge-1
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write configuration: %v", err)
		}
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

		if !strings.Contains(h.stdoutText(), "  overdue_grace: 5s") {
			t.Errorf("unset overdue_grace does not render the resolved default:\n%s", h.stdoutText())
		}
	})
}

// writeRedactionConfig writes the configuration the Phase 2 redaction tests
// share: an HTTP monitor with a credential query parameter and a body, a script
// monitor with credential-looking arguments, and a webhook destination with a
// credential query parameter, a body and an argument. Every SECRET-* string is
// a value that must not reach a non-reveal rendering.
func writeRedactionConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "risu.yaml")
	src := `
monitors:
  - id: api
    type: http
    url: https://example.com/health?token=SECRET-QUERY&page=2
    body: "SECRET-BODY"
    expect_body: "SECRET-ASSERTION"
    expect_body_regex: 'SECRET-PATTERN-[0-9]+'
    headers:
      Cf-Access-Jwt-Assertion: SECRET-MONITOR-JWT
  - id: azure
    type: http
    url: https://azure.example.com/api?code=AZURE-SECRET&page=2
  - id: check
    type: script
    command: /bin/true
    args: ["--password", "SECRET-ARG"]

notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://example.com/hook?access_token=SECRET-DEST-QUERY
      body: '{"secret":"SECRET-WEBHOOK"}'
      headers:
        Cf-Access-Jwt-Assertion: SECRET-WEBHOOK-JWT
      args: ["SECRET-WEBHOOK-ARG"]
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	return path
}

// redactionSecrets is every value writeRedactionConfig expects to be withheld.
var redactionSecrets = []string{
	"SECRET-BODY",
	"SECRET-ASSERTION",
	"SECRET-PATTERN-[0-9]+",
	"SECRET-MONITOR-JWT",
	"SECRET-ARG",
	"SECRET-WEBHOOK",
	"SECRET-WEBHOOK-JWT",
	"SECRET-WEBHOOK-ARG",
	"SECRET-QUERY",
	"AZURE-SECRET",
	"SECRET-DEST-QUERY",
}

// TestRisuConfigShowRedactsBodiesArgsAndQueryTokens: without --reveal the text
// rendering withholds bodies, body assertions, script arguments, headers,
// and the values of credential-named query parameters.
func TestRisuConfigShowRedactsBodiesArgsAndQueryTokens(t *testing.T) {
	path := writeRedactionConfig(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)
	out := h.stdoutText()

	if !strings.Contains(out, redactedValue) {
		t.Errorf("output contains no %q marker:\n%s", redactedValue, out)
	}
	for _, secret := range redactionSecrets {
		if strings.Contains(out, secret) {
			t.Errorf("output contains the secret %q:\n%s", secret, out)
		}
	}
	if got := strings.Count(out, "Cf-Access-Jwt-Assertion: "+redactedValue); got != 2 {
		t.Errorf("output lists %d redacted JWT assertion headers, want 2:\n%s", got, out)
	}

	// The query key and the non-sensitive value survive: redaction withholds a
	// value, not the whole URL.
	if !strings.Contains(out, "token=") {
		t.Errorf("output does not keep the query key token=:\n%s", out)
	}
	// Azure Functions puts its access key in `code`, so that name is a
	// credential like the others; an unrelated parameter is still readable.
	if !strings.Contains(out, "code="+redactedValue) {
		t.Errorf("output does not withhold the Azure Functions code= value:\n%s", out)
	}
	if !strings.Contains(out, "page=2") {
		t.Errorf("output does not keep the non-sensitive query value page=2:\n%s", out)
	}
}

// TestRisuConfigShowReveal: --reveal turns redaction off, printing every secret
// verbatim in the text rendering. It is the documented "prints secrets to
// stdout" escape hatch.
func TestRisuConfigShowReveal(t *testing.T) {
	path := writeRedactionConfig(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path, "--reveal"}), ExitOK, h)
	out := h.stdoutText()

	for _, secret := range redactionSecrets {
		if !strings.Contains(out, secret) {
			t.Errorf("--reveal output does not contain %q:\n%s", secret, out)
		}
	}
	if strings.Contains(out, redactedValue) {
		t.Errorf("--reveal output still contains %q:\n%s", redactedValue, out)
	}
}

// TestRisuConfigShowRevealsSourcedTokens pins the --reveal contract for the two
// non-literal secret sources: without it, a token_file or token_env principal
// (and a push token with either source) prints its non-secret reference and no
// value; with it, the resolved secret prints in `token` alongside the reference.
func TestRisuConfigShowRevealsSourcedTokens(t *testing.T) {
	const (
		fileSecret     = "file-access-secret-8c2e-0123456789abcdef"
		envSecret      = "env-access-secret-7b1a-0123456789abcdef"
		pushFileSecret = "file-push-secret-6a4d-0123456789abcdef"
		pushEnvSecret  = "env-push-secret-5f3c-0123456789abcdef"
		envName        = "RISU_TEST_SOURCED_TOKEN"
		pushEnvName    = "RISU_TEST_SOURCED_PUSH_TOKEN"
	)

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "alice.token")
	pushTokenFile := filepath.Join(dir, "heartbeat.token")
	if err := os.WriteFile(tokenFile, []byte(fileSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	if err := os.WriteFile(pushTokenFile, []byte(pushFileSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write push token file: %v", err)
	}
	t.Setenv(envName, envSecret)
	t.Setenv(pushEnvName, pushEnvSecret)

	path := filepath.Join(dir, "risu.yaml")
	src := fmt.Sprintf(`
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
  - id: heartbeat-file
    type: push
    interval: 1h
    push:
      token_file: %s
  - id: heartbeat-env
    type: push
    interval: 1h
    push:
      token_env: %s

groups:
  - id: web
    policy: all
    members: [api]

access:
  tokens:
    - name: alice
      role: viewer
      token_file: %s
      grants:
        - type: resource
          kind: monitor
          id: api
    - name: carol
      role: viewer
      token_env: %s
      grants:
        - type: resource
          kind: monitor
          id: api
`, pushTokenFile, pushEnvName, tokenFile, envName)
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	type pushDoc struct {
		Source    string `yaml:"source"`
		Token     string `yaml:"token"`
		TokenFile string `yaml:"token_file"`
		TokenEnv  string `yaml:"token_env"`
	}
	type tokenDoc struct {
		Name      string `yaml:"name"`
		Source    string `yaml:"source"`
		Token     string `yaml:"token"`
		TokenFile string `yaml:"token_file"`
		TokenEnv  string `yaml:"token_env"`
	}
	type sourcedDoc struct {
		Monitors []struct {
			ID   string   `yaml:"id"`
			Push *pushDoc `yaml:"push"`
		} `yaml:"monitors"`
		Access struct {
			Tokens []tokenDoc `yaml:"tokens"`
		} `yaml:"access"`
	}

	run := func(t *testing.T, args ...string) (string, sourcedDoc) {
		t.Helper()
		h := newHarness(t)
		wantExit(t, risu(h.env, append([]string{"config", "show", "--config", path}, args...)), ExitOK, h)
		out := h.stdoutText()
		var parsed sourcedDoc
		if err := yaml.Unmarshal([]byte(out), &parsed); err != nil {
			t.Fatalf("config show output is not YAML: %v\n%s", err, out)
		}
		return out, parsed
	}

	t.Run("redacted", func(t *testing.T) {
		out, doc := run(t)
		if len(doc.Access.Tokens) != 2 {
			t.Fatalf("got %d tokens, want 2:\n%s", len(doc.Access.Tokens), out)
		}
		alice, carol := doc.Access.Tokens[0], doc.Access.Tokens[1]
		if alice.Source != "file" || alice.Token != "" || alice.TokenFile != tokenFile {
			t.Errorf("file token = %+v, want the path and no value", alice)
		}
		if carol.Source != "env" || carol.Token != "" || carol.TokenEnv != envName {
			t.Errorf("env token = %+v, want the variable name and no value", carol)
		}
		if len(doc.Monitors) != 3 {
			t.Fatalf("got %d monitors, want 3:\n%s", len(doc.Monitors), out)
		}
		filePush, envPush := doc.Monitors[1].Push, doc.Monitors[2].Push
		if filePush == nil || filePush.Source != "file" || filePush.Token != "" || filePush.TokenFile != pushTokenFile {
			t.Errorf("file push = %+v, want the path and no value", filePush)
		}
		if envPush == nil || envPush.Source != "env" || envPush.Token != "" || envPush.TokenEnv != pushEnvName {
			t.Errorf("env push = %+v, want the variable name and no value", envPush)
		}
		for _, secret := range []string{fileSecret, envSecret, pushFileSecret, pushEnvSecret} {
			if strings.Contains(out, secret) {
				t.Errorf("output contains the resolved secret %q:\n%s", secret, out)
			}
		}
	})

	t.Run("reveal", func(t *testing.T) {
		out, doc := run(t, "--reveal")
		if len(doc.Access.Tokens) != 2 {
			t.Fatalf("got %d tokens, want 2:\n%s", len(doc.Access.Tokens), out)
		}
		alice, carol := doc.Access.Tokens[0], doc.Access.Tokens[1]
		if alice.Token != fileSecret || alice.TokenFile != tokenFile {
			t.Errorf("file token = %+v, want the resolved secret and the path", alice)
		}
		if carol.Token != envSecret || carol.TokenEnv != envName {
			t.Errorf("env token = %+v, want the resolved secret and the variable name", carol)
		}
		filePush, envPush := doc.Monitors[1].Push, doc.Monitors[2].Push
		if filePush == nil || filePush.Token != pushFileSecret || filePush.TokenFile != pushTokenFile {
			t.Errorf("file push = %+v, want the resolved secret and the path", filePush)
		}
		if envPush == nil || envPush.Token != pushEnvSecret || envPush.TokenEnv != pushEnvName {
			t.Errorf("env push = %+v, want the resolved secret and the variable name", envPush)
		}
		for _, secret := range []string{fileSecret, envSecret, pushFileSecret, pushEnvSecret} {
			if !strings.Contains(out, secret) {
				t.Errorf("--reveal output does not contain %q:\n%s", secret, out)
			}
		}
	})
}

// TestRisuConfigShowRedactsURLFragments pins fragment handling: without
// --reveal a non-empty fragment becomes #<redacted> (an OAuth implicit-flow
// #access_token=... is a credential), while an empty fragment keeps its exact
// spelling. --reveal prints the fragment verbatim.
func TestRisuConfigShowRedactsURLFragments(t *testing.T) {
	const (
		monitorFragment = "monitor-fragment-secret-9d3f"
		webhookFragment = "webhook-fragment-secret-8c2e"
	)
	path := filepath.Join(t.TempDir(), "risu.yaml")
	src := `
monitors:
  - id: api
    type: http
    url: https://example.com/health#access_token=` + monitorFragment + `
  - id: plain
    type: http
    url: https://example.com/plain#

notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://hooks.example.com/notify#token=` + webhookFragment + `
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	t.Run("redacted", func(t *testing.T) {
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)
		out := h.stdoutText()

		for _, want := range []string{
			"https://example.com/health#" + redactedValue,
			// A destination URL is withheld whole, so its fragment is gone by
			// construction rather than replaced.
			"url: " + redactedValue,
			"https://example.com/plain#",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output does not contain %q:\n%s", want, out)
			}
		}
		for _, secret := range []string{monitorFragment, webhookFragment} {
			if strings.Contains(out, secret) {
				t.Errorf("output contains the fragment secret %q:\n%s", secret, out)
			}
		}
		if strings.Contains(out, "hooks.example.com") {
			t.Errorf("output names the withheld webhook host:\n%s", out)
		}
	})

	t.Run("reveal", func(t *testing.T) {
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path, "--reveal"}), ExitOK, h)
		out := h.stdoutText()

		for _, want := range []string{
			"https://example.com/health#access_token=" + monitorFragment,
			"https://hooks.example.com/notify#token=" + webhookFragment,
			"https://example.com/plain#",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("--reveal output does not contain %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, redactedValue) {
			t.Errorf("--reveal output still contains %q:\n%s", redactedValue, out)
		}
	})
}

// TestRisuConfigShowRedactsWebhookURLPath covers §10: provider webhook secrets
// routinely live in the path (Slack-style /services/T00/B00/<token>), and some
// put the unique workflow secret in the hostname, so without --reveal a
// notification destination URL prints as redactedValue whatever it contains.
// Monitor URLs keep their existing path-preserving formatting.
func TestRisuConfigShowRedactsWebhookURLPath(t *testing.T) {
	const (
		pathSecret = "sekrit-token"
		raw        = "https://hooks.example.com/services/T00/B00/" + pathSecret
		hostSecret = "unique-workflow-secret-9d3f"
		hostRaw    = "https://" + hostSecret + ".providers.example/hook"
	)
	path := filepath.Join(t.TempDir(), "risu.yaml")
	src := `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz

notifications:
  destinations:
    - id: hook
      type: webhook
      url: ` + raw + `
    - id: hostname-hook
      type: webhook
      url: ` + hostRaw + `
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	t.Run("redacted", func(t *testing.T) {
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)
		out := h.stdoutText()

		// A secret that lives only in the hostname must never appear either.
		for _, frag := range []string{pathSecret, hostSecret, "/services", "hooks.example.com", "providers.example"} {
			if strings.Contains(out, frag) {
				t.Errorf("output contains the webhook URL fragment %q:\n%s", frag, out)
			}
		}

		var doc struct {
			Notifications struct {
				Destinations []struct {
					URL string `yaml:"url"`
				} `yaml:"destinations"`
			} `yaml:"notifications"`
			Monitors []struct {
				URL string `yaml:"url"`
			} `yaml:"monitors"`
		}
		if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("config show output is not YAML: %v\n%s", err, out)
		}
		if len(doc.Notifications.Destinations) != 2 {
			t.Fatalf("got %d destinations, want 2:\n%s", len(doc.Notifications.Destinations), out)
		}
		for i, got := range []string{doc.Notifications.Destinations[0].URL, doc.Notifications.Destinations[1].URL} {
			if got != redactedValue {
				t.Errorf("destination %d url = %q, want %q", i, got, redactedValue)
			}
		}
		// The monitor URL is not a provider webhook secret: it keeps its path.
		if got, want := doc.Monitors[0].URL, "https://example.com/healthz"; got != want {
			t.Errorf("monitor url = %q, want %q", got, want)
		}
	})

	t.Run("reveal", func(t *testing.T) {
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path, "--reveal"}), ExitOK, h)
		out := h.stdoutText()
		for _, want := range []string{raw, hostRaw} {
			if !strings.Contains(out, want) {
				t.Errorf("--reveal output does not contain the configured URL %q:\n%s", want, out)
			}
		}
	})
}

// TestRisuConfigShowRedactsWebhookURLUserinfoAndQuery pins the rest of the
// withholding: without --reveal a destination URL has no host, userinfo or
// query, only the redaction marker.
func TestRisuConfigShowRedactsWebhookURLUserinfoAndQuery(t *testing.T) {
	const raw = "https://user:password@hooks.example.com/hook?token=sekrit"
	path := filepath.Join(t.TempDir(), "risu.yaml")
	src := `
notifications:
  destinations:
    - id: hook
      type: webhook
      url: "` + raw + `"
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)
	out := h.stdoutText()

	if !strings.Contains(out, redactedValue) {
		t.Errorf("output does not contain %q:\n%s", redactedValue, out)
	}
	for _, frag := range []string{"user", "password", "token=", "sekrit", "hooks.example.com"} {
		if strings.Contains(out, frag) {
			t.Errorf("output contains the URL fragment %q:\n%s", frag, out)
		}
	}
}

// TestShowWebhookURLForms pins the formatter itself, including the fallbacks the
// loader would otherwise reject: without --reveal any non-empty URL is withheld
// whole, since the secret may be in the host, path or query.
func TestShowWebhookURLForms(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "path and query dropped", raw: "https://hooks.example.com/services/T00/sekrit?token=x", want: redactedValue},
		{name: "port kept to the operator only", raw: "https://hooks.example.com:8443/hook", want: redactedValue},
		{name: "hostname secret withheld", raw: "https://unique-workflow-secret.providers.example/hook", want: redactedValue},
		{name: "userinfo dropped", raw: "http://user:password@127.0.0.1:9000/hook#frag", want: redactedValue},
		{name: "no path", raw: "https://hooks.example.com", want: redactedValue},
		{name: "unparsable", raw: "https://hooks.example.com/%zz", want: redactedValue},
		{name: "no authority", raw: "hooks.example.com/hook", want: redactedValue},
		{name: "empty", raw: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := showWebhookURL(tc.raw, false); got != tc.want {
				t.Errorf("showWebhookURL(%q, false) = %q, want %q", tc.raw, got, tc.want)
			}
			if got := showWebhookURL(tc.raw, true); got != tc.raw {
				t.Errorf("showWebhookURL(%q, true) = %q, want the raw URL", tc.raw, got)
			}
		})
	}
}

// TestRisuConfigShowPublicURL: the advertised probe origin is part of the
// explicit view, normalized like every origin, and an unset value renders as
// the empty string (the risu block's scalar convention).
func TestRisuConfigShowPublicURL(t *testing.T) {
	dir := t.TempDir()

	t.Run("configured", func(t *testing.T) {
		path := filepath.Join(dir, "configured.yaml")
		src := `
risu:
  public_url: https://Probe.Example.com/
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write configuration: %v", err)
		}
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

		var doc struct {
			Risu struct {
				PublicURL string `yaml:"public_url"`
			} `yaml:"risu"`
		}
		if err := yaml.Unmarshal([]byte(h.stdoutText()), &doc); err != nil {
			t.Fatalf("config show output is not YAML: %v\n%s", err, h.stdoutText())
		}
		if want := "https://probe.example.com"; doc.Risu.PublicURL != want {
			t.Errorf("risu.public_url = %q, want %q (normalized)", doc.Risu.PublicURL, want)
		}
	})

	t.Run("unset", func(t *testing.T) {
		path := filepath.Join(dir, "unset.yaml")
		src := `
risu:
  name: edge-1
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write configuration: %v", err)
		}
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

		if !strings.Contains(h.stdoutText(), `  public_url: ""`) {
			t.Errorf("unset public_url does not render as an empty string:\n%s", h.stdoutText())
		}
	})
}

// TestRisuConfigShowNetworking: the inbound timeouts are part of the explicit
// view under `risu.networking`, rendered as Go duration strings. An omitted
// block shows the resolved defaults, never an empty string.
func TestRisuConfigShowNetworking(t *testing.T) {
	dir := t.TempDir()
	parse := func(t *testing.T, out string) (read, idle string) {
		t.Helper()
		var doc struct {
			Risu struct {
				Networking struct {
					ReadTimeout string `yaml:"read_timeout"`
					IdleTimeout string `yaml:"idle_timeout"`
				} `yaml:"networking"`
			} `yaml:"risu"`
		}
		if err := yaml.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("config show output is not YAML: %v\n%s", err, out)
		}
		return doc.Risu.Networking.ReadTimeout, doc.Risu.Networking.IdleTimeout
	}

	t.Run("configured", func(t *testing.T) {
		path := filepath.Join(dir, "configured.yaml")
		src := `
risu:
  networking:
    read_timeout: 45s
    idle_timeout: 90s
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write configuration: %v", err)
		}
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

		read, idle := parse(t, h.stdoutText())
		if read != "45s" || idle != "1m30s" {
			t.Errorf("risu.networking = %q/%q, want 45s/1m30s", read, idle)
		}
		if !strings.Contains(h.stdoutText(), "  networking:\n    read_timeout: 45s\n    idle_timeout: 1m30s") {
			t.Errorf("output does not render the networking block under risu:\n%s", h.stdoutText())
		}
	})

	t.Run("unset", func(t *testing.T) {
		path := filepath.Join(dir, "unset.yaml")
		src := `
risu:
  name: edge-1
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write configuration: %v", err)
		}
		h := newHarness(t)
		wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)

		read, idle := parse(t, h.stdoutText())
		if read != "30s" || idle != "2m0s" {
			t.Errorf("risu.networking = %q/%q, want the resolved 30s/2m0s defaults", read, idle)
		}
	})
}
