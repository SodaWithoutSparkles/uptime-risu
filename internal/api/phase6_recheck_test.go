package api

// Targeted re-verification of the Phase 6 fix round (tester). These tests
// deliberately reproduce the exact counterexamples: an invisible silence older
// than a full listing window, and an already-open SSE stream across a role/grant
// narrowing, a secret rotation and a credential removal. They use the real
// store and the real authz.Resolver behind authz.Swapper.

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// TestPhase6RecheckDeleteSilenceBeyondListingWindow is the exact defect
// counterexample: 1001 newer visible silences fill (and overflow) the store's
// 1000-row listing cap, and the invisible silence is older than every one of
// them. If delete inferred visibility from a bounded listing, the older row
// would look absent. It must instead be read by id: 404 with the row intact.
// An older visible row must still delete.
func TestPhase6RecheckDeleteSilenceBeyondListingWindow(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "recheck.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	// 1001 newer visible silences. The store's list cap is 1000, so anything
	// older than these falls outside a single listing page.
	for i := 0; i < 1001; i++ {
		if _, err := db.CreateSilence(ctx, store.Silence{
			ResourceKind: model.KindMonitor, ResourceID: "visible-a",
			CreatedAt: pv6Base, Until: pv6Base.Add(time.Hour), Reason: "newer",
		}); err != nil {
			t.Fatalf("create newer visible silence %d: %v", i, err)
		}
	}
	invisible, err := db.CreateSilence(ctx, store.Silence{
		ResourceKind: model.KindMonitor, ResourceID: "invisible-b",
		CreatedAt: pv6Base.Add(-2 * time.Hour), Until: pv6Base.Add(time.Hour), Reason: "invisible-old",
	})
	if err != nil {
		t.Fatalf("create older invisible silence: %v", err)
	}
	visible, err := db.CreateSilence(ctx, store.Silence{
		ResourceKind: model.KindMonitor, ResourceID: "visible-a",
		CreatedAt: pv6Base.Add(-3 * time.Hour), Until: pv6Base.Add(time.Hour), Reason: "visible-old",
	})
	if err != nil {
		t.Fatalf("create older visible silence: %v", err)
	}

	res := pv6Resolver([]authz.Credential{{Name: "op", Role: authz.RoleOperator, Secret: "op-token",
		Grants: []authz.Grant{{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "visible-a"}}}},
		func(model.ResourceKind, string) []authz.ResourceRef { return nil }, nil)
	srv := New(Deps{
		Provider:   &pv6Provider{snap: engine.Snapshot{GeneratedAt: pv6Base}},
		Authorizer: res, Authenticator: res, Access: res,
		Incidents: db, Silences: db, Log: discardLogger(),
	})
	srv.now = func() time.Time { return pv6Base }

	// Prove the older rows really are outside the listing window: a 1000-limit
	// listing returns only newer visible rows.
	status, raw, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/alerts/silences?limit=1000", "op-token", "")
	if status != http.StatusOK {
		t.Fatalf("silence list = %d; body=%s", status, raw)
	}
	var listing silenceListDocument
	if err := json.Unmarshal(raw, &listing); err != nil {
		t.Fatalf("decode silence list: %v", err)
	}
	if len(listing.Silences) != 1000 {
		t.Fatalf("silence listing = %d rows, want the 1000-row cap", len(listing.Silences))
	}
	for _, si := range listing.Silences {
		if si.ID == invisible || si.ID == visible {
			t.Fatalf("older silence %d unexpectedly inside the listing window", si.ID)
		}
	}

	// Invisible older row: 404, and still present in the store.
	if status, body, _ := pv6Do(t, srv, http.MethodDelete, "/api/v1/alerts/silences/"+itoa(invisible), "op-token", ""); status != http.StatusNotFound {
		t.Errorf("delete invisible silence beyond the listing window = %d, want 404; body=%q", status, body)
	}
	if row, err := db.SilenceByID(ctx, invisible); err != nil {
		t.Fatalf("read invisible silence: %v", err)
	} else if row == nil {
		t.Fatal("invisible silence was deleted despite the 404")
	}

	// Visible older row: still deletes, and the row is gone.
	if status, body, _ := pv6Do(t, srv, http.MethodDelete, "/api/v1/alerts/silences/"+itoa(visible), "op-token", ""); status != http.StatusNoContent {
		t.Errorf("delete older visible silence = %d, want 204; body=%q", status, body)
	}
	if row, err := db.SilenceByID(ctx, visible); err != nil {
		t.Fatalf("read visible silence: %v", err)
	} else if row != nil {
		t.Error("visible silence still exists after a 204")
	}
}

// TestPhase6RecheckSSERevocationHonesty pins the three swap behaviours on one
// already-open stream against a real Resolver behind Swapper:
//   - narrowing the same credential's role+grants keeps the stream open and
//     stops delivery of resources that became unauthorized;
//   - a secret rotation alone keeps the stream open (same principal; it is not
//     a revocation under §11.6);
//   - removing the credential closes the stream within one heartbeat with no
//     further events.
func TestPhase6RecheckSSERevocationHonesty(t *testing.T) {
	children := func(kind model.ResourceKind, id string) []authz.ResourceRef {
		if kind == model.KindGroup && id == "g" {
			return []authz.ResourceRef{
				{Kind: model.KindMonitor, ID: "db-a"},
				{Kind: model.KindMonitor, ID: "db-b"},
			}
		}
		return nil
	}
	res := pv6Resolver([]authz.Credential{{Name: "alice", Role: authz.RoleOperator, Secret: "alice-token",
		Grants: []authz.Grant{{Type: authz.GrantGroup, ID: "g"}}}}, children, nil)
	sw := authz.NewSwapper(res)
	b := bus.New()
	srv := New(Deps{
		Provider:   &pv6Provider{snap: engine.Snapshot{GeneratedAt: pv6Base}},
		Authorizer: sw, Authenticator: sw, Access: sw,
		Bus: b, Transitions: &fakeTransitions{}, Log: discardLogger(),
	})
	srv.heartbeat = 20 * time.Millisecond

	_, frames := pv6OpenStream(t, srv, "/api/v1/events?access_token=alice-token", nil)

	b.Publish(bus.Event{ID: 10, Kind: model.KindMonitor, ResourceID: "db-a",
		From: model.StateUp, To: model.StateDown, At: pv6Base, Cause: model.CauseCheck})
	if got := nextEventFrame(t, frames); got.id != "10" {
		t.Fatalf("initial delivered id = %q, want 10", got.id)
	}

	// (b) Same credential ID, narrower role (operator → viewer) and narrower
	// grants (group g → monitor db-b). The stream must stay open; db-a events
	// must no longer be delivered and db-b events must be.
	narrowed := pv6Resolver([]authz.Credential{{Name: "alice", Role: authz.RoleViewer, Secret: "alice-token",
		Grants: []authz.Grant{{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "db-b"}}}}, children, nil)
	sw.Swap(narrowed)
	time.Sleep(80 * time.Millisecond) // let a heartbeat refresh the scope
	b.Publish(bus.Event{ID: 11, Kind: model.KindMonitor, ResourceID: "db-a",
		From: model.StateUp, To: model.StateDown, At: pv6Base, Cause: model.CauseCheck})
	b.Publish(bus.Event{ID: 12, Kind: model.KindMonitor, ResourceID: "db-b",
		From: model.StateUp, To: model.StateDown, At: pv6Base, Cause: model.CauseCheck})
	got, closed := pv6EventsIn(t, frames, 200*time.Millisecond)
	if closed {
		t.Fatal("stream closed on a same-ID role/grant narrowing")
	}
	if len(got) != 1 || got[0].id != "12" {
		t.Errorf("after narrowing delivered %v, want only id 12 (id 11 is now unauthorized)", sseIDs(got))
	}

	// (c) Same ID and role, rotated secret. Revalidate finds the credential by
	// ID, so this is not a revocation; the stream is expected to stay open.
	rotated := pv6Resolver([]authz.Credential{{Name: "alice", Role: authz.RoleViewer, Secret: "rotated-token",
		Grants: []authz.Grant{{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "db-b"}}}}, children, nil)
	sw.Swap(rotated)
	time.Sleep(80 * time.Millisecond)
	b.Publish(bus.Event{ID: 13, Kind: model.KindMonitor, ResourceID: "db-b",
		From: model.StateUp, To: model.StateDown, At: pv6Base, Cause: model.CauseCheck})
	got, closed = pv6EventsIn(t, frames, 200*time.Millisecond)
	if closed {
		t.Error("stream closed on a same-principal secret rotation")
	}
	if len(got) != 1 || got[0].id != "13" {
		t.Errorf("after secret rotation delivered %v, want id 13 (established streams are not re-authenticated)", sseIDs(got))
	}
	// The rotation is real: the old secret no longer authenticates, the new one
	// does.
	if status, _, _ := pv6Do(t, srv, http.MethodGet, "/api/v1/events", "alice-token", ""); status != http.StatusUnauthorized {
		t.Errorf("old secret after rotation = %d, want 401", status)
	}
	if status, _ := pv6StatusOnly(t, srv, http.MethodGet, "/api/v1/events", map[string]string{
		"Authorization": "Bearer rotated-token",
	}); status != http.StatusOK {
		t.Errorf("rotated secret = %d, want 200", status)
	}

	// (a) Credential removed entirely. The next heartbeat fails Revalidate and
	// the stream closes, delivering nothing further.
	sw.Swap(pv6Resolver(nil, children, nil))
	start := time.Now()
	after, closed := pv6EventsIn(t, frames, 300*time.Millisecond)
	if !closed {
		t.Fatal("stream did not close within one heartbeat after the credential was removed")
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Errorf("stream closed after %s, want within a 20ms heartbeat", elapsed)
	}
	if len(after) != 0 {
		t.Errorf("delivered %v after credential removal, want no further events", sseIDs(after))
	}
	b.Publish(bus.Event{ID: 14, Kind: model.KindMonitor, ResourceID: "db-b",
		From: model.StateUp, To: model.StateDown, At: pv6Base, Cause: model.CauseCheck})
	if late, closedLate := pv6EventsIn(t, frames, 50*time.Millisecond); closedLate && len(late) == 0 {
		// expected: closed and silent
	} else {
		t.Errorf("stream after revocation: closed=%v events=%v, want closed with no events", closedLate, sseIDs(late))
	}
}
