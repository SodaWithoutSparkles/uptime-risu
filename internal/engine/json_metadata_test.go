package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// TestHTTPJSONMetadataReachesTheResultsRow is the §5.5 end-to-end check: an
// http monitor with rich_metadata: json carries the extracted object into the
// stored results row, and a metadata key named state does not decide health.
func TestHTTPJSONMetadataReachesTheResultsRow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"state":"down","ok":true,"load":1.5}`)
	}))
	defer srv.Close()

	h := newHarness(t, fmt.Sprintf(`
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    type: http
    url: %s
    allow_private: true
    rich_metadata: json
`, srv.URL))

	// The result row is written before the state is adopted, and this test
	// reads the adopted state: wait for both, or the assertion below races the
	// apply path between RecordCheck and its transition.
	h.waitFor("the JSON metadata check to be recorded", func() bool {
		return h.resultCount() >= 1 && h.monitorState("web") == model.StateUp
	})

	if got := h.monitorState("web"); got != model.StateUp {
		t.Errorf("state = %s, want UP: a metadata key named state must not change health", got)
	}

	stored := resultMetadata(t, h.db, "web")
	if stored == "" {
		t.Fatal("stored metadata is empty; rich_metadata: json must reach the results row")
	}
	var md map[string]any
	if err := json.Unmarshal([]byte(stored), &md); err != nil {
		t.Fatalf("stored metadata is not valid JSON: %v (%q)", err, stored)
	}
	if got := md["state"]; got != "down" {
		t.Errorf("metadata[state] = %#v, want the body's value", got)
	}
	if got := md["ok"]; got != true {
		t.Errorf("metadata[ok] = %#v, want true", got)
	}
	if got := md["load"]; got != 1.5 {
		t.Errorf("metadata[load] = %#v, want 1.5", got)
	}
}

// TestMetadataJSONEnforcesTheByteCap covers the serializer backstop: an
// oversize map is fitted below 8 KiB before it reaches the store, so the
// history API cap cannot be the only enforcement.
func TestMetadataJSONEnforcesTheByteCap(t *testing.T) {
	md := make(map[string]any, 40)
	for i := 0; i < 40; i++ {
		md[fmt.Sprintf("k%02d", i)] = strings.Repeat("x", 512)
	}

	stored := metadataJSON(md)
	if stored == "" {
		t.Fatal("stored metadata is empty; the serializer must keep the values that fit")
	}
	if len(stored) > metadataByteLimit {
		t.Errorf("stored metadata is %d bytes, want at most %d", len(stored), metadataByteLimit)
	}
	if !json.Valid([]byte(stored)) {
		t.Errorf("stored metadata is not valid JSON: %q", stored)
	}
}
