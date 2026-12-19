package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// fakeProvider is a SnapshotProvider that counts how often it was asked and
// returns whatever the test told it to. It is how these tests tell "the handler
// ran" from "the handler did not run".
type fakeProvider struct {
	mu    sync.Mutex
	calls int
	snap  engine.Snapshot
	err   error
}

func (p *fakeProvider) Snapshot(context.Context) (engine.Snapshot, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return p.snap, p.err
}

func (p *fakeProvider) callsMade() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// allowAll grants every permission. It stands in for the Phase 6 Authorizer so
// the handler itself can be asserted; it is never wired in production.
type allowAll struct{}

func (allowAll) Authorize(context.Context, authz.Principal, authz.Permission, authz.ResourceRef) error {
	return nil
}

// recordingAuthz grants everything and records the permissions it was asked
// about, so a test can assert which permission a route declared.
type recordingAuthz struct {
	mu    sync.Mutex
	perms []authz.Permission
}

func (a *recordingAuthz) Authorize(_ context.Context, _ authz.Principal, perm authz.Permission, _ authz.ResourceRef) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.perms = append(a.perms, perm)
	return nil
}

func (a *recordingAuthz) asked() []authz.Permission {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]authz.Permission(nil), a.perms...)
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// get performs one request against a server and returns its status and body.
func get(t *testing.T, srv *Server, path string) (int, []byte, http.Header) {
	t.Helper()
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)

	resp, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body of GET %s: %v", path, err)
	}
	return resp.StatusCode, body, resp.Header
}

// objectKeys returns a JSON object's top-level keys, sorted.
func objectKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("decode JSON object: %v; raw=%s", err, raw)
	}
	keys := make([]string, 0, len(obj))
	for key := range obj {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// TestUndeclaredRouteIsNotFound covers §14.2: a route nobody declared does not
// exist, and no handler runs. The check is asserted from Phase 1 onward so it
// can never be omitted later.
func TestUndeclaredRouteIsNotFound(t *testing.T) {
	provider := &fakeProvider{}
	srv := New(Deps{Provider: provider, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Log: discardLogger()})

	status, _, _ := get(t, srv, "/api/v1/nope")
	if status != http.StatusNotFound {
		t.Errorf("status = %d, want %d for an undeclared route", status, http.StatusNotFound)
	}
	if provider.callsMade() != 0 {
		t.Errorf("provider was asked %d times, want 0: no handler may run for an undeclared route", provider.callsMade())
	}
}

// TestSnapshotDeniedByDefault covers the D25 boundary: with DenyAll in place the
// documented endpoint answers 403 and the handler never runs. Every endpoint
// answering 403 is the correct Phase 1 behaviour, not a gap.
func TestSnapshotDeniedByDefault(t *testing.T) {
	provider := &fakeProvider{}
	srv := New(Deps{Provider: provider, Authorizer: authz.DenyAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Log: discardLogger()})

	status, body, _ := get(t, srv, "/api/v1/state")
	if status != http.StatusForbidden {
		t.Fatalf("status = %d, want %d; body=%q", status, http.StatusForbidden, body)
	}
	if provider.callsMade() != 0 {
		t.Errorf("provider was asked %d times, want 0: a denied request must not reach the handler", provider.callsMade())
	}
	// §11.4, §13: a denial does not disclose what it was denied for.
	if got := string(body); got != "forbidden\n" {
		t.Errorf("body = %q, want %q", got, "forbidden\n")
	}
}

// TestSnapshotDocumentShape covers §10.2's required fields with a permissive
// Authorizer: the keys are the documented ones, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, group degraded_children and
// monitor next_check_at are present, and timestamps are RFC 3339 UTC.
func TestSnapshotDocumentShape(t *testing.T) {
	base := time.Date(2026, 10, 17, 9, 0, 0, 0, time.UTC)
	tolerate := 0
	provider := &fakeProvider{snap: engine.Snapshot{
		GeneratedAt: base.Add(time.Minute),
		Monitors: []engine.MonitorView{
			{
				ID:           "web",
				Name:         "web",
				State:        model.StateUp,
				ResultClass:  model.ResultOK,
				LastCheckAt:  base,
				NextCheckAt:  base.Add(30 * time.Second),
				LatencyMS:    12,
				SchedulerLag: 250 * time.Millisecond,
				Enabled:      true,
				Published:    true,
			},
			{
				ID:      "never-checked",
				Name:    "never-checked",
				State:   model.StateUnknown,
				Enabled: true,
			},
		},
		Groups: []engine.GroupView{{
			ID:               "edge",
			Name:             "edge",
			State:            model.StateDegraded,
			Policy:           model.PolicyAll,
			TolerateDegraded: &tolerate,
			DegradedFloor:    1,
			DegradedChildren: 1,
			ConfigGeneration: 1,
			Children:         []string{"web", "never-checked"},
		}},
	}}
	auth := &recordingAuthz{}
	srv := New(Deps{Provider: provider, Authorizer: auth, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Log: discardLogger()})

	status, body, header := get(t, srv, "/api/v1/state")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	if got := header.Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if provider.callsMade() != 1 {
		t.Errorf("provider calls = %d, want 1", provider.callsMade())
	}
	// §11.3/§11.4: the document carries groups, so the route requires both
	// monitor.read and group.read, checked in declaration order.
	wantPerms := []authz.Permission{authz.PermMonitorRead, authz.PermGroupRead}
	if got := auth.asked(); !reflect.DeepEqual(got, wantPerms) {
		t.Errorf("permissions checked = %v, want %v", got, wantPerms)
	}

	wantTop := []string{"generated_at", "groups", "monitors", "probe"}
	if got := objectKeys(t, body); !reflect.DeepEqual(got, wantTop) {
		t.Errorf("top-level keys = %v, want %v", got, wantTop)
	}

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode document: %v", err)
	}
	if got, want := string(doc["generated_at"]), `"2026-10-17T09:01:00Z"`; got != want {
		t.Errorf("generated_at = %s, want %s", got, want)
	}
	// The probe block is present on every document and never empty, because the
	// panel's client-side store is keyed by probe id (D17).
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(doc["probe"], &probe); err != nil {
		t.Fatalf("decode probe: %v", err)
	}
	if got := keysOf(probe); !reflect.DeepEqual(got, []string{"id", "name", "overdue_grace_ms"}) {
		t.Errorf("probe keys = %v, want [id name overdue_grace_ms]", got)
	}
	if got, want := string(probe["id"]), `"local"`; got != want {
		t.Errorf("probe.id = %s, want %s without a configured name", got, want)
	}

	var monitors []map[string]json.RawMessage
	if err := json.Unmarshal(doc["monitors"], &monitors); err != nil {
		t.Fatalf("decode monitors: %v", err)
	}
	if len(monitors) != 2 {
		t.Fatalf("monitors = %d, want 2", len(monitors))
	}
	wantMonitor := []string{
		"enabled", "error", "id", "interval_ms", "last_check_at", "latency_ms",
		"max_age_ms", "name", "next_check_at", "published", "result_class",
		"scheduler_lag_ms", "state", "type",
	}
	if got := keysOf(monitors[0]); !reflect.DeepEqual(got, wantMonitor) {
		t.Errorf("monitor keys = %v, want %v", got, wantMonitor)
	}
	if got, want := string(monitors[0]["next_check_at"]), `"2026-10-17T09:00:30Z"`; got != want {
		t.Errorf("next_check_at = %s, want %s", got, want)
	}
	if got, want := string(monitors[0]["last_check_at"]), `"2026-10-17T09:00:00Z"`; got != want {
		t.Errorf("last_check_at = %s, want %s", got, want)
	}
	if got, want := string(monitors[0]["scheduler_lag_ms"]), `250`; got != want {
		t.Errorf("scheduler_lag_ms = %s, want %s", got, want)
	}
	if got, want := string(monitors[0]["result_class"]), `"ok"`; got != want {
		t.Errorf("result_class = %s, want %s", got, want)
	}
	// A monitor that has never been checked has no check time, and the document
	// says so with null rather than with a timestamp the probe never observed.
	if got, want := string(monitors[1]["last_check_at"]), "null"; got != want {
		t.Errorf("never-checked last_check_at = %s, want %s", got, want)
	}
	if got, want := string(monitors[1]["next_check_at"]), "null"; got != want {
		t.Errorf("never-checked next_check_at = %s, want %s", got, want)
	}
	if got, want := string(monitors[1]["state"]), `"UNKNOWN"`; got != want {
		t.Errorf("never-checked state = %s, want %s", got, want)
	}

	var groups []map[string]json.RawMessage
	if err := json.Unmarshal(doc["groups"], &groups); err != nil {
		t.Fatalf("decode groups: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("groups = %d, want 1", len(groups))
	}
	wantGroup := []string{
		"available_weight", "children", "config_generation", "degraded_children",
		"degraded_floor", "down_children", "id", "name", "policy", "published",
		"quorum_threshold", "state", "tolerate_degraded", "total_weight",
		"unknown_children", "unknown_weight", "up_children", "weights",
		"weights_complete", "withheld_children",
	}
	if got := keysOf(groups[0]); !reflect.DeepEqual(got, wantGroup) {
		t.Errorf("group keys = %v, want %v", got, wantGroup)
	}
	if got, want := string(groups[0]["degraded_children"]), "1"; got != want {
		t.Errorf("degraded_children = %s, want %s", got, want)
	}
	// §12.1: the child counts and the effective quorum threshold are what let
	// the panel say which threshold decided the state. ALL derives its
	// threshold from the enabled child count (2), and of the two children one
	// is UP ("web") and one is UNKNOWN ("never-checked").
	if got, want := string(groups[0]["quorum_threshold"]), "2"; got != want {
		t.Errorf("quorum_threshold = %s, want %s (ALL derives n)", got, want)
	}
	if got, want := string(groups[0]["up_children"]), "1"; got != want {
		t.Errorf("up_children = %s, want %s", got, want)
	}
	if got, want := string(groups[0]["down_children"]), "0"; got != want {
		t.Errorf("down_children = %s, want %s", got, want)
	}
	if got, want := string(groups[0]["unknown_children"]), "1"; got != want {
		t.Errorf("unknown_children = %s, want %s", got, want)
	}
	if got, want := string(groups[0]["tolerate_degraded"]), "0"; got != want {
		t.Errorf("tolerate_degraded = %s, want %s (an explicit 0 is the strict setting, §6.4)", got, want)
	}
	if got, want := string(groups[0]["policy"]), `"all"`; got != want {
		t.Errorf("policy = %s, want %s", got, want)
	}
	if got, want := string(groups[0]["children"]), `["web","never-checked"]`; got != want {
		t.Errorf("children = %s, want %s", got, want)
	}
}

// keysOf returns an already-decoded object's keys, sorted.
func keysOf(obj map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(obj))
	for key := range obj {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// allowOnly grants one permission and denies the rest. It models a principal
// that holds monitor.read but not group.read.
type allowOnly struct{ perm authz.Permission }

func (a allowOnly) Authorize(_ context.Context, _ authz.Principal, perm authz.Permission, _ authz.ResourceRef) error {
	if perm == a.perm {
		return nil
	}
	return authz.ErrDenied
}

// TestSnapshotRequiresBothPermissions covers §11.3/§11.4: the snapshot document
// includes group rows, so monitor.read alone is not enough. A principal without
// group.read is denied before the provider is consulted, and the denial does not
// enumerate the resources it protects.
func TestSnapshotRequiresBothPermissions(t *testing.T) {
	for _, perm := range []authz.Permission{authz.PermMonitorRead, authz.PermGroupRead} {
		t.Run(string(perm), func(t *testing.T) {
			provider := &fakeProvider{}
			srv := New(Deps{Provider: provider, Authorizer: allowOnly{perm: perm}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Log: discardLogger()})

			status, body, _ := get(t, srv, "/api/v1/state")
			if status != http.StatusForbidden {
				t.Fatalf("status = %d, want %d with only %q; body=%q",
					status, http.StatusForbidden, perm, body)
			}
			if got := provider.callsMade(); got != 0 {
				t.Errorf("provider was asked %d times, want 0: the route gate must run before the handler", got)
			}
			if got := string(body); got != "forbidden\n" {
				t.Errorf("body = %q, want %q", got, "forbidden\n")
			}
		})
	}
}

// TestSnapshotUnlimitedToleranceIsNull covers the §6.4 distinction the document
// must preserve: an omitted budget is unlimited, and an explicit 0 is strict.
func TestSnapshotUnlimitedToleranceIsNull(t *testing.T) {
	provider := &fakeProvider{snap: engine.Snapshot{
		GeneratedAt: time.Date(2026, 10, 17, 9, 0, 0, 0, time.UTC),
		Groups: []engine.GroupView{{
			ID: "edge", State: model.StateUp, Policy: model.PolicyAny, DegradedFloor: 1,
		}},
	}}
	srv := New(Deps{Provider: provider, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Log: discardLogger()})

	_, body, _ := get(t, srv, "/api/v1/state")
	var doc struct {
		Groups []map[string]json.RawMessage `json:"groups"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := string(doc.Groups[0]["tolerate_degraded"]), "null"; got != want {
		t.Errorf("tolerate_degraded = %s, want %s for an unlimited budget", got, want)
	}
}

// TestSnapshotErrorIsBoundedAndGeneric covers §10.1 and §13: a provider failure
// is answered consistently and reveals nothing about the failure.
func TestSnapshotErrorIsBoundedAndGeneric(t *testing.T) {
	provider := &fakeProvider{err: context.DeadlineExceeded}
	srv := New(Deps{Provider: provider, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Log: discardLogger()})

	status, body, _ := get(t, srv, "/api/v1/state")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", status, http.StatusServiceUnavailable)
	}
	if got, want := string(body), "snapshot unavailable\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// TestNewPanicsOnMissingDeps covers the two construction-time guards: a nil
// provider would panic on the first request, and a nil Authorizer would be the
// fail-open hole deny-by-default exists to prevent (D25).
func TestNewPanicsOnMissingDeps(t *testing.T) {
	for _, tc := range []struct {
		name string
		deps Deps
	}{
		{"nil provider", Deps{Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}}},
		{"nil authorizer", Deps{Provider: &fakeProvider{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}}},
		{"nil authenticator", Deps{Provider: &fakeProvider{}, Authorizer: allowAll{}, Access: authz.AllowAll{}}},
		{"nil scope provider", Deps{Provider: &fakeProvider{}, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("New(%s) did not panic", tc.name)
				}
			}()
			_ = New(tc.deps)
		})
	}
}

// TestSnapshotProbeBlock covers D17: the document names the probe it came from,
// because the panel keys its client-side store by probe id, and an unnamed
// probe still reports a usable identity.
func TestSnapshotProbeBlock(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *config.Config
		want string
	}{
		{"configured name", &config.Config{Risu: config.Risu{Name: "edge-1"}}, `{"id":"edge-1","name":"edge-1","overdue_grace_ms":0}`},
		{"configured public url", &config.Config{Risu: config.Risu{Name: "edge-1", PublicURL: "https://probe.example.com"}},
			`{"id":"edge-1","name":"edge-1","public_url":"https://probe.example.com","overdue_grace_ms":0}`},
		{"empty config", &config.Config{}, `{"id":"local","name":"local","overdue_grace_ms":0}`},
		{"no config", nil, `{"id":"local","name":"local","overdue_grace_ms":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &fakeProvider{snap: engine.Snapshot{GeneratedAt: time.Date(2026, 10, 17, 9, 0, 0, 0, time.UTC)}}
			srv := New(Deps{Provider: provider, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Config: tc.cfg, Log: discardLogger()})

			_, body, _ := get(t, srv, "/api/v1/state")
			var doc map[string]json.RawMessage
			if err := json.Unmarshal(body, &doc); err != nil {
				t.Fatalf("decode document: %v", err)
			}
			if got := string(doc["probe"]); got != tc.want {
				t.Errorf("probe = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestSnapshotProbePublicURLStatusOnly covers the status-only projection: the
// probe object is shared with the full document, so the configured public_url
// is present there too. It is the probe's address, not resource evidence, so
// the reduced role may see it.
func TestSnapshotProbePublicURLStatusOnly(t *testing.T) {
	provider := &fakeProvider{snap: engine.Snapshot{GeneratedAt: time.Date(2026, 10, 17, 9, 0, 0, 0, time.UTC)}}
	access := staticAccess{scope: authz.Scope{StatusOnly: true, Resources: map[authz.ResourceRef]bool{
		{Kind: model.KindMonitor, ID: "a"}: true,
	}}}
	srv := New(Deps{
		Provider: provider, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: access,
		Config: &config.Config{Risu: config.Risu{Name: "edge-1", PublicURL: "https://probe.example.com"}},
		Log:    discardLogger(),
	})

	_, body, _ := get(t, srv, "/api/v1/state")
	var doc struct {
		Probe probeReport `json:"probe"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode document: %v", err)
	}
	if doc.Probe.PublicURL != "https://probe.example.com" {
		t.Errorf("status-only probe.public_url = %q, want the configured URL", doc.Probe.PublicURL)
	}
}

// TestSnapshotProbeOverdueGrace covers the panel's overdue grace: the snapshot
// advertises the configured `risu.overdue_grace` in milliseconds, and the
// status-only document carries the same probe object because the value is
// presentation, not resource evidence.
func TestSnapshotProbeOverdueGrace(t *testing.T) {
	provider := &fakeProvider{snap: engine.Snapshot{GeneratedAt: time.Date(2026, 10, 17, 9, 0, 0, 0, time.UTC)}}
	srv := New(Deps{
		Provider: provider, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{},
		Config: &config.Config{Risu: config.Risu{Name: "edge-1", OverdueGrace: 12 * time.Second}},
		Log:    discardLogger(),
	})

	_, body, _ := get(t, srv, "/api/v1/state")
	var doc struct {
		Probe probeReport `json:"probe"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode document: %v", err)
	}
	if doc.Probe.OverdueGraceMS != 12000 {
		t.Errorf("probe.overdue_grace_ms = %d, want 12000", doc.Probe.OverdueGraceMS)
	}

	access := staticAccess{scope: authz.Scope{StatusOnly: true, Resources: map[authz.ResourceRef]bool{
		{Kind: model.KindMonitor, ID: "a"}: true,
	}}}
	statusOnly := New(Deps{
		Provider: provider, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: access,
		Config: &config.Config{Risu: config.Risu{Name: "edge-1", OverdueGrace: 12 * time.Second}},
		Log:    discardLogger(),
	})
	_, body, _ = get(t, statusOnly, "/api/v1/state")
	var reduced struct {
		Probe probeReport `json:"probe"`
	}
	if err := json.Unmarshal(body, &reduced); err != nil {
		t.Fatalf("decode status-only document: %v", err)
	}
	if reduced.Probe.OverdueGraceMS != 12000 {
		t.Errorf("status-only probe.overdue_grace_ms = %d, want 12000", reduced.Probe.OverdueGraceMS)
	}
}

// TestSnapshotGroupThresholds covers §12.1's "quorum threshold ... and which
// one the current state was decided by": ALL and ANY derive their threshold
// from the enabled child count and are answerable from the snapshot alone,
// while QUORUM and WEIGHTED need the configured value the engine snapshot
// deliberately does not carry (§10.2) and which Deps.Config supplies.
func TestSnapshotGroupThresholds(t *testing.T) {
	provider := &fakeProvider{snap: engine.Snapshot{
		GeneratedAt: time.Date(2026, 10, 17, 9, 0, 0, 0, time.UTC),
		Monitors: []engine.MonitorView{
			{ID: "a", State: model.StateUp, Enabled: true},
			{ID: "b", State: model.StateDown, Enabled: true},
			{ID: "c", State: model.StateDegraded, Enabled: true},
		},
		Groups: []engine.GroupView{
			{ID: "all-g", Name: "all-g", Policy: model.PolicyAll, Children: []string{"a", "b", "c"}},
			{ID: "any-g", Name: "any-g", Policy: model.PolicyAny, Children: []string{"a"}},
			{ID: "q-g", Name: "q-g", Policy: model.PolicyQuorum, Children: []string{"a", "b", "c"}},
			{ID: "w-g", Name: "w-g", Policy: model.PolicyWeighted, Children: []string{"a", "b"}},
		},
	}}

	cfg := &config.Config{GroupByID: map[string]*config.Group{
		"q-g": {ID: "q-g", Policy: model.PolicyQuorum, QuorumThreshold: 2},
		"w-g": {ID: "w-g", Policy: model.PolicyWeighted, QuorumThreshold: 10},
	}}
	srv := New(Deps{Provider: provider, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Config: cfg, Log: discardLogger()})

	_, body, _ := get(t, srv, "/api/v1/state")
	groups := decodeGroups(t, body)
	wantQuorum := map[string]int{"all-g": 3, "any-g": 1, "q-g": 2, "w-g": 10}
	for _, g := range groups {
		if got, want := intField(t, g.raw, "quorum_threshold"), wantQuorum[g.id]; got != want {
			t.Errorf("group %s quorum_threshold = %d, want %d", g.id, got, want)
		}
	}
	// The child counts come from this document's own children states: a is UP,
	// b is DOWN, c is DEGRADED and is therefore counted by degraded_children
	// alone, not as UP.
	for _, id := range []string{"all-g", "q-g"} {
		g := groupByID(t, groups, id)
		if got := intField(t, g, "up_children"); got != 1 {
			t.Errorf("%s up_children = %d, want 1", id, got)
		}
		if got := intField(t, g, "down_children"); got != 1 {
			t.Errorf("%s down_children = %d, want 1", id, got)
		}
		if got := intField(t, g, "unknown_children"); got != 0 {
			t.Errorf("%s unknown_children = %d, want 0", id, got)
		}
	}
}

// TestSnapshotThresholdsWithoutConfig documents the degradation Deps.Config is
// optional for: ALL and ANY stay correct because their threshold is derived,
// and a QUORUM or WEIGHTED group reports 0, which a consumer must read as "not
// reported" rather than as a threshold of zero.
func TestSnapshotThresholdsWithoutConfig(t *testing.T) {
	provider := &fakeProvider{snap: engine.Snapshot{
		GeneratedAt: time.Date(2026, 10, 17, 9, 0, 0, 0, time.UTC),
		Monitors:    []engine.MonitorView{{ID: "a", State: model.StateUp, Enabled: true}},
		Groups: []engine.GroupView{
			{ID: "all-g", Policy: model.PolicyAll, Children: []string{"a"}},
			{ID: "q-g", Policy: model.PolicyQuorum, Children: []string{"a"}},
		},
	}}
	srv := New(Deps{Provider: provider, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Log: discardLogger()})

	_, body, _ := get(t, srv, "/api/v1/state")
	groups := decodeGroups(t, body)
	if got := intField(t, groupByID(t, groups, "all-g"), "quorum_threshold"); got != 1 {
		t.Errorf("ALL quorum_threshold = %d, want the derived 1", got)
	}
	if got := intField(t, groupByID(t, groups, "q-g"), "quorum_threshold"); got != 0 {
		t.Errorf("QUORUM quorum_threshold = %d, want 0 without configuration", got)
	}
}

// TestSnapshotGroupWeights covers the Phase 5 "snapshot weight evidence": a
// WEIGHTED verdict is only verifiable from the document if the weights and the
// weight sums travel with it. The JSON key names are fixed by the panel and the
// CLI, so they are asserted literally; ALL and ANY state their §6.2 unit
// weights as well.
func TestSnapshotGroupWeights(t *testing.T) {
	provider := &fakeProvider{snap: engine.Snapshot{
		GeneratedAt: time.Date(2026, 10, 17, 9, 0, 0, 0, time.UTC),
		Groups: []engine.GroupView{
			{
				ID:              "w-g",
				Name:            "w-g",
				State:           model.StateDegraded,
				Policy:          model.PolicyWeighted,
				Children:        []string{"db-a", "db-b"},
				Weights:         map[string]int{"db-a": 5, "db-b": 2},
				AvailableWeight: 5,
				UnknownWeight:   0,
				TotalWeight:     7,
			},
			{ID: "all-g", Name: "all-g", State: model.StateUp, Policy: model.PolicyAll, Children: []string{"db-a"}},
			{ID: "any-g", Name: "any-g", State: model.StateUp, Policy: model.PolicyAny, Children: []string{"db-a"}},
		},
	}}
	srv := New(Deps{Provider: provider, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Log: discardLogger()})

	_, body, _ := get(t, srv, "/api/v1/state")
	groups := decodeGroups(t, body)

	// A WEIGHTED group carries its configured weights and the three sums, under
	// the exact snake_case keys the panel and CLI read.
	w := groupByID(t, groups, "w-g")
	for key, want := range map[string]int{"available_weight": 5, "unknown_weight": 0, "total_weight": 7} {
		if got := intField(t, w, key); got != want {
			t.Errorf("w-g %s = %d, want %d", key, got, want)
		}
	}
	var gotWeights map[string]int
	if err := json.Unmarshal(w["weights"], &gotWeights); err != nil {
		t.Fatalf("decode w-g weights: %v", err)
	}
	if want := map[string]int{"db-a": 5, "db-b": 2}; !reflect.DeepEqual(gotWeights, want) {
		t.Errorf("w-g weights = %v, want %v", gotWeights, want)
	}

	// ALL and ANY configure no weights, but the keys are still present and the
	// document states the §6.2 unit default for each child (1) and zero sums, so
	// a consumer never has to special-case their absence.
	for _, id := range []string{"all-g", "any-g"} {
		g := groupByID(t, groups, id)
		var weights map[string]int
		if err := json.Unmarshal(g["weights"], &weights); err != nil {
			t.Fatalf("decode %s weights: %v", id, err)
		}
		if want := map[string]int{"db-a": 1}; !reflect.DeepEqual(weights, want) {
			t.Errorf("%s weights = %v, want the unit default %v", id, weights, want)
		}
		for key, want := range map[string]int{"available_weight": 0, "unknown_weight": 0, "total_weight": 0} {
			if got := intField(t, g, key); got != want {
				t.Errorf("%s %s = %d, want %d", id, key, got, want)
			}
		}
	}
}

// TestSnapshotGroupWeightsDoNotAliasEngine covers the ownership rule: the
// document is built for an encoder and then handed to callers, so it copies the
// engine's weights map rather than sharing it.
func TestSnapshotGroupWeightsDoNotAliasEngine(t *testing.T) {
	engineWeights := map[string]int{"a": 3}
	snap := engine.Snapshot{
		GeneratedAt: time.Date(2026, 10, 17, 9, 0, 0, 0, time.UTC),
		Groups: []engine.GroupView{{
			ID: "g", Name: "g", Policy: model.PolicyWeighted,
			Children: []string{"a"}, Weights: engineWeights,
		}},
	}
	srv := New(Deps{Provider: &fakeProvider{}, Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Log: discardLogger()})

	doc := srv.snapshotDocument(snap)
	doc.Groups[0].Weights["a"] = 99
	if got := engineWeights["a"]; got != 3 {
		t.Errorf("engine weights changed to %d through the returned document", got)
	}
}

// groupDoc is one decoded group row, kept with its id so the assertions above
// can name the group they are talking about.
type groupDoc struct {
	id  string
	raw map[string]json.RawMessage
}

func decodeGroups(t *testing.T, body []byte) []groupDoc {
	t.Helper()
	var doc struct {
		Groups []map[string]json.RawMessage `json:"groups"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode groups: %v", err)
	}
	out := make([]groupDoc, 0, len(doc.Groups))
	for _, g := range doc.Groups {
		var id string
		if err := json.Unmarshal(g["id"], &id); err != nil {
			t.Fatalf("decode group id: %v", err)
		}
		out = append(out, groupDoc{id: id, raw: g})
	}
	return out
}

func groupByID(t *testing.T, groups []groupDoc, id string) map[string]json.RawMessage {
	t.Helper()
	for _, g := range groups {
		if g.id == id {
			return g.raw
		}
	}
	t.Fatalf("group %q not in the document", id)
	return nil
}

func intField(t *testing.T, obj map[string]json.RawMessage, key string) int {
	t.Helper()
	var n int
	if err := json.Unmarshal(obj[key], &n); err != nil {
		t.Fatalf("decode %s: %v", key, err)
	}
	return n
}
