package authz

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

func monoRef(id string) ResourceRef { return ResourceRef{Kind: model.KindMonitor, ID: id} }

func groupRef(id string) ResourceRef { return ResourceRef{Kind: model.KindGroup, ID: id} }

// dag is the fixture resource graph:
//
//	root
//	├── root-mon (monitor)
//	└── team
//	    ├── team-mon (monitor)
//	    └── deep
//	        ├── deep-mon (monitor)
//	        └── shared (monitor, also a child of other)
//	other
//	└── shared
//	cyc1 ⇄ cyc2 (a malformed cycle; expansion must still terminate)
//
// The fixture deliberately includes a shared child and a cycle so expansion is
// tested for de-duplication and cycle safety, not just depth.
func dag() map[ResourceRef][]ResourceRef {
	return map[ResourceRef][]ResourceRef{
		groupRef("root"):  {groupRef("team"), monoRef("root-mon")},
		groupRef("team"):  {monoRef("team-mon"), groupRef("deep")},
		groupRef("deep"):  {monoRef("deep-mon"), monoRef("shared")},
		groupRef("other"): {monoRef("shared")},
		groupRef("cyc1"):  {groupRef("cyc2")},
		groupRef("cyc2"):  {groupRef("cyc1"), monoRef("cyc-mon")},
	}
}

func dagChildren(d map[ResourceRef][]ResourceRef) Children {
	return func(kind model.ResourceKind, id string) []ResourceRef {
		return d[ResourceRef{Kind: kind, ID: id}]
	}
}

// authorizeRef checks a resource with the permission that belongs to its kind,
// so the test isolates resource scoping from the preset table.
func authorizeRef(r *Resolver, p Principal, ref ResourceRef) error {
	perm := PermMonitorRead
	if ref.Kind == model.KindGroup {
		perm = PermGroupRead
	}
	return r.Authorize(context.Background(), p, perm, ref)
}

func permSet(perms []Permission) map[Permission]bool {
	set := make(map[Permission]bool, len(perms))
	for _, p := range perms {
		set[p] = true
	}
	return set
}

// TestRolePermissionsPresets asserts the exact preset table of §11.2 and that
// no built-in role holds a reserved permission (§11.3).
func TestRolePermissionsPresets(t *testing.T) {
	all := []Permission{
		PermMonitorRead, PermMonitorHistoryRead, PermGroupRead,
		PermIncidentRead, PermIncidentAcknowledge, PermAlertSilence,
		PermWarningsRead,
	}

	for _, tc := range []struct {
		role Role
		want []Permission
	}{
		{RoleAdmin, all},
		{RoleOperator, all},
		{RoleViewer, []Permission{PermMonitorRead, PermMonitorHistoryRead, PermGroupRead, PermIncidentRead, PermWarningsRead}},
		{RoleStatusOnly, []Permission{PermMonitorRead, PermGroupRead}},
		{Role("unknown"), nil},
		{Role(""), nil},
	} {
		t.Run(string(tc.role), func(t *testing.T) {
			got := tc.role.Permissions()
			if !reflect.DeepEqual(permSet(got), permSet(tc.want)) || len(got) != len(tc.want) {
				t.Errorf("%q.Permissions() = %v, want exactly %v", tc.role, got, tc.want)
			}
			for _, p := range got {
				if Reserved(p) {
					t.Errorf("role %q holds reserved permission %q", tc.role, p)
				}
				if !declared[p] {
					t.Errorf("role %q holds undeclared permission %q", tc.role, p)
				}
			}
		})
	}

	// Permissions returns a copy: mutating it must not corrupt the preset.
	admin := RoleAdmin.Permissions()
	admin[0] = "mutated"
	admin = append(admin[:0], PermMonitorManage)
	if !RoleAdmin.grantsPermission(PermMonitorRead) {
		t.Error("mutating the slice returned by Permissions changed the admin preset")
	}
	if RoleAdmin.grantsPermission(PermMonitorManage) {
		t.Error("appending a reserved permission to a returned slice changed the admin preset")
	}
}

func authFixture() *Resolver {
	return NewResolver(ResolverConfig{
		Credentials: []Credential{
			{Name: "alice", Role: RoleAdmin, Secret: "alice-secret"},
			{Name: "bob", Role: RoleViewer, Secret: "bob-secret"},
		},
	})
}

// TestResolverAuthenticate covers exact match, wrong token, empty token and
// multiple credentials, plus the documented duplicate-name behaviour.
func TestResolverAuthenticate(t *testing.T) {
	r := authFixture()

	for _, tc := range []struct {
		name  string
		token string
		want  Principal
		ok    bool
	}{
		{"first credential", "alice-secret", Principal{ID: "alice", Name: "alice", Role: RoleAdmin}, true},
		{"second credential", "bob-secret", Principal{ID: "bob", Name: "bob", Role: RoleViewer}, true},
		{"wrong token", "alice-secrets", Principal{}, false},
		{"empty token", "", Principal{}, false},
		{"prefix", "alice-secre", Principal{}, false},
		{"case variation", "Alice-Secret", Principal{}, false},
		{"trailing space", "alice-secret ", Principal{}, false},
		{"nil resolver token", "anything", Principal{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := r.Authenticate(tc.token)
			if ok != tc.ok || got != tc.want {
				t.Errorf("Authenticate(%q) = (%+v, %v), want (%+v, %v)", tc.token, got, ok, tc.want, tc.ok)
			}
		})
	}

	var nilResolver *Resolver
	if _, ok := nilResolver.Authenticate("anything"); ok {
		t.Error("nil *Resolver authenticated a token")
	}
	if _, ok := nilResolver.Authenticate(""); ok {
		t.Error("nil *Resolver authenticated an empty token")
	}

	// Duplicate names: loader rejects them (access.duplicate_token); if one
	// reaches the resolver, the last credential replaces the first completely.
	dup := NewResolver(ResolverConfig{Credentials: []Credential{
		{Name: "dup", Role: RoleViewer, Secret: "first"},
		{Name: "dup", Role: RoleAdmin, Secret: "second"},
	}})
	if _, ok := dup.Authenticate("first"); ok {
		t.Error("duplicate credential: the earlier secret still authenticates")
	}
	p, ok := dup.Authenticate("second")
	if !ok || p.Role != RoleAdmin {
		t.Errorf("duplicate credential: got (%+v, %v), want the last credential (admin)", p, ok)
	}
}

// TestGroupGrantExpansion asserts grant semantics: descendants are included
// transitively, monitors are leaves, access never travels upward, shared
// children are listed once, unknown resources contribute no invented
// descendants, and cycles terminate.
func TestGroupGrantExpansion(t *testing.T) {
	children := dagChildren(dag())
	creds := []Credential{
		{Name: "root", Role: RoleOperator, Grants: []Grant{{Type: GrantGroup, ID: "root"}}},
		{Name: "deep", Role: RoleOperator, Grants: []Grant{{Type: GrantGroup, ID: "deep"}}},
		{Name: "other", Role: RoleOperator, Grants: []Grant{{Type: GrantGroup, ID: "other"}}},
		{Name: "monitor", Role: RoleOperator, Grants: []Grant{{Type: GrantResource, Kind: model.KindMonitor, ID: "team-mon"}}},
		{Name: "directgroup", Role: RoleOperator, Grants: []Grant{{Type: GrantResource, Kind: model.KindGroup, ID: "team"}}},
		{Name: "mixed", Role: RoleOperator, Grants: []Grant{
			{Type: GrantGroup, ID: "root"},
			{Type: GrantResource, Kind: model.KindMonitor, ID: "root-mon"},
			{Type: GrantResource, Kind: model.KindGroup, ID: "team"},
		}},
		{Name: "unknown", Role: RoleOperator, Grants: []Grant{{Type: GrantGroup, ID: "missing"}}},
		{Name: "cyc", Role: RoleOperator, Grants: []Grant{{Type: GrantGroup, ID: "cyc1"}}},
		{Name: "badkind", Role: RoleOperator, Grants: []Grant{{Type: GrantResource, Kind: model.ResourceKind("probe"), ID: "p1"}}},
	}
	r := NewResolver(ResolverConfig{Credentials: creds, Children: children})

	for _, tc := range []struct {
		name   string
		user   string
		seen   []ResourceRef
		hidden []ResourceRef
	}{
		{
			name: "group grant descends two levels",
			user: "root",
			seen: []ResourceRef{
				groupRef("root"), groupRef("team"), groupRef("deep"),
				monoRef("root-mon"), monoRef("team-mon"), monoRef("deep-mon"), monoRef("shared"),
			},
			hidden: []ResourceRef{groupRef("other"), monoRef("other-mon"), monoRef("elsewhere")},
		},
		{
			name:   "nested group grant",
			user:   "deep",
			seen:   []ResourceRef{groupRef("deep"), monoRef("deep-mon"), monoRef("shared")},
			hidden: []ResourceRef{groupRef("team"), monoRef("team-mon")},
		},
		{
			name:   "shared child is visible from either parent",
			user:   "other",
			seen:   []ResourceRef{groupRef("other"), monoRef("shared")},
			hidden: []ResourceRef{monoRef("deep-mon"), groupRef("deep")},
		},
		{
			name:   "monitor grant does not see its parent group",
			user:   "monitor",
			seen:   []ResourceRef{monoRef("team-mon")},
			hidden: []ResourceRef{groupRef("team"), groupRef("root"), monoRef("root-mon")},
		},
		{
			name:   "direct group grant does not descend",
			user:   "directgroup",
			seen:   []ResourceRef{groupRef("team")},
			hidden: []ResourceRef{monoRef("team-mon"), groupRef("deep"), monoRef("deep-mon"), groupRef("root"), monoRef("root-mon")},
		},
		{
			name: "mixed group and direct grants",
			user: "mixed",
			seen: []ResourceRef{
				groupRef("root"), groupRef("team"), groupRef("deep"),
				monoRef("root-mon"), monoRef("team-mon"), monoRef("deep-mon"), monoRef("shared"),
			},
			hidden: []ResourceRef{groupRef("other"), monoRef("other-mon"), monoRef("elsewhere")},
		},
		{
			name:   "unknown group id yields only itself",
			user:   "unknown",
			seen:   []ResourceRef{groupRef("missing")},
			hidden: []ResourceRef{groupRef("root"), monoRef("root-mon")},
		},
		{
			name:   "cycle terminates and covers its members",
			user:   "cyc",
			seen:   []ResourceRef{groupRef("cyc1"), groupRef("cyc2"), monoRef("cyc-mon")},
			hidden: []ResourceRef{groupRef("root")},
		},
		{
			name:   "unknown grant kind grants nothing",
			user:   "badkind",
			seen:   nil,
			hidden: []ResourceRef{{Kind: model.ResourceKind("probe"), ID: "p1"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := Principal{ID: tc.user, Name: tc.user, Role: RoleOperator}
			for _, ref := range tc.seen {
				if err := authorizeRef(r, p, ref); err != nil {
					t.Errorf("%s cannot see granted resource %+v: %v", tc.user, ref, err)
				}
			}
			for _, ref := range tc.hidden {
				if err := authorizeRef(r, p, ref); !errors.Is(err, ErrDenied) {
					t.Errorf("%s sees resource it was not granted %+v: got %v, want ErrDenied", tc.user, ref, err)
				}
			}
		})
	}

	// A descendant granted both directly and through a group grant is one
	// resource, not two: the expanded set has exactly the seven members of the
	// root subtree (root, team, deep, root-mon, team-mon, deep-mon, shared).
	// Duplicated expansion would inflate this count even though a set hides it
	// from Contains.
	if got := len(r.grants["mixed"]); got != 7 {
		t.Errorf("mixed expansion has %d members, want 7 (no double-counted descendant)", got)
	}

	// Children == nil: grants do not expand, a group grant is only itself.
	noDAG := NewResolver(ResolverConfig{Credentials: []Credential{
		{Name: "nochildren", Role: RoleOperator, Grants: []Grant{{Type: GrantGroup, ID: "root"}}},
	}})
	p := Principal{ID: "nochildren", Role: RoleOperator}
	if err := authorizeRef(noDAG, p, groupRef("root")); err != nil {
		t.Errorf("group grant without a DAG cannot see the group itself: %v", err)
	}
	if err := authorizeRef(noDAG, p, monoRef("root-mon")); !errors.Is(err, ErrDenied) {
		t.Errorf("group grant expanded without a Children function: got %v, want ErrDenied", err)
	}
}

func authorizeFixture() *Resolver {
	published := map[ResourceRef]bool{
		groupRef("root"):     true,
		groupRef("team"):     true,
		groupRef("deep"):     true,
		monoRef("root-mon"):  true,
		monoRef("team-mon"):  true,
		monoRef("elsewhere"): true, // published but not granted to anyone
	}
	// The fixture uses the credential name as its secret, so tests can obtain
	// a Principal with r.Authenticate(name).
	cred := func(name string, role Role, grants ...Grant) Credential {
		return Credential{Name: name, Role: role, Secret: name, Grants: grants}
	}
	return NewResolver(ResolverConfig{
		PublicStatus: true,
		Children:     dagChildren(dag()),
		Published:    published,
		Credentials: []Credential{
			cred("admin", RoleAdmin),
			cred("op", RoleOperator, Grant{Type: GrantGroup, ID: "root"}),
			cred("op-empty", RoleOperator),
			cred("viewer", RoleViewer, Grant{Type: GrantGroup, ID: "root"}),
			cred("status", RoleStatusOnly, Grant{Type: GrantGroup, ID: "root"}),
			cred("status-empty", RoleStatusOnly),
			cred("weird", Role("weird"), Grant{Type: GrantGroup, ID: "root"}),
		},
	})
}

// TestResolverAuthorize asserts the five-step order and the role/scope matrix:
// admin sees everything, operator needs grants, empty grants see nothing,
// status-only additionally needs published, and reserved permissions always win.
func TestResolverAuthorize(t *testing.T) {
	r := authorizeFixture()
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		p    Principal
		perm Permission
		res  ResourceRef
		want error // nil for allow, otherwise errors.Is target
	}{
		{"admin reads any monitor", Principal{ID: "admin", Role: RoleAdmin}, PermMonitorRead, monoRef("elsewhere"), nil},
		{"admin reads any group", Principal{ID: "admin", Role: RoleAdmin}, PermGroupRead, groupRef("other"), nil},
		{"admin acknowledges anything", Principal{ID: "admin", Role: RoleAdmin}, PermIncidentAcknowledge, monoRef("elsewhere"), nil},
		{"admin route-level", Principal{ID: "admin", Role: RoleAdmin}, PermAlertSilence, ResourceRef{}, nil},

		{"operator granted monitor", Principal{ID: "op", Role: RoleOperator}, PermMonitorRead, monoRef("team-mon"), nil},
		{"operator ungranted monitor", Principal{ID: "op", Role: RoleOperator}, PermMonitorRead, monoRef("elsewhere"), ErrDenied},
		{"operator granted group", Principal{ID: "op", Role: RoleOperator}, PermGroupRead, groupRef("deep"), nil},
		{"operator empty grants visible route-level", Principal{ID: "op-empty", Role: RoleOperator}, PermMonitorRead, ResourceRef{}, nil},
		{"operator empty grants no resource", Principal{ID: "op-empty", Role: RoleOperator}, PermMonitorRead, monoRef("root-mon"), ErrDenied},
		{"operator empty grants cannot acknowledge resource", Principal{ID: "op-empty", Role: RoleOperator}, PermIncidentAcknowledge, monoRef("root-mon"), ErrDenied},

		{"viewer reads granted monitor", Principal{ID: "viewer", Role: RoleViewer}, PermMonitorRead, monoRef("root-mon"), nil},
		{"viewer reads granted history", Principal{ID: "viewer", Role: RoleViewer}, PermMonitorHistoryRead, monoRef("deep-mon"), nil},
		{"viewer cannot acknowledge", Principal{ID: "viewer", Role: RoleViewer}, PermIncidentAcknowledge, monoRef("root-mon"), ErrDenied},
		{"viewer cannot silence", Principal{ID: "viewer", Role: RoleViewer}, PermAlertSilence, monoRef("root-mon"), ErrDenied},
		{"viewer cannot acknowledge route-level", Principal{ID: "viewer", Role: RoleViewer}, PermIncidentAcknowledge, ResourceRef{}, ErrDenied},
		{"viewer ungranted resource", Principal{ID: "viewer", Role: RoleViewer}, PermMonitorRead, monoRef("elsewhere"), ErrDenied},

		{"status-only published monitor", Principal{ID: "status", Role: RoleStatusOnly}, PermMonitorRead, monoRef("team-mon"), nil},
		{"status-only published group", Principal{ID: "status", Role: RoleStatusOnly}, PermGroupRead, groupRef("deep"), nil},
		{"status-only unpublished grant denied", Principal{ID: "status", Role: RoleStatusOnly}, PermMonitorRead, monoRef("deep-mon"), ErrDenied},
		{"status-only unpublished shared child denied", Principal{ID: "status", Role: RoleStatusOnly}, PermMonitorRead, monoRef("shared"), ErrDenied},
		{"status-only no incident read", Principal{ID: "status", Role: RoleStatusOnly}, PermIncidentRead, monoRef("team-mon"), ErrDenied},
		{"status-only route-level monitor read", Principal{ID: "status", Role: RoleStatusOnly}, PermMonitorRead, ResourceRef{}, nil},
		{"status-only route-level incident read", Principal{ID: "status", Role: RoleStatusOnly}, PermIncidentRead, ResourceRef{}, ErrDenied},
		{"status-only empty grants no resource", Principal{ID: "status-empty", Role: RoleStatusOnly}, PermMonitorRead, monoRef("root-mon"), ErrDenied},

		{"unknown role denied", Principal{ID: "weird", Role: Role("weird")}, PermMonitorRead, ResourceRef{}, ErrDenied},
		{"zero principal denied", Principal{}, PermMonitorRead, ResourceRef{}, ErrDenied},
		{"zero principal denied on resource", Principal{}, PermMonitorRead, monoRef("root-mon"), ErrDenied},
		{"unknown permission denied", Principal{ID: "admin", Role: RoleAdmin}, Permission("monitor.typo"), ResourceRef{}, ErrDenied},
		{"empty permission denied", Principal{ID: "admin", Role: RoleAdmin}, "", ResourceRef{}, ErrDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := r.Authorize(ctx, tc.p, tc.perm, tc.res)
			if tc.want == nil {
				if err != nil {
					t.Errorf("Authorize(%q, %q, %+v) = %v, want nil", tc.p.ID, tc.perm, tc.res, err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("Authorize(%q, %q, %+v) = %v, want %v", tc.p.ID, tc.perm, tc.res, err, tc.want)
			}
			// A denial must not identify the resource (§11.4).
			if err != nil && tc.res.ID != "" && strings.Contains(err.Error(), tc.res.ID) {
				t.Errorf("denial discloses resource identity %q: %v", tc.res.ID, err)
			}
		})
	}

	// Reserved permissions win before every other rule, even for the zero
	// principal and the zero resource (§11.3).
	for _, perm := range reservedPermissions {
		if err := r.Authorize(ctx, Principal{}, perm, ResourceRef{}); !errors.Is(err, ErrReservedPermission) {
			t.Errorf("reserved %q: got %v, want ErrReservedPermission", perm, err)
		}
	}
}

// TestScope asserts admin/status-only/regular visibility, the copy contract and
// Contains on zero values.
func TestScope(t *testing.T) {
	r := authorizeFixture()
	ctx := context.Background()

	admin, _ := r.Authenticate("admin")
	s, err := r.Scope(ctx, admin)
	if err != nil || !s.All || s.StatusOnly {
		t.Fatalf("admin Scope = %+v, %v; want All only", s, err)
	}
	if !s.Contains(model.KindMonitor, "anything") {
		t.Error("admin Scope does not contain an arbitrary monitor")
	}

	viewer, _ := r.Authenticate("viewer")
	s, _ = r.Scope(ctx, viewer)
	if s.All || s.StatusOnly {
		t.Errorf("viewer Scope flags = %+v, want neither All nor StatusOnly", s)
	}
	for _, ref := range []ResourceRef{groupRef("root"), groupRef("team"), groupRef("deep"), monoRef("root-mon"), monoRef("team-mon"), monoRef("deep-mon"), monoRef("shared")} {
		if !s.Contains(ref.Kind, ref.ID) {
			t.Errorf("viewer Scope missing granted resource %+v", ref)
		}
	}
	if s.Contains(model.KindMonitor, "elsewhere") {
		t.Error("viewer Scope contains an ungranted resource")
	}
	if s.Contains(model.KindMonitor, "") || s.Contains("", "root-mon") || s.Contains("", "") {
		t.Error("Scope.Contains accepted a missing kind or id")
	}

	status, _ := r.Authenticate("status")
	s, _ = r.Scope(ctx, status)
	if !s.StatusOnly {
		t.Error("status-only Scope lacks the StatusOnly flag")
	}
	for _, ref := range []ResourceRef{groupRef("root"), groupRef("team"), groupRef("deep"), monoRef("root-mon"), monoRef("team-mon")} {
		if !s.Contains(ref.Kind, ref.ID) {
			t.Errorf("status-only Scope missing published grant %+v", ref)
		}
	}
	for _, ref := range []ResourceRef{monoRef("deep-mon"), monoRef("shared")} {
		if s.Contains(ref.Kind, ref.ID) {
			t.Errorf("status-only Scope contains unpublished grant %+v", ref)
		}
	}

	// Scope returns a copy: mutating it cannot widen a later check.
	s.Resources[monoRef("injected")] = true
	if err := r.Authorize(ctx, viewer, PermMonitorRead, monoRef("injected")); !errors.Is(err, ErrDenied) {
		t.Errorf("mutating a returned Scope widened access: got %v, want ErrDenied", err)
	}
	if again, _ := r.Scope(ctx, viewer); again.Contains(model.KindMonitor, "injected") {
		t.Error("mutating a returned Scope changed the resolver's grant set")
	}

	// Zero principal, unknown role and nil resolver see nothing.
	for _, p := range []Principal{{}, {ID: "weird", Role: Role("weird")}} {
		s, err := r.Scope(ctx, p)
		if err != nil || s.All || s.StatusOnly || len(s.Resources) != 0 {
			t.Errorf("Scope(%+v) = %+v, %v; want empty", p, s, err)
		}
	}

	var nilResolver *Resolver
	if s, err := nilResolver.Scope(ctx, admin); err != nil || s.All || len(s.Resources) != 0 {
		t.Errorf("nil resolver Scope = %+v, %v; want empty, nil", s, err)
	}

	if !r.PublicStatusEnabled() {
		t.Error("PublicStatusEnabled() = false, want true")
	}
	if NewResolver(ResolverConfig{}).PublicStatusEnabled() {
		t.Error("PublicStatusEnabled() = true for the zero config")
	}
	var disabled *Resolver
	if disabled.PublicStatusEnabled() {
		t.Error("nil resolver reports public status enabled")
	}
}

// TestAllowAll asserts the dev/test implementation grants every declared
// permission but never a reserved one, and always authenticates the dev admin.
func TestAllowAll(t *testing.T) {
	var a AllowAll
	ctx := context.Background()

	p, ok := a.Authenticate("")
	if !ok || p != (Principal{ID: "dev", Name: "dev", Role: RoleAdmin}) {
		t.Errorf("AllowAll.Authenticate = (%+v, %v), want dev admin, true", p, ok)
	}
	for _, perm := range declaredPermissions {
		if err := a.Authorize(ctx, Principal{}, perm, monoRef("anything")); err != nil {
			t.Errorf("AllowAll denied declared permission %q: %v", perm, err)
		}
	}
	for _, perm := range reservedPermissions {
		if err := a.Authorize(ctx, Principal{}, perm, ResourceRef{}); !errors.Is(err, ErrReservedPermission) {
			t.Errorf("AllowAll reserved %q = %v, want ErrReservedPermission", perm, err)
		}
	}
	for _, perm := range []Permission{"", "monitor.typo"} {
		if err := a.Authorize(ctx, Principal{}, perm, ResourceRef{}); !errors.Is(err, ErrDenied) {
			t.Errorf("AllowAll undeclared %q = %v, want ErrDenied", perm, err)
		}
	}
	s, err := a.Scope(ctx, Principal{})
	if err != nil || !s.All {
		t.Errorf("AllowAll.Scope = %+v, %v; want Scope{All:true}", s, err)
	}
}
