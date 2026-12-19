package cli

// Targeted re-verification of `risu config show` redaction: Cookie, X-Auth,
// mixed-case credential header names, monitor and destination URL userinfo, and
// a user-only URL, plus preservation of the non-secret token_file/token_env
// references.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPhase6RecheckConfigShowHeaderAndUserinfoRedaction(t *testing.T) {
	const (
		cookie   = "COOKIE-SECRET-aa11"
		xauth    = "XAUTH-SECRET-bb22"
		mixed    = "MIXED-CASE-SECRET-cc33"
		monPass  = "MONITOR-URL-SECRET-dd44"
		hookPass = "HOOK-URL-SECRET-ee55"
		hookCook = "HOOK-COOKIE-SECRET-ff66"
		hookXa   = "HOOK-XAUTH-SECRET-7707"
		literal  = "LITERAL-RECHECK-SECRET-8808-0123456789"
		fileSec  = "FILE-RECHECK-SECRET-9909-0123456789"
		envSec   = "ENV-RECHECK-SECRET-1010-0123456789abcdef"
	)
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "bob.token")
	if err := os.WriteFile(tokenFile, []byte(fileSec+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	t.Setenv("PV6_RECHECK_ENV", envSec)

	path := filepath.Join(dir, "risu.yaml")
	cfg := fmt.Sprintf(`risu:
  name: recheck
monitors:
  - id: api
    type: http
    name: API
    url: https://monitor-user:%s@example.com/healthz
    headers:
      Cookie: session=%s
      X-Auth: %s
      aUtHoRiZaTiOn: Bearer %s
      X-Custom-Trace: keep-me
  - id: useronly
    type: http
    name: USERONLY
    url: https://deploy-bot@example.com/healthz
notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://hook-user:%s@hooks.example.com/notify
      headers:
        cookie: %s
        X-AUTH: %s
        X-Custom-Trace: keep-me-too
access:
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
      token_env: PV6_RECHECK_ENV
      grants:
        - type: resource
          kind: monitor
          id: api
`, monPass, cookie, xauth, mixed, hookPass, hookCook, hookXa, literal, tokenFile)
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "show", "--config", path}), ExitOK, h)
	out := h.stdoutText()

	for _, secret := range []string{cookie, xauth, mixed, monPass, hookPass, hookCook, hookXa, literal, fileSec, envSec, "keep-me"} {
		if strings.Contains(out, secret) {
			t.Errorf("config show leaks %q:\n%s", secret, out)
		}
	}
	for _, want := range []string{
		"Cookie: <redacted>",
		"X-Auth: <redacted>",
		"aUtHoRiZaTiOn: <redacted>",
		"cookie: <redacted>",
		"X-AUTH: <redacted>",
		"https://monitor-user:<redacted>@example.com/healthz",
		// A destination URL is withheld whole, unlike a monitor URL's: its
		// host, userinfo and path are all treated as potentially secret.
		"url: <redacted>",
		"token_file: " + tokenFile,
		"token_env: PV6_RECHECK_ENV",
		"token: <redacted>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("config show does not preserve %q:\n%s", want, out)
		}
	}
	if got := strings.Count(out, "X-Custom-Trace: <redacted>"); got != 2 {
		t.Errorf("found %d redacted trace headers, want 2:\n%s", got, out)
	}
	for _, frag := range []string{"hook-user", "/notify", "hooks.example.com"} {
		if strings.Contains(out, frag) {
			t.Errorf("config show prints the destination URL fragment %q:\n%s", frag, out)
		}
	}
	// Documented, deliberate behaviour: a URL with a username but no password
	// has no password to withhold, so it is printed as configured.
	if !strings.Contains(out, "https://deploy-bot@example.com/healthz") {
		t.Errorf("user-only URL changed or redacted; want it preserved:\n%s", out)
	}
}
