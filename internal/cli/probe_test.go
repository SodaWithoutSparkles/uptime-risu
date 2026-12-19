package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/probe"
)

// probeConfig writes a configuration to a temporary file and returns its path.
// The file is written directly rather than through a fixture because the
// interesting inputs (a live httptest URL, a synthetic typo) are generated.
func probeConfig(t *testing.T, yaml string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	return path
}

// probeServer serves 200 at every path except /bad, which is 500.
func probeServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server
}

// TestRisuProbeText pins the text shape: the probing summary, the D20 probe
// label, the ID/STATE/CLASS/LATENCY/DETAIL table, then the group line with its
// policy, counts, floor and quorum (cli.md).
func TestRisuProbeText(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
risu:
  concurrency: 4
monitors:
  - id: alpha
    type: http
    url: `+server.URL+`/ok
    allow_private: true
  - id: beta
    type: http
    url: `+server.URL+`/bad
    allow_private: true
  - id: gamma
    type: http
    url: `+server.URL+`/ok
    allow_private: true
    enabled: false
groups:
  - id: pair
    policy: any
    members: [alpha, beta, gamma]
`)

	h := newHarness(t)
	// beta is DOWN, so cli.md's exit code is 1.
	wantExit(t, risu(h.env, []string{"probe", "--config", path}), ExitFailure, h)

	lines := h.lines()
	if len(lines) == 0 {
		t.Fatal("no output")
	}
	if got, want := lines[0], "risu: probing 2 of 3 monitors (concurrency 4)"; got != want {
		t.Errorf("first line = %q, want %q", got, want)
	}
	if lines[1] != probeResultLabel {
		t.Errorf("label line = %q, want %q (D20)", lines[1], probeResultLabel)
	}
	out := h.stdoutText()
	// The table header and rows: compare fields so the assertion does not
	// depend on the exact column padding.
	fieldsOf := func(id string) []string {
		for _, line := range h.lines() {
			f := strings.Fields(line)
			if len(f) > 0 && f[0] == id {
				return f
			}
		}
		return nil
	}
	if got := fieldsOf("ID"); !equalStrings(got, []string{"ID", "STATE", "CLASS", "LATENCY", "DETAIL"}) {
		t.Errorf("table header = %v, want the ID/STATE/CLASS/LATENCY/DETAIL columns:\n%s", got, out)
	}
	if got := fieldsOf("alpha"); len(got) < 3 || got[0] != "alpha" || got[1] != "UP" || got[2] != "ok" {
		t.Errorf("alpha row = %v, want [alpha UP ok ...]:\n%s", got, out)
	}
	if got := fieldsOf("beta"); len(got) < 3 || got[0] != "beta" || got[1] != "DOWN" || got[2] != "assertion_failed" {
		t.Errorf("beta row = %v, want [beta DOWN assertion_failed ...]:\n%s", got, out)
	}
	if got := fieldsOf("pair"); len(got) < 3 || got[0] != "pair" || got[1] != "DEGRADED" || got[2] != "any" {
		t.Errorf("pair group row = %v, want [pair DEGRADED any ...]:\n%s", got, out)
	}
	if !strings.Contains(out, "1 of 2 UP \u00b7 floor 1, quorum 2") {
		t.Errorf("group line is missing its counts, floor and quorum:\n%s", out)
	}
	// The disabled monitor is neither probed nor listed as a row.
	if fieldsOf("gamma") != nil {
		t.Errorf("disabled gamma appears in the output:\n%s", out)
	}
}

// TestRisuProbeTextAllUpExitsZero: no DOWN monitor is exit 0 (§19.3).
func TestRisuProbeTextAllUpExitsZero(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
risu:
  concurrency: 2
monitors:
  - id: api
    type: http
    url: `+server.URL+`/ok
    allow_private: true
`)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path}), ExitOK, h)
	if got, want := h.firstLine(t), "risu: probing 1 of 1 monitors (concurrency 2)"; got != want {
		t.Errorf("first line = %q, want %q", got, want)
	}
}

// TestRisuProbeJSON pins the stable document: probe, generated_at, monitors and
// groups, with the exact per-entry fields cli.md fixes.
func TestRisuProbeJSON(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
monitors:
  - id: alpha
    type: http
    url: `+server.URL+`/ok
    allow_private: true
  - id: beta
    type: http
    url: `+server.URL+`/bad
    allow_private: true
groups:
  - id: pair
    policy: any
    members: [alpha, beta]
`)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path, "--format", "json"}), ExitFailure, h)

	raw := h.stdout.Bytes()
	if got, want := objectKeys(t, raw), []string{"generated_at", "groups", "monitors", "probe"}; !equalStrings(got, want) {
		t.Fatalf("top-level keys = %v, want %v", got, want)
	}
	if !strings.Contains(string(raw), `"probe": true`) {
		t.Errorf("JSON is not labelled as a probe result:\n%s", raw)
	}
	if !strings.Contains(string(raw), `"monitors": [`) || !strings.Contains(string(raw), `"groups": [`) {
		t.Errorf("monitors/groups must be arrays:\n%s", raw)
	}

	var doc struct {
		Probe    bool              `json:"probe"`
		Monitors []json.RawMessage `json:"monitors"`
		Groups   []json.RawMessage `json:"groups"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode: %v; raw=%s", err, raw)
	}
	if !doc.Probe {
		t.Error("probe = false, want true")
	}
	if len(doc.Monitors) != 2 || len(doc.Groups) != 1 {
		t.Fatalf("monitors/groups = %d/%d, want 2/1:\n%s", len(doc.Monitors), len(doc.Groups), raw)
	}

	if got, want := objectKeys(t, doc.Monitors[0]), []string{"detail", "id", "latency_ms", "probed", "result_class", "state"}; !equalStrings(got, want) {
		t.Errorf("monitor keys = %v, want %v", got, want)
	}
	if got, want := objectKeys(t, doc.Groups[0]), []string{
		"available_weight", "children", "degraded_floor", "id", "policy",
		"quorum_threshold", "state", "total_weight", "unknown_weight",
	}; !equalStrings(got, want) {
		t.Errorf("group keys = %v, want %v", got, want)
	}

	var mon struct {
		ID     string `json:"id"`
		State  string `json:"state"`
		Class  string `json:"result_class"`
		Probed bool   `json:"probed"`
	}
	if err := json.Unmarshal(doc.Monitors[1], &mon); err != nil {
		t.Fatalf("decode monitor: %v", err)
	}
	if mon.ID != "beta" || mon.State != "DOWN" || mon.Class != "assertion_failed" || !mon.Probed {
		t.Errorf("beta = %+v, want DOWN/assertion_failed/probed", mon)
	}

	var grp struct {
		ID       string   `json:"id"`
		State    string   `json:"state"`
		Policy   string   `json:"policy"`
		Floor    int      `json:"degraded_floor"`
		Quorum   int      `json:"quorum_threshold"`
		Children []string `json:"children"`
		// The weight sums are always present; a non-weighted group's members
		// each weigh 1 (§6.2).
		AvailableWeight int `json:"available_weight"`
		UnknownWeight   int `json:"unknown_weight"`
		TotalWeight     int `json:"total_weight"`
	}
	if err := json.Unmarshal(doc.Groups[0], &grp); err != nil {
		t.Fatalf("decode group: %v", err)
	}
	if grp.ID != "pair" || grp.Policy != "any" || grp.State != "DEGRADED" {
		t.Errorf("group = %+v, want pair/any/DEGRADED", grp)
	}
	if grp.Floor != 1 || grp.Quorum != 2 {
		t.Errorf("floor/quorum = %d/%d, want 1/2", grp.Floor, grp.Quorum)
	}
	if got := strings.Join(grp.Children, ","); got != "alpha,beta" {
		t.Errorf("children = %q, want %q", got, "alpha,beta")
	}
	// alpha is UP and beta is DOWN, each weighing 1: 1 available, 0 unknown,
	// 2 total.
	if grp.AvailableWeight != 1 || grp.UnknownWeight != 0 || grp.TotalWeight != 2 {
		t.Errorf("weight sums = %d/%d/%d, want 1/0/2 (weight 1 each)",
			grp.AvailableWeight, grp.UnknownWeight, grp.TotalWeight)
	}
}

// TestRisuProbeWeightedGroup pins the WEIGHTED presentation in both formats: a
// weighted verdict is decided by weight, so the text states the weight sums and
// their unit, and the JSON carries the same sums as exact keys (§6.2, §12.1).
func TestRisuProbeWeightedGroup(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
monitors:
  - id: heavy
    type: http
    url: `+server.URL+`/ok
    allow_private: true
  - id: light
    type: http
    url: `+server.URL+`/bad
    allow_private: true
groups:
  - id: stack
    policy: weighted
    quorum_threshold: 3
    degraded_floor: 2
    members: [heavy, light]
    weights:
      heavy: 2
      light: 1
`)

	// heavy (weight 2) is UP and light (weight 1) is DOWN, so the available
	// weight is 2 of 3: below the quorum 3, at the floor 2, hence DEGRADED.
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path}), ExitFailure, h)
	out := h.stdoutText()
	if !strings.Contains(out, "\u03a3w 2/3 available \u00b7 floor 2, quorum 3") {
		t.Errorf("weighted group line is missing the weight sums, floor and quorum:\n%s", out)
	}
	if !strings.Contains(out, "(weight units)") {
		t.Errorf("weighted group line is missing its unit:\n%s", out)
	}

	j := newHarness(t)
	wantExit(t, risu(j.env, []string{"probe", "--config", path, "--format", "json"}), ExitFailure, j)
	raw := j.stdout.Bytes()

	var doc struct {
		Groups []json.RawMessage `json:"groups"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode: %v; raw=%s", err, raw)
	}
	if len(doc.Groups) != 1 {
		t.Fatalf("groups = %d, want 1:\n%s", len(doc.Groups), raw)
	}
	if got, want := objectKeys(t, doc.Groups[0]), []string{
		"available_weight", "children", "degraded_floor", "id", "policy",
		"quorum_threshold", "state", "total_weight", "unknown_weight",
	}; !equalStrings(got, want) {
		t.Errorf("weighted group keys = %v, want %v", got, want)
	}

	var grp struct {
		ID              string   `json:"id"`
		State           string   `json:"state"`
		Policy          string   `json:"policy"`
		Floor           int      `json:"degraded_floor"`
		Quorum          int      `json:"quorum_threshold"`
		Children        []string `json:"children"`
		AvailableWeight int      `json:"available_weight"`
		UnknownWeight   int      `json:"unknown_weight"`
		TotalWeight     int      `json:"total_weight"`
	}
	if err := json.Unmarshal(doc.Groups[0], &grp); err != nil {
		t.Fatalf("decode group: %v", err)
	}
	if grp.ID != "stack" || grp.Policy != "weighted" || grp.State != "DEGRADED" {
		t.Errorf("group = %+v, want stack/weighted/DEGRADED", grp)
	}
	if grp.Floor != 2 || grp.Quorum != 3 {
		t.Errorf("floor/quorum = %d/%d, want 2/3", grp.Floor, grp.Quorum)
	}
	if got := strings.Join(grp.Children, ","); got != "heavy,light" {
		t.Errorf("children = %q, want %q", got, "heavy,light")
	}
	if grp.AvailableWeight != 2 || grp.UnknownWeight != 0 || grp.TotalWeight != 3 {
		t.Errorf("weight sums = %d/%d/%d, want 2/0/3",
			grp.AvailableWeight, grp.UnknownWeight, grp.TotalWeight)
	}
}

// TestRisuProbeNoGroups: --no-groups emits no group entries in either format.
func TestRisuProbeNoGroups(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
monitors:
  - id: alpha
    type: http
    url: `+server.URL+`/ok
    allow_private: true
groups:
  - id: solo
    policy: any
    members: [alpha]
`)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path, "--no-groups"}), ExitOK, h)
	if strings.Contains(h.stdoutText(), "solo") {
		t.Errorf("group appears under --no-groups:\n%s", h.stdoutText())
	}

	j := newHarness(t)
	wantExit(t, risu(j.env, []string{"probe", "--config", path, "--no-groups", "--format", "json"}), ExitOK, j)
	if !strings.Contains(j.stdoutText(), `"groups": []`) {
		t.Errorf("JSON groups = not empty under --no-groups:\n%s", j.stdoutText())
	}
}

// TestRisuProbeConfigError: a configuration the loader rejects is exit 2, with
// the loader's diagnostics printed and nothing probed (§4.2, cli.md).
func TestRisuProbeConfigError(t *testing.T) {
	path := probeConfig(t, `
monitors:
  - id: broken
    type: http
`)
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path}), ExitUsage, h)

	if !strings.Contains(h.stdoutText(), "error") {
		t.Errorf("stdout = %q, want the loader's diagnostics", h.stdoutText())
	}
	if !strings.Contains(h.stderrText(), "not a valid configuration") {
		t.Errorf("stderr = %q, want a message that nothing was probed", h.stderrText())
	}
}

// TestRisuProbeUsageErrors: an unknown format, a stray argument, a malformed
// glob and an unknown flag are usage errors (exit 2).
func TestRisuProbeUsageErrors(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
monitors:
  - id: alpha
    type: http
    url: `+server.URL+`/ok
    allow_private: true
`)
	cases := map[string][]string{
		"unknown format":     {"probe", "--config", path, "--format", "yaml"},
		"stray argument":     {"probe", "--config", path, "extra"},
		"missing flag value": {"probe", "--config", path, "--only"},
		"unknown flag":       {"probe", "--config", path, "--bogus"},
		"malformed glob":     {"probe", "--config", path, "--only", "["},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risu(h.env, args), ExitUsage, h)
			if h.stderrText() == "" {
				t.Error("stderr is empty, want a usage message")
			}
		})
	}
}

// TestRisuProbeInvalidFlagValues: an explicitly provided flag whose value
// cannot be used is a usage error (exit 2). The message names the flag and the
// form it requires, and nothing is probed: stdout stays empty.
func TestRisuProbeInvalidFlagValues(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
monitors:
  - id: alpha
    type: http
    url: `+server.URL+`/ok
    allow_private: true
`)
	cases := map[string]struct {
		args []string
		flag string
	}{
		"negative timeout":     {[]string{"probe", "--config", path, "--timeout", "-1s"}, "--timeout"},
		"zero timeout":         {[]string{"probe", "--config", path, "--timeout", "0s"}, "--timeout"},
		"zero concurrency":     {[]string{"probe", "--config", path, "--concurrency", "0"}, "--concurrency"},
		"negative concurrency": {[]string{"probe", "--config", path, "--concurrency", "-1"}, "--concurrency"},
		"unknown format":       {[]string{"probe", "--config", path, "--format", "yaml"}, "--format"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risu(h.env, tc.args), ExitUsage, h)
			if got := h.stdoutText(); got != "" {
				t.Errorf("stdout = %q, want nothing probed", got)
			}
			if msg := h.stderrText(); !strings.Contains(msg, tc.flag) {
				t.Errorf("stderr = %q, want a message naming %s", msg, tc.flag)
			}
		})
	}
}

// TestRisuProbeValidOverrides: a positive --timeout and a --concurrency of at
// least 1 are accepted and applied, so the fixes above never reject a valid
// override (regression).
func TestRisuProbeValidOverrides(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
monitors:
  - id: alpha
    type: http
    url: `+server.URL+`/ok
    allow_private: true
  - id: beta
    type: http
    url: `+server.URL+`/ok
    allow_private: true
`)
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path, "--timeout", "2s", "--concurrency", "2"}), ExitOK, h)
	if got, want := h.firstLine(t), "risu: probing 2 of 2 monitors (concurrency 2)"; got != want {
		t.Errorf("first line = %q, want %q", got, want)
	}
}

// TestRisuProbeHelp: --help is not a usage error and prints the command's
// synopsis, exactly as the other commands do.
func TestRisuProbeHelp(t *testing.T) {
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--help"}), ExitOK, h)
	if got := h.stdoutText(); got != "" {
		t.Errorf("stdout = %q, want nothing", got)
	}
	if !strings.Contains(h.stderrText(), probeUsage) {
		t.Errorf("stderr = %q, want the usage %q", h.stderrText(), probeUsage)
	}
}

// TestRisuProbeOnlyNoMatchExitsUsage pins Phase 3 action plan 3a: an --only
// glob that matches no monitor is a usage error (exit 2), names the pattern, and
// prints no results table. A deploy gate built on a typo must fail loudly rather
// than probe nothing and exit 0.
func TestRisuProbeOnlyNoMatchExitsUsage(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
monitors:
  - id: alpha
    type: http
    url: `+server.URL+`/ok
    allow_private: true
  - id: beta
    type: http
    url: `+server.URL+`/ok
    allow_private: true
`)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path, "--only", "nomatch-*"}), ExitUsage, h)

	stderr := h.stderrText()
	if !strings.Contains(stderr, "matched no monitors") {
		t.Errorf("stderr = %q, want it to say the pattern matched no monitors", stderr)
	}
	if !strings.Contains(stderr, "nomatch-*") {
		t.Errorf("stderr = %q, want the offending pattern named", stderr)
	}
	if out := h.stdoutText(); strings.Contains(out, "STATE") || strings.Contains(out, probeResultLabel) {
		t.Errorf("stdout = %q, want no results table", out)
	}
}

// TestRisuProbeOnlyDisabledOnlyExitsUsage: a glob that matches only disabled
// monitors probes nothing too, so it is the same usage error (3a). The typo
// hazard is identical: a gate that silently checks nothing is worse than one
// that refuses.
func TestRisuProbeOnlyDisabledOnlyExitsUsage(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
monitors:
  - id: off
    type: http
    url: `+server.URL+`/ok
    allow_private: true
    enabled: false
`)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path, "--only", "off"}), ExitUsage, h)

	stderr := h.stderrText()
	if !strings.Contains(stderr, `probe: --only "off" matched only disabled monitors`) {
		t.Errorf("stderr = %q, want the disabled-only diagnostic", stderr)
	}
	if out := h.stdoutText(); strings.Contains(out, "STATE") || strings.Contains(out, probeResultLabel) {
		t.Errorf("stdout = %q, want no results table", out)
	}
}

// TestRisuProbeLongMonitorIDKeepsColumnsAligned pins Phase 3 action plan 3g for
// the probe table: a monitor id wider than its 16-column cell is ellipsized in
// place, so STATE still starts where the header's STATE starts instead of the
// whole row shifting right.
func TestRisuProbeLongMonitorIDKeepsColumnsAligned(t *testing.T) {
	server := probeServer(t)
	const longID = "probe-monitor-with-a-very-long-identifier"
	path := probeConfig(t, `
monitors:
  - id: `+longID+`
    type: http
    url: `+server.URL+`/ok
    allow_private: true
`)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path}), ExitOK, h)

	var header, row string
	for _, line := range h.lines() {
		if strings.Contains(line, "DETAIL") && strings.Contains(line, "LATENCY") {
			header = line
		}
		if strings.HasPrefix(line, "  probe-monitor") {
			row = line
		}
	}
	if header == "" {
		t.Fatalf("no probe table header:\n%s", h.stdoutText())
	}
	if row == "" {
		t.Fatalf("no probe row for %q:\n%s", longID, h.stdoutText())
	}

	starts := columnStartsInRunes(t, header, "ID", "STATE", "CLASS", "LATENCY", "DETAIL")
	cells := cellsAt(row, starts)
	if cells[1] != "UP" {
		t.Errorf("STATE cell = %q, want %q: the long id shifted the row\nheader=%q\nrow=%q",
			cells[1], "UP", header, row)
	}
	if cells[2] != "ok" {
		t.Errorf("CLASS cell = %q, want %q: columns do not start where the header says\nrow=%q",
			cells[2], "ok", row)
	}
	if !hasEllipsis(cells[0]) {
		t.Errorf("ID cell = %q, want it ellipsized rather than overflowing its column", cells[0])
	}
	if strings.Contains(row, longID) {
		t.Errorf("row carries the full long id, want it truncated:\n%s", row)
	}
}

// TestRisuProbeIsNotAStub: `probe` dispatches to the real command and never
// reports the Phase 2 stub message.
func TestRisuProbeIsNotAStub(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
monitors:
  - id: alpha
    type: http
    url: `+server.URL+`/ok
    allow_private: true
`)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path}), ExitOK, h)
	if strings.Contains(h.stderrText(), "not implemented") {
		t.Errorf("stderr = %q, want the implemented probe, not a stub", h.stderrText())
	}
}

// TestRenderProbeJSONGeneratedAtIsUTC pins the serialization boundary:
// generated_at is always UTC and ends in "Z", whatever location the report
// carries. The production clock reads the wall clock without normalising it —
// .UTC() would strip the monotonic reading a deadline depends on — so the probe
// process on a non-UTC host would otherwise emit a local offset here.
func TestRenderProbeJSONGeneratedAtIsUTC(t *testing.T) {
	zone := time.FixedZone("UTC+2", 2*60*60)
	at := time.Date(2026, 10, 19, 14, 30, 0, 0, zone)

	var out strings.Builder
	renderProbeJSON(&out, probe.Report{GeneratedAt: at})

	var doc struct {
		GeneratedAt string `json:"generated_at"`
	}
	if err := json.Unmarshal([]byte(out.String()), &doc); err != nil {
		t.Fatalf("decode: %v; raw=%s", err, out.String())
	}
	if !strings.HasSuffix(doc.GeneratedAt, "Z") {
		t.Errorf("generated_at = %q, want a UTC instant ending in Z", doc.GeneratedAt)
	}
	got, err := time.Parse(time.RFC3339Nano, doc.GeneratedAt)
	if err != nil {
		t.Fatalf("parse generated_at %q: %v", doc.GeneratedAt, err)
	}
	if !got.Equal(at) {
		t.Errorf("generated_at = %s, want the same instant as %s", got, at)
	}
	if got.Location() != time.UTC {
		t.Errorf("generated_at location = %v, want UTC", got.Location())
	}
}
