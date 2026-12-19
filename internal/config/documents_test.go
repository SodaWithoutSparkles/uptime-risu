package config

import (
	"strings"
	"testing"
)

// TestMultipleDocumentsAreRejected pins §4.2 step 2: a configuration file is a
// single YAML document, and a second one is rejected rather than silently
// ignored. Decoding only the first document would discard configuration without
// a diagnostic, which is the failure mode this guards.
func TestMultipleDocumentsAreRejected(t *testing.T) {
	const fixture = "testdata/multiple_documents.yaml"
	cfg, diags := Load(fixture, Options{})
	if cfg != nil {
		t.Fatal("Config must be nil when the file holds more than one document (§4.2)")
	}
	d := findDiagnostic(t, diags.Errors, ErrMultipleDocuments)
	if d.Severity != SeverityError {
		t.Errorf("Severity = %q, want error", d.Severity)
	}
	if d.File != fixture {
		t.Errorf("File = %q, want %q", d.File, fixture)
	}
	if d.Message == "" {
		t.Error("diagnostic has an empty message")
	}
	if want := lineOf(t, fixture, "---"); d.Line != want {
		t.Errorf("Line = %d, want %d (the second document)", d.Line, want)
	}
}

// TestLeadingDocumentMarkerIsAccepted: a single-document file may still open
// with the `---` document-start marker; only a *second* document is an error.
func TestLeadingDocumentMarkerIsAccepted(t *testing.T) {
	cfg, diags := loadString(t, `---
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
`)
	if diags.HasErrors() {
		t.Fatalf("a leading --- must be accepted: %v", errorIDs(diags))
	}
	if cfg == nil || cfg.MonitorByID["api"] == nil {
		t.Fatal("the single document was not resolved")
	}
	if n := len(diags.Errors); n != 0 {
		t.Errorf("errors = %v, want none", errorIDs(diags))
	}
}

// TestSingleMalformedDocumentIsNotMisreportedAsMultiple: a syntax error in a
// lone document must stay a syntax error. Probing a half-consumed decoder for a
// second document would otherwise add a misleading config.multiple_documents.
func TestSingleMalformedDocumentIsNotMisreportedAsMultiple(t *testing.T) {
	cfg, diags := Load("testdata/malformed_single.yaml", Options{})
	if cfg != nil {
		t.Fatal("Config must be nil for a YAML syntax error")
	}
	if hasID(errorIDs(diags), ErrMultipleDocuments) {
		t.Fatalf("errors = %v, want no %s for a single malformed document", errorIDs(diags), ErrMultipleDocuments)
	}
	if !hasID(errorIDs(diags), ErrInvalidValue) {
		t.Fatalf("errors = %v, want %s", errorIDs(diags), ErrInvalidValue)
	}
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if !strings.Contains(d.Message, "invalid YAML") {
		t.Errorf("message = %q, want a YAML syntax error", d.Message)
	}
}
