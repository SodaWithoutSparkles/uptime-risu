// Integration coverage for the Phase 1 API slice: the real store, the real
// engine and the real handler, exercised through httptest. The package is
// engine_test so the test can import both engine and api without an import
// cycle; nothing is faked except the Authorizer and the clock.
package engine_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/api"
	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// permissiveAuthorizer grants every permission. The production daemon wires
// authz.DenyAll (D25); this test is about the document the handler serves, so
// it supplies the Authorizer the handler contract allows.
type permissiveAuthorizer struct{}

func (permissiveAuthorizer) Authorize(context.Context, authz.Principal, authz.Permission, authz.ResourceRef) error {
	return nil
}

func assertKeys(t *testing.T, what string, obj map[string]json.RawMessage, want ...string) {
	t.Helper()
	for _, key := range want {
		if _, ok := obj[key]; !ok {
			t.Errorf("%s is missing key %q", what, key)
		}
	}
	if len(obj) == len(want) {
		return
	}
	got := make([]string, 0, len(obj))
	for key := range obj {
		got = append(got, key)
	}
	sort.Strings(got)
	t.Errorf("%s has keys %v, want exactly %v", what, got, want)
}

// TestStateEndpointServesTheEngineSnapshot covers §10.2 and §16 Phase 1: a real
// store and a real engine back GET /api/v1/state, and the documented keys carry
// the values the engine actually holds — including degraded_children and
// next_check_at, which must come from the engine rather than a stub provider.
func TestStateEndpointServesTheEngineSnapshot(t *testing.T) {
	cfg, diags := config.Load(filepath.Join("testdata", "phase1.yaml"), config.Options{})
	for _, d := range diags.Errors {
		t.Errorf("fixture configuration error: %s: %s", d.Path, d.Message)
	}
	if cfg == nil {
		t.Fatalf("fixture configuration did not load: %+v", diags)
	}

	clk := clock.NewFake(time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC))
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	log := slog.New(slog.DiscardHandler)
	b := bus.New()
	eng, err := engine.New(cfg, db, b, clk, log)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	// The history and event routes are wired to the real store here as well:
	// store.DB satisfying api.HistoryReader and api.TransitionReader is part of
	// the Phase 3 contract, and the engine test is where the real wiring is
	// compiled and exercised.
	srv := api.New(api.Deps{
		Provider:      eng,
		Authorizer:    permissiveAuthorizer{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		Bus:           b,
		Transitions:   db,
		History:       db,
		Config:        cfg,
		Log:           log,
	})
	httpServer := httptest.NewServer(srv.Router())
	t.Cleanup(httpServer.Close)

	resp, err := http.Get(httpServer.URL + "/api/v1/state")
	if err != nil {
		t.Fatalf("GET /api/v1/state: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/state = %d, want 200", resp.StatusCode)
	}

	var doc struct {
		Probe       map[string]json.RawMessage   `json:"probe"`
		GeneratedAt string                       `json:"generated_at"`
		Monitors    []map[string]json.RawMessage `json:"monitors"`
		Groups      []map[string]json.RawMessage `json:"groups"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatalf("decode state document: %v", err)
	}

	// D17: the document names the probe from the configuration the engine was
	// built with, so the panel has a stable key for its client-side store.
	assertKeys(t, "probe", doc.Probe, "id", "name", "overdue_grace_ms")
	var probeID string
	if err := json.Unmarshal(doc.Probe["id"], &probeID); err != nil {
		t.Fatalf("decode probe id: %v", err)
	}
	if probeID != cfg.Risu.Name {
		t.Errorf("probe.id = %q, want the configured %q", probeID, cfg.Risu.Name)
	}

	// The expected document is the engine's own snapshot. Comparing against it,
	// rather than against literals, is what proves the endpoint reads the
	// engine and not a fixture provider.
	snap, err := eng.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("engine.Snapshot: %v", err)
	}
	if len(doc.Monitors) != len(snap.Monitors) || len(doc.Groups) != len(snap.Groups) {
		t.Fatalf("document has %d monitors/%d groups, engine has %d/%d",
			len(doc.Monitors), len(doc.Groups), len(snap.Monitors), len(snap.Groups))
	}

	if want := store.FormatTime(snap.GeneratedAt); doc.GeneratedAt != want {
		t.Errorf("generated_at = %q, want the engine's %q", doc.GeneratedAt, want)
	}

	monitor := doc.Monitors[0]
	assertKeys(t, "monitor", monitor,
		"id", "name", "state", "result_class", "last_check_at", "next_check_at",
		"latency_ms", "error", "scheduler_lag_ms", "enabled", "published",
		"type", "interval_ms", "max_age_ms")

	// Phase 3 (§10.2): the declared type and the effective cadence travel with
	// the monitor, and they are the engine snapshot's values.
	var monitorType string
	var intervalMS, maxAgeMS int64
	if err := json.Unmarshal(monitor["type"], &monitorType); err != nil {
		t.Fatalf("decode monitor type: %v", err)
	}
	if err := json.Unmarshal(monitor["interval_ms"], &intervalMS); err != nil {
		t.Fatalf("decode interval_ms: %v", err)
	}
	if err := json.Unmarshal(monitor["max_age_ms"], &maxAgeMS); err != nil {
		t.Fatalf("decode max_age_ms: %v", err)
	}
	if want := string(snap.Monitors[0].Type); monitorType != want {
		t.Errorf("type = %q, want the engine's %q", monitorType, want)
	}
	if want := snap.Monitors[0].Interval.Milliseconds(); intervalMS != want {
		t.Errorf("interval_ms = %d, want the engine's %d", intervalMS, want)
	}
	if want := snap.Monitors[0].MaxAge.Milliseconds(); maxAgeMS != want {
		t.Errorf("max_age_ms = %d, want the engine's %d", maxAgeMS, want)
	}

	var id, state string
	if err := json.Unmarshal(monitor["id"], &id); err != nil {
		t.Fatalf("decode monitor id: %v", err)
	}
	if err := json.Unmarshal(monitor["state"], &state); err != nil {
		t.Fatalf("decode monitor state: %v", err)
	}
	if id != snap.Monitors[0].ID || state != string(snap.Monitors[0].State) {
		t.Errorf("monitor id/state = %s/%s, want the engine's %s/%s",
			id, state, snap.Monitors[0].ID, snap.Monitors[0].State)
	}

	// next_check_at is the engine's schedule, not a placeholder: the Phase 1
	// monitor is schedulable, so boot makes it due immediately and the field is
	// a real timestamp equal to the engine's.
	var nextCheckAt *string
	if err := json.Unmarshal(monitor["next_check_at"], &nextCheckAt); err != nil {
		t.Fatalf("decode next_check_at: %v", err)
	}
	if snap.Monitors[0].NextCheckAt.IsZero() {
		t.Fatal("engine snapshot has no next_check_at for a schedulable monitor")
	}
	if nextCheckAt == nil {
		t.Fatal("next_check_at is null, want the engine's scheduled time")
	}
	if want := store.FormatTime(snap.Monitors[0].NextCheckAt); *nextCheckAt != want {
		t.Errorf("next_check_at = %q, want the engine's %q", *nextCheckAt, want)
	}

	group := doc.Groups[0]
	assertKeys(t, "group", group,
		"id", "name", "state", "policy", "tolerate_degraded", "degraded_floor",
		"degraded_children", "quorum_threshold", "up_children", "down_children",
		"unknown_children", "config_generation", "children", "published",
		"withheld_children", "weights", "available_weight", "unknown_weight",
		"total_weight", "weights_complete")

	var degradedChildren int
	if err := json.Unmarshal(group["degraded_children"], &degradedChildren); err != nil {
		t.Fatalf("decode degraded_children: %v", err)
	}
	if degradedChildren != snap.Groups[0].DegradedChildren {
		t.Errorf("degraded_children = %d, want the engine's %d",
			degradedChildren, snap.Groups[0].DegradedChildren)
	}

	// §12.1: the counts and the derived threshold describe the same children
	// the engine evaluated. The fixture's group is ALL over one monitor that
	// has never been checked, so its threshold is the derived n and its child
	// is UNKNOWN.
	var quorum, unknownChildren int
	if err := json.Unmarshal(group["quorum_threshold"], &quorum); err != nil {
		t.Fatalf("decode quorum_threshold: %v", err)
	}
	if err := json.Unmarshal(group["unknown_children"], &unknownChildren); err != nil {
		t.Fatalf("decode unknown_children: %v", err)
	}
	if want := len(snap.Groups[0].Children); quorum != want {
		t.Errorf("quorum_threshold = %d, want the derived %d", quorum, want)
	}
	if want := len(snap.Groups[0].Children); unknownChildren != want {
		t.Errorf("unknown_children = %d, want %d (no check has run for the fixture monitor)", unknownChildren, want)
	}

	var generation int64
	if err := json.Unmarshal(group["config_generation"], &generation); err != nil {
		t.Fatalf("decode config_generation: %v", err)
	}
	if generation != snap.Groups[0].ConfigGeneration || generation != 1 {
		t.Errorf("config_generation = %d, want %d (the generation the engine seeded)",
			generation, snap.Groups[0].ConfigGeneration)
	}
}
