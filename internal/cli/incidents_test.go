package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// incidentListFixture is a GET /api/v1/incidents document with one open,
// unacknowledged incident and one resolved, acknowledged incident, so a test
// can tell both states and every timestamp apart.
const incidentListFixture = `{
  "incidents": [
    {"id": 7, "resource": {"id": "api", "kind": "monitor"},
     "opened_at": "2026-10-19T10:00:00Z", "resolved_at": null, "acknowledged_at": null,
     "result_class": "unreachable", "class": "target_unreachable",
     "cause": "connection refused", "duration_seconds": 3660, "open": true},
    {"id": 3, "resource": {"id": "db-cluster", "kind": "group"},
     "opened_at": "2026-10-18T08:00:00Z", "resolved_at": "2026-10-18T09:00:00Z",
     "acknowledged_at": "2026-10-18T08:10:00Z",
     "result_class": "", "class": "target_unreachable",
     "cause": "", "duration_seconds": 3600, "open": false}
  ]
}`

// incidentDetailFixture is a GET /api/v1/incidents/{id} document carrying every
// field the detail renderer prints.
const incidentDetailFixture = `{
  "id": 7, "resource": {"id": "api", "kind": "monitor"},
  "opened_at": "2026-10-19T10:00:00Z",
  "resolved_at": "2026-10-19T11:00:00Z",
  "acknowledged_at": "2026-10-19T10:05:00Z",
  "result_class": "unreachable", "class": "target_unreachable",
  "cause": "connection refused", "duration_seconds": 3600, "open": false
}`

// silenceListFixture is a GET /api/v1/alerts/silences document.
const silenceListFixture = `{
  "silences": [
    {"id": 2, "resource": {"id": "api", "kind": "monitor"},
     "created_at": "2026-10-19T09:00:00Z", "until": "2026-10-19T13:00:00Z",
     "reason": "maintenance", "active": true}
  ]
}`

// createdSilenceFixture is the document a silence POST returns.
const createdSilenceFixture = `{
  "id": 9, "resource": {"id": "api", "kind": "monitor"},
  "created_at": "2026-10-19T12:00:00Z", "until": "2026-10-19T13:00:00Z",
  "reason": "maintenance", "active": true
}`

// recordedRequest is the last request the fake daemon saw.
type recordedRequest struct {
	method string
	path   string
	query  string
	body   string
}

// incidentDaemon serves the incident and silence routes. A non-zero status
// replaces every response with that HTTP status, which pins the exit mapping.
type incidentDaemon struct {
	incidentsDoc string
	incidentDoc  string
	silencesDoc  string
	silenceDoc   string
	status       int
	last         recordedRequest
}

func (d *incidentDaemon) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		d.last = recordedRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(body)}
		if d.status != 0 {
			http.Error(w, "denied", d.status)
			return
		}
		switch {
		case r.URL.Path == "/api/v1/incidents" && r.Method == http.MethodGet:
			writeDoc(w, d.incidentsDoc)
		case strings.HasPrefix(r.URL.Path, "/api/v1/incidents/"):
			writeDoc(w, d.incidentDoc)
		case r.URL.Path == "/api/v1/alerts/silences" && r.Method == http.MethodGet:
			writeDoc(w, d.silencesDoc)
		case r.URL.Path == "/api/v1/alerts/silence" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			writeDoc(w, d.silenceDoc)
		case strings.HasPrefix(r.URL.Path, "/api/v1/alerts/silences/") && r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeDoc(w http.ResponseWriter, doc string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = io.WriteString(w, doc)
}

// ---------------------------------------------------------------------------
// incidents
// ---------------------------------------------------------------------------

// TestRisuIncidentsListText pins the fixed row: ID, state, resource, opened,
// duration, ack, class and result class.
func TestRisuIncidentsListText(t *testing.T) {
	d := &incidentDaemon{incidentsDoc: incidentListFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"incidents", "--url", srv.URL}), ExitOK, h)

	out := h.stdoutText()
	for _, want := range []string{"ID", "STATE", "RESOURCE", "OPENED", "DURATION", "ACK",
		"CLASS", "RESULT_CLASS"} {
		if !strings.Contains(out, want) {
			t.Errorf("header missing %q:\n%s", want, out)
		}
	}
	for _, want := range []string{
		"7", "OPEN", "api", "2026-10-19T10:00:00Z", "1h1m", "target_unreachable", "unreachable",
		"3", "RESOLVED", "db-cluster", "2026-10-18T08:10:00Z",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("list missing %q:\n%s", want, out)
		}
	}
	if d.last.method != http.MethodGet || d.last.path != "/api/v1/incidents" {
		t.Errorf("request = %s %s, want GET /api/v1/incidents", d.last.method, d.last.path)
	}
}

// longIncidentListFixture is an incident list whose resource id and class are
// wider than their table cells (Phase 3 action plan 3g).
const longIncidentListFixture = `{
  "incidents": [
    {"id": 7, "resource": {"id": "monitor-with-a-very-long-identifier", "kind": "monitor"},
     "opened_at": "2026-10-19T10:00:00Z", "resolved_at": null, "acknowledged_at": null,
     "result_class": "unreachable", "class": "target_unreachable_because_of_a_very_long_reason",
     "cause": "connection refused", "duration_seconds": 3660, "open": true}
  ]
}`

// TestRisuIncidentsLongValuesKeepColumnsAligned: a long resource id and class
// are ellipsized in place, so STATE, OPENED and RESULT_CLASS still begin at the
// header's offsets instead of sliding right (3g).
func TestRisuIncidentsLongValuesKeepColumnsAligned(t *testing.T) {
	const (
		longResource = "monitor-with-a-very-long-identifier"
		longClass    = "target_unreachable_because_of_a_very_long_reason"
	)
	d := &incidentDaemon{incidentsDoc: longIncidentListFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"incidents", "--url", srv.URL}), ExitOK, h)

	var header, row string
	for _, line := range h.lines() {
		if strings.Contains(line, "RESOURCE") && strings.Contains(line, "RESULT_CLASS") {
			header = line
		}
		if strings.Contains(line, "OPEN") && strings.Contains(line, "monitor-with-a-") {
			row = line
		}
	}
	if header == "" {
		t.Fatalf("no incidents table header:\n%s", h.stdoutText())
	}
	if row == "" {
		t.Fatalf("no incident row for the long values:\n%s", h.stdoutText())
	}

	starts := columnStartsInRunes(t, header, "ID", "STATE", "RESOURCE", "OPENED", "DURATION", "ACK", "CLASS", "RESULT_CLASS")
	cells := cellsAt(row, starts)
	if cells[1] != "OPEN" {
		t.Errorf("STATE cell = %q, want %q: the long id shifted the row\nheader=%q\nrow=%q",
			cells[1], "OPEN", header, row)
	}
	if cells[3] != "2026-10-19T10:00:00Z" {
		t.Errorf("OPENED cell = %q, want the timestamp at the header's OPENED column\nrow=%q",
			cells[3], row)
	}
	if cells[7] != "unreachable" {
		t.Errorf("RESULT_CLASS cell = %q, want %q at the header's column\nrow=%q",
			cells[7], "unreachable", row)
	}
	if !hasEllipsis(cells[2]) {
		t.Errorf("RESOURCE cell = %q, want it ellipsized instead of overflowing its column", cells[2])
	}
	if !hasEllipsis(cells[6]) {
		t.Errorf("CLASS cell = %q, want it ellipsized instead of overflowing its column", cells[6])
	}
	if strings.Contains(row, longResource) || strings.Contains(row, longClass) {
		t.Errorf("row carries a full long value, want each fixed-width cell truncated:\n%s", row)
	}
}

// TestRisuIncidentsListJSONAndFilters: --format json republishes the daemon's
// document, and the filters become query parameters on the wire.
func TestRisuIncidentsListJSONAndFilters(t *testing.T) {
	d := &incidentDaemon{incidentsDoc: incidentListFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{
		"incidents", "--url", srv.URL, "--state", "open", "--resource", "api", "--limit", "5", "--format", "json",
	}), ExitOK, h)

	if got, want := objectKeys(t, h.stdout.Bytes()), []string{"incidents"}; !equalStrings(got, want) {
		t.Errorf("top-level keys = %v, want %v", got, want)
	}
	var doc clientIncidentList
	if err := json.Unmarshal(h.stdout.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(doc.Incidents) != 2 {
		t.Errorf("incidents = %d, want the daemon's 2", len(doc.Incidents))
	}
	for _, pair := range [][2]string{{"state", "open"}, {"resource", "api"}, {"limit", "5"}} {
		if !strings.Contains(d.last.query, pair[0]+"="+pair[1]) {
			t.Errorf("query %q missing %s=%s", d.last.query, pair[0], pair[1])
		}
	}
}

// clientIncidentList mirrors the stable list document without importing the
// client package into this assertion.
type clientIncidentList struct {
	Incidents []struct {
		ID int64 `json:"id"`
	} `json:"incidents"`
}

// TestRisuIncidentShow: detail prints every field, including resolution and
// acknowledgement, and addresses /api/v1/incidents/{id}.
func TestRisuIncidentShow(t *testing.T) {
	d := &incidentDaemon{incidentDoc: incidentDetailFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"incidents", "show", "7", "--url", srv.URL}), ExitOK, h)

	out := h.stdoutText()
	for _, want := range []string{
		"7", "api (monitor)", "RESOLVED", "opened:        2026-10-19T10:00:00Z",
		"resolved:      2026-10-19T11:00:00Z", "acknowledged:  2026-10-19T10:05:00Z",
		"duration:      1h", "class:         target_unreachable", "result class:  unreachable",
		"cause:         connection refused",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("detail missing %q:\n%s", want, out)
		}
	}
	if d.last.method != http.MethodGet || d.last.path != "/api/v1/incidents/7" {
		t.Errorf("request = %s %s, want GET /api/v1/incidents/7", d.last.method, d.last.path)
	}
}

// TestRisuIncidentShowLeadingGlobals: cli.md's `risu --url URL ...` order works
// for the subcommands too, where the leading flags precede the subcommand word.
func TestRisuIncidentShowLeadingGlobals(t *testing.T) {
	d := &incidentDaemon{incidentDoc: incidentDetailFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"--url", srv.URL, "incidents", "show", "7"}), ExitOK, h)

	if d.last.path != "/api/v1/incidents/7" {
		t.Errorf("path = %q, want /api/v1/incidents/7", d.last.path)
	}
	if !strings.Contains(h.stdoutText(), "resolved:      2026-10-19T11:00:00Z") {
		t.Errorf("stdout does not carry the detail:\n%s", h.stdoutText())
	}
}

// TestRisuIncidentShowJSON pins the stable detail document shape.
func TestRisuIncidentShowJSON(t *testing.T) {
	d := &incidentDaemon{incidentDoc: incidentDetailFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"incidents", "show", "7", "--url", srv.URL, "--format", "json"}), ExitOK, h)

	want := []string{
		"acknowledged_at", "cause", "class", "duration_seconds", "id", "open", "opened_at",
		"resolved_at", "resource", "result_class",
	}
	if got := objectKeys(t, h.stdout.Bytes()); !equalStrings(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestRisuIncidentAck: ack is a POST to the acknowledge route and prints the
// updated incident.
func TestRisuIncidentAck(t *testing.T) {
	d := &incidentDaemon{incidentDoc: incidentDetailFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"incidents", "ack", "7", "--url", srv.URL}), ExitOK, h)

	if d.last.method != http.MethodPost || d.last.path != "/api/v1/incidents/7/acknowledge" {
		t.Errorf("request = %s %s, want POST /api/v1/incidents/7/acknowledge", d.last.method, d.last.path)
	}
	if d.last.body != "" {
		t.Errorf("ack body = %q, want none", d.last.body)
	}
	if !strings.Contains(h.stdoutText(), "acknowledged:  2026-10-19T10:05:00Z") {
		t.Errorf("stdout does not show the acknowledgement:\n%s", h.stdoutText())
	}
}

// TestRisuIncidentAckJSON: --format json republishes the updated document.
func TestRisuIncidentAckJSON(t *testing.T) {
	d := &incidentDaemon{incidentDoc: incidentDetailFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"incidents", "ack", "7", "--url", srv.URL, "--format", "json"}), ExitOK, h)

	if got := objectKeys(t, h.stdout.Bytes()); len(got) != 10 {
		t.Errorf("keys = %v, want the full incident document", got)
	}
}

// ---------------------------------------------------------------------------
// silences
// ---------------------------------------------------------------------------

// TestRisuSilenceList: the bare command lists active silences with the reason.
func TestRisuSilenceList(t *testing.T) {
	d := &incidentDaemon{silencesDoc: silenceListFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"silence", "--url", srv.URL}), ExitOK, h)

	out := h.stdoutText()
	for _, want := range []string{"ID", "RESOURCE", "CREATED", "UNTIL", "ACTIVE", "REASON",
		"2", "api", "2026-10-19T09:00:00Z", "2026-10-19T13:00:00Z", "yes", "maintenance"} {
		if !strings.Contains(out, want) {
			t.Errorf("list missing %q:\n%s", want, out)
		}
	}
	if d.last.path != "/api/v1/alerts/silences" || !strings.Contains(d.last.query, "active=true") {
		t.Errorf("request = GET %s?%s, want the active silence list", d.last.path, d.last.query)
	}
}

// TestRisuSilenceListJSON: --format json republishes the daemon's document.
func TestRisuSilenceListJSON(t *testing.T) {
	d := &incidentDaemon{silencesDoc: silenceListFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"silence", "--url", srv.URL, "--format", "json"}), ExitOK, h)

	if got, want := objectKeys(t, h.stdout.Bytes()), []string{"silences"}; !equalStrings(got, want) {
		t.Errorf("top-level keys = %v, want %v", got, want)
	}
}

// TestRisuSilenceAdd: the POST carries resource, kind, duration and reason, and
// the created document is printed.
func TestRisuSilenceAdd(t *testing.T) {
	d := &incidentDaemon{silenceDoc: createdSilenceFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{
		"silence", "add", "api", "--kind", "monitor", "--for", "1h", "--reason", "maintenance", "--url", srv.URL,
	}), ExitOK, h)

	if d.last.method != http.MethodPost || d.last.path != "/api/v1/alerts/silence" {
		t.Errorf("request = %s %s, want POST /api/v1/alerts/silence", d.last.method, d.last.path)
	}
	var body struct {
		Resource string `json:"resource"`
		Kind     string `json:"kind"`
		Duration string `json:"duration"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(d.last.body), &body); err != nil {
		t.Fatalf("decode body %q: %v", d.last.body, err)
	}
	want := struct {
		Resource string
		Kind     string
		Duration string
		Reason   string
	}{"api", "monitor", "1h", "maintenance"}
	if body.Resource != want.Resource || body.Kind != want.Kind ||
		body.Duration != want.Duration || body.Reason != want.Reason {
		t.Errorf("body = %+v, want %+v", body, want)
	}
	out := h.stdoutText()
	for _, s := range []string{"silence 9 added", "monitor", "api", "2026-10-19T13:00:00Z", "maintenance"} {
		if !strings.Contains(out, s) {
			t.Errorf("stdout missing %q:\n%s", s, out)
		}
	}
}

// TestRisuSilenceAddKindDefaultsToMonitor: --kind is optional.
func TestRisuSilenceAddKindDefaultsToMonitor(t *testing.T) {
	d := &incidentDaemon{silenceDoc: createdSilenceFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"silence", "add", "api", "--for", "10m", "--url", srv.URL}), ExitOK, h)

	if !strings.Contains(d.last.body, `"kind":"monitor"`) {
		t.Errorf("body = %q, want kind monitor", d.last.body)
	}
}

// TestRisuSilenceRemove: DELETE on the silence id, with a confirmation.
func TestRisuSilenceRemove(t *testing.T) {
	d := &incidentDaemon{}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"silence", "remove", "9", "--url", srv.URL}), ExitOK, h)

	if d.last.method != http.MethodDelete || d.last.path != "/api/v1/alerts/silences/9" {
		t.Errorf("request = %s %s, want DELETE /api/v1/alerts/silences/9", d.last.method, d.last.path)
	}
	if !strings.Contains(h.stdoutText(), "silence 9 removed") {
		t.Errorf("stdout = %q, want a confirmation", h.stdoutText())
	}
}

// ---------------------------------------------------------------------------
// exit codes and usage errors
// ---------------------------------------------------------------------------

// TestRisuIncidentsExitCodes pins cli.md's mapping for the operational routes:
// 404 -> 1 (runtime failure), 400 -> 2 (usage), 403/network -> 3 (auth).
func TestRisuIncidentsExitCodes(t *testing.T) {
	cases := []struct {
		name string
		code int
		want int
		args []string
	}{
		{"not found", http.StatusNotFound, ExitFailure, []string{"incidents", "show", "99"}},
		{"bad query", http.StatusBadRequest, ExitUsage, []string{"incidents"}},
		{"forbidden", http.StatusForbidden, ExitAuth, []string{"incidents"}},
		{"unauthorized", http.StatusUnauthorized, ExitAuth, []string{"silence"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &incidentDaemon{status: tc.code}
			srv := d.start(t)
			h := newHarness(t)
			args := append(append([]string{}, tc.args...), "--url", srv.URL)
			wantExit(t, risu(h.env, args), tc.want, h)
			if h.stderrText() == "" {
				t.Error("stderr is empty, want the daemon error")
			}
		})
	}
}

// TestRisuIncidentsNetworkError: an unreachable daemon is exit 3.
func TestRisuIncidentsNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"incidents", "--url", url}), ExitAuth, h)
}

// TestRisuIncidentsUsageErrors: invalid filters and identifiers fail before any
// request is made, so the exit code does not depend on a daemon being up.
func TestRisuIncidentsUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"unknown state":       {"incidents", "--state", "bogus"},
		"non-positive limit":  {"incidents", "--limit", "0"},
		"stray incident arg":  {"incidents", "bogus"},
		"show without id":     {"incidents", "show"},
		"show non-numeric id": {"incidents", "show", "abc"},
		"ack non-numeric id":  {"incidents", "ack", "seven"},
		"add without --for":   {"silence", "add", "api"},
		"non-positive --for":  {"silence", "add", "api", "--for", "0s"},
		"malformed --for":     {"silence", "add", "api", "--for", "nonsense"},
		"unknown kind":        {"silence", "add", "api", "--for", "1h", "--kind", "host"},
		"remove non-numeric":  {"silence", "remove", "abc"},
		"unknown format":      {"incidents", "--format", "yaml"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risu(h.env, args), ExitUsage, h)
			if h.stderrText() == "" {
				t.Error("stderr is empty, want a usage message")
			}
			if h.stdoutText() != "" {
				t.Errorf("stdout = %q, want nothing", h.stdoutText())
			}
		})
	}
}
