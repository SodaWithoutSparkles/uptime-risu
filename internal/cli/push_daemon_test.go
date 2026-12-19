package cli

// Phase 5 §A: real-daemon end-to-end verification of push monitors.
//
// The test drives the *real* risud binary against a real SQLite database and
// the real HTTP surface: the ingest route, the snapshot route, the history
// route and the notification dispatcher. It reuses the process harness of
// phase7_reload_daemon_test.go (binary build, temp config + data dir, real
// listener, SIGHUP) rather than a second in-process fake, because the contract
// under test spans all of them: a heartbeat accepted by an anonymous caller
// must land in the store, move the monitor, reach the results history and (on a
// missed deadline) reach a webhook receiver.
//
// Two assertions can only be read from the live database, and they are read
// through a read-only connection exactly as phase7 does:
//
//   - transitions.cause: §10.2's snapshot reports state and result_class but
//     not the cause of a transition, and §5.4.4's deadline contract is
//     specifically "DOWN with cause deadline (never UNKNOWN/staleness)".
//   - results.metadata: most variants are verified against the row the ingest
//     path actually wrote, while the capture-all variant is read back through
//     the history route's include=results projection, which now carries it.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite" // the "sqlite" driver p7OpenReadOnly opens with
)

// Ingest credentials. Every push token is at least config.MinPushTokenLength
// characters (32), so the loader accepts them.
const (
	pushE2EAdminToken = "push-e2e-admin-token-0123456789ab"

	pushE2EBeatToken    = "push-e2e-beat-token-0123456789abcdef"
	pushE2EPlainToken   = "push-e2e-plain-token-0123456789abcde"
	pushE2EEmptyToken   = "push-e2e-empty-token-0123456789abcde"
	pushE2EWildToken    = "push-e2e-wild-token-0123456789abcdef"
	pushE2ETightToken   = "push-e2e-tight-token-0123456789abcde"
	pushE2EOffToken     = "push-e2e-off-token-0123456789abcdef"
	pushE2ERotatedToken = "push-e2e-tight-token-rotated-01234567"

	// pushE2EBeatImpostor differs from pushE2EBeatToken only in its final
	// character, so a wrong token of exactly the configured length is tested.
	pushE2EBeatImpostor = "push-e2e-beat-token-0123456789abcdeg"
)

// pushE2ESpec is the part of the configuration this test varies. Everything
// else is fixed so a change is unambiguous; only the tight monitor's token is
// rotated on reload.
type pushE2ESpec struct {
	Listen     string
	TargetURL  string
	HookURL    string
	TightToken string
}

// pushE2ERenderConfig renders a complete, valid risu.yaml. It carries every
// shape §A requires plus the extra push monitors the extract variants need:
//
//   - beat  : explicit token, extract: [msg], 1s cadence (burst pacing)
//   - plain : explicit token, no extract at all     (absent extract)
//   - empty : explicit token, extract: []           (empty extract)
//   - wild  : explicit token, extract: ["*"]        (capture-all)
//   - tight : 2s cadence, 3s deadline               (missed-heartbeat test)
//   - off   : disabled push monitor
//   - web   : an actively probed HTTP monitor (no-regression check)
func pushE2ERenderConfig(spec pushE2ESpec) string {
	return fmt.Sprintf(`risu:
  name: push-e2e
  listen: %s

defaults:
  interval: 1h
  timeout: 1s
  max_age: 2h

monitors:
  - id: beat
    type: push
    interval: 1s
    max_age: 2h
    push:
      token: %s
      extract: [msg]

  - id: plain
    type: push
    interval: 1h
    max_age: 2h
    push:
      token: %s

  - id: empty
    type: push
    interval: 1h
    max_age: 2h
    push:
      token: %s
      extract: []

  - id: wild
    type: push
    interval: 1h
    max_age: 2h
    push:
      token: %s
      extract: ["*"]

  - id: tight
    type: push
    interval: 2s
    max_age: 3s
    push:
      token: %s

  - id: off
    type: push
    enabled: false
    interval: 1h
    max_age: 2h
    push:
      token: %s

  - id: web
    type: http
    url: %s
    allow_private: true
    interval: 1s
    timeout: 1s
    max_age: 1h
    expect_status: [200]
    failure_threshold: 1
    recovery_threshold: 1

notifications:
  coalesce_window: 100ms
  rate_limit: 100
  destinations:
    - id: hook
      type: webhook
      url: %s
      allow_private: true

access:
  tokens:
    - name: admin
      role: admin
      token: %s
`, spec.Listen, pushE2EBeatToken, pushE2EPlainToken, pushE2EEmptyToken,
		pushE2EWildToken, spec.TightToken, pushE2EOffToken, spec.TargetURL,
		spec.HookURL, pushE2EAdminToken)
}

// pushE2EMonitorRow is the subset of a §10.2 monitor row this test asserts on.
type pushE2EMonitorRow struct {
	ID          string  `json:"id"`
	State       string  `json:"state"`
	ResultClass string  `json:"result_class"`
	LastCheckAt *string `json:"last_check_at"`
	NextCheckAt *string `json:"next_check_at"`
	LatencyMS   int64   `json:"latency_ms"`
	Enabled     bool    `json:"enabled"`
	Type        string  `json:"type"`
	IntervalMS  int64   `json:"interval_ms"`
	MaxAgeMS    int64   `json:"max_age_ms"`
}

type pushE2EStateDoc struct {
	Monitors []pushE2EMonitorRow `json:"monitors"`
}

// pushE2EStateCode returns the status code and, for a 200, the decoded
// snapshot. A transport or decode failure is a non-200 code so pollers retry.
func pushE2EStateCode(addr, token string) (int, pushE2EStateDoc) {
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/api/v1/state", nil)
	if err != nil {
		return 0, pushE2EStateDoc{}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := p7HTTPClient().Do(req)
	if err != nil {
		return 0, pushE2EStateDoc{}
	}
	defer resp.Body.Close()
	var doc pushE2EStateDoc
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
			return -1, pushE2EStateDoc{}
		}
	}
	return resp.StatusCode, doc
}

// pushE2EMustState fetches the snapshot and fails the test on anything but 200.
func pushE2EMustState(t *testing.T, addr string) pushE2EStateDoc {
	t.Helper()
	code, doc := pushE2EStateCode(addr, pushE2EAdminToken)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/state = %d, want 200", code)
	}
	return doc
}

// pushE2EMonitor finds one monitor row, failing the test when it is absent.
func pushE2EMonitor(t *testing.T, doc pushE2EStateDoc, id string) pushE2EMonitorRow {
	t.Helper()
	for _, m := range doc.Monitors {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("monitor %q missing from the snapshot: %+v", id, doc.Monitors)
	return pushE2EMonitorRow{}
}

// pushE2EMonitorState is pushE2EMonitor without the fatal, for poll conditions.
func pushE2EMonitorState(doc pushE2EStateDoc, id string) string {
	for _, m := range doc.Monitors {
		if m.ID == id {
			return m.State
		}
	}
	return ""
}

// pushE2EPollState waits until the daemon's snapshot reports want for id.
func pushE2EPollState(t *testing.T, d *p7Daemon, id, want string, timeout time.Duration) {
	t.Helper()
	d.poll(t, fmt.Sprintf("monitor %s to reach %s", id, want), timeout, func() bool {
		code, doc := pushE2EStateCode(d.addr, pushE2EAdminToken)
		return code == http.StatusOK && pushE2EMonitorState(doc, id) == want
	})
}

// pushE2ERequest performs one ingest/API request and returns the bounded
// response. The client bounds every request so a hung daemon fails the test
// instead of stalling it.
func pushE2ERequest(t *testing.T, addr, method, path string, headers map[string]string, body string) (int, string, http.Header) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://"+addr+path, reader)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, path, err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := p7HTTPClient().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp.StatusCode, string(raw), resp.Header
}

// pushE2EResultRow is the §12.1 include=results projection.
type pushE2EResultRow struct {
	At          string         `json:"at"`
	OK          bool           `json:"ok"`
	ResultClass string         `json:"result_class"`
	LatencyMS   int64          `json:"latency_ms"`
	Error       string         `json:"error"`
	Metadata    map[string]any `json:"metadata"`
}

type pushE2EHistoryDoc struct {
	Results *[]pushE2EResultRow `json:"results"`
}

// pushE2EResults fetches the recent-check projection through the real history
// route; it fails when the route refuses or omits the projection.
func pushE2EResults(t *testing.T, addr, id string) []pushE2EResultRow {
	t.Helper()
	target := "http://" + addr + "/api/v1/history?kind=monitor&resource=" +
		url.QueryEscape(id) + "&include=results"
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatalf("build history request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+pushE2EAdminToken)
	resp, err := p7HTTPClient().Do(req)
	if err != nil {
		t.Fatalf("GET history for %s: %v", id, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read history for %s: %v", id, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET history for %s = %d, want 200; body=%s", id, resp.StatusCode, raw)
	}
	var doc pushE2EHistoryDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode history for %s: %v; raw=%s", id, err, raw)
	}
	if doc.Results == nil {
		t.Fatalf("history for %s has no results projection: %s", id, raw)
	}
	return *doc.Results
}

type pushE2ETransition struct {
	From  string
	To    string
	Cause string
}

// pushE2ETransitions reads the durable transition log read-only: the cause of a
// transition is not part of §10.2's snapshot, and the deadline contract names
// the cause explicitly.
func pushE2ETransitions(t *testing.T, db *sql.DB, id string) []pushE2ETransition {
	t.Helper()
	rows, err := db.Query(
		`SELECT COALESCE(from_state, ''), to_state, cause
		   FROM transitions
		  WHERE resource_kind = 'monitor' AND resource_id = ?
		  ORDER BY id`, id)
	if err != nil {
		t.Fatalf("read transitions for %s: %v", id, err)
	}
	defer rows.Close()
	var out []pushE2ETransition
	for rows.Next() {
		var tr pushE2ETransition
		if err := rows.Scan(&tr.From, &tr.To, &tr.Cause); err != nil {
			t.Fatalf("scan transition for %s: %v", id, err)
		}
		out = append(out, tr)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate transitions for %s: %v", id, err)
	}
	return out
}

// pushE2EResultCount is the exact number of observation rows for a monitor.
func pushE2EResultCount(t *testing.T, db *sql.DB, id string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM results WHERE monitor_id = ?`, id).Scan(&n); err != nil {
		t.Fatalf("count results for %s: %v", id, err)
	}
	return n
}

// pushE2ELastMetadata returns the decoded metadata of the newest result row.
// present is false when the column is NULL, which is how "no extras recorded"
// is stored.
func pushE2ELastMetadata(t *testing.T, db *sql.DB, id string) (map[string]any, bool) {
	t.Helper()
	var meta sql.NullString
	if err := db.QueryRow(
		`SELECT metadata FROM results WHERE monitor_id = ? ORDER BY id DESC LIMIT 1`, id,
	).Scan(&meta); err != nil {
		t.Fatalf("read last result metadata for %s: %v", id, err)
	}
	if !meta.Valid || meta.String == "" {
		return nil, false
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(meta.String), &out); err != nil {
		t.Fatalf("decode metadata %q for %s: %v", meta.String, id, err)
	}
	return out, true
}

// pushE2EHook is the webhook receiver. It records every delivered body so the
// notification assertions run against what the dispatcher actually sent.
type pushE2EHook struct {
	mu     sync.Mutex
	bodies []string
}

func (h *pushE2EHook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	h.mu.Lock()
	h.bodies = append(h.bodies, string(body))
	h.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// pushE2EHookEvent is the subset of the canonical §9.3 payload this test needs.
type pushE2EHookEvent struct {
	Event         string `json:"event"`
	PreviousState string `json:"previous_state"`
	NewState      string `json:"new_state"`
	Resource      struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	} `json:"resource"`
}

func (h *pushE2EHook) events(t *testing.T) []pushE2EHookEvent {
	t.Helper()
	h.mu.Lock()
	bodies := append([]string(nil), h.bodies...)
	h.mu.Unlock()
	out := make([]pushE2EHookEvent, 0, len(bodies))
	for _, raw := range bodies {
		var e pushE2EHookEvent
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			t.Fatalf("decode webhook body %q: %v", raw, err)
		}
		out = append(out, e)
	}
	return out
}

// pushE2ECountEvents counts the events for one resource/event/state triple.
func pushE2ECountEvents(events []pushE2EHookEvent, resource, event, newState string) int {
	n := 0
	for _, e := range events {
		if e.Resource.ID == resource && e.Event == event && e.NewState == newState {
			n++
		}
	}
	return n
}

// TestPushDaemonEndToEnd is the independent, process-level §A verification.
// The subtests share one daemon run and are intentionally sequential: each
// leaves the runtime the next one needs, and the last two stop and restart the
// process to prove boot aging.
func TestPushDaemonEndToEnd(t *testing.T) {
	if ln, err := net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Skipf("this host cannot bind a loopback port: %v", err)
	} else {
		_ = ln.Close()
	}

	// The active HTTP monitor's target: healthy unless a subtest flips it.
	var targetStatus atomic.Int32
	targetStatus.Store(http.StatusOK)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(targetStatus.Load()))
	}))
	t.Cleanup(target.Close)

	hook := &pushE2EHook{}
	hookServer := httptest.NewServer(hook)
	t.Cleanup(hookServer.Close)

	bin := p7BuildDaemon(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "risu.yaml")
	dataDir := filepath.Join(dir, "state")
	listen := p7FreePort(t)

	spec := pushE2ESpec{
		Listen:     listen,
		TargetURL:  target.URL,
		HookURL:    hookServer.URL,
		TightToken: pushE2ETightToken,
	}
	writeConfig := func() {
		t.Helper()
		if err := os.WriteFile(cfgPath, []byte(pushE2ERenderConfig(spec)), 0o600); err != nil {
			t.Fatalf("write %s: %v", cfgPath, err)
		}
	}
	writeConfig()

	d := p7StartDaemon(t, bin, cfgPath, dataDir, listen)
	d.poll(t, "the daemon to serve /api/v1/state", 20*time.Second, func() bool {
		code, _ := pushE2EStateCode(d.addr, pushE2EAdminToken)
		return code == http.StatusOK
	})

	db := p7OpenReadOnly(t, filepath.Join(dataDir, DatabaseFile))

	// do is the one-shot request helper bound to the live daemon. It behaves
	// like the sender the push docs describe: on 429 it backs off for the
	// advertised Retry-After (one second) and retries, instead of bursting past
	// the monitor's admission cap. Refusals that are not 429 (401/400/404)
	// return unchanged, so the precedence assertions still see them.
	do := func(t *testing.T, method, path string, headers map[string]string, body string) (int, string, http.Header) {
		t.Helper()
		for attempt := 0; ; attempt++ {
			status, respBody, respHeader := pushE2ERequest(t, d.addr, method, path, headers, body)
			if status != http.StatusTooManyRequests || attempt >= 10 {
				return status, respBody, respHeader
			}
			time.Sleep(time.Second)
		}
	}
	bearer := func(token string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + token}
	}
	wantStatus := func(t *testing.T, got, want int, body, what string) {
		t.Helper()
		if got != want {
			t.Fatalf("%s = %d, want %d; body=%q", what, got, want, body)
		}
	}

	// --- 1. Token channels and precedence ----------------------------------
	t.Run("token channels and precedence", func(t *testing.T) {
		// The query parameter is the URL-safe channel.
		before := pushE2EResultCount(t, db, "beat")
		status, body, _ := do(t, http.MethodGet, "/api/v1/push/beat?auth="+pushE2EBeatToken, nil, "")
		wantStatus(t, status, http.StatusOK, body, "GET ?auth=")
		if body != "OK" {
			t.Errorf("ingest body = %q, want %q", body, "OK")
		}
		if got := pushE2EResultCount(t, db, "beat"); got != before+1 {
			t.Errorf("beat results = %d, want %d: an accepted heartbeat must be recorded", got, before+1)
		}
		pushE2EPollState(t, d, "beat", "UP", 10*time.Second)

		// The bearer header is the preferred channel.
		before = pushE2EResultCount(t, db, "beat")
		status, body, _ = do(t, http.MethodPost, "/api/v1/push/beat", bearer(pushE2EBeatToken), "")
		wantStatus(t, status, http.StatusOK, body, "POST Authorization: Bearer")
		if got := pushE2EResultCount(t, db, "beat"); got != before+1 {
			t.Errorf("beat results after bearer = %d, want %d", got, before+1)
		}

		// The POST body field is the third channel.
		before = pushE2EResultCount(t, db, "beat")
		status, body, _ = do(t, http.MethodPost, "/api/v1/push/beat", nil, `{"auth":"`+pushE2EBeatToken+`"}`)
		wantStatus(t, status, http.StatusOK, body, "POST body auth")
		if got := pushE2EResultCount(t, db, "beat"); got != before+1 {
			t.Errorf("beat results after body auth = %d, want %d", got, before+1)
		}

		// Bearer wins over a valid body+query pair: the recorded heartbeat is
		// the bearer's, so the call succeeds even though both alternatives name
		// a different monitor's token.
		before = pushE2EResultCount(t, db, "beat")
		status, body, _ = do(t, http.MethodPost, "/api/v1/push/beat?auth="+pushE2EPlainToken,
			bearer(pushE2EBeatToken), `{"auth":"`+pushE2EPlainToken+`","state":"up"}`)
		wantStatus(t, status, http.StatusOK, body, "bearer over body+query")
		if got := pushE2EResultCount(t, db, "beat"); got != before+1 {
			t.Errorf("beat results after bearer precedence = %d, want %d", got, before+1)
		}

		// A present but wrong bearer does not fall back to the valid body+query
		// credential: that would let a caller smuggle a second token past the
		// header it declared.
		before = pushE2EResultCount(t, db, "beat")
		status, body, _ = do(t, http.MethodPost, "/api/v1/push/beat?auth="+pushE2EBeatToken,
			bearer(pushE2EPlainToken), `{"auth":"`+pushE2EBeatToken+`"}`)
		wantStatus(t, status, http.StatusUnauthorized, body, "wrong bearer with valid body+query")
		if got := pushE2EResultCount(t, db, "beat"); got != before {
			t.Errorf("beat results after a refused bearer = %d, want %d: nothing may be recorded", got, before)
		}

		// Body wins over the query parameter.
		before = pushE2EResultCount(t, db, "beat")
		status, body, _ = do(t, http.MethodPost, "/api/v1/push/beat?auth="+pushE2EPlainToken,
			nil, `{"auth":"`+pushE2EBeatToken+`"}`)
		wantStatus(t, status, http.StatusOK, body, "body over query")
		if got := pushE2EResultCount(t, db, "beat"); got != before+1 {
			t.Errorf("beat results after body precedence = %d, want %d", got, before+1)
		}

		// A present but wrong body token does not fall back to the valid query.
		before = pushE2EResultCount(t, db, "beat")
		status, body, _ = do(t, http.MethodPost, "/api/v1/push/beat?auth="+pushE2EBeatToken,
			nil, `{"auth":"`+pushE2EPlainToken+`"}`)
		wantStatus(t, status, http.StatusUnauthorized, body, "wrong body with valid query")
		if got := pushE2EResultCount(t, db, "beat"); got != before {
			t.Errorf("beat results after a refused body token = %d, want %d", got, before)
		}

		// Missing and same-length-wrong tokens are refused.
		for _, tc := range []struct{ name, path string }{
			{"missing token", "/api/v1/push/beat"},
			{"wrong token", "/api/v1/push/beat?auth=" + pushE2EPlainToken},
			{"wrong token of the configured length", "/api/v1/push/beat?auth=" + pushE2EBeatImpostor},
		} {
			before = pushE2EResultCount(t, db, "beat")
			status, body, _ = do(t, http.MethodGet, tc.path, nil, "")
			wantStatus(t, status, http.StatusUnauthorized, body, tc.name)
			if got := pushE2EResultCount(t, db, "beat"); got != before {
				t.Errorf("beat results after %s = %d, want %d", tc.name, got, before)
			}
		}
	})

	// --- 2. State channels and precedence -----------------------------------
	// Every transition is observed through /api/v1/state, not just the 200, so a
	// channel that is accepted but ignored fails the test.
	t.Run("state channels and precedence", func(t *testing.T) {
		// Query channel.
		status, body, _ := do(t, http.MethodGet, "/api/v1/push/beat?auth="+pushE2EBeatToken+"&state=down", nil, "")
		wantStatus(t, status, http.StatusOK, body, "query state=down")
		pushE2EPollState(t, d, "beat", "DOWN", 10*time.Second)

		// Default is up: no state source at all.
		status, body, _ = do(t, http.MethodGet, "/api/v1/push/beat?auth="+pushE2EBeatToken, nil, "")
		wantStatus(t, status, http.StatusOK, body, "default state")
		pushE2EPollState(t, d, "beat", "UP", 10*time.Second)

		// Header channel, case-insensitively.
		status, body, _ = do(t, http.MethodGet, "/api/v1/push/beat?auth="+pushE2EBeatToken,
			map[string]string{"X-Risu-State": "DOWN"}, "")
		wantStatus(t, status, http.StatusOK, body, "X-Risu-State: DOWN")
		pushE2EPollState(t, d, "beat", "DOWN", 10*time.Second)

		// Body channel: body wins over the header and the query.
		status, body, _ = do(t, http.MethodPost, "/api/v1/push/beat?auth="+pushE2EBeatToken+"&state=down",
			map[string]string{"X-Risu-State": "down"}, `{"state":"up"}`)
		wantStatus(t, status, http.StatusOK, body, "body state=up over header/query down")
		pushE2EPollState(t, d, "beat", "UP", 10*time.Second)

		// Body channel alone, down.
		status, body, _ = do(t, http.MethodPost, "/api/v1/push/beat?auth="+pushE2EBeatToken,
			nil, `{"state":"down"}`)
		wantStatus(t, status, http.StatusOK, body, "body state=down")
		pushE2EPollState(t, d, "beat", "DOWN", 10*time.Second)

		// Body wins over the query in the other direction too.
		status, body, _ = do(t, http.MethodPost, "/api/v1/push/beat?auth="+pushE2EBeatToken+"&state=up",
			nil, `{"state":"down"}`)
		wantStatus(t, status, http.StatusOK, body, "body state=down over query up")
		pushE2EPollState(t, d, "beat", "DOWN", 10*time.Second)

		// Header wins over the query.
		status, body, _ = do(t, http.MethodGet, "/api/v1/push/beat?auth="+pushE2EBeatToken+"&state=up",
			map[string]string{"X-Risu-State": "down"}, "")
		wantStatus(t, status, http.StatusOK, body, "header down over query up")
		pushE2EPollState(t, d, "beat", "DOWN", 10*time.Second)

		// Leave the monitor UP for the extract subtest.
		status, body, _ = do(t, http.MethodGet, "/api/v1/push/beat?auth="+pushE2EBeatToken, nil, "")
		wantStatus(t, status, http.StatusOK, body, "final up heartbeat")
		pushE2EPollState(t, d, "beat", "UP", 10*time.Second)
	})

	// --- 3. extract semantics ----------------------------------------------
	// The same extras are sent to four monitors whose push.extract differs. The
	// capture-all variant is verified through the history route's projection;
	// the other three are verified against the row the ingest path wrote. Every
	// heartbeat is also proven visible through the history API.
	t.Run("extract", func(t *testing.T) {
		const extras = `{"msg":"ok","extra":"body"}`
		cases := []struct {
			name       string
			id         string
			token      string
			want       map[string]any
			wantNil    bool
			viaHistory bool
		}{
			{name: "named key", id: "beat", token: pushE2EBeatToken, want: map[string]any{"msg": "ok"}},
			{name: "absent list", id: "plain", token: pushE2EPlainToken, wantNil: true},
			{name: "empty list", id: "empty", token: pushE2EEmptyToken, wantNil: true},
			{name: "wildcard", id: "wild", token: pushE2EWildToken, viaHistory: true, want: map[string]any{
				"extra": "body", // body wins over the query's "query"
				"msg":   "ok",
				"q":     "1",
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := pushE2EResultCount(t, db, tc.id)
				status, body, _ := do(t, http.MethodPost,
					"/api/v1/push/"+tc.id+"?auth="+tc.token+"&extra=query&q=1", nil, extras)
				wantStatus(t, status, http.StatusOK, body, tc.name+" heartbeat")
				if got := pushE2EResultCount(t, db, tc.id); got != before+1 {
					t.Fatalf("%s results = %d, want %d", tc.id, got, before+1)
				}

				// The heartbeat is an ordinary observation visible through the
				// history route. The projection is oldest first, like intervals
				// (history_test.go), so the newest row is the last one.
				results := pushE2EResults(t, d.addr, tc.id)
				if len(results) == 0 {
					t.Fatalf("%s has no results through the history route", tc.id)
				}
				newest := results[len(results)-1]

				var got map[string]any
				var present bool
				if tc.viaHistory {
					// The extras survive the projection end to end, as an
					// object rather than a re-encoded string.
					got, present = newest.Metadata, newest.Metadata != nil
				} else {
					got, present = pushE2ELastMetadata(t, db, tc.id)
				}
				if tc.wantNil {
					if present {
						t.Errorf("%s recorded metadata %#v, want none", tc.id, got)
					}
				} else {
					if !present {
						t.Fatalf("%s recorded no metadata, want %#v", tc.id, tc.want)
					}
					if !reflect.DeepEqual(got, tc.want) {
						t.Errorf("%s metadata = %#v, want %#v", tc.id, got, tc.want)
					}
					for _, forbidden := range []string{"auth", "state"} {
						if _, ok := got[forbidden]; ok {
							t.Errorf("%s recorded the transport field %q: %#v", tc.id, forbidden, got)
						}
					}
				}

				if !newest.OK || newest.ResultClass != "ok" {
					t.Errorf("%s newest history result = ok=%v class=%q, want ok=true class=ok",
						tc.id, newest.OK, newest.ResultClass)
				}
				if newest.LatencyMS != 0 {
					t.Errorf("%s newest history result latency = %dms, want 0 for a push report", tc.id, newest.LatencyMS)
				}
			})
		}
	})

	// --- 4. Errors ---------------------------------------------------------
	t.Run("errors", func(t *testing.T) {
		beforeResults := pushE2EResultCount(t, db, "beat")
		beforeTransitions := len(pushE2ETransitions(t, db, "beat"))

		for _, tc := range []struct{ name, path string }{
			{"unknown id", "/api/v1/push/nope?auth=" + pushE2EBeatToken},
			{"disabled monitor", "/api/v1/push/off?auth=" + pushE2EOffToken},
			{"non-push monitor", "/api/v1/push/web?auth=" + pushE2EBeatToken},
		} {
			status, body, _ := do(t, http.MethodGet, tc.path, nil, "")
			wantStatus(t, status, http.StatusNotFound, body, tc.name)
		}

		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			status, body, header := do(t, method, "/api/v1/push/beat?auth="+pushE2EBeatToken, nil, "")
			wantStatus(t, status, http.StatusMethodNotAllowed, body, method)
			if allow := header.Get("Allow"); !strings.Contains(allow, http.MethodGet) || !strings.Contains(allow, http.MethodPost) {
				t.Errorf("%s Allow = %q, want GET and POST", method, allow)
			}
		}

		for _, tc := range []struct {
			name   string
			path   string
			header map[string]string
			body   string
		}{
			{name: "invalid JSON", path: "/api/v1/push/beat?auth=" + pushE2EBeatToken, body: `{"msg":`},
			{name: "array is not an object", path: "/api/v1/push/beat?auth=" + pushE2EBeatToken, body: `[1,2]`},
			{name: "null is not an object", path: "/api/v1/push/beat?auth=" + pushE2EBeatToken, body: `null`},
			{name: "query state is present but invalid", path: "/api/v1/push/beat?auth=" + pushE2EBeatToken + "&state=bogus"},
			{name: "header state is present but invalid", path: "/api/v1/push/beat?auth=" + pushE2EBeatToken,
				header: map[string]string{"X-Risu-State": "bogus"}},
			{name: "body state is present but invalid", path: "/api/v1/push/beat?auth=" + pushE2EBeatToken,
				body: `{"state":"sideways"}`},
			{name: "body over 8 KiB", path: "/api/v1/push/beat?auth=" + pushE2EBeatToken,
				body: `{"msg":"` + strings.Repeat("x", 9<<10) + `"}`},
		} {
			status, body, _ := do(t, http.MethodPost, tc.path, tc.header, tc.body)
			wantStatus(t, status, http.StatusBadRequest, body, tc.name)
		}

		if got := pushE2EResultCount(t, db, "beat"); got != beforeResults {
			t.Errorf("beat results after refused requests = %d, want %d: none may be recorded", got, beforeResults)
		}
		if got := len(pushE2ETransitions(t, db, "beat")); got != beforeTransitions {
			t.Errorf("beat transitions after refused requests = %d, want %d", got, beforeTransitions)
		}
		pushE2EPollState(t, d, "beat", "UP", 5*time.Second)
	})

	// --- 5. A reported failure is assertion_failed --------------------------
	t.Run("down heartbeat", func(t *testing.T) {
		status, body, _ := do(t, http.MethodPost, "/api/v1/push/beat?auth="+pushE2EBeatToken,
			nil, `{"state":"down","msg":"disk full"}`)
		wantStatus(t, status, http.StatusOK, body, "state=down heartbeat")
		pushE2EPollState(t, d, "beat", "DOWN", 10*time.Second)

		row := pushE2EMonitor(t, pushE2EMustState(t, d.addr), "beat")
		if row.ResultClass != "assertion_failed" {
			t.Errorf("monitor result_class = %q, want assertion_failed", row.ResultClass)
		}

		results := pushE2EResults(t, d.addr, "beat")
		if len(results) == 0 {
			t.Fatal("beat has no results through the history route")
		}
		// include=results is oldest first, so the report just accepted is last.
		if newest := results[len(results)-1]; newest.OK || newest.ResultClass != "assertion_failed" {
			t.Errorf("newest history result = ok=%v class=%q, want ok=false class=assertion_failed",
				newest.OK, newest.ResultClass)
		}

		// The report's diagnostic is its extracted metadata, not a synthetic
		// error string.
		if meta, present := pushE2ELastMetadata(t, db, "beat"); !present ||
			!reflect.DeepEqual(meta, map[string]any{"msg": "disk full"}) {
			t.Errorf("down heartbeat metadata = %#v (present=%v), want the extracted msg", meta, present)
		}

		// Recover through the ordinary apply path.
		status, body, _ = do(t, http.MethodGet, "/api/v1/push/beat?auth="+pushE2EBeatToken, nil, "")
		wantStatus(t, status, http.StatusOK, body, "recovery heartbeat")
		pushE2EPollState(t, d, "beat", "UP", 10*time.Second)
	})

	// --- 8. No regression: the HTTP monitor still checks and transitions ----
	// Run before the deadline test so the tight monitor is not ageing during it.
	t.Run("http monitor keeps checking", func(t *testing.T) {
		pushE2EPollState(t, d, "web", "UP", 15*time.Second)
		row := pushE2EMonitor(t, pushE2EMustState(t, d.addr), "web")
		if row.LastCheckAt == nil {
			t.Error("web last_check_at is null, want a completed check")
		}
		if row.NextCheckAt == nil {
			t.Error("web next_check_at is null, want the monitor to be scheduled")
		}

		targetStatus.Store(http.StatusInternalServerError)
		pushE2EPollState(t, d, "web", "DOWN", 15*time.Second)
		targetStatus.Store(http.StatusOK)
		pushE2EPollState(t, d, "web", "UP", 15*time.Second)

		trs := pushE2ETransitions(t, db, "web")
		if len(trs) < 2 {
			t.Fatalf("web transitions = %+v, want at least a DOWN and a recovery", trs)
		}
		last := trs[len(trs)-1]
		if last.From != "DOWN" || last.To != "UP" || last.Cause != "check" {
			t.Errorf("web recovery transition = %+v, want DOWN→UP/check", last)
		}
		prev := trs[len(trs)-2]
		if prev.To != "DOWN" || prev.Cause != "check" {
			t.Errorf("web failure transition = %+v, want →DOWN/check", prev)
		}
	})

	// --- 6. Missed deadline: DOWN/deadline, once, with a notification ------
	t.Run("deadline", func(t *testing.T) {
		// A push monitor with no report is UNKNOWN, never DOWN: silence is only
		// definite failure once a heartbeat established the cadence.
		row := pushE2EMonitor(t, pushE2EMustState(t, d.addr), "tight")
		if row.State != "UNKNOWN" {
			t.Fatalf("tight state before any heartbeat = %q, want UNKNOWN", row.State)
		}
		if row.Type != "push" || row.IntervalMS != 2000 || row.MaxAgeMS != 3000 {
			t.Errorf("tight payload = type %q interval_ms %d max_age_ms %d, want push/2000/3000",
				row.Type, row.IntervalMS, row.MaxAgeMS)
		}
		if row.NextCheckAt != nil {
			t.Errorf("tight next_check_at = %v, want null: a push monitor is never scheduled", *row.NextCheckAt)
		}
		if row.LastCheckAt != nil {
			t.Errorf("tight last_check_at = %v, want null before any report", *row.LastCheckAt)
		}

		status, body, _ := do(t, http.MethodGet, "/api/v1/push/tight?auth="+pushE2ETightToken, nil, "")
		wantStatus(t, status, http.StatusOK, body, "tight heartbeat")
		pushE2EPollState(t, d, "tight", "UP", 10*time.Second)
		if n := len(pushE2ETransitions(t, db, "tight")); n != 1 {
			t.Fatalf("tight transitions after the heartbeat = %d, want 1", n)
		}

		// No further report: max_age is a deadline. Give the 1s sweep room.
		pushE2EPollState(t, d, "tight", "DOWN", 10*time.Second)
		trs := pushE2ETransitions(t, db, "tight")
		if len(trs) != 2 {
			t.Fatalf("tight transitions after the deadline = %+v, want exactly 2", trs)
		}
		if last := trs[1]; last.From != "UP" || last.To != "DOWN" || last.Cause != "deadline" {
			t.Errorf("deadline transition = %+v, want UP→DOWN/deadline (not staleness/UNKNOWN)", last)
		}

		// The transition reached the webhook receiver.
		d.poll(t, "the deadline notification for tight", 15*time.Second, func() bool {
			return pushE2ECountEvents(hook.events(t), "tight", "opened", "DOWN") >= 1
		})

		// Expiry fires once: observed is cleared, so further sweeps write
		// nothing. Two sweep cadences (2.5s) have passed with no repeat.
		time.Sleep(2500 * time.Millisecond)
		if got := pushE2EMonitorState(pushE2EMustState(t, d.addr), "tight"); got != "DOWN" {
			t.Errorf("tight state after further sweeps = %q, want DOWN", got)
		}
		if n := len(pushE2ETransitions(t, db, "tight")); n != 2 {
			t.Errorf("tight transitions after further sweeps = %d, want 2: the deadline fires once", n)
		}
		if n := pushE2ECountEvents(hook.events(t), "tight", "opened", "DOWN"); n != 1 {
			t.Errorf("tight opened DOWN notifications = %d, want 1: no repeated transition", n)
		}

		// A later heartbeat recovers through the ordinary apply path.
		status, body, _ = do(t, http.MethodGet, "/api/v1/push/tight?auth="+pushE2ETightToken, nil, "")
		wantStatus(t, status, http.StatusOK, body, "post-deadline heartbeat")
		pushE2EPollState(t, d, "tight", "UP", 10*time.Second)
		trs = pushE2ETransitions(t, db, "tight")
		if len(trs) != 3 {
			t.Fatalf("tight transitions after recovery = %+v, want 3", trs)
		}
		if last := trs[2]; last.From != "DOWN" || last.To != "UP" || last.Cause != "check" {
			t.Errorf("recovery transition = %+v, want DOWN→UP/check", last)
		}
	})

	// --- 7. Token rotation on SIGHUP ---------------------------------------
	t.Run("reload", func(t *testing.T) {
		spec.TightToken = pushE2ERotatedToken
		writeConfig()
		d.hup(t)

		d.poll(t, "the rotated-out tight token to be refused", 20*time.Second, func() bool {
			status, _, _ := do(t, http.MethodGet, "/api/v1/push/tight?auth="+pushE2ETightToken, nil, "")
			return status == http.StatusUnauthorized
		})

		// Once the reload has applied, the old token must not record anything.
		before := pushE2EResultCount(t, db, "tight")
		status, body, _ := do(t, http.MethodGet, "/api/v1/push/tight?auth="+pushE2ETightToken, nil, "")
		wantStatus(t, status, http.StatusUnauthorized, body, "old tight token after reload")
		if got := pushE2EResultCount(t, db, "tight"); got != before {
			t.Errorf("tight results after the stale token = %d, want %d", got, before)
		}

		// The rotated token is accepted and recorded.
		status, body, _ = do(t, http.MethodGet, "/api/v1/push/tight?auth="+pushE2ERotatedToken, nil, "")
		wantStatus(t, status, http.StatusOK, body, "new tight token after reload")
		if got := pushE2EResultCount(t, db, "tight"); got != before+1 {
			t.Errorf("tight results after the new token = %d, want %d", got, before+1)
		}
		pushE2EPollState(t, d, "tight", "UP", 10*time.Second)

		// Rotation is per monitor: another monitor's credential is untouched.
		status, body, _ = do(t, http.MethodGet, "/api/v1/push/beat?auth="+pushE2EBeatToken, nil, "")
		wantStatus(t, status, http.StatusOK, body, "beat token after tight rotation")
	})

	// --- 7b. Boot aging -----------------------------------------------------
	// Stop the daemon while the tight monitor is freshly UP, wait past its
	// deadline, and restart. Boot aging must write DOWN/deadline before the
	// first snapshot is served, not leave it UNKNOWN or wait for a sweep.
	t.Run("boot aging", func(t *testing.T) {
		// One last heartbeat immediately before shutdown, so the observation is
		// unambiguously fresh at exit and old at restart.
		status, body, _ := do(t, http.MethodGet, "/api/v1/push/tight?auth="+pushE2ERotatedToken, nil, "")
		wantStatus(t, status, http.StatusOK, body, "heartbeat before shutdown")
		if n := len(pushE2ETransitions(t, db, "tight")); n != 3 {
			t.Fatalf("tight transitions before shutdown = %d, want 3", n)
		}

		d.stop(t)
		if n := len(pushE2ETransitions(t, db, "tight")); n != 3 {
			t.Fatalf("tight transitions at shutdown = %d, want 3: the deadline had not passed yet", n)
		}

		// The process is gone, so nothing can be polled: waiting past the 3s
		// deadline is the one step a poll cannot express.
		time.Sleep(4 * time.Second)

		d2 := p7StartDaemon(t, bin, cfgPath, dataDir, listen)
		d2.poll(t, "the restarted daemon to serve /api/v1/state", 10*time.Second, func() bool {
			code, _ := pushE2EStateCode(d2.addr, pushE2EAdminToken)
			return code == http.StatusOK
		})

		// First snapshot after boot.
		row := pushE2EMonitor(t, pushE2EMustState(t, d2.addr), "tight")
		if row.State != "DOWN" {
			t.Fatalf("tight state in the first snapshot after restart = %q, want DOWN (deadline), not UNKNOWN", row.State)
		}
		trs := pushE2ETransitions(t, db, "tight")
		if len(trs) != 4 {
			t.Fatalf("tight transitions after restart = %+v, want 4 (boot aging wrote one)", trs)
		}
		if last := trs[3]; last.From != "UP" || last.To != "DOWN" || last.Cause != "deadline" {
			t.Errorf("boot transition = %+v, want UP→DOWN/deadline", last)
		}

		d2.stop(t)
	})
}
