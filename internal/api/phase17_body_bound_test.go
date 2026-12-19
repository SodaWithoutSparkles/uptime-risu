package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// deadlineSwappingHandler runs the wrapped handler with a recorder that carries
// the optional interfaces http.NewResponseController looks for. It is what makes
// the bound observable: a recorder handed to httptest.NewServer cannot see
// SetReadDeadline from inside the server, and a real server's writer cannot be
// inspected. The wrapper is otherwise transparent — the real Handler is used
// unchanged and only the connection writer is replaced.
type deadlineSwappingHandler struct {
	next http.Handler
	rec  *deadlineResponseRecorder
}

func (h deadlineSwappingHandler) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	h.next.ServeHTTP(h.rec, r)
}

// TestPublicHistoryBodyBoundBeforeRouting covers the body-cleanup bound on the
// requests that never reach handlePublicHistory: OPTIONS is answered by withCORS
// and an unauthenticated POST by the auth middleware. Without a bound applied
// before routing, both would leave a declared body to the server's HTTP/1
// cleanup with only ReadHeaderTimeout set on the daemon, pinning the connection
// and its goroutine (§4.4, D9.3).
//
// Every case goes through the real Handler(). A body-bearing request that
// resolves to the history path — before or after path normalization, percent
// decoding or a trailing slash — whatever the method or the public switch, must
// carry Connection: close and a non-zero read deadline that is never cleared; a
// bodyless request, a body-bearing request on any other path, and an encoded
// slash (a decoded segment separator, so not one id) must not.
func TestPublicHistoryBodyBoundBeforeRouting(t *testing.T) {
	path := "/api/v1/status/api/history?" + publicHistoryQuery

	withBody := func(method, target string, chunked bool) *http.Request {
		req := httptest.NewRequest(method, target, strings.NewReader(`{"probe":1}`))
		if chunked {
			req.ContentLength = -1
			req.TransferEncoding = []string{"chunked"}
		}
		return req
	}
	bodyless := func(method, target string) *http.Request {
		return httptest.NewRequest(method, target, nil)
	}

	cases := []struct {
		name       string
		public     bool
		request    func() *http.Request
		wantStatus int
		wantBound  bool
	}{
		{
			name: "OPTIONS with a declared body", public: true,
			request:    func() *http.Request { return withBody(http.MethodOptions, path, false) },
			wantStatus: http.StatusNoContent, wantBound: true,
		},
		{
			name: "OPTIONS with a chunked body", public: true,
			request:    func() *http.Request { return withBody(http.MethodOptions, path, true) },
			wantStatus: http.StatusNoContent, wantBound: true,
		},
		{
			name: "unauthenticated POST with a body", public: true,
			request:    func() *http.Request { return withBody(http.MethodPost, path, false) },
			wantStatus: http.StatusUnauthorized, wantBound: true,
		},
		{
			name: "GET with a body, public enabled", public: true,
			request:    func() *http.Request { return withBody(http.MethodGet, path, false) },
			wantStatus: http.StatusBadRequest, wantBound: true,
		},
		{
			name: "GET with a chunked body, public enabled", public: true,
			request:    func() *http.Request { return withBody(http.MethodGet, path, true) },
			wantStatus: http.StatusBadRequest, wantBound: true,
		},
		{
			name: "GET with a body, public disabled", public: false,
			request:    func() *http.Request { return withBody(http.MethodGet, path, false) },
			wantStatus: http.StatusNotFound, wantBound: true,
		},
		{
			// A trailing slash is not the anonymous route: Go 1.22's ServeMux
			// does not redirect it, so it falls to the authenticated /api/v1/
			// prefix. The body must still be bounded on that answer.
			name: "GET with a body and a trailing slash", public: true,
			request: func() *http.Request {
				return withBody(http.MethodGet, "/api/v1/status/api/history/", false)
			},
			wantStatus: http.StatusUnauthorized, wantBound: true,
		},
		{
			name: "OPTIONS with a body and a trailing slash", public: true,
			request: func() *http.Request {
				return withBody(http.MethodOptions, "/api/v1/status/api/history/", false)
			},
			wantStatus: http.StatusNoContent, wantBound: true,
		},
		{
			name: "GET without a body and a trailing slash", public: true,
			request: func() *http.Request {
				return bodyless(http.MethodGet, "/api/v1/status/api/history/")
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "GET without a body", public: true,
			request:    func() *http.Request { return bodyless(http.MethodGet, path) },
			wantStatus: http.StatusOK,
		},
		{
			// ServeMux matches decoded segments, so a percent-encoded route
			// literal reaches the handler; the bound must follow it.
			name: "GET with a body and a percent-encoded route literal", public: true,
			request: func() *http.Request {
				return withBody(http.MethodGet, "/api/v1/status/x/%68istory", false)
			},
			wantStatus: http.StatusBadRequest, wantBound: true,
		},
		{
			name: "OPTIONS with a body and a percent-encoded route literal", public: true,
			request: func() *http.Request {
				return withBody(http.MethodOptions, "/api/v1/status/x/%68istory", false)
			},
			wantStatus: http.StatusNoContent, wantBound: true,
		},
		{
			name: "GET with a body and a dot segment", public: true,
			request: func() *http.Request {
				return withBody(http.MethodGet, "/api/v1/status/x/../x/history", false)
			},
			wantStatus: http.StatusTemporaryRedirect, wantBound: true,
		},
		{
			name: "GET with a body and duplicate slashes", public: true,
			request: func() *http.Request {
				return withBody(http.MethodGet, "/api/v1/status//x//history", false)
			},
			wantStatus: http.StatusTemporaryRedirect, wantBound: true,
		},
		{
			// A decoded %2F is a segment separator, so x%2Fy is not one id
			// segment and the routing bound deliberately does not match it. It
			// gets its own case below because ServeMux still routes the request
			// to the public handler (id "x/y"), whose own guard bounds the body.
			name: "GET without a body and a percent-encoded route literal", public: true,
			request: func() *http.Request {
				return bodyless(http.MethodGet, "/api/v1/status/x/%68istory")
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name: "GET with a body on a public sibling path", public: true,
			request:    func() *http.Request { return withBody(http.MethodGet, "/api/v1/status/api", false) },
			wantStatus: http.StatusOK,
		},
		{
			name: "GET with a body on an authenticated path", public: true,
			request:    func() *http.Request { return withBody(http.MethodGet, "/api/v1/state", false) },
			wantStatus: http.StatusUnauthorized,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := publicServer(t, tc.public, publicHistoryFixture(), nil)
			rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
			req := tc.request()
			deadlineSwappingHandler{next: srv.Handler(), rec: rec}.ServeHTTP(nil, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if req.Method == http.MethodOptions {
				// The 204 is CORS's, not the mux's: the preflight adds Vary.
				if got := rec.Header().Get("Vary"); !strings.Contains(got, "Origin") {
					t.Errorf("OPTIONS Vary = %q, want the CORS Vary: Origin", got)
				}
			}

			deadlines := rec.recordedRead()
			connection := rec.Header().Get("Connection")
			if tc.wantBound {
				if connection != "close" {
					t.Errorf("Connection = %q, want close", connection)
				}
				if len(deadlines) == 0 {
					t.Fatal("no read deadline recorded, want the body cleanup bounded")
				}
				for i, deadline := range deadlines {
					if deadline.IsZero() {
						t.Errorf("read deadline %d is zero: the bound must never be cleared", i)
						continue
					}
					if until := time.Until(deadline); until < PublicHistoryBodyReadTimeout-2*time.Second ||
						until > PublicHistoryBodyReadTimeout+5*time.Second {
						t.Errorf("read deadline %d is %s away, want about %s",
							i, until, PublicHistoryBodyReadTimeout)
					}
				}
			} else {
				if len(deadlines) != 0 {
					t.Errorf("read deadlines = %v, want none on an unbounded request", deadlines)
				}
				if connection == "close" {
					t.Error("Connection = close on a request that declares no body")
				}
			}
			t.Logf("status=%d Connection=%q read-deadlines=%v body=%q",
				rec.Code, connection, deadlines, rec.Body.String())
		})
	}

	// A %2F inside the id is one escaped segment, so ServeMux routes the request
	// to the history handler with id "a/b". The routing matcher must agree with
	// the router, not with the decoded path: before it split the escaped path,
	// this spelling skipped the outer bound and its marker, so OPTIONS and POST
	// kept the global read timeout and GET armed an uncapped fresh budget inside
	// the handler. Every method that can answer the spelling now carries exactly
	// one armed deadline — the outer one — and the handler's guard stands down.
	for _, method := range []string{http.MethodOptions, http.MethodGet, http.MethodPost, http.MethodHead} {
		t.Run("escaped slash in the id, "+method, func(t *testing.T) {
			srv := publicServer(t, true, publicHistoryFixture(), nil)
			rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
			req := withBody(method, "/api/v1/status/a%2Fb/history", false)
			if got := req.URL.EscapedPath(); got != "/api/v1/status/a%2Fb/history" {
				t.Fatalf("escaped path = %q, want the encoded slash preserved", got)
			}
			if got := req.URL.Path; got != "/api/v1/status/a/b/history" {
				t.Fatalf("decoded path = %q, want the escaped slash as a segment separator", got)
			}
			if !IsPublicHistoryPath(req.URL.EscapedPath()) {
				t.Fatal("IsPublicHistoryPath rejected an id containing an escaped slash")
			}

			deadlineSwappingHandler{next: srv.Handler(), rec: rec}.ServeHTTP(nil, req)

			wantStatus := map[string]int{
				http.MethodOptions: http.StatusNoContent,
				http.MethodGet:     http.StatusBadRequest,
				http.MethodHead:    http.StatusBadRequest,
				http.MethodPost:    http.StatusUnauthorized,
			}[method]
			if rec.Code != wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, wantStatus, rec.Body.String())
			}
			if got := rec.Header().Get("Connection"); got != "close" {
				t.Errorf("Connection = %q, want close", got)
			}
			deadlines := rec.recordedRead()
			if len(deadlines) != 1 {
				t.Fatalf("read deadlines = %v, want exactly one", deadlines)
			}
			if deadlines[0].IsZero() {
				t.Error("read deadline is zero: the bound must never be cleared")
			}
		})
	}
}

// TestIsPublicHistoryPath pins the matcher at the router's granularity: the
// escaped path is cleaned, split on literal slashes and each segment unescaped
// before it is compared, which is what ServeMux does before it matches {id}. A
// %2F therefore stays inside the id segment, a percent-encoded literal still
// matches, and a dot segment or duplicate slashes are cleaned away — all
// spellings that reach the route and therefore need the body bound.
func TestIsPublicHistoryPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/api/v1/status/x/history", true},
		{"/api/v1/status/x/history/", true},
		{"/api/v1/status/a%2Fb/history", true},
		{"/api/v1/status/x/%68istory", true},
		{"/api%2Fv1/status/x/history", false},
		{"/api/v1/status/x/../x/history", true},
		{"/api/v1/status/x/../y/history", true},
		{"/api/v1/status//x//history", true},
		{"/api/v1/status/%2F/history", true},
		{"/api/v1/status/x/history%2F", false},
		{"/api/v1/status//history", false},
		{"/api/v1/status/x/history/extra", false},
		{"/api/v1/status/x/y/history", false},
		{"/api/v1/status/x", false},
		{"/api/v1/state", false},
		{"", false},
	}

	for _, tc := range cases {
		if got := IsPublicHistoryPath(tc.path); got != tc.want {
			t.Errorf("IsPublicHistoryPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

// TestWithPublicHistoryBodyBoundCapsReadDeadline covers the exported middleware
// the daemon's outer router uses. Two properties are its own, beyond the
// API-level guard: the fresh 5 s is capped at the connection's remaining global
// budget, and a request an outer layer already bounded reaches a nested guard
// untouched — the shorter capped deadline must not be replaced by a fresh
// uncapped one.
func TestWithPublicHistoryBodyBoundCapsReadDeadline(t *testing.T) {
	readTimeout := config.ReadHeaderTimeout + 2*time.Second
	req := httptest.NewRequest(http.MethodGet, "/api/v1/status/x/../x/history", strings.NewReader(`{}`))
	rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}

	inner := WithPublicHistoryBodyBound(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		0,
	)
	before := time.Now()
	WithPublicHistoryBodyBound(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { inner.ServeHTTP(w, r) }),
		readTimeout,
	).ServeHTTP(rec, req)

	if got := rec.Header().Get("Connection"); got != "close" {
		t.Errorf("Connection = %q, want close", got)
	}
	deadlines := rec.recordedRead()
	if len(deadlines) != 1 {
		t.Fatalf("read deadlines = %v, want exactly one: the nested guard must not re-arm it", deadlines)
	}
	cap := before.Add(readTimeout - config.ReadHeaderTimeout)
	// The deadline is computed a scheduling instant after before; a small
	// tolerance keeps the assertion about the cap, not about scheduler jitter.
	if !deadlines[0].After(before) || deadlines[0].After(cap.Add(250*time.Millisecond)) {
		t.Errorf("read deadline is %s after the request, want no later than %s (the remaining global budget)",
			deadlines[0].Sub(before), cap.Sub(before))
	}
}
