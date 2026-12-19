package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// fakeWarnings is a WarningsProvider serving a fixed list and counting reads,
// so a test can tell a denied request from a served one.
type fakeWarnings struct {
	mu    sync.Mutex
	calls int
	list  []config.Diagnostic
}

func (f *fakeWarnings) Warnings() []config.Diagnostic {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return append([]config.Diagnostic(nil), f.list...)
}

func (f *fakeWarnings) callsMade() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// resourcesResolver is a real resolver over the Phase 6 snapshot fixture. It
// provides one principal per route tier and two scoped viewers:
//
//   - admin sees everything;
//   - viewer holds a group grant on db and therefore sees db-a and db-b;
//   - bob is status-only with the same db grant, so db-b stays invisible;
//   - lone holds only a direct monitor grant on api.
func resourcesResolver() *authz.Resolver {
	return authz.NewResolver(authz.ResolverConfig{
		Credentials: []authz.Credential{
			{Name: "admin", Role: authz.RoleAdmin, Secret: "admin-token"},
			{Name: "viewer", Role: authz.RoleViewer, Secret: "viewer-token",
				Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "db"}}},
			{Name: "bob", Role: authz.RoleStatusOnly, Secret: "bob-token",
				Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "db"}}},
			{Name: "lone", Role: authz.RoleViewer, Secret: "lone-token",
				Grants: []authz.Grant{{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "api"}}},
		},
		Children:  phase6Children,
		Published: phase6Published(),
	})
}

func resourcesServer(t *testing.T, res *authz.Resolver, warnings WarningsProvider) *Server {
	t.Helper()
	return New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    res,
		Authenticator: res,
		Access:        res,
		Warnings:      warnings,
		Log:           discardLogger(),
	})
}

// TestResourceRouteTiers covers the route-level permission gate (§11.3): admin
// and viewer hold every read permission and are served; a status-only principal
// holds monitor.read and group.read but not warnings.read, so every resource
// route works and /warnings is denied.
func TestResourceRouteTiers(t *testing.T) {
	warnings := &fakeWarnings{}
	srv := resourcesServer(t, resourcesResolver(), warnings)

	all := []string{
		"/api/v1/monitors",
		"/api/v1/monitors/db-a",
		"/api/v1/groups",
		"/api/v1/groups/db",
		"/api/v1/warnings",
	}
	statusOnly := []string{
		"/api/v1/monitors",
		"/api/v1/monitors/db-a",
		"/api/v1/groups",
		"/api/v1/groups/db",
	}

	t.Run("admin", func(t *testing.T) {
		for _, path := range all {
			status, body, _ := phase6Do(t, srv, http.MethodGet, path, "admin-token", "")
			if status != http.StatusOK {
				t.Errorf("GET %s as admin = %d, want 200; body=%q", path, status, body)
			}
		}
	})

	t.Run("viewer", func(t *testing.T) {
		for _, path := range all {
			status, body, _ := phase6Do(t, srv, http.MethodGet, path, "viewer-token", "")
			if status != http.StatusOK {
				t.Errorf("GET %s as viewer = %d, want 200; body=%q", path, status, body)
			}
		}
	})

	t.Run("status-only", func(t *testing.T) {
		for _, path := range statusOnly {
			status, body, _ := phase6Do(t, srv, http.MethodGet, path, "bob-token", "")
			if status != http.StatusOK {
				t.Errorf("GET %s as status-only = %d, want 200; body=%q", path, status, body)
			}
		}
	})

	t.Run("status-only denied warnings", func(t *testing.T) {
		before := warnings.callsMade()
		status, body, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/warnings", "bob-token", "")
		if status != http.StatusForbidden {
			t.Fatalf("GET /api/v1/warnings as status-only = %d, want 403; body=%q", status, body)
		}
		if got, want := string(body), "forbidden\n"; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
		if got := warnings.callsMade(); got != before {
			t.Errorf("Warnings was read %d more times for a denied request", got-before)
		}
	})
}

// TestResourceStatusOnlyProjection covers §12.1: a status-only principal sees
// only published resources, and only the reduced field sets.
func TestResourceStatusOnlyProjection(t *testing.T) {
	srv := resourcesServer(t, resourcesResolver(), &fakeWarnings{})

	t.Run("monitor listing", func(t *testing.T) {
		status, body, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/monitors", "bob-token", "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", status, body)
		}
		var doc struct {
			Monitors []map[string]json.RawMessage `json:"monitors"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode: %v; body=%s", err, body)
		}
		if got, want := rowIDs(t, doc.Monitors), []string{"db-a"}; !equalStrings(got, want) {
			t.Errorf("monitor ids = %v, want %v (unpublished db-b and ungranted api/web must be absent)", got, want)
		}
		wantKeys := []string{"enabled", "id", "name", "published", "state"}
		for _, row := range doc.Monitors {
			keys := make([]string, 0, len(row))
			for k := range row {
				keys = append(keys, k)
			}
			sortStrings(keys)
			if !equalStrings(keys, wantKeys) {
				t.Errorf("status-only monitor keys = %v, want %v", keys, wantKeys)
			}
		}
	})

	t.Run("published monitor detail", func(t *testing.T) {
		status, body, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/monitors/db-a", "bob-token", "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", status, body)
		}
		if got, want := objectKeys(t, body), []string{"enabled", "id", "name", "published", "state"}; !equalStrings(got, want) {
			t.Errorf("keys = %v, want %v", got, want)
		}
	})

	t.Run("unpublished monitor detail is unknown", func(t *testing.T) {
		status, body, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/monitors/db-b", "bob-token", "")
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404; body=%q", status, body)
		}
		if got, want := string(body), "unknown resource\n"; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
	})

	t.Run("group listing", func(t *testing.T) {
		status, body, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/groups", "bob-token", "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", status, body)
		}
		var doc struct {
			Groups []map[string]json.RawMessage `json:"groups"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode: %v; body=%s", err, body)
		}
		if got, want := rowIDs(t, doc.Groups), []string{"db"}; !equalStrings(got, want) {
			t.Errorf("group ids = %v, want %v (unpublished site must be absent)", got, want)
		}
		wantKeys := []string{"children", "id", "name", "published", "state", "withheld_children"}
		for _, row := range doc.Groups {
			keys := make([]string, 0, len(row))
			for k := range row {
				keys = append(keys, k)
			}
			sortStrings(keys)
			if !equalStrings(keys, wantKeys) {
				t.Errorf("status-only group keys = %v, want %v", keys, wantKeys)
			}
			var children []string
			if err := json.Unmarshal(row["children"], &children); err != nil {
				t.Fatalf("decode children: %v", err)
			}
			if got, want := children, []string{"db-a"}; !equalStrings(got, want) {
				t.Errorf("children = %v, want %v (db-b is unpublished)", got, want)
			}
			var withheld int
			if err := json.Unmarshal(row["withheld_children"], &withheld); err != nil {
				t.Fatalf("decode withheld_children: %v", err)
			}
			if withheld != 1 {
				t.Errorf("withheld_children = %d, want 1", withheld)
			}
		}
	})

	t.Run("unpublished group detail is unknown", func(t *testing.T) {
		status, body, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/groups/site", "bob-token", "")
		if status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404; body=%q", status, body)
		}
		if got, want := string(body), "unknown resource\n"; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
	})
}

// TestResourceViewerScoping covers §11.4: a listing excludes ungranted
// resources and a detail request for one is a 404, never a 403 that would
// confirm the resource exists.
func TestResourceViewerScoping(t *testing.T) {
	srv := resourcesServer(t, resourcesResolver(), &fakeWarnings{})

	t.Run("listing excludes ungranted", func(t *testing.T) {
		status, body, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/monitors", "lone-token", "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", status, body)
		}
		var doc struct {
			Monitors []map[string]json.RawMessage `json:"monitors"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode: %v; body=%s", err, body)
		}
		if got, want := rowIDs(t, doc.Monitors), []string{"api"}; !equalStrings(got, want) {
			t.Errorf("monitor ids = %v, want %v", got, want)
		}

		status, body, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/groups", "lone-token", "")
		if status != http.StatusOK {
			t.Fatalf("groups status = %d, want 200; body=%q", status, body)
		}
		var groups struct {
			Groups []map[string]json.RawMessage `json:"groups"`
		}
		if err := json.Unmarshal(body, &groups); err != nil {
			t.Fatalf("decode: %v; body=%s", err, body)
		}
		if len(groups.Groups) != 0 {
			t.Errorf("groups = %v, want none (lone holds no group grant)", rowIDs(t, groups.Groups))
		}
	})

	t.Run("detail of ungranted or unknown is 404", func(t *testing.T) {
		for _, path := range []string{"/api/v1/monitors/db-a", "/api/v1/monitors/nope", "/api/v1/groups/db", "/api/v1/groups/nope"} {
			status, body, _ := phase6Do(t, srv, http.MethodGet, path, "lone-token", "")
			if status != http.StatusNotFound {
				t.Errorf("GET %s = %d, want 404; body=%q", path, status, body)
			}
			if got, want := string(body), "unknown resource\n"; got != want {
				t.Errorf("GET %s body = %q, want %q", path, got, want)
			}
		}
	})

	t.Run("viewer sees unpublished granted monitor", func(t *testing.T) {
		status, body, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/monitors/db-b", "viewer-token", "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", status, body)
		}
		var row struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &row); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if row.ID != "db-b" {
			t.Errorf("id = %q, want db-b", row.ID)
		}
	})
}

// TestResourceArraysAreEmptyNotNil pins that every listing encodes an empty
// array rather than null, and that an empty warning list is [] too.
func TestResourceArraysAreEmptyNotNil(t *testing.T) {
	srv := New(Deps{
		Provider:      &fakeProvider{},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Warnings:      &fakeWarnings{},
		Log:           discardLogger(),
	})

	for _, tc := range []struct {
		path string
		key  string
	}{
		{"/api/v1/monitors", "monitors"},
		{"/api/v1/groups", "groups"},
		{"/api/v1/warnings", "warnings"},
	} {
		status, body, _ := get(t, srv, tc.path)
		if status != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200; body=%q", tc.path, status, body)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode %s: %v; body=%s", tc.path, err, body)
		}
		if got, want := string(doc[tc.key]), "[]"; got != want {
			t.Errorf("%s = %s, want []", tc.key, got)
		}
	}
}

// TestWarningsContent covers §4.3: the listing reuses config.Diagnostic's JSON
// shape and reports a suppressed warning, flagged, rather than hiding it. It
// also pins that /warnings is not a resource view: it never reads the snapshot,
// and a scoped principal receives every warning, including one that names no
// resource it can see.
func TestWarningsContent(t *testing.T) {
	warnings := &fakeWarnings{list: []config.Diagnostic{
		{
			ID: "exec.missing_dependency", Severity: config.SeverityWarning,
			Resource: "nag", Path: "monitors[0]",
			Message:    "not found in PATH: /opt/risu/checks/nag.sh",
			Suppressed: true,
		},
		{
			ID: "stale.long_unknown_window", Severity: config.SeverityWarning,
			Resource: "daily", Path: "monitors[1]", Message: "max_age exceeds 24h",
		},
	}}
	provider := &fakeProvider{}
	srv := New(Deps{
		Provider:      provider,
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Warnings:      warnings,
		Log:           discardLogger(),
	})

	status, body, _ := get(t, srv, "/api/v1/warnings")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	if got := provider.callsMade(); got != 0 {
		t.Errorf("Snapshot was called %d times by /warnings, want 0", got)
	}
	var doc struct {
		Warnings []map[string]json.RawMessage `json:"warnings"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode: %v; body=%s", err, body)
	}
	if len(doc.Warnings) != 2 {
		t.Fatalf("warnings = %d, want 2; body=%s", len(doc.Warnings), body)
	}

	first := doc.Warnings[0]
	for _, key := range []string{"id", "severity", "path", "message", "suppressed"} {
		if _, ok := first[key]; !ok {
			t.Errorf("warning is missing %q: %s", key, body)
		}
	}
	var suppressed bool
	if err := json.Unmarshal(first["suppressed"], &suppressed); err != nil {
		t.Fatalf("decode suppressed: %v", err)
	}
	if !suppressed {
		t.Errorf("suppressed = false, want true (a suppressed warning is reported, not hidden)")
	}
	var id string
	if err := json.Unmarshal(first["id"], &id); err != nil {
		t.Fatalf("decode id: %v", err)
	}
	if id != "exec.missing_dependency" {
		t.Errorf("id = %q, want exec.missing_dependency", id)
	}

	t.Run("scoped principal sees warnings unfiltered", func(t *testing.T) {
		res := resourcesResolver()
		scopedProvider := &fakeProvider{}
		scopedWarnings := &fakeWarnings{list: []config.Diagnostic{
			{
				ID: "exec.missing_dependency", Severity: config.SeverityWarning,
				Resource: "unrelated-node", Path: "notifications[0]",
				Message: "not found in PATH: /usr/local/bin/alert",
			},
		}}
		scoped := New(Deps{
			Provider:      scopedProvider,
			Authorizer:    res,
			Authenticator: res,
			Access:        res,
			Warnings:      scopedWarnings,
			Log:           discardLogger(),
		})

		// viewer holds a grant on the db group only; the warning names no
		// visible resource, and must still be served.
		status, body, _ := phase6Do(t, scoped, http.MethodGet, "/api/v1/warnings", "viewer-token", "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", status, body)
		}
		var served struct {
			Warnings []struct {
				ID string `json:"id"`
			} `json:"warnings"`
		}
		if err := json.Unmarshal(body, &served); err != nil {
			t.Fatalf("decode: %v; body=%s", err, body)
		}
		if len(served.Warnings) != 1 || served.Warnings[0].ID != "exec.missing_dependency" {
			t.Errorf("warnings = %s, want the unrelated-node warning unfiltered", body)
		}
		if got := scopedProvider.callsMade(); got != 0 {
			t.Errorf("Snapshot was called %d times by /warnings, want 0", got)
		}
	})
}

// TestWarningsNodeLevelProjection: a node-level warning describes the node, not
// a resource, so the API projection drops the monitor id, file and line and
// pins the fixed configuration path. Ordinary warnings keep their local
// metadata, and the stored diagnostics are not mutated.
func TestWarningsNodeLevelProjection(t *testing.T) {
	warnings := &fakeWarnings{list: []config.Diagnostic{
		{
			ID: config.WarnSourceBindingLoopbackResolver, Severity: config.SeverityWarning,
			Resource: "secret-monitor", Path: "monitors[3].source_address",
			File: "/etc/risu/sekrit.yaml", Line: 42,
			Message:   "a loopback stub discards queries from a non-loopback source",
			NodeLevel: true,
		},
		{
			ID: config.WarnExecMissingDependency, Severity: config.SeverityWarning,
			Resource: "nag", Path: "monitors[0]",
			File: "/etc/risu/risu.yaml", Line: 7,
			Message: "not found in PATH: curl https://test.invalid/hook/example-secret",
		},
	}}
	srv := New(Deps{
		Provider:      &fakeProvider{},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Warnings:      warnings,
		Log:           discardLogger(),
	})

	status, body, _ := get(t, srv, "/api/v1/warnings")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	for _, secret := range []string{"secret-monitor", "sekrit", "monitors[3]", "42", "example-secret", "test.invalid"} {
		if strings.Contains(string(body), secret) {
			t.Errorf("body leaks %q: %s", secret, body)
		}
	}

	var doc struct {
		Warnings []map[string]json.RawMessage `json:"warnings"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode: %v; body=%s", err, body)
	}
	if len(doc.Warnings) != 2 {
		t.Fatalf("warnings = %d, want 2; body=%s", len(doc.Warnings), body)
	}

	nodeLevel := doc.Warnings[0]
	for _, key := range []string{"resource", "file", "line"} {
		if _, ok := nodeLevel[key]; ok {
			t.Errorf("node-level warning carries %q: %s", key, body)
		}
	}
	var path string
	if err := json.Unmarshal(nodeLevel["path"], &path); err != nil {
		t.Fatalf("decode path: %v", err)
	}
	if want := "risu.networking.outbound_source_address"; path != want {
		t.Errorf("path = %q, want the fixed %q", path, want)
	}
	for _, key := range []string{"id", "severity", "message", "suppressed"} {
		if _, ok := nodeLevel[key]; !ok {
			t.Errorf("node-level warning is missing %q: %s", key, body)
		}
	}

	ordinary := doc.Warnings[1]
	if got := string(ordinary["message"]); got != `"a required executable was not found or cannot be executed"` {
		t.Errorf("message = %s, want fixed executable diagnostic", got)
	}
	for _, key := range []string{"resource", "path", "file", "line"} {
		if _, ok := ordinary[key]; !ok {
			t.Errorf("ordinary warning is missing %q: %s", key, body)
		}
	}

	if got := warnings.list[0].Resource; got != "secret-monitor" {
		t.Errorf("stored Resource = %q, want the diagnostic not mutated", got)
	}
	if got := warnings.list[0].File; got != "/etc/risu/sekrit.yaml" {
		t.Errorf("stored File = %q, want the diagnostic not mutated", got)
	}
	if got := warnings.list[0].Line; got != 42 {
		t.Errorf("stored Line = %d, want the diagnostic not mutated", got)
	}
}

// sharedWarnings returns its own slice. The WarningsProvider interface does not
// promise a copy, so the handler must not mutate what it receives.
type sharedWarnings struct{ list []config.Diagnostic }

func (w *sharedWarnings) Warnings() []config.Diagnostic { return w.list }

// TestWarningsDoesNotMutateProviderSlice: a provider may hand back the slice it
// owns. Projecting a node-level warning must copy first, so the stored
// diagnostics keep their local resource, path, file and line after the request.
func TestWarningsDoesNotMutateProviderSlice(t *testing.T) {
	provider := &sharedWarnings{list: []config.Diagnostic{
		{
			ID: config.WarnSourceBindingLoopbackResolver, Severity: config.SeverityWarning,
			Resource: "secret-monitor", Path: "monitors[3].source_address",
			File: "/etc/risu/sekrit.yaml", Line: 42,
			Message:   "a loopback stub discards queries from a non-loopback source",
			NodeLevel: true,
		},
	}}
	srv := New(Deps{
		Provider:      &fakeProvider{},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Warnings:      provider,
		Log:           discardLogger(),
	})

	status, body, _ := get(t, srv, "/api/v1/warnings")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	if !strings.Contains(string(body), "risu.networking.outbound_source_address") {
		t.Errorf("body = %s, want the fixed path", body)
	}
	for _, secret := range []string{"secret-monitor", "sekrit.yaml", "monitors[3]"} {
		if strings.Contains(string(body), secret) {
			t.Errorf("body leaks %q: %s", secret, body)
		}
	}

	d := provider.list[0]
	if d.Resource != "secret-monitor" || d.Path != "monitors[3].source_address" ||
		d.File != "/etc/risu/sekrit.yaml" || d.Line != 42 {
		t.Errorf("provider diagnostic was mutated: %+v", d)
	}
}

// TestWarningsUnavailableWithoutProvider covers the optional Deps: a server
// built without a WarningsProvider answers 503 rather than an empty list that
// would falsely claim a clean configuration. It must not fall back to the
// snapshot either.
func TestWarningsUnavailableWithoutProvider(t *testing.T) {
	provider := &fakeProvider{}
	srv := New(Deps{
		Provider:      provider,
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Log:           discardLogger(),
	})

	status, body, _ := get(t, srv, "/api/v1/warnings")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%q", status, body)
	}
	if got, want := string(body), "warnings unavailable\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if got := provider.callsMade(); got != 0 {
		t.Errorf("Snapshot was called %d times by /warnings, want 0", got)
	}
}

// TestResourcePermissions pins the declared permission set of every new route
// (§11.3, D25). A future permission drift fails here rather than silently
// widening or narrowing access.
func TestResourcePermissions(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		want []authz.Permission
	}{
		{"monitors", "/api/v1/monitors", []authz.Permission{authz.PermMonitorRead}},
		{"monitor detail", "/api/v1/monitors/api", []authz.Permission{authz.PermMonitorRead}},
		{"groups", "/api/v1/groups", []authz.Permission{authz.PermGroupRead}},
		{"group detail", "/api/v1/groups/db", []authz.Permission{authz.PermGroupRead}},
		{"warnings", "/api/v1/warnings", []authz.Permission{authz.PermWarningsRead}},
	} {
		t.Run(tc.name+"/declared set", func(t *testing.T) {
			auth := &recordingAuthz{}
			srv := New(Deps{
				Provider:      &fakeProvider{snap: phase6Snapshot()},
				Authorizer:    auth,
				Authenticator: authz.AllowAll{},
				Access:        authz.AllowAll{},
				Warnings:      &fakeWarnings{},
				Log:           discardLogger(),
			})

			status, body, _ := get(t, srv, tc.path)
			if status != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%q", status, body)
			}
			if got := auth.asked(); !equalPerms(got, tc.want) {
				t.Errorf("permissions checked = %v, want %v", got, tc.want)
			}
		})

		t.Run(tc.name+"/deny by default", func(t *testing.T) {
			provider := &fakeProvider{snap: phase6Snapshot()}
			warnings := &fakeWarnings{}
			srv := New(Deps{
				Provider:      provider,
				Authorizer:    authz.DenyAll{},
				Authenticator: authz.AllowAll{},
				Access:        authz.AllowAll{},
				Warnings:      warnings,
				Log:           discardLogger(),
			})

			status, body, _ := get(t, srv, tc.path)
			if status != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body=%q", status, body)
			}
			if got, want := string(body), "forbidden\n"; got != want {
				t.Errorf("body = %q, want %q", got, want)
			}
			if provider.callsMade() != 0 {
				t.Errorf("Snapshot was called %d times for a denied request", provider.callsMade())
			}
			if warnings.callsMade() != 0 {
				t.Errorf("Warnings was called %d times for a denied request", warnings.callsMade())
			}
		})
	}
}
