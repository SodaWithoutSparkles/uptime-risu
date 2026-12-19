package api

// Cross-origin transport policy (§4.5): the tests here pin the header set the
// Allowlist middleware produces, both for simple requests and for the
// unauthenticated preflight, and that it reads the live configuration so a
// reload changes the next response.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// corsConfig builds a resolved configuration with exactly the given origins.
func corsConfig(origins ...string) *config.Config {
	return &config.Config{Risu: config.Risu{CORSOrigins: origins}}
}

// corsDo sends one request through the complete Handler surface — the same
// surface the daemon serves — and returns the status, body and headers.
func corsDo(t *testing.T, srv *Server, method, path string, headers map[string]string) (int, []byte, http.Header) {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	req, err := http.NewRequest(method, ts.URL+path, nil)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, path, err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp.StatusCode, body, resp.Header
}

// corsHeaders returns every Access-Control-* header on the response, lowercased
// for a readable assertion.
func corsHeaders(header http.Header) map[string]string {
	out := map[string]string{}
	for key, values := range header {
		if strings.HasPrefix(http.CanonicalHeaderKey(key), "Access-Control-") {
			out[http.CanonicalHeaderKey(key)] = strings.Join(values, ", ")
		}
	}
	return out
}

// assertNoCORS fails when the response carries any Access-Control-* header.
func assertNoCORS(t *testing.T, header http.Header) {
	t.Helper()
	if got := corsHeaders(header); len(got) != 0 {
		t.Errorf("Access-Control-* headers = %v, want none", got)
	}
}

// countingAuthn records how often authentication ran and always refuses. A
// preflight must never reach it; a simple request must.
type countingAuthn struct{ calls atomic.Int64 }

func (c *countingAuthn) Authenticate(string) (authz.Principal, bool) {
	c.calls.Add(1)
	return authz.Principal{}, false
}

// TestCORSNoOriginsConfigured covers the same-origin deployment: with no list
// (or no configuration at all) no CORS header is emitted, but the response
// still varies on Origin so a cache cannot confuse the two deployments.
func TestCORSNoOriginsConfigured(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *config.Config
	}{
		{"nil config", nil},
		{"empty list", corsConfig()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &fakeProvider{}
			srv := New(Deps{
				Provider:      provider,
				Authorizer:    allowAll{},
				Authenticator: authz.AllowAll{},
				Access:        authz.AllowAll{},
				Config:        tc.cfg,
				Log:           discardLogger(),
			})

			status, _, header := corsDo(t, srv, http.MethodGet, "/api/v1/state",
				map[string]string{"Origin": "https://panel.example"})
			if status != http.StatusOK {
				t.Fatalf("GET /api/v1/state = %d, want 200", status)
			}
			assertNoCORS(t, header)
			if got := header.Values("Vary"); len(got) == 0 || !strings.Contains(strings.Join(got, ","), "Origin") {
				t.Errorf("Vary = %v, want Origin present", got)
			}
			if provider.callsMade() != 1 {
				t.Errorf("provider calls = %d, want 1", provider.callsMade())
			}
		})
	}
}

// TestCORSAllowlistedSimpleGet covers the simple-request path: an exact
// allowlisted origin is echoed, on an authenticated route, with no credentialed
// CORS (the API is Bearer-only).
func TestCORSAllowlistedSimpleGet(t *testing.T) {
	srv := New(Deps{
		Provider:      &fakeProvider{},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Config:        corsConfig("https://panel.example"),
		Log:           discardLogger(),
	})

	status, _, header := corsDo(t, srv, http.MethodGet, "/api/v1/state",
		map[string]string{"Origin": "https://panel.example"})
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/state = %d, want 200", status)
	}
	if got := header.Get("Access-Control-Allow-Origin"); got != "https://panel.example" {
		t.Errorf("Access-Control-Allow-Origin = %q, want the exact origin", got)
	}
	if got := header.Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("Access-Control-Allow-Credentials = %q, want unset: auth is a Bearer header", got)
	}
	if got := header.Values("Vary"); len(got) == 0 || !strings.Contains(strings.Join(got, ","), "Origin") {
		t.Errorf("Vary = %v, want Origin present", got)
	}
	for _, value := range header.Values("Access-Control-Allow-Origin") {
		if value == "*" || value == "null" {
			t.Errorf("Access-Control-Allow-Origin = %q, want a concrete allowlisted origin", value)
		}
	}
}

// TestCORSUnlistedOrigin covers the negative case, including the near-misses an
// exact match must refuse: a subdomain, a suffix that merely ends with the
// allowlisted host, a scheme mismatch, an explicit port, "null" and "*".
func TestCORSUnlistedOrigin(t *testing.T) {
	srv := New(Deps{
		Provider:      &fakeProvider{},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Config:        corsConfig("https://panel.example"),
		Log:           discardLogger(),
	})

	for _, origin := range []string{
		"https://evil.example",
		"https://evil.example.com",
		"https://panel.example.evil",
		"http://panel.example",
		"https://panel.example:8443",
		"null",
		"*",
	} {
		t.Run(origin, func(t *testing.T) {
			status, _, header := corsDo(t, srv, http.MethodGet, "/api/v1/state",
				map[string]string{"Origin": origin})
			if status != http.StatusOK {
				t.Fatalf("GET /api/v1/state = %d, want 200", status)
			}
			assertNoCORS(t, header)
		})
	}
}

// TestCORSPreflightSkipsAuthentication covers the design point: an OPTIONS
// preflight on a protected route is answered 204 with the allow headers, before
// authentication runs and without reaching a handler. The authenticator counts
// its calls and refuses everything, so a 204 could not come from the protected
// path; the provider count proves no handler ran either.
func TestCORSPreflightSkipsAuthentication(t *testing.T) {
	authn := &countingAuthn{}
	provider := &fakeProvider{}
	srv := New(Deps{
		Provider:      provider,
		Authorizer:    authz.DenyAll{},
		Authenticator: authn,
		Access:        authz.AllowAll{},
		Config:        corsConfig("https://panel.example"),
		Log:           discardLogger(),
	})

	status, body, header := corsDo(t, srv, http.MethodOptions, "/api/v1/state",
		map[string]string{"Origin": "https://panel.example"})
	if status != http.StatusNoContent {
		t.Fatalf("OPTIONS /api/v1/state = %d, want 204; body=%q", status, body)
	}
	if got := header.Get("Access-Control-Allow-Origin"); got != "https://panel.example" {
		t.Errorf("Access-Control-Allow-Origin = %q, want the exact origin", got)
	}
	if got := header.Get("Access-Control-Allow-Methods"); got != corsAllowMethods {
		t.Errorf("Access-Control-Allow-Methods = %q, want %q", got, corsAllowMethods)
	}
	if got := header.Get("Access-Control-Allow-Headers"); got != corsAllowHeaders {
		t.Errorf("Access-Control-Allow-Headers = %q, want %q", got, corsAllowHeaders)
	}
	if got := header.Get("Access-Control-Max-Age"); got != corsMaxAge {
		t.Errorf("Access-Control-Max-Age = %q, want %q", got, corsMaxAge)
	}
	if got := header.Get("Access-Control-Allow-Credentials"); got != "" {
		t.Errorf("Access-Control-Allow-Credentials = %q, want unset", got)
	}
	if n := authn.calls.Load(); n != 0 {
		t.Errorf("Authenticate calls = %d, want 0: a preflight must not require authentication", n)
	}
	if n := provider.callsMade(); n != 0 {
		t.Errorf("provider calls = %d, want 0: a preflight must not reach a handler", n)
	}

	// The same route without the preflight still authenticates and is refused:
	// the preflight bypass is not a hole in the real request path.
	status, _, header = corsDo(t, srv, http.MethodGet, "/api/v1/state",
		map[string]string{"Origin": "https://panel.example"})
	if status != http.StatusUnauthorized {
		t.Errorf("GET /api/v1/state with no token = %d, want 401", status)
	}
	if got := authn.calls.Load(); got != 1 {
		t.Errorf("Authenticate calls = %d, want 1 after the simple request", got)
	}
	if got := header.Get("Access-Control-Allow-Origin"); got != "https://panel.example" {
		t.Errorf("GET Access-Control-Allow-Origin = %q, want the exact origin", got)
	}
}

// TestCORSPreflightUnlistedOrigin covers the bounded refusal: an unlisted origin
// still receives the bare 204 (the method is answered, not routed), with no
// Access-Control-* header at all, so it learns nothing beyond "a preflight is
// handled".
func TestCORSPreflightUnlistedOrigin(t *testing.T) {
	srv := New(Deps{
		Provider:      &fakeProvider{},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Config:        corsConfig("https://panel.example"),
		Log:           discardLogger(),
	})

	for _, path := range []string{"/api/v1/state", "/api/v1/nope", "/api/v1/push/beat"} {
		t.Run(path, func(t *testing.T) {
			status, body, header := corsDo(t, srv, http.MethodOptions, path,
				map[string]string{"Origin": "https://evil.example"})
			if status != http.StatusNoContent {
				t.Fatalf("OPTIONS %s = %d, want 204; body=%q", path, status, body)
			}
			if len(body) != 0 {
				t.Errorf("body = %q, want empty", body)
			}
			assertNoCORS(t, header)
			if got := header.Values("Vary"); len(got) == 0 || !strings.Contains(strings.Join(got, ","), "Origin") {
				t.Errorf("Vary = %v, want Origin present", got)
			}
		})
	}
}

// TestCORSPreflightDoesNotRevealRoutes pins that an existing protected route and
// an undeclared one answer identically to an unlisted origin.
func TestCORSPreflightDoesNotRevealRoutes(t *testing.T) {
	srv := New(Deps{
		Provider:      &fakeProvider{},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Config:        corsConfig("https://panel.example"),
		Log:           discardLogger(),
	})

	headers := map[string]string{"Origin": "https://evil.example"}
	existingStatus, existingBody, existingHeader := corsDo(t, srv, http.MethodOptions, "/api/v1/state", headers)
	missingStatus, missingBody, missingHeader := corsDo(t, srv, http.MethodOptions, "/api/v1/nope", headers)
	if existingStatus != missingStatus {
		t.Errorf("status existing=%d missing=%d, want the same", existingStatus, missingStatus)
	}
	if string(existingBody) != string(missingBody) {
		t.Errorf("body existing=%q missing=%q, want the same", existingBody, missingBody)
	}
	if got, want := corsHeaders(existingHeader), corsHeaders(missingHeader); len(got) != len(want) {
		t.Errorf("headers existing=%v missing=%v, want the same set", got, want)
	}
}

// TestCORSPushRouteEchoesOrigin covers the push ingest route: it is registered
// on the outer mux, outside the principal router, so the CORS wrapper must cover
// it too.
func TestCORSPushRouteEchoesOrigin(t *testing.T) {
	cfg := pushConfig(t, pushBeatToken)
	cfg.Risu.CORSOrigins = []string{"https://panel.example"}
	srv := New(Deps{
		Provider:      &fakeProvider{},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Push:          newPushFake(),
		Config:        cfg,
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return pushNow }

	status, body, header := corsDo(t, srv, http.MethodPost,
		"/api/v1/push/beat?auth="+pushBeatToken,
		map[string]string{"Origin": "https://panel.example"})
	if status != http.StatusOK {
		t.Fatalf("POST /api/v1/push/beat = %d, want 200; body=%q", status, body)
	}
	if got := header.Get("Access-Control-Allow-Origin"); got != "https://panel.example" {
		t.Errorf("Access-Control-Allow-Origin = %q, want the exact origin", got)
	}
}

// TestCORSReloadChangesTheNextResponse pins the reload semantics: the middleware
// reads the live configuration per request, so SetConfig alone changes the next
// response with no server rebuild.
func TestCORSReloadChangesTheNextResponse(t *testing.T) {
	srv := New(Deps{
		Provider:      &fakeProvider{},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Config:        corsConfig("https://old.example"),
		Log:           discardLogger(),
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	fetch := func(origin string) http.Header {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/state", nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Origin", origin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /api/v1/state: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/v1/state = %d, want 200", resp.StatusCode)
		}
		return resp.Header
	}

	if got := fetch("https://old.example").Get("Access-Control-Allow-Origin"); got != "https://old.example" {
		t.Errorf("before reload Access-Control-Allow-Origin = %q, want old.example", got)
	}
	if got := fetch("https://new.example").Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("before reload new.example echoed as %q, want no echo", got)
	}

	srv.SetConfig(corsConfig("https://new.example"))

	if got := fetch("https://new.example").Get("Access-Control-Allow-Origin"); got != "https://new.example" {
		t.Errorf("after reload Access-Control-Allow-Origin = %q, want new.example", got)
	}
	if got := fetch("https://old.example").Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("after reload old.example echoed as %q, want no echo", got)
	}
}
