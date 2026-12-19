package panel

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The handler's contract is small enough to pin exactly: what it serves, what it
// refuses to serve, and the two cache policies. These are the properties the
// daemon's wiring depends on — in particular that the panel can never answer for
// /api/.
func TestHandlerServesIndexAtRoot(t *testing.T) {
	rec := get(t, "/")

	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache: index.html points at the hashed assets", cc)
	}
	if !strings.Contains(rec.Body.String(), `id="root"`) {
		t.Error("index.html body does not contain the mount point")
	}
}

func TestHandlerFallsBackToIndexForUnknownPaths(t *testing.T) {
	rec := get(t, "/monitors/api")

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /monitors/api = %d, want 200 (SPA fallback)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `id="root"`) {
		t.Error("SPA fallback did not serve index.html")
	}
}

// The panel must never shadow the API: an /api/ path is 404 from this handler,
// which is what lets the daemon mount the API routes around it in any order.
func TestHandlerRefusesAPIPaths(t *testing.T) {
	for _, path := range []string{"/api", "/api/", "/api/v1/state", "/api/v1/events", "/api/nope/deep"} {
		rec := get(t, path)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
		if strings.Contains(rec.Body.String(), `id="root"`) {
			t.Errorf("GET %s served the panel: the API would be shadowed", path)
		}
	}
}

func TestHandlerServesHashedAssetsWithALongCache(t *testing.T) {
	assets, err := fs.Glob(dist, "dist/assets/*")
	if err != nil || len(assets) == 0 {
		t.Fatalf("no built assets found in dist (glob error %v): run `npm install` and `node_modules/.bin/vite build`", err)
	}
	asset := assets[0]

	rec := get(t, "/"+strings.TrimPrefix(asset, "dist/"))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", asset, rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("Cache-Control = %q, want an immutable long cache for a content-hashed asset", cc)
	}
}

func TestHandlerRejectsOtherMethods(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST / = %d, want 405", rec.Code)
	}
}

func TestHasHashedName(t *testing.T) {
	hashed := []string{"index-C6_8CSXn.js", "index-Cu6l_CMu.css", "manifest-Ab1Cd2Ef.json"}
	plain := []string{"index.html", "favicon.ico", "logo.svg", "data-v1.js", "index-abc.js"}

	for _, name := range hashed {
		if !hasHashedName(name) {
			t.Errorf("hasHashedName(%q) = false, want true", name)
		}
	}
	for _, name := range plain {
		if hasHashedName(name) {
			t.Errorf("hasHashedName(%q) = true, want false", name)
		}
	}
}

func get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, req)
	return rec
}

// Every panel response carries the same framing and referrer policy, and the CSP
// keeps scripts same-origin only (§4.5). The three response kinds the handler
// produces are covered: the shell at /, the SPA fallback, and a hashed asset.
func TestHandlerSetsSecurityHeaders(t *testing.T) {
	shell := get(t, "/")
	if shell.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", shell.Code)
	}
	assertSecurityHeaders(t, shell, "SPA shell")

	fallback := get(t, "/monitors/api")
	if fallback.Code != http.StatusOK {
		t.Fatalf("GET /monitors/api = %d, want 200 (SPA fallback)", fallback.Code)
	}
	assertSecurityHeaders(t, fallback, "SPA fallback")

	assets, err := fs.Glob(dist, "dist/assets/*")
	if err != nil || len(assets) == 0 {
		t.Fatalf("no built assets found in dist (glob error %v): run `npm install` and `node_modules/.bin/vite build`", err)
	}
	assetPath := "/" + strings.TrimPrefix(assets[0], "dist/")
	asset := get(t, assetPath)
	if asset.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", assetPath, asset.Code)
	}
	assertSecurityHeaders(t, asset, "hashed asset")
}

func assertSecurityHeaders(t *testing.T, rec *httptest.ResponseRecorder, label string) {
	t.Helper()

	csp := rec.Header().Get("Content-Security-Policy")
	if csp == "" {
		t.Fatalf("%s: no Content-Security-Policy header", label)
	}
	if !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("%s: CSP = %q, want frame-ancestors 'none'", label, csp)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("%s: X-Frame-Options = %q, want DENY", label, got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("%s: Referrer-Policy = %q, want no-referrer", label, got)
	}

	directives := parseCSP(csp)
	scriptSrc, ok := directives["script-src"]
	if !ok {
		t.Fatalf("%s: CSP has no script-src directive: %q", label, csp)
	}
	if !scriptSrc["'self'"] {
		t.Errorf("%s: script-src = %v, want 'self'", label, scriptSrc)
	}
	if scriptSrc["'unsafe-eval'"] {
		t.Errorf("%s: script-src allows 'unsafe-eval': %q", label, csp)
	}
	if scriptSrc["'unsafe-inline'"] {
		t.Errorf("%s: script-src allows 'unsafe-inline': %q", label, csp)
	}

	// connect-src must keep accepting another daemon origin: the server switcher
	// and an absolute risu.apiBase point the poll and the stream elsewhere.
	connectSrc, ok := directives["connect-src"]
	if !ok {
		t.Fatalf("%s: CSP has no connect-src directive: %q", label, csp)
	}
	for _, src := range []string{"'self'", "http:", "https:"} {
		if !connectSrc[src] {
			t.Errorf("%s: connect-src = %v, want %s", label, connectSrc, src)
		}
	}
}

// parseCSP splits a Content-Security-Policy into directive -> source set so a
// test can assert on one directive without a substring match leaking in from
// another (style-src legitimately allows 'unsafe-inline').
func parseCSP(csp string) map[string]map[string]bool {
	out := make(map[string]map[string]bool)
	for _, directive := range strings.Split(csp, ";") {
		fields := strings.Fields(strings.TrimSpace(directive))
		if len(fields) == 0 {
			continue
		}
		name := strings.ToLower(fields[0])
		sources := out[name]
		if sources == nil {
			sources = make(map[string]bool)
			out[name] = sources
		}
		for _, source := range fields[1:] {
			sources[source] = true
		}
	}
	return out
}
