package engine

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// testWarning builds a retained diagnostic with the shape the loader reports.
func testWarning(id, message string) config.Diagnostic {
	return config.Diagnostic{
		ID:       id,
		Severity: config.SeverityWarning,
		Resource: "web",
		Path:     "monitors[0]",
		Message:  message,
	}
}

// newWarningsEngine builds an engine whose configuration already carries
// warnings, before Run can observe anything. It returns the store so a test can
// force the rejected-reload path.
func newWarningsEngine(t *testing.T, yaml string, warnings []config.Diagnostic) (*Engine, *store.DB) {
	t.Helper()
	cfg := writeConfig(t, yaml)
	cfg.Warnings = warnings
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	eng, err := New(cfg, db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng, db
}

// TestWarningsReturnsActiveConfigWarnings pins that the engine surfaces the
// generation's retained warnings: that list is what GET /api/v1/warnings serves
// (§4.3).
func TestWarningsReturnsActiveConfigWarnings(t *testing.T) {
	want := []config.Diagnostic{
		testWarning(config.WarnExecMissingDependency, "not found in PATH: /opt/risu/checks/nag.sh"),
		{ID: config.WarnStaleLongUnknownWindow, Severity: config.SeverityWarning, Path: "monitors[1]", Message: "25h", Suppressed: true, Resource: "audit"},
	}
	eng, _ := newWarningsEngine(t, webOnlyYAML(), want)

	if got := eng.Warnings(); !slices.Equal(got, want) {
		t.Errorf("Warnings() = %+v, want %+v", got, want)
	}
}

// TestWarningsReturnsACopy: the API layer may not mutate the generation's list
// through the accessor.
func TestWarningsReturnsACopy(t *testing.T) {
	eng, _ := newWarningsEngine(t, webOnlyYAML(), []config.Diagnostic{
		testWarning(config.WarnExecMissingDependency, "not found in PATH: ping"),
	})

	got := eng.Warnings()
	got[0].Message = "mutated"
	got = append(got, testWarning(config.WarnPushIntervalNotSet, "injected"))

	if again := eng.Warnings(); len(again) != 1 || again[0].Message != "not found in PATH: ping" {
		t.Errorf("Warnings() = %+v, want the engine's original list (mutating the result changed state)", again)
	}
}

// TestWarningsAreNilWithoutAnActiveConfiguration: the accessor is nil-safe, so
// a partially built engine cannot panic a diagnostics handler.
func TestWarningsAreNilWithoutAnActiveConfiguration(t *testing.T) {
	if got := (&Engine{}).Warnings(); got != nil {
		t.Errorf("Warnings() = %+v, want nil for an engine without a configuration", got)
	}
}

// TestReconfigureSwapsWarningsOnPresentationChange: a rename applies and both
// reload kinds must carry the new generation's warnings. Warnings are not part
// of either fingerprint, so the rename is what makes the reload apply.
func TestReconfigureSwapsWarningsOnPresentationChange(t *testing.T) {
	eng, _ := newWarningsEngine(t, webOnlyYAML(), []config.Diagnostic{
		testWarning(config.WarnExecMissingDependency, "old"),
	})

	reloaded := writeConfig(t, webOnlyYAML())
	reloaded.Risu.Name = "renamed-probe"
	reloaded.Warnings = []config.Diagnostic{
		testWarning(config.WarnExecMissingDependency, "new"),
		testWarning(config.WarnICMPUnknownDialect, "also new"),
	}
	applied, err := eng.Reconfigure(context.Background(), reloaded)
	if err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if !applied {
		t.Fatal("Reconfigure did not apply the rename")
	}
	if got := eng.Warnings(); !slices.Equal(got, reloaded.Warnings) {
		t.Errorf("Warnings() = %+v, want the reloaded list %+v", got, reloaded.Warnings)
	}
}

// TestReconfigureSwapsWarningsOnSemanticChange covers the other applied-reload
// path: a new group is semantic, and the warnings still swap with the
// configuration.
func TestReconfigureSwapsWarningsOnSemanticChange(t *testing.T) {
	eng, _ := newWarningsEngine(t, webOnlyYAML(), []config.Diagnostic{
		testWarning(config.WarnExecMissingDependency, "old"),
	})

	reloaded := writeConfig(t, webGroupYAML("web"))
	reloaded.Warnings = []config.Diagnostic{
		testWarning(config.WarnPushIntervalNotSet, "new"),
	}
	applied, err := eng.Reconfigure(context.Background(), reloaded)
	if err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if !applied {
		t.Fatal("Reconfigure did not apply the semantic change")
	}
	if got := eng.Warnings(); !slices.Equal(got, reloaded.Warnings) {
		t.Errorf("Warnings() = %+v, want the reloaded list %+v", got, reloaded.Warnings)
	}
}

// TestRejectedReloadKeepsWarnings: a store failure leaves the last-known-good
// configuration — warnings included — in place, exactly like every other piece
// of runtime state (D-REL).
func TestRejectedReloadKeepsWarnings(t *testing.T) {
	old := []config.Diagnostic{testWarning(config.WarnExecMissingDependency, "old")}
	eng, db := newWarningsEngine(t, webOnlyYAML(), old)

	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	rejected := writeConfig(t, webGroupYAML("web"))
	rejected.Warnings = []config.Diagnostic{testWarning(config.WarnICMPUnknownDialect, "new")}

	applied, err := eng.Reconfigure(context.Background(), rejected)
	if err == nil {
		t.Fatal("Reconfigure with a closed store returned nil error")
	}
	if applied {
		t.Error("Reconfigure reported applied after a failed store write")
	}
	if got := eng.Warnings(); !slices.Equal(got, old) {
		t.Errorf("Warnings() = %+v, want the old list %+v", got, old)
	}
}
