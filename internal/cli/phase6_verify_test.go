package cli

// Independent Phase 6 secret-redaction verification (tester). It builds its own
// configuration rather than reusing config_show_test.go's fixture.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPhase6VerifyConfigShowRedactsEverySecret(t *testing.T) {
	const (
		literal   = "LITERAL-SECRET-9f01-0123456789abcdef"
		fileSec   = "FILE-SECRET-8e02-0123456789abcdef"
		envSec    = "ENV-SECRET-7d03-0123456789abcdef01234567"
		monHeader = "MONITOR-HEADER-SECRET-6c04"
		hookToken = "WEBHOOK-TOKEN-SECRET-5b05"
		urlPass   = "URL-PASSWORD-SECRET-4a06"
		hookHdr   = "WEBHOOK-HEADER-SECRET-3907"
	)
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "alice.token")
	if err := os.WriteFile(tokenFile, []byte(fileSec+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	t.Setenv("PV6_ENV_TOKEN", envSec)

	path := filepath.Join(dir, "risu.yaml")
	cfg := fmt.Sprintf(`risu:
  name: phase6-verify
monitors:
  - id: api
    type: http
    name: API
    published: true
    url: https://example.com/healthz
    headers:
      Authorization: Bearer %s
      X-Custom-Trace: keep-me
groups:
  - id: g
    policy: all
    published: true
    members: [api]
notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://bot:%s@hooks.example.com/notify
      token: %s
      headers:
        authorization: Bearer %s
        X-Custom-Trace: keep-me-too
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
        - type: group
          id: g
    - name: carol
      role: status-only
      token_env: PV6_ENV_TOKEN
      grants:
        - type: resource
          kind: monitor
          id: api
`, monHeader, urlPass, hookToken, hookHdr, literal, tokenFile)

	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)
	out := h.stdoutText()

	for _, secret := range []string{literal, fileSec, envSec, monHeader, hookToken, urlPass, hookHdr, "keep-me"} {
		if strings.Contains(out, secret) {
			t.Errorf("config show leaks the resolved secret %q:\n%s", secret, out)
		}
	}
	// Non-secret references and values are preserved, so the renderer is not
	// merely printing an empty document.
	for _, want := range []string{
		"token_file: " + tokenFile,
		"token_env: PV6_ENV_TOKEN",
		"source: literal",
		"source: file",
		"source: env",
		// A destination URL is withheld whole, so its host, userinfo and path
		// never reach the document.
		"url: <redacted>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("config show does not preserve %q:\n%s", want, out)
		}
	}
	if got := strings.Count(out, "X-Custom-Trace: <redacted>"); got != 2 {
		t.Errorf("found %d redacted trace headers, want 2:\n%s", got, out)
	}
	for _, frag := range []string{"bot:", "/notify", "hooks.example.com"} {
		if strings.Contains(out, frag) {
			t.Errorf("config show prints the destination URL fragment %q:\n%s", frag, out)
		}
	}
	if !strings.Contains(out, "<redacted>") {
		t.Errorf("config show has no redaction marker:\n%s", out)
	}
	// The only key that may contain "secret" is the non-secret selector names.
	if strings.Contains(out, "secret:") {
		t.Errorf("config show has a secret key:\n%s", out)
	}
}
