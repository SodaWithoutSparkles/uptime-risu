package config

import (
	"os"
	"path/filepath"
	"testing"
)

// diagnosticAt returns the only diagnostic with this id and configuration path.
// A path, unlike an id, distinguishes the two places ErrMonitorTimeoutOutOfRange
// can be reported in one load (defaults.timeout and a monitor's own key).
func diagnosticAt(t *testing.T, list []Diagnostic, id, path string) Diagnostic {
	t.Helper()
	var found []Diagnostic
	for _, d := range list {
		if d.ID == id && d.Path == path {
			found = append(found, d)
		}
	}
	switch len(found) {
	case 0:
		t.Fatalf("no diagnostic %q at %q in %v", id, path, ids(list))
	case 1:
		return found[0]
	}
	t.Fatalf("%d diagnostics %q at %q, want exactly one", len(found), id, path)
	return Diagnostic{}
}

// TestOverlayOverrideDiagnosticsNameTheOverlayFile pins §2.3's per-key merge rule
// for diagnostics: a later file overrides a key, so a diagnostic about the
// effective value must name the file and the line that wrote it — not the file
// that introduced the enclosing block, and not the line of the value it replaced.
//
// It also pins the other side of the rule: a key the overlay leaves alone keeps
// the earlier file's location, and a sequence item (a monitor) belongs to the
// file that declared it even when its value overrides a cross-file default.
func TestOverlayOverrideDiagnosticsNameTheOverlayFile(t *testing.T) {
	const dir = "testdata/merge_attribution"
	base := filepath.Join(dir, "10-base.yaml")
	overlay := filepath.Join(dir, "20-overlay.yaml")

	cfg, diags := Load(dir, Options{})
	if cfg != nil {
		t.Fatal("Config must be nil: every fixture value is invalid")
	}

	cases := []struct {
		name   string
		id     string
		path   string
		file   string
		needle string
	}{
		// A scalar string key: the ref is the block node today, so the merge
		// must track the key's own node.
		{"scalar override", ErrRisuTimezoneInvalid, "risu.timezone", overlay, "timezone: Mars/Olympus"},
		// A bounded duration in a nested block that merges per key.
		{"duration override", ErrRisuReadTimeoutOutOfRange, "risu.networking.read_timeout", overlay, "read_timeout: 1s"},
		// A key only the overlay declares, inside a block the base introduced.
		{"overlay-only key", ErrRisuIdleTimeoutOutOfRange, "risu.networking.idle_timeout", overlay, "idle_timeout: 1s"},
		// A defaults key the overlay overrides: monitors inherit its value.
		{"defaults override", ErrMonitorTimeoutOutOfRange, "defaults.timeout", overlay, "timeout: 0s"},
		// A monitor field the overlay's own entry sets, overriding the
		// cross-file default: the sequence item belongs to the overlay.
		{"monitor field override", ErrMonitorTimeoutOutOfRange, "monitors[1].timeout", overlay, "timeout: 2h"},
		// The control: the base file's own monitor keeps the base location.
		{"earlier file kept", ErrMonitorTimeoutOutOfRange, "monitors[0].timeout", base, "timeout: 3h"},
		// A key of another per-key block: the same rule applies to
		// `notifications:` and `retention:`.
		{"notification override", ErrInvalidValue, "notifications.retry_delay", overlay, "retry_delay: -1s"},
		{"retention override", ErrInvalidValue, "retention.cleanup_interval", overlay, "cleanup_interval: 0s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := diagnosticAt(t, diags.Errors, tc.id, tc.path)
			if d.File != tc.file {
				t.Errorf("File = %q, want %q (the file that set the key)", d.File, tc.file)
			}
			if want := lineOf(t, tc.file, tc.needle); d.Line != want {
				t.Errorf("Line = %d, want %d (%q in %s)", d.Line, want, tc.needle, tc.file)
			}
		})
	}
}

// TestMergeKeyAttributionNamesTheAnchorFile pins the per-key source rule for a
// value a YAML merge key installs: the effective value lives in the overlay's
// anchor, not at the key the earlier file wrote, so the diagnostic must name the
// overlay file and the anchor's line (§2.3).
func TestMergeKeyAttributionNamesTheAnchorFile(t *testing.T) {
	const dir = "testdata/merge_key_attribution"
	overlay := filepath.Join(dir, "20-overlay.yaml")

	_, diags := Load(dir, Options{})
	d := diagnosticAt(t, diags.Errors, ErrRisuTimezoneInvalid, "risu.timezone")
	if d.File != overlay {
		t.Errorf("File = %q, want %q (the file that actually contains the merged value)", d.File, overlay)
	}
	if want := lineOf(t, overlay, "timezone: Mars/Olympus"); d.Line != want {
		t.Errorf("Line = %d, want %d (the anchor's value line in %s)", d.Line, want, overlay)
	}
}

// TestNullOverlayKeepsBaseAttribution pins the other side of the per-key source
// rule: an explicit null in a later file does not override the earlier value, so
// it must not claim the diagnostic either. The base file wrote the value that is
// still in effect, and it is the file the operator must open.
func TestNullOverlayKeepsBaseAttribution(t *testing.T) {
	const dir = "testdata/merge_key_attribution"
	base := filepath.Join(dir, "10-base.yaml")

	_, diags := Load(dir, Options{})
	d := diagnosticAt(t, diags.Errors, ErrInvalidValue, "risu.public_url")
	if d.File != base {
		t.Errorf("File = %q, want %q (the null overlay kept this value)", d.File, base)
	}
	if want := lineOf(t, base, `public_url: "ftp://example.com"`); d.Line != want {
		t.Errorf("Line = %d, want %d (the value the overlay kept, in %s)", d.Line, want, base)
	}
}

func TestOverlayAttributionWithUnknownField(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "10-base.yaml")
	overlay := filepath.Join(dir, "20-overlay.yaml")
	if err := os.WriteFile(base, []byte("risu:\n  public_url: https://example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlay, []byte("risu:\n  public_url: ftp://example.com\n  unknown: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, diags := Load(dir, Options{})
	if cfg != nil {
		t.Fatal("invalid overlay was applied")
	}
	for _, want := range []struct {
		id, path string
		line     int
	}{
		{ErrUnknownField, "", 3},
		{ErrInvalidValue, "risu.public_url", 2},
	} {
		d := diagnosticAt(t, diags.Errors, want.id, want.path)
		if d.File != overlay || d.Line != want.line {
			t.Errorf("%s at %s:%d, want %s:%d", want.id, d.File, d.Line, overlay, want.line)
		}
	}
}
