package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// TestRisuConfigValidateClean: a configuration with no diagnostics exits 0 and
// prints cli.md's summary line followed by nothing else.
func TestRisuConfigValidateClean(t *testing.T) {
	h := newHarness(t)

	wantExit(t, risu(h.env, []string{"config", "validate", "--config", fixture(t, "clean.yaml")}), ExitOK, h)

	want := "risu: 2 monitors, 1 group, 0 notification routes\n"
	if got := h.stdoutText(); got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

// TestRisuConfigValidateNotificationRoutes pins the documented route count:
// the text summary reports the number of declared destinations, and the JSON
// `counts.routes` key carries the same number (§9.2, cli.md "risu config
// validate").
func TestRisuConfigValidateNotificationRoutes(t *testing.T) {
	h := newHarness(t)
	path := fixture(t, "notifications.yaml")

	wantExit(t, risu(h.env, []string{"config", "validate", "--config", path}), ExitOK, h)
	if got, want := h.stdoutText(), "risu: 2 monitors, 1 group, 2 notification routes\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}

	jsonHarness := newHarness(t)
	wantExit(t, risu(jsonHarness.env, []string{"config", "validate", "--config", path, "--format", "json"}), ExitOK, jsonHarness)
	var report struct {
		Valid  bool `json:"valid"`
		Counts struct {
			Routes int `json:"routes"`
		} `json:"counts"`
	}
	if err := json.Unmarshal(jsonHarness.stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode: %v; raw=%s", err, jsonHarness.stdoutText())
	}
	if !report.Valid {
		t.Error("valid = false, want true")
	}
	if got := report.Counts.Routes; got != 2 {
		t.Errorf("counts.routes = %d, want 2", got)
	}
}

// TestRisuConfigValidateStructuralError: an error rejects the configuration and
// exits 1, while the counts stay reportable (§4.2, cli.md example).
func TestRisuConfigValidateStructuralError(t *testing.T) {
	h := newHarness(t)

	wantExit(t, risu(h.env, []string{"config", "validate", "--config", fixture(t, "structural-error.yaml")}), ExitFailure, h)

	lines := h.lines()
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want a summary line and 1 error:\n%s", len(lines), h.stdoutText())
	}
	if lines[0] != "risu: 1 monitor, 1 group, 0 notification routes" {
		t.Errorf("summary = %q, want %q", lines[0], "risu: 1 monitor, 1 group, 0 notification routes")
	}
	// cli.md's location form, with the stable finding in the message.
	if !strings.HasPrefix(lines[1], "  error   groups[0] (edge): members: ") {
		t.Errorf("error line = %q, want cli.md's \"groups[0] (edge): members: ...\" shape", lines[1])
	}
	if !strings.Contains(lines[1], `unknown member "edge-typo"`) {
		t.Errorf("error line = %q, want it to name the offending member", lines[1])
	}
}

// TestRisuConfigValidateWarningsOnly: warnings accept the configuration, so the
// exit code is 0 — that is the distinction cli.md's worked example makes when
// it exits 0 with four warnings (§4.3).
func TestRisuConfigValidateWarningsOnly(t *testing.T) {
	h := newHarness(t)

	wantExit(t, risu(h.env, []string{"config", "validate", "--config", fixture(t, "warnings.yaml")}), ExitOK, h)

	lines := h.lines()
	if len(lines) != 6 {
		t.Fatalf("got %d lines, want a summary line and 5 warnings:\n%s", len(lines), h.stdoutText())
	}
	if lines[0] != "risu: 3 monitors, 2 groups, 0 notification routes" {
		t.Errorf("summary = %q, want %q", lines[0], "risu: 3 monitors, 2 groups, 0 notification routes")
	}
	checks := []struct{ line, prefix string }{
		{lines[1], "  warning monitors[0] (slow): stale.max_age_below_runtime ("},
		{lines[2], "  warning monitors[1] (weekly-audit): stale.long_unknown_window ("},
		{lines[3], "  warning monitors[2] (nag): exec.missing_dependency (not found in PATH: /nonexistent/risu-cli-test/nag.sh)"},
		{lines[4], "  warning groups[0] (db-cluster): quorum.no_redundancy_headroom ("},
		{lines[5], "  warning groups[1] (solo): any.no_failover_headroom ("},
	}
	for _, check := range checks {
		if !strings.HasPrefix(check.line, check.prefix) {
			t.Errorf("line = %q, want prefix %q", check.line, check.prefix)
		}
	}
	if !strings.HasSuffix(lines[2], " [suppressed]") {
		t.Errorf("suppressed warning = %q, want a [suppressed] marker", lines[2])
	}
}

// TestRisuConfigValidateStrict: --strict makes a warning fail the pre-deploy
// hook, still with exit code 1 and the same diagnostics (cli.md).
func TestRisuConfigValidateStrict(t *testing.T) {
	h := newHarness(t)
	path := fixture(t, "warnings.yaml")

	strict := newHarness(t)
	wantExit(t, risu(strict.env, []string{"config", "validate", "--config", path, "--strict"}), ExitFailure, strict)

	wantExit(t, risu(h.env, []string{"config", "validate", "--config", path}), ExitOK, h)
	if strict.stdoutText() != h.stdoutText() {
		t.Errorf("--strict changed the diagnostics:\n without: %q\n    with: %q", h.stdoutText(), strict.stdoutText())
	}

	// A clean configuration stays 0 under --strict.
	clean := newHarness(t)
	wantExit(t, risu(clean.env, []string{"config", "validate", "--config", fixture(t, "clean.yaml"), "--strict"}), ExitOK, clean)
}

// TestRisuConfigValidateJSONClean pins the exact document shape cli.md fixes:
// valid, counts, errors, warnings — with empty lists rather than null.
func TestRisuConfigValidateJSONClean(t *testing.T) {
	h := newHarness(t)

	wantExit(t, risu(h.env, []string{"config", "validate", "--config", fixture(t, "clean.yaml"), "--format", "json"}), ExitOK, h)

	raw := h.stdout.Bytes()
	if got, want := objectKeys(t, raw), []string{"counts", "errors", "valid", "warnings"}; !equalStrings(got, want) {
		t.Errorf("top-level keys = %v, want %v", got, want)
	}
	if !strings.Contains(string(raw), `"errors": []`) || !strings.Contains(string(raw), `"warnings": []`) {
		t.Errorf("empty lists must be [], not null; got:\n%s", raw)
	}

	// cli.md fixes the counts shape: monitors, groups and routes. This fixture
	// declares no destinations, so routes is present and zero (§9.2).
	var doc struct {
		Counts json.RawMessage `json:"counts"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode counts: %v; raw=%s", err, raw)
	}
	if got, want := objectKeys(t, doc.Counts), []string{"groups", "monitors", "routes"}; !equalStrings(got, want) {
		t.Errorf("counts keys = %v, want %v", got, want)
	}

	var report struct {
		Valid  bool `json:"valid"`
		Counts struct {
			Monitors int `json:"monitors"`
			Groups   int `json:"groups"`
			Routes   int `json:"routes"`
		} `json:"counts"`
		Errors   []json.RawMessage `json:"errors"`
		Warnings []json.RawMessage `json:"warnings"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode: %v; raw=%s", err, raw)
	}
	if !report.Valid {
		t.Error("valid = false, want true for a configuration with no structural error")
	}
	if report.Counts.Monitors != 2 || report.Counts.Groups != 1 {
		t.Errorf("counts = %+v, want {2 monitors, 1 group}", report.Counts)
	}
	// This fixture declares no notification destinations (§9.2).
	if report.Counts.Routes != 0 {
		t.Errorf("counts.routes = %d, want 0 for a fixture with no destinations", report.Counts.Routes)
	}
	if len(report.Errors) != 0 || len(report.Warnings) != 0 {
		t.Errorf("errors/warnings = %d/%d, want none", len(report.Errors), len(report.Warnings))
	}
}

// TestRisuConfigValidateJSONStructuralError pins the JSON error case: valid is
// still accompanied by the counts, so CI can report what the configuration
// declared even when it was rejected (cli.md example).
func TestRisuConfigValidateJSONStructuralError(t *testing.T) {
	h := newHarness(t)

	wantExit(t, risu(h.env, []string{"config", "validate", "--config", fixture(t, "structural-error.yaml"), "--format", "json"}), ExitFailure, h)

	raw := h.stdout.Bytes()
	var report struct {
		Valid  bool `json:"valid"`
		Counts struct {
			Monitors int `json:"monitors"`
			Groups   int `json:"groups"`
			Routes   int `json:"routes"`
		} `json:"counts"`
		Errors   []json.RawMessage `json:"errors"`
		Warnings []json.RawMessage `json:"warnings"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decode: %v; raw=%s", err, raw)
	}
	if report.Valid {
		t.Error("valid = true, want false for a structural error")
	}
	if report.Counts.Monitors != 1 || report.Counts.Groups != 1 {
		t.Errorf("counts = %+v, want {1 monitor, 1 group}", report.Counts)
	}
	if report.Counts.Routes != 0 {
		t.Errorf("counts.routes = %d, want 0 for a fixture with no destinations", report.Counts.Routes)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("got %d errors, want 1:\n%s", len(report.Errors), raw)
	}
	// The three original fields stay, and the location is added: this finding
	// was pinned to a source file, so `file` and `line` are present.
	if got, want := objectKeys(t, report.Errors[0]), []string{"file", "id", "line", "message", "path"}; !equalStrings(got, want) {
		t.Errorf("error keys = %v, want %v", got, want)
	}

	var errEntry struct {
		ID      string `json:"id"`
		Path    string `json:"path"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(report.Errors[0], &errEntry); err != nil {
		t.Fatalf("decode error entry: %v", err)
	}
	if errEntry.ID != config.ErrGroupUnknownMember {
		t.Errorf("id = %q, want %q", errEntry.ID, config.ErrGroupUnknownMember)
	}
	if errEntry.Path != "groups[0].members" {
		t.Errorf("path = %q, want %q", errEntry.Path, "groups[0].members")
	}
	if !strings.Contains(errEntry.Message, "edge-typo") {
		t.Errorf("message = %q, want it to name the offending member", errEntry.Message)
	}
}

// TestRisuConfigValidateJSONWarnings pins the warning entries of the stable
// shape: id, resource, suppressed — with stable identifiers taken from
// internal/config, which is the single source for them (§4.3).
func TestRisuConfigValidateJSONWarnings(t *testing.T) {
	h := newHarness(t)

	wantExit(t, risu(h.env, []string{"config", "validate", "--config", fixture(t, "warnings.yaml"), "--format", "json"}), ExitOK, h)

	var report struct {
		Valid    bool              `json:"valid"`
		Warnings []json.RawMessage `json:"warnings"`
	}
	if err := json.Unmarshal(h.stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode: %v; raw=%s", err, h.stdoutText())
	}
	if !report.Valid {
		t.Error("valid = false, want true: warnings accept the configuration")
	}

	want := []struct {
		ID         string
		Resource   string
		Suppressed bool
	}{
		{config.WarnStaleMaxAgeBelowRuntime, "slow", false},
		{config.WarnStaleLongUnknownWindow, "weekly-audit", true},
		{config.WarnExecMissingDependency, "nag", false},
		{config.WarnQuorumNoRedundancy, "db-cluster", false},
		{config.WarnAnyNoFailoverHeadroom, "solo", false},
	}
	if len(report.Warnings) != len(want) {
		t.Fatalf("got %d warnings, want %d:\n%s", len(report.Warnings), len(want), h.stdoutText())
	}
	for i, wantEntry := range want {
		if got, wantKeys := objectKeys(t, report.Warnings[i]), []string{"id", "resource", "suppressed"}; !equalStrings(got, wantKeys) {
			t.Errorf("warning %d keys = %v, want %v", i, got, wantKeys)
		}
		var got struct {
			ID         string `json:"id"`
			Resource   string `json:"resource"`
			Suppressed bool   `json:"suppressed"`
		}
		if err := json.Unmarshal(report.Warnings[i], &got); err != nil {
			t.Fatalf("decode warning %d: %v", i, err)
		}
		if got.ID != wantEntry.ID || got.Resource != wantEntry.Resource || got.Suppressed != wantEntry.Suppressed {
			t.Errorf("warning %d = %+v, want %+v", i, got, wantEntry)
		}
	}
}

// TestRisuConfigValidateNotFoundIsUsageError covers cli.md's exit 2 for a usage
// error: there is no configuration to validate, and the message names the
// search order.
func TestRisuConfigValidateNotFoundIsUsageError(t *testing.T) {
	h := newHarness(t)
	h.env.stat = existsOnly()

	wantExit(t, risu(h.env, []string{"config", "validate"}), ExitUsage, h)

	if got := h.stdoutText(); got != "" {
		t.Errorf("stdout = %q, want nothing", got)
	}
	for _, candidate := range []string{"--config", "$RISU_CONFIG", "$PWD/risu.yaml", "$PWD/risu.yml", etcConfig} {
		if !strings.Contains(h.stderrText(), candidate) {
			t.Errorf("stderr %q does not name the candidate %q", h.stderrText(), candidate)
		}
	}
}

// TestRisuConfigValidateUnreadableExplicitPath: the configuration could not be
// read at all, which is exit 2 rather than exit 1 (internal/config's
// config.not_found contract, cli.md's exit table).
func TestRisuConfigValidateUnreadableExplicitPath(t *testing.T) {
	h := newHarness(t)
	missing := filepath.Join(t.TempDir(), "nope.yaml")

	wantExit(t, risu(h.env, []string{"config", "validate", "--config", missing}), ExitUsage, h)

	if !strings.Contains(h.stdoutText(), missing) {
		t.Errorf("stdout = %q, want it to name the unreadable path %q", h.stdoutText(), missing)
	}
}

// TestRisuConfigValidateDiscovery: with no --config the order decides, and
// $RISU_CONFIG is used for real (cli.md).
func TestRisuConfigValidateDiscovery(t *testing.T) {
	h := newHarness(t)
	h.setenv("RISU_CONFIG", fixture(t, "clean.yaml"))
	wantExit(t, risu(h.env, []string{"config", "validate"}), ExitOK, h)

	// --config beats $RISU_CONFIG: the environment points at a configuration
	// with an error, the flag at a clean one.
	h.setenv("RISU_CONFIG", fixture(t, "structural-error.yaml"))
	wantExit(t, risu(h.env, []string{"config", "validate", "--config", fixture(t, "clean.yaml")}), ExitOK, h)
}

// TestRisuConfigValidateUsageErrors: an unknown format, a stray argument and an
// unknown subcommand are usage errors (exit 2).
func TestRisuConfigValidateUsageErrors(t *testing.T) {
	cases := map[string][]string{
		"unknown format": {"config", "validate", "--format", "yaml"},
		"stray argument": {"config", "validate", "extra"},
		"unknown flag":   {"config", "validate", "--format"},
		"missing sub":    {"config"},
		"unknown sub":    {"config", "bogus"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risu(h.env, args), ExitUsage, h)
			if h.stderrText() == "" {
				t.Error("stderr is empty, want a usage message")
			}
		})
	}
}

// TestRisuVersion: `risu version` is cli.md's version command.
func TestRisuVersion(t *testing.T) {
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"version"}), ExitOK, h)

	if got, want := h.stdoutText(), "risu "+BuildVersion()+"\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

// TestRisuUnknownCommandAndHelp covers the tree's edges: an unknown command is
// a usage error (cli.md exit 2), --help is not.
func TestRisuUnknownCommandAndHelp(t *testing.T) {
	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"frobnicate"}), ExitUsage, h)
	if !strings.Contains(h.stderrText(), "unknown command") {
		t.Errorf("stderr = %q, want an unknown-command message", h.stderrText())
	}

	h = newHarness(t)
	wantExit(t, risu(h.env, []string{}), ExitUsage, h)

	h = newHarness(t)
	wantExit(t, risu(h.env, []string{"--help"}), ExitOK, h)
	if !strings.Contains(h.stdoutText(), "usage: risu") {
		t.Errorf("stdout = %q, want the usage", h.stdoutText())
	}
}

// equalStrings reports whether two string slices are equal, element by element.
func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
