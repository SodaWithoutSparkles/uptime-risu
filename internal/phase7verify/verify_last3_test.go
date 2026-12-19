package phase7verify

// Independent re-verification of the three Phase 7 fixes. These tests build the
// configurations through the shared loader and drive the public engine, store,
// notify and API APIs; they do not call the fix round's own helpers.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/api"
	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/history"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/notify"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

func verifyNotifConfig(destID, serverURL, memberB string) string {
	group := "  - id: g\n    policy: all\n    members: [a, b]\n"
	monitors := fmt.Sprintf(`monitors:
  - id: a
    type: http
    url: %s
    allow_private: true
    interval: 1s
    timeout: 1s
    failure_threshold: 1
  - id: b
    type: http
    url: %s
    allow_private: true
    interval: 1s
    timeout: 1s
    failure_threshold: 1
`, serverURL+"/a", serverURL+"/b")
	if memberB == "" {
		// The reload removes b from the group but keeps the monitor definition.
		group = "  - id: g\n    policy: all\n    members: [a]\n"
	}
	return `risu:
  name: verify
defaults:
  interval: 1s
  timeout: 1s
` + monitors + `groups:
` + group + `
notifications:
  coalesce_window: 1s
  destinations:
    - id: ` + destID + `
      type: webhook
      url: ` + serverURL + "/" + destID + `
`
}

type queuedJob struct {
	Destination string
	Event       string
	Payload     string
}

func allJobs(t *testing.T, db *store.DB) []queuedJob {
	t.Helper()
	rows, err := db.ReadDB().QueryContext(context.Background(),
		`SELECT destination, event, payload FROM notification_jobs ORDER BY id`)
	if err != nil {
		t.Fatalf("read notification jobs: %v", err)
	}
	defer rows.Close()
	var out []queuedJob
	for rows.Next() {
		var j queuedJob
		if err := rows.Scan(&j.Destination, &j.Event, &j.Payload); err != nil {
			t.Fatalf("scan job: %v", err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

type jobResource struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type jobDoc struct {
	Event    string      `json:"event"`
	Resource jobResource `json:"resource"`
}

func decodeJob(t *testing.T, payload string) jobDoc {
	t.Helper()
	var doc jobDoc
	if err := json.Unmarshal([]byte(payload), &doc); err != nil {
		t.Fatalf("decode job payload %q: %v", payload, err)
	}
	return doc
}

// TestVerifyGroupPassUsesNewManager mirrors the runtime's reload order for the
// case the ordering fix targets: membership and destination change in one
// Apply, and the group verdict changes during Reconfigure's group pass. The
// manager installed BEFORE Reconfigure must record the group transition, so the
// durable job names the new destination.
func TestVerifyGroupPassUsesNewManager(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a":
			w.WriteHeader(http.StatusOK)
		case "/b":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	db := openVerifyStore(t)
	clk := clock.Real()
	cfg1 := writeConfig(t, verifyNotifConfig("old", srv.URL, "b"))

	eng, err := engine.New(cfg1, db, bus.New(), clk, discardLogger())
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	eng.SetTransitionSink(notify.NewManager(cfg1, db, clk, discardLogger()))

	cancel, done := runEngine(t, eng)
	defer func() { cancel(); <-done }()

	// b can take the ALL group down before a has finished its first check.
	waitFor(t, "group g DOWN with a UP", func() bool {
		snap, err := eng.Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.Groups) != 1 || snap.Groups[0].State != model.StateDown {
			return false
		}
		for _, m := range snap.Monitors {
			if m.ID == "a" {
				return m.State == model.StateUp
			}
		}
		return false
	})

	// The reload: new destination, b removed from the group. Install the new
	// manager first, exactly as daemonRuntime.Apply step 1 does, then run the
	// group pass inside Reconfigure.
	cfg2 := writeConfig(t, verifyNotifConfig("hooks", srv.URL, ""))
	eng.SetTransitionSink(notify.NewManager(cfg2, db, clk, discardLogger()))
	applied, err := eng.Reconfigure(ctx, cfg2)
	if err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if !applied {
		t.Fatal("membership reload applied=false, want true")
	}

	// The group goes UP during the group pass; its job must name the new
	// destination. No *resolved* g job may name the removed one.
	resolvedCount := 0
	for _, j := range allJobs(t, db) {
		doc := decodeJob(t, j.Payload)
		if doc.Resource.ID != "g" || doc.Event != "resolved" {
			continue
		}
		resolvedCount++
		if j.Destination != "hooks" {
			t.Errorf("group resolved job destination = %q, want hooks: the group pass must use the new manager",
				j.Destination)
		}
	}
	if resolvedCount == 0 {
		t.Fatal("no resolved group notification job after the membership reload")
	}
	if gen := configGeneration(t, db); gen != 2 {
		t.Errorf("config_generation after the membership reload = %d, want 2", gen)
	}
}

// TestVerifyRenameRefreshesQueuedPayload installs a manager built from the
// renamed configuration before a presentation-only Reconfigure, then commits a
// transition. The durable payload must carry the new name and the generation
// must not move.
func TestVerifyRenameRefreshesQueuedPayload(t *testing.T) {
	ctx := context.Background()
	db := openVerifyStore(t)
	clk := clock.Real()
	yaml := func(name string) string {
		return `risu:
  name: verify
defaults:
  interval: 1h
  timeout: 1s
monitors:
  - id: m
    name: ` + name + `
    type: http
    url: http://127.0.0.1:1/
    failure_threshold: 1
notifications:
  destinations:
    - id: hooks
      type: webhook
      url: http://127.0.0.1:1/hook
`
	}
	cfg1 := writeConfig(t, yaml("Original"))
	eng, err := engine.New(cfg1, db, bus.New(), clk, discardLogger())
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	eng.SetTransitionSink(notify.NewManager(cfg1, db, clk, discardLogger()))

	cfg2 := writeConfig(t, yaml("Renamed"))
	eng.SetTransitionSink(notify.NewManager(cfg2, db, clk, discardLogger()))
	if applied, err := eng.Reconfigure(ctx, cfg2); err != nil || !applied {
		t.Fatalf("rename Reconfigure = (%v, %v), want (true, nil)", applied, err)
	}
	if gen := configGeneration(t, db); gen != 1 {
		t.Fatalf("generation after rename = %d, want 1", gen)
	}

	cancel, done := runEngine(t, eng)
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, j := range allJobs(t, db) {
			doc := decodeJob(t, j.Payload)
			if doc.Resource.ID != "m" || doc.Event != "opened" {
				continue
			}
			if doc.Resource.Name != "Renamed" {
				t.Fatalf("queued payload resource.name = %q, want Renamed", doc.Resource.Name)
			}
			if gen := configGeneration(t, db); gen != 1 {
				t.Errorf("generation after the rename transition = %d, want 1", gen)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no opened job for m")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestVerifyProbeRenameAppliesNoBump: risu.name is presentation only. The
// reload applies and the state document shows the new probe, with no
// generation movement; a following semantic change bumps exactly once.
func TestVerifyProbeRenameAppliesNoBump(t *testing.T) {
	ctx := context.Background()
	db := openVerifyStore(t)
	yaml := func(probe, url string) string {
		return `risu:
  name: ` + probe + `
defaults:
  interval: 1h
  timeout: 1s
monitors:
  - id: m
    type: http
    url: ` + url + `
`
	}
	cfg1 := writeConfig(t, yaml("one", "http://127.0.0.1:1/"))
	eng, err := engine.New(cfg1, db, bus.New(), clock.Real(), discardLogger())
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	cfg2 := writeConfig(t, yaml("two", "http://127.0.0.1:1/"))
	applied, err := eng.Reconfigure(ctx, cfg2)
	if err != nil || !applied {
		t.Fatalf("probe rename Reconfigure = (%v, %v), want (true, nil)", applied, err)
	}
	if gen := configGeneration(t, db); gen != 1 {
		t.Fatalf("generation after probe rename = %d, want 1", gen)
	}

	apiServer := api.New(api.Deps{
		Provider:      eng,
		Authorizer:    authz.AllowAll{},
		Authenticator: authz.AllowAll{},
		Access:        fixedScope{scope: authz.Scope{All: true}},
		Config:        cfg2,
		Log:           discardLogger(),
	})
	code, body := get(t, apiServer.Handler(), "/api/v1/state")
	if code != http.StatusOK {
		t.Fatalf("state after probe rename = %d, want 200; body=%s", code, body)
	}
	var doc struct {
		Probe struct {
			Name string `json:"name"`
		} `json:"probe"`
	}
	decodeJSON(t, body, &doc)
	if doc.Probe.Name != "two" {
		t.Errorf("state probe.name = %q, want two", doc.Probe.Name)
	}

	cfg3 := writeConfig(t, yaml("two", "http://127.0.0.1:2/"))
	applied, err = eng.Reconfigure(ctx, cfg3)
	if err != nil || !applied {
		t.Fatalf("semantic Reconfigure = (%v, %v), want (true, nil)", applied, err)
	}
	if gen := configGeneration(t, db); gen != 2 {
		t.Errorf("generation after one semantic change = %d, want exactly 2", gen)
	}
}

// TestVerifyFailedReconfigureKeepsRuntime: a store failure during Reconfigure
// leaves the last-known-good runtime and generation in place.
func TestVerifyFailedReconfigureKeepsRuntime(t *testing.T) {
	ctx := context.Background()
	db := openVerifyStore(t)
	yaml := func(name, url string) string {
		return `risu:
  name: verify
defaults:
  interval: 1h
  timeout: 1s
monitors:
  - id: m
    name: ` + name + `
    type: http
    url: ` + url + `
`
	}
	cfg1 := writeConfig(t, yaml("Old", "http://127.0.0.1:1/"))
	eng, err := engine.New(cfg1, db, bus.New(), clock.Real(), discardLogger())
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	cfg2 := writeConfig(t, yaml("New", "http://127.0.0.1:2/"))
	if _, err := eng.Reconfigure(ctx, cfg2); err == nil {
		t.Fatal("Reconfigure on a closed store = nil error, want a persistence failure")
	}
	snap, err := eng.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot after failed Reconfigure: %v", err)
	}
	if len(snap.Monitors) != 1 || snap.Monitors[0].Name != "Old" {
		t.Errorf("snapshot after failed Reconfigure = %+v, want the old monitor", snap.Monitors)
	}
}

// TestVerifyPruneAnchorUsesHistoryOrder seeds an out-of-order transition: id 3
// carries an OLDER timestamp than id 2. The preserved anchor must be the row
// LastTransitionBefore selects (at DESC, id DESC), not the highest id, and the
// retained window must reconstruct identically before and after the prune.
func TestVerifyPruneAnchorUsesHistoryOrder(t *testing.T) {
	ctx := context.Background()
	db := openVerifyStore(t)
	cutoff := at(10 * time.Hour)
	window := historyWindow(cutoff)

	applyTransition(t, db, model.KindMonitor, "a", "", model.StateUp, at(1*time.Hour))               // id 1, older
	applyTransition(t, db, model.KindMonitor, "a", model.StateUp, model.StateDown, at(3*time.Hour))  // id 2, anchor
	applyTransition(t, db, model.KindMonitor, "a", model.StateDown, model.StateUp, at(2*time.Hour))  // id 3, older at
	applyTransition(t, db, model.KindMonitor, "a", model.StateUp, model.StateDown, at(11*time.Hour)) // id 4, in window

	prevBefore, err := db.LastTransitionBefore(ctx, model.KindMonitor, "a", cutoff)
	if err != nil {
		t.Fatalf("LastTransitionBefore before prune: %v", err)
	}
	if prevBefore == nil || !prevBefore.At.Equal(at(3*time.Hour)) || prevBefore.ToState != model.StateDown {
		t.Fatalf("LastTransitionBefore before prune = %+v, want DOWN at 3h (id 2)", prevBefore)
	}
	rowsBefore, err := db.TransitionsBetween(ctx, model.KindMonitor, "a", cutoff, window.To, 100)
	if err != nil {
		t.Fatalf("TransitionsBetween before prune: %v", err)
	}
	summaryBefore := historySummary(prevBefore, rowsBefore, window)

	rep, err := db.Prune(ctx, store.PrunePolicy{TransitionsBefore: cutoff})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if rep.Transitions != 2 {
		t.Errorf("pruned transitions = %d, want 2 (id 1 and id 3; id 2 is the anchor)", rep.Transitions)
	}
	var ids []int64
	rows, err := db.ReadDB().QueryContext(ctx, `SELECT id FROM transitions WHERE resource_id = 'a' ORDER BY id`)
	if err != nil {
		t.Fatalf("read ids: %v", err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan id: %v", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) != 2 || ids[0] != 2 || ids[1] != 4 {
		t.Errorf("remaining ids = %v, want [2 4]: the anchor history uses plus the in-window row", ids)
	}

	prevAfter, err := db.LastTransitionBefore(ctx, model.KindMonitor, "a", cutoff)
	if err != nil {
		t.Fatalf("LastTransitionBefore after prune: %v", err)
	}
	rowsAfter, err := db.TransitionsBetween(ctx, model.KindMonitor, "a", cutoff, window.To, 100)
	if err != nil {
		t.Fatalf("TransitionsBetween after prune: %v", err)
	}
	summaryAfter := historySummary(prevAfter, rowsAfter, window)
	if summaryAfter.CoveredSeconds != summaryBefore.CoveredSeconds ||
		summaryAfter.MaxObservationGapSeconds != summaryBefore.MaxObservationGapSeconds {
		t.Errorf("retained-window summary after prune = %+v, want %+v", summaryAfter, summaryBefore)
	}
	if fmt.Sprint(summaryAfter.Intervals) != fmt.Sprint(summaryBefore.Intervals) {
		t.Errorf("retained-window intervals after prune = %v, want %v",
			summaryAfter.Intervals, summaryBefore.Intervals)
	}
}

func historyWindow(cutoff time.Time) history.Window {
	return history.Window{From: cutoff, To: cutoff.Add(4 * time.Hour)}
}

func historySummary(prev *model.Transition, rows []model.Transition, w history.Window) history.Summary {
	return history.FromTransitions(prev, rows, nil, w)
}
