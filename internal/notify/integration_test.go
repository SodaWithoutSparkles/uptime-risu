package notify

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// TestIncidentToWebhookEndToEnd wires the real store, the incident Manager and
// the Dispatcher together and drives one failure period through to a webhook
// (§9.1–§9.4). It is the unit-level integration proof: no browser, no daemon.
//
// It asserts the two invariants the lifecycle exists for — incident+job are
// durable before delivery, and silence suppresses delivery only — plus the
// recording of the real incident id in the durable payload (§9.3).
func TestIncidentToWebhookEndToEnd(t *testing.T) {
	ctx := context.Background()
	// The real webhook is bounded by the absolute send deadline, which is a
	// wall-clock instant: anchor the fake clock at the real one (and keep the
	// test running ahead of it, never behind) so context.WithDeadline sees a
	// future instant. All assertions below are relative to this base.
	base := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
	clk := clock.NewFake(base)

	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var (
		mu     sync.Mutex
		bodies []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		Risu: config.Risu{Name: "edge-1"},
		Notifications: &config.Notifications{
			CoalesceWindow:  10 * time.Second,
			RateLimit:       10,
			RateLimitWindow: time.Minute,
			MaxAttempts:     3,
			RetryDelay:      time.Second,
			Incidents: config.IncidentRules{
				Monitors: true, Groups: true, Unknown: true,
			},
			Destinations: []*config.Destination{{
				ID: "hooks", Type: config.DestinationTypeWebhook, URL: srv.URL,
				Timeout: 5 * time.Second, MaxAttempts: 3, RetryDelay: time.Second,
				AllowPrivate: true,
			}},
		},
		MonitorByID: map[string]*config.Monitor{
			"api": {ID: "api", Name: "Public API"},
		},
	}

	log := slog.New(slog.DiscardHandler)
	manager := NewManager(cfg, db, clk, log)
	dispatcher := NewDispatcher(cfg, db, clk, log)

	at := base.Add(time.Minute)
	clk.SetWall(at)
	manager.RecordTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor, ResourceID: "api",
		FromState: model.StateUp, ToState: model.StateDown,
		At: at, Cause: model.CauseCheck,
	}, model.ResultUnreachable, "connection refused 10.0.0.9:5432")

	incident, ok, err := db.OpenIncidentFor(ctx, model.KindMonitor, "api")
	if err != nil || !ok {
		t.Fatalf("OpenIncidentFor = (%v, %v, %v), want an open incident", incident, ok, err)
	}
	if incident.Class != "target_unreachable" || incident.ResultClass != model.ResultUnreachable {
		t.Errorf("incident = %+v, want class target_unreachable from result_class unreachable", incident)
	}

	jobs, err := db.PendingJobs(ctx, at, 10)
	if err != nil {
		t.Fatalf("PendingJobs: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("pending jobs = %d, want 1 (persisted before delivery, §9.3)", len(jobs))
	}
	var stored payloadEvent
	if err := json.Unmarshal([]byte(jobs[0].Payload), &stored); err != nil {
		t.Fatalf("decode stored payload: %v", err)
	}
	if stored.IncidentID != incident.ID {
		t.Errorf("stored payload incident_id = %d, want %d (the durable row must agree)",
			stored.IncidentID, incident.ID)
	}

	// Pre-window: the D28 coalescing delay holds the job until it has been
	// queued for the whole window, even though the incident and job already
	// exist.
	tickAt(t, dispatcher, at.Add(10*time.Second-time.Nanosecond))
	if got := deliveredBodies(t, &mu, bodies); len(got) != 0 {
		t.Fatalf("webhook deliveries before the window = %d, want 0", len(got))
	}
	if pending, err := db.PendingJobs(ctx, at.Add(time.Hour), 10); err != nil || len(pending) != 1 {
		t.Fatalf("pending jobs before the window = %d (%v), want 1", len(pending), err)
	}

	tickAt(t, dispatcher, at.Add(10*time.Second))
	got := deliveredBodies(t, &mu, bodies)
	if len(got) != 1 {
		t.Fatalf("webhook deliveries = %d, want 1 after the open tick", len(got))
	}
	var delivered payloadEvent
	if err := json.Unmarshal([]byte(got[0]), &delivered); err != nil {
		t.Fatalf("decode delivered payload: %v", err)
	}
	if delivered.Event != "opened" || delivered.NewState != string(model.StateDown) {
		t.Errorf("delivered payload = %+v, want opened DOWN", delivered)
	}
	if delivered.IncidentID != incident.ID {
		t.Errorf("delivered incident_id = %d, want %d", delivered.IncidentID, incident.ID)
	}
	if delivered.Resource.Name != "Public API" || delivered.Probe.ID != "edge-1" {
		t.Errorf("delivered resource/probe = %q/%q, want Public API/edge-1",
			delivered.Resource.Name, delivered.Probe.ID)
	}
	if pending, err := db.PendingJobs(ctx, at.Add(time.Hour), 10); err != nil || len(pending) != 0 {
		t.Errorf("pending jobs after delivery = %v (%v), want none", pending, err)
	}

	// Recovery closes the incident and queues the resolved event.
	recoveredAt := at.Add(2 * time.Minute)
	clk.SetWall(recoveredAt)
	manager.RecordTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor, ResourceID: "api",
		FromState: model.StateDown, ToState: model.StateUp,
		At: recoveredAt, Cause: model.CauseCheck,
	}, model.ResultOK, "")

	if _, ok, err := db.OpenIncidentFor(ctx, model.KindMonitor, "api"); err != nil || ok {
		t.Errorf("open incident after recovery = (%v, %v), want none", ok, err)
	}
	closed, err := db.IncidentByID(ctx, incident.ID)
	if err != nil || closed.ResolvedAt.IsZero() {
		t.Fatalf("resolved incident = %+v (%v), want a resolved_at", closed, err)
	}
	// The resolved job has its own coalescing window, so a tick at its creation
	// time leaves it queued; the delivery happens once the window has elapsed.
	tickAt(t, dispatcher, recoveredAt)
	got = deliveredBodies(t, &mu, bodies)
	if len(got) != 1 {
		t.Fatalf("webhook deliveries before the resolved window = %d, want 1", len(got))
	}
	if pending, err := db.PendingJobs(ctx, recoveredAt.Add(time.Hour), 10); err != nil || len(pending) != 1 {
		t.Fatalf("pending resolved jobs before the window = %d (%v), want 1", len(pending), err)
	}
	tickAt(t, dispatcher, recoveredAt.Add(10*time.Second))
	got = deliveredBodies(t, &mu, bodies)
	if len(got) != 2 {
		t.Fatalf("webhook deliveries = %d, want 2 after recovery", len(got))
	}
	if err := json.Unmarshal([]byte(got[1]), &delivered); err != nil {
		t.Fatalf("decode resolved payload: %v", err)
	}
	if delivered.Event != "resolved" || delivered.NewState != string(model.StateUp) {
		t.Errorf("resolved payload = %+v, want resolved UP", delivered)
	}

	// Silence invariant (§9.1, §14.2): a silenced failure still opens an
	// incident and records a job; only the delivery is suppressed.
	silencedAt := at.Add(3 * time.Minute)
	if _, err := db.CreateSilence(ctx, store.Silence{
		ResourceKind: model.KindMonitor, ResourceID: "api",
		Until: silencedAt.Add(time.Hour), Reason: "maintenance",
	}); err != nil {
		t.Fatalf("CreateSilence: %v", err)
	}
	manager.RecordTransition(ctx, model.Transition{
		ResourceKind: model.KindMonitor, ResourceID: "api",
		FromState: model.StateUp, ToState: model.StateDown,
		At: silencedAt, Cause: model.CauseCheck,
	}, model.ResultConfigError, "missing dependency")

	if _, ok, err := db.OpenIncidentFor(ctx, model.KindMonitor, "api"); err != nil || !ok {
		t.Fatalf("silenced open incident = (%v, %v), want an incident despite the silence", ok, err)
	}
	tickAt(t, dispatcher, silencedAt)
	got = deliveredBodies(t, &mu, bodies)
	if len(got) != 2 {
		t.Errorf("webhook deliveries = %d, want still 2: silence must suppress delivery only", len(got))
	}
}

// deliveredBodies copies the recorded webhook bodies under the test's lock.
func deliveredBodies(t *testing.T, mu *sync.Mutex, bodies []string) []string {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	return append([]string(nil), bodies...)
}
