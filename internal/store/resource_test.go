package store

import (
	"context"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// 1. An empty transition log has no resources: the answer is an empty list, not
// an error and not a stray zero value.
func TestResourceIDsEmpty(t *testing.T) {
	db := openTempDB(t)

	got, err := db.ResourceIDs(context.Background())
	if err != nil {
		t.Fatalf("ResourceIDs: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("ResourceIDs on empty DB = %+v, want none", got)
	}
}

// 2. Resources are distinct across repeated transitions, both kinds are
// reported, and the order is (kind, id) — not insertion order.
func TestResourceIDsDistinctAndOrdered(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	at := time.Date(2026, 10, 20, 6, 0, 0, 0, time.UTC)

	appendTransition := func(kind model.ResourceKind, id string, i int) {
		t.Helper()
		if _, err := db.ApplyTransition(ctx, model.Transition{
			ResourceKind: kind,
			ResourceID:   id,
			ToState:      model.StateUp,
			At:           at.Add(time.Duration(i) * time.Minute),
			Cause:        model.CauseCheck,
		}); err != nil {
			t.Fatalf("ApplyTransition(%s %s): %v", kind, id, err)
		}
	}

	// Deliberately out of order, with each resource appearing more than once.
	appendTransition(model.KindMonitor, "web", 0)
	appendTransition(model.KindGroup, "core", 1)
	appendTransition(model.KindMonitor, "api", 2)
	appendTransition(model.KindMonitor, "web", 3)
	appendTransition(model.KindGroup, "core", 4)

	got, err := db.ResourceIDs(ctx)
	if err != nil {
		t.Fatalf("ResourceIDs: %v", err)
	}
	want := []model.ResourceRef{
		{Kind: model.KindGroup, ID: "core"},
		{Kind: model.KindMonitor, ID: "api"},
		{Kind: model.KindMonitor, ID: "web"},
	}
	if len(got) != len(want) {
		t.Fatalf("ResourceIDs = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("ResourceIDs[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}
