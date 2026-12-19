package engine

import (
	"context"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// TestSnapshotCarriesPublished covers the Phase 6 passthrough: a group's
// `published` flag reaches GroupView exactly like a monitor's, so the API can
// build the anonymous public view from the snapshot alone (§12.1).
func TestSnapshotCarriesPublished(t *testing.T) {
	eng := newSweepHarness(t, `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: a
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    published: true
  - id: b
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true

groups:
  - id: public
    policy: all
    members: [a]
    published: true
  - id: private
    policy: all
    members: [b]
`)

	snap, err := eng.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	monitors := map[string]bool{}
	for _, m := range snap.Monitors {
		monitors[m.ID] = m.Published
	}
	if !monitors["a"] {
		t.Error("monitor a Published = false, want true")
	}
	if monitors["b"] {
		t.Error("monitor b Published = true, want the false default")
	}

	groups := map[string]bool{}
	for _, g := range snap.Groups {
		groups[g.ID] = g.Published
	}
	if !groups["public"] {
		t.Error("group public Published = false, want true")
	}
	if groups["private"] {
		t.Error("group private Published = true, want the false default")
	}

	// The flag is a projection concern only: it must not alter evaluation.
	for _, g := range snap.Groups {
		if g.ID == "public" && g.State != model.StateUnknown {
			t.Errorf("public group state = %s, want UNKNOWN: published must not change evaluation", g.State)
		}
	}
}
