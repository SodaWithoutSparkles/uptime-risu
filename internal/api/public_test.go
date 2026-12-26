package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// publicHistoryFrom and publicHistoryTo bound the history fixtures below: one
// minute, resolved to whole seconds like every other window the API echoes.
var publicHistoryFrom = time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
var publicHistoryTo = publicHistoryFrom.Add(time.Minute)

const publicHistoryQuery = "from=2026-10-19T00:00:00Z&to=2026-10-19T00:01:00Z"

// publicIntervalPath and publicHourlyPath are the two history shapes the
// deadline tests drive: the default interval reconstruction and the warm hourly
// tier, whose read runs inside the shared writer.
const (
	publicIntervalPath = "/api/v1/status/api/history?" + publicHistoryQuery
	publicHourlyPath   = "/api/v1/status/api/history?from=2026-10-18T23:00:00Z&to=2026-10-19T00:00:00Z&resolution=hourly"
)

// publicServer builds a server over the Phase 6 snapshot with the anonymous
// public view on or off. The snapshot has two published monitors (api, db-a),
// one unpublished monitor (db-b), a published group (db) with one unpublished
// child (db-b) and an unpublished group (site), which is exactly the published
// / unpublished / withheld matrix these tests assert.
func publicServer(t *testing.T, public bool, h HistoryReader, inc IncidentStore) *Server {
	t.Helper()
	res := phase6Resolver()
	srv := New(Deps{
		Provider:      &fakeProvider{snap: phase6Snapshot()},
		Authorizer:    res,
		Authenticator: res,
		Access:        res,
		PublicStatus:  public,
		History:       h,
		Incidents:     inc,
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return phase6Base }
	return srv
}

// publicServerWithProvider is publicServer with the snapshot provider supplied
// by the test, so a case can make the snapshot fail. Everything else (resolver,
// pinned clock, discarded logger) is the shared public fixture.
func publicServerWithProvider(t *testing.T, provider *fakeProvider, h HistoryReader) *Server {
	t.Helper()
	res := phase6Resolver()
	srv := New(Deps{
		Provider:      provider,
		Authorizer:    res,
		Authenticator: res,
		Access:        res,
		PublicStatus:  true,
		History:       h,
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return phase6Base }
	return srv
}

// TestPublicResourceDetail covers the anonymous detail route: the exact
// document keys for a monitor and a group, published children only with the
// rest withheld and uncounted by name, and 404 for unpublished and unknown ids
// that is indistinguishable from a disabled public view.
func TestPublicResourceDetail(t *testing.T) {
	srv := publicServer(t, true, nil, nil)

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/status/api", "", "")
	if status != http.StatusOK {
		t.Fatalf("public monitor detail = %d, want 200; body=%s", status, raw)
	}
	if got, want := objectKeys(t, raw), []string{"resource"}; !reflect.DeepEqual(got, want) {
		t.Errorf("monitor detail keys = %v, want %v", got, want)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	var resource map[string]json.RawMessage
	if err := json.Unmarshal(doc["resource"], &resource); err != nil {
		t.Fatalf("decode resource: %v", err)
	}
	if got, want := keysOf(resource), []string{"id", "kind", "name", "published", "state"}; !reflect.DeepEqual(got, want) {
		t.Errorf("resource keys = %v, want %v", got, want)
	}
	for key, want := range map[string]string{
		"kind": `"monitor"`, "id": `"api"`, "name": `"API"`, "state": `"UP"`, "published": "true",
	} {
		if got := string(resource[key]); got != want {
			t.Errorf("resource.%s = %s, want %s", key, got, want)
		}
	}
	for _, forbidden := range []string{"result_class", "latency_ms", "last_check_at", "error", "url"} {
		if strings.Contains(string(raw), `"`+forbidden+`"`) {
			t.Errorf("monitor detail contains forbidden key %q: %s", forbidden, raw)
		}
	}

	// A group carries children and withheld_children; the unpublished child is
	// neither named nor exposed.
	status, raw, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/status/db", "", "")
	if status != http.StatusOK {
		t.Fatalf("public group detail = %d, want 200; body=%s", status, raw)
	}
	if got, want := objectKeys(t, raw), []string{"children", "resource", "withheld_children"}; !reflect.DeepEqual(got, want) {
		t.Errorf("group detail keys = %v, want %v", got, want)
	}
	doc = nil
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode group detail: %v", err)
	}
	var children []map[string]json.RawMessage
	if err := json.Unmarshal(doc["children"], &children); err != nil {
		t.Fatalf("decode children: %v", err)
	}
	if len(children) != 1 {
		t.Fatalf("children = %d, want only the published child", len(children))
	}
	if got, want := keysOf(children[0]), []string{"id", "kind", "name", "published", "state"}; !reflect.DeepEqual(got, want) {
		t.Errorf("child keys = %v, want %v", got, want)
	}
	if got, want := string(children[0]["id"]), `"db-a"`; got != want {
		t.Errorf("child id = %s, want %s", got, want)
	}
	if got, want := string(children[0]["kind"]), `"monitor"`; got != want {
		t.Errorf("child kind = %s, want %s", got, want)
	}
	if got, want := string(doc["withheld_children"]), "1"; got != want {
		t.Errorf("withheld_children = %s, want %s", got, want)
	}
	if strings.Contains(string(raw), "db-b") {
		t.Errorf("unpublished child named in the public document: %s", raw)
	}

	// Unpublished and unknown are the same 404: no oracle distinguishes them.
	for _, path := range []string{
		"/api/v1/status/db-b",
		"/api/v1/status/site",
		"/api/v1/status/nope",
	} {
		status, raw, _ := phase6Do(t, srv, http.MethodGet, path, "", "")
		if status != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404; body=%s", path, status, raw)
		}
	}

	// A junk bearer token is irrelevant: the route is anonymous and never
	// authenticates the caller.
	status, raw, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/status/api", "junk-token", "")
	if status != http.StatusOK {
		t.Errorf("detail with a junk bearer = %d, want 200; body=%s", status, raw)
	}

	// The switch closes every public route.
	disabled := publicServer(t, false, &fakeHistory{}, &fakeIncidents{})
	for _, path := range []string{
		"/api/v1/status/api",
		"/api/v1/status/api/history?" + publicHistoryQuery,
		"/api/v1/status/api/incidents",
	} {
		status, raw, _ := phase6Do(t, disabled, http.MethodGet, path, "", "")
		if status != http.StatusNotFound {
			t.Errorf("disabled GET %s = %d, want 404; body=%s", path, status, raw)
		}
	}
}

// TestPublicDetailSnapshotFailure covers the 503: a snapshot fault is reported
// generically and never becomes a 404 (which would claim the resource does not
// exist).
func TestPublicDetailSnapshotFailure(t *testing.T) {
	res := phase6Resolver()
	srv := New(Deps{
		Provider:      &fakeProvider{err: context.DeadlineExceeded},
		Authorizer:    res,
		Authenticator: res,
		Access:        res,
		PublicStatus:  true,
		Log:           discardLogger(),
	})
	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/status/api", "", "")
	if status != http.StatusServiceUnavailable {
		t.Errorf("detail with a failing snapshot = %d, want 503; body=%s", status, raw)
	}
}

// publicHistoryFixture is one minute of monitor history with a 30-second DOWN
// segment, two observations, and one check result carrying every diagnostic the
// public projection must strip.
func publicHistoryFixture() *fakeHistory {
	return &fakeHistory{
		prev: &model.Transition{
			ID: 1, ResourceKind: model.KindMonitor, ResourceID: "api",
			ToState: model.StateUp, At: publicHistoryFrom.Add(-10 * time.Second), ConfigGeneration: 1,
		},
		rows: []model.Transition{{
			ID: 2, ResourceKind: model.KindMonitor, ResourceID: "api",
			FromState: model.StateUp, ToState: model.StateDown,
			At: publicHistoryFrom.Add(30 * time.Second), ConfigGeneration: 7, Cause: model.CauseCheck,
		}},
		observations: []time.Time{
			publicHistoryFrom.Add(20 * time.Second),
			publicHistoryFrom.Add(40 * time.Second),
		},
		results: []store.CheckResult{{
			MonitorID: "api",
			At:        publicHistoryFrom.Add(50 * time.Second),
			LatencyMS: 42,
			Class:     model.ResultTimeout,
			OK:        false,
			Err:       "dial tcp 10.0.0.1:443: connection refused",
			Metadata:  `{"token":"secret"}`,
		}},
	}
}

// TestPublicHistoryMonitor covers the anonymous auto history of a monitor: the
// authenticated envelope minus config_generation, results always present with
// exactly at/ok/latency_ms, and a fixed 200-row bound whatever the caller asks.
func TestPublicHistoryMonitor(t *testing.T) {
	h := publicHistoryFixture()
	srv := publicServer(t, true, h, nil)

	status, raw, _ := phase6Do(t, srv, http.MethodGet,
		"/api/v1/status/api/history?"+publicHistoryQuery+"&limit=5", "", "")
	if status != http.StatusOK {
		t.Fatalf("public history = %d, want 200; body=%s", status, raw)
	}

	wantTop := []string{
		"availability", "coverage", "covered_seconds", "downsampled",
		"interval_bucket_seconds", "intervals", "max_observation_gap_seconds",
		"observations", "resolution", "resource", "results", "window",
	}
	if got := objectKeys(t, raw); !reflect.DeepEqual(got, wantTop) {
		t.Errorf("history keys = %v, want %v", got, wantTop)
	}
	if strings.Contains(string(raw), `"config_generation"`) {
		t.Errorf("public history carries config_generation: %s", raw)
	}

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	var results []map[string]json.RawMessage
	if err := json.Unmarshal(doc["results"], &results); err != nil {
		t.Fatalf("decode results: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	if got, want := keysOf(results[0]), []string{"at", "latency_ms", "ok"}; !reflect.DeepEqual(got, want) {
		t.Errorf("result keys = %v, want %v", got, want)
	}
	for key, want := range map[string]string{
		"at": `"2026-10-19T00:00:50Z"`, "ok": "false", "latency_ms": "42",
	} {
		if got := string(results[0][key]); got != want {
			t.Errorf("result.%s = %s, want %s", key, got, want)
		}
	}
	for _, forbidden := range []string{"error", "result_class", "metadata", "class", "monitor_id"} {
		if strings.Contains(string(raw), `"`+forbidden+`"`) {
			t.Errorf("public history carries forbidden key %q: %s", forbidden, raw)
		}
	}
	// The results page is fixed at 200, whatever limit the caller sent.
	if got := h.resultsLimit; got != 200 {
		t.Errorf("results limit = %d, want 200", got)
	}

	// Unpublished and unknown are 404.
	for _, path := range []string{
		"/api/v1/status/db-b/history?" + publicHistoryQuery,
		"/api/v1/status/nope/history?" + publicHistoryQuery,
	} {
		status, raw, _ := phase6Do(t, srv, http.MethodGet, path, "", "")
		if status != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404; body=%s", path, status, raw)
		}
	}

	// A malformed or over-wide window keeps the authenticated bounds.
	status, raw, _ = phase6Do(t, srv, http.MethodGet,
		"/api/v1/status/api/history?from=2026-01-01T00:00:00Z&to=2026-05-01T00:00:00Z", "", "")
	if status != http.StatusBadRequest {
		t.Errorf("over-wide window = %d, want 400; body=%s", status, raw)
	}
	status, raw, _ = phase6Do(t, srv, http.MethodGet,
		"/api/v1/status/api/history?"+publicHistoryQuery+"&resolution=minute", "", "")
	if status != http.StatusBadRequest {
		t.Errorf("bad resolution = %d, want 400; body=%s", status, raw)
	}

	// An absent store is 503, not 404.
	withoutStore := publicServer(t, true, nil, nil)
	status, raw, _ = phase6Do(t, withoutStore, http.MethodGet,
		"/api/v1/status/api/history?"+publicHistoryQuery, "", "")
	if status != http.StatusServiceUnavailable {
		t.Errorf("history without a store = %d, want 503; body=%s", status, raw)
	}

	// The route is anonymous: a junk bearer token changes nothing.
	status, raw, _ = phase6Do(t, srv, http.MethodGet,
		"/api/v1/status/api/history?"+publicHistoryQuery, "junk-token", "")
	if status != http.StatusOK {
		t.Errorf("history with a junk bearer = %d, want 200; body=%s", status, raw)
	}
}

// TestPublicHistoryGroupHasNoResults covers the group rule: a group's public
// history has no results key at all, because group evaluations are not stored
// as check results.
func TestPublicHistoryGroupHasNoResults(t *testing.T) {
	h := &fakeHistory{rows: []model.Transition{{
		ID: 1, ResourceKind: model.KindGroup, ResourceID: "db",
		ToState: model.StateUp, At: publicHistoryFrom.Add(10 * time.Second), ConfigGeneration: 3,
	}}}
	srv := publicServer(t, true, h, nil)

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/status/db/history?"+publicHistoryQuery, "", "")
	if status != http.StatusOK {
		t.Fatalf("public group history = %d, want 200; body=%s", status, raw)
	}
	wantTop := []string{
		"availability", "coverage", "covered_seconds", "downsampled",
		"interval_bucket_seconds", "intervals", "max_observation_gap_seconds",
		"observations", "resolution", "resource", "window",
	}
	if got := objectKeys(t, raw); !reflect.DeepEqual(got, wantTop) {
		t.Errorf("group history keys = %v, want %v", got, wantTop)
	}
	if strings.Contains(string(raw), `"results"`) {
		t.Errorf("group history carries a results key: %s", raw)
	}
	if strings.Contains(string(raw), `"config_generation"`) {
		t.Errorf("group history carries config_generation: %s", raw)
	}
}

// TestPublicHistoryHourly covers the reused hourly writer: the public hourly
// document already lacks config_generation and results, and the window rules are
// the authenticated ones.
func TestPublicHistoryHourly(t *testing.T) {
	h := &fakeHistory{rollups: []store.Rollup{{
		ResourceKind:  model.KindMonitor,
		ResourceID:    "api",
		BucketStart:   time.Date(2026, 10, 18, 23, 0, 0, 0, time.UTC),
		BucketSeconds: 3600,
		UpSeconds:     3600,
	}}}
	srv := publicServer(t, true, h, nil)

	status, raw, _ := phase6Do(t, srv, http.MethodGet,
		"/api/v1/status/api/history?from=2026-10-18T23:00:00Z&to=2026-10-19T00:00:00Z&resolution=hourly", "", "")
	if status != http.StatusOK {
		t.Fatalf("public hourly history = %d, want 200; body=%s", status, raw)
	}
	wantTop := []string{
		"availability", "bucket_seconds", "buckets", "coverage",
		"covered_seconds", "max_observation_gap_seconds", "observations",
		"resolution", "resource", "window",
	}
	if got := objectKeys(t, raw); !reflect.DeepEqual(got, wantTop) {
		t.Errorf("hourly history keys = %v, want %v", got, wantTop)
	}
	for _, forbidden := range []string{"config_generation", "results", "metadata"} {
		if strings.Contains(string(raw), `"`+forbidden+`"`) {
			t.Errorf("public hourly history carries forbidden key %q: %s", forbidden, raw)
		}
	}
}

// publicHistoryServerAtCap is publicServer with an explicit anonymous-history
// in-flight cap. It reuses the same resolver and snapshot fixtures so the
// capacity test exercises the real public route wiring rather than a second
// server shape.
func publicHistoryServerAtCap(t *testing.T, historyCap int, h HistoryReader) *Server {
	t.Helper()
	res := phase6Resolver()
	srv := New(Deps{
		Provider:         &fakeProvider{snap: phase6Snapshot()},
		Authorizer:       res,
		Authenticator:    res,
		Access:           res,
		PublicStatus:     true,
		History:          h,
		MaxPublicHistory: historyCap,
		Log:              discardLogger(),
	})
	srv.now = func() time.Time { return phase6Base }
	return srv
}

// TestPublicHistoryCapacity covers the concurrent cap of the one history route
// that needs no credential. One request is held inside the store read while the
// cap is 1, so a second request is refused with the bounded 503 before it
// reaches a read; once the first finishes, capacity is available again. A 404
// taken while the slot is held proves the refusal checks run before the slot is
// taken, so a miss cannot consume it.
func TestPublicHistoryCapacity(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)

	h := publicHistoryFixture()
	h.holdLastBefore = release
	h.lastBeforeEntered = entered

	srv := publicHistoryServerAtCap(t, 1, h)

	type response struct {
		status int
		body   []byte
		header http.Header
	}
	// Serve in-process: the recorder keeps the blocked request off the test
	// goroutine, so t.Fatalf is never called from a helper goroutine, and no
	// socket is needed to overlap two requests.
	getPath := func(path string) response {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		srv.Handler().ServeHTTP(rec, req)
		return response{status: rec.Code, body: rec.Body.Bytes(), header: rec.Header()}
	}
	publicPath := "/api/v1/status/api/history?" + publicHistoryQuery

	first := make(chan response, 1)
	go func() { first <- getPath(publicPath) }()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first history request never reached the store read")
	}

	refusedCh := make(chan response, 1)
	go func() { refusedCh <- getPath(publicPath) }()

	var refused response
	select {
	case refused = <-refusedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("a second history request was not refused while the cap was full")
	}
	if refused.status != http.StatusServiceUnavailable {
		t.Fatalf("history over the cap = %d, want 503; body=%s", refused.status, refused.body)
	}
	if got := refused.header.Get("Retry-After"); got != "5" {
		t.Errorf("Retry-After = %q, want 5", got)
	}
	if got := refused.header.Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json; charset=utf-8", got)
	}
	var doc struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(refused.body, &doc); err != nil {
		t.Fatalf("decode capacity body: %v; body=%s", err, refused.body)
	}
	if got, want := doc.Error.Type, "history_capacity"; got != want {
		t.Errorf("error type = %q, want %q", got, want)
	}
	if got, want := doc.Error.Message,
		"too many concurrent history requests; retry after the indicated delay"; got != want {
		t.Errorf("error message = %q, want %q", got, want)
	}

	// With the only slot held, an unknown resource is refused by capacity rather
	// than answered 404: whether the id is published is decided from the
	// snapshot, and the snapshot is read inside the slot (see the provider
	// assertion in TestPublicHistoryRefusalDoesNotSnapshot). The refusal is a
	// fact about the server's load, not about the resource, so it is not an
	// existence oracle.
	if miss := getPath("/api/v1/status/nope/history?" + publicHistoryQuery); miss.status != http.StatusServiceUnavailable {
		t.Errorf("unknown resource while the cap is full = %d, want the capacity 503; body=%s", miss.status, miss.body)
	}

	close(release)

	select {
	case held := <-first:
		if held.status != http.StatusOK {
			t.Errorf("held history request = %d, want 200; body=%s", held.status, held.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held history request did not finish after release")
	}

	if next := getPath(publicPath); next.status != http.StatusOK {
		t.Errorf("history after release = %d, want 200; body=%s", next.status, next.body)
	}

	// The same unknown id is the usual 404 once capacity exists again: the
	// refusal above was load, not a claim about the resource.
	if miss := getPath("/api/v1/status/nope/history?" + publicHistoryQuery); miss.status != http.StatusNotFound {
		t.Errorf("unknown resource after release = %d, want 404; body=%s", miss.status, miss.body)
	}
}

// TestPublicHistoryRefusalDoesNotSnapshot covers the ordering the anonymous
// history route needs: the snapshot is a full sort and copy under the engine's
// exclusive mutex, so a request that is going to be refused for capacity must
// be refused before it asks for one. The cap is one, and the slot is held by a
// request blocked in its first store read; the provider must still have been
// asked exactly once when the second request is refused.
func TestPublicHistoryRefusalDoesNotSnapshot(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)

	h := publicHistoryFixture()
	h.holdLastBefore = release
	h.lastBeforeEntered = entered

	res := phase6Resolver()
	provider := &fakeProvider{snap: phase6Snapshot()}
	srv := New(Deps{
		Provider:         provider,
		Authorizer:       res,
		Authenticator:    res,
		Access:           res,
		PublicStatus:     true,
		History:          h,
		MaxPublicHistory: 1,
		Log:              discardLogger(),
	})
	srv.now = func() time.Time { return phase6Base }

	// Serve in-process, as TestPublicHistoryCapacity does, so the blocked
	// request stays off the test goroutine.
	getPath := func() (int, []byte) {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
			"/api/v1/status/api/history?"+publicHistoryQuery, nil))
		return rec.Code, rec.Body.Bytes()
	}

	first := make(chan struct{})
	go func() {
		getPath()
		close(first)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first history request never reached the store read")
	}
	if got := provider.callsMade(); got != 1 {
		t.Fatalf("provider calls while one request is in flight = %d, want 1", got)
	}

	status, body := getPath()
	if status != http.StatusServiceUnavailable {
		t.Fatalf("history over the cap = %d, want 503; body=%s", status, body)
	}
	if got := provider.callsMade(); got != 1 {
		t.Errorf("provider calls after an over-cap refusal = %d, want 1: the refusal must not snapshot", got)
	}

	close(release)
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("the held history request did not finish after release")
	}

	if status, body := getPath(); status != http.StatusOK {
		t.Errorf("history after release = %d, want 200; body=%s", status, body)
	}
	if got := provider.callsMade(); got != 2 {
		t.Errorf("provider calls after a served request = %d, want 2", got)
	}
}

// TestPublicHistoryRequestBodyBound covers the body-bearing request to the
// anonymous history route: the public switch decides the status (a disabled
// view is 404 whatever the request carries), a declared body is 400, and both
// body paths set Connection: close plus a bounded read deadline that is never
// cleared. The deadline matters because the handler never reads the body: after
// it returns, the server's own cleanup drains it, and the daemon sets only
// ReadHeaderTimeout, so an unfinished body would otherwise pin the connection
// and the goroutine. A bodyless request is untouched — no read deadline at all.
//
// The GET cases go through the full Handler. A body-bearing request on this path
// is bounded once by WithPublicHistoryBodyBound before routing; the handler then
// sees the marker and leaves that deadline in place rather than re-arming a
// fresh one. Every recorded deadline must be non-zero: the bound stays armed
// through the server's cleanup. A POST never reaches this handler through the
// mux (the route is registered as "GET /api/v1/status/{id}/history", so it
// answers 401 at the authenticated prefix), so the POST case calls the handler
// directly to pin the guard itself — what a direct caller still relies on and
// what the top-of-handler placement buys if the route is ever widened to another
// method.
func TestPublicHistoryRequestBodyBound(t *testing.T) {
	path := "/api/v1/status/api/history?" + publicHistoryQuery
	const readTimeout = 5 * time.Second

	declaredBody := func() *http.Request {
		return httptest.NewRequest(http.MethodGet, path, strings.NewReader(`{"probe":1}`))
	}
	chunkedBody := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, path, strings.NewReader(`{"probe":1}`))
		req.ContentLength = -1
		req.TransferEncoding = []string{"chunked"}
		return req
	}
	bodyless := func() *http.Request {
		return httptest.NewRequest(http.MethodGet, path, nil)
	}
	postBody := func() *http.Request {
		return httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"probe":1}`))
	}

	cases := []struct {
		name             string
		public           bool
		request          func() *http.Request
		throughMux       bool
		want             int
		wantBody         string
		wantReadDeadline bool
	}{
		{
			name: "disabled with a declared body", public: false,
			request: declaredBody, throughMux: true,
			want: http.StatusNotFound, wantBody: "404 page not found\n",
			wantReadDeadline: true,
		},
		{
			name: "disabled with a chunked body", public: false,
			request: chunkedBody, throughMux: true,
			want: http.StatusNotFound, wantBody: "404 page not found\n",
			wantReadDeadline: true,
		},
		{
			name: "enabled with a declared body", public: true,
			request: declaredBody, throughMux: true,
			want: http.StatusBadRequest, wantBody: "request body not allowed\n",
			wantReadDeadline: true,
		},
		{
			name: "enabled with a chunked body", public: true,
			request: chunkedBody, throughMux: true,
			want: http.StatusBadRequest, wantBody: "request body not allowed\n",
			wantReadDeadline: true,
		},
		{
			name: "disabled without a body", public: false,
			request: bodyless, throughMux: true,
			want: http.StatusNotFound, wantBody: "404 page not found\n",
		},
		{
			name: "enabled without a body", public: true,
			request: bodyless, throughMux: true,
			want: http.StatusOK,
		},
		{
			// ServeMux answers 405 for a POST, so this one calls the handler to
			// cover the guard itself.
			name: "POST with a body", public: true,
			request: postBody,
			want:    http.StatusBadRequest, wantBody: "request body not allowed\n",
			wantReadDeadline: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := publicHistoryFixture()
			provider := &fakeProvider{snap: phase6Snapshot()}
			res := phase6Resolver()
			srv := New(Deps{
				Provider:         provider,
				Authorizer:       res,
				Authenticator:    res,
				Access:           res,
				PublicStatus:     tc.public,
				History:          h,
				MaxPublicHistory: 1,
				Log:              discardLogger(),
			})
			srv.now = func() time.Time { return phase6Base }

			rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
			req := tc.request()
			before := time.Now()
			if tc.throughMux {
				srv.Handler().ServeHTTP(rec, req)
			} else {
				srv.handlePublicHistory(rec, req)
			}

			if rec.Code != tc.want {
				t.Fatalf("history request = %d, want %d; body=%s",
					rec.Code, tc.want, rec.Body.Bytes())
			}
			if tc.wantBody != "" && rec.Body.String() != tc.wantBody {
				t.Errorf("body = %q, want %q", rec.Body.String(), tc.wantBody)
			}
			if got := rec.Header().Get("Connection"); tc.wantReadDeadline {
				if got != "close" {
					t.Errorf("Connection = %q, want close", got)
				}
			} else if got != "" && got != "keep-alive" {
				t.Errorf("Connection = %q on a bodyless path, want no close directive", got)
			}

			readDeadlines := rec.recordedRead()
			if !tc.wantReadDeadline {
				if len(readDeadlines) != 0 {
					t.Errorf("read deadlines = %v on a bodyless path, want none", readDeadlines)
				}
			} else {
				if len(readDeadlines) == 0 {
					t.Fatal("no read deadline recorded; the body cleanup must be bounded")
				}
				for i, deadline := range readDeadlines {
					if deadline.IsZero() {
						t.Errorf("read deadline %d was cleared; it must stay armed through the server's cleanup", i)
						continue
					}
					if got := deadline.Sub(before); got < readTimeout-2*time.Second || got > readTimeout+5*time.Second {
						t.Errorf("read deadline %d = %s after the request, want about %s", i, got, readTimeout)
					}
				}
			}
			t.Logf("status=%d Connection=%q read-deadlines=%v body=%q",
				rec.Code, rec.Header().Get("Connection"), readDeadlines, rec.Body.String())

			// Every body-bearing refusal is cheap: no slot, no snapshot, no
			// history read.
			if tc.wantReadDeadline {
				if got := srv.publicHistoryInflight.Load(); got != 0 {
					t.Errorf("in-flight history slots after the refusal = %d, want 0", got)
				}
				if got := provider.callsMade(); got != 0 {
					t.Errorf("snapshot reads after the refusal = %d, want 0", got)
				}
				if transitions, lastBefore := h.calls(); transitions != 0 || lastBefore != 0 {
					t.Errorf("history reads after the refusal = (%d, %d), want (0, 0)",
						transitions, lastBefore)
				}
			}

			// A refused body leaves capacity intact: the same server still
			// serves the shape the route documents, with the slot released.
			if tc.wantReadDeadline && tc.public {
				ok := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
				srv.Handler().ServeHTTP(ok, bodyless())
				if ok.Code != http.StatusOK {
					t.Errorf("history after a body refusal = %d, want 200; body=%s",
						ok.Code, ok.Body.Bytes())
				}
				if got := srv.publicHistoryInflight.Load(); got != 0 {
					t.Errorf("in-flight history slots after a served request = %d, want 0", got)
				}
			}
		})
	}
}

// deadlineResponseRecorder is a ResponseWriter that carries the methods
// http.NewResponseController looks for, so a test can see the read and write
// deadlines the handler puts on this route. A bare httptest.ResponseRecorder
// cannot: both controllers report ErrNotSupported there.
type deadlineResponseRecorder struct {
	*httptest.ResponseRecorder

	mu            sync.Mutex
	deadlines     []time.Time
	readDeadlines []time.Time
}

// SetWriteDeadline records the write deadline the route set, in order. It never
// fails: the point is to observe the call, not to simulate a socket.
func (d *deadlineResponseRecorder) SetWriteDeadline(t time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadlines = append(d.deadlines, t)
	return nil
}

// SetReadDeadline records the read deadline the route set, in order. A zero
// value is a clear, and the body-bearing route must never record one.
func (d *deadlineResponseRecorder) SetReadDeadline(t time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.readDeadlines = append(d.readDeadlines, t)
	return nil
}

// recorded returns the write deadlines set so far, oldest first.
func (d *deadlineResponseRecorder) recorded() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Time(nil), d.deadlines...)
}

// recordedRead returns the read deadlines set so far, oldest first.
func (d *deadlineResponseRecorder) recordedRead() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Time(nil), d.readDeadlines...)
}

// publicHourlyHistoryFixture is one aligned hourly bucket for api, so the
// resolution=hourly path answers 200 with a valid grid.
func publicHourlyHistoryFixture() *fakeHistory {
	return &fakeHistory{rollups: []store.Rollup{{
		ResourceKind:  model.KindMonitor,
		ResourceID:    "api",
		BucketStart:   time.Date(2026, 10, 18, 23, 0, 0, 0, time.UTC),
		BucketSeconds: 3600,
		UpSeconds:     3600,
	}}}
}

// resultsFailingHistory is the interval fixture with only the results read
// failing: the seam for the 503 the handler answers when the optional result
// projection cannot be read after the document itself was built.
type resultsFailingHistory struct{ *fakeHistory }

func (resultsFailingHistory) ResultsBetween(context.Context, string, time.Time, time.Time, int) ([]store.CheckResult, error) {
	return nil, errors.New("results read failed")
}

// delayedRollupHistory blocks the hourly rollup read until release, announcing
// entry on entered. It is the hourly counterpart of fakeHistory's
// LastTransitionBefore seam: a test can tell exactly when the read finished, so
// it can prove the write deadline was armed after it, not before it.
type delayedRollupHistory struct {
	*fakeHistory
	entered chan struct{}
	release <-chan struct{}
}

func (h delayedRollupHistory) Rollups(ctx context.Context, kind model.ResourceKind, id string, from, to time.Time, limit int) ([]store.Rollup, error) {
	if h.entered != nil {
		select {
		case h.entered <- struct{}{}:
		default:
		}
	}
	if h.release != nil {
		<-h.release
	}
	return h.fakeHistory.Rollups(ctx, kind, id, from, to, limit)
}

// TestPublicHistoryBoundsResponseWrite covers the stalled-client case: this
// handler holds a capacity slot through the response write, and the daemon sets
// no server-wide WriteTimeout (SSE is long-lived), so the route itself must
// bound the write. Every response written while the slot is held is covered: the
// documents of both resolutions, the 404 of an unknown resource, the 503 of a
// failed snapshot, the 503 of a failed results lookup and the 422 of an
// over-wide window.
func TestPublicHistoryBoundsResponseWrite(t *testing.T) {
	const writeTimeout = 15 * time.Second

	cases := []struct {
		name  string
		path  string
		build func() *Server
		want  int
	}{
		{
			name:  "interval document",
			path:  publicIntervalPath,
			build: func() *Server { return publicServer(t, true, publicHistoryFixture(), nil) },
			want:  http.StatusOK,
		},
		{
			name:  "hourly document",
			path:  publicHourlyPath,
			build: func() *Server { return publicServer(t, true, publicHourlyHistoryFixture(), nil) },
			want:  http.StatusOK,
		},
		{
			name: "window too large",
			path: publicIntervalPath,
			build: func() *Server {
				return publicServer(t, true, &fakeHistory{rows: make([]model.Transition, maxHistoryTransitions)}, nil)
			},
			want: http.StatusUnprocessableEntity,
		},
		{
			name:  "unknown resource",
			path:  "/api/v1/status/nope/history?" + publicHistoryQuery,
			build: func() *Server { return publicServer(t, true, publicHistoryFixture(), nil) },
			want:  http.StatusNotFound,
		},
		{
			name: "snapshot failure",
			path: publicIntervalPath,
			build: func() *Server {
				return publicServerWithProvider(t, &fakeProvider{err: context.DeadlineExceeded}, publicHistoryFixture())
			},
			want: http.StatusServiceUnavailable,
		},
		{
			name: "results failure",
			path: publicIntervalPath,
			build: func() *Server {
				return publicServer(t, true, resultsFailingHistory{publicHistoryFixture()}, nil)
			},
			want: http.StatusServiceUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := tc.build()
			rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
			before := time.Now()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != tc.want {
				t.Fatalf("public history = %d, want %d; body=%s", rec.Code, tc.want, rec.Body.Bytes())
			}

			bounded := nonZeroDeadline(t, rec.recorded())
			if got := bounded.Sub(before); got < writeTimeout-time.Second || got > writeTimeout+5*time.Second {
				t.Errorf("write deadline = %s after the request, want about %s", got, writeTimeout)
			}
		})
	}
}

// nonZeroDeadline returns the last non-zero deadline the route recorded, or
// fails the test when it recorded none.
func nonZeroDeadline(t *testing.T, deadlines []time.Time) time.Time {
	t.Helper()
	var bounded time.Time
	for _, d := range deadlines {
		if !d.IsZero() {
			bounded = d
		}
	}
	if bounded.IsZero() {
		t.Fatalf("no non-zero write deadline recorded: deadlines = %v", deadlines)
	}
	return bounded
}

// TestPublicHistoryDeadlineStartsAtWrite pins when the deadline is armed: the 15
// seconds are the write's budget, not the request's, so a slow read must not
// spend them before the first byte. Each case holds one read for well over the
// tolerance below; a deadline armed when the branch is entered would already be
// partly spent when the read returns, while one armed on the first write is
// reset to now + 15s.
func TestPublicHistoryDeadlineStartsAtWrite(t *testing.T) {
	// 500ms is comfortably longer than the tolerance below, so the two
	// behaviours cannot be confused by scheduling noise.
	const readStall = 500 * time.Millisecond
	const tolerance = 200 * time.Millisecond

	cases := []struct {
		name    string
		path    string
		history func(entered chan struct{}, release <-chan struct{}) HistoryReader
	}{
		{
			name: "interval read",
			path: publicIntervalPath,
			history: func(entered chan struct{}, release <-chan struct{}) HistoryReader {
				h := publicHistoryFixture()
				h.lastBeforeEntered = entered
				h.holdLastBefore = release
				return h
			},
		},
		{
			// The hourly read runs inside writeHourlyHistory, which this route
			// shares with the authenticated one: the deadline must still be armed
			// after it returns, not when the branch is entered.
			name: "hourly read",
			path: publicHourlyPath,
			history: func(entered chan struct{}, release <-chan struct{}) HistoryReader {
				return delayedRollupHistory{
					fakeHistory: publicHourlyHistoryFixture(),
					entered:     entered,
					release:     release,
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			entered := make(chan struct{}, 1)

			srv := publicServer(t, true, tc.history(entered, release), nil)
			rec := &deadlineResponseRecorder{ResponseRecorder: httptest.NewRecorder()}

			served := make(chan struct{})
			go func() {
				srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
				close(served)
			}()

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the history request never reached the held read")
			}
			time.Sleep(readStall)
			readReturned := time.Now()
			close(release)
			select {
			case <-served:
			case <-time.After(5 * time.Second):
				t.Fatal("the history request did not finish after release")
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("public history = %d, want 200; body=%s", rec.Code, rec.Body.Bytes())
			}

			bounded := nonZeroDeadline(t, rec.recorded())
			if earliest := readReturned.Add(publicHistoryWriteTimeout - tolerance); bounded.Before(earliest) {
				t.Errorf("write deadline = %s, want no earlier than %s: the deadline must be armed at the write, not when the branch is entered",
					bounded, earliest)
			}
		})
	}
}

// publicIncidentFixture is one open and one resolved incident for api. All rows
// belong to api because the store performs the resource filter the handler
// passes down; the filter itself is asserted separately.
func publicIncidentFixture() *fakeIncidents {
	opened := phase6Base.Add(-2 * time.Hour)
	resolved := phase6Base.Add(-time.Hour)
	return &fakeIncidents{rows: []store.Incident{
		{ID: 7, ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: phase6Base.Add(-30 * time.Minute)},
		{ID: 5, ResourceKind: model.KindMonitor, ResourceID: "api", OpenedAt: opened, ResolvedAt: resolved,
			AcknowledgedAt: resolved},
	}}
}

// TestPublicIncidents covers the public incident listing: exact row keys with no
// diagnostic field, the default and capped page sizes, all states, and the same
// 404 semantics as the other public routes.
func TestPublicIncidents(t *testing.T) {
	inc := publicIncidentFixture()
	srv := publicServer(t, true, nil, inc)

	status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/status/api/incidents", "", "")
	if status != http.StatusOK {
		t.Fatalf("public incidents = %d, want 200; body=%s", status, raw)
	}
	if got, want := objectKeys(t, raw), []string{"incidents"}; !reflect.DeepEqual(got, want) {
		t.Errorf("incident document keys = %v, want %v", got, want)
	}
	var doc struct {
		Incidents []map[string]json.RawMessage `json:"incidents"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode incidents: %v", err)
	}
	if len(doc.Incidents) != 2 {
		t.Fatalf("incidents = %d, want 2", len(doc.Incidents))
	}
	wantKeys := []string{"duration_s", "id", "opened_at", "resolved_at", "state"}
	if got := keysOf(doc.Incidents[0]); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("open incident keys = %v, want %v", got, wantKeys)
	}
	if got := keysOf(doc.Incidents[1]); !reflect.DeepEqual(got, wantKeys) {
		t.Errorf("resolved incident keys = %v, want %v", got, wantKeys)
	}
	for key, want := range map[string]string{
		"id": "7", "state": `"open"`, "opened_at": `"2026-10-20T11:30:00Z"`,
		"resolved_at": "null", "duration_s": "1800",
	} {
		if got := string(doc.Incidents[0][key]); got != want {
			t.Errorf("open incident.%s = %s, want %s", key, got, want)
		}
	}
	for key, want := range map[string]string{
		"id": "5", "state": `"resolved"`, "opened_at": `"2026-10-20T10:00:00Z"`,
		"resolved_at": `"2026-10-20T11:00:00Z"`, "duration_s": "3600",
	} {
		if got := string(doc.Incidents[1][key]); got != want {
			t.Errorf("resolved incident.%s = %s, want %s", key, got, want)
		}
	}
	for _, forbidden := range []string{
		"error", "metadata", "result_class", "class", "cause",
		"acknowledged_at", "resource",
	} {
		if strings.Contains(string(raw), `"`+forbidden+`"`) {
			t.Errorf("public incidents carry forbidden key %q: %s", forbidden, raw)
		}
	}

	// The store filter is the resource's own rows, newest first, with the public
	// default and cap.
	filter := inc.lastFilter()
	if filter.ResourceID != "api" || filter.ResourceKind != model.KindMonitor {
		t.Errorf("filter = %+v, want the api monitor only", filter)
	}
	if filter.Limit != 50 {
		t.Errorf("default filter limit = %d, want 50", filter.Limit)
	}
	if filter.OpenOnly || filter.ResolvedOnly {
		t.Errorf("filter states = open:%v resolved:%v, want all states", filter.OpenOnly, filter.ResolvedOnly)
	}

	status, raw, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/status/api/incidents?limit=1000", "", "")
	if status != http.StatusOK {
		t.Fatalf("capped incidents = %d, want 200; body=%s", status, raw)
	}
	if got := inc.lastFilter().Limit; got != 200 {
		t.Errorf("limit=1000 filter limit = %d, want the 200 cap", got)
	}

	for _, query := range []string{"limit=0", "limit=-3", "limit=abc"} {
		status, raw, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/status/api/incidents?"+query, "", "")
		if status != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400; body=%s", query, status, raw)
		}
	}

	// Unpublished and unknown are 404.
	for _, path := range []string{
		"/api/v1/status/db-b/incidents",
		"/api/v1/status/nope/incidents",
	} {
		status, raw, _ := phase6Do(t, srv, http.MethodGet, path, "", "")
		if status != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404; body=%s", path, status, raw)
		}
	}

	// An absent store is 503.
	withoutStore := publicServer(t, true, nil, nil)
	status, raw, _ = phase6Do(t, withoutStore, http.MethodGet, "/api/v1/status/api/incidents", "", "")
	if status != http.StatusServiceUnavailable {
		t.Errorf("incidents without a store = %d, want 503; body=%s", status, raw)
	}

	// A junk bearer token changes nothing.
	status, raw, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/status/api/incidents", "junk-token", "")
	if status != http.StatusOK {
		t.Errorf("incidents with a junk bearer = %d, want 200; body=%s", status, raw)
	}
}

func TestPublicBulkHistoryCacheAndBounds(t *testing.T) {
	now := phase6Base
	h := publicHistoryFixture()
	provider := &fakeProvider{snap: phase6Snapshot()}
	res := phase6Resolver()
	srv := New(Deps{
		Provider:      provider,
		Authorizer:    res,
		Authenticator: res,
		Access:        res,
		PublicStatus:  true,
		History:       h,
		Config:        &config.Config{Access: config.Access{PublicStatus: true, PublicStatusCacheTTL: 30 * time.Second}},
		Log:           discardLogger(),
	})
	srv.now = func() time.Time { return now }

	// First request builds and caches; published resources only, no results or diagnostics.
	status, raw, hdr := phase6Do(t, srv, http.MethodGet, "/api/v1/status/history?window=24h", "", "")
	if status != http.StatusOK {
		t.Fatalf("bulk history = %d, want 200; body=%s", status, raw)
	}
	if got := hdr.Get("Cache-Control"); got != "public, max-age=30" {
		t.Errorf("Cache-Control = %q, want public, max-age=30", got)
	}
	for _, forbidden := range []string{"db-b", `"site"`, `"results"`, `"config_generation"`, `"error"`, `"metadata"`, `"latency_ms"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("bulk history leaked %s: %s", forbidden, raw)
		}
	}
	var doc publicBulkHistoryDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode bulk history: %v", err)
	}
	if doc.CacheTTLSeconds != 30 {
		t.Errorf("cache_ttl_seconds = %d, want 30", doc.CacheTTLSeconds)
	}
	if len(doc.Items) != 4 { // api, db-a, web, db (published only)
		t.Fatalf("items = %d, want 4 (%v)", len(doc.Items), doc.Items)
	}
	if doc.Items["db"].Resource.Kind != "group" || doc.Items["api"].Resource.Kind != "monitor" || doc.Items["web"].Resource.Kind != "monitor" {
		t.Errorf("unexpected resource kinds: db=%+v api=%+v web=%+v", doc.Items["db"].Resource, doc.Items["api"].Resource, doc.Items["web"].Resource)
	}
	if got := provider.callsMade(); got != 1 {
		t.Fatalf("provider calls after miss = %d, want 1", got)
	}

	// Second request within TTL is a cache hit: no extra snapshot or history reads.
	now = now.Add(10 * time.Second)
	status, _, hdr = phase6Do(t, srv, http.MethodGet, "/api/v1/status/history?window=24h", "", "")
	if status != http.StatusOK {
		t.Fatalf("cached bulk history = %d, want 200", status)
	}
	if got := hdr.Get("Cache-Control"); got != "public, max-age=20" {
		t.Errorf("Cache-Control on hit = %q, want public, max-age=20", got)
	}
	if got := provider.callsMade(); got != 1 {
		t.Errorf("provider calls after cache hit = %d, want 1", got)
	}

	// After TTL expires, rebuild runs once more.
	now = now.Add(25 * time.Second)
	status, _, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/status/history?window=24h", "", "")
	if status != http.StatusOK {
		t.Fatalf("expired bulk history = %d, want 200", status)
	}
	if got := provider.callsMade(); got != 2 {
		t.Errorf("provider calls after expiry = %d, want 2", got)
	}

	// SetConfig clears cache immediately even inside TTL.
	srv.SetConfig(&config.Config{Access: config.Access{PublicStatus: true, PublicStatusCacheTTL: 30 * time.Second}})
	status, _, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/status/history?window=24h", "", "")
	if status != http.StatusOK {
		t.Fatalf("post-reload bulk history = %d, want 200", status)
	}
	if got := provider.callsMade(); got != 3 {
		t.Errorf("provider calls after SetConfig = %d, want 3", got)
	}

	// TTL=0 disables caching completely.
	srv.SetConfig(&config.Config{Access: config.Access{PublicStatus: true, PublicStatusCacheTTL: 0}})
	status, _, hdr = phase6Do(t, srv, http.MethodGet, "/api/v1/status/history?window=24h", "", "")
	if status != http.StatusOK || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("ttl=0 bulk history = %d Cache-Control=%q, want 200 no-store", status, hdr.Get("Cache-Control"))
	}
	status, _, _ = phase6Do(t, srv, http.MethodGet, "/api/v1/status/history?window=24h", "", "")
	if status != http.StatusOK {
		t.Fatalf("ttl=0 second bulk history = %d, want 200", status)
	}
	if got := provider.callsMade(); got != 5 {
		t.Errorf("provider calls with ttl=0 = %d, want 5", got)
	}

	// Bad window and request body are 400; disabled public view is 404.
	if st, _, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/status/history?window=90d", "", ""); st != http.StatusBadRequest {
		t.Errorf("invalid window = %d, want 400", st)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/status/history?window=24h", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Connection") != "close" {
		t.Errorf("body-bearing bulk request = %d Connection=%q, want 400 close", rec.Code, rec.Header().Get("Connection"))
	}
	srv.SetPublicStatus(false)
	if st, _, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/status/history?window=24h", "", ""); st != http.StatusNotFound {
		t.Errorf("disabled bulk history = %d, want 404", st)
	}
}

func TestPublicBulkHistorySingleflightAndReloadRace(t *testing.T) {
	t.Run("coalesces concurrent misses", func(t *testing.T) {
		release := make(chan struct{})
		entered := make(chan struct{}, 4)
		h := publicHistoryFixture()
		h.holdLastBefore = release
		h.lastBeforeEntered = entered

		provider := &fakeProvider{snap: phase6Snapshot()}
		res := phase6Resolver()
		srv := New(Deps{
			Provider:      provider,
			Authorizer:    res,
			Authenticator: res,
			Access:        res,
			PublicStatus:  true,
			History:       h,
			Config:        &config.Config{Access: config.Access{PublicStatus: true, PublicStatusCacheTTL: 30 * time.Second}},
			Log:           discardLogger(),
		})
		srv.now = func() time.Time { return phase6Base }

		results := make(chan int, 3)
		for range 3 {
			go func() {
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/status/history?window=1h", nil))
				results <- rec.Code
			}()
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("leader never reached history read")
		}
		time.Sleep(20 * time.Millisecond)
		close(release)
		for range 3 {
			if code := <-results; code != http.StatusOK {
				t.Errorf("coalesced request = %d, want 200", code)
			}
		}
		if got := provider.callsMade(); got != 1 {
			t.Errorf("provider calls during singleflight = %d, want 1", got)
		}
	})

	t.Run("reload mid-flight does not cache stale result", func(t *testing.T) {
		release := make(chan struct{})
		entered := make(chan struct{}, 4)
		h := publicHistoryFixture()
		h.holdLastBefore = release
		h.lastBeforeEntered = entered

		provider := &fakeProvider{snap: phase6Snapshot()}
		res := phase6Resolver()
		srv := New(Deps{
			Provider:      provider,
			Authorizer:    res,
			Authenticator: res,
			Access:        res,
			PublicStatus:  true,
			History:       h,
			Config:        &config.Config{Access: config.Access{PublicStatus: true, PublicStatusCacheTTL: 30 * time.Second}},
			Log:           discardLogger(),
		})
		srv.now = func() time.Time { return phase6Base }

		done := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/status/history?window=1h", nil))
			done <- rec.Code
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("leader never reached history read")
		}
		srv.SetConfig(&config.Config{Access: config.Access{PublicStatus: true, PublicStatusCacheTTL: 30 * time.Second}})
		close(release)
		if code := <-done; code != http.StatusOK {
			t.Fatalf("leader request = %d, want 200", code)
		}
		if st, _, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/status/history?window=1h", "", ""); st != http.StatusOK {
			t.Fatalf("post-reload request = %d, want 200", st)
		}
		if got := provider.callsMade(); got != 2 {
			t.Errorf("provider calls after mid-flight SetConfig = %d, want 2", got)
		}
	})

	t.Run("leader cancel does not fail coalesced waiter", func(t *testing.T) {
		release := make(chan struct{})
		entered := make(chan struct{}, 4)
		h := publicHistoryFixture()
		h.holdLastBefore = release
		h.lastBeforeEntered = entered

		provider := &fakeProvider{snap: phase6Snapshot()}
		res := phase6Resolver()
		srv := New(Deps{
			Provider:      provider,
			Authorizer:    res,
			Authenticator: res,
			Access:        res,
			PublicStatus:  true,
			History:       h,
			Config:        &config.Config{Access: config.Access{PublicStatus: true, PublicStatusCacheTTL: 30 * time.Second}},
			Log:           discardLogger(),
		})
		srv.now = func() time.Time { return phase6Base }

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		leaderDone := make(chan struct{})
		go func() {
			defer close(leaderDone)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/status/history?window=1h", nil).WithContext(leaderCtx)
			srv.Handler().ServeHTTP(rec, req)
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("leader never reached history read")
		}

		waiterCode := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/status/history?window=1h", nil)
			srv.Handler().ServeHTTP(rec, req)
			waiterCode <- rec.Code
		}()
		time.Sleep(20 * time.Millisecond)
		cancelLeader()

		select {
		case <-leaderDone:
		case <-time.After(5 * time.Second):
			t.Fatal("canceled leader did not return")
		}
		close(release)

		select {
		case code := <-waiterCode:
			if code != http.StatusOK {
				t.Fatalf("waiter after leader cancel = %d, want 200", code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("waiter did not finish after release")
		}
		if got := srv.publicHistoryInflight.Load(); got != 0 {
			t.Errorf("in-flight history slots = %d, want 0", got)
		}
		// Follow-up request should hit the cached entry populated by the detached build.
		if st, _, _ := phase6Do(t, srv, http.MethodGet, "/api/v1/status/history?window=1h", "", ""); st != http.StatusOK {
			t.Fatalf("follow-up request = %d, want 200", st)
		}
		if got := provider.callsMade(); got != 1 {
			t.Errorf("provider calls = %d, want 1", got)
		}
	})
}
