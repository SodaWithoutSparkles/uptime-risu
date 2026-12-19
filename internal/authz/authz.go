// Package authz defines the authorization contract of the daemon and its
// Phase 6 implementation: bearer-token authentication, four built-in role
// presets, resource grants, and the route-registration guard (§11.3–§11.6).
//
// # Deny by default
//
// Router is the only route-registration entry point (D25): it carries the
// guard-and-authorize logic, so there is no second, non-swappable way to
// register a route. A route that does not declare its required permissions
// cannot be registered at all, so it is not merely unauthorized: it does not
// exist. Every declared permission is checked through the injected Authorizer
// before a handler runs.
//
// Authentication is deny-by-default too. An absent, malformed or unknown token
// is rejected by RequireAuthentication with 401 before Router is reached. A
// request that reaches Router without an authenticated Principal in its context
// is authorized as the zero Principal, which holds no permissions and is
// denied. A route therefore cannot become reachable by forgetting the
// middleware or by an empty credential.
//
// # The resolver
//
// Resolver is the real Authenticator, Authorizer and ScopeProvider. Roles are
// permission presets, never resource scopes; grants are resource scopes. Both
// are required for non-admins: a group grant descends to every descendant, a
// direct resource grant covers exactly one monitor or group, and access never
// travels upward (§11.4). Authorize runs the route-level check (zero
// ResourceRef) from Router and the per-resource check from handlers and
// projections.
//
// Scope is the resolved visibility set a projection filters with. It is a copy,
// so a caller cannot mutate the resolver's view. For a status-only principal it
// holds only published resources; the anonymous public view uses PublicOnly and
// never enters Router (§12.1).
//
// DenyAll remains available as the fail-closed Authorizer used by tests that
// assert an endpoint is unreachable without grants. Production wires Resolver
// (or a Swapper holding it).
//
// # Reload seam
//
// The Resolver is immutable and constructed once at startup. Swapper holds it
// behind an atomic.Pointer so Phase 7's SIGHUP reload stores a newly built
// Resolver without touching API wiring: Load and Swap are the only mutation
// points, and a nil current resolver fails closed. Revocation takes effect when
// the swapped resolver is consulted, including on long-lived SSE connections
// that re-check every heartbeat (§11.6).
//
// # Revalidation seam
//
// A request's Principal is a snapshot taken at authentication time and carried
// in its context. Router re-checks it on every request, which is enough for
// short-lived requests but not for a stream that stays open across a reload: the
// context still holds the old Role, so a heartbeat that authorized the stale
// snapshot would keep a revoked credential alive until reconnect. Validator
// closes that gap. Revalidate re-reads the credential by Principal.ID from the
// implementation's current credential set and returns the fresh Principal, or
// false when the credential is gone. Authorize keeps trusting the Principal it
// is given (a per-request caller must not pay for a second lookup); a long-lived
// connection calls Revalidate at each heartbeat and then authorizes with the
// result. Resolver answers from its immutable set, Swapper from the resolver
// that is current now, and AllowAll returns the Principal unchanged.
package authz

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// Permission is an explicit capability check (§11.3). Permissions are checked by
// name; role-name comparisons are not part of the model.
type Permission string

// The seven permissions the MVP implements (§11.3).
const (
	// PermMonitorRead covers GET /monitors, snapshots and `risu get`.
	PermMonitorRead Permission = "monitor.read"
	// PermMonitorHistoryRead covers GET /history and availability queries.
	PermMonitorHistoryRead Permission = "monitor.history.read"
	// PermGroupRead covers GET /groups and tree traversal.
	PermGroupRead Permission = "group.read"
	// PermIncidentRead covers GET /incidents and incident detail.
	PermIncidentRead Permission = "incident.read"
	// PermIncidentAcknowledge covers POST /incidents/{id}/acknowledge.
	PermIncidentAcknowledge Permission = "incident.acknowledge"
	// PermAlertSilence covers POST /alerts/silence and `risu silence`.
	PermAlertSilence Permission = "alert.silence"
	// PermWarningsRead reads the active configuration warnings (§4.3, §10.2).
	PermWarningsRead Permission = "warnings.read"
)

// The four permissions the MVP deliberately reserves (§11.3). They name
// capabilities the MVP excludes; no route may be registered under one and no
// built-in role may hold one. A reserved permission resolving to a handler is a
// defect, which is why Router.Handle panics on it.
const (
	// PermMonitorManage would create, edit or delete monitors — no endpoint in
	// the MVP (§4.1, §17).
	PermMonitorManage Permission = "monitor.manage"
	// PermGroupManage would create, edit or delete groups — no endpoint in the
	// MVP.
	PermGroupManage Permission = "group.manage"
	// PermAccessManage would manage users, roles and grants — no endpoint in the
	// MVP (§11.5).
	PermAccessManage Permission = "access.manage"
	// PermProbeConfigure would change probe configuration — no endpoint in the
	// MVP (§4.1).
	PermProbeConfigure Permission = "probe.configure"
)

var reserved = map[Permission]bool{
	PermMonitorManage:  true,
	PermGroupManage:    true,
	PermAccessManage:   true,
	PermProbeConfigure: true,
}

// Reserved reports whether perm is one of the four permissions the MVP reserves
// (§11.3). A reserved permission must never be checked against a route.
func Reserved(perm Permission) bool { return reserved[perm] }

// declared lists the seven permissions the MVP implements (§11.3).
var declared = map[Permission]bool{
	PermMonitorRead:         true,
	PermMonitorHistoryRead:  true,
	PermGroupRead:           true,
	PermIncidentRead:        true,
	PermIncidentAcknowledge: true,
	PermAlertSilence:        true,
	PermWarningsRead:        true,
}

// Role is a named preset of permissions (§11.2). A role is not a resource
// scope: grants decide which resources a non-admin role can see (§11.4).
type Role string

// The four built-in roles (§11.2). No built-in role holds a reserved permission
// (§11.3).
const (
	// RoleAdmin holds every declared permission and sees every resource.
	RoleAdmin Role = "admin"
	// RoleOperator holds every declared permission but only granted resources.
	RoleOperator Role = "operator"
	// RoleViewer reads monitors, history, groups and incidents, but cannot
	// acknowledge incidents or silence alerts, and only sees granted resources.
	RoleViewer Role = "viewer"
	// RoleStatusOnly reads monitor and group state only, and only for granted
	// resources that are also published (§12.1).
	RoleStatusOnly Role = "status-only"
)

// rolePermissions is the preset table of §11.2. It is the single source of a
// role's permissions; Authorize and config validation both consult it through
// Permissions.
var rolePermissions = map[Role][]Permission{
	RoleAdmin: {
		PermMonitorRead, PermMonitorHistoryRead, PermGroupRead,
		PermIncidentRead, PermIncidentAcknowledge, PermAlertSilence,
		PermWarningsRead,
	},
	RoleOperator: {
		PermMonitorRead, PermMonitorHistoryRead, PermGroupRead,
		PermIncidentRead, PermIncidentAcknowledge, PermAlertSilence,
		PermWarningsRead,
	},
	RoleViewer: {
		PermMonitorRead, PermMonitorHistoryRead, PermGroupRead, PermIncidentRead,
		PermWarningsRead,
	},
	RoleStatusOnly: {
		PermMonitorRead, PermGroupRead,
	},
}

// Permissions returns a copy of the role's permission preset, or nil for a role
// that is not built in. The copy keeps a caller from mutating the shared table.
func (r Role) Permissions() []Permission {
	perms := rolePermissions[r]
	if len(perms) == 0 {
		return nil
	}
	return append([]Permission(nil), perms...)
}

// grantsPermission reports whether the role's preset contains perm.
func (r Role) grantsPermission(perm Permission) bool {
	for _, p := range rolePermissions[r] {
		if p == perm {
			return true
		}
	}
	return false
}

var (
	// ErrDenied reports a capability check that failed. A denied request must
	// not reveal the resource it was denied for (§11.4, §13).
	ErrDenied = errors.New("authz: permission denied")
	// ErrReservedPermission reports an attempt to check a reserved permission
	// (§11.3). It is a programming error, not a policy outcome.
	ErrReservedPermission = errors.New("authz: reserved permission must not be checked against a route")
)

// Principal is the authenticated caller a request is authorized for. It is put
// in the request context by RequireAuthentication and read by Router and by
// handlers. The zero value means "no authenticated caller" and holds no
// permissions.
type Principal struct {
	ID   string // stable identity: the credential name
	Name string // human-readable display name; may be empty
	Role Role   // role preset the credential resolves to
}

// ResourceRef identifies the resource a permission is checked against (§11.4).
// The zero value means "no particular resource" — a check on the route's whole
// scope.
type ResourceRef struct {
	Kind model.ResourceKind
	ID   string
}

// Authorizer performs capability checks. Permissions inherit downward and never
// upward, so a check is always scoped to a resource (§11.4).
type Authorizer interface {
	// Authorize returns nil when p holds perm on res, and an error otherwise:
	// ErrDenied, or ErrReservedPermission for one of §11.3's reserved
	// permissions. It must not disclose resource identity in the error
	// (§11.4, §13).
	Authorize(ctx context.Context, p Principal, perm Permission, res ResourceRef) error
}

// Validator re-reads a Principal that was captured earlier — typically one
// carried in the context of a long-lived SSE connection — from the
// implementation's current credential set (§11.6).
//
// Revalidate returns the credential's current Principal, with its current Role
// and Name, and true when the credential still exists. It returns false when the
// credential has been removed, when p.ID is empty or unknown, or when no
// credential set is installed at all: a caller must then stop the work and
// treat the request as unauthenticated. The returned Principal is the input to
// Authorize and Scope; the input Principal is not modified.
//
// Revalidate is deliberately separate from Authorize: Authorize answers "may
// this Principal do this now", trusting the Principal it is given, while
// Revalidate answers "is this still who we think it is". A short-lived request
// needs only Authorize; a stream must Revalidate on every heartbeat, because a
// resolver swap does not rewrite contexts that were already created.
type Validator interface {
	Revalidate(p Principal) (Principal, bool)
}

// DenyAll is the deny-everything Authorizer (D25, §16 Phase 0). It denies every
// declared permission and reports ErrReservedPermission for the four reserved
// ones. Production wires the real Resolver; DenyAll remains the fail-closed
// implementation that tests use to prove a route is unreachable without grants.
type DenyAll struct{}

// Authorize always fails (D25).
func (DenyAll) Authorize(_ context.Context, _ Principal, perm Permission, _ ResourceRef) error {
	if Reserved(perm) {
		return fmt.Errorf("%w: %s", ErrReservedPermission, perm)
	}
	return fmt.Errorf("%w: %s", ErrDenied, perm)
}

// Router is the only route-registration entry point (D25, §14.2, §16 Phase 0).
// A route cannot exist without an explicitly declared permission set: Handle and
// HandleFunc carry the Permissions with the pattern, and ServeHTTP checks every
// one of them through the injected Authorizer before the handler runs. There is
// no way to register an unauthorized route, so "a handler registered without an
// authorization check" is rejected by the deny-by-default implementation — and
// asserted from Phase 1 onward — rather than discovered in Phase 6.
//
// A route that serves resources of several kinds declares every permission it
// needs, and all of them must be granted: a caller holding only one of them sees
// a denial, not a partially populated response (§11.4).
//
// Phase 6 installs the real Authorizer without touching a handler (D25,
// §11.3): the swap is one line of wiring. Requests are authorized as the
// Principal RequireAuthentication put in the context, or as the zero Principal
// when it is absent; the zero Principal is denied by every real Authorizer, so
// a missing middleware fails closed.
//
// Routes are checked with the zero ResourceRef, meaning "no particular
// resource" (§11.4). Per-resource scoping happens in the projection each
// handler uses; Router does not need a per-resource declaration.
type Router struct {
	mux  *http.ServeMux
	auth Authorizer
}

// NewRouter returns a Router that authorizes every route through a. a must not
// be nil: an absent Authorizer would be a fail-open hole, the exact failure mode
// deny-by-default exists to prevent (D25).
func NewRouter(a Authorizer) *Router {
	if a == nil {
		panic("authz: NewRouter called with a nil Authorizer: deny-by-default must never be absent")
	}
	return &Router{mux: http.NewServeMux(), auth: a}
}

// Handle registers h under pattern with perms as its required permission set.
// All of perms must be granted for a request to dispatch; the set is checked in
// declaration order and the first denial wins. It panics if perms is empty, if
// any element is empty, or if any element is reserved: registering a route
// without a usable permission declaration is a defect, caught when the route is
// declared (D25, §11.3).
func (r *Router) Handle(pattern string, h http.Handler, perms ...Permission) {
	if len(perms) == 0 {
		panic("authz: Router.Handle called with no permissions: every route must declare the permissions it requires (D25)")
	}
	for _, perm := range perms {
		if perm == "" {
			panic("authz: Router.Handle called with an empty permission: every route must declare the permissions it requires (D25)")
		}
		if Reserved(perm) {
			panic(fmt.Sprintf("authz: Router.Handle called with reserved permission %q: a reserved permission must not resolve to a route (§11.3)", perm))
		}
	}
	// Defensive copy: the caller's slice must not be able to mutate this route's
	// policy after registration.
	perms = append([]Permission(nil), perms...)
	r.mux.Handle(pattern, r.require(perms, h))
}

// HandleFunc registers h under pattern with perms, exactly as Handle does.
func (r *Router) HandleFunc(pattern string, h http.HandlerFunc, perms ...Permission) {
	r.Handle(pattern, h, perms...)
}

// ServeHTTP resolves the request's route, authorizes it against the Router's
// Authorizer, and dispatches only on success. A path with no registration is
// 404 (http.ServeMux's default) and never reaches a handler (D25).
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mux.ServeHTTP(w, req)
}

// require wraps next in the checks for perms, performed through the Router's
// Authorizer before next runs. Every permission must be granted; a denial
// short-circuits the rest and the handler is never invoked. The caller is the
// Principal from the request context, or the zero Principal when the request
// did not pass RequireAuthentication.
func (r *Router) require(perms []Permission, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		principal, _ := PrincipalFrom(req.Context())
		for _, perm := range perms {
			// The body is deliberately generic — a denied caller must not learn
			// what it was denied for (§11.4, §13). Short-circuiting also keeps
			// the response identical regardless of which check failed.
			if err := r.auth.Authorize(req.Context(), principal, perm, ResourceRef{}); err != nil {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, req)
	})
}
