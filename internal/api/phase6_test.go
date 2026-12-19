package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

var phase6Base = time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

// phase6Snapshot is the fixture every Phase 6 projection test filters. It has:
//
//   - monitors api, db-a, db-b and web;
//   - group db over db-a and db-b, published, with weights 2 and 3;
//   - group site over web, not published.
//
// db-b is deliberately not published so status-only and public projections have
// a child to withhold.
func phase6Snapshot() engine.Snapshot {
	return engine.Snapshot{
		GeneratedAt: phase6Base,
		Monitors: []engine.MonitorView{
			{ID: "api", Name: "API", State: model.StateUp, Enabled: true, Published: true},
			{ID: "db-a", Name: "DB A", State: model.StateUp, Enabled: true, Published: true},
			{ID: "db-b", Name: "DB B", State: model.StateDown, Enabled: true, Published: false},
			{ID: "web", Name: "Web", State: model.StateUp, Enabled: true, Published: true},
		},
		Groups: []engine.GroupView{
			{
				ID: "db", Name: "db", State: model.StateUp, Policy: model.PolicyAll,
				Published: true, Children: []string{"db-a", "db-b"},
				Weights:         map[string]int{"db-a": 2, "db-b": 3},
				AvailableWeight: 5, UnknownWeight: 0, TotalWeight: 5,
			},
			{
				ID: "site", Name: "site", State: model.StateUp, Policy: model.PolicyAll,
				Children: []string{"web"}, Weights: map[string]int{"web": 1}, TotalWeight: 1,
			},
		},
	}
}

func phase6Children(kind model.ResourceKind, id string) []authz.ResourceRef {
	if kind != model.KindGroup {
		return nil
	}
	switch id {
	case "db":
		return []authz.ResourceRef{
			{Kind: model.KindMonitor, ID: "db-a"},
			{Kind: model.KindMonitor, ID: "db-b"},
		}
	case "site":
		return []authz.ResourceRef{{Kind: model.KindMonitor, ID: "web"}}
	}
	return nil
}

func phase6Published() map[authz.ResourceRef]bool {
	return map[authz.ResourceRef]bool{
		{Kind: model.KindMonitor, ID: "api"}:  true,
		{Kind: model.KindMonitor, ID: "db-a"}: true,
		{Kind: model.KindGroup, ID: "db"}:     true,
	}
}

func phase6Resolver() *authz.Resolver {
	return authz.NewResolver(authz.ResolverConfig{
		Credentials: []authz.Credential{
			{Name: "alice", Role: authz.RoleViewer, Secret: "alice-token",
				Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "db"}}},
			{Name: "carol", Role: authz.RoleViewer, Secret: "carol-token",
				Grants: []authz.Grant{{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "db-a"}}},
			{Name: "bob", Role: authz.RoleStatusOnly, Secret: "bob-token",
				Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "db"}}},
			{Name: "op", Role: authz.RoleOperator, Secret: "op-token",
				Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "db"}}},
			// dave holds a DIRECT group grant: the group itself, without its
			// descendants. This is the §11.4 withheld-children case.
			{Name: "dave", Role: authz.RoleViewer, Secret: "dave-token",
				Grants: []authz.Grant{{Type: authz.GrantResource, Kind: model.KindGroup, ID: "db"}}},
		},
		Children:  phase6Children,
		Published: phase6Published(),
	})
}

func phase6Server(t *testing.T, res *authz.Resolver, public bool) *Server {
	t.Helper()
	return New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    res,
		Authenticator: res,
		Access:        res,
		PublicStatus:  public,
		Log:           discardLogger(),
	})
}

// phase6Do performs one request against the authenticated Handler.
func phase6Do(t *testing.T, srv *Server, method, path, token, body string) (int, []byte, http.Header) {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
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

// stateDoc decodes the top-level keys of a state document.
type stateDoc struct {
	Monitors []map[string]json.RawMessage `json:"monitors"`
	Groups   []map[string]json.RawMessage `json:"groups"`
}

func decodeState(t *testing.T, raw []byte) stateDoc {
	t.Helper()
	var doc stateDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode state: %v; raw=%s", err, raw)
	}
	return doc
}

func rowIDs(t *testing.T, rows []map[string]json.RawMessage) []string {
	t.Helper()
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		var id string
		if err := json.Unmarshal(row["id"], &id); err != nil {
			t.Fatalf("decode row id: %v", err)
		}
		out = append(out, id)
	}
	return out
}

func rowByID(t *testing.T, rows []map[string]json.RawMessage, id string) map[string]json.RawMessage {
	t.Helper()
	for _, row := range rows {
		var got string
		if err := json.Unmarshal(row["id"], &got); err != nil {
			t.Fatalf("decode row id: %v", err)
		}
		if got == id {
			return row
		}
	}
	t.Fatalf("row %q not found in %v", id, rowIDs(t, rows))
	return nil
}

func rawKeys(t *testing.T, row map[string]json.RawMessage) []string {
	t.Helper()
	keys := make([]string, 0, len(row))
	for k := range row {
		keys = append(keys, k)
	}
	sortStrings(keys)
	return keys
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// TestPhase6Authentication covers the 401-vs-403 boundary: an absent or unknown
// token never reaches the router, and a valid token without the route's
// permission is 403 (§11.6).
func TestPhase6Authentication(t *testing.T) {
	srv := phase6Server(t, phase6Resolver(), false)

	status, _, header := phase6Do(t, srv, http.MethodGet, "/api/v1/state", "", "")
	if status != http.StatusUnauthorized {
		t.Errorf("no token: status = %d, want 401", status)
	}
	if got := header.Get("WWW-Authenticate"); got != `Bearer realm="risu"` {
		t.Errorf("WWW-Authenticate = %q", got)
	}

	status, _, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/state", "wrong-token", "")
	if status != http.StatusUnauthorized {
		t.Errorf("bad token: status = %d, want 401", status)
	}

	// alice is a viewer: she holds monitor.read/group.read but not alert.silence.
	status, body, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/alerts/silences", "alice-token", "")
	if status != http.StatusForbidden {
		t.Errorf("viewer silencing: status = %d, want 403; body=%q", status, body)
	}
	if got := string(body); got != "forbidden\n" {
		t.Errorf("body = %q, want the generic denial", got)
	}
}

// TestPhase6ReservedPermissionUnregistrable covers §11.3: a reserved permission
// can never resolve to a route, no matter which Authorizer is installed.
func TestPhase6ReservedPermissionUnregistrable(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Router accepted a reserved permission")
		}
	}()
	authz.NewRouter(authz.AllowAll{}).HandleFunc("/x", func(http.ResponseWriter, *http.Request) {}, authz.PermAccessManage)
}

// TestPhase6ViewerGroupGrant covers grant descent and the withheld-count rule:
// a group grant shows the group and every descendant, never a sibling.
func TestPhase6ViewerGroupGrant(t *testing.T) {
	srv := phase6Server(t, phase6Resolver(), false)

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/state", "alice-token", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", status, raw)
	}
	doc := decodeState(t, raw)

	if got, want := rowIDs(t, doc.Monitors), []string{"db-a", "db-b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("monitors = %v, want %v (group grant descendants only)", got, want)
	}
	if got, want := rowIDs(t, doc.Groups), []string{"db"}; !reflect.DeepEqual(got, want) {
		t.Errorf("groups = %v, want %v", got, want)
	}

	group := rowByID(t, doc.Groups, "db")
	var children []string
	if err := json.Unmarshal(group["children"], &children); err != nil {
		t.Fatalf("decode children: %v", err)
	}
	if want := []string{"db-a", "db-b"}; !reflect.DeepEqual(children, want) {
		t.Errorf("children = %v, want %v", children, want)
	}
	if got := intField(t, group, "withheld_children"); got != 0 {
		t.Errorf("withheld_children = %d, want 0", got)
	}
	if got := intField(t, group, "up_children"); got != 1 {
		t.Errorf("up_children = %d, want 1", got)
	}
	if got := intField(t, group, "down_children"); got != 1 {
		t.Errorf("down_children = %d, want 1", got)
	}
	if got := intField(t, group, "available_weight"); got != 5 {
		t.Errorf("available_weight = %d, want 5 (visible children only)", got)
	}
	if got := boolField(t, group, "weights_complete"); !got {
		t.Error("weights_complete = false, want true without a withheld child")
	}
	// Every visible group's children must come from the granted set: no sibling
	// monitor is named anywhere in the document.
	for _, g := range doc.Groups {
		var children []string
		if err := json.Unmarshal(g["children"], &children); err != nil {
			t.Fatalf("decode children: %v", err)
		}
		for _, child := range children {
			if child == "web" || child == "api" {
				t.Errorf("group %s lists the ungranted sibling %q", string(g["id"]), child)
			}
		}
	}
}

// TestPhase6MonitorGrantDoesNotImplyParent covers the no-upward rule: a monitor
// grant shows the monitor and not the group that contains it (§11.4).
func TestPhase6MonitorGrantDoesNotImplyParent(t *testing.T) {
	srv := phase6Server(t, phase6Resolver(), false)

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/state", "carol-token", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", status, raw)
	}
	doc := decodeState(t, raw)
	if got, want := rowIDs(t, doc.Monitors), []string{"db-a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("monitors = %v, want %v", got, want)
	}
	if len(doc.Groups) != 0 {
		t.Errorf("groups = %v, want none: access never travels upward", rowIDs(t, doc.Groups))
	}
}

// TestPhase6DirectGroupGrantWithholdsChildren covers the §11.4 case the
// grant-type split exists for: a DIRECT group grant names one group and does not
// descend. The group itself is visible; every child is withheld. The response
// may carry their count, never their identity, and the per-child counts and
// weights are computed over visible children only — so they are zero/empty
// rather than a disclosure of the hidden children's states.
func TestPhase6DirectGroupGrantWithholdsChildren(t *testing.T) {
	srv := phase6Server(t, phase6Resolver(), false)

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/state", "dave-token", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", status, raw)
	}
	doc := decodeState(t, raw)

	if got, want := rowIDs(t, doc.Monitors), []string{}; !reflect.DeepEqual(got, want) {
		t.Errorf("monitors = %v, want %v: a direct group grant does not descend", got, want)
	}
	if got, want := rowIDs(t, doc.Groups), []string{"db"}; !reflect.DeepEqual(got, want) {
		t.Errorf("groups = %v, want %v", got, want)
	}

	group := rowByID(t, doc.Groups, "db")
	var children []string
	if err := json.Unmarshal(group["children"], &children); err != nil {
		t.Fatalf("decode children: %v", err)
	}
	if len(children) != 0 {
		t.Errorf("children = %v, want none: both children are withheld", children)
	}
	if got := intField(t, group, "withheld_children"); got != 2 {
		t.Errorf("withheld_children = %d, want 2", got)
	}
	// Counts over all children would reveal how many hidden children are up or
	// down; every per-child count must therefore be computed over the visible
	// set, which is empty.
	for _, key := range []string{"up_children", "down_children", "unknown_children", "degraded_children"} {
		if got := intField(t, group, key); got != 0 {
			t.Errorf("%s = %d, want 0 with every child withheld", key, got)
		}
	}
	var weights map[string]int
	if err := json.Unmarshal(group["weights"], &weights); err != nil {
		t.Fatalf("decode weights: %v", err)
	}
	if len(weights) != 0 {
		t.Errorf("weights = %v, want none", weights)
	}
	for _, key := range []string{"available_weight", "unknown_weight", "total_weight"} {
		if got := string(group[key]); got != "null" {
			t.Errorf("%s = %s, want null when a child is withheld", key, got)
		}
	}
	if boolField(t, group, "weights_complete") {
		t.Error("weights_complete = true with withheld children")
	}

	// The identities must not appear anywhere in the document, under any key.
	for _, id := range []string{"db-a", "db-b"} {
		if strings.Contains(string(raw), id) {
			t.Errorf("withheld child %q is identified in the document: %s", id, raw)
		}
	}
}

// TestPhase6StatusOnlyProjection covers the reduced status-only view: only
// published granted resources, and only the whitelisted fields.
func TestPhase6StatusOnlyProjection(t *testing.T) {
	srv := phase6Server(t, phase6Resolver(), false)

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/state", "bob-token", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", status, raw)
	}
	doc := decodeState(t, raw)

	if got, want := rowIDs(t, doc.Monitors), []string{"db-a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("monitors = %v, want %v (db-b is unpublished)", got, want)
	}
	if got, want := rowIDs(t, doc.Groups), []string{"db"}; !reflect.DeepEqual(got, want) {
		t.Errorf("groups = %v, want %v", got, want)
	}
	if got, want := rawKeys(t, doc.Monitors[0]),
		[]string{"enabled", "id", "name", "published", "state"}; !reflect.DeepEqual(got, want) {
		t.Errorf("monitor keys = %v, want %v", got, want)
	}
	if got, want := rawKeys(t, doc.Groups[0]),
		[]string{"children", "id", "name", "published", "state", "withheld_children"}; !reflect.DeepEqual(got, want) {
		t.Errorf("group keys = %v, want %v", got, want)
	}

	group := doc.Groups[0]
	var children []string
	if err := json.Unmarshal(group["children"], &children); err != nil {
		t.Fatalf("decode children: %v", err)
	}
	if want := []string{"db-a"}; !reflect.DeepEqual(children, want) {
		t.Errorf("children = %v, want %v", children, want)
	}
	if got := intField(t, group, "withheld_children"); got != 1 {
		t.Errorf("withheld_children = %d, want 1", got)
	}
}

// staticAccess and fixedAuthn are a ScopeProvider/Authenticator pair for the
// withheld-evidence tests: a real resolver cannot produce a visible group with
// a hidden child, so the scope is injected directly.
type staticAccess struct{ scope authz.Scope }

func (a staticAccess) Scope(context.Context, authz.Principal) (authz.Scope, error) {
	return a.scope, nil
}

type fixedAuthn struct{ p authz.Principal }

func (a fixedAuthn) Authenticate(string) (authz.Principal, bool) { return a.p, true }

// TestPhase6WithheldWeights covers decision 5: a visible group with a withheld
// child reports visible weights only, null sums and weights_complete false; with
// nothing withheld the sums are present and complete.
func TestPhase6WithheldWeights(t *testing.T) {
	admin := authz.Principal{ID: "dev", Name: "dev", Role: authz.RoleAdmin}
	partial := staticAccess{scope: authz.Scope{Resources: map[authz.ResourceRef]bool{
		{Kind: model.KindGroup, ID: "db"}:     true,
		{Kind: model.KindMonitor, ID: "db-a"}: true,
	}}}
	srv := New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    allowAll{},
		Authenticator: fixedAuthn{p: admin},
		Access:        partial,
		Log:           discardLogger(),
	})

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/state", "any", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", status, raw)
	}
	group := rowByID(t, decodeState(t, raw).Groups, "db")

	if got := intField(t, group, "withheld_children"); got != 1 {
		t.Errorf("withheld_children = %d, want 1", got)
	}
	var children []string
	if err := json.Unmarshal(group["children"], &children); err != nil {
		t.Fatalf("decode children: %v", err)
	}
	if want := []string{"db-a"}; !reflect.DeepEqual(children, want) {
		t.Errorf("children = %v, want %v", children, want)
	}
	var weights map[string]int
	if err := json.Unmarshal(group["weights"], &weights); err != nil {
		t.Fatalf("decode weights: %v", err)
	}
	if want := map[string]int{"db-a": 2}; !reflect.DeepEqual(weights, want) {
		t.Errorf("weights = %v, want %v", weights, want)
	}
	for _, key := range []string{"available_weight", "unknown_weight", "total_weight"} {
		if got := string(group[key]); got != "null" {
			t.Errorf("%s = %s, want null when a child is withheld", key, got)
		}
	}
	if boolField(t, group, "weights_complete") {
		t.Error("weights_complete = true with a withheld child")
	}

	// The same group under the All scope has no withheld child: the sums are
	// reported and complete.
	full := staticAccess{scope: authz.Scope{All: true}}
	srvFull := New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    allowAll{},
		Authenticator: fixedAuthn{p: admin},
		Access:        full,
		Log:           discardLogger(),
	})
	_, rawFull, _ := phase6Do(t, srvFull, http.MethodGet, "/api/v1/state", "any", "")
	fullGroup := rowByID(t, decodeState(t, rawFull).Groups, "db")
	if got := intField(t, fullGroup, "withheld_children"); got != 0 {
		t.Errorf("full withheld_children = %d, want 0", got)
	}
	if got := intField(t, fullGroup, "total_weight"); got != 5 {
		t.Errorf("full total_weight = %d, want 5", got)
	}
	if !boolField(t, fullGroup, "weights_complete") {
		t.Error("full weights_complete = false, want true")
	}
}

// TestPhase6ResourceVisibilityOnHistoryIncidentsAndSilences covers the
// per-resource filtering of the non-snapshot routes: invisible resources are
// absent from listings and indistinguishable from unknown ones on lookups.
func TestPhase6ResourceVisibilityOnHistoryIncidentsAndSilences(t *testing.T) {
	res := phase6Resolver()
	hist := &fakeHistory{observations: []time.Time{phase6Base}}
	inc := &fakeIncidents{
		rows: []store.Incident{
			{ID: 1, ResourceKind: model.KindMonitor, ResourceID: "db-a", OpenedAt: phase6Base.Add(-time.Hour)},
			{ID: 2, ResourceKind: model.KindMonitor, ResourceID: "web", OpenedAt: phase6Base.Add(-time.Hour)},
		},
		byID: map[int64]*store.Incident{},
	}
	for i := range inc.rows {
		inc.byID[inc.rows[i].ID] = &inc.rows[i]
	}
	sil := &fakeSilences{rows: []store.Silence{
		{ID: 1, ResourceKind: model.KindMonitor, ResourceID: "db-a", CreatedAt: phase6Base, Until: phase6Base.Add(time.Hour)},
		{ID: 2, ResourceKind: model.KindMonitor, ResourceID: "web", CreatedAt: phase6Base, Until: phase6Base.Add(time.Hour)},
	}}
	srv := New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    res,
		Authenticator: res,
		Access:        res,
		History:       hist,
		Incidents:     inc,
		Silences:      sil,
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return phase6Base }

	// History: an invisible resource is 404 and no store read happens.
	status, _, _ := phase6Do(t, srv, http.MethodGet,
		"/api/v1/history?kind=monitor&resource=web&"+historyWindowQuery, "alice-token", "")
	if status != http.StatusNotFound {
		t.Errorf("history invisible status = %d, want 404", status)
	}
	if transitions, lastBefore := hist.calls(); transitions != 0 || lastBefore != 0 {
		t.Errorf("history reads = (%d, %d), want none for an invisible resource", transitions, lastBefore)
	}
	status, _, _ = phase6Do(t, srv, http.MethodGet,
		"/api/v1/history?kind=monitor&resource=db-a&"+historyWindowQuery, "alice-token", "")
	if status != http.StatusOK {
		t.Errorf("history visible status = %d, want 200", status)
	}

	// Incident listing drops invisible rows; detail and ack are 404 and the ack
	// never reaches the store.
	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/incidents", "alice-token", "")
	if status != http.StatusOK {
		t.Fatalf("incident list status = %d, want 200", status)
	}
	var list struct {
		Incidents []map[string]json.RawMessage `json:"incidents"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode incidents: %v", err)
	}
	if len(list.Incidents) != 1 {
		t.Errorf("incidents = %d, want only the visible row", len(list.Incidents))
	}
	status, _, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/incidents/2", "alice-token", "")
	if status != http.StatusNotFound {
		t.Errorf("invisible incident detail = %d, want 404", status)
	}
	status, _, _ = phase6Do(t, srv, http.MethodPost, "/api/v1/incidents/2/acknowledge", "op-token", "")
	if status != http.StatusNotFound {
		t.Errorf("invisible incident ack = %d, want 404", status)
	}
	if got := inc.acks(); len(got) != 0 {
		t.Errorf("acks = %v, want none for an invisible incident", got)
	}

}

// TestPhase6SilenceFiltering covers the alert.silence permission with an
// operator token, so the listing/filter/delete rules are reached.
func TestPhase6SilenceFiltering(t *testing.T) {
	op := authz.NewResolver(authz.ResolverConfig{
		Credentials: []authz.Credential{
			{Name: "op", Role: authz.RoleOperator, Secret: "op-token",
				Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "db"}}},
		},
		Children:  phase6Children,
		Published: phase6Published(),
	})
	sil := &fakeSilences{rows: []store.Silence{
		{ID: 1, ResourceKind: model.KindMonitor, ResourceID: "db-a", CreatedAt: phase6Base, Until: phase6Base.Add(time.Hour)},
		{ID: 2, ResourceKind: model.KindMonitor, ResourceID: "web", CreatedAt: phase6Base, Until: phase6Base.Add(time.Hour)},
	}}
	srv := New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    op,
		Authenticator: op,
		Access:        op,
		Silences:      sil,
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return phase6Base }

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/alerts/silences", "op-token", "")
	if status != http.StatusOK {
		t.Fatalf("silence list = %d, want 200; body=%s", status, raw)
	}
	var list struct {
		Silences []map[string]json.RawMessage `json:"silences"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("decode silences: %v", err)
	}
	if len(list.Silences) != 1 {
		t.Errorf("silences = %d, want only the visible row", len(list.Silences))
	}

	body := `{"resource":"web","kind":"monitor","duration":"1h","reason":"x"}`
	status, _, _ = phase6Do(t, srv, http.MethodPost, "/api/v1/alerts/silence", "op-token", body)
	if status != http.StatusNotFound {
		t.Errorf("create for invisible resource = %d, want 404", status)
	}
	if got := sil.createdSilences(); len(got) != 0 {
		t.Errorf("created = %v, want none", got)
	}

	status, _, _ = phase6Do(t, srv, http.MethodDelete, "/api/v1/alerts/silences/2", "op-token", "")
	if status != http.StatusNotFound {
		t.Errorf("delete invisible silence = %d, want 404", status)
	}
	if got := sil.deletedIDs(); len(got) != 0 {
		t.Errorf("deleted = %v, want none", got)
	}
	status, _, _ = phase6Do(t, srv, http.MethodDelete, "/api/v1/alerts/silences/1", "op-token", "")
	if status != http.StatusNoContent {
		t.Errorf("delete visible silence = %d, want 204", status)
	}
}

// TestPhase6SilenceDeleteUsesByID covers the by-id visibility check against a
// real store: an invisible silence older than a full page of visible ones is
// still found, denied with 404, and left in place. The page-bounded listing
// this replaced could have missed it and deleted it.
func TestPhase6SilenceDeleteUsesByID(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "risu.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	insert := func(resource string, createdAt time.Time) int64 {
		t.Helper()
		id, err := db.CreateSilence(ctx, store.Silence{
			ResourceKind: model.KindMonitor,
			ResourceID:   resource,
			CreatedAt:    createdAt,
			Until:        createdAt.Add(time.Hour),
			Reason:       "fixture",
		})
		if err != nil {
			t.Fatalf("create silence for %s: %v", resource, err)
		}
		return id
	}

	// The invisible silence is the oldest row; every visible row is newer, so a
	// "newest 1000" listing would never contain it.
	invisibleID := insert("web", phase6Base.Add(-3*time.Hour))
	visibleOldID := insert("db-a", phase6Base.Add(-2*time.Hour))
	for i := 0; i < 1001; i++ {
		insert("db-a", phase6Base.Add(-time.Hour).Add(time.Duration(i)*time.Second))
	}

	op := authz.NewResolver(authz.ResolverConfig{
		Credentials: []authz.Credential{
			{Name: "op", Role: authz.RoleOperator, Secret: "op-token",
				Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "db"}}},
		},
		Children:  phase6Children,
		Published: phase6Published(),
	})
	srv := New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    op,
		Authenticator: op,
		Access:        op,
		Silences:      db,
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return phase6Base }

	status, _, _ := phase6Do(t, srv, http.MethodDelete,
		fmt.Sprintf("/api/v1/alerts/silences/%d", invisibleID), "op-token", "")
	if status != http.StatusNotFound {
		t.Errorf("delete invisible silence = %d, want 404", status)
	}
	if si, err := db.SilenceByID(ctx, invisibleID); err != nil || si == nil {
		t.Errorf("invisible silence after delete = (%+v, %v), want the row still present", si, err)
	}

	status, _, _ = phase6Do(t, srv, http.MethodDelete,
		fmt.Sprintf("/api/v1/alerts/silences/%d", visibleOldID), "op-token", "")
	if status != http.StatusNoContent {
		t.Errorf("delete visible silence = %d, want 204", status)
	}
	if si, err := db.SilenceByID(ctx, visibleOldID); err != nil || si != nil {
		t.Errorf("visible silence after delete = (%+v, %v), want removed", si, err)
	}

	status, _, _ = phase6Do(t, srv, http.MethodDelete,
		"/api/v1/alerts/silences/9999999", "op-token", "")
	if status != http.StatusNotFound {
		t.Errorf("delete absent silence = %d, want 404", status)
	}
}

// TestPhase6EventsFilter covers per-event SSE filtering on replay and live
// delivery: an invisible transition is never delivered.
func TestPhase6EventsFilter(t *testing.T) {
	res := phase6Resolver()
	sw := authz.NewSwapper(res)
	b := bus.New()
	tr := &fakeTransitions{
		oldest: 1, hasOldest: true, highest: 2,
		replay: []model.Transition{
			// id 1 belongs to a monitor alice may not see; id 2 is visible.
			transitionAt(1, phase6Base),
			{
				ID: 2, ResourceKind: model.KindMonitor, ResourceID: "db-a",
				FromState: model.StateUp, ToState: model.StateDown,
				At: phase6Base, ConfigGeneration: 1, Cause: model.CauseCheck,
			},
		},
	}
	srv := New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    sw,
		Authenticator: sw,
		Access:        sw,
		Bus:           b,
		Transitions:   tr,
		Log:           discardLogger(),
	})
	srv.heartbeat = 20 * time.Millisecond

	_, frames := openEvents(t, srv, "/api/v1/events", map[string]string{
		"Authorization": "Bearer alice-token",
		"Last-Event-ID": "0",
	})

	// Replay obeys the same filter: the invisible id 1 is skipped and the first
	// delivered frame is id 2.
	first := nextEventFrame(t, frames)
	if first.id != "2" {
		t.Fatalf("first replayed id = %q, want 2 (invisible id 1 must be skipped)", first.id)
	}

	// The live path filters too.
	b.Publish(busEvent(3, phase6Base))
	b.Publish(bus.Event{
		ID: 4, Kind: model.KindMonitor, ResourceID: "db-a",
		From: model.StateUp, To: model.StateDown, At: phase6Base, Cause: model.CauseCheck,
	})
	live := nextEventFrame(t, frames)
	if live.id != "4" {
		t.Fatalf("first live id = %q, want 4 (invisible id 3 must be skipped)", live.id)
	}
}

// phase6RootResolver returns a resolver with one admin credential that sees
// everything. Published matches the fixture so a narrowed status-only view is
// deterministic.
func phase6RootResolver() *authz.Resolver {
	return authz.NewResolver(authz.ResolverConfig{
		Credentials: []authz.Credential{
			{Name: "root", Role: authz.RoleAdmin, Secret: "root-token"},
		},
		Children:  phase6Children,
		Published: phase6Published(),
	})
}

// TestPhase6EventsCredentialRemoval covers the removal case of the heartbeat
// re-check: once the swapped resolver no longer knows the credential,
// Revalidate fails and the stream closes without a data frame. Anything
// published after the next heartbeat is never delivered.
func TestPhase6EventsCredentialRemoval(t *testing.T) {
	sw := authz.NewSwapper(phase6RootResolver())
	b := bus.New()
	srv := New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    sw,
		Authenticator: sw,
		Access:        sw,
		Bus:           b,
		Transitions:   &fakeTransitions{},
		Log:           discardLogger(),
	})
	srv.heartbeat = 10 * time.Millisecond

	_, frames := openEvents(t, srv, "/api/v1/events",
		map[string]string{"Authorization": "Bearer root-token"})

	// The resolver loses the credential. The next heartbeat must close the
	// stream; only comment frames may be observed before the close.
	sw.Swap(authz.NewResolver(authz.ResolverConfig{}))
	deadline := time.After(2 * time.Second)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				// Closed without a data frame: the revoked credential never
				// delivered an event after the next heartbeat.
				b.Publish(busEvent(1, phase6Base))
				return
			}
			if f.event != "" {
				t.Fatalf("delivered %q after the credential was removed", f.event)
			}
		case <-deadline:
			t.Fatal("the event stream did not close after credential removal")
		}
	}
}

// TestPhase6EventsRoleNarrowing covers the surviving case: the credential is
// still present but its role and grants are narrower. Revalidate returns the
// fresh Principal, so the permission check and the scope use the current role —
// never the stale admin role captured at connect time — and the stream stays
// open while dropping events the narrowed scope cannot see.
func TestPhase6EventsRoleNarrowing(t *testing.T) {
	sw := authz.NewSwapper(phase6RootResolver())
	b := bus.New()
	srv := New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    sw,
		Authenticator: sw,
		Access:        sw,
		Bus:           b,
		Transitions:   &fakeTransitions{},
		Log:           discardLogger(),
	})
	srv.heartbeat = 10 * time.Millisecond

	_, frames := openEvents(t, srv, "/api/v1/events",
		map[string]string{"Authorization": "Bearer root-token"})

	// Same ID and secret, status-only role over group db. Its scope is
	// {group db, monitor db-a}: db-b is unpublished, web is not granted.
	sw.Swap(authz.NewResolver(authz.ResolverConfig{
		Credentials: []authz.Credential{
			{Name: "root", Role: authz.RoleStatusOnly, Secret: "root-token",
				Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "db"}}},
		},
		Children:  phase6Children,
		Published: phase6Published(),
	}))

	// Let a few heartbeats apply the refreshed role and scope before publishing
	// anything, so this test asserts the new policy rather than a timing race.
	time.Sleep(50 * time.Millisecond)

	// web is outside the narrowed grant; db-b is unpublished for status-only;
	// db-a is visible. Only the last one may be delivered.
	b.Publish(bus.Event{ID: 1, Kind: model.KindMonitor, ResourceID: "web",
		From: model.StateUp, To: model.StateDown, At: phase6Base, Cause: model.CauseCheck})
	b.Publish(bus.Event{ID: 2, Kind: model.KindMonitor, ResourceID: "db-b",
		From: model.StateUp, To: model.StateDown, At: phase6Base, Cause: model.CauseCheck})
	b.Publish(bus.Event{ID: 3, Kind: model.KindMonitor, ResourceID: "db-a",
		From: model.StateUp, To: model.StateDown, At: phase6Base, Cause: model.CauseCheck})

	got := nextEventFrame(t, frames)
	if got.id != "3" {
		t.Fatalf("first delivered id = %q, want 3: the stale admin role must not widen the scope", got.id)
	}

	// The connection is still open and keeps delivering the narrowed view.
	b.Publish(bus.Event{ID: 4, Kind: model.KindMonitor, ResourceID: "db-a",
		From: model.StateDown, To: model.StateUp, At: phase6Base, Cause: model.CauseCheck})
	if got := nextEventFrame(t, frames); got.id != "4" {
		t.Fatalf("second delivered id = %q, want 4", got.id)
	}
}

// TestPhase6PublicStatus covers the anonymous public document: 200 without a
// token, published resources only, whitelisted fields only, withheld children
// counted, and 404 when the feature is disabled.
func TestPhase6PublicStatus(t *testing.T) {
	srv := phase6Server(t, phase6Resolver(), true)

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/status", "", "")
	if status != http.StatusOK {
		t.Fatalf("public status = %d, want 200; body=%s", status, raw)
	}
	var doc struct {
		Probe    map[string]json.RawMessage   `json:"probe"`
		Monitors []map[string]json.RawMessage `json:"monitors"`
		Groups   []map[string]json.RawMessage `json:"groups"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode public status: %v", err)
	}
	if got, want := rowIDs(t, doc.Monitors), []string{"api", "db-a", "web"}; !reflect.DeepEqual(got, want) {
		t.Errorf("public monitors = %v, want %v", got, want)
	}
	if got, want := rowIDs(t, doc.Groups), []string{"db"}; !reflect.DeepEqual(got, want) {
		t.Errorf("public groups = %v, want %v", got, want)
	}
	if got, want := rawKeys(t, doc.Probe), []string{"id", "name", "overdue_grace_ms"}; !reflect.DeepEqual(got, want) {
		t.Errorf("public probe keys = %v, want %v", got, want)
	}
	if got, want := rawKeys(t, doc.Monitors[0]), []string{"id", "name", "state"}; !reflect.DeepEqual(got, want) {
		t.Errorf("public monitor keys = %v, want %v", got, want)
	}
	if got, want := rawKeys(t, doc.Groups[0]),
		[]string{"children", "id", "name", "state", "withheld_children"}; !reflect.DeepEqual(got, want) {
		t.Errorf("public group keys = %v, want %v", got, want)
	}

	group := doc.Groups[0]
	var children []string
	if err := json.Unmarshal(group["children"], &children); err != nil {
		t.Fatalf("decode public children: %v", err)
	}
	if want := []string{"db-a"}; !reflect.DeepEqual(children, want) {
		t.Errorf("public children = %v, want %v", children, want)
	}
	if got := intField(t, group, "withheld_children"); got != 1 {
		t.Errorf("public withheld_children = %d, want 1", got)
	}

	// The whitelist is enforced by absence, not by zero values: no diagnostic,
	// URL, latency, policy or weight key may appear anywhere.
	for _, forbidden := range []string{
		"result_class", "latency_ms", "last_check_at", "next_check_at",
		"scheduler_lag_ms", "error", "url", "policy", "tolerate_degraded",
		"weights", "published", "enabled",
	} {
		if strings.Contains(string(raw), `"`+forbidden+`"`) {
			t.Errorf("public status contains forbidden key %q: %s", forbidden, raw)
		}
	}

	disabled := phase6Server(t, phase6Resolver(), false)
	status, _, _ = phase6Do(t, disabled, http.MethodGet, "/api/v1/status", "", "")
	if status != http.StatusNotFound {
		t.Errorf("disabled public status = %d, want 404", status)
	}
}

func boolField(t *testing.T, row map[string]json.RawMessage, key string) bool {
	t.Helper()
	var v bool
	if err := json.Unmarshal(row[key], &v); err != nil {
		t.Fatalf("decode %s: %v (raw %s)", key, err, row[key])
	}
	return v
}
