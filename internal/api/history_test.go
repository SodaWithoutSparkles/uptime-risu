package api

import (
	"context"
	"encoding/json"
	"net/http"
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

// fakeHistory is a HistoryReader that returns whatever the test told it to and
// records how it was asked, so a test can assert both the document and the
// bound the handler put on the read. No SQLite is involved: the reads are the
// store's job to get right, and the handler's job is to compose them.
type fakeHistory struct {
	prev         *model.Transition
	rows         []model.Transition
	observations []time.Time
	results      []store.CheckResult
	rollups      []store.Rollup
	err          error

	mu                sync.Mutex
	lastBeforeCalls   int
	transitionLimit   int
	observationLimit  int
	resultsLimit      int
	transitionsCalled int
	rollupCalls       int
	rollupLimit       int

	// holdLastBefore, when non-nil, makes LastTransitionBefore block until it is
	// closed, after announcing the entry on lastBeforeEntered. It is the seam
	// the public-history capacity test uses to keep one request inside the cap.
	holdLastBefore    <-chan struct{}
	lastBeforeEntered chan struct{}
}

func (f *fakeHistory) LastTransitionBefore(context.Context, model.ResourceKind, string, time.Time) (*model.Transition, error) {
	if f.lastBeforeEntered != nil {
		select {
		case f.lastBeforeEntered <- struct{}{}:
		default:
		}
	}
	if f.holdLastBefore != nil {
		<-f.holdLastBefore
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastBeforeCalls++
	return f.prev, f.err
}

func (f *fakeHistory) TransitionsBetween(_ context.Context, _ model.ResourceKind, _ string, _, _ time.Time, limit int) ([]model.Transition, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.transitionsCalled++
	f.transitionLimit = limit
	return f.rows, f.err
}

func (f *fakeHistory) ObservationsBetween(_ context.Context, _ string, _, _ time.Time, limit int) ([]time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observationLimit = limit
	return f.observations, f.err
}

func (f *fakeHistory) ResultsBetween(_ context.Context, _ string, _, _ time.Time, limit int) ([]store.CheckResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resultsLimit = limit
	if len(f.results) <= limit {
		return f.results, f.err
	}
	return f.results[:limit], f.err
}

func (f *fakeHistory) Rollups(_ context.Context, _ model.ResourceKind, _ string, _, _ time.Time, limit int) ([]store.Rollup, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rollupCalls++
	f.rollupLimit = limit
	if len(f.rollups) <= limit {
		return f.rollups, f.err
	}
	return f.rollups[:limit], f.err
}

func (f *fakeHistory) calls() (transitions, lastBefore int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.transitionsCalled, f.lastBeforeCalls
}

func (f *fakeHistory) rollupReads() (calls, limit int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rollupCalls, f.rollupLimit
}

// historyBase is the pinned "now" and window origin the history tests query
// around: a one-minute window starting at 2026-10-19T00:00:00Z.
var historyBase = time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)

const historyWindowQuery = "from=2026-10-19T00:00:00Z&to=2026-10-19T00:01:00Z"

// historyServer builds a server whose snapshot declares one monitor, so the
// existence check answers 200 for "api".
func historyServer(t *testing.T, h HistoryReader, auth authz.Authorizer) *Server {
	t.Helper()
	if auth == nil {
		auth = allowAll{}
	}
	provider := &fakeProvider{snap: engine.Snapshot{
		GeneratedAt: historyBase,
		Monitors:    []engine.MonitorView{{ID: "api", Name: "api", State: model.StateUp, Enabled: true}},
		Groups:      []engine.GroupView{{ID: "edge", Name: "edge", State: model.StateUp, Policy: model.PolicyAll}},
	}}
	srv := New(Deps{Provider: provider, Authorizer: auth, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{}, History: h, Log: discardLogger()})
	srv.now = func() time.Time { return historyBase.Add(time.Hour) }
	return srv
}

// TestHistoryMonitorDocument asserts the whole §8.3.1 response, byte for byte:
// the interval reconstruction, the covered-time denominator, coverage, the
// observation gap and the generation all have to be on the wire together, and
// a client has to be able to check the arithmetic rather than trust it.
//
// The scenario is one minute: UP from the previous transition until a DOWN
// transition 30 seconds in, then DOWN to the end. UP and DOWN are both known,
// so covered time is the whole window; availability is the 30 available
// seconds over those 60. Two observations, 20 seconds apart, make the gap
// unambiguous at 20s.
func TestHistoryMonitorDocument(t *testing.T) {
	h := &fakeHistory{
		prev: &model.Transition{
			ID: 1, ResourceKind: model.KindMonitor, ResourceID: "api",
			ToState: model.StateUp, At: historyBase.Add(-10 * time.Second), ConfigGeneration: 1,
		},
		rows: []model.Transition{{
			ID: 2, ResourceKind: model.KindMonitor, ResourceID: "api",
			FromState: model.StateUp, ToState: model.StateDown,
			At: historyBase.Add(30 * time.Second), ConfigGeneration: 7, Cause: model.CauseCheck,
		}},
		observations: []time.Time{historyBase.Add(20 * time.Second), historyBase.Add(40 * time.Second)},
	}
	srv := historyServer(t, h, nil)

	status, body, header := get(t, srv, "/api/v1/history?resource=api&kind=monitor&"+historyWindowQuery)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	if got := header.Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}

	want := `{"resource":{"id":"api","kind":"monitor"},` +
		`"window":{"from":"2026-10-19T00:00:00Z","to":"2026-10-19T00:01:00Z"},` +
		`"resolution":"intervals",` +
		`"availability":0.5,"covered_seconds":60,"coverage":1,` +
		`"max_observation_gap_seconds":20,"observations":2,"config_generation":7,` +
		`"downsampled":false,"interval_bucket_seconds":0,` +
		`"intervals":[` +
		`{"state":"UP","from":"2026-10-19T00:00:00Z","to":"2026-10-19T00:00:30Z"},` +
		`{"state":"DOWN","from":"2026-10-19T00:00:30Z","to":"2026-10-19T00:01:00Z"}` +
		`]}` + "\n"
	if got := string(body); got != want {
		t.Errorf("document =\n%s\nwant\n%s", got, want)
	}
}

// TestHistoryWithoutEvidenceHasNullAvailability covers §8.3: UNKNOWN time is
// excluded from both numerator and denominator, so a resource with no evidence
// reports availability null rather than 0 — "everything is down" and "nothing
// is known" are different claims — and the covered-time denominator says 0.
func TestHistoryWithoutEvidenceHasNullAvailability(t *testing.T) {
	srv := historyServer(t, &fakeHistory{}, nil)

	status, body, _ := get(t, srv, "/api/v1/history?resource=api&kind=monitor&"+historyWindowQuery)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}

	want := `{"resource":{"id":"api","kind":"monitor"},` +
		`"window":{"from":"2026-10-19T00:00:00Z","to":"2026-10-19T00:01:00Z"},` +
		`"resolution":"intervals",` +
		`"availability":null,"covered_seconds":0,"coverage":0,` +
		`"max_observation_gap_seconds":60,"observations":0,"config_generation":0,` +
		`"downsampled":false,"interval_bucket_seconds":0,` +
		`"intervals":[]}` + "\n"
	if got := string(body); got != want {
		t.Errorf("document =\n%s\nwant\n%s", got, want)
	}
}

// TestHistoryGroupUsesTransitionTimestampsAsObservations covers §8.3.1's group
// rule: group evaluations are not persisted as results, so the transition
// timestamps are the evidence points, and the handler must not ask the results
// table for a group at all.
func TestHistoryGroupUsesTransitionTimestampsAsObservations(t *testing.T) {
	rows := []model.Transition{
		{ID: 1, ResourceKind: model.KindGroup, ResourceID: "edge", ToState: model.StateUp, At: historyBase.Add(10 * time.Second), ConfigGeneration: 3},
		{ID: 2, ResourceKind: model.KindGroup, ResourceID: "edge", FromState: model.StateUp, ToState: model.StateDown, At: historyBase.Add(40 * time.Second), ConfigGeneration: 3},
	}
	h := &fakeHistory{rows: rows}
	srv := historyServer(t, h, nil)

	status, body, _ := get(t, srv, "/api/v1/history?kind=group&resource=edge&"+historyWindowQuery)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	// No predecessor and no leading state: the window opens uncovered until the
	// first transition, so covered time is the 50 seconds from the UP
	// transition to the end, of which 20 are DOWN. The gap between the two
	// observation timestamps is 30s.
	if !strings.Contains(string(body), `"availability":0.6`) {
		t.Errorf("availability = %s, want 0.6 (30 of 50 covered seconds up)", body)
	}
	if !strings.Contains(string(body), `"max_observation_gap_seconds":30`) {
		t.Errorf("max_observation_gap_seconds = %s, want 30", body)
	}
	if !strings.Contains(string(body), `"observations":2`) {
		t.Errorf("observations = %s, want 2", body)
	}
	if got, _ := h.calls(); got != 1 {
		t.Errorf("TransitionsBetween calls = %d, want 1", got)
	}
}

// TestHistoryDefaultsWindowToTheLastDay covers the documented defaults: `to` is
// now and `from` is 24h before it, and the echoed window is the resolved one so
// a client never has to guess which window it received.
func TestHistoryDefaultsWindowToTheLastDay(t *testing.T) {
	srv := historyServer(t, &fakeHistory{}, nil)

	status, body, _ := get(t, srv, "/api/v1/history?resource=api&kind=monitor")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}
	want := `"window":{"from":"2026-10-18T01:00:00Z","to":"2026-10-19T01:00:00Z"}`
	if !strings.Contains(string(body), want) {
		t.Errorf("window = %s, want it to contain %s", body, want)
	}
}

// TestHistoryRejectsBadRequests covers §10.1's bounded, consistent errors: an
// unparsable timestamp, a reversed or zero-length window, an over-wide window
// and a kind that is not one of the two are all the caller's fault and are all
// 400, with a body that does not echo the input back.
func TestHistoryRejectsBadRequests(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  string
	}{
		{"missing kind", "resource=api", "invalid kind: want monitor or group\n"},
		{"unknown kind", "kind=incident&resource=api", "invalid kind: want monitor or group\n"},
		{"missing resource", "kind=monitor", "missing resource\n"},
		{"bad from", "kind=monitor&resource=api&from=yesterday", "invalid timestamp: want RFC 3339\n"},
		{"bad to", "kind=monitor&resource=api&to=2026-10-19", "invalid timestamp: want RFC 3339\n"},
		{
			"reversed window",
			"kind=monitor&resource=api&from=2026-10-19T00:01:00Z&to=2026-10-19T00:00:00Z",
			"from must be before to\n",
		},
		{
			"zero-length window",
			"kind=monitor&resource=api&from=2026-10-19T00:00:00Z&to=2026-10-19T00:00:00Z",
			"from must be before to\n",
		},
		{
			"window beyond 90 days",
			"kind=monitor&resource=api&from=2026-01-01T00:00:00Z&to=2026-10-19T00:00:00Z",
			"window exceeds 90 days\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &fakeHistory{}
			srv := historyServer(t, h, nil)

			status, body, _ := get(t, srv, "/api/v1/history?"+tc.query)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%q", status, body)
			}
			if got := string(body); got != tc.want {
				t.Errorf("body = %q, want %q", got, tc.want)
			}
			if transitions, lastBefore := h.calls(); transitions != 0 || lastBefore != 0 {
				t.Errorf("reader was called (%d, %d) for a rejected request", transitions, lastBefore)
			}
		})
	}
}

// TestHistoryUnknownResourceIsNotFound: an id nobody configured is 404, not an
// empty history, which would be indistinguishable from "configured but idle".
func TestHistoryUnknownResourceIsNotFound(t *testing.T) {
	for _, kind := range []string{"monitor", "group"} {
		t.Run(kind, func(t *testing.T) {
			h := &fakeHistory{}
			srv := historyServer(t, h, nil)

			status, body, _ := get(t, srv, "/api/v1/history?kind="+kind+"&resource=nope&"+historyWindowQuery)
			if status != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body=%q", status, body)
			}
			if got, want := string(body), "unknown resource\n"; got != want {
				t.Errorf("body = %q, want %q", got, want)
			}
			if transitions, lastBefore := h.calls(); transitions != 0 || lastBefore != 0 {
				t.Errorf("reader was called (%d, %d) for an unknown resource", transitions, lastBefore)
			}
		})
	}
}

// TestHistoryResultsProjection covers §12.1's recent-check list: it is present
// only when the caller asks for it and only for a monitor, it reads oldest
// first like `intervals`, and its page size is bounded.
func TestHistoryResultsProjection(t *testing.T) {
	results := []store.CheckResult{
		// Newest first, as the store returns them.
		{MonitorID: "api", At: historyBase.Add(50 * time.Second), LatencyMS: 9, Class: model.ResultUnreachable, OK: false, Err: "connection refused"},
		{MonitorID: "api", At: historyBase.Add(30 * time.Second), LatencyMS: 12, Class: model.ResultOK, OK: true},
		{MonitorID: "api", At: historyBase.Add(10 * time.Second), LatencyMS: 11, Class: model.ResultOK, OK: true},
	}

	t.Run("requested", func(t *testing.T) {
		h := &fakeHistory{results: results}
		srv := historyServer(t, h, nil)

		_, body, _ := get(t, srv, "/api/v1/history?kind=monitor&resource=api&include=results&"+historyWindowQuery)
		var doc struct {
			Results []map[string]json.RawMessage `json:"results"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(doc.Results) != 3 {
			t.Fatalf("results = %d, want 3", len(doc.Results))
		}
		wantAt := []string{"2026-10-19T00:00:10Z", "2026-10-19T00:00:30Z", "2026-10-19T00:00:50Z"}
		for i, r := range doc.Results {
			var at string
			if err := json.Unmarshal(r["at"], &at); err != nil {
				t.Fatalf("decode results[%d].at: %v", i, err)
			}
			if at != wantAt[i] {
				t.Errorf("results[%d].at = %s, want %s (oldest first, like intervals)", i, at, wantAt[i])
			}
		}
		wantKeys := []string{"at", "error", "latency_ms", "ok", "result_class"}
		if got := keysOf(doc.Results[0]); !equalStrings(got, wantKeys) {
			t.Errorf("result keys = %v, want %v", got, wantKeys)
		}
		if got, want := string(doc.Results[0]["result_class"]), `"ok"`; got != want {
			t.Errorf("results[0].result_class = %s, want %s", got, want)
		}
		if got, want := string(doc.Results[2]["error"]), `"connection refused"`; got != want {
			t.Errorf("results[2].error = %s, want %s", got, want)
		}
	})

	t.Run("not requested", func(t *testing.T) {
		srv := historyServer(t, &fakeHistory{results: results}, nil)

		_, body, _ := get(t, srv, "/api/v1/history?kind=monitor&resource=api&"+historyWindowQuery)
		if strings.Contains(string(body), `"results"`) {
			t.Errorf("results present without include=results: %s", body)
		}
	})

	t.Run("group never serves results", func(t *testing.T) {
		h := &fakeHistory{results: results}
		srv := historyServer(t, h, nil)

		_, body, _ := get(t, srv, "/api/v1/history?kind=group&resource=edge&include=results&"+historyWindowQuery)
		if strings.Contains(string(body), `"results"`) {
			t.Errorf("results present for a group: %s", body)
		}
		if got := h.resultsLimit; got != 0 {
			t.Errorf("ResultsBetween was called with limit %d for a group", got)
		}
	})

	t.Run("requested and empty", func(t *testing.T) {
		srv := historyServer(t, &fakeHistory{}, nil)

		_, body, _ := get(t, srv, "/api/v1/history?kind=monitor&resource=api&include=results&"+historyWindowQuery)
		if !strings.Contains(string(body), `"results":[`) {
			t.Errorf("results = %s, want an empty array rather than an omitted key", body)
		}
	})
}

// TestHistoryResultsMetadata covers §5.5/§12.1: a result row's rich metadata is
// published as a raw JSON object in the monitor include=results projection, and
// nowhere it would be unsafe or dishonest — absent, damaged or oversized values
// are omitted rather than re-encoded or truncated, and a group never sees them.
func TestHistoryResultsMetadata(t *testing.T) {
	stored := `{"msg":"disk & <full>","status":500}`
	at := historyBase.Add(10 * time.Second)
	resultsFor := func(metadata string) []store.CheckResult {
		return []store.CheckResult{{
			MonitorID: "api", At: at, LatencyMS: 11, Class: model.ResultAssertionFailed,
			Metadata: metadata,
		}}
	}
	rows := func(t *testing.T, srv *Server, target string) []map[string]json.RawMessage {
		t.Helper()
		status, body, _ := get(t, srv, target)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", status, body)
		}
		var doc struct {
			Results *[]map[string]json.RawMessage `json:"results"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode: %v; body=%q", err, body)
		}
		if doc.Results == nil {
			t.Fatalf("results projection omitted: %s", body)
		}
		return *doc.Results
	}

	t.Run("present as the recorded object", func(t *testing.T) {
		srv := historyServer(t, &fakeHistory{results: resultsFor(stored)}, nil)
		got := rows(t, srv, "/api/v1/history?kind=monitor&resource=api&include=results&"+historyWindowQuery)
		if len(got) != 1 {
			t.Fatalf("results = %d, want 1", len(got))
		}
		raw, ok := got[0]["metadata"]
		if !ok {
			t.Fatalf("metadata omitted; keys = %v", got[0])
		}
		var gotMeta, wantMeta map[string]any
		if err := json.Unmarshal(raw, &gotMeta); err != nil {
			t.Fatalf("metadata is not a JSON object: %v; raw=%s", err, raw)
		}
		if err := json.Unmarshal([]byte(stored), &wantMeta); err != nil {
			t.Fatalf("fixture is not valid JSON: %v; stored=%s", err, stored)
		}
		if !reflect.DeepEqual(gotMeta, wantMeta) {
			t.Errorf("metadata = %v, want %v (the stored object)", gotMeta, wantMeta)
		}
	})

	t.Run("omitted when the row has none", func(t *testing.T) {
		srv := historyServer(t, &fakeHistory{results: resultsFor("")}, nil)
		got := rows(t, srv, "/api/v1/history?kind=monitor&resource=api&include=results&"+historyWindowQuery)
		if _, ok := got[0]["metadata"]; ok {
			t.Errorf("metadata present for a row without any: %v", got[0])
		}
	})

	t.Run("invalid JSON is omitted", func(t *testing.T) {
		srv := historyServer(t, &fakeHistory{results: resultsFor(`{"msg":`)}, nil)
		got := rows(t, srv, "/api/v1/history?kind=monitor&resource=api&include=results&"+historyWindowQuery)
		if _, ok := got[0]["metadata"]; ok {
			t.Errorf("metadata present for an unparsable column: %v", got[0])
		}
	})

	t.Run("over the cap is dropped", func(t *testing.T) {
		oversized := `{"msg":"` + strings.Repeat("x", maxHistoryMetadata) + `"}`
		if len(oversized) <= maxHistoryMetadata || !json.Valid([]byte(oversized)) {
			t.Fatalf("fixture is not valid JSON over the cap: len=%d", len(oversized))
		}
		srv := historyServer(t, &fakeHistory{results: resultsFor(oversized)}, nil)
		got := rows(t, srv, "/api/v1/history?kind=monitor&resource=api&include=results&"+historyWindowQuery)
		if _, ok := got[0]["metadata"]; ok {
			t.Error("metadata over maxHistoryMetadata was published instead of dropped")
		}
	})

	t.Run("group never carries it", func(t *testing.T) {
		srv := historyServer(t, &fakeHistory{results: resultsFor(stored)}, nil)
		status, body, _ := get(t, srv, "/api/v1/history?kind=group&resource=edge&include=results&"+historyWindowQuery)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", status, body)
		}
		if strings.Contains(string(body), `"metadata"`) || strings.Contains(string(body), `"results"`) {
			t.Errorf("group document carries a result projection: %s", body)
		}
	})
}

// TestHistoryRejectsWindowsOverRowCaps covers the truncation guard: a fetch that
// returns exactly its cap may be hiding more rows, so the handler answers 422
// with a bounded JSON error rather than a summary computed over a truncated
// window (§8.3.1). The body must carry no availability, coverage, gap or count,
// so it cannot be mistaken for a partial document.
func TestHistoryRejectsWindowsOverRowCaps(t *testing.T) {
	capBody := func(what string, limit int) string {
		return `{"error":{"type":"window_too_large","message":"window contains more ` +
			what + ` than can be summarised (limit ` + strconv.Itoa(limit) +
			`); narrow the window"}}` + "\n"
	}

	for _, tc := range []struct {
		name string
		h    *fakeHistory
		want string
	}{
		{
			"transitions over cap",
			&fakeHistory{rows: make([]model.Transition, maxHistoryTransitions)},
			capBody("transitions", maxHistoryTransitions),
		},
		{
			"observations over cap",
			&fakeHistory{observations: make([]time.Time, maxHistoryObservations)},
			capBody("observations", maxHistoryObservations),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := historyServer(t, tc.h, nil)

			status, body, header := get(t, srv, "/api/v1/history?kind=monitor&resource=api&"+historyWindowQuery)
			if status != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422; body=%q", status, body)
			}
			if got := header.Get("Content-Type"); got != "application/json; charset=utf-8" {
				t.Errorf("Content-Type = %q", got)
			}
			if got := string(body); got != tc.want {
				t.Errorf("body = %q, want %q", got, tc.want)
			}
			// No partial figures: none of the complete-document keys may appear.
			for _, key := range []string{
				`"availability"`, `"covered_seconds"`, `"coverage"`,
				`"observations":`, `"config_generation"`, `"intervals"`,
				`"downsampled"`, `"interval_bucket_seconds"`,
			} {
				if strings.Contains(string(body), key) {
					t.Errorf("422 body leaks partial figure %s: %s", key, body)
				}
			}
		})
	}
}

// TestHistoryDownsamplesViaBucketsEndToEnd drives the whole handler over a
// window with more than maxIntervals reconstructed segments and asserts the
// published chart is bucketed, contiguous and labelled as such: the segments are
// reduced, but no second of the window is dropped and no gap is invented.
func TestHistoryDownsamplesViaBucketsEndToEnd(t *testing.T) {
	// internal/history bounds Intervals to its own maxIntervals (2000); the API
	// re-exports the result, so the cap is pinned here as a wire-visible fact.
	const chartIntervalCap = 2000
	const n = chartIntervalCap + 1 // 2001 transitions -> 2002 segments
	prev := &model.Transition{ToState: model.StateDown, At: historyBase}
	rows := make([]model.Transition, n)
	for i := 0; i < n; i++ {
		st := model.StateUp
		if i%2 == 1 {
			st = model.StateDown
		}
		rows[i] = model.Transition{
			ID: int64(i + 2), ResourceKind: model.KindMonitor, ResourceID: "api",
			ToState: st, At: historyBase.Add(time.Duration(i+1) * time.Second),
		}
	}
	// The window is one second longer than the last row so the final segment has
	// positive duration; its length divides unevenly by maxIntervals, pinning the
	// largest-bucket-width report.
	to := historyBase.Add(time.Duration(n+1) * time.Second)
	query := "from=" + historyBase.Format(time.RFC3339) + "&to=" + to.Format(time.RFC3339)

	srv := historyServer(t, &fakeHistory{prev: prev, rows: rows}, nil)
	status, body, _ := get(t, srv, "/api/v1/history?kind=monitor&resource=api&"+query)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%q", status, body)
	}

	var doc struct {
		Downsampled           bool  `json:"downsampled"`
		IntervalBucketSeconds int64 `json:"interval_bucket_seconds"`
		Intervals             []struct {
			State string `json:"state"`
			From  string `json:"from"`
			To    string `json:"to"`
		}
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !doc.Downsampled {
		t.Error("downsampled = false, want true")
	}
	if doc.IntervalBucketSeconds <= 0 {
		t.Errorf("interval_bucket_seconds = %d, want > 0", doc.IntervalBucketSeconds)
	}
	if len(doc.Intervals) == 0 || len(doc.Intervals) > chartIntervalCap {
		t.Fatalf("intervals = %d, want in (0, %d]", len(doc.Intervals), chartIntervalCap)
	}
	if doc.Intervals[0].From != historyBase.Format(time.RFC3339) {
		t.Errorf("first interval From = %s, want window From %s", doc.Intervals[0].From, historyBase.Format(time.RFC3339))
	}
	if got := doc.Intervals[len(doc.Intervals)-1].To; got != to.Format(time.RFC3339) {
		t.Errorf("last interval To = %s, want window To %s", got, to.Format(time.RFC3339))
	}
	// Contiguity: every bucket begins where the previous one ended.
	for i := 1; i < len(doc.Intervals); i++ {
		if doc.Intervals[i].From != doc.Intervals[i-1].To {
			t.Fatalf("interval %d From = %s, want previous To %s (gap or overlap)",
				i, doc.Intervals[i].From, doc.Intervals[i-1].To)
		}
	}
}

// TestHistoryBoundsEveryReadAndEveryResponse covers §8.4 on both sides of the
// wire: the rows the handler asks the store for are capped, and the page it
// publishes is clamped to the documented maximum whatever the caller asks for.
func TestHistoryBoundsEveryReadAndEveryResponse(t *testing.T) {
	// 500 in-window results: more than the default page and more than the cap.
	results := make([]store.CheckResult, 500)
	for i := range results {
		results[i] = store.CheckResult{
			MonitorID: "api",
			At:        historyBase.Add(40*time.Second - time.Duration(i)*time.Second),
			Class:     model.ResultOK,
			OK:        true,
		}
	}

	for _, tc := range []struct {
		name  string
		query string
		want  int
	}{
		{"default page", "", defaultHistoryResults},
		{"explicit page", "&limit=200", 200},
		{"clamped page", "&limit=5000", maxHistoryResults},
		{"unusable page falls back", "&limit=nonsense", defaultHistoryResults},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &fakeHistory{results: results}
			srv := historyServer(t, h, nil)

			_, body, _ := get(t, srv, "/api/v1/history?kind=monitor&resource=api&include=results&"+historyWindowQuery+tc.query)
			var doc struct {
				Results []json.RawMessage `json:"results"`
			}
			if err := json.Unmarshal(body, &doc); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(doc.Results) != tc.want {
				t.Errorf("results = %d, want %d", len(doc.Results), tc.want)
			}

			h.mu.Lock()
			defer h.mu.Unlock()
			if h.transitionLimit != maxHistoryTransitions {
				t.Errorf("TransitionsBetween limit = %d, want %d", h.transitionLimit, maxHistoryTransitions)
			}
			if h.observationLimit != maxHistoryObservations {
				t.Errorf("ObservationsBetween limit = %d, want %d", h.observationLimit, maxHistoryObservations)
			}
			if h.resultsLimit > maxHistoryResults {
				t.Errorf("ResultsBetween limit = %d, want at most %d", h.resultsLimit, maxHistoryResults)
			}
		})
	}
}

// TestHistoryPermissions covers D25 and §11.3: the route declares its whole
// permission set, a denial happens before the handler runs, and a caller
// holding only some of it is denied rather than served a partial document.
func TestHistoryPermissions(t *testing.T) {
	const query = "/api/v1/history?kind=monitor&resource=api&" + historyWindowQuery

	t.Run("declared set", func(t *testing.T) {
		auth := &recordingAuthz{}
		srv := historyServer(t, &fakeHistory{}, auth)

		status, body, _ := get(t, srv, query)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%q", status, body)
		}
		want := []authz.Permission{authz.PermMonitorRead, authz.PermMonitorHistoryRead, authz.PermGroupRead}
		if got := auth.asked(); !equalPerms(got, want) {
			t.Errorf("permissions checked = %v, want %v", got, want)
		}
	})

	t.Run("deny by default", func(t *testing.T) {
		h := &fakeHistory{}
		srv := historyServer(t, h, authz.DenyAll{})

		status, body, _ := get(t, srv, query)
		if status != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body=%q", status, body)
		}
		if got, want := string(body), "forbidden\n"; got != want {
			t.Errorf("body = %q, want %q", got, want)
		}
		if transitions, lastBefore := h.calls(); transitions != 0 || lastBefore != 0 {
			t.Errorf("reader was called (%d, %d) for a denied request", transitions, lastBefore)
		}
	})

	t.Run("partial grants are denied", func(t *testing.T) {
		for _, perm := range []authz.Permission{authz.PermMonitorRead, authz.PermMonitorHistoryRead, authz.PermGroupRead} {
			h := &fakeHistory{}
			srv := historyServer(t, h, allowOnly{perm: perm})

			status, body, _ := get(t, srv, query)
			if status != http.StatusForbidden {
				t.Errorf("status = %d with only %q, want 403; body=%q", status, perm, body)
			}
			if transitions, lastBefore := h.calls(); transitions != 0 || lastBefore != 0 {
				t.Errorf("reader was called (%d, %d) with only %q granted", transitions, lastBefore, perm)
			}
		}
	})
}

// TestHistoryUnavailableWithoutAReader covers the documented optional Deps: a
// server built without history reads answers 503 rather than 200 with an empty
// document, which would be a lie about a resource's availability.
func TestHistoryUnavailableWithoutAReader(t *testing.T) {
	srv := New(Deps{
		Provider:   &fakeProvider{},
		Authorizer: allowAll{}, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{},
		Log: discardLogger(),
	})

	status, body, _ := get(t, srv, "/api/v1/history?kind=monitor&resource=api&"+historyWindowQuery)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%q", status, body)
	}
	if got, want := string(body), "history unavailable\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// TestHistoryReaderFailureIsGeneric covers §10.1/§13: a store fault is answered
// uniformly and discloses nothing about the read that failed.
func TestHistoryReaderFailureIsGeneric(t *testing.T) {
	srv := historyServer(t, &fakeHistory{err: context.DeadlineExceeded}, nil)

	status, body, _ := get(t, srv, "/api/v1/history?kind=monitor&resource=api&"+historyWindowQuery)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body=%q", status, body)
	}
	if got, want := string(body), "history unavailable\n"; got != want {
		t.Errorf("body = %q, want %q (no internal detail may reach the wire)", got, want)
	}
}

func equalPerms(a, b []authz.Permission) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
