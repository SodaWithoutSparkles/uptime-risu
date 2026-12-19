package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// TestExitCodesAreTheDocumentedOnes pins cli.md's exit table, which is stable
// across all three executables: 0 success, 1 runtime failure, 2 usage or
// configuration error, 3 authentication/authorization/network error.
func TestExitCodesAreTheDocumentedOnes(t *testing.T) {
	if ExitOK != 0 || ExitFailure != 1 || ExitUsage != 2 || ExitAuth != 3 {
		t.Errorf("exit codes = %d/%d/%d/%d, want 0/1/2/3 (cli.md)",
			ExitOK, ExitFailure, ExitUsage, ExitAuth)
	}
}

// TestDiagnosticLineMatchesCLIExample pins the line cli.md's `risu config
// validate` example shows for an unresolvable member:
//
//	error   groups[2] (edge): members: unknown monitor "edge-typo"
func TestDiagnosticLineMatchesCLIExample(t *testing.T) {
	var out bytes.Buffer
	writeDiagnostic(&out, config.Diagnostic{
		ID:       config.ErrGroupUnknownMember,
		Severity: config.SeverityError,
		Resource: "edge",
		Path:     "groups[2].members",
		Message:  `unknown monitor "edge-typo"`,
	})

	want := "  error   groups[2] (edge): members: unknown monitor \"edge-typo\"\n"
	if got := out.String(); got != want {
		t.Errorf("error line:\n got %q\nwant %q", got, want)
	}
}

// TestWarningLineMatchesCLIExample pins cli.md's warning shape: severity,
// location, the stable identifier, the explanation, and [suppressed] for a
// warning the operator accepted — reported, never hidden (§4.3).
func TestWarningLineMatchesCLIExample(t *testing.T) {
	var out bytes.Buffer
	writeDiagnostic(&out, config.Diagnostic{
		ID:         config.WarnStaleLongUnknownWindow,
		Severity:   config.SeverityWarning,
		Resource:   "weekly-audit",
		Path:       "monitors[11]",
		Message:    "max_age 48h0m0s exceeds 24h",
		Suppressed: true,
	})

	want := "  warning monitors[11] (weekly-audit): stale.long_unknown_window (max_age 48h0m0s exceeds 24h) [suppressed]\n"
	if got := out.String(); got != want {
		t.Errorf("warning line:\n got %q\nwant %q", got, want)
	}
}

// TestNodeLevelWarningKeepsLocalLocation: NodeLevel only changes the API
// projection. The CLI and diagnostic output keep the file, line and path the
// operator needs to find the host setting that triggered the warning (§4.3).
func TestNodeLevelWarningKeepsLocalLocation(t *testing.T) {
	var out bytes.Buffer
	writeDiagnostic(&out, config.Diagnostic{
		ID:        config.WarnSourceBindingLoopbackResolver,
		Severity:  config.SeverityWarning,
		Resource:  "web",
		Path:      "monitors[0].source_address",
		Message:   "a loopback stub discards queries from a non-loopback source",
		NodeLevel: true,
	})

	want := "  warning monitors[0] (web): source_address: networking.source_binding_loopback_resolver (a loopback stub discards queries from a non-loopback source)\n"
	if got := out.String(); got != want {
		t.Errorf("warning line:\n got %q\nwant %q", got, want)
	}
}

// TestLocationWithoutPath covers the one diagnostic that has no location: a
// configuration that could not be read at all. The message names the failure,
// so no empty "location: message" is emitted.
func TestLocationWithoutPath(t *testing.T) {
	var out bytes.Buffer
	writeDiagnostic(&out, config.Diagnostic{
		ID:       config.ErrNotFound,
		Severity: config.SeverityError,
		Message:  "stat /nope.yaml: no such file or directory",
	})

	want := "  error   stat /nope.yaml: no such file or directory\n"
	if got := out.String(); got != want {
		t.Errorf("line:\n got %q\nwant %q", got, want)
	}

	// A finding the loader pinned to a file still names it.
	if got, want := location(config.Diagnostic{File: "risu.yaml", Line: 7}), "risu.yaml:7"; got != want {
		t.Errorf("location = %q, want %q", got, want)
	}
}

// TestRenderJSONErrorCarriesFileAndLine covers Phase 17 §5: an unknown-field
// diagnostic has no configuration path by design, so the JSON must carry the
// source location or CI cannot tell two such findings in different files apart.
func TestRenderJSONErrorCarriesFileAndLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.yaml")
	src := `monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    interval_seconds: 30
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	h := newHarness(t)
	wantExit(t, risu(h.env, []string{"config", "validate", "--config", path, "--format", "json"}), ExitFailure, h)

	var doc struct {
		Errors []json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(h.stdout.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v; raw=%s", err, h.stdoutText())
	}
	if len(doc.Errors) != 1 {
		t.Fatalf("got %d errors, want 1:\n%s", len(doc.Errors), h.stdoutText())
	}
	// Both optional fields are present together, so the entry has all five keys.
	if got, want := objectKeys(t, doc.Errors[0]), []string{"file", "id", "line", "message", "path"}; !equalStrings(got, want) {
		t.Errorf("error keys = %v, want %v", got, want)
	}

	var entry struct {
		ID      string `json:"id"`
		Path    string `json:"path"`
		Message string `json:"message"`
		File    string `json:"file"`
		Line    int    `json:"line"`
	}
	if err := json.Unmarshal(doc.Errors[0], &entry); err != nil {
		t.Fatalf("decode error entry: %v", err)
	}
	if entry.ID != config.ErrUnknownField {
		t.Errorf("id = %q, want %q", entry.ID, config.ErrUnknownField)
	}
	// An unknown field has no resolved configuration path; that is the whole
	// reason the location is now reported.
	if entry.Path != "" {
		t.Errorf("path = %q, want empty for an unknown field", entry.Path)
	}
	if entry.File != path {
		t.Errorf("file = %q, want the configuration path %q", entry.File, path)
	}
	if entry.Message == "" {
		t.Error("message is empty, want the loader's explanation")
	}

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read configuration: %v", err)
	}
	wantLine := 0
	for i, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, "interval_seconds:") {
			wantLine = i + 1
		}
	}
	if wantLine == 0 {
		t.Fatal("the fixture does not contain the unknown key")
	}
	if entry.Line != wantLine {
		t.Errorf("line = %d, want %d (the unknown key)", entry.Line, wantLine)
	}
}

// TestRenderJSONOmitsEmptyLocation: an error the loader could not attach to a
// file (the configuration could not be read at all) keeps its previous shape.
func TestRenderJSONOmitsEmptyLocation(t *testing.T) {
	var buf bytes.Buffer
	renderJSON(&buf, config.Diagnostics{Errors: []config.Diagnostic{{
		ID:       config.ErrNotFound,
		Severity: config.SeverityError,
		Message:  "stat /nope.yaml: no such file or directory",
	}}})

	if strings.Contains(buf.String(), `"file"`) || strings.Contains(buf.String(), `"line"`) {
		t.Errorf("unlocated error entry has a location field:\n%s", buf.String())
	}
	var doc struct {
		Errors []json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v; raw=%s", err, buf.String())
	}
	if len(doc.Errors) != 1 {
		t.Fatalf("got %d errors, want 1", len(doc.Errors))
	}
	if got, want := objectKeys(t, doc.Errors[0]), []string{"id", "message", "path"}; !equalStrings(got, want) {
		t.Errorf("error keys = %v, want %v", got, want)
	}
}

// TestRenderJSONWarningsUnchanged: the warning entry keeps its documented three
// fields; file and line are an errors-only addition (cli.md).
func TestRenderJSONWarningsUnchanged(t *testing.T) {
	var buf bytes.Buffer
	renderJSON(&buf, config.Diagnostics{Warnings: []config.Diagnostic{{
		ID:         config.WarnStaleLongUnknownWindow,
		Severity:   config.SeverityWarning,
		Resource:   "weekly-audit",
		Path:       "monitors[11]",
		File:       "risu.yaml",
		Line:       42,
		Suppressed: true,
	}}})

	var doc struct {
		Warnings []json.RawMessage `json:"warnings"`
	}
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v; raw=%s", err, buf.String())
	}
	if len(doc.Warnings) != 1 {
		t.Fatalf("got %d warnings, want 1", len(doc.Warnings))
	}
	if got, want := objectKeys(t, doc.Warnings[0]), []string{"id", "resource", "suppressed"}; !equalStrings(got, want) {
		t.Errorf("warning keys = %v, want %v", got, want)
	}
}

// TestValidateExitCodes covers cli.md's mapping for `risu config validate`:
// 0 clean, 1 when an error is present or --strict makes a warning one, and 2
// when the configuration could not be read at all (internal/config documents
// that mapping for config.not_found).
func TestValidateExitCodes(t *testing.T) {
	clean := config.Diagnostics{Counts: config.Counts{Monitors: 1}}
	warning := config.Diagnostics{Warnings: []config.Diagnostic{{ID: config.WarnAnyNoFailoverHeadroom, Severity: config.SeverityWarning}}}
	suppressedWarning := config.Diagnostics{Warnings: []config.Diagnostic{{ID: config.WarnAnyNoFailoverHeadroom, Severity: config.SeverityWarning, Suppressed: true}}}
	structural := config.Diagnostics{Errors: []config.Diagnostic{{ID: config.ErrGroupUnknownMember, Severity: config.SeverityError}}}
	unreadable := config.Diagnostics{Errors: []config.Diagnostic{{ID: config.ErrNotFound, Severity: config.SeverityError}}}

	cases := []struct {
		name   string
		diags  config.Diagnostics
		strict bool
		want   int
	}{
		{"clean", clean, false, ExitOK},
		{"clean with --strict", clean, true, ExitOK},
		{"warning only", warning, false, ExitOK},
		{"suppressed warning only", suppressedWarning, false, ExitOK},
		{"warning only with --strict", warning, true, ExitFailure},
		{"suppressed warning with --strict", suppressedWarning, true, ExitFailure},
		{"structural error", structural, false, ExitFailure},
		{"structural error with --strict", structural, true, ExitFailure},
		{"configuration not readable", unreadable, false, ExitUsage},
		{"configuration not readable with --strict", unreadable, true, ExitUsage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validateExit(tc.diags, tc.strict); got != tc.want {
				t.Errorf("validateExit = %d, want %d", got, tc.want)
			}
		})
	}

	// `risud -check` has no --strict (cli.md's flag table): warnings alone are
	// success, and any error is usage/config error 2.
	if got := checkExit(warning); got != ExitOK {
		t.Errorf("checkExit(warnings) = %d, want %d", got, ExitOK)
	}
	if got := checkExit(structural); got != ExitUsage {
		t.Errorf("checkExit(error) = %d, want %d", got, ExitUsage)
	}
	if got := checkExit(clean); got != ExitOK {
		t.Errorf("checkExit(clean) = %d, want %d", got, ExitOK)
	}
}

// TestValidateSummary pins the summary line cli.md shows first: a leading
// "risu: N monitors, M groups, K notification routes" (§19.2). The route count
// is the number of declared destinations (§9.2).
func TestValidateSummary(t *testing.T) {
	// cli.md's own example line, route count included.
	if got, want := validateSummary(countsReport{Monitors: 47, Groups: 9, Routes: 3}), "risu: 47 monitors, 9 groups, 3 notification routes"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if got, want := validateSummary(countsOf(config.Counts{Monitors: 1, Groups: 1})), "risu: 1 monitor, 1 group, 0 notification routes"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if got, want := validateSummary(countsOf(config.Counts{Monitors: 1, Groups: 1, Routes: 2})), "risu: 1 monitor, 1 group, 2 notification routes"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
	if got, want := validateSummary(countsOf(config.Counts{})), "risu: 0 monitors, 0 groups, 0 notification routes"; got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

// TestCheckSummary pins cli.md's `risud -check` header, e.g.
// "risu: configuration /etc/risu/risu.yaml: 0 errors, 4 warnings, 1 warning suppressed".
func TestCheckSummary(t *testing.T) {
	diags := config.Diagnostics{
		Warnings: []config.Diagnostic{
			{ID: config.WarnExecMissingDependency, Severity: config.SeverityWarning},
			{ID: config.WarnExecMissingDependency, Severity: config.SeverityWarning},
			{ID: config.WarnQuorumNoRedundancy, Severity: config.SeverityWarning, Suppressed: true},
		},
	}
	want := "risu: configuration /etc/risu/risu.yaml: 0 errors, 3 warnings, 1 warning suppressed"
	if got := checkSummary("/etc/risu/risu.yaml", diags); got != want {
		t.Errorf("header = %q, want %q", got, want)
	}
}
