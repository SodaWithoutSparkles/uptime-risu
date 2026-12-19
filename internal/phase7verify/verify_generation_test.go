package phase7verify

import (
	"context"
	"strconv"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
)

func verifyEngineConfig(name, url string, published bool, threshold int) string {
	yaml := `
risu:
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
	if published {
		yaml += "    published: true\n"
	}
	if threshold > 0 {
		yaml += "    failure_threshold: " + strconv.Itoa(threshold) + "\n"
	}
	return yaml
}

func monitorView(t *testing.T, eng *engine.Engine) engine.MonitorView {
	t.Helper()
	snap, err := eng.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	for _, m := range snap.Monitors {
		if m.ID == "m" {
			return m
		}
	}
	t.Fatalf("monitor m missing from snapshot")
	return engine.MonitorView{}
}

// TestVerifyGenerationRules covers D-REL/§6.6: presentation-only changes apply
// without moving config_generation; semantic changes move it exactly once; a
// no-op moves nothing.
func TestVerifyGenerationRules(t *testing.T) {
	ctx := context.Background()
	db := openVerifyStore(t)
	clk := clock.Real()
	cfg1 := writeConfig(t, verifyEngineConfig("one", "http://127.0.0.1:1/", false, 0))
	eng, err := engine.New(cfg1, db, bus.New(), clk, discardLogger())
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	if got := configGeneration(t, db); got != 1 {
		t.Fatalf("initial generation = %d, want 1", got)
	}

	// No-op: a freshly loaded but identical configuration.
	applied, err := eng.Reconfigure(ctx, writeConfig(t, verifyEngineConfig("one", "http://127.0.0.1:1/", false, 0)))
	if err != nil {
		t.Fatalf("no-op Reconfigure: %v", err)
	}
	if applied {
		t.Error("identical reload applied=true, want false")
	}
	if got := configGeneration(t, db); got != 1 {
		t.Errorf("generation after no-op = %d, want 1", got)
	}

	// Rename only.
	applied, err = eng.Reconfigure(ctx, writeConfig(t, verifyEngineConfig("two", "http://127.0.0.1:1/", false, 0)))
	if err != nil {
		t.Fatalf("rename Reconfigure: %v", err)
	}
	if !applied {
		t.Error("rename reload applied=false, want true")
	}
	if got := configGeneration(t, db); got != 1 {
		t.Errorf("generation after rename = %d, want 1", got)
	}
	if got := monitorView(t, eng).Name; got != "two" {
		t.Errorf("snapshot name after rename = %q, want two", got)
	}

	// Published only.
	applied, err = eng.Reconfigure(ctx, writeConfig(t, verifyEngineConfig("two", "http://127.0.0.1:1/", true, 0)))
	if err != nil {
		t.Fatalf("published Reconfigure: %v", err)
	}
	if !applied {
		t.Error("published reload applied=false, want true")
	}
	if got := configGeneration(t, db); got != 1 {
		t.Errorf("generation after published = %d, want 1", got)
	}
	if !monitorView(t, eng).Published {
		t.Error("snapshot published flag was not applied")
	}

	// URL change: exactly one bump.
	applied, err = eng.Reconfigure(ctx, writeConfig(t, verifyEngineConfig("two", "http://127.0.0.1:2/", true, 0)))
	if err != nil {
		t.Fatalf("URL Reconfigure: %v", err)
	}
	if !applied {
		t.Error("URL reload applied=false, want true")
	}
	if got := configGeneration(t, db); got != 2 {
		t.Errorf("generation after URL change = %d, want 2", got)
	}

	// Threshold-only change: exactly one more bump.
	applied, err = eng.Reconfigure(ctx, writeConfig(t, verifyEngineConfig("two", "http://127.0.0.1:2/", true, 3)))
	if err != nil {
		t.Fatalf("threshold Reconfigure: %v", err)
	}
	if !applied {
		t.Error("threshold reload applied=false, want true")
	}
	if got := configGeneration(t, db); got != 3 {
		t.Errorf("generation after threshold change = %d, want 3", got)
	}
}

// TestVerifyRestartPresentationDriftDoesNotBump: the stored fingerprint is
// semantic, so a restart after only a rename/published change keeps the
// generation while the snapshot shows the new presentation.
func TestVerifyRestartPresentationDriftDoesNotBump(t *testing.T) {
	db := openVerifyStore(t)
	clk := clock.Real()
	if _, err := engine.New(
		writeConfig(t, verifyEngineConfig("one", "http://127.0.0.1:1/", false, 0)),
		db, bus.New(), clk, discardLogger()); err != nil {
		t.Fatalf("first engine.New: %v", err)
	}
	if got := configGeneration(t, db); got != 1 {
		t.Fatalf("generation after first boot = %d, want 1", got)
	}

	drifted := writeConfig(t, verifyEngineConfig("two", "http://127.0.0.1:1/", true, 0))
	eng, err := engine.New(drifted, db, bus.New(), clock.Real(), discardLogger())
	if err != nil {
		t.Fatalf("restart engine.New: %v", err)
	}
	if got := configGeneration(t, db); got != 1 {
		t.Errorf("generation after presentation-only restart = %d, want 1", got)
	}
	view := monitorView(t, eng)
	if view.Name != "two" || !view.Published {
		t.Errorf("snapshot after restart = name %q published %v, want two/true", view.Name, view.Published)
	}
}
