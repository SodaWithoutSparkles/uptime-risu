package api

// Phase 3: GET|POST /api/v1/push/{id} (§5.2, §10.1) and the three monitor
// payload fields it adds to §10.2. Every case is driven through
// httptest.NewServer(srv.Handler()): the route lives on the outer mux, beside
// the anonymous status route, so the srv.Router() helper cannot reach it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// Ingest credentials for the fixture monitors. Each is at least
// config.MinPushTokenLength characters so the loader accepts it.
const (
	pushBeatToken  = "push-beat-token-0123456789abcdef0123"
	pushPlainToken = "push-plain-token-0123456789abcdef012"
	pushWildToken  = "push-wild-token-0123456789abcdef0123"
	pushOffToken   = "push-off-token-0123456789abcdef01234"
	// pushBeatImpostor differs from pushBeatToken in its last digit only, so a
	// wrong-token comparison of the correct length is exercised.
	pushBeatImpostor = "push-beat-token-0123456789abcdef0124"
)

// pushNow is the server clock every unit test pins, so a recorded at is
// observable without reading time.Now.
var pushNow = time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)

// pushYAML is one configuration with the four monitors these tests need: a
// named-extract push monitor, a no-extract one, a wildcard one, a disabled one
// and an HTTP monitor for the non-push case.
func pushYAML(beatToken string) string {
	return `
risu:
  name: push-api-test

defaults:
  interval: 30s
  timeout: 1s

monitors:
  - id: beat
    type: push
    max_age: 5m
    push:
      token: ` + beatToken + `
      extract: [msg]
  - id: plain
    type: push
    max_age: 5m
    push:
      token: ` + pushPlainToken + `
  - id: wild
    type: push
    max_age: 5m
    push:
      token: ` + pushWildToken + `
      extract: ["*"]
  - id: off
    type: push
    enabled: false
    max_age: 5m
    push:
      token: ` + pushOffToken + `
  - id: web
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
`
}

// pushConfig loads the fixture from a temporary file so the resolved monitor
// carries exactly the token, extract list, interval and max_age a deployment
// would have.
func pushConfig(t *testing.T, beatToken string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(path, []byte(pushYAML(beatToken)), 0o600); err != nil {
		t.Fatalf("write fixture configuration: %v", err)
	}
	cfg, diags := config.Load(path, config.Options{})
	for _, d := range diags.Errors {
		t.Errorf("fixture configuration error: %s: %s", d.Path, d.Message)
	}
	if cfg == nil {
		t.Fatalf("fixture configuration did not load: %+v", diags)
	}
	return cfg
}

// pushCall is one RecordPush argument set.
type pushCall struct {
	monitorID string
	ok        bool
	metadata  map[string]any
	at        time.Time
}

// pushFake is a PushRecorder that records what the handler handed it. accepted
// defaults to true; a test can make it refuse the way the engine does after a
// reload.
type pushFake struct {
	mu       sync.Mutex
	calls    []pushCall
	accepted bool
	err      error
}

func newPushFake() *pushFake { return &pushFake{accepted: true} }

func (p *pushFake) RecordPush(_ context.Context, monitorID string, ok bool, metadata map[string]any, at time.Time) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, pushCall{monitorID: monitorID, ok: ok, metadata: metadata, at: at})
	return p.accepted, p.err
}

func (p *pushFake) recorded() []pushCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]pushCall(nil), p.calls...)
}

// lastCall fails the test when nothing was recorded and returns the final call.
func (p *pushFake) lastCall(t *testing.T) pushCall {
	t.Helper()
	calls := p.recorded()
	if len(calls) == 0 {
		t.Fatalf("RecordPush was never called")
	}
	return calls[len(calls)-1]
}

// pushServer builds a server whose only moving part is the recorder. The
// Provider is an empty fake: no test here reads /api/v1/state through it except
// the payload test, which supplies its own.
func pushServer(t *testing.T, rec PushRecorder, cfg *config.Config) *Server {
	t.Helper()
	srv := New(Deps{
		Provider:      &fakeProvider{},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Push:          rec,
		Config:        cfg,
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return pushNow }
	return srv
}

// pushDo sends one request through the complete Handler surface.
func pushDo(t *testing.T, srv *Server, method, path string, headers map[string]string, body string) (int, []byte, http.Header) {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, ts.URL+path, reader)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, path, err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	if body != "" && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp.StatusCode, raw, resp.Header
}

// pushAuthHeader is the common header map for a bearer token.
func pushAuthHeader(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

// pushNoStore asserts the response cannot be cached. A cached OK would let an
// intermediary absorb later heartbeats and silently drop them.
func pushNoStore(t *testing.T, header http.Header) {
	t.Helper()
	if got := header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

// TestPushRouteIsOutsidePrincipalAuthentication covers the §10.1 boundary: the
// route is served by the outer mux, so an anonymous caller with only the
// monitor's push token reaches it without authz.RequireAuthentication.
//
// The authenticator is a real resolver with one credential that rejects an
// empty or unknown bearer, not authz.AllowAll: with AllowAll this test would
// still pass if the route moved behind principal authentication, which is
// exactly the boundary it claims to prove. The neighbour requests therefore
// carry that principal token, so their 404 comes from the router rather than
// from a 401.
func TestPushRouteIsOutsidePrincipalAuthentication(t *testing.T) {
	res := pv6Resolver([]authz.Credential{
		{Name: "reader", Role: authz.RoleAdmin, Secret: "reader-token"},
	}, nil, nil)
	rec := newPushFake()
	srv := New(Deps{
		Provider:      &fakeProvider{},
		Authorizer:    res,
		Authenticator: res,
		Access:        res,
		Push:          rec,
		Config:        pushConfig(t, pushBeatToken),
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return pushNow }

	status, body, header := pushDo(t, srv, http.MethodGet, "/api/v1/push/beat?auth="+pushBeatToken, nil, "")
	if status != http.StatusOK {
		t.Fatalf("anonymous token ingest = %d, want 200; body=%q", status, body)
	}
	if string(body) != "OK" {
		t.Errorf("ingest body = %q, want %q", body, "OK")
	}
	pushNoStore(t, header)
	if got := rec.lastCall(t); got.monitorID != "beat" || !got.ok {
		t.Errorf("recorded = %+v, want the beat monitor up", got)
	}
	if got := rec.lastCall(t).at; !got.Equal(pushNow) {
		t.Errorf("recorded at = %s, want the server clock %s", got, pushNow)
	}

	// Capability check, not the auth boundary: a valid *principal* token is not
	// accepted by the push route, which authenticates the monitor's capability
	// and not a Principal, so this is 401. The anonymous-token case above is the
	// actual boundary proof.
	status, _, header = pushDo(t, srv, http.MethodGet, "/api/v1/push/beat", pushAuthHeader("reader-token"), "")
	if status != http.StatusUnauthorized {
		t.Errorf("principal token on the push route = %d, want 401", status)
	}
	pushNoStore(t, header)

	// The token does not authenticate an id that is not a push monitor: the
	// route is not a wildcard past the lookup.
	status, _, header = pushDo(t, srv, http.MethodGet, "/api/v1/push/nope?auth="+pushBeatToken, nil, "")
	if status != http.StatusNotFound {
		t.Errorf("unknown id = %d, want 404", status)
	}
	pushNoStore(t, header)

	// A neighbour nobody declared falls through to the /api/v1/ prefix, which
	// still ends in the router's 404; it must not be swallowed by the push
	// pattern. The principal token authenticates the prefix route so its 404 is
	// the router's, not a 401.
	for _, path := range []string{"/api/v1/push", "/api/v1/push/beat/extra", "/api/v1/pushx/beat"} {
		status, body, _ = pushDo(t, srv, http.MethodGet, path, pushAuthHeader("reader-token"), "")
		if status != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404; body=%q", path, status, body)
		}
	}
	if n := len(rec.recorded()); n != 1 {
		t.Errorf("RecordPush calls = %d, want 1: no refused request may record", n)
	}
}

// TestPushAuthPrecedence covers §10.1: Authorization: Bearer wins, then the
// POST body auth field, then the query parameter. A present-but-unusable source
// does not fall back, exactly as authz.requestToken treats a principal's
// header.
func TestPushAuthPrecedence(t *testing.T) {
	cases := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		body    string
		status  int
	}{
		{
			name:    "bearer wins over body and query",
			method:  http.MethodPost,
			path:    "/api/v1/push/beat?auth=" + pushPlainToken,
			headers: pushAuthHeader(pushBeatToken),
			body:    `{"auth":"` + pushPlainToken + `"}`,
			status:  http.StatusOK,
		},
		{
			name:    "wrong bearer does not fall back to a valid query token",
			method:  http.MethodGet,
			path:    "/api/v1/push/beat?auth=" + pushBeatToken,
			headers: pushAuthHeader(pushPlainToken),
			status:  http.StatusUnauthorized,
		},
		{
			name:    "non-bearer header does not fall back",
			method:  http.MethodGet,
			path:    "/api/v1/push/beat?auth=" + pushBeatToken,
			headers: map[string]string{"Authorization": "Basic dXNlcjpwYXNz"},
			status:  http.StatusUnauthorized,
		},
		{
			name:   "body wins over query",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushPlainToken,
			body:   `{"auth":"` + pushBeatToken + `"}`,
			status: http.StatusOK,
		},
		{
			name:   "wrong body token does not fall back to a valid query token",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `{"auth":"` + pushPlainToken + `"}`,
			status: http.StatusUnauthorized,
		},
		{
			name:   "query alone works",
			method: http.MethodGet,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			status: http.StatusOK,
		},
		{
			name:   "missing token",
			method: http.MethodGet,
			path:   "/api/v1/push/beat",
			status: http.StatusUnauthorized,
		},
		{
			name:   "wrong token",
			method: http.MethodGet,
			path:   "/api/v1/push/beat?auth=" + pushPlainToken,
			status: http.StatusUnauthorized,
		},
		{
			name:   "wrong token of the correct length",
			method: http.MethodGet,
			path:   "/api/v1/push/beat?auth=" + pushBeatImpostor,
			status: http.StatusUnauthorized,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newPushFake()
			srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
			status, body, header := pushDo(t, srv, tc.method, tc.path, tc.headers, tc.body)
			if status != tc.status {
				t.Fatalf("status = %d, want %d; body=%q", status, tc.status, body)
			}
			pushNoStore(t, header)
			if tc.status != http.StatusOK && len(rec.recorded()) != 0 {
				t.Errorf("RecordPush calls = %d, want 0 for a refused report", len(rec.recorded()))
			}
			if strings.Contains(string(body), pushBeatToken) || strings.Contains(string(body), pushPlainToken) ||
				strings.Contains(string(body), pushBeatImpostor) {
				t.Errorf("response echoes a token: %q", body)
			}
		})
	}
}

// TestPushTokenRotationIsReloadSafe covers the config-reload contract: the
// token is read through currentConfig per request, so the next heartbeat sees a
// rotated secret and the old one stops working without reconstructing the
// server.
func TestPushTokenRotationIsReloadSafe(t *testing.T) {
	const rotated = "push-beat-token-rotated-0123456789abcd"
	rec := newPushFake()
	srv := pushServer(t, rec, pushConfig(t, pushBeatToken))

	status, _, _ := pushDo(t, srv, http.MethodGet, "/api/v1/push/beat?auth="+pushBeatToken, nil, "")
	if status != http.StatusOK {
		t.Fatalf("old token before reload = %d, want 200", status)
	}

	srv.SetConfig(pushConfig(t, rotated))

	status, _, _ = pushDo(t, srv, http.MethodGet, "/api/v1/push/beat?auth="+pushBeatToken, nil, "")
	if status != http.StatusUnauthorized {
		t.Errorf("old token after reload = %d, want 401", status)
	}
	status, _, _ = pushDo(t, srv, http.MethodGet, "/api/v1/push/beat?auth="+rotated, nil, "")
	if status != http.StatusOK {
		t.Errorf("new token after reload = %d, want 200", status)
	}
	if n := len(rec.recorded()); n != 2 {
		t.Errorf("RecordPush calls = %d, want 2 (one before, one after the rotation)", n)
	}
}

// TestPushStatePrecedence covers §5.2: body state, then X-Risu-State, then the
// query parameter, then up; case-insensitive; up/down only.
func TestPushStatePrecedence(t *testing.T) {
	cases := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
		body    string
		status  int
		ok      bool
	}{
		{
			name:   "default is up",
			method: http.MethodGet,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			status: http.StatusOK,
			ok:     true,
		},
		{
			name:   "query down",
			method: http.MethodGet,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken + "&state=down",
			status: http.StatusOK,
			ok:     false,
		},
		{
			name:   "query DOWN is case-insensitive",
			method: http.MethodGet,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken + "&state=DOWN",
			status: http.StatusOK,
			ok:     false,
		},
		{
			name:   "query Down is case-insensitive",
			method: http.MethodGet,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken + "&state=Down",
			status: http.StatusOK,
			ok:     false,
		},
		{
			name:    "header beats query",
			method:  http.MethodGet,
			path:    "/api/v1/push/beat?auth=" + pushBeatToken + "&state=up",
			headers: map[string]string{"X-Risu-State": "down"},
			status:  http.StatusOK,
			ok:      false,
		},
		{
			name:    "body beats header and query",
			method:  http.MethodPost,
			path:    "/api/v1/push/beat?auth=" + pushBeatToken + "&state=up",
			headers: map[string]string{"X-Risu-State": "up"},
			body:    `{"state":"down"}`,
			status:  http.StatusOK,
			ok:      false,
		},
		{
			name:   "bogus query state",
			method: http.MethodGet,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken + "&state=bogus",
			status: http.StatusBadRequest,
		},
		{
			name:   "empty query state is present and invalid",
			method: http.MethodGet,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken + "&state=",
			status: http.StatusBadRequest,
		},
		{
			name:    "bogus header state",
			method:  http.MethodGet,
			path:    "/api/v1/push/beat?auth=" + pushBeatToken,
			headers: map[string]string{"X-Risu-State": "bogus"},
			status:  http.StatusBadRequest,
		},
		{
			name:    "empty header state is present and invalid",
			method:  http.MethodGet,
			path:    "/api/v1/push/beat?auth=" + pushBeatToken,
			headers: map[string]string{"X-Risu-State": ""},
			status:  http.StatusBadRequest,
		},
		{
			name:   "bogus body state",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `{"state":"bogus"}`,
			status: http.StatusBadRequest,
		},
		{
			name:   "empty body state is present and invalid",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `{"state":""}`,
			status: http.StatusBadRequest,
		},
		{
			name:   "null body state is absent",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `{"state":null}`,
			status: http.StatusOK,
			ok:     true,
		},
		{
			name:   "non-string body state (number)",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `{"state":1}`,
			status: http.StatusBadRequest,
		},
		{
			name:   "non-string body state (bool)",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `{"state":true}`,
			status: http.StatusBadRequest,
		},
		{
			name:   "non-string body state (object)",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `{"state":{}}`,
			status: http.StatusBadRequest,
		},
		{
			name:   "non-string body state (array)",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `{"state":[]}`,
			status: http.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newPushFake()
			srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
			status, body, _ := pushDo(t, srv, tc.method, tc.path, tc.headers, tc.body)
			if status != tc.status {
				t.Fatalf("status = %d, want %d; body=%q", status, tc.status, body)
			}
			if tc.status != http.StatusOK {
				if n := len(rec.recorded()); n != 0 {
					t.Errorf("RecordPush calls = %d, want 0 for a refused report", n)
				}
				return
			}
			if got := rec.lastCall(t); got.ok != tc.ok {
				t.Errorf("recorded ok = %v, want %v", got.ok, tc.ok)
			}
		})
	}
}

// TestPushExtras covers §5.2's extract filter: absent or empty records
// nothing, a named list records only those keys, and * records the union of
// query and body extras minus auth and state.
func TestPushExtras(t *testing.T) {
	t.Run("named extract records only the named key", func(t *testing.T) {
		rec := newPushFake()
		srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
		status, body, _ := pushDo(t, srv, http.MethodPost, "/api/v1/push/beat?auth="+pushBeatToken,
			nil, `{"msg":"ok","other":"secret"}`)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", status, body)
		}
		got := rec.lastCall(t).metadata
		if want := map[string]any{"msg": "ok"}; !reflect.DeepEqual(got, want) {
			t.Errorf("metadata = %#v, want %#v", got, want)
		}
	})

	t.Run("non-listed query keys are dropped silently", func(t *testing.T) {
		rec := newPushFake()
		srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
		status, _, _ := pushDo(t, srv, http.MethodGet,
			"/api/v1/push/beat?auth="+pushBeatToken+"&other=secret", nil, "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		if got := rec.lastCall(t).metadata; got != nil {
			t.Errorf("metadata = %#v, want nil: nothing listed is recorded", got)
		}
	})

	t.Run("absent extract records nothing", func(t *testing.T) {
		rec := newPushFake()
		srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
		status, _, _ := pushDo(t, srv, http.MethodPost,
			"/api/v1/push/plain?auth="+pushPlainToken+"&q=1", nil, `{"msg":"ok"}`)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		if got := rec.lastCall(t).metadata; got != nil {
			t.Errorf("metadata = %#v, want nil for an absent extract list", got)
		}
	})

	t.Run("wildcard records the union with body values winning", func(t *testing.T) {
		rec := newPushFake()
		srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
		status, _, _ := pushDo(t, srv, http.MethodPost,
			"/api/v1/push/wild?auth="+pushWildToken+"&a=query&first=1&first=2&state=up",
			nil, `{"a":"body","n":7,"on":true}`)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		got := rec.lastCall(t).metadata
		want := map[string]any{
			"a":     "body",
			"first": "1",
			"n":     json.Number("7"),
			"on":    true,
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("metadata = %#v, want %#v", got, want)
		}
		for _, forbidden := range []string{"auth", "state"} {
			if _, present := got[forbidden]; present {
				t.Errorf("metadata records the transport field %q: %#v", forbidden, got)
			}
		}
	})

	t.Run("key cap keeps the first 32 in sorted order", func(t *testing.T) {
		rec := newPushFake()
		srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
		var path strings.Builder
		path.WriteString("/api/v1/push/wild?auth=" + pushWildToken)
		for i := 0; i < 33; i++ {
			fmt.Fprintf(&path, "&k%02d=v", i)
		}
		status, body, _ := pushDo(t, srv, http.MethodGet, path.String(), nil, "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", status, body)
		}
		got := rec.lastCall(t).metadata
		if len(got) != maxPushExtrasKeys {
			t.Fatalf("metadata keys = %d, want %d", len(got), maxPushExtrasKeys)
		}
		keys := make([]string, 0, len(got))
		for key := range got {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		if keys[0] != "k00" || keys[len(keys)-1] != "k31" {
			t.Errorf("recorded key range = %s..%s, want k00..k31", keys[0], keys[len(keys)-1])
		}
		if _, present := got["k32"]; present {
			t.Errorf("the 33rd sorted key was recorded: %v", keys)
		}
	})

	t.Run("value cap drops the oversize value whole", func(t *testing.T) {
		rec := newPushFake()
		srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
		edge := strings.Repeat("y", maxPushExtrasValue-2) // JSON encoding is exactly 1 KiB
		big := strings.Repeat("x", maxPushExtrasValue-1)  // JSON encoding is 1 KiB + 1 byte
		path := "/api/v1/push/wild?auth=" + pushWildToken + "&big=" + big + "&edge=" + edge
		status, _, _ := pushDo(t, srv, http.MethodGet, path, nil, "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200", status)
		}
		got := rec.lastCall(t).metadata
		if _, present := got["big"]; present {
			t.Errorf("an oversize value was recorded: %d keys", len(got))
		}
		if value, present := got["edge"]; !present || value != edge {
			t.Errorf("the boundary-sized value was not recorded")
		}
	})
}

// TestPushBodyHandling covers §10.1's body rules: empty is fine only for POST,
// invalid JSON and non-object JSON are 400, the 8 KiB bound is enforced, and a
// GET body is never read.
func TestPushBodyHandling(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		body   string
		status int
	}{
		{
			name:   "empty POST body",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			status: http.StatusOK,
		},
		{
			name:   "invalid JSON",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `{"msg":`,
			status: http.StatusBadRequest,
		},
		{
			name:   "array is not an object",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `[1,2]`,
			status: http.StatusBadRequest,
		},
		{
			name:   "null is not an object",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `null`,
			status: http.StatusBadRequest,
		},
		{
			name:   "trailing document",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `{"msg":"ok"}{"msg":"ok"}`,
			status: http.StatusBadRequest,
		},
		{
			name:   "body over 8 KiB",
			method: http.MethodPost,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `{"msg":"` + strings.Repeat("x", maxPushBody+1) + `"}`,
			status: http.StatusBadRequest,
		},
		{
			name:   "GET body is never read",
			method: http.MethodGet,
			path:   "/api/v1/push/beat?auth=" + pushBeatToken,
			body:   `not json at all`,
			status: http.StatusOK,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newPushFake()
			srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
			status, body, _ := pushDo(t, srv, tc.method, tc.path, nil, tc.body)
			if status != tc.status {
				t.Fatalf("status = %d, want %d; body=%q", status, tc.status, body)
			}
			if tc.status != http.StatusOK && len(rec.recorded()) != 0 {
				t.Errorf("RecordPush calls = %d, want 0 for a refused body", len(rec.recorded()))
			}
		})
	}

	// A request that reaches the handler with no body at all must not panic:
	// MaxBytesReader dereferences its argument, so a nil body is replaced with
	// http.NoBody before it is wrapped. The handler is called directly because
	// the HTTP server always supplies a non-nil body.
	t.Run("nil body does not panic", func(t *testing.T) {
		rec := newPushFake()
		srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/push/beat?auth="+pushBeatToken, nil)
		req.Body = nil
		req.SetPathValue("id", "beat")
		recorder := httptest.NewRecorder()
		srv.handlePush(recorder, req)
		if recorder.Code != http.StatusOK {
			t.Fatalf("nil body = %d, want 200; body=%q", recorder.Code, recorder.Body.String())
		}
		pushNoStore(t, recorder.Header())
		if got := rec.lastCall(t); got.monitorID != "beat" || !got.ok {
			t.Errorf("recorded = %+v, want a bare up heartbeat", got)
		}
	})
}

// TestPushMonitorEligibility covers §5.2/§5.4.5: only an enabled push monitor
// accepts a heartbeat, and every other id is the same 404 before token work. An
// unset recorder is the deployment fault, answered 503.
func TestPushMonitorEligibility(t *testing.T) {
	cases := []struct {
		name string
		id   string
		tok  string
	}{
		{name: "unknown id", id: "nope", tok: pushBeatToken},
		{name: "disabled monitor", id: "off", tok: pushOffToken},
		{name: "non-push monitor", id: "web", tok: pushBeatToken},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newPushFake()
			srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
			status, body, _ := pushDo(t, srv, http.MethodGet, "/api/v1/push/"+tc.id+"?auth="+tc.tok, nil, "")
			if status != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body=%q", status, body)
			}
			if n := len(rec.recorded()); n != 0 {
				t.Errorf("RecordPush calls = %d, want 0", n)
			}
		})
	}

	t.Run("missing recorder", func(t *testing.T) {
		srv := pushServer(t, nil, pushConfig(t, pushBeatToken))
		status, body, _ := pushDo(t, srv, http.MethodGet, "/api/v1/push/beat?auth="+pushBeatToken, nil, "")
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body=%q", status, body)
		}
	})

	// A report the engine dropped because a reload replaced the monitor between
	// the lookup and the record is the same 404 as a lookup miss.
	t.Run("reload race is 404", func(t *testing.T) {
		rec := newPushFake()
		rec.accepted = false
		srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
		status, body, _ := pushDo(t, srv, http.MethodGet, "/api/v1/push/beat?auth="+pushBeatToken, nil, "")
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404; body=%q", status, body)
		}
	})

	// A failed write must not be acknowledged: 200 would tell the sender to stop
	// retrying, and a dead-man's switch would then go DOWN over a heartbeat that
	// was never recorded. The internal cause stays in the log, not the body.
	t.Run("recorder failure is 503", func(t *testing.T) {
		rec := newPushFake()
		rec.err = errors.New("store unavailable")
		srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
		status, body, _ := pushDo(t, srv, http.MethodGet, "/api/v1/push/beat?auth="+pushBeatToken, nil, "")
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body=%q", status, body)
		}
		if strings.Contains(string(body), "store unavailable") {
			t.Errorf("body = %q leaks the internal cause (§13)", body)
		}
	})

	// A heartbeat above the admission cap is 429, not 503: the sender should
	// back off, and the report is not an observation (§10.1). Retry-After gives
	// the sender one second; the body is fixed and carries no internal detail.
	t.Run("rate limited is 429", func(t *testing.T) {
		rec := newPushFake()
		rec.err = engine.ErrPushRateLimited
		srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
		status, body, header := pushDo(t, srv, http.MethodGet, "/api/v1/push/beat?auth="+pushBeatToken, nil, "")
		if status != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429; body=%q", status, body)
		}
		if got := header.Get("Retry-After"); got != "1" {
			t.Errorf("Retry-After = %q, want %q", got, "1")
		}
		if got := string(body); got != "rate limited" {
			t.Errorf("body = %q, want %q", got, "rate limited")
		}
		pushNoStore(t, header)
	})
}

// TestPushDotIDsNeverReachAMonitor covers the ServeMux canonicalisation hole:
// "." and ".." match the push-id character class but cannot be a single route
// segment. Configuration now refuses them, so no monitor can own one; a raw dot
// segment is redirected by ServeMux before routing, and the escaped spelling
// that does reach the handler is the same 404 as any unknown id.
func TestPushDotIDsNeverReachAMonitor(t *testing.T) {
	rec := newPushFake()
	srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	for _, path := range []string{
		"/api/v1/push/.?auth=" + pushBeatToken,
		"/api/v1/push/..?auth=" + pushBeatToken,
		"/api/v1/push/%2e?auth=" + pushBeatToken,
		"/api/v1/push/%2e%2e?auth=" + pushBeatToken,
	} {
		req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatalf("build %s: %v", path, err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()

		if resp.StatusCode == http.StatusOK {
			t.Errorf("GET %s = 200, want no dot id to be accepted as a monitor", path)
		}
		if strings.Contains(path, "%2e") && resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404: the decoded segment is an unknown id", path, resp.StatusCode)
		}
	}
	if n := len(rec.recorded()); n != 0 {
		t.Errorf("RecordPush calls = %d, want 0: a dot segment is not a heartbeat", n)
	}
}

// TestPushMethodNotAllowed covers §10.1's method list: ServeMux refuses every
// method other than GET and POST without reaching the handler.
func TestPushMethodNotAllowed(t *testing.T) {
	rec := newPushFake()
	srv := pushServer(t, rec, pushConfig(t, pushBeatToken))
	for _, method := range []string{http.MethodPut, http.MethodDelete, http.MethodPatch} {
		status, body, header := pushDo(t, srv, method, "/api/v1/push/beat?auth="+pushBeatToken, nil, "")
		if status != http.StatusMethodNotAllowed {
			t.Errorf("%s = %d, want 405; body=%q", method, status, body)
		}
		if allow := header.Get("Allow"); !strings.Contains(allow, http.MethodGet) || !strings.Contains(allow, http.MethodPost) {
			t.Errorf("%s Allow = %q, want GET and POST", method, allow)
		}
		// The header is set before the method guard, so even ServeMux's 405
		// carries it.
		pushNoStore(t, header)
	}
	if n := len(rec.recorded()); n != 0 {
		t.Errorf("RecordPush calls = %d, want 0 for refused methods", n)
	}
}

// TestPushPayloadFields covers the §10.2 additions: the private snapshot gains
// type / interval_ms / max_age_ms, while the status-only and public projections
// keep their exact key sets and therefore never carry them (or a token).
func TestPushPayloadFields(t *testing.T) {
	snap := engine.Snapshot{
		GeneratedAt: pushNow,
		Monitors: []engine.MonitorView{{
			ID:       "beat",
			Name:     "beat",
			State:    model.StateUp,
			Enabled:  true,
			Type:     config.MonitorTypePush,
			Interval: 30 * time.Second,
			MaxAge:   5 * time.Minute,
		}},
	}
	srv := New(Deps{
		Provider:      &fakeProvider{snap: snap},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Push:          newPushFake(),
		Config:        pushConfig(t, pushBeatToken),
		PublicStatus:  true,
		Log:           discardLogger(),
	})

	status, raw, _ := pushDo(t, srv, http.MethodGet, "/api/v1/state", pushAuthHeader("reader"), "")
	if status != http.StatusOK {
		t.Fatalf("/api/v1/state = %d; body=%s", status, raw)
	}
	var doc struct {
		Monitors []map[string]json.RawMessage `json:"monitors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode state: %v; raw=%s", err, raw)
	}
	if len(doc.Monitors) != 1 {
		t.Fatalf("monitors = %d, want 1", len(doc.Monitors))
	}
	row := doc.Monitors[0]
	for key, want := range map[string]string{
		"type":        `"push"`,
		"interval_ms": `30000`,
		"max_age_ms":  `300000`,
	} {
		if got := string(row[key]); got != want {
			t.Errorf("%s = %s, want %s", key, got, want)
		}
	}

	// Public status is the anonymous projection: its monitor row is exactly
	// id/name/state and none of the new fields may appear anywhere.
	status, raw, _ = pushDo(t, srv, http.MethodGet, "/api/v1/status", nil, "")
	if status != http.StatusOK {
		t.Fatalf("/api/v1/status = %d; body=%s", status, raw)
	}
	for _, forbidden := range []string{"interval_ms", "max_age_ms", `"type"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("public status contains %q: %s", forbidden, raw)
		}
	}
	if strings.Contains(string(raw), pushBeatToken) {
		t.Errorf("public status echoes the push token: %s", raw)
	}
}

// TestPushEndToEndThroughEngine covers the whole ingest path: a real engine
// records the heartbeat, transitions the monitor, and /api/v1/state serves the
// resulting UP/DOWN. It is the only test here that does not fake the recorder.
func TestPushEndToEndThroughEngine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(path, []byte(pushYAML(pushBeatToken)), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	cfg, diags := config.Load(path, config.Options{})
	for _, d := range diags.Errors {
		t.Errorf("fixture configuration error: %s: %s", d.Path, d.Message)
	}
	if cfg == nil {
		t.Fatalf("fixture configuration did not load: %+v", diags)
	}

	clk := clock.NewFake(pushNow)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	eng, err := engine.New(cfg, db, bus.New(), clk, discardLogger())
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	srv := New(Deps{
		Provider:      eng,
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Push:          eng,
		Config:        cfg,
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return clk.Now() }

	state := func(t *testing.T) string {
		t.Helper()
		status, raw, _ := pushDo(t, srv, http.MethodGet, "/api/v1/state", pushAuthHeader("reader"), "")
		if status != http.StatusOK {
			t.Fatalf("/api/v1/state = %d; body=%s", status, raw)
		}
		var doc struct {
			Monitors []struct {
				ID    string `json:"id"`
				State string `json:"state"`
			} `json:"monitors"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode state: %v; raw=%s", err, raw)
		}
		for _, m := range doc.Monitors {
			if m.ID == "beat" {
				return m.State
			}
		}
		t.Fatalf("monitor beat missing from the snapshot: %s", raw)
		return ""
	}

	status, body, _ := pushDo(t, srv, http.MethodPost, "/api/v1/push/beat?auth="+pushBeatToken, nil,
		`{"state":"down","msg":"disk full"}`)
	if status != http.StatusOK {
		t.Fatalf("down heartbeat = %d, want 200; body=%q", status, body)
	}
	if got := state(t); got != string(model.StateDown) {
		t.Errorf("state after a down heartbeat = %s, want DOWN", got)
	}

	// The report's metadata reached the observation; the diagnostic is the
	// recorded extract, not a synthesized error text.
	var metadata string
	if err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT metadata FROM results WHERE monitor_id = 'beat' ORDER BY id DESC LIMIT 1`).Scan(&metadata); err != nil {
		t.Fatalf("query the recorded metadata: %v", err)
	}
	if metadata != `{"msg":"disk full"}` {
		t.Errorf("recorded metadata = %q, want the extracted msg", metadata)
	}

	status, body, _ = pushDo(t, srv, http.MethodGet, "/api/v1/push/beat?auth="+pushBeatToken+"&state=up", nil, "")
	if status != http.StatusOK {
		t.Fatalf("up heartbeat = %d, want 200; body=%q", status, body)
	}
	if got := state(t); got != string(model.StateUp) {
		t.Errorf("state after an up heartbeat = %s, want UP", got)
	}
	if strings.Contains(string(body), pushBeatToken) {
		t.Errorf("ingest response echoes the push token: %q", body)
	}

	// Both heartbeats are ordinary observations: they reach the apply funnel
	// like a probe result, so their transitions carry cause=check — never
	// staleness or deadline, which belong to the pass that fires without a
	// report (§5.4.4).
	rows, err := db.ReadDB().QueryContext(context.Background(),
		`SELECT to_state, cause FROM transitions
		  WHERE resource_kind = ? AND resource_id = 'beat'
		  ORDER BY id`, string(model.KindMonitor))
	if err != nil {
		t.Fatalf("query transitions: %v", err)
	}
	defer rows.Close()
	type transition struct{ to, cause string }
	var got []transition
	for rows.Next() {
		var tr transition
		if err := rows.Scan(&tr.to, &tr.cause); err != nil {
			t.Fatalf("scan transition: %v", err)
		}
		got = append(got, tr)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate transitions: %v", err)
	}
	want := []transition{
		{to: string(model.StateDown), cause: string(model.CauseCheck)},
		{to: string(model.StateUp), cause: string(model.CauseCheck)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("transitions = %+v, want %+v (both heartbeats carry cause check)", got, want)
	}
}
