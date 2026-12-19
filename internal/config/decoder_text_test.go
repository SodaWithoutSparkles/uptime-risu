package config

import (
	"strings"
	"testing"
)

// TestTypeErrorHidesTheDecodedScalar proves that a type mismatch reports a
// fixed reason: yaml.v3 quotes the offending scalar in its own message, and
// that scalar can hold a credential. The file and line still localise it; the
// path is omitted because the line can name a raw mapping key.
func TestTypeErrorHidesTheDecodedScalar(t *testing.T) {
	const secret = "sekrit-token"
	_, diags := loadString(t, `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    enabled: !!str "`+secret+`"
`)
	if len(diags.Errors) == 0 {
		t.Fatal("a type mismatch must be a structural error")
	}
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if d.Message != "field has the wrong type" {
		t.Errorf("message = %q, want %q", d.Message, "field has the wrong type")
	}
	if strings.Contains(d.Message, secret) {
		t.Errorf("message = %q leaks the decoded scalar", d.Message)
	}
	if strings.Contains(d.Message, "cannot unmarshal") {
		t.Errorf("message = %q forwards the decoder text", d.Message)
	}
	if d.Path != "" {
		t.Errorf("Path = %q, want no path for a type mismatch", d.Path)
	}
	if d.Line == 0 {
		t.Error("Line = 0, want the decoder's line number")
	}
}

// TestSyntaxErrorHidesTheDecoderText proves a malformed document reports a
// fixed reason with the decoder's line, without forwarding text that can quote
// the input.
func TestSyntaxErrorHidesTheDecoderText(t *testing.T) {
	cfg, diags := loadString(t, "monitors: [\n")
	if cfg != nil {
		t.Fatal("Config must be nil for a YAML syntax error")
	}
	d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
	if want := "invalid YAML: the document could not be parsed"; d.Message != want {
		t.Errorf("message = %q, want %q", d.Message, want)
	}
	if d.Line == 0 {
		t.Error("Line = 0, want the decoder's line number")
	}
}
