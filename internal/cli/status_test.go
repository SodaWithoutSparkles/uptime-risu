package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sodawithoutsparkles/uptime-risu/internal/client"
)

// ellipsisSuffixes are the markers a fixed-width text cell may end with when it
// was truncated to fit (Phase 3 action plan 3g). The tables already carry
// UTF-8 (the group lines use "·"), so "…" is the expected marker, but the
// alignment assertion does not depend on which one an implementation chooses.
var ellipsisSuffixes = []string{"\u2026", "...", "~"}

// columnStartsInRunes returns the rune offset of each named column in a table
// header, in the order given. Rune offsets, not byte offsets, are what the
// format widths measure: a UTF-8 ellipsis inside a data cell occupies one
// column but three bytes.
func columnStartsInRunes(t *testing.T, header string, names ...string) []int {
	t.Helper()
	starts := make([]int, 0, len(names))
	from := 0
	for _, name := range names {
		idx := strings.Index(header[from:], name)
		if idx < 0 {
			t.Fatalf("header %q does not contain column %q", header, name)
		}
		starts = append(starts, utf8.RuneCountInString(header[:from+idx]))
		from += idx + len(name)
	}
	return starts
}

// cellsAt slices a data row at the header's column offsets, trimming the padding
// on the right of each cell.
func cellsAt(row string, starts []int) []string {
	runes := []rune(row)
	cells := make([]string, len(starts))
	for i, start := range starts {
		end := len(runes)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		if start > len(runes) {
			start = len(runes)
		}
		if end > len(runes) {
			end = len(runes)
		}
		cells[i] = strings.TrimRight(string(runes[start:end]), " ")
	}
	return cells
}

// hasEllipsis reports whether a cell was truncated with one of the accepted
// markers.
func hasEllipsis(cell string) bool {
	for _, suffix := range ellipsisSuffixes {
		if strings.HasSuffix(cell, suffix) {
			return true
		}
	}
	return false
}

// longStatusFixture is a snapshot whose monitor id, result class and error are
// all wider than their text-table cells, so the alignment test can prove the
// row is ellipsized rather than shifted.
const longStatusFixture = `{
  "probe": {"id": "edge-1", "name": "edge-1"},
  "generated_at": "2026-10-19T12:00:00Z",
  "monitors": [
    {"id": "monitor-with-a-very-long-identifier", "name": "long",
     "state": "DOWN", "result_class": "assertion_failed_with_a_very_long_reason",
     "last_check_at": "2026-10-19T11:59:04Z", "next_check_at": "2026-10-19T12:00:34Z",
     "latency_ms": 125, "error": "connection refused by the upstream service at 10.0.0.9:5432",
     "scheduler_lag_ms": 0, "enabled": true, "published": true}
  ],
  "groups": []
}`

// snapshotFixture is a §10.2 document with two groups: db-cluster names api,
// db-a, db-b and db-c, and net names api as well, so api is a shared resource.
const snapshotFixture = `{
  "probe": {"id": "edge-1", "name": "edge-1"},
  "generated_at": "2026-10-19T12:00:00Z",
  "monitors": [
    {"id": "api", "name": "api", "state": "UP", "result_class": "ok",
     "last_check_at": "2026-10-19T11:59:34Z", "next_check_at": "2026-10-19T12:00:04Z",
     "latency_ms": 84, "error": "", "scheduler_lag_ms": 0, "enabled": true, "published": true},
    {"id": "db-a", "name": "db-a", "state": "UP", "result_class": "ok",
     "last_check_at": "2026-10-19T11:59:34Z", "next_check_at": "2026-10-19T12:00:04Z",
     "latency_ms": 12, "error": "", "scheduler_lag_ms": 0, "enabled": true, "published": true},
    {"id": "db-b", "name": "db-b", "state": "UP", "result_class": "ok",
     "last_check_at": "2026-10-19T11:59:34Z", "next_check_at": "2026-10-19T12:00:04Z",
     "latency_ms": 11, "error": "", "scheduler_lag_ms": 0, "enabled": true, "published": true},
    {"id": "db-c", "name": "db-c", "state": "DOWN", "result_class": "unreachable",
     "last_check_at": "2026-10-19T11:59:04Z", "next_check_at": "2026-10-19T12:00:34Z",
     "latency_ms": 10, "error": "connection refused 10.0.0.9:5432", "scheduler_lag_ms": 0,
     "enabled": true, "published": true}
  ],
  "groups": [
    {"id": "db-cluster", "name": "db-cluster", "state": "DEGRADED", "policy": "any",
     "tolerate_degraded": null, "degraded_floor": 1, "degraded_children": 0,
     "quorum_threshold": 4, "up_children": 3, "down_children": 1, "unknown_children": 0,
     "config_generation": 7, "children": ["api", "db-a", "db-b", "db-c"]},
    {"id": "net", "name": "net", "state": "UP", "policy": "all",
     "tolerate_degraded": null, "degraded_floor": 0, "degraded_children": 0,
     "quorum_threshold": 1, "up_children": 1, "down_children": 0, "unknown_children": 0,
     "config_generation": 7, "children": ["api"]}
  ]
}`

// historyFixture is a §8.3.1 document whose window is 30 days and whose
// availability, coverage, gap and denominator are all distinct from their
// defaults, so a test can tell which field it is reading.
const historyFixture = `{
  "resource": {"id": "db-cluster", "kind": "group"},
  "window": {"from": "2026-09-19T00:00:00Z", "to": "2026-10-19T00:00:00Z"},
  "availability": 0.9998,
  "covered_seconds": 2514240,
  "coverage": 1.0,
  "max_observation_gap_seconds": 30,
  "observations": 86400,
  "config_generation": 7,
  "intervals": [{"state": "UP", "from": "2026-09-19T00:00:00Z", "to": "2026-10-19T00:00:00Z"}]
}`

// noEvidenceFixture is a history document with no evidence: availability is
// null, not 0.
const noEvidenceFixture = `{
  "resource": {"id": "api", "kind": "monitor"},
  "window": {"from": "2026-10-18T00:00:00Z", "to": "2026-10-19T00:00:00Z"},
  "availability": null,
  "covered_seconds": 0,
  "coverage": 0.0,
  "max_observation_gap_seconds": 0,
  "observations": 0,
  "config_generation": 0,
  "intervals": []
}`

// fakeDaemon serves the state and history routes from fixed documents. status,
// when non-zero, replaces every response with that HTTP status.
type fakeDaemon struct {
	state      string
	history    string
	status     int
	lastQuery  string
	stateCalls int
}

func (d *fakeDaemon) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.status != 0 {
			http.Error(w, "denied", d.status)
			return
		}
		switch r.URL.Path {
		case "/api/v1/state":
			d.stateCalls++
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = io.WriteString(w, d.state)
		case "/api/v1/history":
			d.lastQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = io.WriteString(w, d.history)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// ---------------------------------------------------------------------------
// risu status
// ---------------------------------------------------------------------------

// TestRisuStatusText pins the flat text shape: the fixed column header, one row
// per monitor and one line per group with its policy and counts.
func TestRisuStatusText(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"status", "--url", srv.URL}), ExitOK, h)

	lines := h.lines()
	if got, want := lines[0], statusRow("  %-16s%-11s%-20s%-10s%-22s%-22s%s",
		"ID", "STATE", "CLASS", "LATENCY", "LAST CHECK", "NEXT CHECK", "ERROR"); got != want {
		t.Errorf("header = %q, want %q", got, want)
	}
	if len(lines) != 1+4+2 {
		t.Fatalf("got %d lines, want header + 4 monitors + 2 groups:\n%s", len(lines), h.stdoutText())
	}
	if !strings.Contains(h.stdoutText(), "api             UP         ok                  84ms") {
		t.Errorf("api row missing or misaligned:\n%s", h.stdoutText())
	}
	if !strings.Contains(h.stdoutText(), "db-c            DOWN       unreachable         10ms") {
		t.Errorf("db-c row missing:\n%s", h.stdoutText())
	}
	if !strings.Contains(h.stdoutText(), "connection refused 10.0.0.9:5432") {
		t.Errorf("db-c error missing:\n%s", h.stdoutText())
	}
	if !strings.Contains(h.stdoutText(), "db-cluster      DEGRADED   any           3 of 4 UP \u00b7 floor 1, quorum 4") {
		t.Errorf("group line missing its policy and counts:\n%s", h.stdoutText())
	}
}

// TestRisuStatusRowStripsEscapes: a daemon-supplied diagnostic prints as plain
// text, so an escape sequence in it cannot recolour or reposition the table.
func TestRisuStatusRowStripsEscapes(t *testing.T) {
	snap := client.Snapshot{Monitors: []client.Monitor{{
		ID:          "ansi",
		State:       "DOWN",
		ResultClass: "unreachable",
		Error:       "\x1b[31mboom\x1b[0m \x1b]0;TITLE\x07gone",
	}}}
	var b strings.Builder
	renderStatusFlat(&b, snap)
	out := b.String()
	if strings.ContainsRune(out, 0x1b) {
		t.Fatalf("rendered row carries an ESC: %q", out)
	}
	if !strings.Contains(out, "boom") || !strings.Contains(out, "gone") {
		t.Errorf("printable diagnostic text lost: %q", out)
	}
	if strings.Contains(out, "TITLE") {
		t.Errorf("OSC payload leaked into the row: %q", out)
	}
}

// TestRisuStatusJSON: --format json republishes the API document with stable
// keys, so a script can key on them.
func TestRisuStatusJSON(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"status", "--url", srv.URL, "--format", "json"}), ExitOK, h)

	raw := h.stdout.Bytes()
	if got, want := objectKeys(t, raw), []string{"generated_at", "groups", "monitors", "probe"}; !equalStrings(got, want) {
		t.Errorf("top-level keys = %v, want %v", got, want)
	}
	var doc struct {
		Monitors []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"monitors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(doc.Monitors) != 4 {
		t.Errorf("monitors = %d, want 4", len(doc.Monitors))
	}
}

// TestStatusLongValuesKeepColumnsAligned pins Phase 3 action plan 3g: a monitor
// id and class wider than their fixed-width cells are ellipsized in place, so
// every later column still starts at the header's offset. The row's STATE is
// read at the header's STATE position, which is the proof the row did not shift.
func TestStatusLongValuesKeepColumnsAligned(t *testing.T) {
	const (
		longID    = "monitor-with-a-very-long-identifier"
		longClass = "assertion_failed_with_a_very_long_reason"
	)
	d := &fakeDaemon{state: longStatusFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"status", "--url", srv.URL}), ExitOK, h)

	var header, row string
	for _, line := range h.lines() {
		if strings.Contains(line, "ID") && strings.Contains(line, "NEXT CHECK") {
			header = line
		}
		if strings.HasPrefix(line, "  monitor-with-a-") {
			row = line
		}
	}
	if header == "" {
		t.Fatalf("no status table header:\n%s", h.stdoutText())
	}
	if row == "" {
		t.Fatalf("no status row for the long id:\n%s", h.stdoutText())
	}

	starts := columnStartsInRunes(t, header, "ID", "STATE", "CLASS", "LATENCY", "LAST CHECK", "NEXT CHECK", "ERROR")
	cells := cellsAt(row, starts)
	if cells[1] != "DOWN" {
		t.Errorf("STATE cell = %q, want %q: the long id shifted the row\nheader=%q\nrow=%q",
			cells[1], "DOWN", header, row)
	}
	if cells[3] != "125ms" {
		t.Errorf("LATENCY cell = %q, want %q: columns do not start where the header says\nrow=%q",
			cells[3], "125ms", row)
	}
	if !hasEllipsis(cells[0]) {
		t.Errorf("ID cell = %q, want it ellipsized instead of overflowing its column", cells[0])
	}
	if !hasEllipsis(cells[2]) {
		t.Errorf("CLASS cell = %q, want it ellipsized instead of overflowing its column", cells[2])
	}
	if strings.Contains(row, longID) || strings.Contains(row, longClass) {
		t.Errorf("row carries a full long value, want each fixed-width cell truncated:\n%s", row)
	}
	// ERROR is the last column and carries the whole diagnostic.
	if !strings.Contains(row, "connection refused by the upstream service at 10.0.0.9:5432") {
		t.Errorf("row lost the error text:\n%s", row)
	}
}

// TestStatusLongValuesJSONKeepsFullValue: --format json republishes the API
// document, so the table's truncation must never reach the machine-readable
// output (3g).
func TestStatusLongValuesJSONKeepsFullValue(t *testing.T) {
	d := &fakeDaemon{state: longStatusFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"status", "--url", srv.URL, "--format", "json"}), ExitOK, h)

	raw := h.stdoutText()
	for _, want := range []string{
		"monitor-with-a-very-long-identifier",
		"assertion_failed_with_a_very_long_reason",
		"connection refused by the upstream service at 10.0.0.9:5432",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("JSON output is missing the full value %q:\n%s", want, raw)
		}
	}
}

// TestRisuStatusTree: --tree nests groups over their members and marks a
// resource shared by more than one group.
func TestRisuStatusTree(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"status", "--url", srv.URL, "--tree"}), ExitOK, h)

	out := h.stdoutText()
	if !strings.HasPrefix(out, "db-cluster") {
		t.Errorf("tree does not start at the top-level group:\n%s", out)
	}
	if !strings.Contains(out, "\n  api ") {
		t.Errorf("tree does not indent api under its group:\n%s", out)
	}
	if strings.Count(out, "[shared]") != 2 {
		t.Errorf("api should be marked shared under both parents; got:\n%s", out)
	}
	if strings.Contains(out, "  db-a") && !strings.Contains(out, "\n  db-a") {
		t.Errorf("db-a is not nested:\n%s", out)
	}
}

// TestStatusTreeLongValuesKeepColumnsAligned covers 3g for --tree, whose rows
// use the same fixed id/state/class widths as the flat table but no header to
// measure them from. An over-width id and class must still be ellipsized inside
// their cells so STATE and the trailing detail column start at the widths the
// renderer promises rather than being pushed right.
func TestStatusTreeLongValuesKeepColumnsAligned(t *testing.T) {
	const (
		longID    = "monitor-with-a-very-long-identifier"
		longClass = "assertion_failed_with_a_very_long_reason"
		// The tree row is "%-16s%-11s%-20s%s" over fitCell(id, 16),
		// fitCell(state, 11), fitCell(class, 20), detail.
		stateAt  = 16
		classAt  = stateAt + 11
		detailAt = classAt + 20
	)
	d := &fakeDaemon{state: longStatusFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"status", "--url", srv.URL, "--tree"}), ExitOK, h)

	var row string
	for _, line := range h.lines() {
		if strings.Contains(line, "125ms") {
			row = line
			break
		}
	}
	if row == "" {
		t.Fatalf("no tree row with the monitor's latency:\n%s", h.stdoutText())
	}

	runes := []rune(row)
	if len(runes) < detailAt {
		t.Fatalf("tree row is shorter than its fixed columns (%d < %d runes):\n%s", len(runes), detailAt, row)
	}
	idCell := strings.TrimRight(string(runes[:stateAt]), " ")
	stateCell := strings.TrimRight(string(runes[stateAt:classAt]), " ")
	classCell := strings.TrimRight(string(runes[classAt:detailAt]), " ")
	detail := string(runes[detailAt:])

	if !hasEllipsis(idCell) {
		t.Errorf("tree ID cell = %q, want it ellipsized instead of overflowing its column", idCell)
	}
	if stateCell != "DOWN" {
		t.Errorf("tree STATE cell = %q, want %q: the long id shifted the columns\nrow=%q",
			stateCell, "DOWN", row)
	}
	if !hasEllipsis(classCell) {
		t.Errorf("tree CLASS cell = %q, want it ellipsized instead of overflowing its column", classCell)
	}
	if !strings.HasPrefix(detail, "125ms") {
		t.Errorf("tree detail column = %q, want it to start with the latency at rune %d\nrow=%q",
			detail, detailAt, row)
	}
	if strings.Contains(row, longID) || strings.Contains(row, longClass) {
		t.Errorf("tree row carries a full long value, want each fixed-width cell truncated:\n%s", row)
	}
	if !strings.Contains(row, "connection refused by the upstream service at 10.0.0.9:5432") {
		t.Errorf("tree row lost the error text:\n%s", row)
	}
	// The tree has no header; if one appeared, the offsets above would be wrong.
	for _, line := range h.lines() {
		if strings.Contains(line, "NEXT CHECK") {
			t.Errorf("tree output carries the flat table header:\n%s", h.stdoutText())
		}
	}
}

// ---------------------------------------------------------------------------
// risu get
// ---------------------------------------------------------------------------

// TestRisuGetMonitorText: `risu get ID` prints one monitor's fields; the kind
// is resolved from the snapshot, so no extra guessing.
func TestRisuGetMonitorText(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"get", "db-c", "--url", srv.URL}), ExitOK, h)

	out := h.stdoutText()
	for _, want := range []string{"db-c\n", "state:        DOWN", "class:        unreachable", "latency:      10ms",
		"next check:   2026-10-19T12:00:34Z", "error:        connection refused 10.0.0.9:5432"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// TestRisuGetGroupJSONAndDetail: a group detail carries the policy, the floor
// and quorum, and the JSON form is the object with the API's keys.
func TestRisuGetGroupJSONAndDetail(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"get", "db-cluster", "--url", srv.URL}), ExitOK, h)
	if !strings.Contains(h.stdoutText(), "quorum threshold:  4") {
		t.Errorf("group detail missing the quorum threshold:\n%s", h.stdoutText())
	}
	if !strings.Contains(h.stdoutText(), "children:          3 up, 0 degraded, 1 down, 0 unknown") {
		t.Errorf("group detail missing the child counts:\n%s", h.stdoutText())
	}

	h = newHarness(t)
	wantExit(t, risu(h.env, []string{"get", "db-cluster", "--url", srv.URL, "--format", "json"}), ExitOK, h)
	if got, want := objectKeys(t, h.stdout.Bytes()), []string{
		"available_weight", "children", "config_generation", "degraded_children", "degraded_floor",
		"down_children", "id", "name", "policy", "quorum_threshold", "state", "tolerate_degraded",
		"total_weight", "unknown_children", "unknown_weight", "up_children", "weights",
	}; !equalStrings(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestRisuGetUnknownIsRuntimeFailure: an unknown id is exit 1, cli.md's runtime
// failure.
func TestRisuGetUnknownIsRuntimeFailure(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"get", "nope", "--url", srv.URL}), ExitFailure, h)
	if !strings.Contains(h.stderrText(), `unknown resource "nope"`) {
		t.Errorf("stderr = %q, want an unknown-resource message", h.stderrText())
	}
}

// ---------------------------------------------------------------------------
// risu history / risuc uptime
// ---------------------------------------------------------------------------

// TestRisuHistoryText: the text form always prints coverage, max gap, the
// covered-time denominator and the observations together with availability
// (§8.3.1), and resolves the kind from the snapshot.
func TestRisuHistoryText(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture, history: historyFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"history", "db-cluster", "--url", srv.URL}), ExitOK, h)

	want := "db-cluster  99.98% up over 30d \u00b7 coverage 100.0% \u00b7 max gap 30s \u00b7 86400 observations \u00b7 covered 2514240s\n"
	if got := h.stdoutText(); got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if d.stateCalls != 1 {
		t.Errorf("state reads = %d, want exactly 1 to resolve the kind", d.stateCalls)
	}
	if !strings.Contains(d.lastQuery, "kind=group") || !strings.Contains(d.lastQuery, "resource=db-cluster") {
		t.Errorf("history query = %q, want resource and kind", d.lastQuery)
	}
}

// TestRisuHistoryNoEvidence: a null availability prints "no evidence", not 0%.
func TestRisuHistoryNoEvidence(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture, history: noEvidenceFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"history", "api", "--url", srv.URL}), ExitOK, h)

	out := h.stdoutText()
	if !strings.Contains(out, "no evidence over 1d") {
		t.Errorf("stdout = %q, want \"no evidence\"", out)
	}
	if strings.Contains(out, "0.00% up") {
		t.Errorf("a null availability was rendered as 0%%:\n%s", out)
	}
	if !strings.Contains(out, "covered 0s") || !strings.Contains(out, "0 observations") {
		t.Errorf("denominator or observations missing:\n%s", out)
	}
	if !strings.Contains(d.lastQuery, "kind=monitor") {
		t.Errorf("query = %q, want kind=monitor for api", d.lastQuery)
	}
}

// TestRisuHistoryJSON: --format json is the history document verbatim.
func TestRisuHistoryJSON(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture, history: historyFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"history", "db-cluster", "--url", srv.URL, "--format", "json"}), ExitOK, h)

	if got, want := objectKeys(t, h.stdout.Bytes()), []string{
		"availability", "config_generation", "coverage", "covered_seconds", "intervals",
		"max_observation_gap_seconds", "observations", "resource", "window",
	}; !equalStrings(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

// TestRisuHistoryFromTo: from and to are validated locally and passed through.
func TestRisuHistoryFromTo(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture, history: historyFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"history", "db-cluster", "--url", srv.URL,
		"--from", "2026-09-19T00:00:00Z", "--to", "2026-10-19T00:00:00Z"}), ExitOK, h)
	if !strings.Contains(d.lastQuery, "from=2026-09-19T00%3A00%3A00Z") || !strings.Contains(d.lastQuery, "to=2026-10-19T00%3A00%3A00Z") {
		t.Errorf("query = %q, want from and to", d.lastQuery)
	}

	// A malformed timestamp is a usage error before any request is made.
	before := d.stateCalls
	bad := newHarness(t)
	wantExit(t, risu(bad.env, []string{"history", "db-cluster", "--url", srv.URL, "--from", "yesterday"}), ExitUsage, bad)
	if d.stateCalls != before {
		t.Error("a malformed --from still contacted the daemon")
	}
}

// TestRisuHistoryUnknownIsRuntimeFailure: an id nobody configured is exit 1.
func TestRisuHistoryUnknownIsRuntimeFailure(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture, history: historyFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"history", "ghost", "--url", srv.URL}), ExitFailure, h)
}

// ---------------------------------------------------------------------------
// risuc
// ---------------------------------------------------------------------------

// TestRisucUptime: `risuc uptime` is the read-only spelling of history, with
// the same qualifiers.
func TestRisucUptime(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture, history: historyFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risuc(h.env, []string{"uptime", "db-cluster", "--url", srv.URL}), ExitOK, h)
	if !strings.Contains(h.stdoutText(), "coverage 100.0%") || !strings.Contains(h.stdoutText(), "max gap 30s") {
		t.Errorf("uptime missing qualifiers:\n%s", h.stdoutText())
	}
}

// TestRisucSummary pins cli.md's exact single line.
func TestRisucSummary(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risuc(h.env, []string{"summary", "--url", srv.URL}), ExitOK, h)

	if got, want := strings.TrimSpace(h.stdoutText()), "4 monitors: 3 UP, 0 DEGRADED, 1 DOWN"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if len(h.lines()) != 1 {
		t.Errorf("summary printed %d lines, want exactly 1", len(h.lines()))
	}
}

// TestRisucSummaryUnknown: UNKNOWN is appended only when non-zero.
func TestRisucSummaryUnknown(t *testing.T) {
	state := strings.Replace(snapshotFixture, `"id": "db-b", "name": "db-b", "state": "UP"`,
		`"id": "db-b", "name": "db-b", "state": "UNKNOWN"`, 1)
	d := &fakeDaemon{state: state}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risuc(h.env, []string{"summary", "--url", srv.URL}), ExitOK, h)
	if got, want := strings.TrimSpace(h.stdoutText()), "4 monitors: 2 UP, 0 DEGRADED, 1 DOWN, 1 UNKNOWN"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

// TestRisucSummaryJSON: the counts document is stable.
func TestRisucSummaryJSON(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risuc(h.env, []string{"summary", "--url", srv.URL, "--format", "json"}), ExitOK, h)

	var counts summaryCounts
	if err := json.Unmarshal(h.stdout.Bytes(), &counts); err != nil {
		t.Fatalf("decode: %v; raw=%s", err, h.stdoutText())
	}
	if counts.Monitors != 4 || counts.Up != 3 || counts.Down != 1 || counts.Degraded != 0 || counts.Unknown != 0 {
		t.Errorf("counts = %+v, want {4 3 0 1 0}", counts)
	}
}

// TestRisucStatusTreeAndGet: the read-only client shares risu's renderers.
func TestRisucStatusTreeAndGet(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risuc(h.env, []string{"status", "--tree", "--url", srv.URL}), ExitOK, h)
	if !strings.Contains(h.stdoutText(), "[shared]") {
		t.Errorf("risuc status --tree did not mark the shared resource:\n%s", h.stdoutText())
	}

	h = newHarness(t)
	wantExit(t, risuc(h.env, []string{"get", "api", "--url", srv.URL}), ExitOK, h)
	if !strings.Contains(h.stdoutText(), "state:        UP") {
		t.Errorf("risuc get missing the monitor detail:\n%s", h.stdoutText())
	}
}

// TestRisucWatch: watch polls, prints the snapshot on change and stops on the
// injected context. The signal and wait seams keep the test off the real clock.
func TestRisucWatch(t *testing.T) {
	// UP for the first two polls, DOWN on the third: watch must print the first
	// snapshot, stay silent while the state is unchanged, then print the change.
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		state := "UP"
		if calls >= 3 {
			state = "DOWN"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"probe":{"id":"edge-1","name":"edge-1"},"generated_at":"2026-10-19T12:00:00Z","monitors":[{"id":"api","state":"`+state+`","result_class":"ok","enabled":true,"published":true}],"groups":[]}`)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oldCtx, oldWait := watchSignalsContext, watchWait
	t.Cleanup(func() { watchSignalsContext, watchWait = oldCtx, oldWait })
	watchSignalsContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }

	waits := 0
	watchWait = func(c context.Context, d time.Duration) bool {
		waits++
		if waits >= 3 {
			cancel()
			return false
		}
		return true
	}

	h := newHarness(t)
	wantExit(t, risuc(h.env, []string{"watch", "--url", srv.URL, "--interval", "1s"}), ExitOK, h)

	out := h.stdoutText()
	if !strings.Contains(out, "UP") || !strings.Contains(out, "DOWN") {
		t.Errorf("watch did not print the change:\n%s", out)
	}
	// Three polls, two distinct states: the unchanged second poll printed
	// nothing, so exactly two snapshots (two headers) appear.
	if got := strings.Count(out, "ID"); got != 2 {
		t.Errorf("watch printed %d snapshots, want 2 (one per change):\n%s", got, out)
	}
}

// TestRisucWatchJSON: in json mode watch republishes the raw snapshot on each
// change, so a script consumes the same document the API serves.
func TestRisucWatchJSON(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		state := "UP"
		if calls >= 2 {
			state = "DOWN"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"probe":{"id":"edge-1","name":"edge-1"},"generated_at":"2026-10-19T12:00:00Z","monitors":[{"id":"api","state":"`+state+`","result_class":"ok","enabled":true,"published":true}],"groups":[]}`)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	oldCtx, oldWait := watchSignalsContext, watchWait
	t.Cleanup(func() { watchSignalsContext, watchWait = oldCtx, oldWait })
	watchSignalsContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }

	waits := 0
	watchWait = func(c context.Context, d time.Duration) bool {
		waits++
		if waits >= 2 {
			cancel()
			return false
		}
		return true
	}

	h := newHarness(t)
	wantExit(t, risuc(h.env, []string{"watch", "--url", srv.URL, "--interval", "1s", "--format", "json"}), ExitOK, h)

	for _, line := range h.lines() {
		if !strings.HasPrefix(line, "{") {
			t.Fatalf("json watch printed a non-JSON line: %q", line)
		}
	}
	if strings.Count(h.stdoutText(), `"api"`) != 2 {
		t.Errorf("json watch printed %d documents, want 2 (one per change):\n%s",
			strings.Count(h.stdoutText(), `"api"`), h.stdoutText())
	}
}

// ---------------------------------------------------------------------------
// shared error paths
// ---------------------------------------------------------------------------

// TestClientCommandsUsageErrors: a bad format, an unknown flag and a missing or
// extra positional are usage errors (exit 2).
func TestClientCommandsUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"status bad format":   {"status", "--format", "yaml"},
		"status stray arg":    {"status", "extra"},
		"status unknown flag": {"status", "--nope"},
		"get missing id":      {"get"},
		"get extra id":        {"get", "a", "b"},
		"history missing id":  {"history"},
		"summary stray arg":   {"summary", "extra"},
		"watch bad interval":  {"watch", "--interval", "0s"},
	}
	for name, args := range cases {
		t.Run("risu/"+name, func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risu(h.env, args), ExitUsage, h)
			if h.stderrText() == "" {
				t.Error("stderr is empty, want a usage message")
			}
		})
	}
	for _, args := range [][]string{{"summary", "--format", "yaml"}, {"watch", "--interval", "-1s"}} {
		t.Run("risuc/"+strings.Join(args, " "), func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risuc(h.env, args), ExitUsage, h)
		})
	}
}

// TestClientCommandsUnreachable: a daemon that is not there is exit 3, cli.md's
// network error.
func TestClientCommandsUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()

	for _, args := range [][]string{
		{"status", "--url", url},
		{"get", "api", "--url", url},
		{"history", "api", "--url", url},
	} {
		t.Run(strings.Join(args[:1], " "), func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risu(h.env, args), ExitAuth, h)
		})
	}
}

// TestClientCommandsMissingURL: no tier resolves a URL, so the command cannot
// name a daemon: exit 3.
func TestClientCommandsMissingURL(t *testing.T) {
	h := newHarness(t)
	h.setenv("HOME", t.TempDir()) // no client.toml under it
	wantExit(t, risu(h.env, []string{"status"}), ExitAuth, h)
	if !strings.Contains(h.stderrText(), "URL is unresolved") {
		t.Errorf("stderr = %q, want an unresolved-URL message", h.stderrText())
	}
}

// TestClientCommandsForbidden: the daemon's 403 (production DenyAll, §16) is
// exit 3, an authorization failure.
func TestClientCommandsForbidden(t *testing.T) {
	d := &fakeDaemon{status: http.StatusForbidden}
	srv := d.start(t)

	for _, args := range [][]string{
		{"status", "--url", srv.URL},
		{"get", "api", "--url", srv.URL},
		{"history", "api", "--url", srv.URL},
	} {
		t.Run(strings.Join(args[:1], " "), func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risu(h.env, args), ExitAuth, h)
		})
	}
}

// TestLeadingGlobalsAccepted: cli.md's "Connecting to a daemon" writes --url
// before the command; both orders work.
func TestLeadingGlobalsAccepted(t *testing.T) {
	d := &fakeDaemon{state: snapshotFixture}
	srv := d.start(t)

	h := newHarness(t)
	wantExit(t, risuc(h.env, []string{"--url", srv.URL, "summary"}), ExitOK, h)
	if got, want := strings.TrimSpace(h.stdoutText()), "4 monitors: 3 UP, 0 DEGRADED, 1 DOWN"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}
