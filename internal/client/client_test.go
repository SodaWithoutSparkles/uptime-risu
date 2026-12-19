package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// envFrom builds a client.Env over a fixed variable map, ignoring the process
// environment so a machine's $RISU_URL cannot change a test's outcome.
func envFrom(values map[string]string, home string, readFile func(string) ([]byte, error)) Env {
	return Env{
		LookupEnv: func(key string) (string, bool) { v, ok := values[key]; return v, ok },
		HomeDir:   home,
		ReadFile:  readFile,
	}
}

// TestResolvePrecedence covers the URL and token tiers with origin binding.
func TestResolvePrecedence(t *testing.T) {
	file := Config{URL: "https://file.example", Token: "file-token"}
	readFile := func(string) ([]byte, error) {
		return []byte(fmt.Sprintf("url = %q\ntoken = %q\n", file.URL, file.Token)), nil
	}
	env := envFrom(map[string]string{
		"RISU_URL":   "https://env.example",
		"RISU_TOKEN": "env-token",
	}, "/home/op", readFile)
	fileOnly := envFrom(nil, "/home/op", readFile)
	envTokenOnly := envFrom(map[string]string{"RISU_TOKEN": "env-token"}, "/home/op", readFile)

	cases := []struct {
		name      string
		flags     Config
		env       Env
		wantURL   string
		wantToken string
	}{
		{"flags beat env and file", Config{URL: "https://flag.example", Token: "flag-token"}, env, "https://flag.example", "flag-token"},
		{"env beats file", Config{}, env, "https://env.example", "env-token"},
		{"file is the last tier", Config{}, fileOnly, "https://file.example", "file-token"},
		{"same environment origin", Config{URL: "https://ENV.example:443/prefix"}, env, "https://ENV.example:443/prefix", "env-token"},
		{"different environment origin", Config{URL: "https://flag.example"}, env, "https://flag.example", ""},
		{"same file origin", Config{URL: "https://FILE.example:0443/prefix"}, fileOnly, "https://FILE.example:0443/prefix", "file-token"},
		{"different file origin scheme", Config{URL: "http://file.example"}, fileOnly, "http://file.example", ""},
		{"different file origin port", Config{URL: "https://file.example:8443"}, fileOnly, "https://file.example:8443", ""},
		{"env token against file origin", Config{}, envTokenOnly, "https://file.example", "env-token"},
		{"env token cannot leave file origin", Config{URL: "https://flag.example"}, envTokenOnly, "https://flag.example", ""},
		{"env token with no configured URL", Config{URL: "https://flag.example"}, envFrom(map[string]string{"RISU_TOKEN": "env-token"}, "", nil), "https://flag.example", "env-token"},
		{"file token with no configured URL", Config{URL: "https://flag.example"}, envFrom(nil, "/home/op", func(string) ([]byte, error) {
			return []byte("token = \"file-token\"\n"), nil
		}), "https://flag.example", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, c, err := Resolve(tc.flags, tc.env)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if cfg.URL != tc.wantURL || cfg.Token != tc.wantToken {
				t.Errorf("resolved = %+v, want URL %q token %q", cfg, tc.wantURL, tc.wantToken)
			}
			if c == nil {
				t.Fatal("Resolve returned a nil client")
			}
			if c.baseURL != strings.TrimRight(tc.wantURL, "/") {
				t.Errorf("client baseURL = %q, want %q", c.baseURL, strings.TrimRight(tc.wantURL, "/"))
			}
		})
	}
}

func TestResolveDoesNotSendStoredBearerToOverriddenOrigin(t *testing.T) {
	auth := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	e := envFrom(nil, "/home/op", func(string) ([]byte, error) {
		return []byte("url = \"https://saved.example\"\ntoken = \"saved-token\"\n"), nil
	})
	for _, token := range []string{"", "explicit-token"} {
		_, c, err := Resolve(Config{URL: srv.URL, Token: token}, e)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if err := c.Get(context.Background(), "/api/v1/state", nil, nil); err != nil {
			t.Fatalf("Get: %v", err)
		}
		want := ""
		if token != "" {
			want = "Bearer " + token
		}
		select {
		case got := <-auth:
			if got != want {
				t.Errorf("Authorization = %q, want %q", got, want)
			}
		default:
			t.Fatal("server never received the request")
		}
	}
}

// TestResolveMissingURL: no tier supplied a URL, so resolution fails with the
// documented error and no client — the CLI turns this into exit 3.
func TestResolveMissingURL(t *testing.T) {
	_, c, err := Resolve(Config{}, envFrom(nil, "/home/op", func(string) ([]byte, error) {
		return nil, os.ErrNotExist
	}))
	if err == nil {
		t.Fatal("Resolve succeeded with no URL")
	}
	if !UnresolvedURL(err) {
		t.Errorf("UnresolvedURL(%v) = false, want true", err)
	}
	if c != nil {
		t.Error("Resolve returned a client alongside the error")
	}
	if !strings.Contains(err.Error(), "RISU_URL") {
		t.Errorf("error %q does not name the resolution tiers", err)
	}
}

// TestParseTOML pins the tiny reader: `key = "value"`, comments, optional
// quotes, unknown keys ignored, missing file not an error.
func TestParseTOML(t *testing.T) {
	cfg := parseTOML([]byte(`
# a comment
url  = "https://risu.edge-1.internal"   # inline comment
token = 'rt_abc'
unknown = "ignored"
[section]
nested = "ignored"
bare = https://bare.example
`))
	if cfg.URL != "https://risu.edge-1.internal" {
		t.Errorf("url = %q, want the quoted value", cfg.URL)
	}
	if cfg.Token != "rt_abc" {
		t.Errorf("token = %q, want the single-quoted value", cfg.Token)
	}
	if got := parseTOML([]byte("url = https://bare.example\n")); got.URL != "https://bare.example" {
		t.Errorf("bare url = %q, want https://bare.example", got.URL)
	}
	if got := parseTOML([]byte("not toml at all\n")); got.URL != "" {
		t.Errorf("garbage produced a URL: %q", got.URL)
	}
}

// TestReadClientFileMissingIsNotAnError: a missing client.toml simply
// contributes nothing.
func TestReadClientFileMissingIsNotAnError(t *testing.T) {
	cfg := readClientFile(envFrom(nil, t.TempDir(), os.ReadFile))
	if cfg.URL != "" || cfg.Token != "" {
		t.Errorf("missing file produced %+v, want empty", cfg)
	}
}

// TestResolveReadsRealHomeFile wires a real file under a temporary HOME, the
// way an operator writes ~/.config/risu/client.toml.
func TestResolveReadsRealHomeFile(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "risu")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "client.toml"),
		[]byte("url = \"https://file.example\"\ntoken = \"rt_file\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := Resolve(Config{}, envFrom(nil, home, os.ReadFile))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if cfg.URL != "https://file.example" || cfg.Token != "rt_file" {
		t.Errorf("resolved = %+v, want the file's values", cfg)
	}
}

// TestGetSendsBearerToken: a token is sent as an Authorization bearer header.
func TestGetSendsBearerToken(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL, Token: "rt_secret"})
	if err := c.Get(context.Background(), "/api/v1/state", nil, nil); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got != "Bearer rt_secret" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer rt_secret")
	}
}

// TestGetNoTokenSendsNoHeader: an empty token must not produce "Bearer ".
func TestGetNoTokenSendsNoHeader(t *testing.T) {
	var present bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, present = r.Header["Authorization"]
		fmt.Fprint(w, `{}`)
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL})
	if err := c.Get(context.Background(), "/api/v1/state", nil, nil); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if present {
		t.Error("an Authorization header was sent with no token")
	}
}

// TestGetForbidden: a 403 is an *HTTPError carrying the status and no body.
func TestGetForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied by policy", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL})
	err := c.Get(context.Background(), "/api/v1/state", nil, nil)
	if err == nil {
		t.Fatal("Get succeeded on a 403")
	}
	if StatusCode(err) != http.StatusForbidden {
		t.Errorf("StatusCode = %d, want 403", StatusCode(err))
	}
	if strings.Contains(err.Error(), "denied by policy") {
		t.Errorf("error %q leaked the response body", err)
	}
}

func TestHTTPErrorUsesStandardStatusText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		fmt.Fprint(buf, "HTTP/1.1 502 proxy-controlled-secret\r\nContent-Length: 0\r\n\r\n")
		if err := buf.Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL})
	err := c.Get(context.Background(), "/api/v1/state", nil, nil)
	if got := StatusCode(err); got != http.StatusBadGateway {
		t.Fatalf("StatusCode = %d, want 502 (error %v)", got, err)
	}
	const want = "daemon returned 502 Bad Gateway for GET /api/v1/state"
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
}

// TestGetNotFound: a 404 carries its status so the CLI can map it to exit 1.
func TestGetNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL})
	if got := StatusCode(c.Get(context.Background(), "/api/v1/history", nil, nil)); got != http.StatusNotFound {
		t.Errorf("StatusCode = %d, want 404", got)
	}
}

// TestGetTimeout: a request slower than the client timeout fails rather than
// blocking forever.
func TestGetTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(func() { close(release); srv.Close() })

	c := New(Config{URL: srv.URL})
	c.http.Timeout = 50 * time.Millisecond

	err := c.Get(context.Background(), "/api/v1/state", nil, nil)
	if err == nil {
		t.Fatal("Get succeeded despite the timeout")
	}
	if StatusCode(err) != 0 {
		t.Errorf("StatusCode = %d, want 0 (a transport error, not an HTTP status)", StatusCode(err))
	}
}

// TestGetOversizedBodyIsBounded: a body larger than the cap is an error, not an
// unbounded read.
func TestGetOversizedBodyIsBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := strings.Repeat("a", 64*1024)
		for written := 0; written <= maxBody+len(chunk); written += len(chunk) {
			if _, err := fmt.Fprint(w, chunk); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL})
	err := c.Get(context.Background(), "/api/v1/state", nil, &json.RawMessage{})
	if err == nil {
		t.Fatal("Get accepted an oversized body")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("error = %v, want an oversized-body error", err)
	}
}

// TestDoPostsJSONBody: Do sends the JSON body with the matching content type,
// which is what the silence and acknowledgement routes require.
func TestDoPostsJSONBody(t *testing.T) {
	var (
		gotMethod string
		gotBody   string
		gotType   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotMethod = r.Method
		gotBody = string(body)
		gotType = r.Header.Get("Content-Type")
		fmt.Fprint(w, `{"id":9}`)
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL})
	var out json.RawMessage
	err := c.Do(context.Background(), http.MethodPost, "/api/v1/alerts/silence", nil,
		map[string]any{"resource": "api", "duration": "1h"}, &out)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %s, want POST", gotMethod)
	}
	if gotType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotType)
	}
	if !strings.Contains(gotBody, `"resource":"api"`) || !strings.Contains(gotBody, `"duration":"1h"`) {
		t.Errorf("body = %q, want the encoded request", gotBody)
	}
	if !strings.Contains(string(out), `"id":9`) {
		t.Errorf("out = %s, want the response document", out)
	}
}

// TestDoEmptyBodyWithOutIsNotAnError: a 204 has nothing to decode, so a non-nil
// out must not turn it into a failure.
func TestDoEmptyBodyWithOutIsNotAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL})
	var out json.RawMessage
	if err := c.Do(context.Background(), http.MethodDelete, "/api/v1/alerts/silences/9", nil, nil, &out); err != nil {
		t.Fatalf("Do on 204: %v", err)
	}
	if len(out) != 0 {
		t.Errorf("out = %s, want no document", out)
	}
}

// TestDoOversizedRequestIsBounded: a request body over the cap is rejected
// before it is sent.
func TestDoOversizedRequestIsBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the oversized request reached the daemon")
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL})
	err := c.Do(context.Background(), http.MethodPost, "/api/v1/alerts/silence", nil,
		map[string]string{"reason": strings.Repeat("a", maxRequest+1)}, nil)
	if err == nil {
		t.Fatal("Do accepted an oversized request body")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("error = %v, want an oversized-request error", err)
	}
}

// TestRedirectCrossOriginRefusedWithToken: a bearer token is bound to the
// configured daemon origin. A redirect to any other origin is refused before
// the hop is sent, so the target receives no request, and the error is fixed
// text: net/http's *url.Error would otherwise name the redirect URL, which the
// daemon controls and may carry a secret in its query.
func TestRedirectCrossOriginRefusedWithToken(t *testing.T) {
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		fmt.Fprint(w, `{"ok":true}`)
	}))
	t.Cleanup(target.Close)

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/api/v1/state?access_token=rt_secret_from_daemon", http.StatusFound)
	}))
	t.Cleanup(source.Close)

	c := New(Config{URL: source.URL, Token: "rt_secret"})
	err := c.Get(context.Background(), "/api/v1/state", nil, nil)
	if err == nil {
		t.Fatal("Get followed a cross-origin redirect while a token was configured")
	}
	if targetHits != 0 {
		t.Fatalf("redirect target received %d requests, want 0", targetHits)
	}
	if !errors.Is(err, errCrossOriginRedirect) {
		t.Errorf("error = %v, want errCrossOriginRedirect", err)
	}
	if got := err.Error(); got != "daemon redirect to another origin refused" {
		t.Errorf("error text = %q, want the fixed refusal", got)
	}
	targetURL, parseErr := url.Parse(target.URL)
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	for _, leak := range []string{targetURL.Hostname(), "rt_secret_from_daemon", "access_token"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("error %q leaks %q", err, leak)
		}
	}
}

// TestRedirectSameOriginFollowedWithToken: a same-origin hop (same scheme, host
// and effective port) is still followed, and the bearer token is sent to it.
func TestRedirectSameOriginFollowedWithToken(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/api/v1/state?cursor=1", http.StatusFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL, Token: "rt_secret"})
	if err := c.Get(context.Background(), "/start", nil, nil); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if gotAuth != "Bearer rt_secret" {
		t.Errorf("Authorization on the hop = %q, want %q", gotAuth, "Bearer rt_secret")
	}
}

// TestRedirectCrossOriginFollowedWithoutToken: with no token there is no
// credential to protect, so redirects keep net/http's default behaviour.
func TestRedirectCrossOriginFollowedWithoutToken(t *testing.T) {
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		fmt.Fprint(w, `{"ok":true}`)
	}))
	t.Cleanup(target.Close)

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/api/v1/state", http.StatusFound)
	}))
	t.Cleanup(source.Close)

	c := New(Config{URL: source.URL})
	if err := c.Get(context.Background(), "/api/v1/state", nil, nil); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if targetHits != 1 {
		t.Errorf("redirect target received %d requests, want 1", targetHits)
	}
}

// TestRedirectMalformedLocationRefused: net/http parses the Location header
// before CheckRedirect runs, and its parse error quotes the header verbatim.
// That header is daemon-controlled and can carry a credential, so the CLI must
// see fixed text instead of the raw *url.Error.
func TestRedirectMalformedLocationRefused(t *testing.T) {
	const location = "https://user:sekrit@exa mple.com/%zz?access_token=SEKRIT"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL, Token: "rt_secret"})
	err := c.Get(context.Background(), "/api/v1/state", nil, nil)
	if err == nil {
		t.Fatal("Get accepted a malformed redirect Location")
	}
	if got := err.Error(); got != "daemon request failed" {
		t.Errorf("error text = %q, want %q", got, "daemon request failed")
	}
	for _, leak := range []string{"SEKRIT", "sekrit", "exa mple.com", "example.com", "%zz", "Location", "access_token"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("error %q leaks %q", err, leak)
		}
	}
	if got := StatusCode(err); got != 0 {
		t.Errorf("StatusCode = %d, want 0 for a transport error", got)
	}
}

// TestMalformedConfiguredURLIsFixed: Resolve only checks that the URL is
// non-empty, so a malformed configured URL reaches New and fails when the
// request is constructed. The parse error quotes the URL, including its
// userinfo, so the CLI must see fixed text instead.
func TestMalformedConfiguredURLIsFixed(t *testing.T) {
	c := New(Config{URL: "https://user:sekrit@exa mple.com", Token: "t"})
	err := c.Get(context.Background(), "/api/v1/state", nil, nil)
	if err == nil {
		t.Fatal("Get accepted a malformed configured URL")
	}
	if got := err.Error(); got != "daemon request failed" {
		t.Errorf("error text = %q, want %q", got, "daemon request failed")
	}
	for _, leak := range []string{"sekrit", "SEKRIT", "exa mple.com", "example.com", "user:", "https://"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("error %q leaks %q", err, leak)
		}
	}
	if got := StatusCode(err); got != 0 {
		t.Errorf("StatusCode = %d, want 0 for a request-construction error", got)
	}
}

// TestResponseBodyReadFailureIsFixed: a response that ends before its declared
// Content-Length is a transport read error, and the underlying error can name
// the connection. The CLI must see a fixed category instead.
func TestResponseBodyReadFailureIsFixed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		fmt.Fprint(buf, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"ok\":")
		if err := buf.Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL, Token: "rt_secret"})
	err := c.Get(context.Background(), "/api/v1/state", nil, nil)
	if err == nil {
		t.Fatal("Get accepted a truncated response body")
	}
	if got := err.Error(); got != "daemon request failed" {
		t.Errorf("error text = %q, want %q", got, "daemon request failed")
	}
	addr := strings.TrimPrefix(srv.URL, "http://")
	for _, leak := range []string{addr, "127.0.0.1", "unexpected EOF"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("error %q leaks %q", err, leak)
		}
	}
	if got := StatusCode(err); got != 0 {
		t.Errorf("StatusCode = %d, want 0 for a body read error", got)
	}
}

// TestDaemonTransportErrorCategories pins every fixed label and, for each, that
// no text from the underlying error reaches the message.
func TestDaemonTransportErrorCategories(t *testing.T) {
	refused := &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
	}
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"deadline", fmt.Errorf("Get \"https://user:sekrit@daemon\": %w", context.DeadlineExceeded), "daemon request timed out"},
		{"canceled", fmt.Errorf("Get \"https://user:sekrit@daemon\": %w", context.Canceled), "daemon request canceled"},
		{"name resolution", &net.DNSError{Err: "no such host", Name: "sekrit-daemon.example"}, "daemon name resolution failed"},
		{"connection refused", fmt.Errorf("Get \"https://daemon\": %w", refused), "daemon connection refused"},
		{"connection reset", fmt.Errorf("write: %w", syscall.ECONNRESET), "daemon connection reset"},
		{"network unreachable", fmt.Errorf("dial: %w", syscall.ENETUNREACH), "daemon network unreachable"},
		{"host unreachable", fmt.Errorf("dial: %w", syscall.EHOSTUNREACH), "daemon network unreachable"},
		{"certificate", &tls.CertificateVerificationError{Err: errors.New("sekrit certificate")}, "daemon TLS failure"},
		{"generic", errors.New(`failed to parse Location header "SEKRIT"`), "daemon request failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := daemonTransportError(tc.err)
			if got.Error() != tc.want {
				t.Errorf("error = %q, want %q", got, tc.want)
			}
			if strings.Contains(got.Error(), "SEKRIT") || strings.Contains(got.Error(), "sekrit") {
				t.Errorf("error %q copied text from the underlying error", got)
			}
		})
	}
}

// TestRedirectLimitWithToken: same-origin hops keep net/http's ten-hop cap, and
// exceeding it is fixed text like the cross-origin refusal.
func TestRedirectLimitWithToken(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/loop", http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL, Token: "rt_secret"})
	err := c.Get(context.Background(), "/loop", nil, nil)
	if err == nil {
		t.Fatal("Get followed a redirect loop without bound")
	}
	if !errors.Is(err, errRedirectLimit) {
		t.Errorf("error = %v, want errRedirectLimit", err)
	}
	if got := err.Error(); got != "daemon redirect limit exceeded" {
		t.Errorf("error text = %q, want the fixed limit", got)
	}
}

// TestSameOrigin pins the canonical comparison: scheme and effective port are
// part of the origin, hostnames compare case-insensitively, and IPv6 literals
// compare through url.URL rather than their textual spelling.
func TestSameOrigin(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want bool
	}{
		{"same origin, different paths", "https://risu.example/api", "https://risu.example/other", true},
		{"omitted default port", "https://risu.example", "https://risu.example:443/x", true},
		{"numeric port", "https://risu.example:0443", "https://risu.example:443", true},
		{"uppercase hostname", "https://RISU.example", "https://risu.example", true},
		{"ipv6 literal", "http://[::1]:8080/a", "http://[::1]:8080/b", true},
		{"different port", "http://127.0.0.1:8080", "http://127.0.0.1:8081", false},
		{"https to http downgrade", "https://risu.example", "http://risu.example", false},
		{"subdomain", "https://risu.example", "https://evil.risu.example", false},
		{"different hostname", "https://risu.example", "https://other.example", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, err := url.Parse(tc.a)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.a, err)
			}
			b, err := url.Parse(tc.b)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.b, err)
			}
			if got := sameOrigin(a, b); got != tc.want {
				t.Errorf("sameOrigin(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

// TestGetQueryAndRawCapture: query values are encoded and a *json.RawMessage
// captures the document verbatim for `--format json`.
func TestGetQueryAndRawCapture(t *testing.T) {
	var rawQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawQuery = r.URL.RawQuery
		fmt.Fprint(w, `{"resource":{"id":"api","kind":"monitor"}}`)
	}))
	t.Cleanup(srv.Close)

	c := New(Config{URL: srv.URL})
	var raw json.RawMessage
	err := c.Get(context.Background(), "/api/v1/history", url.Values{"resource": {"api"}, "kind": {"monitor"}}, &raw)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !strings.Contains(rawQuery, "resource=api") || !strings.Contains(rawQuery, "kind=monitor") {
		t.Errorf("query = %q, want resource and kind", rawQuery)
	}
	if !strings.Contains(string(raw), `"id":"api"`) {
		t.Errorf("raw = %s, want the API document", raw)
	}
}
