package api

// Independent Phase 6 verification (tester). Fixtures are built here, not
// borrowed from phase6_test.go, so a weakened existing test cannot make these
// pass. The tests exercise the real authz.Resolver and, where mutation is
// asserted, a real store.DB.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

var pv6Base = time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)

type pv6Provider struct {
	snap engine.Snapshot
	err  error
}

func (p *pv6Provider) Snapshot(context.Context) (engine.Snapshot, error) {
	return p.snap, p.err
}

func pv6Do(t *testing.T, srv *Server, method, path, token, body string) (int, []byte, http.Header) {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build %s %s: %v", method, path, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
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

// pv6DoHeader sends one request with exact headers (so a present-but-empty
// Authorization header is distinguishable from an absent one).
func pv6DoHeader(t *testing.T, srv *Server, method, path string, headers map[string]string) (int, []byte, http.Header) {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, err := http.NewRequest(method, ts.URL+path, nil)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, path, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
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

// pv6StatusOnly sends a request and returns the status without waiting for the
// body. It is required for a successful /events open, whose body never ends.
func pv6StatusOnly(t *testing.T, srv *Server, method, path string, headers map[string]string) (int, http.Header) {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, err := http.NewRequest(method, ts.URL+path, nil)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, path, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	return resp.StatusCode, resp.Header
}

type pv6State struct {
	Monitors []map[string]json.RawMessage `json:"monitors"`
	Groups   []map[string]json.RawMessage `json:"groups"`
}

func pv6DecodeState(t *testing.T, raw []byte) pv6State {
	t.Helper()
	var doc pv6State
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode state: %v; raw=%s", err, raw)
	}
	return doc
}

func pv6IDs(t *testing.T, rows []map[string]json.RawMessage) []string {
	t.Helper()
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		var id string
		if err := json.Unmarshal(row["id"], &id); err != nil {
			t.Fatalf("decode id: %v", err)
		}
		out = append(out, id)
	}
	return out
}

func pv6Row(t *testing.T, rows []map[string]json.RawMessage, id string) map[string]json.RawMessage {
	t.Helper()
	for _, row := range rows {
		var got string
		_ = json.Unmarshal(row["id"], &got)
		if got == id {
			return row
		}
	}
	t.Fatalf("row %q not found in %v", id, pv6IDs(t, rows))
	return nil
}

func pv6Keys(row map[string]json.RawMessage) []string {
	out := make([]string, 0, len(row))
	for k := range row {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func pv6Int(t *testing.T, row map[string]json.RawMessage, key string) int {
	t.Helper()
	var v int
	if err := json.Unmarshal(row[key], &v); err != nil {
		t.Fatalf("decode %s: %v (raw %s)", key, err, row[key])
	}
	return v
}

func pv6Bool(t *testing.T, row map[string]json.RawMessage, key string) bool {
	t.Helper()
	var v bool
	if err := json.Unmarshal(row[key], &v); err != nil {
		t.Fatalf("decode %s: %v (raw %s)", key, err, row[key])
	}
	return v
}

func pv6Strings(t *testing.T, row map[string]json.RawMessage, key string) []string {
	t.Helper()
	var v []string
	if err := json.Unmarshal(row[key], &v); err != nil {
		t.Fatalf("decode %s: %v (raw %s)", key, err, row[key])
	}
	return v
}

func pv6Weights(t *testing.T, row map[string]json.RawMessage) map[string]int {
	t.Helper()
	var v map[string]int
	if err := json.Unmarshal(row["weights"], &v); err != nil {
		t.Fatalf("decode weights: %v (raw %s)", err, row["weights"])
	}
	return v
}

func pv6HasKey(raw []byte, key string) bool {
	return strings.Contains(string(raw), `"`+key+`"`)
}

func pv6Resolver(creds []authz.Credential, children authz.Children, published map[authz.ResourceRef]bool) *authz.Resolver {
	return authz.NewResolver(authz.ResolverConfig{
		Credentials: creds, Children: children, Published: published,
	})
}

// TestPhase6VerifyBearerTransport covers 401/403 status, bodies and headers,
// the /events-only query token, and the "present header wins" rule.
func TestPhase6VerifyBearerTransport(t *testing.T) {
	children := func(kind model.ResourceKind, id string) []authz.ResourceRef {
		if kind == model.KindGroup && id == "g" {
			return []authz.ResourceRef{{Kind: model.KindMonitor, ID: "m"}}
		}
		return nil
	}
	res := pv6Resolver([]authz.Credential{
		{Name: "admin", Role: authz.RoleAdmin, Secret: "admin-token"},
		{Name: "viewer", Role: authz.RoleViewer, Secret: "viewer-token",
			Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "g"}}},
		{Name: "op", Role: authz.RoleOperator, Secret: "op-token",
			Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "g"}}},
	}, children, nil)
	b := bus.New()
	srv := New(Deps{
		Provider: &pv6Provider{snap: engine.Snapshot{
			GeneratedAt: pv6Base,
			Monitors:    []engine.MonitorView{{ID: "m", Name: "M", State: model.StateUp, Enabled: true}},
			Groups: []engine.GroupView{{ID: "g", Name: "g", State: model.StateUp,
				Policy: model.PolicyAll, Children: []string{"m"}, Weights: map[string]int{"m": 1}}},
		}},
		Authorizer: res, Authenticator: res, Access: res,
		Bus: b, Transitions: &fakeTransitions{}, Log: discardLogger(),
	})

	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"absent", nil, http.StatusUnauthorized},
		{"basic scheme", map[string]string{"Authorization": "Basic abc"}, http.StatusUnauthorized},
		{"bearer without value", map[string]string{"Authorization": "Bearer"}, http.StatusUnauthorized},
		{"bearer empty value", map[string]string{"Authorization": "Bearer "}, http.StatusUnauthorized},
		{"unknown token", map[string]string{"Authorization": "Bearer nope"}, http.StatusUnauthorized},
		{"valid token", map[string]string{"Authorization": "Bearer viewer-token"}, http.StatusOK},
		{"lowercase scheme", map[string]string{"Authorization": "bearer viewer-token"}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body, header := pv6DoHeader(t, srv, http.MethodGet, "/api/v1/state", tc.headers)
			if status != tc.want {
				t.Fatalf("status = %d, want %d; body=%q", status, tc.want, body)
			}
			if tc.want == http.StatusUnauthorized {
				if got := header.Get("WWW-Authenticate"); got != `Bearer realm="risu"` {
					t.Errorf("WWW-Authenticate = %q", got)
				}
				if got := string(body); got != "unauthorized\n" {
					t.Errorf("body = %q, want %q", got, "unauthorized\n")
				}
			}
		})
	}

	// Authenticated but unauthorized is 403, never 401, and carries no challenge.
	status, body, header := pv6Do(t, srv, http.MethodGet, "/api/v1/alerts/silences", "viewer-token", "")
	if status != http.StatusForbidden {
		t.Fatalf("viewer silence listing = %d, want 403; body=%q", status, body)
	}
	if got := string(body); got != "forbidden\n" {
		t.Errorf("403 body = %q, want %q", got, "forbidden\n")
	}
	if got := header.Get("WWW-Authenticate"); got != "" {
		t.Errorf("403 WWW-Authenticate = %q, want absent", got)
	}

	// The query token is accepted only on /events.
	if status, _, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/state?access_token=viewer-token", "", ""); status != http.StatusUnauthorized {
		t.Errorf("state with query token = %d, want 401 (query token is /events only)", status)
	}
	if status, _, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/incidents?access_token=viewer-token", "", ""); status != http.StatusUnauthorized {
		t.Errorf("incidents with query token = %d, want 401", status)
	}

	// /events accepts the query token: EventSource cannot set a header.
	if status, _ := pv6StatusOnly(t, srv, http.MethodGet, "/api/v1/events?access_token=viewer-token", nil); status != http.StatusOK {
		t.Errorf("events with query token = %d, want 200", status)
	}
	// A present Authorization header does not fall back to the query, even when
	// it is empty or names another scheme.
	if status, _ := pv6StatusOnly(t, srv, http.MethodGet, "/api/v1/events?access_token=viewer-token",
		map[string]string{"Authorization": ""}); status != http.StatusUnauthorized {
		t.Errorf("events empty header + valid query = %d, want 401", status)
	}
	if status, _ := pv6StatusOnly(t, srv, http.MethodGet, "/api/v1/events?access_token=viewer-token",
		map[string]string{"Authorization": "Basic abc"}); status != http.StatusUnauthorized {
		t.Errorf("events basic header + valid query = %d, want 401", status)
	}
	if status, _ := pv6StatusOnly(t, srv, http.MethodGet, "/api/v1/events?access_token=viewer-token",
		map[string]string{"Authorization": "Bearer wrong"}); status != http.StatusUnauthorized {
		t.Errorf("events wrong header + valid query = %d, want 401", status)
	}
	if status, _ := pv6StatusOnly(t, srv, http.MethodGet, "/api/v1/events?access_token=wrong", nil); status != http.StatusUnauthorized {
		t.Errorf("events wrong query = %d, want 401", status)
	}
}

// TestPhase6VerifyGrantExpansion covers transitive descent (three levels), a
// shared child, a disabled member, no upward travel and no sibling branch.
func TestPhase6VerifyGrantExpansion(t *testing.T) {
	dag := map[string][]authz.ResourceRef{
		"root":  {{Kind: model.KindGroup, ID: "mid"}, {Kind: model.KindGroup, ID: "other"}},
		"mid":   {{Kind: model.KindGroup, ID: "leaf"}},
		"leaf":  {{Kind: model.KindMonitor, ID: "m1"}, {Kind: model.KindMonitor, ID: "m-shared"}, {Kind: model.KindMonitor, ID: "m-disabled"}},
		"other": {{Kind: model.KindMonitor, ID: "m2"}, {Kind: model.KindMonitor, ID: "m-shared"}},
	}
	children := func(kind model.ResourceKind, id string) []authz.ResourceRef {
		if kind != model.KindGroup {
			return nil
		}
		return dag[id]
	}
	res := pv6Resolver([]authz.Credential{
		{Name: "rootuser", Role: authz.RoleViewer, Secret: "root-token",
			Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "root"}}},
		{Name: "miduser", Role: authz.RoleViewer, Secret: "mid-token",
			Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "mid"}}},
		{Name: "monuser", Role: authz.RoleViewer, Secret: "mon-token",
			Grants: []authz.Grant{{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "m1"}}},
	}, children, nil)

	snap := engine.Snapshot{
		GeneratedAt: pv6Base,
		Monitors: []engine.MonitorView{
			{ID: "m1", Name: "M1", State: model.StateUp, Enabled: true},
			{ID: "m2", Name: "M2", State: model.StateUp, Enabled: true},
			{ID: "m-shared", Name: "Shared", State: model.StateUp, Enabled: true},
			{ID: "m-disabled", Name: "Disabled", State: "", Enabled: false},
		},
		Groups: []engine.GroupView{
			{ID: "root", Name: "root", State: model.StateUp, Policy: model.PolicyAll, Children: []string{"mid", "other"}},
			{ID: "mid", Name: "mid", State: model.StateUp, Policy: model.PolicyAll, Children: []string{"leaf"}},
			{ID: "leaf", Name: "leaf", State: model.StateUp, Policy: model.PolicyAll,
				Children: []string{"m1", "m-shared", "m-disabled"}, Weights: map[string]int{"m1": 1, "m-shared": 1, "m-disabled": 1}},
			{ID: "other", Name: "other", State: model.StateUp, Policy: model.PolicyAll, Children: []string{"m2", "m-shared"}},
		},
	}
	srv := New(Deps{
		Provider:   &pv6Provider{snap: snap},
		Authorizer: res, Authenticator: res, Access: res, Log: discardLogger(),
	})

	status, raw, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/state", "root-token", "")
	if status != http.StatusOK {
		t.Fatalf("root grant = %d; body=%s", status, raw)
	}
	doc := pv6DecodeState(t, raw)
	if got, want := pv6IDs(t, doc.Groups), []string{"root", "mid", "leaf", "other"}; !reflect.DeepEqual(got, want) {
		t.Errorf("root groups = %v, want %v", got, want)
	}
	if got, want := pv6IDs(t, doc.Monitors), []string{"m1", "m2", "m-shared", "m-disabled"}; !reflect.DeepEqual(got, want) {
		t.Errorf("root monitors = %v, want %v", got, want)
	}

	status, raw, _ = pv6Do(t, srv, http.MethodGet, "/api/v1/state", "mid-token", "")
	if status != http.StatusOK {
		t.Fatalf("mid grant = %d; body=%s", status, raw)
	}
	doc = pv6DecodeState(t, raw)
	if got, want := pv6IDs(t, doc.Groups), []string{"mid", "leaf"}; !reflect.DeepEqual(got, want) {
		t.Errorf("mid groups = %v, want %v", got, want)
	}
	// The disabled member is still in the grant: grant scope is not an
	// evaluation question (§11.4).
	if got, want := pv6IDs(t, doc.Monitors), []string{"m1", "m-shared", "m-disabled"}; !reflect.DeepEqual(got, want) {
		t.Errorf("mid monitors = %v, want %v", got, want)
	}
	leaf := pv6Row(t, doc.Groups, "leaf")
	if got, want := pv6Strings(t, leaf, "children"), []string{"m1", "m-shared", "m-disabled"}; !reflect.DeepEqual(got, want) {
		t.Errorf("leaf children = %v, want %v", got, want)
	}
	if got := pv6Int(t, leaf, "withheld_children"); got != 0 {
		t.Errorf("leaf withheld_children = %d, want 0", got)
	}
	for _, forbidden := range []string{"root", "other", "m2"} {
		if strings.Contains(string(raw), `"`+forbidden+`"`) {
			t.Errorf("mid-grant state names the ungranted sibling %q: %s", forbidden, raw)
		}
	}

	status, raw, _ = pv6Do(t, srv, http.MethodGet, "/api/v1/state", "mon-token", "")
	if status != http.StatusOK {
		t.Fatalf("monitor grant = %d; body=%s", status, raw)
	}
	doc = pv6DecodeState(t, raw)
	if got, want := pv6IDs(t, doc.Monitors), []string{"m1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("monitor grant monitors = %v, want %v", got, want)
	}
	if len(doc.Groups) != 0 {
		t.Errorf("monitor grant groups = %v, want none: access never travels upward", pv6IDs(t, doc.Groups))
	}
}

// pv6StaticAccess injects a scope. A group grant descends to every child, so a
// real resolver cannot produce a visible group with a hidden child; the
// projection's withheld branch is exercised directly, as the withdrawal
// arithmetic is a projection contract.
type pv6StaticAccess struct{ scope authz.Scope }

func (a pv6StaticAccess) Scope(context.Context, authz.Principal) (authz.Scope, error) {
	return a.scope, nil
}

// TestPhase6VerifyWithheldArithmetic pins children, withheld count, the four
// state counts, visible-only weights, null sums and weights_complete, including
// every-child-withheld, a dangling child and a direct monitor grant.
func TestPhase6VerifyWithheldArithmetic(t *testing.T) {
	children := func(kind model.ResourceKind, id string) []authz.ResourceRef {
		if kind == model.KindGroup && id == "g" {
			return []authz.ResourceRef{
				{Kind: model.KindMonitor, ID: "va"},
				{Kind: model.KindMonitor, ID: "wb"},
				{Kind: model.KindMonitor, ID: "vc"},
				{Kind: model.KindMonitor, ID: "wd"},
			}
		}
		return nil
	}
	snap := engine.Snapshot{
		GeneratedAt: pv6Base,
		Monitors: []engine.MonitorView{
			{ID: "va", Name: "VA", State: model.StateUp, Enabled: true},
			{ID: "wb", Name: "WB", State: model.StateDown, Enabled: true},
			{ID: "vc", Name: "VC", State: model.StateUnknown, Enabled: true},
			{ID: "wd", Name: "WD", State: model.StateDegraded, Enabled: true},
		},
		Groups: []engine.GroupView{{
			ID: "g", Name: "g", State: model.StateUp, Policy: model.PolicyWeighted,
			Children:        []string{"va", "wb", "vc", "wd", "ghost-child"},
			Weights:         map[string]int{"va": 1, "wb": 2, "vc": 3, "wd": 4, "ghost-child": 5},
			AvailableWeight: 5, UnknownWeight: 3, TotalWeight: 15, DegradedChildren: 1,
		}},
	}
	newReal := func(creds []authz.Credential) *Server {
		res := pv6Resolver(creds, children, nil)
		return New(Deps{Provider: &pv6Provider{snap: snap},
			Authorizer: res, Authenticator: res, Access: res, Log: discardLogger()})
	}
	newStatic := func(scope authz.Scope) *Server {
		return New(Deps{Provider: &pv6Provider{snap: snap},
			Authorizer: authz.AllowAll{}, Authenticator: authz.AllowAll{},
			Access: pv6StaticAccess{scope: scope}, Log: discardLogger()})
	}

	// Mixed visibility: g, va and vc visible. wb, wd and the dangling id are
	// withheld, so sums must be null and weights_complete false.
	srv := newStatic(authz.Scope{Resources: map[authz.ResourceRef]bool{
		{Kind: model.KindGroup, ID: "g"}:    true,
		{Kind: model.KindMonitor, ID: "va"}: true,
		{Kind: model.KindMonitor, ID: "vc"}: true,
	}})
	status, raw, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/state", "x", "")
	if status != http.StatusOK {
		t.Fatalf("mixed = %d; body=%s", status, raw)
	}
	g := pv6Row(t, pv6DecodeState(t, raw).Groups, "g")
	if got, want := pv6Strings(t, g, "children"), []string{"va", "vc"}; !reflect.DeepEqual(got, want) {
		t.Errorf("mixed children = %v, want %v", got, want)
	}
	if got := pv6Int(t, g, "withheld_children"); got != 3 {
		t.Errorf("mixed withheld_children = %d, want 3", got)
	}
	for key, want := range map[string]int{"up_children": 1, "down_children": 0, "unknown_children": 1, "degraded_children": 0} {
		if got := pv6Int(t, g, key); got != want {
			t.Errorf("mixed %s = %d, want %d", key, got, want)
		}
	}
	if got, want := pv6Weights(t, g), map[string]int{"va": 1, "vc": 3}; !reflect.DeepEqual(got, want) {
		t.Errorf("mixed weights = %v, want %v", got, want)
	}
	for _, key := range []string{"available_weight", "unknown_weight", "total_weight"} {
		if got := string(g[key]); got != "null" {
			t.Errorf("mixed %s = %s, want null", key, got)
		}
	}
	if pv6Bool(t, g, "weights_complete") {
		t.Error("mixed weights_complete = true, want false")
	}
	for _, id := range []string{"wb", "wd", "ghost-child"} {
		if strings.Contains(string(raw), `"`+id+`"`) {
			t.Errorf("withheld id %q appears in the document: %s", id, raw)
		}
	}

	// Every child withheld: the group is visible, its child list is empty, and
	// no per-child evidence leaks.
	srv = newStatic(authz.Scope{Resources: map[authz.ResourceRef]bool{
		{Kind: model.KindGroup, ID: "g"}: true,
	}})
	_, raw, _ = pv6Do(t, srv, http.MethodGet, "/api/v1/state", "x", "")
	g = pv6Row(t, pv6DecodeState(t, raw).Groups, "g")
	if got := pv6Strings(t, g, "children"); len(got) != 0 {
		t.Errorf("all-withheld children = %v, want empty", got)
	}
	if got := pv6Int(t, g, "withheld_children"); got != 5 {
		t.Errorf("all-withheld withheld_children = %d, want 5", got)
	}
	for key, want := range map[string]int{"up_children": 0, "down_children": 0, "unknown_children": 0, "degraded_children": 0} {
		if got := pv6Int(t, g, key); got != want {
			t.Errorf("all-withheld %s = %d, want %d", key, got, want)
		}
	}
	if got := pv6Weights(t, g); len(got) != 0 {
		t.Errorf("all-withheld weights = %v, want empty", got)
	}
	for _, key := range []string{"available_weight", "unknown_weight", "total_weight"} {
		if got := string(g[key]); got != "null" {
			t.Errorf("all-withheld %s = %s, want null", key, got)
		}
	}
	if pv6Bool(t, g, "weights_complete") {
		t.Error("all-withheld weights_complete = true, want false")
	}

	// A direct monitor grant reveals the monitor but not its parent group.
	srv = newReal([]authz.Credential{{Name: "direct", Role: authz.RoleViewer, Secret: "direct-token",
		Grants: []authz.Grant{{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "va"}}}})
	_, raw, _ = pv6Do(t, srv, http.MethodGet, "/api/v1/state", "direct-token", "")
	doc := pv6DecodeState(t, raw)
	if got, want := pv6IDs(t, doc.Monitors), []string{"va"}; !reflect.DeepEqual(got, want) {
		t.Errorf("direct monitors = %v, want %v", got, want)
	}
	if len(doc.Groups) != 0 {
		t.Errorf("direct groups = %v, want none", pv6IDs(t, doc.Groups))
	}

	// Full visibility: nothing withheld, sums reported, dangling child shown
	// with the default unit weight (the full document is the engine's own).
	srv = newReal([]authz.Credential{{Name: "admin", Role: authz.RoleAdmin, Secret: "admin-token"}})
	_, raw, _ = pv6Do(t, srv, http.MethodGet, "/api/v1/state", "admin-token", "")
	g = pv6Row(t, pv6DecodeState(t, raw).Groups, "g")
	if got := pv6Int(t, g, "withheld_children"); got != 0 {
		t.Errorf("full withheld_children = %d, want 0", got)
	}
	if got := pv6Int(t, g, "total_weight"); got != 15 {
		t.Errorf("full total_weight = %d, want 15", got)
	}
	if got := pv6Int(t, g, "available_weight"); got != 5 {
		t.Errorf("full available_weight = %d, want 5", got)
	}
	if got := pv6Int(t, g, "unknown_weight"); got != 3 {
		t.Errorf("full unknown_weight = %d, want 3", got)
	}
	if got := pv6Int(t, g, "degraded_children"); got != 1 {
		t.Errorf("full degraded_children = %d, want 1 (engine value)", got)
	}
	if !pv6Bool(t, g, "weights_complete") {
		t.Error("full weights_complete = false, want true")
	}
	if got := pv6Weights(t, g)["ghost-child"]; got != 5 {
		t.Errorf("full dangling child weight = %d, want 5", got)
	}
}

// TestPhase6VerifyStatusOnlyWhitelist covers the reduced role: published only,
// exact row keys, and absence of every diagnostic/evidence key.
func TestPhase6VerifyStatusOnlyWhitelist(t *testing.T) {
	children := func(kind model.ResourceKind, id string) []authz.ResourceRef {
		if kind == model.KindGroup && id == "pub-group" {
			return []authz.ResourceRef{
				{Kind: model.KindMonitor, ID: "pub-mon"},
				{Kind: model.KindMonitor, ID: "hidden-mon"},
			}
		}
		return nil
	}
	snap := engine.Snapshot{
		GeneratedAt: pv6Base,
		Monitors: []engine.MonitorView{
			{ID: "pub-mon", Name: "Public", State: model.StateDown, ResultClass: "timeout",
				LastCheckAt: pv6Base, NextCheckAt: pv6Base.Add(time.Minute), LatencyMS: 4321,
				Error: "diagnostic-only-for-admins", SchedulerLag: 2 * time.Second,
				Enabled: true, Published: true},
			{ID: "hidden-mon", Name: "HiddenName", State: model.StateUp,
				Enabled: true, Published: false},
			{ID: "granted-unpublished", Name: "GrantedUnpublished", State: model.StateUp,
				Enabled: true, Published: false},
		},
		Groups: []engine.GroupView{
			{ID: "pub-group", Name: "pub-group", State: model.StateUp, Policy: model.PolicyWeighted,
				Published: true, Children: []string{"pub-mon", "hidden-mon"},
				Weights:     map[string]int{"pub-mon": 2, "hidden-mon": 3},
				TotalWeight: 5, AvailableWeight: 5, ConfigGeneration: 9},
			{ID: "hidden-group", Name: "hidden-group", State: model.StateUp,
				Policy: model.PolicyAll, Published: false, Children: []string{"hidden-mon"}},
		},
	}
	res := pv6Resolver([]authz.Credential{{Name: "status", Role: authz.RoleStatusOnly, Secret: "status-token",
		Grants: []authz.Grant{
			{Type: authz.GrantGroup, ID: "pub-group"},
			{Type: authz.GrantGroup, ID: "hidden-group"},
			{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "granted-unpublished"},
		}}}, children, map[authz.ResourceRef]bool{
		{Kind: model.KindGroup, ID: "pub-group"}: true,
		{Kind: model.KindMonitor, ID: "pub-mon"}: true,
	})
	srv := New(Deps{Provider: &pv6Provider{snap: snap},
		Authorizer: res, Authenticator: res, Access: res, Log: discardLogger()})

	status, raw, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/state", "status-token", "")
	if status != http.StatusOK {
		t.Fatalf("status-only = %d; body=%s", status, raw)
	}
	doc := pv6DecodeState(t, raw)
	if got, want := pv6IDs(t, doc.Monitors), []string{"pub-mon"}; !reflect.DeepEqual(got, want) {
		t.Errorf("status-only monitors = %v, want %v (published + granted)", got, want)
	}
	if got, want := pv6IDs(t, doc.Groups), []string{"pub-group"}; !reflect.DeepEqual(got, want) {
		t.Errorf("status-only groups = %v, want %v", got, want)
	}
	if got, want := pv6Keys(doc.Monitors[0]), []string{"enabled", "id", "name", "published", "state"}; !reflect.DeepEqual(got, want) {
		t.Errorf("status-only monitor keys = %v, want %v", got, want)
	}
	if got, want := pv6Keys(doc.Groups[0]), []string{"children", "id", "name", "published", "state", "withheld_children"}; !reflect.DeepEqual(got, want) {
		t.Errorf("status-only group keys = %v, want %v", got, want)
	}
	g := doc.Groups[0]
	if got, want := pv6Strings(t, g, "children"), []string{"pub-mon"}; !reflect.DeepEqual(got, want) {
		t.Errorf("status-only children = %v, want %v", got, want)
	}
	if got := pv6Int(t, g, "withheld_children"); got != 1 {
		t.Errorf("status-only withheld_children = %d, want 1", got)
	}
	for _, forbidden := range []string{
		"result_class", "last_check_at", "next_check_at", "latency_ms", "error",
		"scheduler_lag_ms", "url", "policy", "tolerate_degraded", "degraded_floor",
		"quorum_threshold", "config_generation", "weights", "weights_complete",
		"available_weight", "unknown_weight", "total_weight", "up_children",
		"down_children", "unknown_children", "degraded_children",
	} {
		if pv6HasKey(raw, forbidden) {
			t.Errorf("status-only document contains %q: %s", forbidden, raw)
		}
	}
	for _, invisible := range []string{"hidden-mon", "HiddenName", "granted-unpublished", "GrantedUnpublished", "hidden-group"} {
		if strings.Contains(string(raw), invisible) {
			t.Errorf("status-only document names the unviewable resource %q: %s", invisible, raw)
		}
	}
	if strings.Contains(string(raw), "diagnostic-only-for-admins") {
		t.Errorf("status-only document leaks the monitor diagnostic: %s", raw)
	}
	// Only the document-level generated_at timestamp remains.
	if pv6HasKey(raw, "generated_at") && strings.Count(string(raw), "2026-10-20T09:00:00Z") != 1 {
		t.Errorf("status-only document carries another timestamp: %s", raw)
	}
}

// TestPhase6VerifyPublicStatus covers the anonymous route: 404 when disabled,
// 200 without a token when enabled, published only, and no identifying or
// diagnostic field for an unpublished child.
func TestPhase6VerifyPublicStatus(t *testing.T) {
	snap := engine.Snapshot{
		GeneratedAt: pv6Base,
		Monitors: []engine.MonitorView{
			{ID: "pub-mon", Name: "Public API", State: model.StateUp, Enabled: true, Published: true,
				Error: "secret-diagnostic", LatencyMS: 12, ResultClass: "ok"},
			{ID: "hidden-mon", Name: "TopSecretChildName", State: model.StateDown,
				Enabled: true, Published: false, Error: "hidden-diagnostic"},
		},
		Groups: []engine.GroupView{
			{ID: "pub-group", Name: "Public Group", State: model.StateUp, Policy: model.PolicyAll,
				Published: true, Children: []string{"pub-mon", "hidden-mon"},
				Weights: map[string]int{"pub-mon": 1, "hidden-mon": 1}, TotalWeight: 2},
			{ID: "hidden-group", Name: "HiddenGroupName", State: model.StateUp,
				Policy: model.PolicyAll, Published: false, Children: []string{"hidden-mon"}},
		},
	}
	newSrv := func(enabled bool) *Server {
		res := pv6Resolver(nil, nil, nil)
		return New(Deps{Provider: &pv6Provider{snap: snap},
			Authorizer: res, Authenticator: res, Access: res,
			PublicStatus: enabled, Log: discardLogger()})
	}

	status, _, _ := pv6Do(t, newSrv(false), http.MethodGet, "/api/v1/status", "", "")
	if status != http.StatusNotFound {
		t.Errorf("disabled public status = %d, want 404", status)
	}

	status, raw, _ := pv6Do(t, newSrv(true), http.MethodGet, "/api/v1/status", "", "")
	if status != http.StatusOK {
		t.Fatalf("public status = %d; body=%s", status, raw)
	}
	var doc pv6State
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode public status: %v; raw=%s", err, raw)
	}
	if got, want := pv6IDs(t, doc.Monitors), []string{"pub-mon"}; !reflect.DeepEqual(got, want) {
		t.Errorf("public monitors = %v, want %v", got, want)
	}
	if got, want := pv6IDs(t, doc.Groups), []string{"pub-group"}; !reflect.DeepEqual(got, want) {
		t.Errorf("public groups = %v, want %v", got, want)
	}
	if got, want := pv6Keys(doc.Monitors[0]), []string{"id", "name", "state"}; !reflect.DeepEqual(got, want) {
		t.Errorf("public monitor keys = %v, want %v", got, want)
	}
	if got, want := pv6Keys(doc.Groups[0]), []string{"children", "id", "name", "state", "withheld_children"}; !reflect.DeepEqual(got, want) {
		t.Errorf("public group keys = %v, want %v", got, want)
	}
	g := doc.Groups[0]
	if got := pv6Int(t, g, "withheld_children"); got != 1 {
		t.Errorf("public withheld_children = %d, want 1", got)
	}
	if got, want := pv6Strings(t, g, "children"), []string{"pub-mon"}; !reflect.DeepEqual(got, want) {
		t.Errorf("public children = %v, want %v", got, want)
	}
	for _, forbidden := range []string{
		"published", "enabled", "result_class", "last_check_at", "next_check_at",
		"latency_ms", "error", "scheduler_lag_ms", "url", "policy",
		"tolerate_degraded", "quorum_threshold", "config_generation", "weights",
		"available_weight", "unknown_weight", "total_weight", "up_children",
		"down_children", "unknown_children", "degraded_children",
	} {
		if pv6HasKey(raw, forbidden) {
			t.Errorf("public status contains %q: %s", forbidden, raw)
		}
	}
	for _, invisible := range []string{"hidden-mon", "TopSecretChildName", "hidden-diagnostic", "hidden-group", "HiddenGroupName"} {
		if strings.Contains(string(raw), invisible) {
			t.Errorf("public status discloses %q: %s", invisible, raw)
		}
	}
	// The anonymous route is not authenticated: a junk bearer header must not
	// turn it into a 401.
	status, _, _ = pv6Do(t, newSrv(true), http.MethodGet, "/api/v1/status", "garbage", "")
	if status != http.StatusOK {
		t.Errorf("public status with junk token = %d, want 200", status)
	}
}

// pv6History counts reads so a 404-before-read claim is falsifiable.
type pv6History struct{ reads int }

func (h *pv6History) LastTransitionBefore(context.Context, model.ResourceKind, string, time.Time) (*model.Transition, error) {
	h.reads++
	return nil, nil
}
func (h *pv6History) TransitionsBetween(context.Context, model.ResourceKind, string, time.Time, time.Time, int) ([]model.Transition, error) {
	h.reads++
	return nil, nil
}
func (h *pv6History) ObservationsBetween(context.Context, string, time.Time, time.Time, int) ([]time.Time, error) {
	h.reads++
	return nil, nil
}
func (h *pv6History) ResultsBetween(context.Context, string, time.Time, time.Time, int) ([]store.CheckResult, error) {
	h.reads++
	return nil, nil
}
func (h *pv6History) Rollups(context.Context, model.ResourceKind, string, time.Time, time.Time, int) ([]store.Rollup, error) {
	h.reads++
	return nil, nil
}

// TestPhase6VerifyInvisibleIs404AndDoesNotMutate uses a real store for incidents
// and silences: an invisible resource must be 404 before any read or write.
func TestPhase6VerifyInvisibleIs404AndDoesNotMutate(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "verify.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	invID, err := db.OpenIncident(ctx, store.Incident{
		ResourceKind: model.KindMonitor, ResourceID: "invisible-b",
		OpenedAt: pv6Base.Add(-time.Hour),
	}, nil)
	if err != nil {
		t.Fatalf("open invisible incident: %v", err)
	}
	visID, err := db.OpenIncident(ctx, store.Incident{
		ResourceKind: model.KindMonitor, ResourceID: "visible-a",
		OpenedAt: pv6Base.Add(-time.Hour),
	}, nil)
	if err != nil {
		t.Fatalf("open visible incident: %v", err)
	}
	invSil, err := db.CreateSilence(ctx, store.Silence{
		ResourceKind: model.KindMonitor, ResourceID: "invisible-b",
		CreatedAt: pv6Base, Until: pv6Base.Add(time.Hour), Reason: "invisible",
	})
	if err != nil {
		t.Fatalf("create invisible silence: %v", err)
	}
	visSil, err := db.CreateSilence(ctx, store.Silence{
		ResourceKind: model.KindMonitor, ResourceID: "visible-a",
		CreatedAt: pv6Base, Until: pv6Base.Add(time.Hour), Reason: "visible",
	})
	if err != nil {
		t.Fatalf("create visible silence: %v", err)
	}

	children := func(model.ResourceKind, string) []authz.ResourceRef { return nil }
	res := pv6Resolver([]authz.Credential{{Name: "op", Role: authz.RoleOperator, Secret: "op-token",
		Grants: []authz.Grant{{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "visible-a"}}}}, children, nil)
	hist := &pv6History{}
	srv := New(Deps{
		Provider: &pv6Provider{snap: engine.Snapshot{
			GeneratedAt: pv6Base,
			Monitors: []engine.MonitorView{
				{ID: "visible-a", Name: "A", State: model.StateUp, Enabled: true},
				{ID: "invisible-b", Name: "B", State: model.StateUp, Enabled: true},
			},
		}},
		Authorizer: res, Authenticator: res, Access: res,
		History: hist, Incidents: db, Silences: db, Log: discardLogger(),
	})
	srv.now = func() time.Time { return pv6Base }

	// Incidents: listing contains only the visible row, with no count key.
	status, raw, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/incidents", "op-token", "")
	if status != http.StatusOK {
		t.Fatalf("incident list = %d; body=%s", status, raw)
	}
	var list map[string]json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode incident list: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("incident list top-level keys = %v, want only incidents (no count)", pv6Keys(list))
	}
	var rows []map[string]json.RawMessage
	_ = json.Unmarshal(list["incidents"], &rows)
	if len(rows) != 1 {
		t.Errorf("incident rows = %d, want 1 visible row", len(rows))
	}
	if strings.Contains(string(raw), "invisible-b") {
		t.Errorf("incident listing names the invisible resource: %s", raw)
	}

	// Detail and acknowledge: 404, not 403, and the row is unmodified.
	if status, body, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/incidents/"+itoa(invID), "op-token", ""); status != http.StatusNotFound {
		t.Errorf("invisible incident detail = %d, want 404; body=%q", status, body)
	}
	if status, body, _ := pv6Do(t, srv, http.MethodPost, "/api/v1/incidents/"+itoa(invID)+"/acknowledge", "op-token", ""); status != http.StatusNotFound {
		t.Errorf("invisible incident ack = %d, want 404; body=%q", status, body)
	}
	in, err := db.IncidentByID(ctx, invID)
	if err != nil {
		t.Fatalf("read invisible incident: %v", err)
	}
	if !in.AcknowledgedAt.IsZero() {
		t.Errorf("invisible incident was acknowledged at %s despite 404", in.AcknowledgedAt)
	}
	// The same path works for a visible incident, so the 404 above was not a
	// blanket failure.
	if status, body, _ := pv6Do(t, srv, http.MethodPost, "/api/v1/incidents/"+itoa(visID)+"/acknowledge", "op-token", ""); status != http.StatusOK {
		t.Fatalf("visible incident ack = %d, want 200; body=%q", status, body)
	}
	if in, _ := db.IncidentByID(ctx, visID); in.AcknowledgedAt.IsZero() {
		t.Error("visible incident was not acknowledged")
	}

	// Silence listing excludes the invisible row; no count key.
	status, raw, _ = pv6Do(t, srv, http.MethodGet, "/api/v1/alerts/silences", "op-token", "")
	if status != http.StatusOK {
		t.Fatalf("silence list = %d; body=%s", status, raw)
	}
	list = map[string]json.RawMessage{}
	_ = json.Unmarshal(raw, &list)
	if len(list) != 1 {
		t.Errorf("silence list top-level keys = %v, want only silences", pv6Keys(list))
	}
	if strings.Contains(string(raw), "invisible-b") {
		t.Errorf("silence listing names the invisible resource: %s", raw)
	}
	// Delete of an invisible silence is 404 and the row survives.
	if status, body, _ := pv6Do(t, srv, http.MethodDelete, "/api/v1/alerts/silences/"+itoa(invSil), "op-token", ""); status != http.StatusNotFound {
		t.Errorf("invisible silence delete = %d, want 404; body=%q", status, body)
	}
	rows2, err := db.Silences(ctx, time.Time{}, true, 100)
	if err != nil {
		t.Fatalf("list silences from store: %v", err)
	}
	found := false
	for _, s := range rows2 {
		if s.ID == invSil {
			found = true
		}
	}
	if !found {
		t.Error("invisible silence was deleted despite the 404")
	}
	if status, _, _ := pv6Do(t, srv, http.MethodDelete, "/api/v1/alerts/silences/"+itoa(visSil), "op-token", ""); status != http.StatusNoContent {
		t.Errorf("visible silence delete = %d, want 204", status)
	}

	// History: invisible is 404 before any store read. A 403 would confirm
	// existence; an empty 200 would suggest it is configured but idle.
	window := "from=2026-10-19T00:00:00Z&to=2026-10-19T00:01:00Z"
	status, body, _ := pv6Do(t, srv, http.MethodGet,
		"/api/v1/history?kind=monitor&resource=invisible-b&"+window, "op-token", "")
	if status != http.StatusNotFound {
		t.Errorf("invisible history = %d, want 404; body=%q", status, body)
	}
	if hist.reads != 0 {
		t.Errorf("invisible history performed %d store reads, want 0", hist.reads)
	}
	if status, body, _ := pv6Do(t, srv, http.MethodGet,
		"/api/v1/history?kind=monitor&resource=visible-a&"+window, "op-token", ""); status != http.StatusOK {
		t.Errorf("visible history = %d, want 200; body=%q", status, body)
	}
}

// itoa avoids importing strconv into the test's hot path namespace.
func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// pv6OpenStream opens /events with exact headers/query and returns the frame
// channel. Unlike the shared helper it never injects an Authorization header.
func pv6OpenStream(t *testing.T, srv *Server, path string, headers map[string]string) (*http.Response, <-chan sseFrame) {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	ctx, cancel := context.WithCancel(context.Background())
	var resp *http.Response
	t.Cleanup(func() {
		cancel()
		if resp != nil {
			_ = resp.Body.Close()
		}
		ts.Close()
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+path, nil)
	if err != nil {
		t.Fatalf("build stream request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s = %d, want 200; body=%q", path, resp.StatusCode, body)
	}
	return resp, readFrames(resp.Body)
}

// pv6EventsIn collects the named event frames seen during d. It also reports
// whether the stream closed in that window.
func pv6EventsIn(t *testing.T, frames <-chan sseFrame, d time.Duration) (events []sseFrame, closed bool) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				return events, true
			}
			if f.comment || f.event == "" {
				continue
			}
			events = append(events, f)
		case <-deadline:
			return events, false
		}
	}
}

func pv6WaitClosed(t *testing.T, frames <-chan sseFrame, d time.Duration) bool {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case _, ok := <-frames:
			if !ok {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// TestPhase6VerifySSEReplayLiveAndRevocation covers replay/live filtering,
// monotonic delivered ids, deny-all revocation within one heartbeat, and — the
// honest part — what token rotation/removal alone does to an open stream.
func TestPhase6VerifySSEReplayLiveAndRevocation(t *testing.T) {
	children := func(kind model.ResourceKind, id string) []authz.ResourceRef {
		if kind == model.KindGroup && id == "g" {
			return []authz.ResourceRef{
				{Kind: model.KindMonitor, ID: "db-a"},
				{Kind: model.KindMonitor, ID: "db-b"},
			}
		}
		return nil
	}
	cred := authz.Credential{Name: "alice", Role: authz.RoleViewer, Secret: "alice-token",
		Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "g"}}}
	res := pv6Resolver([]authz.Credential{cred}, children, nil)
	sw := authz.NewSwapper(res)
	b := bus.New()
	tr := &fakeTransitions{
		oldest: 1, hasOldest: true, highest: 3,
		replay: []model.Transition{
			{ID: 1, ResourceKind: model.KindMonitor, ResourceID: "elsewhere", At: pv6Base},
			{ID: 2, ResourceKind: model.KindMonitor, ResourceID: "db-a", At: pv6Base},
			{ID: 3, ResourceKind: model.KindGroup, ResourceID: "other-group", At: pv6Base},
		},
	}
	srv := New(Deps{
		Provider:   &pv6Provider{snap: engine.Snapshot{GeneratedAt: pv6Base}},
		Authorizer: sw, Authenticator: sw, Access: sw,
		Bus: b, Transitions: tr, Log: discardLogger(),
	})
	srv.heartbeat = 20 * time.Millisecond

	_, frames := pv6OpenStream(t, srv, "/api/v1/events?last_event_id=0&access_token=alice-token", nil)

	first := nextEventFrame(t, frames)
	if first.id != "2" {
		t.Fatalf("first replayed id = %q, want 2 (invisible ids 1 and 3 skipped)", first.id)
	}

	b.Publish(bus.Event{ID: 4, Kind: model.KindMonitor, ResourceID: "elsewhere",
		From: model.StateUp, To: model.StateDown, At: pv6Base, Cause: model.CauseCheck})
	b.Publish(bus.Event{ID: 5, Kind: model.KindMonitor, ResourceID: "db-b",
		From: model.StateUp, To: model.StateDown, At: pv6Base, Cause: model.CauseCheck})
	second := nextEventFrame(t, frames)
	if second.id != "5" {
		t.Fatalf("second delivered id = %q, want 5 (live id 4 invisible)", second.id)
	}
	// Nothing else visible may arrive, and ids must strictly increase.
	extra, closed := pv6EventsIn(t, frames, 120*time.Millisecond)
	if closed {
		t.Fatal("stream closed while still authorized")
	}
	if len(extra) != 0 {
		t.Errorf("extra events = %v, want none", extra)
	}
	ids := []string{first.id, second.id}
	if ids[0] == ids[1] || ids[0] >= ids[1] {
		t.Errorf("delivered ids %v are not strictly increasing", ids)
	}

	// Deny-all swap: the heartbeat re-check closes the stream within one
	// heartbeat, and no further event is written.
	sw.Swap(nil)
	start := time.Now()
	if !pv6WaitClosed(t, frames, time.Second) {
		t.Fatal("stream did not close within one heartbeat after a deny-all swap")
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Errorf("stream closed after %s, want within one 20ms heartbeat", elapsed)
	}
	// The revoked credential is rejected on reconnect.
	status, _, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/events", "alice-token", "")
	if status != http.StatusUnauthorized {
		t.Errorf("reconnect after deny-all = %d, want 401", status)
	}

	// Honest credential-revocation probe. A new resolver that keeps the same
	// credential name, role and grants but rotates the secret: the established
	// stream is NOT re-authenticated, so it keeps receiving events.
	sw.Swap(res)
	_, frames = pv6OpenStream(t, srv, "/api/v1/events?access_token=alice-token", nil)
	rotated := pv6Resolver([]authz.Credential{{Name: "alice", Role: authz.RoleViewer, Secret: "rotated-token",
		Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "g"}}}}, children, nil)
	sw.Swap(rotated)
	b.Publish(bus.Event{ID: 7, Kind: model.KindMonitor, ResourceID: "db-a",
		From: model.StateUp, To: model.StateDown, At: pv6Base, Cause: model.CauseCheck})
	ev, closed := pv6EventsIn(t, frames, 150*time.Millisecond)
	if closed {
		t.Fatal("stream closed on a same-principal secret rotation")
	}
	if len(ev) != 1 || ev[0].id != "7" {
		t.Errorf("after same-name secret rotation delivered %v, want id 7 (established streams are not re-authenticated)", sseIDs(ev))
	}

	// Removing the credential entirely: Revalidate fails on the next heartbeat,
	// so the stream closes without delivering the event published alongside the
	// swap. (Before the Validator existed, the stale Principal's role passed
	// Authorize and the stream stayed open with an empty scope.)
	removed := pv6Resolver(nil, children, nil)
	sw.Swap(removed)
	start = time.Now()
	if !pv6WaitClosed(t, frames, time.Second) {
		t.Fatal("stream did not close when the credential was removed")
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Errorf("stream closed after %s, want within one 20ms heartbeat", elapsed)
	}
	// The revoked credential is rejected on reconnect.
	if status, _, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/events", "alice-token", ""); status != http.StatusUnauthorized {
		t.Errorf("reconnect after credential removal = %d, want 401", status)
	}
}

func sseIDs(frames []sseFrame) []string {
	out := make([]string, 0, len(frames))
	for _, f := range frames {
		out = append(out, f.id)
	}
	return out
}

// TestPhase6VerifyAllowAllKeepsPhase5Shape pins the devserver/test authorizer:
// the full tree, no withheld children, complete weights and the sums present.
func TestPhase6VerifyAllowAllKeepsPhase5Shape(t *testing.T) {
	snap := engine.Snapshot{
		GeneratedAt: pv6Base,
		Monitors: []engine.MonitorView{
			{ID: "m1", Name: "M1", State: model.StateUp, Enabled: true},
			{ID: "m2", Name: "M2", State: model.StateDown, Enabled: true},
		},
		Groups: []engine.GroupView{{
			ID: "g", Name: "g", State: model.StateUp, Policy: model.PolicyAll,
			Children: []string{"m1", "m2"}, Weights: map[string]int{"m1": 1, "m2": 2},
			AvailableWeight: 1, UnknownWeight: 0, TotalWeight: 3,
		}},
	}
	srv := New(Deps{Provider: &pv6Provider{snap: snap},
		Authorizer: authz.AllowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{},
		Log: discardLogger()})
	status, raw, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/state", "dev", "")
	if status != http.StatusOK {
		t.Fatalf("AllowAll state = %d; body=%s", status, raw)
	}
	doc := pv6DecodeState(t, raw)
	if got, want := pv6IDs(t, doc.Monitors), []string{"m1", "m2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("AllowAll monitors = %v, want %v", got, want)
	}
	g := pv6Row(t, doc.Groups, "g")
	if got, want := pv6Strings(t, g, "children"), []string{"m1", "m2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("AllowAll children = %v, want %v", got, want)
	}
	if got := pv6Int(t, g, "withheld_children"); got != 0 {
		t.Errorf("AllowAll withheld_children = %d, want 0", got)
	}
	if got := pv6Int(t, g, "total_weight"); got != 3 {
		t.Errorf("AllowAll total_weight = %d, want 3", got)
	}
	if !pv6Bool(t, g, "weights_complete") {
		t.Error("AllowAll weights_complete = false, want true")
	}
	// Reserved permissions stay unassignable even under AllowAll.
	if err := (authz.AllowAll{}).Authorize(context.Background(),
		authz.Principal{ID: "dev", Role: authz.RoleAdmin},
		authz.PermAccessManage, authz.ResourceRef{}); err == nil {
		t.Error("AllowAll authorized a reserved permission")
	}
}
