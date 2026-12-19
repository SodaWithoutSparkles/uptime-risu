package authz

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func authnFixture() *Resolver {
	return NewResolver(ResolverConfig{
		Children: dagChildren(dag()),
		Credentials: []Credential{
			{Name: "alice", Role: RoleViewer, Secret: "tok-alice", Grants: []Grant{{Type: GrantGroup, ID: "root"}}},
			{Name: "admin", Role: RoleAdmin, Secret: "tok-admin"},
		},
	})
}

// TestRequireAuthentication asserts bearer extraction, the events-path query
// token, header precedence, the frozen 401 response and that the principal
// reaches the handler.
func TestRequireAuthentication(t *testing.T) {
	const (
		statePath = "/api/v1/state"
	)

	for _, tc := range []struct {
		name        string
		authn       Authenticator
		method      string
		path        string
		query       string
		header      string
		emptyHeader bool
		wantStatus  int
		wantCalled  bool
		wantID      string
	}{
		{
			name: "missing token", authn: authnFixture(), method: http.MethodGet, path: statePath,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "unknown token", authn: authnFixture(), method: http.MethodGet, path: statePath,
			header: "Bearer nope", wantStatus: http.StatusUnauthorized,
		},
		{
			name: "known token", authn: authnFixture(), method: http.MethodGet, path: statePath,
			header: "Bearer tok-alice", wantStatus: http.StatusNoContent, wantCalled: true, wantID: "alice",
		},
		{
			name: "bearer scheme is case-insensitive", authn: authnFixture(), method: http.MethodGet, path: statePath,
			header: "bearer tok-admin", wantStatus: http.StatusNoContent, wantCalled: true, wantID: "admin",
		},
		{
			name: "non-bearer scheme", authn: authnFixture(), method: http.MethodGet, path: statePath,
			header: "Basic tok-alice", wantStatus: http.StatusUnauthorized,
		},
		{
			name: "empty bearer value", authn: authnFixture(), method: http.MethodGet, path: statePath,
			header: "Bearer ", wantStatus: http.StatusUnauthorized,
		},
		{
			name: "query token on events", authn: authnFixture(), method: http.MethodGet, path: eventsPath,
			query: "access_token=tok-alice", wantStatus: http.StatusNoContent, wantCalled: true, wantID: "alice",
		},
		{
			name: "query token ignored outside events", authn: authnFixture(), method: http.MethodGet, path: statePath,
			query: "access_token=tok-alice", wantStatus: http.StatusUnauthorized,
		},
		{
			name: "header wins over valid query token", authn: authnFixture(), method: http.MethodGet, path: eventsPath,
			query: "access_token=tok-alice", header: "Bearer nope", wantStatus: http.StatusUnauthorized,
		},
		{
			name: "present but empty header blocks the query token", authn: authnFixture(), method: http.MethodGet, path: eventsPath,
			query: "access_token=tok-alice", emptyHeader: true, wantStatus: http.StatusUnauthorized,
		},
		{
			name: "header wins over invalid query token", authn: authnFixture(), method: http.MethodGet, path: eventsPath,
			query: "access_token=nope", header: "Bearer tok-alice", wantStatus: http.StatusNoContent, wantCalled: true, wantID: "alice",
		},
		{
			name: "empty query token on events", authn: authnFixture(), method: http.MethodGet, path: eventsPath,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "nil authenticator fails closed", authn: nil, method: http.MethodGet, path: statePath,
			header: "Bearer tok-alice", wantStatus: http.StatusUnauthorized,
		},
		{
			name: "allow all authenticates the dev principal", authn: AllowAll{}, method: http.MethodGet, path: statePath,
			wantStatus: http.StatusNoContent, wantCalled: true, wantID: "dev",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				called bool
				seen   Principal
				seenOK bool
			)
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				seen, seenOK = PrincipalFrom(r.Context())
				w.WriteHeader(http.StatusNoContent)
			})
			h := RequireAuthentication(tc.authn, next)

			url := tc.path
			if tc.query != "" {
				url += "?" + tc.query
			}
			req := httptest.NewRequest(tc.method, url, nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			} else if tc.emptyHeader {
				req.Header.Set("Authorization", "")
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if called != tc.wantCalled {
				t.Fatalf("handler called = %v, want %v", called, tc.wantCalled)
			}
			if tc.wantStatus == http.StatusUnauthorized {
				if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer realm="risu"` {
					t.Errorf("WWW-Authenticate = %q, want %q", got, `Bearer realm="risu"`)
				}
				if got := rec.Body.String(); got != "unauthorized\n" {
					t.Errorf("401 body = %q, want %q", got, "unauthorized\n")
				}
				if seenOK {
					t.Error("401 request still had a principal in context")
				}
				return
			}
			if !seenOK || seen.ID != tc.wantID {
				t.Errorf("handler principal = (%+v, %v), want ID %q", seen, seenOK, tc.wantID)
			}
		})
	}
}

// TestSwapper asserts that swapping replaces behaviour atomically and that every
// nil path fails closed.
func TestSwapper(t *testing.T) {
	ctx := context.Background()
	viewerR := authnFixture()
	adminR := NewResolver(ResolverConfig{Credentials: []Credential{
		{Name: "root", Role: RoleAdmin, Secret: "tok-root"},
	}})

	s := NewSwapper(viewerR)
	if s.Load() != viewerR {
		t.Fatal("NewSwapper did not install the resolver")
	}
	if p, ok := s.Authenticate("tok-alice"); !ok || p.Role != RoleViewer {
		t.Errorf("before swap: Authenticate(tok-alice) = (%+v, %v), want viewer", p, ok)
	}
	if _, ok := s.Authenticate("tok-root"); ok {
		t.Error("before swap: the not-yet-installed credential authenticates")
	}

	viewer := Principal{ID: "alice", Role: RoleViewer}
	if err := s.Authorize(ctx, viewer, PermIncidentAcknowledge, monoRef("root-mon")); !errors.Is(err, ErrDenied) {
		t.Errorf("before swap: viewer acknowledge = %v, want ErrDenied", err)
	}
	if err := s.Authorize(ctx, viewer, PermMonitorRead, monoRef("root-mon")); err != nil {
		t.Errorf("before swap: viewer cannot read a granted monitor: %v", err)
	}

	s.Swap(adminR)
	if s.Load() != adminR {
		t.Fatal("Swap did not install the new resolver")
	}
	if _, ok := s.Authenticate("tok-alice"); ok {
		t.Error("after swap: the revoked credential still authenticates")
	}
	admin, ok := s.Authenticate("tok-root")
	if !ok || admin.Role != RoleAdmin {
		t.Fatalf("after swap: Authenticate(tok-root) = (%+v, %v), want admin", admin, ok)
	}
	if err := s.Authorize(ctx, admin, PermIncidentAcknowledge, monoRef("anything")); err != nil {
		t.Errorf("after swap: admin acknowledge denied: %v", err)
	}
	if sc, err := s.Scope(ctx, admin); err != nil || !sc.All {
		t.Errorf("after swap: admin Scope = (%+v, %v), want All", sc, err)
	}

	// Fail closed: nil resolver via Swap, via NewSwapper and the zero value.
	for name, swapper := range map[string]*Swapper{
		"swapped to nil": func() *Swapper { s := NewSwapper(viewerR); s.Swap(nil); return s }(),
		"new with nil":   NewSwapper(nil),
		"zero value":     {},
	} {
		t.Run(name, func(t *testing.T) {
			if r := swapper.Load(); r != nil {
				t.Errorf("Load() = %p, want nil", r)
			}
			if p, ok := swapper.Authenticate("tok-alice"); ok {
				t.Errorf("Authenticate succeeded with no resolver: %+v", p)
			}
			if err := swapper.Authorize(ctx, admin, PermMonitorRead, ResourceRef{}); !errors.Is(err, ErrDenied) {
				t.Errorf("Authorize = %v, want ErrDenied", err)
			}
			for _, perm := range reservedPermissions {
				if err := swapper.Authorize(ctx, admin, perm, ResourceRef{}); !errors.Is(err, ErrReservedPermission) {
					t.Errorf("reserved %q = %v, want ErrReservedPermission", perm, err)
				}
			}
			sc, err := swapper.Scope(ctx, admin)
			if err != nil || sc.All || len(sc.Resources) != 0 {
				t.Errorf("Scope = (%+v, %v), want an empty scope", sc, err)
			}
		})
	}

	// A nil *Swapper must not panic either.
	var nilSwapper *Swapper
	if _, ok := nilSwapper.Authenticate("x"); ok {
		t.Error("nil *Swapper authenticated")
	}
	if err := nilSwapper.Authorize(ctx, admin, PermMonitorRead, ResourceRef{}); !errors.Is(err, ErrDenied) {
		t.Errorf("nil *Swapper.Authorize = %v, want ErrDenied", err)
	}
}

// TestRouterUsesPrincipal asserts Router authorizes the principal from context:
// a route-level check needs the permission but no grant, an absent principal is
// denied, and the middleware chain reaches the handler only for an authorized
// caller.
func TestRouterUsesPrincipal(t *testing.T) {
	r := authnFixture()
	viewer, ok := r.Authenticate("tok-alice")
	if !ok {
		t.Fatal("fixture viewer does not authenticate")
	}
	operatorNoGrants := Principal{ID: "op-empty", Name: "op-empty", Role: RoleOperator}

	// newRouter registers the two routes the table exercises against the given
	// called flag, so each subtest observes its own handler invocation.
	newRouter := func(called *bool) *Router {
		router := NewRouter(r)
		router.HandleFunc("GET /api/v1/state", func(w http.ResponseWriter, _ *http.Request) {
			*called = true
			w.WriteHeader(http.StatusTeapot)
		}, PermMonitorRead)
		router.HandleFunc("POST /api/v1/ack", func(w http.ResponseWriter, _ *http.Request) {
			*called = true
			w.WriteHeader(http.StatusTeapot)
		}, PermIncidentAcknowledge)
		return router
	}

	withPrincipal := func(req *http.Request, p Principal) *http.Request {
		return req.WithContext(WithPrincipal(req.Context(), p))
	}
	withToken := func(req *http.Request, token string) *http.Request {
		req.Header.Set("Authorization", "Bearer "+token)
		return req
	}

	for _, tc := range []struct {
		name    string
		req     *http.Request
		mw      bool
		want    int
		called  bool
		want403 bool
	}{
		{
			name:   "permission in context passes the route check",
			req:    withPrincipal(httptest.NewRequest(http.MethodGet, "/api/v1/state", nil), viewer),
			want:   http.StatusTeapot,
			called: true,
		},
		{
			name:   "route check needs permission, not a grant",
			req:    withPrincipal(httptest.NewRequest(http.MethodGet, "/api/v1/state", nil), operatorNoGrants),
			want:   http.StatusTeapot,
			called: true,
		},
		{
			name: "absent principal is denied",
			req:  httptest.NewRequest(http.MethodGet, "/api/v1/state", nil),
			want: http.StatusForbidden,
		},
		{
			name:    "viewer lacks acknowledge",
			req:     withPrincipal(httptest.NewRequest(http.MethodPost, "/api/v1/ack", nil), viewer),
			want:    http.StatusForbidden,
			want403: true,
		},
		{
			name:   "middleware supplies the principal",
			req:    withToken(httptest.NewRequest(http.MethodGet, "/api/v1/state", nil), "tok-alice"),
			mw:     true,
			want:   http.StatusTeapot,
			called: true,
		},
		{
			name: "middleware rejects an unknown token",
			req:  withToken(httptest.NewRequest(http.MethodGet, "/api/v1/state", nil), "nope"),
			mw:   true,
			want: http.StatusUnauthorized,
		},
		{
			name:    "middleware authenticates but Router forbids",
			req:     withToken(httptest.NewRequest(http.MethodPost, "/api/v1/ack", nil), "tok-alice"),
			mw:      true,
			want:    http.StatusForbidden,
			want403: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			var h http.Handler = newRouter(&called)
			if tc.mw {
				h = RequireAuthentication(r, h)
			}

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tc.req)

			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.want, rec.Body.String())
			}
			if called != tc.called {
				t.Errorf("handler called = %v, want %v", called, tc.called)
			}
			if tc.want403 {
				body := rec.Body.String()
				if body != "forbidden\n" {
					t.Errorf("403 body = %q, want %q", body, "forbidden\n")
				}
				for _, perm := range []Permission{PermIncidentAcknowledge, PermMonitorRead} {
					if strings.Contains(body, string(perm)) {
						t.Errorf("403 body discloses permission %q", perm)
					}
				}
			}
		})
	}
}
