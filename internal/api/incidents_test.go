package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// incidentBase is the pinned "now" the incident and silence tests project
// against, so an open incident's duration is deterministic.
var incidentBase = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

// fakeIncidents is an IncidentStore that returns whatever the test told it to
// and records how it was asked. No SQLite is involved: the store's SQL is its
// own test surface, and these tests assert the handler's projection and the
// filters it passes through.
type fakeIncidents struct {
	rows    []store.Incident
	byID    map[int64]*store.Incident
	listErr error
	readErr error
	ackErr  error

	mu       sync.Mutex
	filter   store.IncidentFilter
	listCall int
	ackIDs   []int64
	ackAt    time.Time
}

// pageFixture applies the store's LIMIT and OFFSET to a fixture slice, so a
// fake answers like the real query: a caller that does not page sees only the
// first page, whatever the fixture holds beyond it (§10.2, D10.9).
func pageFixture[T any](rows []T, limit, offset int) []T {
	if offset < 0 {
		offset = 0
	}
	if offset >= len(rows) {
		return nil
	}
	rows = rows[offset:]
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
	}
	return rows
}

// restrictVisible applies the store's visibility contract to a fixture slice:
// an unrestricted filter keeps every row, a non-nil set keeps only its
// resources, and AllVisible ignores the set. The fake must do this before
// pageFixture, because the real query filters in SQL before LIMIT (§10.2,
// D11.5).
func restrictVisible[T any](rows []T, allVisible bool, visible []model.ResourceRef, ref func(T) model.ResourceRef) []T {
	if allVisible || visible == nil {
		return rows
	}
	allowed := make(map[model.ResourceRef]bool, len(visible))
	for _, r := range visible {
		allowed[r] = true
	}
	out := make([]T, 0, len(rows))
	for _, row := range rows {
		if allowed[ref(row)] {
			out = append(out, row)
		}
	}
	return out
}

func (f *fakeIncidents) Incidents(_ context.Context, filter store.IncidentFilter) ([]store.Incident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCall++
	f.filter = filter
	rows := f.rows
	if filter.OpenOnly || filter.ResolvedOnly {
		rows = make([]store.Incident, 0, len(f.rows))
		for _, in := range f.rows {
			if filter.OpenOnly && !in.ResolvedAt.IsZero() {
				continue
			}
			if filter.ResolvedOnly && in.ResolvedAt.IsZero() {
				continue
			}
			rows = append(rows, in)
		}
	}
	rows = restrictVisible(rows, filter.AllVisible, filter.Visible, func(in store.Incident) model.ResourceRef {
		return model.ResourceRef{Kind: in.ResourceKind, ID: in.ResourceID}
	})
	return pageFixture(rows, filter.Limit, filter.Offset), f.listErr
}

func (f *fakeIncidents) IncidentByID(_ context.Context, id int64) (*store.Incident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	in, ok := f.byID[id]
	if !ok {
		return nil, store.ErrIncidentNotFound
	}
	return in, nil
}

func (f *fakeIncidents) AcknowledgeIncident(_ context.Context, id int64, at time.Time) (*store.Incident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ackIDs = append(f.ackIDs, id)
	f.ackAt = at
	if f.ackErr != nil {
		return nil, f.ackErr
	}
	in, ok := f.byID[id]
	if !ok {
		return nil, store.ErrIncidentNotFound
	}
	if in.AcknowledgedAt.IsZero() {
		in.AcknowledgedAt = at.UTC().Truncate(time.Second)
	}
	return in, nil
}

func (f *fakeIncidents) lastFilter() store.IncidentFilter {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.filter
}

// calls is the number of Incidents calls. D11.5 requires exactly one call with
// the visibility restriction in the query, never a paging loop.
func (f *fakeIncidents) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCall
}

func (f *fakeIncidents) acks() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.ackIDs...)
}

// fakeSilences is a SilenceStore with the same "record the call, return the
// fixture" contract as fakeIncidents.
type fakeSilences struct {
	rows      []store.Silence
	createErr error
	listErr   error
	lookupErr error
	deleteErr error

	mu         sync.Mutex
	created    []store.Silence
	deleted    []int64
	listFilter store.SilenceFilter
	listCall   int
	nextID     int64
}

func (f *fakeSilences) CreateSilence(_ context.Context, s store.Silence) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return 0, f.createErr
	}
	f.created = append(f.created, s)
	f.nextID++
	return f.nextID, nil
}

func (f *fakeSilences) SilencesPage(_ context.Context, filter store.SilenceFilter) ([]store.Silence, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCall++
	f.listFilter = filter
	rows := restrictVisible(f.rows, filter.AllVisible, filter.Visible, func(si store.Silence) model.ResourceRef {
		return model.ResourceRef{Kind: si.ResourceKind, ID: si.ResourceID}
	})
	return pageFixture(rows, filter.Limit, filter.Offset), f.listErr
}

// lastFilter is the filter the listing was asked for.
func (f *fakeSilences) lastFilter() store.SilenceFilter {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listFilter
}

// calls is the number of SilencesPage calls: one per listing, never one per
// page of invisible rows (D11.5).
func (f *fakeSilences) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCall
}

func (f *fakeSilences) SilenceByID(_ context.Context, id int64) (*store.Silence, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	for i := range f.rows {
		if f.rows[i].ID == id {
			si := f.rows[i]
			return &si, nil
		}
	}
	return nil, nil
}

func (f *fakeSilences) DeleteSilence(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	return f.deleteErr
}

func (f *fakeSilences) createdSilences() []store.Silence {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.Silence(nil), f.created...)
}

func (f *fakeSilences) deletedIDs() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.deleted...)
}

// incidentServer builds a server whose snapshot declares monitor "api" and
// group "edge", so silence creation can resolve both.
func incidentServer(t *testing.T, inc IncidentStore, sil SilenceStore, auth authz.Authorizer) *Server {
	t.Helper()
	if auth == nil {
		auth = allowAll{}
	}
	provider := &fakeProvider{snap: engine.Snapshot{
		GeneratedAt: incidentBase,
		Monitors:    []engine.MonitorView{{ID: "api", Name: "api", State: model.StateDown, Enabled: true}},
		Groups:      []engine.GroupView{{ID: "edge", Name: "edge", State: model.StateUp, Policy: model.PolicyAll}},
	}}
	srv := New(Deps{Provider: provider, Authorizer: auth, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, Incidents: inc, Silences: sil, Log: discardLogger()})
	srv.now = func() time.Time { return incidentBase }
	return srv
}

// request performs one method request against a server and returns the status,
// body and headers. It is the POST/DELETE counterpart of api_test.go's get.
func request(t *testing.T, srv *Server, method, path, body string) (int, []byte, http.Header) {
	t.Helper()
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)

	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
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
		t.Fatalf("read body of %s %s: %v", method, path, err)
	}
	return resp.StatusCode, raw, resp.Header
}

// incidentFixtures returns one open monitor incident and one resolved group
// incident. The open one has no resolved_at and no acknowledgement; the closed
// one has both, so the null-versus-timestamp projection is exercised.
func incidentFixtures() *fakeIncidents {
	open := store.Incident{
		ID: 1, ResourceKind: model.KindMonitor, ResourceID: "api",
		OpenedAt: incidentBase.Add(-time.Hour), ResultClass: model.ResultUnreachable,
		Cause: model.CauseCheck, Class: "target_unreachable",
	}
	resolved := store.Incident{
		ID: 2, ResourceKind: model.KindGroup, ResourceID: "edge",
		OpenedAt:       incidentBase.Add(-2 * time.Hour),
		ResolvedAt:     incidentBase.Add(-time.Hour),
		AcknowledgedAt: incidentBase.Add(-30 * time.Minute),
		ResultClass:    model.ResultConfigError,
		Cause:          model.CauseReload,
		Class:          "config_error",
	}
	return &fakeIncidents{
		rows: []store.Incident{open, resolved},
		byID: map[int64]*store.Incident{1: &open, 2: &resolved},
	}
}

// TestIncidentListWireShape covers GET /api/v1/incidents: the bounded listing
// document, the stable snake_case incident shape, null timestamps for an open
// incident, and the duration measured to now.
func TestIncidentListWireShape(t *testing.T) {
	inc := incidentFixtures()
	srv := incidentServer(t, inc, &fakeSilences{}, nil)

	status, body, header := request(t, srv, http.MethodGet, "/api/v1/incidents", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	if got := header.Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}

	var doc struct {
		Incidents []map[string]json.RawMessage `json:"incidents"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	if len(doc.Incidents) != 2 {
		t.Fatalf("incidents = %d, want 2", len(doc.Incidents))
	}
	wantKeys := []string{
		"acknowledged_at", "cause", "class", "duration_seconds", "id",
		"open", "opened_at", "resolved_at", "resource", "result_class",
	}
	if got := keysOf(doc.Incidents[0]); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("incident keys = %v, want %v", got, wantKeys)
	}
	if got, want := string(doc.Incidents[0]["resource"]), `{"id":"api","kind":"monitor"}`; got != want {
		t.Errorf("resource = %s, want %s", got, want)
	}
	if got, want := string(doc.Incidents[0]["opened_at"]), `"2026-10-19T11:00:00Z"`; got != want {
		t.Errorf("opened_at = %s, want %s", got, want)
	}
	if got, want := string(doc.Incidents[0]["resolved_at"]), "null"; got != want {
		t.Errorf("open resolved_at = %s, want %s", got, want)
	}
	if got, want := string(doc.Incidents[0]["acknowledged_at"]), "null"; got != want {
		t.Errorf("unacknowledged acknowledged_at = %s, want %s", got, want)
	}
	if got, want := string(doc.Incidents[0]["duration_seconds"]), "3600"; got != want {
		t.Errorf("open duration_seconds = %s, want %s", got, want)
	}
	if got, want := string(doc.Incidents[0]["open"]), "true"; got != want {
		t.Errorf("open = %s, want %s", got, want)
	}
	if got, want := string(doc.Incidents[1]["resolved_at"]), `"2026-10-19T11:00:00Z"`; got != want {
		t.Errorf("resolved_at = %s, want %s", got, want)
	}
	if got, want := string(doc.Incidents[1]["acknowledged_at"]), `"2026-10-19T11:30:00Z"`; got != want {
		t.Errorf("acknowledged_at = %s, want %s", got, want)
	}
	if got, want := string(doc.Incidents[1]["open"]), "false"; got != want {
		t.Errorf("closed open = %s, want %s", got, want)
	}
	if got, want := string(doc.Incidents[1]["class"]), `"config_error"`; got != want {
		t.Errorf("class = %s, want %s", got, want)
	}

	// The default page and no filters: the handler passes the bounded default
	// rather than leaving the store to choose one. This server's access is an
	// admin scope, so the visibility restriction is disabled (D11.5).
	wantFilter := store.IncidentFilter{Limit: defaultIncidentPage, AllVisible: true}
	if got := inc.lastFilter(); !reflect.DeepEqual(got, wantFilter) {
		t.Errorf("filter = %+v, want %+v", got, wantFilter)
	}
}

// TestIncidentListFiltersPassThrough covers the documented query parameters:
// resource, kind, state, from and to are validated and passed to the store,
// and limit is clamped to the hard bound.
func TestIncidentListFiltersPassThrough(t *testing.T) {
	inc := incidentFixtures()
	srv := incidentServer(t, inc, &fakeSilences{}, nil)

	from := "2026-10-19T09:00:00Z"
	to := "2026-10-19T10:00:00Z"
	path := "/api/v1/incidents?resource=api&kind=monitor&state=open&from=" + from + "&to=" + to + "&limit=5000"
	status, body, _ := request(t, srv, http.MethodGet, path, "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}

	want := store.IncidentFilter{
		ResourceKind: model.KindMonitor,
		ResourceID:   "api",
		OpenOnly:     true,
		From:         time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC),
		To:           time.Date(2026, 10, 19, 10, 0, 0, 0, time.UTC),
		Limit:        maxIncidentPage,
		AllVisible:   true,
	}
	if got := inc.lastFilter(); !reflect.DeepEqual(got, want) {
		t.Errorf("filter = %+v, want %+v", got, want)
	}

	// state=resolved is applied by the store before LIMIT, so open incidents can
	// never fill the page and hide resolved ones.
	status, body, _ = request(t, srv, http.MethodGet, "/api/v1/incidents?state=resolved", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	var doc struct {
		Incidents []map[string]json.RawMessage `json:"incidents"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	if len(doc.Incidents) != 1 {
		t.Fatalf("resolved incidents = %d, want 1", len(doc.Incidents))
	}
	if got, want := string(doc.Incidents[0]["open"]), "false"; got != want {
		t.Errorf("open = %s, want %s for state=resolved", got, want)
	}
	if got := inc.lastFilter().OpenOnly; got {
		t.Errorf("OpenOnly = true, want false for state=resolved")
	}
	if got := inc.lastFilter().ResolvedOnly; !got {
		t.Errorf("ResolvedOnly = false, want true for state=resolved")
	}
}

// TestIncidentDetailAndAcknowledge covers GET /incidents/{id} and the
// idempotent acknowledgement action: both return the same document shape, and
// an acknowledgement stamps the server's clock and returns the updated row.
func TestIncidentDetailAndAcknowledge(t *testing.T) {
	inc := incidentFixtures()
	srv := incidentServer(t, inc, &fakeSilences{}, nil)

	status, body, _ := request(t, srv, http.MethodGet, "/api/v1/incidents/1", "")
	if status != http.StatusOK {
		t.Fatalf("detail status = %d, want 200; body=%q", status, body)
	}
	var detail map[string]json.RawMessage
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if got, want := string(detail["id"]), "1"; got != want {
		t.Errorf("detail id = %s, want %s", got, want)
	}

	status, body, _ = request(t, srv, http.MethodPost, "/api/v1/incidents/1/acknowledge", "")
	if status != http.StatusOK {
		t.Fatalf("ack status = %d, want 200; body=%q", status, body)
	}
	var acked map[string]json.RawMessage
	if err := json.Unmarshal(body, &acked); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if got := keysOf(acked); !reflect.DeepEqual(got, keysOf(detail)) {
		t.Errorf("ack keys = %v, want the detail shape %v", got, keysOf(detail))
	}
	if got, want := string(acked["acknowledged_at"]), `"2026-10-19T12:00:00Z"`; got != want {
		t.Errorf("acknowledged_at = %s, want %s", got, want)
	}
	if got := inc.acks(); !reflect.DeepEqual(got, []int64{1}) {
		t.Errorf("ack calls = %v, want [1]", got)
	}
}

// TestSilenceCreateListDelete covers the three silence routes: creation
// resolves a resource and returns 201 with the silence document, listing is
// bounded and defaults to active-only, and deletion is 204.
func TestSilenceCreateListDelete(t *testing.T) {
	sil := &fakeSilences{rows: []store.Silence{{
		ID: 7, ResourceKind: model.KindMonitor, ResourceID: "api",
		CreatedAt: incidentBase, Until: incidentBase.Add(time.Hour), Reason: "maintenance",
	}}}
	srv := incidentServer(t, incidentFixtures(), sil, nil)

	status, body, _ := request(t, srv, http.MethodPost, "/api/v1/alerts/silence",
		`{"resource":"api","kind":"monitor","duration":"1h","reason":"maintenance"}`)
	if status != http.StatusCreated {
		t.Fatalf("create status = %d, want 201; body=%q", status, body)
	}
	var created map[string]json.RawMessage
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode created silence: %v", err)
	}
	wantKeys := []string{"active", "created_at", "id", "reason", "resource", "until"}
	if got := keysOf(created); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("silence keys = %v, want %v", got, wantKeys)
	}
	if got, want := string(created["id"]), "1"; got != want {
		t.Errorf("id = %s, want %s", got, want)
	}
	if got, want := string(created["until"]), `"2026-10-19T13:00:00Z"`; got != want {
		t.Errorf("until = %s, want %s", got, want)
	}
	if got, want := string(created["created_at"]), `"2026-10-19T12:00:00Z"`; got != want {
		t.Errorf("created_at = %s, want %s", got, want)
	}
	if got, want := string(created["active"]), "true"; got != want {
		t.Errorf("active = %s, want %s", got, want)
	}
	if got, want := string(created["resource"]), `{"id":"api","kind":"monitor"}`; got != want {
		t.Errorf("resource = %s, want %s", got, want)
	}

	gotCreated := sil.createdSilences()
	if len(gotCreated) != 1 {
		t.Fatalf("created rows = %d, want 1", len(gotCreated))
	}
	if got, want := gotCreated[0], (store.Silence{
		ResourceKind: model.KindMonitor, ResourceID: "api",
		CreatedAt: incidentBase, Until: incidentBase.Add(time.Hour), Reason: "maintenance",
	}); !reflect.DeepEqual(got, want) {
		t.Errorf("stored silence = %+v, want %+v", got, want)
	}

	status, body, _ = request(t, srv, http.MethodGet, "/api/v1/alerts/silences", "")
	if status != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body=%q", status, body)
	}
	var listing struct {
		Silences []map[string]json.RawMessage `json:"silences"`
	}
	if err := json.Unmarshal(body, &listing); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	if len(listing.Silences) != 1 {
		t.Fatalf("silences = %d, want 1", len(listing.Silences))
	}
	wantListKeys := []string{"active", "created_at", "id", "reason", "resource", "until"}
	if got := keysOf(listing.Silences[0]); !reflect.DeepEqual(got, wantListKeys) {
		t.Errorf("silence keys = %v, want %v", got, wantListKeys)
	}

	// Defaults: active only, the default page, at the server's now.
	listFilter := sil.lastFilter()
	if !listFilter.ActiveAt.Equal(incidentBase) {
		t.Errorf("activeAt = %s, want %s", listFilter.ActiveAt, incidentBase)
	}
	if listFilter.IncludeExpired {
		t.Errorf("includeExpired = true, want false by default")
	}
	if listFilter.Limit != defaultIncidentPage {
		t.Errorf("limit = %d, want %d", listFilter.Limit, defaultIncidentPage)
	}

	status, body, _ = request(t, srv, http.MethodGet, "/api/v1/alerts/silences?active=false&limit=5", "")
	if status != http.StatusOK {
		t.Fatalf("list status = %d, want 200; body=%q", status, body)
	}
	listFilter = sil.lastFilter()
	if !listFilter.IncludeExpired {
		t.Errorf("includeExpired = false, want true for active=false")
	}
	if listFilter.Limit != 5 {
		t.Errorf("limit = %d, want 5", listFilter.Limit)
	}

	status, body, _ = request(t, srv, http.MethodDelete, "/api/v1/alerts/silences/7", "")
	if status != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204; body=%q", status, body)
	}
	if len(body) != 0 {
		t.Errorf("delete body = %q, want empty", body)
	}
	if got := sil.deletedIDs(); !reflect.DeepEqual(got, []int64{7}) {
		t.Errorf("deleted ids = %v, want [7]", got)
	}

	// The row being already gone is also 404: an absent silence is not a
	// successful delete, and the answer matches an id that never existed.
	sil.deleteErr = store.ErrSilenceNotFound
	status, body, _ = request(t, srv, http.MethodDelete, "/api/v1/alerts/silences/7", "")
	if status != http.StatusNotFound {
		t.Fatalf("repeated delete status = %d, want 404; body=%q", status, body)
	}
}

// TestSilenceListLimitClamp covers the bounded page: an oversized limit is
// clamped, and the store never sees the caller's unbounded value.
func TestSilenceListLimitClamp(t *testing.T) {
	sil := &fakeSilences{}
	srv := incidentServer(t, incidentFixtures(), sil, nil)

	status, body, _ := request(t, srv, http.MethodGet, "/api/v1/alerts/silences?limit=5000", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	if got := sil.lastFilter().Limit; got != maxIncidentPage {
		t.Errorf("limit = %d, want %d", got, maxIncidentPage)
	}
	if !strings.Contains(string(body), `"silences":[]`) {
		t.Errorf("body = %s, want an empty array rather than an omitted key", body)
	}
}

// TestIncidentAndSilenceNilStoresAnswer503 documents the optional-deps
// degradation: the routes exist, their store does not, and the answer is an
// honest 503 rather than a panic or a fabricated empty listing.
func TestIncidentAndSilenceNilStoresAnswer503(t *testing.T) {
	srv := incidentServer(t, nil, nil, nil)

	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/v1/incidents", ""},
		{http.MethodGet, "/api/v1/incidents/1", ""},
		{http.MethodPost, "/api/v1/incidents/1/acknowledge", ""},
		{http.MethodPost, "/api/v1/alerts/silence", `{"resource":"api","kind":"monitor","duration":"1h"}`},
		{http.MethodGet, "/api/v1/alerts/silences", ""},
		{http.MethodDelete, "/api/v1/alerts/silences/1", ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			status, body, _ := request(t, srv, tc.method, tc.path, tc.body)
			if status != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503; body=%q", status, body)
			}
		})
	}
}

// TestIncidentRoutesDenyByDefault covers §14.2/§11.3 at the router: every new
// route declares at least one permission, so DenyAll denies all six and no
// store is consulted.
func TestIncidentRoutesDenyByDefault(t *testing.T) {
	inc := incidentFixtures()
	sil := &fakeSilences{}
	srv := incidentServer(t, inc, sil, authz.DenyAll{})

	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/v1/incidents", ""},
		{http.MethodGet, "/api/v1/incidents/1", ""},
		{http.MethodPost, "/api/v1/incidents/1/acknowledge", ""},
		{http.MethodPost, "/api/v1/alerts/silence", `{"resource":"api","kind":"monitor","duration":"1h"}`},
		{http.MethodGet, "/api/v1/alerts/silences", ""},
		{http.MethodDelete, "/api/v1/alerts/silences/1", ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			status, body, _ := request(t, srv, tc.method, tc.path, tc.body)
			if status != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body=%q", status, body)
			}
			if got, want := string(body), "forbidden\n"; got != want {
				t.Errorf("body = %q, want %q", got, want)
			}
		})
	}
	if got := len(inc.acks()); got != 0 {
		t.Errorf("ack was called %d times under DenyAll", got)
	}
	if got := len(sil.createdSilences()) + len(sil.deletedIDs()); got != 0 {
		t.Errorf("silence store was mutated %d times under DenyAll", got)
	}
}

// TestIncidentRoutePermissionsDeclared asserts the exact permission sets:
// acknowledgement requires BOTH, and each silence route requires alert.silence.
func TestIncidentRoutePermissionsDeclared(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         []authz.Permission
	}{
		{http.MethodGet, "/api/v1/incidents", []authz.Permission{authz.PermIncidentRead}},
		{http.MethodGet, "/api/v1/incidents/1", []authz.Permission{authz.PermIncidentRead}},
		{http.MethodPost, "/api/v1/incidents/1/acknowledge",
			[]authz.Permission{authz.PermIncidentRead, authz.PermIncidentAcknowledge}},
		{http.MethodGet, "/api/v1/alerts/silences", []authz.Permission{authz.PermAlertSilence}},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			auth := &recordingAuthz{}
			srv := incidentServer(t, incidentFixtures(), &fakeSilences{}, auth)
			status, body, _ := request(t, srv, tc.method, tc.path, "")
			if status != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%q", status, body)
			}
			if got := auth.asked(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("permissions checked = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestAcknowledgeRequiresBothPermissions covers §11.3: an acknowledgement
// returns an incident document, so incident.acknowledge alone is not enough.
func TestAcknowledgeRequiresBothPermissions(t *testing.T) {
	for _, perm := range []authz.Permission{authz.PermIncidentRead, authz.PermIncidentAcknowledge} {
		t.Run(string(perm), func(t *testing.T) {
			inc := incidentFixtures()
			srv := incidentServer(t, inc, &fakeSilences{}, allowOnly{perm: perm})

			status, body, _ := request(t, srv, http.MethodPost, "/api/v1/incidents/1/acknowledge", "")
			if status != http.StatusForbidden {
				t.Fatalf("status = %d, want %d with only %q; body=%q", status, http.StatusForbidden, perm, body)
			}
			if got := inc.acks(); len(got) != 0 {
				t.Errorf("ack was called %v, want none: the route gate must run first", got)
			}
		})
	}
}

// TestUndeclaredIncidentPathIsNotFound keeps the deny-by-default boundary
// honest under the new subtree: an undeclared path is 404, not a handler with
// no permissions.
func TestUndeclaredIncidentPathIsNotFound(t *testing.T) {
	srv := incidentServer(t, incidentFixtures(), &fakeSilences{}, authz.DenyAll{})

	status, _, _ := request(t, srv, http.MethodGet, "/api/v1/incidents/1/unknown", "")
	if status != http.StatusNotFound {
		t.Errorf("status = %d, want 404 for an undeclared path", status)
	}
}

// TestIncidentRejectsBadRequests covers the bounded 400s: malformed filters,
// malformed ids, and unknown ids (404).
func TestIncidentRejectsBadRequests(t *testing.T) {
	srv := incidentServer(t, incidentFixtures(), &fakeSilences{}, nil)

	for _, tc := range []struct {
		name, path string
		want       int
	}{
		{"unknown kind", "/api/v1/incidents?kind=incident", http.StatusBadRequest},
		{"unknown state", "/api/v1/incidents?state=pending", http.StatusBadRequest},
		{"bad from", "/api/v1/incidents?from=yesterday", http.StatusBadRequest},
		{"bad to", "/api/v1/incidents?to=2026-10-19", http.StatusBadRequest},
		{"non-numeric limit", "/api/v1/incidents?limit=lots", http.StatusBadRequest},
		{"zero limit", "/api/v1/incidents?limit=0", http.StatusBadRequest},
		{"negative limit", "/api/v1/incidents?limit=-1", http.StatusBadRequest},
		{"non-numeric detail id", "/api/v1/incidents/abc", http.StatusBadRequest},
		{"zero detail id", "/api/v1/incidents/0", http.StatusBadRequest},
		{"negative detail id", "/api/v1/incidents/-3", http.StatusBadRequest},
		{"unknown detail id", "/api/v1/incidents/99", http.StatusNotFound},
		{"non-numeric ack id", "/api/v1/incidents/abc/acknowledge", http.StatusBadRequest},
		{"unknown ack id", "/api/v1/incidents/99/acknowledge", http.StatusNotFound},
		{"bad active", "/api/v1/alerts/silences?active=sometimes", http.StatusBadRequest},
		{"bad silence limit", "/api/v1/alerts/silences?limit=many", http.StatusBadRequest},
		{"non-numeric silence id", "/api/v1/alerts/silences/abc", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := http.MethodGet
			if strings.Contains(tc.path, "acknowledge") {
				method = http.MethodPost
			}
			if strings.HasPrefix(tc.path, "/api/v1/alerts/silences/") {
				method = http.MethodDelete
			}
			status, body, _ := request(t, srv, method, tc.path, "")
			if status != tc.want {
				t.Errorf("%s %s status = %d, want %d; body=%q", method, tc.path, status, tc.want, body)
			}
		})
	}
}

// TestSilenceCreateValidation covers the POST body rules: exactly one of
// until and duration, a positive duration bounded to 90 days, a bounded
// reason, and a resource that resolves to a configured id.
func TestSilenceCreateValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"malformed JSON", `{"resource":`, http.StatusBadRequest},
		{"missing resource", `{"kind":"monitor","duration":"1h"}`, http.StatusBadRequest},
		{"missing kind", `{"resource":"api","duration":"1h"}`, http.StatusBadRequest},
		{"unknown kind", `{"resource":"api","kind":"incident","duration":"1h"}`, http.StatusBadRequest},
		{"unknown resource", `{"resource":"nope","kind":"monitor","duration":"1h"}`, http.StatusBadRequest},
		{"neither until nor duration", `{"resource":"api","kind":"monitor"}`, http.StatusBadRequest},
		{"both until and duration", `{"resource":"api","kind":"monitor","until":"2026-10-19T13:00:00Z","duration":"1h"}`, http.StatusBadRequest},
		{"bad until", `{"resource":"api","kind":"monitor","until":"tomorrow"}`, http.StatusBadRequest},
		{"past until", `{"resource":"api","kind":"monitor","until":"2026-10-19T11:00:00Z"}`, http.StatusBadRequest},
		{"bad duration", `{"resource":"api","kind":"monitor","duration":"soon"}`, http.StatusBadRequest},
		{"zero duration", `{"resource":"api","kind":"monitor","duration":"0s"}`, http.StatusBadRequest},
		{"negative duration", `{"resource":"api","kind":"monitor","duration":"-1h"}`, http.StatusBadRequest},
		{"duration over max", `{"resource":"api","kind":"monitor","duration":"2160h1s"}`, http.StatusBadRequest},
		{"reason too long", `{"resource":"api","kind":"monitor","duration":"1h","reason":"` + strings.Repeat("x", maxSilenceReason+1) + `"}`, http.StatusBadRequest},
		{"duration at max", `{"resource":"api","kind":"monitor","duration":"2160h"}`, http.StatusCreated},
		{"until in the future", `{"resource":"edge","kind":"group","until":"2026-10-19T13:00:00Z"}`, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := incidentServer(t, incidentFixtures(), &fakeSilences{}, nil)
			status, body, _ := request(t, srv, http.MethodPost, "/api/v1/alerts/silence", tc.body)
			if status != tc.want {
				t.Errorf("status = %d, want %d; body=%q", status, tc.want, body)
			}
		})
	}
}

// TestIncidentErrorsAreGeneric covers §10.1/§13: a store fault is logged
// server-side and answered without the internal cause on the wire.
func TestIncidentErrorsAreGeneric(t *testing.T) {
	inc := incidentFixtures()
	inc.listErr = context.DeadlineExceeded
	srv := incidentServer(t, inc, &fakeSilences{}, nil)

	status, body, _ := request(t, srv, http.MethodGet, "/api/v1/incidents", "")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%q", status, body)
	}
	if got, want := string(body), "incidents unavailable\n"; got != want {
		t.Errorf("body = %q, want %q (the cause must not leak)", got, want)
	}
	if strings.Contains(string(body), "deadline") {
		t.Errorf("body leaks the store cause: %s", body)
	}

	inc.listErr = nil
	inc.ackErr = context.DeadlineExceeded
	status, body, _ = request(t, srv, http.MethodPost, "/api/v1/incidents/1/acknowledge", "")
	if status != http.StatusInternalServerError {
		t.Fatalf("ack status = %d, want 500; body=%q", status, body)
	}
	if got, want := string(body), "incident update failed\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}

	sil := &fakeSilences{
		rows: []store.Silence{{
			ID: 1, ResourceKind: model.KindMonitor, ResourceID: "api",
			CreatedAt: incidentBase, Until: incidentBase.Add(time.Hour),
		}},
		deleteErr: context.DeadlineExceeded,
	}
	srv = incidentServer(t, incidentFixtures(), sil, nil)
	status, body, _ = request(t, srv, http.MethodDelete, "/api/v1/alerts/silences/1", "")
	if status != http.StatusInternalServerError {
		t.Fatalf("silence delete status = %d, want 500; body=%q", status, body)
	}
	if got, want := string(body), "silence not deleted\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// scopedIncidentServer is incidentServer for an authenticated principal: the
// Phase 6 resolver supplies the authorizer, the authenticator and the scope, so
// the listings apply per-resource visibility instead of an admin's full view.
func scopedIncidentServer(t *testing.T, res *authz.Resolver, inc IncidentStore, sil SilenceStore) *Server {
	t.Helper()
	srv := New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    res,
		Authenticator: res,
		Access:        res,
		Incidents:     inc,
		Silences:      sil,
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return phase6Base }
	return srv
}

// TestScopedListingsFilterInStore covers D11.5: the caller's resource set is
// part of the store query, so LIMIT already counts only visible rows. One
// store call must return the visible row even when a thousand newer rows are
// inaccessible — no paging loop, no repeated offsets.
func TestScopedListingsFilterInStore(t *testing.T) {
	// phase6Resolver grants group "db", so db-a is visible and monitor web is
	// not, to both the viewer (alice) and the operator (op).
	const visibleID = 4242
	// The smallest page: with client-side paging this would cost 1,001 store
	// calls over 1,000 inaccessible rows.
	const query = "?limit=1"

	inc := &fakeIncidents{}
	for i := 0; i < 1000; i++ {
		inc.rows = append(inc.rows, store.Incident{
			ID: int64(i + 1), ResourceKind: model.KindMonitor, ResourceID: "web",
			OpenedAt: phase6Base.Add(-time.Duration(i) * time.Minute),
		})
	}
	inc.rows = append(inc.rows, store.Incident{
		ID: visibleID, ResourceKind: model.KindMonitor, ResourceID: "db-a",
		OpenedAt: phase6Base.Add(-48 * time.Hour),
	})

	sil := &fakeSilences{}
	for i := 0; i < 1000; i++ {
		sil.rows = append(sil.rows, store.Silence{
			ID: int64(i + 1), ResourceKind: model.KindMonitor, ResourceID: "web",
			CreatedAt: phase6Base.Add(-time.Duration(i) * time.Minute),
			Until:     phase6Base.Add(time.Hour),
		})
	}
	sil.rows = append(sil.rows, store.Silence{
		ID: visibleID, ResourceKind: model.KindMonitor, ResourceID: "db-a",
		CreatedAt: phase6Base.Add(-48 * time.Hour),
		Until:     phase6Base.Add(time.Hour),
	})

	// group "db" expands to the group itself and its two children.
	wantRefs := []model.ResourceRef{
		{Kind: model.KindGroup, ID: "db"},
		{Kind: model.KindMonitor, ID: "db-a"},
		{Kind: model.KindMonitor, ID: "db-b"},
	}
	srv := scopedIncidentServer(t, phase6Resolver(), inc, sil)

	// alice is a viewer, so incident.read covers the listing.
	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/incidents"+query, "alice-token", "")
	if status != http.StatusOK {
		t.Fatalf("incident list status = %d, want 200; body=%s", status, raw)
	}
	var incidents struct {
		Incidents []struct {
			ID       int64            `json:"id"`
			Resource incidentResource `json:"resource"`
		} `json:"incidents"`
	}
	if err := json.Unmarshal(raw, &incidents); err != nil {
		t.Fatalf("decode incidents: %v", err)
	}
	if len(incidents.Incidents) != 1 ||
		incidents.Incidents[0].ID != visibleID ||
		incidents.Incidents[0].Resource.ID != "db-a" {
		t.Fatalf("incidents = %s, want the one visible row %d (db-a)", raw, visibleID)
	}
	if got := inc.calls(); got != 1 {
		t.Errorf("incident store calls = %d, want 1: the restriction belongs in SQL", got)
	}
	incFilter := inc.lastFilter()
	if incFilter.AllVisible {
		t.Error("incident filter AllVisible = true, want the caller's resource set")
	}
	if incFilter.Offset != 0 || incFilter.Limit != 1 {
		t.Errorf("incident filter page = (limit %d, offset %d), want (1, 0)",
			incFilter.Limit, incFilter.Offset)
	}
	if !reflect.DeepEqual(incFilter.Visible, wantRefs) {
		t.Errorf("incident filter Visible = %+v, want %+v", incFilter.Visible, wantRefs)
	}

	// op is an operator, so alert.silence covers the silence listing.
	status, raw, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/alerts/silences"+query, "op-token", "")
	if status != http.StatusOK {
		t.Fatalf("silence list status = %d, want 200; body=%s", status, raw)
	}
	var silences struct {
		Silences []struct {
			ID       int64            `json:"id"`
			Resource incidentResource `json:"resource"`
		} `json:"silences"`
	}
	if err := json.Unmarshal(raw, &silences); err != nil {
		t.Fatalf("decode silences: %v", err)
	}
	if len(silences.Silences) != 1 ||
		silences.Silences[0].ID != visibleID ||
		silences.Silences[0].Resource.ID != "db-a" {
		t.Fatalf("silences = %s, want the one visible row %d (db-a)", raw, visibleID)
	}
	if got := sil.calls(); got != 1 {
		t.Errorf("silence store calls = %d, want 1: the restriction belongs in SQL", got)
	}
	silFilter := sil.lastFilter()
	if silFilter.AllVisible {
		t.Error("silence filter AllVisible = true, want the caller's resource set")
	}
	if silFilter.Offset != 0 || silFilter.Limit != 1 {
		t.Errorf("silence filter page = (limit %d, offset %d), want (1, 0)",
			silFilter.Limit, silFilter.Offset)
	}
	if !reflect.DeepEqual(silFilter.Visible, wantRefs) {
		t.Errorf("silence filter Visible = %+v, want %+v", silFilter.Visible, wantRefs)
	}
}

// TestScopedListingsManyVisibleRefs covers D12.5 end to end against the real
// store: 16,400 visible resources used to bind two parameters each (32,800),
// past SQLite's 32,766 variable limit, so both listings answered 503. One text
// parameter per ref keeps each statement inside the budget.
func TestScopedListingsManyVisibleRefs(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "risu.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	// A hidden row is newer than the visible one on both listings, so a page of
	// one can only hold the visible row when the restriction runs in SQL.
	if _, err := db.OpenIncident(ctx, store.Incident{
		ResourceKind: model.KindMonitor, ResourceID: "hidden",
		OpenedAt: phase6Base.Add(time.Minute),
	}, nil); err != nil {
		t.Fatalf("open hidden incident: %v", err)
	}
	const visibleResource = "res-12345"
	visibleIncidentID, err := db.OpenIncident(ctx, store.Incident{
		ResourceKind: model.KindMonitor, ResourceID: visibleResource,
		OpenedAt: phase6Base,
	}, nil)
	if err != nil {
		t.Fatalf("open visible incident: %v", err)
	}
	if _, err := db.CreateSilence(ctx, store.Silence{
		ResourceKind: model.KindMonitor, ResourceID: "hidden",
		CreatedAt: phase6Base.Add(time.Minute), Until: phase6Base.Add(time.Hour),
	}); err != nil {
		t.Fatalf("create hidden silence: %v", err)
	}
	visibleSilenceID, err := db.CreateSilence(ctx, store.Silence{
		ResourceKind: model.KindMonitor, ResourceID: visibleResource,
		CreatedAt: phase6Base, Until: phase6Base.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("create visible silence: %v", err)
	}

	grants := make([]authz.Grant, 0, 16400)
	for i := 0; i < 16400; i++ {
		grants = append(grants, authz.Grant{
			Type: authz.GrantResource, Kind: model.KindMonitor,
			ID: "res-" + strconv.Itoa(i),
		})
	}
	res := authz.NewResolver(authz.ResolverConfig{
		Credentials: []authz.Credential{
			{Name: "many", Role: authz.RoleOperator, Secret: "many-token", Grants: grants},
		},
	})
	srv := New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    res,
		Authenticator: res,
		Access:        res,
		Incidents:     db,
		Silences:      db,
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return phase6Base }

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/incidents?limit=1", "many-token", "")
	if status != http.StatusOK {
		t.Fatalf("incident list status = %d, want 200; body=%s", status, raw)
	}
	var incidents struct {
		Incidents []struct {
			ID       int64            `json:"id"`
			Resource incidentResource `json:"resource"`
		} `json:"incidents"`
	}
	if err := json.Unmarshal(raw, &incidents); err != nil {
		t.Fatalf("decode incidents: %v", err)
	}
	if len(incidents.Incidents) != 1 ||
		incidents.Incidents[0].ID != visibleIncidentID ||
		incidents.Incidents[0].Resource.ID != visibleResource {
		t.Fatalf("incidents = %s, want the visible row %d", raw, visibleIncidentID)
	}

	status, raw, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/alerts/silences?limit=1", "many-token", "")
	if status != http.StatusOK {
		t.Fatalf("silence list status = %d, want 200; body=%s", status, raw)
	}
	var silences struct {
		Silences []struct {
			ID       int64            `json:"id"`
			Resource incidentResource `json:"resource"`
		} `json:"silences"`
	}
	if err := json.Unmarshal(raw, &silences); err != nil {
		t.Fatalf("decode silences: %v", err)
	}
	if len(silences.Silences) != 1 ||
		silences.Silences[0].ID != visibleSilenceID ||
		silences.Silences[0].Resource.ID != visibleResource {
		t.Fatalf("silences = %s, want the visible row %d", raw, visibleSilenceID)
	}
}

// TestScopedListingsEmptyScope covers a principal with no grants: the store is
// asked once for an empty set, which matches nothing. An empty scope must never
// fall back to an unrestricted listing.
func TestScopedListingsEmptyScope(t *testing.T) {
	res := authz.NewResolver(authz.ResolverConfig{
		Credentials: []authz.Credential{
			{Name: "ghost", Role: authz.RoleOperator, Secret: "ghost-token"},
		},
		Children:  phase6Children,
		Published: phase6Published(),
	})

	inc := &fakeIncidents{rows: []store.Incident{{
		ID: 1, ResourceKind: model.KindMonitor, ResourceID: "db-a",
		OpenedAt: phase6Base.Add(-time.Hour),
	}}}
	sil := &fakeSilences{rows: []store.Silence{{
		ID: 1, ResourceKind: model.KindMonitor, ResourceID: "db-a",
		CreatedAt: phase6Base, Until: phase6Base.Add(time.Hour),
	}}}
	srv := scopedIncidentServer(t, res, inc, sil)

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/incidents", "ghost-token", "")
	if status != http.StatusOK {
		t.Fatalf("incident list status = %d, want 200; body=%s", status, raw)
	}
	if !strings.Contains(string(raw), `"incidents":[]`) {
		t.Errorf("incidents = %s, want an empty listing", raw)
	}
	if got := inc.calls(); got != 1 {
		t.Errorf("incident store calls = %d, want 1", got)
	}
	if got := inc.lastFilter().Visible; got == nil || len(got) != 0 {
		t.Errorf("incident filter Visible = %+v, want a non-nil empty set", got)
	}

	status, raw, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/alerts/silences", "ghost-token", "")
	if status != http.StatusOK {
		t.Fatalf("silence list status = %d, want 200; body=%s", status, raw)
	}
	if !strings.Contains(string(raw), `"silences":[]`) {
		t.Errorf("silences = %s, want an empty listing", raw)
	}
	if got := sil.calls(); got != 1 {
		t.Errorf("silence store calls = %d, want 1", got)
	}
	if got := sil.lastFilter().Visible; got == nil || len(got) != 0 {
		t.Errorf("silence filter Visible = %+v, want a non-nil empty set", got)
	}
}

// TestAdminListingsAreOnePage covers the admin path: the scope is unrestricted,
// so the handler asks for AllVisible and returns exactly the first store page.
func TestAdminListingsAreOnePage(t *testing.T) {
	inc := &fakeIncidents{}
	sil := &fakeSilences{}
	for i := 0; i < 1000; i++ {
		inc.rows = append(inc.rows, store.Incident{
			ID: int64(i + 1), ResourceKind: model.KindMonitor, ResourceID: "web",
			OpenedAt: incidentBase.Add(-time.Duration(i) * time.Minute),
		})
		sil.rows = append(sil.rows, store.Silence{
			ID: int64(i + 1), ResourceKind: model.KindMonitor, ResourceID: "web",
			CreatedAt: incidentBase.Add(-time.Duration(i) * time.Minute),
			Until:     incidentBase.Add(time.Hour),
		})
	}
	// incidentServer's Access is authz.AllowAll: the admin scope.
	srv := incidentServer(t, inc, sil, nil)

	status, raw, _ := get(t, srv, "/api/v1/incidents?limit=10")
	if status != http.StatusOK {
		t.Fatalf("incident list status = %d, want 200; body=%s", status, raw)
	}
	var incidents struct {
		Incidents []struct {
			ID int64 `json:"id"`
		} `json:"incidents"`
	}
	if err := json.Unmarshal(raw, &incidents); err != nil {
		t.Fatalf("decode incidents: %v", err)
	}
	if len(incidents.Incidents) != 10 || incidents.Incidents[0].ID != 1 {
		t.Errorf("incidents = %d rows (first %+v), want the first page of 10",
			len(incidents.Incidents), incidents.Incidents)
	}
	if got := inc.calls(); got != 1 {
		t.Errorf("incident store calls = %d, want 1 for an admin", got)
	}
	if f := inc.lastFilter(); !f.AllVisible || f.Visible != nil || f.Offset != 0 {
		t.Errorf("incident filter = %+v, want AllVisible with no set and offset 0", f)
	}

	status, raw, _ = get(t, srv, "/api/v1/alerts/silences?active=false&limit=10")
	if status != http.StatusOK {
		t.Fatalf("silence list status = %d, want 200; body=%s", status, raw)
	}
	var silences struct {
		Silences []struct {
			ID int64 `json:"id"`
		} `json:"silences"`
	}
	if err := json.Unmarshal(raw, &silences); err != nil {
		t.Fatalf("decode silences: %v", err)
	}
	if len(silences.Silences) != 10 || silences.Silences[0].ID != 1 {
		t.Errorf("silences = %d rows (first %+v), want the first page of 10",
			len(silences.Silences), silences.Silences)
	}
	if got := sil.calls(); got != 1 {
		t.Errorf("silence store calls = %d, want 1 for an admin", got)
	}
	if f := sil.lastFilter(); !f.AllVisible || f.Visible != nil || f.Offset != 0 {
		t.Errorf("silence filter = %+v, want AllVisible with no set and offset 0", f)
	}
}
