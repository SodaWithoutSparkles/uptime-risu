package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// Output formats `risu config validate --format` accepts (cli.md).
const (
	formatText = "text"
	formatJSON = "json"
)

// validateSummary is cli.md's `risu config validate` summary line, e.g.
// "risu: 47 monitors, 9 groups, 3 notification routes".
//
// The notification route count is the number of declared destinations (§9.2,
// §19.2); it is populated by the loader and reported even when the
// configuration has a structural error.
func validateSummary(counts countsReport) string {
	return fmt.Sprintf("risu: %s, %s, %s",
		plural(counts.Monitors, "monitor"), plural(counts.Groups, "group"),
		plural(counts.Routes, "notification route"))
}

// checkSummary is cli.md's `risud -check` summary line, e.g.
// "risu: configuration /etc/risu/risu.yaml: 0 errors, 4 warnings, 1 warning suppressed".
func checkSummary(path string, diags config.Diagnostics) string {
	return fmt.Sprintf("risu: configuration %s: %s, %s, %s suppressed",
		path, plural(len(diags.Errors), "error"), plural(len(diags.Warnings), "warning"),
		plural(diags.SuppressedWarnings(), "warning"))
}

// renderDiagnostics writes the text form: the summary line, then one line per
// diagnostic — every error first, then every warning, each in loader order, so
// the output is stable from run to run.
func renderDiagnostics(w io.Writer, summary string, diags config.Diagnostics) {
	fmt.Fprintln(w, summary)
	for _, d := range diags.Errors {
		writeDiagnostic(w, d)
	}
	for _, d := range diags.Warnings {
		writeDiagnostic(w, d)
	}
}

// writeDiagnostic writes one diagnostic line in the shape cli.md's examples
// show:
//
//	error   groups[2] (edge): members: unknown monitor "edge-typo"
//	warning monitors[2] (slow): stale.max_age_below_runtime (max_age 30s < interval 30s + timeout 10s)
//	warning monitors[11] (weekly-audit): stale.long_unknown_window [suppressed]
//
// The severity column is padded so the locations line up. An error line carries
// the message; a warning line leads with its stable identifier, followed by the
// loader's explanation in parentheses and [suppressed] when the node accepted
// it. cli.md's error lines show no identifier, and that is what is reproduced
// here: the identifier of an error is part of `--format json`, which is the
// output intended for tooling.
func writeDiagnostic(w io.Writer, d config.Diagnostic) {
	loc := location(d)
	if loc == "" {
		// No location is known (a configuration that could not be read at all):
		// the message already names what failed.
		fmt.Fprintf(w, "  %-8s%s\n", string(d.Severity), detail(d))
		return
	}
	fmt.Fprintf(w, "  %-8s%s: %s\n", string(d.Severity), loc, detail(d))
}

// detail renders what follows the location: the stable identifier for warnings,
// the message for errors (§4.3, cli.md).
func detail(d config.Diagnostic) string {
	if d.Severity != config.SeverityWarning {
		return d.Message
	}
	out := d.ID
	if d.Message != "" {
		out += " (" + d.Message + ")"
	}
	if d.Suppressed {
		out += " [suppressed]"
	}
	return out
}

// location renders cli.md's location form: the configuration path with the
// resource's stable id in parentheses after the index — "groups[2] (edge):
// members". The index alone is not actionable: an operator greps for the id.
func location(d config.Diagnostic) string {
	if d.Path == "" {
		// Where only the file is known, and file:line for a finding the loader
		// could pin to a line (§4.2).
		if d.File == "" {
			return ""
		}
		if d.Line > 0 {
			return fmt.Sprintf("%s:%d", d.File, d.Line)
		}
		return d.File
	}
	head, rest := splitIndexPath(d.Path)
	if d.Resource != "" {
		head += " (" + d.Resource + ")"
	}
	if rest != "" {
		return head + ": " + rest
	}
	return head
}

// splitIndexPath splits "groups[2].members" into "groups[2]" and "members". A
// path with no index ("warnings.suppressed") has no remainder.
func splitIndexPath(path string) (head, rest string) {
	i := strings.IndexByte(path, ']')
	if i < 0 {
		return path, ""
	}
	return path[:i+1], strings.TrimPrefix(path[i+1:], ".")
}

// countsReport is cli.md's stable "counts" object and the source of the text
// summary line:
//
//	"counts": { "monitors": 47, "groups": 9, "routes": 3 }
//
// It is a view of config.Counts rather than config.Counts itself because the
// documented shape fixes the JSON keys, including `routes`. Routes is the
// notification-destination count from the resolved configuration (§9.2). The
// key name `routes` is fixed by cli.md and must not drift.
type countsReport struct {
	Monitors int `json:"monitors"`
	Groups   int `json:"groups"`
	Routes   int `json:"routes"`
}

// countsOf projects the loader's counts into cli.md's stable shape. The loader
// counts declared destinations, so `routes` is reportable for an invalid
// configuration too (§19.2).
func countsOf(counts config.Counts) countsReport {
	return countsReport{Monitors: counts.Monitors, Groups: counts.Groups, Routes: counts.Routes}
}

// validateReport is cli.md's stable JSON document. It is a view of
// config.Diagnostic rather than a set of tags on it: cli.md fixes the error and
// warning fields, and the loader's own struct carries severity, file and line as
// well (§19.2). File and line reach the error entries because an unknown-field
// finding has no configuration path, so the source location is what tells two
// such findings in different files apart.
type validateReport struct {
	Valid    bool            `json:"valid"`
	Counts   countsReport    `json:"counts"`
	Errors   []errorReport   `json:"errors"`
	Warnings []warningReport `json:"warnings"`
}

// errorReport is one entry of "errors" (cli.md). File and Line are omitted when
// the loader could not pin the finding to a source location.
type errorReport struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Message string `json:"message"`
	File    string `json:"file,omitempty"`
	Line    int    `json:"line,omitempty"`
}

// warningReport is one entry of "warnings" (cli.md). Suppressed warnings are
// reported, never hidden (§4.3).
type warningReport struct {
	ID         string `json:"id"`
	Resource   string `json:"resource"`
	Suppressed bool   `json:"suppressed"`
}

// renderJSON writes cli.md's JSON document, which is the output CI keys on.
//
// valid reports whether the configuration applies, which is exactly "no
// structural error": warnings, suppressed or not, accept the configuration
// (§4.3). --strict changes the exit code and never this field, because the
// configuration is still one the daemon would accept (§19.2).
func renderJSON(w io.Writer, diags config.Diagnostics) {
	out := validateReport{
		Valid:    !diags.HasErrors(),
		Counts:   countsOf(diags.Counts),
		Errors:   make([]errorReport, 0, len(diags.Errors)),
		Warnings: make([]warningReport, 0, len(diags.Warnings)),
	}
	for _, d := range diags.Errors {
		out.Errors = append(out.Errors, errorReport{
			ID: d.ID, Path: d.Path, Message: d.Message, File: d.File, Line: d.Line,
		})
	}
	for _, d := range diags.Warnings {
		out.Warnings = append(out.Warnings, warningReport{ID: d.ID, Resource: d.Resource, Suppressed: d.Suppressed})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	// A write failure here means stdout is gone (a pipe reader that went away);
	// nothing can be reported about it, and the exit code still says what the
	// validation found.
	_ = enc.Encode(out)
}

// validateExit maps the loader's diagnostics to cli.md's exit codes for
// `risu config validate`: 0 clean, 1 when an error is present or --strict makes
// a warning one, 2 when the configuration could not be read at all.
func validateExit(diags config.Diagnostics, strict bool) int {
	switch {
	case unreadable(diags.Errors):
		return ExitUsage
	case diags.HasErrors():
		return ExitFailure
	case strict && diags.HasWarnings():
		return ExitFailure
	default:
		return ExitOK
	}
}

// checkExit maps them for `risud -check`: 0 when the configuration has no
// error, 2 otherwise. cli.md's example exits 0 with four warnings, and 2 is its
// code for a usage or configuration error; --strict does not exist on risud
// (cli.md's flag table), so warnings never change this.
func checkExit(diags config.Diagnostics) int {
	if diags.HasErrors() {
		return ExitUsage
	}
	return ExitOK
}

// unreadable reports whether the configuration could not be read, which is a
// usage error (2: the path is wrong) rather than a finding about the
// configuration itself (1). internal/config documents this mapping for
// ErrNotFound, and cli.md's exit table agrees.
func unreadable(errs []config.Diagnostic) bool {
	for _, d := range errs {
		if d.ID == config.ErrNotFound {
			return true
		}
	}
	return false
}
