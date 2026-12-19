package cli

// Final Phase 5 verification of `risu probe` presentation (tester): the text
// form must state the WEIGHTED sums and their unit, the JSON form must carry
// the three sums with the same values, and non-WEIGHTED groups keep their
// count-based text line.

import (
	"encoding/json"
	"strings"
	"testing"
)

type p5FinalProbeGroup struct {
	ID              string   `json:"id"`
	State           string   `json:"state"`
	Policy          string   `json:"policy"`
	DegradedFloor   int      `json:"degraded_floor"`
	QuorumThreshold int      `json:"quorum_threshold"`
	Children        []string `json:"children"`
	AvailableWeight int      `json:"available_weight"`
	UnknownWeight   int      `json:"unknown_weight"`
	TotalWeight     int      `json:"total_weight"`
}

func p5FinalProbeGroups(t *testing.T, raw []byte) map[string]p5FinalProbeGroup {
	t.Helper()
	var doc struct {
		Groups []p5FinalProbeGroup `json:"groups"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode probe JSON: %v; raw=%s", err, raw)
	}
	out := make(map[string]p5FinalProbeGroup, len(doc.Groups))
	for _, g := range doc.Groups {
		out[g.ID] = g
	}
	return out
}

// p5FinalLine returns the text line whose first field is id.
func p5FinalLine(t *testing.T, text, id string) string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == id {
			return line
		}
	}
	t.Fatalf("no text line for %q in:\n%s", id, text)
	return ""
}

func TestP5FinalProbeTextAndJSONWeightedSums(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
risu:
  concurrency: 2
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
  - id: weighted
    policy: weighted
    quorum_threshold: 4
    degraded_floor: 2
    members: [alpha, beta]
    weights:
      alpha: 3
      beta: 2
  - id: pair
    policy: any
    members: [alpha, beta]
`)

	// Text: alpha (weight 3) is UP and beta (weight 2) is DOWN, so the weighted
	// group has 3/5 available and is DEGRADED at floor 2.
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path}), ExitFailure, h)
	text := h.stdoutText()

	weightedLine := p5FinalLine(t, text, "weighted")
	if !strings.Contains(weightedLine, "\u03a3w 3/5 available \u00b7 floor 2, quorum 4 (weight units)") {
		t.Errorf("weighted text line = %q, want the weight sums, floor, quorum and unit", weightedLine)
	}

	// A non-weighted group keeps the child-count text and must not acquire the
	// weighted presentation.
	pairLine := p5FinalLine(t, text, "pair")
	if !strings.Contains(pairLine, "1 of 2 UP \u00b7 floor 1, quorum 2") {
		t.Errorf("non-weighted text line = %q, want the count-based line", pairLine)
	}
	if strings.Contains(pairLine, "\u03a3w") || strings.Contains(pairLine, "weight units") {
		t.Errorf("non-weighted text line = %q, must not claim weight units", pairLine)
	}

	// JSON: exact sums on the weighted group, and the additive fields on the
	// non-weighted group still describe its unit weights.
	j := newHarness(t)
	wantExit(t, risu(j.env, []string{"probe", "--config", path, "--format", "json"}), ExitFailure, j)
	groups := p5FinalProbeGroups(t, j.stdout.Bytes())

	w, ok := groups["weighted"]
	if !ok {
		t.Fatalf("weighted group missing from JSON: %s", j.stdoutText())
	}
	if w.State != "DEGRADED" || w.Policy != "weighted" || w.DegradedFloor != 2 || w.QuorumThreshold != 4 {
		t.Errorf("weighted JSON = %+v, want DEGRADED weighted floor 2 quorum 4", w)
	}
	if w.AvailableWeight != 3 || w.UnknownWeight != 0 || w.TotalWeight != 5 {
		t.Errorf("weighted JSON sums = {avail:%d unknown:%d total:%d}, want {3 0 5}",
			w.AvailableWeight, w.UnknownWeight, w.TotalWeight)
	}
	if got := strings.Join(w.Children, ","); got != "alpha,beta" {
		t.Errorf("weighted children = %q, want alpha,beta", got)
	}

	p, ok := groups["pair"]
	if !ok {
		t.Fatalf("pair group missing from JSON: %s", j.stdoutText())
	}
	if p.AvailableWeight != 1 || p.UnknownWeight != 0 || p.TotalWeight != 2 {
		t.Errorf("non-weighted JSON unit sums = {avail:%d unknown:%d total:%d}, want {1 0 2}",
			p.AvailableWeight, p.UnknownWeight, p.TotalWeight)
	}
}

// TestP5FinalProbeJSONUnknownWeight checks the one sum the all-probed run above
// cannot exercise: children filtered out by --only are UNKNOWN, so their weight
// must appear in unknown_weight and in total_weight, not in available_weight.
func TestP5FinalProbeJSONUnknownWeight(t *testing.T) {
	server := probeServer(t)
	path := probeConfig(t, `
risu:
  concurrency: 2
monitors:
  - id: alpha
    type: http
    url: `+server.URL+`/ok
    allow_private: true
  - id: beta
    type: http
    url: `+server.URL+`/ok
    allow_private: true
  - id: gamma
    type: http
    url: `+server.URL+`/ok
    allow_private: true
groups:
  - id: weighted
    policy: weighted
    quorum_threshold: 4
    degraded_floor: 2
    members: [alpha, beta, gamma]
    weights:
      alpha: 3
      beta: 2
      gamma: 1
`)

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"probe", "--config", path, "--only", "alpha"}), ExitOK, h)
	line := p5FinalLine(t, h.stdoutText(), "weighted")
	if !strings.Contains(line, "\u03a3w 3/6 available") {
		t.Errorf("weighted text line with unprobed children = %q, want \u03a3w 3/6 available", line)
	}

	j := newHarness(t)
	wantExit(t, risu(j.env, []string{"probe", "--config", path, "--only", "alpha", "--format", "json"}), ExitOK, j)
	w := p5FinalProbeGroups(t, j.stdout.Bytes())["weighted"]
	if w.AvailableWeight != 3 || w.UnknownWeight != 3 || w.TotalWeight != 6 {
		t.Errorf("weighted JSON sums = {avail:%d unknown:%d total:%d}, want {3 3 6}",
			w.AvailableWeight, w.UnknownWeight, w.TotalWeight)
	}
	if w.State != "UNKNOWN" {
		t.Errorf("weighted state = %s, want UNKNOWN (3 available + 3 unknown reaches T=4 only with the unknown)", w.State)
	}
}
