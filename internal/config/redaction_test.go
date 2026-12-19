package config

import (
	"slices"
	"strings"
	"testing"
)

// credentialFragments is every piece of a credential-bearing URL that a
// structural diagnostic must never echo: the userinfo password (and the "user:"
// prefix that carries it), a query token, and the malformed escape whose
// presence makes url.Parse quote the whole input.
var credentialFragments = []string{"password", "sekrit", "user:", "%zz"}

// assertNoCredentialFragments fails when a diagnostic message repeats any part
// of a configured URL that may carry a credential. A message may name the
// field, the reason and the resource; it may not repeat the value.
func assertNoCredentialFragments(t *testing.T, what, msg string) {
	t.Helper()
	for _, fragment := range credentialFragments {
		if strings.Contains(msg, fragment) {
			t.Errorf("%s %q contains the credential fragment %q", what, msg, fragment)
		}
	}
}

// TestLoadHTTPMonitorURLDoesNotEchoMalformedURL: a url.Parse failure quotes its
// input, so a malformed escape would print a userinfo password and a query
// token. The diagnostic names the reason instead (§5.2, §14.2).
func TestLoadHTTPMonitorURLDoesNotEchoMalformedURL(t *testing.T) {
	const raw = "http://user:password@example.com/%zz?token=sekrit"

	cfg, diags := loadString(t, `
monitors:
  - id: api
    type: http
    url: "`+raw+`"
`)

	if cfg != nil {
		t.Fatalf("Load returned a Config for the malformed url %q", raw)
	}
	if got := len(diags.Errors); got != 1 {
		t.Fatalf("got %d errors, want 1: %v", got, errorIDs(diags))
	}
	d := findDiagnostic(t, diags.Errors, ErrMonitorHTTPURLInvalid)
	assertNoCredentialFragments(t, "message", d.Message)
	if strings.Contains(d.Message, raw) {
		t.Errorf("message %q repeats the whole configured URL", d.Message)
	}
	// The field stays locatable: path, resource and line are unchanged.
	if want := "monitors[0].url"; d.Path != want {
		t.Errorf("Path = %q, want %q", d.Path, want)
	}
	if want := "api"; d.Resource != want {
		t.Errorf("Resource = %q, want %q", d.Resource, want)
	}
	if d.Line == 0 {
		t.Error("Line = 0, want the url's source line")
	}
}

// TestLoadHTTPMonitorURLSchemeDoesNotEchoValue: the scheme refusal states the
// rule, not the configured value, for the same reason.
func TestLoadHTTPMonitorURLSchemeDoesNotEchoValue(t *testing.T) {
	const raw = "ftp://user:password@example.com/hook?token=sekrit"

	cfg, diags := loadString(t, `
monitors:
  - id: api
    type: http
    url: "`+raw+`"
`)

	if cfg != nil {
		t.Fatalf("Load returned a Config for the non-http url %q", raw)
	}
	if got := len(diags.Errors); got != 1 {
		t.Fatalf("got %d errors, want 1: %v", got, errorIDs(diags))
	}
	d := findDiagnostic(t, diags.Errors, ErrMonitorHTTPURLInvalid)
	assertNoCredentialFragments(t, "message", d.Message)
	if strings.Contains(d.Message, raw) {
		t.Errorf("message %q repeats the whole configured URL", d.Message)
	}
	if want := "scheme must be http or https"; !strings.Contains(d.Message, want) {
		t.Errorf("message %q should contain %q", d.Message, want)
	}
}

// TestLoadWebhookURLDoesNotEchoCredentials: a webhook URL is a bearer
// credential, so its scheme refusal must not print it (§9.2). The configured
// value is non-http because only that case produces a load diagnostic.
func TestLoadWebhookURLDoesNotEchoCredentials(t *testing.T) {
	const raw = "ftp://user:password@example.com/%zz?token=sekrit"

	cfg, diags := loadString(t, `
notifications:
  destinations:
    - id: hook
      type: webhook
      url: "`+raw+`"
`)

	if cfg != nil {
		t.Fatalf("Load returned a Config for the invalid webhook url %q", raw)
	}
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if want := "notifications.destinations[0].url"; d.Path != want {
		t.Errorf("Path = %q, want %q", d.Path, want)
	}
	assertNoCredentialFragments(t, "message", d.Message)
	if strings.Contains(d.Message, raw) {
		t.Errorf("message %q repeats the whole configured URL", d.Message)
	}
	if want := "must start with http:// or https://"; !strings.Contains(d.Message, want) {
		t.Errorf("message %q should contain %q", d.Message, want)
	}
}

// TestLoadWebhookBodyTemplateDoesNotEchoSecret: template errors carry position
// text that a future parser may extend with source; a body is redacted material,
// so the diagnostic states the rule and nothing from the template (§9.2).
func TestLoadWebhookBodyTemplateDoesNotEchoSecret(t *testing.T) {
	cfg, diags := loadString(t, `
notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://example.com/hook
      body: 'Bearer sekrit-token {{.Event'
`)

	if cfg != nil {
		t.Fatalf("Load returned a Config for a malformed body template")
	}
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if want := "notifications.destinations[0].body"; d.Path != want {
		t.Errorf("Path = %q, want %q", d.Path, want)
	}
	assertNoCredentialFragments(t, "message", d.Message)
	for _, leaked := range []string{"unclosed action", "template:"} {
		if strings.Contains(d.Message, leaked) {
			t.Errorf("message %q repeats template parser text %q", d.Message, leaked)
		}
	}
}

// TestLoadWebhookHeaderTemplateDoesNotEchoSecret: the header value is a
// credential and its template can fail to parse; the header name is not secret
// and keeps the finding locatable.
func TestLoadWebhookHeaderTemplateDoesNotEchoSecret(t *testing.T) {
	cfg, diags := loadString(t, `
notifications:
  destinations:
    - id: hook
      type: webhook
      url: https://example.com/hook
      headers:
        Authorization: "Bearer sekrit-token {{.Event"
`)

	if cfg != nil {
		t.Fatalf("Load returned a Config for a malformed header template")
	}
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if want := "notifications.destinations[0].headers.Authorization"; d.Path != want {
		t.Errorf("Path = %q, want %q", d.Path, want)
	}
	assertNoCredentialFragments(t, "message", d.Message)
	for _, leaked := range []string{"unclosed action", "template:"} {
		if strings.Contains(d.Message, leaked) {
			t.Errorf("message %q repeats template parser text %q", d.Message, leaked)
		}
	}
	if want := `"Authorization"`; !strings.Contains(d.Message, want) {
		t.Errorf("message %q should name the header %s", d.Message, want)
	}
}

// TestLoadValidHTTPMonitorURLWithUserinfoIsAccepted is the positive control: the
// stricter diagnostics must not reject a URL the check can dial, even when it
// carries userinfo and a query token.
func TestLoadValidHTTPMonitorURLWithUserinfoIsAccepted(t *testing.T) {
	cfg, diags := loadString(t, `
monitors:
  - id: api
    type: http
    url: "http://user:password@example.com/health?token=sekrit"
`)

	if cfg == nil {
		t.Fatalf("Load returned a nil Config for a valid URL: %v", errorIDs(diags))
	}
	if hasID(errorIDs(diags), ErrMonitorHTTPURLInvalid) {
		t.Errorf("valid URL produced %s: %v", ErrMonitorHTTPURLInvalid, diags.Errors)
	}
}

// TestLoadPublicURLDoesNotEchoMalformedURL: `risu.public_url` may carry userinfo
// and a query token, and url.Parse quotes its input when it rejects a malformed
// escape. The diagnostic names the reason, never the value (§14.2).
func TestLoadPublicURLDoesNotEchoMalformedURL(t *testing.T) {
	const raw = "https://user:password@example.com/%zz?token=sekrit"

	cfg, diags := loadString(t, `
risu:
  public_url: "`+raw+`"
`)

	if cfg != nil {
		t.Fatalf("Load returned a Config for the malformed public_url %q", raw)
	}
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if want := "risu.public_url"; d.Path != want {
		t.Errorf("Path = %q, want %q", d.Path, want)
	}
	assertNoCredentialFragments(t, "message", d.Message)
	if strings.Contains(d.Message, raw) {
		t.Errorf("message %q repeats the whole configured value", d.Message)
	}
}

// TestLoadPublicURLPathDoesNotEchoPath: a path is rejected, and a path can be a
// path token (`/hook/<token>`), so the reason must not quote it.
func TestLoadPublicURLPathDoesNotEchoPath(t *testing.T) {
	const raw = "https://example.com/hook/sekrit-token"

	cfg, diags := loadString(t, `
risu:
  public_url: "`+raw+`"
`)

	if cfg != nil {
		t.Fatalf("Load returned a Config for the public_url with a path %q", raw)
	}
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if strings.Contains(d.Message, "sekrit-token") {
		t.Errorf("message %q repeats the path token", d.Message)
	}
	if want := "must not contain a path"; !strings.Contains(d.Message, want) {
		t.Errorf("message %q should contain %q", d.Message, want)
	}
}

// TestLoadPublicURLSchemeDoesNotEchoScheme: the scheme refusal states the rule
// without repeating the configured scheme.
func TestLoadPublicURLSchemeDoesNotEchoScheme(t *testing.T) {
	const raw = "ftp://example.com"

	cfg, diags := loadString(t, `
risu:
  public_url: "`+raw+`"
`)

	if cfg != nil {
		t.Fatalf("Load returned a Config for the non-http public_url %q", raw)
	}
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if strings.Contains(d.Message, "ftp") {
		t.Errorf("message %q repeats the configured scheme", d.Message)
	}
	if want := "scheme must be http or https"; !strings.Contains(d.Message, want) {
		t.Errorf("message %q should contain %q", d.Message, want)
	}
}

// TestLoadCORSOriginsDoesNotEchoEntry: a malformed entry is echoed by
// url.Parse's error and by the loader's own %q; both would print userinfo and
// the query token of an operator typo (§4.5, §14.2).
func TestLoadCORSOriginsDoesNotEchoEntry(t *testing.T) {
	const raw = "https://user:password@example.com/%zz?token=sekrit"

	cfg, diags := loadString(t, `
risu:
  cors_origins:
    - "`+raw+`"
`)

	if cfg != nil {
		t.Fatalf("Load returned a Config for the malformed CORS origin %q", raw)
	}
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if want := "risu.cors_origins"; d.Path != want {
		t.Errorf("Path = %q, want %q", d.Path, want)
	}
	assertNoCredentialFragments(t, "message", d.Message)
	if strings.Contains(d.Message, raw) {
		t.Errorf("message %q repeats the whole configured entry", d.Message)
	}
	if want := "§4.5"; !strings.Contains(d.Message, want) {
		t.Errorf("message %q should keep the %s citation", d.Message, want)
	}
}

// TestLoadValidPublicURLAndCORSOrigins is the positive control: the stricter
// diagnostics must still accept and normalize a valid origin.
func TestLoadValidPublicURLAndCORSOrigins(t *testing.T) {
	cfg, diags := loadString(t, `
risu:
  public_url: "https://Probe.Example.com/"
  cors_origins:
    - "https://Panel.Example.com/"
    - "http://localhost:8080"
`)

	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if cfg == nil {
		t.Fatal("Load returned a nil Config for a valid public_url and CORS origins")
	}
	if want := "https://probe.example.com"; cfg.Risu.PublicURL != want {
		t.Errorf("PublicURL = %q, want %q", cfg.Risu.PublicURL, want)
	}
	want := []string{"https://panel.example.com", "http://localhost:8080"}
	if !slices.Equal(cfg.Risu.CORSOrigins, want) {
		t.Errorf("CORSOrigins = %v, want %v", cfg.Risu.CORSOrigins, want)
	}
}
