package authz_test

// Independent Phase 6 verification (tester). It deliberately builds its own
// fixtures instead of reusing the phase6_test.go helpers: these tests ask
// whether the implementation satisfies the frozen decisions, not whether it
// agrees with itself.

import (
	"context"
	"errors"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

func sortedPerms(in []authz.Permission) []string {
	out := make([]string, 0, len(in))
	for _, p := range in {
		out = append(out, string(p))
	}
	sort.Strings(out)
	return out
}

// TestPhase6VerifyRolePresetExact pins each built-in role's permission set to
// the plan's table, by equality rather than containment: an extra permission is
// as much a defect as a missing one.
func TestPhase6VerifyRolePresetExact(t *testing.T) {
	want := map[authz.Role][]string{
		authz.RoleAdmin: {"alert.silence", "group.read", "incident.acknowledge",
			"incident.read", "monitor.history.read", "monitor.read", "warnings.read"},
		authz.RoleOperator: {"alert.silence", "group.read", "incident.acknowledge",
			"incident.read", "monitor.history.read", "monitor.read", "warnings.read"},
		authz.RoleViewer:     {"group.read", "incident.read", "monitor.history.read", "monitor.read", "warnings.read"},
		authz.RoleStatusOnly: {"group.read", "monitor.read"},
	}
	for role, exp := range want {
		t.Run(string(role), func(t *testing.T) {
			got := sortedPerms(role.Permissions())
			if !reflect.DeepEqual(got, exp) {
				t.Fatalf("%s permissions = %v, want %v", role, got, exp)
			}
			for _, p := range role.Permissions() {
				if authz.Reserved(p) {
					t.Errorf("%s preset contains reserved permission %q", role, p)
				}
			}
		})
	}
	if got := authz.Role("owner").Permissions(); got != nil {
		t.Errorf("unknown role Permissions() = %v, want nil", got)
	}
	// The preset copy must not be a live window into the internal table.
	got := authz.RoleViewer.Permissions()
	got[0] = authz.PermAccessManage
	if again := authz.RoleViewer.Permissions(); again[0] == authz.PermAccessManage {
		t.Fatal("Permissions() returned the internal slice; a caller can mutate the preset")
	}
}

// TestPhase6VerifyAuthorizeMatrix exercises every declared permission against
// every role, plus a permission outside every preset, a reserved permission,
// the zero principal and resource scoping.
func TestPhase6VerifyAuthorizeMatrix(t *testing.T) {
	published := map[authz.ResourceRef]bool{
		{Kind: model.KindGroup, ID: "g"}:    true,
		{Kind: model.KindMonitor, ID: "m1"}: true,
		{Kind: model.KindMonitor, ID: "m2"}: true,
	}
	children := func(kind model.ResourceKind, id string) []authz.ResourceRef {
		if kind == model.KindGroup && id == "g" {
			return []authz.ResourceRef{
				{Kind: model.KindMonitor, ID: "m1"},
				{Kind: model.KindMonitor, ID: "m2"},
			}
		}
		return nil
	}
	creds := []authz.Credential{
		{Name: "admin", Role: authz.RoleAdmin, Secret: "a"},
		{Name: "operator", Role: authz.RoleOperator, Secret: "o",
			Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "g"}}},
		{Name: "viewer", Role: authz.RoleViewer, Secret: "v",
			Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "g"}}},
		{Name: "status", Role: authz.RoleStatusOnly, Secret: "s",
			Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "g"}}},
	}
	res := authz.NewResolver(authz.ResolverConfig{
		Credentials: creds, Children: children, Published: published,
	})
	declared := []authz.Permission{
		authz.PermMonitorRead, authz.PermMonitorHistoryRead, authz.PermGroupRead,
		authz.PermIncidentRead, authz.PermIncidentAcknowledge, authz.PermAlertSilence,
		authz.PermWarningsRead,
	}
	reserved := []authz.Permission{
		authz.PermMonitorManage, authz.PermGroupManage,
		authz.PermAccessManage, authz.PermProbeConfigure,
	}

	for _, c := range creds {
		p, ok := res.Authenticate(c.Secret)
		if !ok {
			t.Fatalf("Authenticate(%q) failed for %s", c.Secret, c.Name)
		}
		preset := map[authz.Permission]bool{}
		for _, perm := range c.Role.Permissions() {
			preset[perm] = true
		}
		for _, perm := range declared {
			err := res.Authorize(context.Background(), p, perm, authz.ResourceRef{})
			if preset[perm] && err != nil {
				t.Errorf("%s zero-resource %s = %v, want nil", c.Name, perm, err)
			}
			if !preset[perm] && !errors.Is(err, authz.ErrDenied) {
				t.Errorf("%s outside-preset %s = %v, want ErrDenied", c.Name, perm, err)
			}
		}
		for _, perm := range reserved {
			err := res.Authorize(context.Background(), p, perm, authz.ResourceRef{})
			if !errors.Is(err, authz.ErrReservedPermission) {
				t.Errorf("%s reserved %s = %v, want ErrReservedPermission", c.Name, perm, err)
			}
		}
		if err := res.Authorize(context.Background(), p, authz.Permission("monitor.delete"), authz.ResourceRef{}); !errors.Is(err, authz.ErrDenied) {
			t.Errorf("%s unknown permission = %v, want ErrDenied", c.Name, err)
		}
	}

	admin, _ := res.Authenticate("a")
	if err := res.Authorize(context.Background(), admin, authz.PermMonitorRead,
		authz.ResourceRef{Kind: model.KindMonitor, ID: "not-granted"}); err != nil {
		t.Errorf("admin arbitrary resource = %v, want nil", err)
	}
	viewer, _ := res.Authenticate("v")
	// m1 is a descendant of the group grant.
	if err := res.Authorize(context.Background(), viewer, authz.PermMonitorRead,
		authz.ResourceRef{Kind: model.KindMonitor, ID: "m1"}); err != nil {
		t.Errorf("viewer granted descendant = %v, want nil", err)
	}
	if err := res.Authorize(context.Background(), viewer, authz.PermMonitorRead,
		authz.ResourceRef{Kind: model.KindMonitor, ID: "outside"}); !errors.Is(err, authz.ErrDenied) {
		t.Errorf("viewer ungranted resource = %v, want ErrDenied", err)
	}
	if err := res.Authorize(context.Background(), viewer, authz.PermAlertSilence,
		authz.ResourceRef{Kind: model.KindMonitor, ID: "m1"}); !errors.Is(err, authz.ErrDenied) {
		t.Errorf("viewer alert.silence = %v, want ErrDenied (permission before scope)", err)
	}
	if err := res.Authorize(context.Background(), authz.Principal{}, authz.PermMonitorRead, authz.ResourceRef{}); !errors.Is(err, authz.ErrDenied) {
		t.Errorf("zero principal = %v, want ErrDenied", err)
	}

	// status-only requires the resource to be published in addition to the
	// grant. Remove m1 from the published set with an otherwise identical
	// resolver and confirm the same grant now denies it.
	unpublished := authz.NewResolver(authz.ResolverConfig{
		Credentials: creds, Children: children,
		Published: map[authz.ResourceRef]bool{
			{Kind: model.KindGroup, ID: "g"}:    true,
			{Kind: model.KindMonitor, ID: "m2"}: true,
		},
	})
	status, _ := unpublished.Authenticate("s")
	if err := unpublished.Authorize(context.Background(), status, authz.PermMonitorRead,
		authz.ResourceRef{Kind: model.KindMonitor, ID: "m1"}); !errors.Is(err, authz.ErrDenied) {
		t.Errorf("status-only unpublished granted resource = %v, want ErrDenied", err)
	}
	if err := unpublished.Authorize(context.Background(), status, authz.PermMonitorRead,
		authz.ResourceRef{Kind: model.KindMonitor, ID: "m2"}); err != nil {
		t.Errorf("status-only published granted resource = %v, want nil", err)
	}
	scope, err := unpublished.Scope(context.Background(), status)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	if scope.Contains(model.KindMonitor, "m1") {
		t.Error("status-only Scope contains an unpublished granted monitor")
	}
	if !scope.StatusOnly {
		t.Error("status-only Scope.StatusOnly = false")
	}
}

// TestPhase6VerifyReservedUnassignableAndUnregistrable proves the four reserved
// permissions cannot reach a handler or a built-in role.
func TestPhase6VerifyReservedUnassignableAndUnregistrable(t *testing.T) {
	reserved := []authz.Permission{
		authz.PermMonitorManage, authz.PermGroupManage,
		authz.PermAccessManage, authz.PermProbeConfigure,
	}
	for _, perm := range reserved {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Router accepted reserved permission %q", perm)
				}
			}()
			authz.NewRouter(authz.AllowAll{}).HandleFunc("/x",
				func(w http.ResponseWriter, r *http.Request) {}, perm)
		}()
	}
	for _, role := range []authz.Role{authz.RoleAdmin, authz.RoleOperator, authz.RoleViewer, authz.RoleStatusOnly} {
		for _, perm := range role.Permissions() {
			if authz.Reserved(perm) {
				t.Errorf("role %s holds reserved permission %q", role, perm)
			}
		}
	}
	var aa authz.AllowAll
	for _, perm := range reserved {
		if err := aa.Authorize(context.Background(), authz.Principal{ID: "dev"}, perm, authz.ResourceRef{}); !errors.Is(err, authz.ErrReservedPermission) {
			t.Errorf("AllowAll reserved %q = %v, want ErrReservedPermission", perm, err)
		}
	}

	// The configuration grammar has no permission-assignment field: a reserved
	// permission used as a role is an unknown role, not an assignment.
	dir := t.TempDir()
	write := func(body string) string {
		t.Helper()
		path := dir + "/risu.yaml"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cfg, diags := config.Load(write("risu:\n  name: p\nmonitors:\n  - id: m\n    type: tcp\n    target: 127.0.0.1\n    port: 80\naccess:\n  tokens:\n    - name: x\n      role: monitor.manage\n      token: t\n      grants:\n        - kind: monitor\n          id: m\n"), config.Options{})
	if cfg != nil && !diags.HasErrors() {
		t.Fatal("configuration with reserved permission as a role was accepted")
	}
	found := false
	for _, d := range diags.Errors {
		if d.ID == config.ErrAccessUnknownRole {
			found = true
		}
	}
	if !found {
		t.Errorf("diagnostics = %+v, want access.unknown_role", diags.Errors)
	}
}

// TestPhase6VerifyAuthenticateProperties covers the constant-time comparison
// path by behaviour: only an exact, non-empty token authenticates, and the
// matching credential's position is irrelevant. Length is documented as not
// secret; no timing measurement is attempted.
func TestPhase6VerifyAuthenticateProperties(t *testing.T) {
	children := func(model.ResourceKind, string) []authz.ResourceRef { return nil }
	res := authz.NewResolver(authz.ResolverConfig{
		Credentials: []authz.Credential{
			{Name: "first", Role: authz.RoleAdmin, Secret: "token-first"},
			{Name: "mid", Role: authz.RoleAdmin, Secret: "token-mid"},
			{Name: "last", Role: authz.RoleAdmin, Secret: "token-last"},
			{Name: "empty", Role: authz.RoleAdmin, Secret: ""},
		},
		Children: children,
	})
	for _, token := range []string{"token-first", "token-mid", "token-last"} {
		p, ok := res.Authenticate(token)
		if !ok || p.ID == "" || p.Role != authz.RoleAdmin {
			t.Errorf("Authenticate(%q) = (%+v, %v), want a principal", token, p, ok)
		}
	}
	for _, token := range []string{
		"", "token-firs", "token-first ", " token-first", "TOKEN-FIRST",
		"tokenfirst", "token-first\x00", "token-mid ", "token-las",
	} {
		if p, ok := res.Authenticate(token); ok {
			t.Errorf("Authenticate(%q) authenticated as %+v; want rejection", token, p)
		}
	}
	if _, ok := res.Authenticate("anything"); ok {
		t.Error("empty-secret credential authenticated")
	}
	// The loop must compare every credential: a near-miss of equal length to
	// the last credential must not match an earlier one.
	if _, ok := res.Authenticate("token-lAst"); ok {
		t.Error("equal-length near-miss authenticated")
	}
}

// TestPhase6VerifyScopeIsCopy makes sure a caller cannot widen its own scope by
// mutating the returned map.
func TestPhase6VerifyScopeIsCopy(t *testing.T) {
	res := authz.NewResolver(authz.ResolverConfig{
		Credentials: []authz.Credential{{Name: "v", Role: authz.RoleViewer, Secret: "v",
			Grants: []authz.Grant{{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "m"}}}},
	})
	p, _ := res.Authenticate("v")
	s1, err := res.Scope(context.Background(), p)
	if err != nil {
		t.Fatalf("Scope: %v", err)
	}
	s1.Resources[authz.ResourceRef{Kind: model.KindMonitor, ID: "injected"}] = true
	s2, _ := res.Scope(context.Background(), p)
	if s2.Contains(model.KindMonitor, "injected") {
		t.Error("mutating Scope.Resources widened a later Scope")
	}
	if !strings.EqualFold(string(p.Role), "viewer") {
		t.Errorf("principal role = %q", p.Role)
	}
}
