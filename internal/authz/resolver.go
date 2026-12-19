package authz

import (
	"context"
	"crypto/subtle"
	"fmt"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// GrantType is the kind of scope a grant expresses (§11.4). It is independent
// of the resource kind: a group grant descends, a resource grant does not, and
// either may name a group or a monitor.
type GrantType string

const (
	// GrantGroup covers the named group and every descendant, transitively.
	GrantGroup GrantType = "group"
	// GrantResource covers exactly one monitor or group, with no descent.
	GrantResource GrantType = "resource"
)

// Grant is one resource grant from a credential's configuration (§11.4).
//
// Type selects the semantics: GrantGroup covers the group named by ID and all
// of its descendants; GrantResource covers exactly the one resource named by
// Kind and ID. Kind is empty for a group grant — the resource kind is implied —
// and must be model.KindGroup or model.KindMonitor for a resource grant. A
// group grant that names a monitor, or a resource grant without a kind, is
// rejected by the loader.
type Grant struct {
	Type GrantType
	Kind model.ResourceKind
	ID   string
}

// Children returns a group's direct children in the resource DAG, or nil when
// the caller has no DAG. nil means grants do not expand: a group grant then
// covers only the named group. The function must be safe for concurrent use and
// must not mutate the returned slice after returning it.
type Children func(model.ResourceKind, string) []ResourceRef

// Credential is one node-local API credential (§11.5). Secret is the resolved
// token value: it is held in memory only and is never logged, serialised or
// returned by any endpoint.
type Credential struct {
	Name   string
	Role   Role
	Secret string
	Grants []Grant
}

// ResolverConfig is the immutable input to NewResolver. Credentials with
// duplicate names are a configuration error the loader rejects
// (access.duplicate_token); NewResolver nevertheless documents its behaviour
// below rather than silently merging them.
type ResolverConfig struct {
	Credentials  []Credential
	PublicStatus bool
	Children     Children
	// Published is the set of resources whose published flag is true. A
	// status-only principal sees only the intersection of its grants and this
	// set (§12.1).
	Published map[ResourceRef]bool
}

// credential is the resolver's compact form of a Credential.
type credential struct {
	principal Principal
	secret    []byte
}

// Resolver is the immutable authentication and authorization implementation of
// Phase 6. It is safe for concurrent use: every field is written by NewResolver
// and only read afterwards.
type Resolver struct {
	credentials  []credential
	publicStatus bool
	published    map[ResourceRef]bool
	// grants maps a credential name to its expanded grant set. Principal.ID is
	// the credential name, so Scope resolves a principal's resources here.
	grants map[string]map[ResourceRef]bool
}

// NewResolver builds a Resolver and expands every group grant once, here, so
// request handling never walks the DAG.
//
// Duplicate credential names: the loader is required to reject them
// (access.duplicate_token), because names are the stable identity used by
// grants. If a duplicate still reaches NewResolver, the last credential wins as
// a whole — its secret, role and grants replace the earlier one. Keeping an
// earlier secret with a later grant set would let two credentials share an
// identity with divergent policy, so nothing is merged.
func NewResolver(cfg ResolverConfig) *Resolver {
	r := &Resolver{
		publicStatus: cfg.PublicStatus,
		published:    make(map[ResourceRef]bool),
		grants:       make(map[string]map[ResourceRef]bool, len(cfg.Credentials)),
	}
	for ref, published := range cfg.Published {
		if published {
			r.published[ref] = true
		}
	}

	index := make(map[string]int, len(cfg.Credentials))
	for _, c := range cfg.Credentials {
		entry := credential{
			principal: Principal{ID: c.Name, Name: c.Name, Role: c.Role},
			secret:    []byte(c.Secret),
		}
		if i, ok := index[c.Name]; ok {
			// Last wins, documented above: replace the whole credential.
			r.credentials[i] = entry
			r.grants[c.Name] = expandGrants(c.Grants, cfg.Children)
			continue
		}
		index[c.Name] = len(r.credentials)
		r.credentials = append(r.credentials, entry)
		r.grants[c.Name] = expandGrants(c.Grants, cfg.Children)
	}
	return r
}

// expandGrants resolves grants to concrete resources. A resource grant adds
// exactly one reference and never descends. A group grant adds the group itself
// and descends transitively through Children. Expansion is cycle-safe even
// though the loader rejects cycles: a visited set stops a malformed DAG from
// looping, and the set is keyed by reference so a descendant reached both
// directly and through a group grant is counted once.
func expandGrants(grants []Grant, children Children) map[ResourceRef]bool {
	set := make(map[ResourceRef]bool, len(grants))
	for _, g := range grants {
		if g.ID == "" {
			continue
		}
		switch g.Type {
		case GrantResource:
			if g.Kind != model.KindMonitor && g.Kind != model.KindGroup {
				// The loader rejects an unknown resource kind
				// (access.unknown_resource); defensively add nothing.
				continue
			}
			set[ResourceRef{Kind: g.Kind, ID: g.ID}] = true

		case GrantGroup:
			// The group type implies the resource kind; the loader rejects a
			// group grant that sets a kind. Ignore any stray Kind here.
			root := ResourceRef{Kind: model.KindGroup, ID: g.ID}
			set[root] = true
			if children == nil {
				continue
			}
			visited := map[ResourceRef]bool{root: true}
			stack := []ResourceRef{root}
			for len(stack) > 0 {
				cur := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				for _, child := range children(cur.Kind, cur.ID) {
					if child.Kind == "" || child.ID == "" || visited[child] {
						continue
					}
					visited[child] = true
					set[child] = true
					// Only groups can have descendants; a monitor is a leaf
					// even if Children returns something unexpected for it.
					if child.Kind == model.KindGroup {
						stack = append(stack, child)
					}
				}
			}

		default:
			// The loader rejects an unknown grant type
			// (access.invalid_grant); defensively add nothing.
		}
	}
	return set
}

// Authenticate validates token against every credential and returns the
// matching Principal. It rejects an empty token and an empty Secret: the loader
// refuses both (access.secret_invalid), and a credential that cannot be used
// must not authenticate.
//
// Comparison uses crypto/subtle.ConstantTimeCompare. Every credential is
// compared even after a match, so the work does not depend on the matching
// credential's position. Token length is not hidden (ConstantTimeCompare
// returns immediately for unequal lengths); token length is not treated as
// secret material.
func (r *Resolver) Authenticate(token string) (Principal, bool) {
	if r == nil || token == "" {
		return Principal{}, false
	}
	provided := []byte(token)
	match := -1
	for i := range r.credentials {
		c := &r.credentials[i]
		if len(c.secret) == 0 {
			continue
		}
		if subtle.ConstantTimeCompare(provided, c.secret) == 1 {
			match = i
		}
	}
	if match < 0 {
		return Principal{}, false
	}
	return r.credentials[match].principal, true
}

// Revalidate looks the credential up by p.ID in this resolver's immutable
// credential set and returns its current Principal. It reports false for the
// zero ID, an unknown ID, and a credential that cannot authenticate (an empty
// Secret, which the loader rejects anyway) — a caller must then stop.
//
// The result is a fresh snapshot: Role and Name come from the credential as
// this resolver holds it, so a rebuilt resolver answers with the rebuilt policy
// even though the live connection's context still carries the old Principal.
// The resolver is immutable, so repeated calls are stable; a reload changes the
// answer by swapping in a different resolver, not by mutating this one.
func (r *Resolver) Revalidate(p Principal) (Principal, bool) {
	if r == nil || p.ID == "" {
		return Principal{}, false
	}
	for i := range r.credentials {
		c := &r.credentials[i]
		if c.principal.ID != p.ID || len(c.secret) == 0 {
			continue
		}
		return c.principal, true
	}
	return Principal{}, false
}

// Authorize implements the five-step check of §11.4/§11.6:
//
//  1. a reserved permission is a programming error (ErrReservedPermission);
//  2. the zero Principal is unauthenticated and denied;
//  3. the role's preset must contain the permission;
//  4. a zero ResourceRef is the route-level check and passes (resource scoping
//     is the projection's job);
//  5. an admin passes, and every other role must hold the resource in its
//     scope — for status-only, the resource must also be published.
//
// Denials return ErrDenied without naming the resource (§11.4, §13).
func (r *Resolver) Authorize(_ context.Context, p Principal, perm Permission, res ResourceRef) error {
	if Reserved(perm) {
		return fmt.Errorf("%w: %s", ErrReservedPermission, perm)
	}
	if p.ID == "" {
		return fmt.Errorf("%w: %s", ErrDenied, perm)
	}
	if !p.Role.grantsPermission(perm) {
		return fmt.Errorf("%w: %s", ErrDenied, perm)
	}
	if res.Kind == "" && res.ID == "" {
		return nil
	}
	if p.Role == RoleAdmin {
		return nil
	}
	if r == nil {
		return fmt.Errorf("%w: %s", ErrDenied, perm)
	}

	scope := r.scope(p)
	if !scope.Contains(res.Kind, res.ID) {
		return fmt.Errorf("%w: %s", ErrDenied, perm)
	}
	if p.Role == RoleStatusOnly && !r.published[res] {
		return fmt.Errorf("%w: %s", ErrDenied, perm)
	}
	return nil
}

// Scope resolves the principal's resource visibility. An admin sees everything;
// a status-only principal carries the StatusOnly flag and only published
// granted resources; every other built-in role gets a copy of its expanded
// grants. The returned map is never the resolver's own, so mutating it cannot
// widen a later check.
//
// Scope is nil-error by design: the resolver has no failure mode that could
// produce a partial answer, and a nil resolver returns an empty scope (fail
// closed). An unknown role or the zero Principal sees nothing.
func (r *Resolver) Scope(_ context.Context, p Principal) (Scope, error) {
	return r.scope(p), nil
}

// scope is Scope without the public error return.
func (r *Resolver) scope(p Principal) Scope {
	if p.ID == "" || r == nil {
		return Scope{}
	}
	switch p.Role {
	case RoleAdmin:
		return Scope{All: true}
	case RoleOperator, RoleViewer, RoleStatusOnly:
	default:
		// Unknown role: no built-in preset, so no resources. Authorize denies
		// it as well; this keeps Scope fail-closed on its own.
		return Scope{}
	}

	statusOnly := p.Role == RoleStatusOnly
	expanded := r.grants[p.ID]
	resources := make(map[ResourceRef]bool, len(expanded))
	for ref := range expanded {
		if statusOnly && !r.published[ref] {
			continue
		}
		resources[ref] = true
	}
	return Scope{StatusOnly: statusOnly, Resources: resources}
}

// PublicStatusEnabled reports whether the anonymous public status view is
// enabled (§12.1). It gates the route, not any credential.
func (r *Resolver) PublicStatusEnabled() bool {
	return r != nil && r.publicStatus
}

// Scope is a principal's resolved resource visibility (§11.4).
type Scope struct {
	// All is true for an admin: every resource is visible.
	All bool
	// StatusOnly marks the reduced projection of the status-only role.
	StatusOnly bool
	// PublicOnly marks the anonymous public view: published resources only.
	PublicOnly bool
	// Resources is the expanded grant set for a non-admin principal. It is a
	// copy owned by the caller of Scope.
	Resources map[ResourceRef]bool
}

// Contains reports whether the scope covers the resource. The zero resource and
// any resource with a missing kind or id are not contained: an unknown resource
// is never visible.
func (s Scope) Contains(kind model.ResourceKind, id string) bool {
	if kind == "" || id == "" {
		return false
	}
	if s.All {
		return true
	}
	return s.Resources[ResourceRef{Kind: kind, ID: id}]
}

// AllowAll is the permissive implementation used by tests and the devserver.
// It is not production authentication: it grants every declared permission and
// every resource, while still rejecting reserved permissions.
type AllowAll struct{}

// Authenticate always returns the dev principal.
func (AllowAll) Authenticate(string) (Principal, bool) {
	return Principal{ID: "dev", Name: "dev", Role: RoleAdmin}, true
}

// Authorize grants every declared permission and rejects reserved or unknown
// permissions. Reserved permissions remain unassignable even here (§11.3).
func (AllowAll) Authorize(_ context.Context, _ Principal, perm Permission, _ ResourceRef) error {
	if Reserved(perm) {
		return fmt.Errorf("%w: %s", ErrReservedPermission, perm)
	}
	if !declared[perm] {
		return fmt.Errorf("%w: %s", ErrDenied, perm)
	}
	return nil
}

// Scope always returns the full visibility of an admin.
func (AllowAll) Scope(context.Context, Principal) (Scope, error) {
	return Scope{All: true}, nil
}

// Revalidate returns p unchanged and true: the dev/test implementation has no
// credential set to revoke from, so a principal never expires.
func (AllowAll) Revalidate(p Principal) (Principal, bool) {
	return p, true
}

var (
	_ Authenticator = (*Resolver)(nil)
	_ Authorizer    = (*Resolver)(nil)
	_ Validator     = (*Resolver)(nil)
	_ Authenticator = AllowAll{}
	_ Authorizer    = AllowAll{}
	_ Validator     = AllowAll{}
)
