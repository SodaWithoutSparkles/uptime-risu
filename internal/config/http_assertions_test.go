// Phase 6 tests for the HTTP assertion contract.
//
// Every expectation is a transcription of agent/2026-11-13_qa-findings/
// phase6_action-plan.md ("Config contract"): expect_status accepts an integer or
// a "lo-hi" string with endpoints in 100–599 and lo <= hi; expect_body_regex is
// compiled at load; follow_redirects defaults to true; max_redirects defaults to
// 10 and accepts 0–20.
//
// The resolved shapes assumed here are:
//
//	HTTP.ExpectStatus   []Range          with Range{Lo, Hi int}
//	HTTP.ExpectBodyRegex *regexp.Regexp  (compiled at resolve time)
//	HTTP.FollowRedirects bool
//	HTTP.MaxRedirects    int
//
// If the implementation chooses different names, only this file needs the type
// rename; the expectations themselves are the contract.
package config

import (
	"fmt"
	"strconv"
	"testing"
)

// Diagnostic identifiers from the action plan. They are written as literals
// because the tests must assert the stable wire identifier, not a Go constant
// name the implementation is free to choose.
const (
	wantHTTPExpectStatusInvalid = "monitor.http_expect_status_invalid"
	wantHTTPBodyRegexInvalid    = "monitor.http_body_regex_invalid"
	wantHTTPMaxRedirectsInvalid = "monitor.http_max_redirects_out_of_range"
)

// httpAssertionMonitorYAML builds one http monitor with the given extra field
// lines (already written as YAML, e.g. `expect_status: [200]`). Each line is
// indented to the monitor mapping's level.
func httpAssertionMonitorYAML(extra ...string) string {
	src := "monitors:\n  - id: web\n    type: http\n    url: https://example.com/health\n"
	for _, line := range extra {
		src += "    " + line + "\n"
	}
	return src
}

// equalStatusRanges compares two range lists as multisets. The accepted codes
// are a set, so the resolved order is not part of the contract; the unkeyed
// Range literals also keep this file independent of the implementation's field
// names.
func equalStatusRanges(got, want []Range) bool {
	if len(got) != len(want) {
		return false
	}
	matched := make([]bool, len(got))
	for _, w := range want {
		found := false
		for i, g := range got {
			if !matched[i] && g == w {
				matched[i] = true
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// TestHTTPExpectStatusRangesResolve pins the accepted spellings and the
// inclusive endpoints. A range is kept as a range in the resolved monitor; it is
// not expanded into every integer.
func TestHTTPExpectStatusRangesResolve(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  []Range
	}{
		{
			name:  "integer and range",
			value: `[200, "204-299"]`,
			want:  []Range{{200, 200}, {204, 299}},
		},
		{
			name:  "single range",
			value: `["200-299"]`,
			want:  []Range{{200, 299}},
		},
		{
			name:  "full endpoint bounds",
			value: `["100-599"]`,
			want:  []Range{{100, 599}},
		},
		{
			name:  "lo equals hi",
			value: `["200-200"]`,
			want:  []Range{{200, 200}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, httpAssertionMonitorYAML("expect_status: "+tc.value))
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if cfg == nil {
				t.Fatal("Load returned a nil Config with no errors")
			}
			m := cfg.MonitorByID["web"]
			if m == nil || m.HTTP == nil {
				t.Fatalf("monitor web = %+v, want a resolved http block", m)
			}
			if !equalStatusRanges(m.HTTP.ExpectStatus, tc.want) {
				t.Errorf("ExpectStatus = %v, want %v (in any order)", m.HTTP.ExpectStatus, tc.want)
			}
		})
	}
}

// TestHTTPExpectStatusInvalid pins every malformed endpoint: reversed,
// below/above the 100–599 bounds, missing half, non-numeric, fractional and a
// bare dash. Each is a structural error at the field's own path.
func TestHTTPExpectStatusInvalid(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"reversed endpoints", `["300-200"]`},
		{"below lower bound", `["99-200"]`},
		{"above upper bound", `["200-600"]`},
		{"missing upper endpoint", `["200-"]`},
		{"not a number", `["abc"]`},
		{"quoted integer", `["200"]`},
		{"fractional", `[200.5]`},
		{"bare dash", `["-"]`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, httpAssertionMonitorYAML("expect_status: "+tc.value))
			if cfg != nil {
				t.Fatalf("Config must be nil for an invalid expect_status, got %+v", cfg)
			}
			if !hasID(errorIDs(diags), wantHTTPExpectStatusInvalid) {
				t.Fatalf("error ids = %v, want %s", errorIDs(diags), wantHTTPExpectStatusInvalid)
			}
			d := findDiagnostic(t, diags.Errors, wantHTTPExpectStatusInvalid)
			if d.Severity != SeverityError {
				t.Errorf("Severity = %q, want %q", d.Severity, SeverityError)
			}
			if d.Path != "monitors[0].expect_status" {
				t.Errorf("Path = %q, want monitors[0].expect_status", d.Path)
			}
		})
	}
}

// TestHTTPExpectBodyRegexResolves pins the load-time compilation: a valid
// pattern resolves to a usable expression, and an invalid one is a structural
// error at its own path.
func TestHTTPExpectBodyRegexResolves(t *testing.T) {
	cfg, diags := loadString(t, httpAssertionMonitorYAML(`expect_body_regex: "ok:\\s+\\d+"`))
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if cfg == nil {
		t.Fatal("Load returned a nil Config with no errors")
	}
	m := cfg.MonitorByID["web"]
	if m == nil || m.HTTP == nil {
		t.Fatalf("monitor web = %+v, want a resolved http block", m)
	}
	if m.HTTP.ExpectBodyRegex == nil {
		t.Fatal("ExpectBodyRegex is nil, want the compiled pattern")
	}
	if !m.HTTP.ExpectBodyRegex.MatchString("ok: 42") {
		t.Errorf("compiled pattern does not match %q", "ok: 42")
	}
}

func TestHTTPExpectBodyRegexInvalid(t *testing.T) {
	cfg, diags := loadString(t, httpAssertionMonitorYAML(`expect_body_regex: "("`))
	if cfg != nil {
		t.Fatalf("Config must be nil for an invalid expect_body_regex, got %+v", cfg)
	}
	if !hasID(errorIDs(diags), wantHTTPBodyRegexInvalid) {
		t.Fatalf("error ids = %v, want %s", errorIDs(diags), wantHTTPBodyRegexInvalid)
	}
	d := findDiagnostic(t, diags.Errors, wantHTTPBodyRegexInvalid)
	if d.Severity != SeverityError {
		t.Errorf("Severity = %q, want %q", d.Severity, SeverityError)
	}
	if d.Path != "monitors[0].expect_body_regex" {
		t.Errorf("Path = %q, want monitors[0].expect_body_regex", d.Path)
	}
}

// TestHTTPRedirectDefaults pins the documented defaults: following is on and the
// hop budget is 10 when neither key is declared.
func TestHTTPRedirectDefaults(t *testing.T) {
	cfg, diags := loadString(t, httpAssertionMonitorYAML())
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if cfg == nil {
		t.Fatal("Load returned a nil Config with no errors")
	}
	m := cfg.MonitorByID["web"]
	if m == nil || m.HTTP == nil {
		t.Fatalf("monitor web = %+v, want a resolved http block", m)
	}
	if !m.HTTP.FollowRedirects {
		t.Error("FollowRedirects = false, want the default true")
	}
	if m.HTTP.MaxRedirects != 10 {
		t.Errorf("MaxRedirects = %d, want the default 10", m.HTTP.MaxRedirects)
	}
}

// TestHTTPFollowRedirectsExplicitFalse pins that an explicit opt-out survives
// resolution instead of being replaced by the default.
func TestHTTPFollowRedirectsExplicitFalse(t *testing.T) {
	cfg, diags := loadString(t, httpAssertionMonitorYAML("follow_redirects: false"))
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v", errorIDs(diags))
	}
	if cfg == nil {
		t.Fatal("Load returned a nil Config with no errors")
	}
	m := cfg.MonitorByID["web"]
	if m == nil || m.HTTP == nil {
		t.Fatalf("monitor web = %+v, want a resolved http block", m)
	}
	if m.HTTP.FollowRedirects {
		t.Error("FollowRedirects = true, want the configured false")
	}
	if m.HTTP.MaxRedirects != 10 {
		t.Errorf("MaxRedirects = %d, want the untouched default 10", m.HTTP.MaxRedirects)
	}
}

// TestHTTPMaxRedirectsAcceptedBounds pins both closed-range endpoints: 0 and 20
// are valid, and 0 is a literal budget rather than "unset".
func TestHTTPMaxRedirectsAcceptedBounds(t *testing.T) {
	for _, value := range []int{0, 20} {
		t.Run(fmt.Sprint(value), func(t *testing.T) {
			cfg, diags := loadString(t, httpAssertionMonitorYAML("max_redirects: "+strconv.Itoa(value)))
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if cfg == nil {
				t.Fatal("Load returned a nil Config with no errors")
			}
			m := cfg.MonitorByID["web"]
			if m == nil || m.HTTP == nil {
				t.Fatalf("monitor web = %+v, want a resolved http block", m)
			}
			if m.HTTP.MaxRedirects != value {
				t.Errorf("MaxRedirects = %d, want %d", m.HTTP.MaxRedirects, value)
			}
		})
	}
}

func TestHTTPMaxRedirectsOutOfRange(t *testing.T) {
	for _, value := range []int{21, -1} {
		t.Run(fmt.Sprint(value), func(t *testing.T) {
			cfg, diags := loadString(t, httpAssertionMonitorYAML("max_redirects: "+strconv.Itoa(value)))
			if cfg != nil {
				t.Fatalf("Config must be nil for max_redirects %d, got %+v", value, cfg)
			}
			if !hasID(errorIDs(diags), wantHTTPMaxRedirectsInvalid) {
				t.Fatalf("error ids = %v, want %s", errorIDs(diags), wantHTTPMaxRedirectsInvalid)
			}
			d := findDiagnostic(t, diags.Errors, wantHTTPMaxRedirectsInvalid)
			if d.Path != "monitors[0].max_redirects" {
				t.Errorf("Path = %q, want monitors[0].max_redirects", d.Path)
			}
		})
	}
}
