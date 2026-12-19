package authz

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// declaredPermissions is every permission the MVP implements (§11.3).
var declaredPermissions = []Permission{
	PermMonitorRead,
	PermMonitorHistoryRead,
	PermGroupRead,
	PermIncidentRead,
	PermIncidentAcknowledge,
	PermAlertSilence,
	PermWarningsRead,
}

// reservedPermissions is every permission the MVP reserves (§11.3).
var reservedPermissions = []Permission{
	PermMonitorManage,
	PermGroupManage,
	PermAccessManage,
	PermProbeConfigure,
}

// TestDenyAllDeniesEveryPermission asserts the fail-closed property: no
// permission is grantable by the Phase 0 stub, neither a declared one nor a
// reserved one (D25, §16 Phase 0).
func TestDenyAllDeniesEveryPermission(t *testing.T) {
	var authz DenyAll
	ctx := context.Background()
	caller := Principal{ID: "operator"}
	res := ResourceRef{Kind: model.KindMonitor, ID: "web"}

	for _, perm := range declaredPermissions {
		err := authz.Authorize(ctx, caller, perm, res)
		if err == nil {
			t.Errorf("DenyAll authorized declared permission %q: the stub must deny everything", perm)
			continue
		}
		if !errors.Is(err, ErrDenied) {
			t.Errorf("declared permission %q: got %v, want ErrDenied", perm, err)
		}
		if errors.Is(err, ErrReservedPermission) {
			t.Errorf("declared permission %q reported as reserved", perm)
		}
	}

	for _, perm := range reservedPermissions {
		err := authz.Authorize(ctx, caller, perm, res)
		if err == nil {
			t.Errorf("DenyAll authorized reserved permission %q", perm)
			continue
		}
		if !errors.Is(err, ErrReservedPermission) {
			t.Errorf("reserved permission %q: got %v, want ErrReservedPermission", perm, err)
		}
	}

	// A permission nobody declared is denied too, rather than falling through
	// to an allow.
	if err := authz.Authorize(ctx, caller, Permission("monitor.typo"), res); !errors.Is(err, ErrDenied) {
		t.Errorf("undeclared permission: got %v, want ErrDenied", err)
	}
	// Not even an empty permission is granted.
	if err := authz.Authorize(ctx, caller, "", res); !errors.Is(err, ErrDenied) {
		t.Errorf("empty permission: got %v, want ErrDenied", err)
	}
}

// TestReserved asserts the reserved/declared split (§11.3).
func TestReserved(t *testing.T) {
	for _, perm := range reservedPermissions {
		if !Reserved(perm) {
			t.Errorf("Reserved(%q) = false, want true", perm)
		}
	}
	for _, perm := range declaredPermissions {
		if Reserved(perm) {
			t.Errorf("Reserved(%q) = true, want false", perm)
		}
	}
	if Reserved("") || Reserved("monitor.typo") {
		t.Errorf("Reserved() must be true only for the four reserved permissions of §11.3")
	}
}

// TestRouterPanicsOnUnusablePermission asserts Router is a guarded registrar: a
// route cannot be registered without a usable permission declaration (D25,
// §14.2, §16 Phase 0). An empty set, an empty permission, or a reserved
// permission in the set is a defect caught when the route is declared, not when
// a request arrives.
func TestRouterPanicsOnUnusablePermission(t *testing.T) {
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})

	for _, tc := range []struct {
		name  string
		perms []Permission
	}{
		{"no permissions", nil},
		{"empty", []Permission{""}},
		{"empty among valid", []Permission{PermMonitorRead, ""}},
		{"reserved monitor.manage", []Permission{PermMonitorManage}},
		{"reserved group.manage", []Permission{PermGroupManage}},
		{"reserved access.manage", []Permission{PermAccessManage}},
		{"reserved probe.configure", []Permission{PermProbeConfigure}},
		{"reserved among valid", []Permission{PermMonitorRead, PermGroupManage}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRouter(DenyAll{})
			defer func() {
				if recover() == nil {
					t.Fatalf("Router.Handle(%v) did not panic", tc.perms)
				}
			}()
			r.Handle("/x", next, tc.perms...)
		})
	}
}

// TestRouterRejectsNilAuthorizer asserts the fail-closed construction: a Router
// without an Authorizer would be a hole, so NewRouter refuses it (D25).
func TestRouterRejectsNilAuthorizer(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewRouter(nil) did not panic: deny-by-default must never be absent")
		}
	}()
	NewRouter(nil)
}

// TestRouterDeniesRegisteredRoute asserts a route registered through Router with
// DenyAll is unreachable: the authorization check runs before the handler, so
// the handler is never invoked and the denial leaks neither the permission nor
// the resource identity (D25, §11.4, §13, §16 Phase 0/1).
func TestRouterDeniesRegisteredRoute(t *testing.T) {
	called := false
	r := NewRouter(DenyAll{})
	r.HandleFunc("/api/v1/monitors/nightly-backup", func(http.ResponseWriter, *http.Request) {
		called = true
	}, PermMonitorRead)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/monitors/nightly-backup", nil))

	if called {
		t.Fatal("handler was invoked: a denied route must not dispatch")
	}
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 403 (or 401 once authentication exists)", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, string(PermMonitorRead)) || strings.Contains(body, "nightly-backup") {
		t.Errorf("denial body discloses permission or resource identity: %q", body)
	}
}

// TestRouterUnknownRouteIs404 asserts a path with no registration is 404 and no
// handler runs: an undeclared route does not exist, rather than falling through
// to a default (D25, §14.2).
func TestRouterUnknownRouteIs404(t *testing.T) {
	called := false
	r := NewRouter(DenyAll{})
	r.HandleFunc("/known", func(http.ResponseWriter, *http.Request) { called = true }, PermMonitorRead)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/unknown", nil))

	if called {
		t.Fatal("handler was invoked for an unregistered path")
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 for an unregistered path", rec.Code)
	}
}

// allowAll is a test-only Authorizer that grants everything. It proves Router
// consults the injected Authorizer rather than hard-coding denial, which is what
// makes the Phase 6 swap touch zero handlers (D25, §16 Phase 6).
type allowAll struct{}

func (allowAll) Authorize(context.Context, Principal, Permission, ResourceRef) error { return nil }

// TestRouterDispatchesWhenAuthorized asserts a granting Authorizer reaches the
// handler — the check is real, not a constant 403 — so swapping DenyAll for the
// Phase 6 implementation changes behaviour without touching a handler.
func TestRouterDispatchesWhenAuthorized(t *testing.T) {
	called := 0
	r := NewRouter(allowAll{})
	r.HandleFunc("/monitors", func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusTeapot)
	}, PermMonitorRead)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/monitors", nil))

	if called != 1 {
		t.Fatalf("handler called %d times, want 1 when the Authorizer grants access", called)
	}
	if rec.Code != http.StatusTeapot {
		t.Fatalf("status = %d, want the handler's 418", rec.Code)
	}
}

// TestRouterPermissionsImmutableAfterRegistration asserts that a route's declared
// permission set is captured at registration: mutating the caller's slice
// afterwards must neither widen nor narrow the policy that require enforces.
func TestRouterPermissionsImmutableAfterRegistration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		auth   Authorizer
		want   int
		called int
	}{
		{
			name:   "original set still grants",
			auth:   allowSet{PermMonitorRead: true, PermGroupRead: true},
			want:   http.StatusTeapot,
			called: 1,
		},
		{
			name:   "mutated set cannot widen access",
			auth:   DenyAll{},
			want:   http.StatusForbidden,
			called: 0,
		},
		{
			name:   "mutated empty permission cannot grant access",
			auth:   allowSet{"": true},
			want:   http.StatusForbidden,
			called: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			perms := []Permission{PermMonitorRead, PermGroupRead}
			called := 0
			r := NewRouter(tc.auth)
			r.HandleFunc("/immutable", func(w http.ResponseWriter, _ *http.Request) {
				called++
				w.WriteHeader(http.StatusTeapot)
			}, perms...)

			// Mutate the caller's slice after registration: overwrite the first
			// permission and truncate the slice.
			perms[0] = ""
			perms = perms[:0]
			_ = perms

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/immutable", nil))

			if called != tc.called {
				t.Errorf("handler called %d times, want %d", called, tc.called)
			}
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

// allowSet grants exactly the permissions in the set and denies everything else,
// so a multi-permission route can be tested for "all" rather than "any".
type allowSet map[Permission]bool

func (s allowSet) Authorize(_ context.Context, _ Principal, perm Permission, _ ResourceRef) error {
	if s[perm] {
		return nil
	}
	return ErrDenied
}

// TestRouterRequiresEveryDeclaredPermission asserts that a route declaring a
// permission set dispatches only when the Authorizer grants all of them. A
// principal holding one permission but not the other must not receive a response
// that its permissions do not cover (§11.4).
func TestRouterRequiresEveryDeclaredPermission(t *testing.T) {
	perms := []Permission{PermMonitorRead, PermGroupRead}

	for _, tc := range []struct {
		name   string
		auth   Authorizer
		want   int
		called int
	}{
		{
			name:   "both granted",
			auth:   allowSet{PermMonitorRead: true, PermGroupRead: true},
			want:   http.StatusTeapot,
			called: 1,
		},
		{
			name:   "only the first granted",
			auth:   allowSet{PermMonitorRead: true},
			want:   http.StatusForbidden,
			called: 0,
		},
		{
			name:   "only the second granted",
			auth:   allowSet{PermGroupRead: true},
			want:   http.StatusForbidden,
			called: 0,
		},
		{
			name:   "deny all",
			auth:   DenyAll{},
			want:   http.StatusForbidden,
			called: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := 0
			r := NewRouter(tc.auth)
			r.HandleFunc("/state", func(w http.ResponseWriter, _ *http.Request) {
				called++
				w.WriteHeader(http.StatusTeapot)
			}, perms...)

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/state", nil))

			if called != tc.called {
				t.Errorf("handler called %d times, want %d", called, tc.called)
			}
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
			if tc.want == http.StatusForbidden {
				body := rec.Body.String()
				for _, perm := range perms {
					if strings.Contains(body, string(perm)) {
						t.Errorf("denial body discloses permission %q: %q", perm, body)
					}
				}
			}
		})
	}
}
