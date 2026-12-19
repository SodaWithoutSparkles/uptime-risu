package config

import (
	"strings"
	"testing"
)

// TestUnknownFieldReportsNoPath proves an unknown-field diagnostic reports no
// path. The decoder's line can point at an anchor definition, so a path
// reconstructed from it can include user-chosen keys from that location, and
// those keys can be credentials. The fixed reason, the file and the decoder's
// line remain.
func TestUnknownFieldReportsNoPath(t *testing.T) {
	const token = "sekrit-token-0123456789abcdef"
	tests := []struct {
		name    string
		src     string
		secrets []string
	}{
		{
			name: "key of a token mapping",
			src: `access:
  tokens:
    - ` + token + `:
        role: admin
`,
			secrets: []string{"sekrit-token", token},
		},
		{
			name:    "top-level key",
			src:     "foo: 1\n",
			secrets: []string{"foo"},
		},
		{
			name: "key under risu",
			src: `risu:
  name: edge
  foo: 1
`,
			secrets: []string{"foo"},
		},
		{
			name: "dotted key under risu",
			src: `risu:
  name: edge
  secret.token: 1
`,
			secrets: []string{"secret", "secret.token"},
		},
		{
			name:    "dotted top-level key",
			src:     "secret.token: 1\n",
			secrets: []string{"secret", "secret.token"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)
			if cfg != nil {
				t.Fatal("Config must be nil for an unknown field")
			}
			d := findDiagnostic(t, diags.Errors, ErrUnknownField)
			if d.Message != "unknown field" {
				t.Errorf("message = %q, want %q", d.Message, "unknown field")
			}
			if d.File == "" {
				t.Error("File = \"\", want the source file")
			}
			if d.Line == 0 {
				t.Error("Line = 0, want the decoder's line number")
			}
			if d.Path != "" {
				t.Errorf("Path = %q, want no path for an unknown field", d.Path)
			}
			for _, secret := range tc.secrets {
				if strings.Contains(d.Message, secret) {
					t.Errorf("message = %q leaks the unknown key", d.Message)
				}
				if strings.Contains(d.Path, secret) {
					t.Errorf("path = %q leaks the unknown key", d.Path)
				}
			}
		})
	}
}

// TestUnknownFieldAtAnchorDefinitionReportsNoPath exercises the anchor case:
// yaml.v3 reports an unknown field inside a reused mapping at the anchor's
// definition, so a path reconstructed from that line includes the keys above it.
// Here the ancestor key is a credential; the diagnostic must carry no path.
func TestUnknownFieldAtAnchorDefinitionReportsNoPath(t *testing.T) {
	const token = "sekrit-token-0123456789abcdef"
	const src = token + `: &shared
  bogus: 1

monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    push: *shared
`
	bogusLine := 0
	for i, line := range strings.Split(src, "\n") {
		if strings.Contains(line, "bogus:") {
			bogusLine = i + 1
			break
		}
	}
	if bogusLine == 0 {
		t.Fatal("the fixture has no bogus key")
	}

	cfg, diags := loadString(t, src)
	if cfg != nil {
		t.Fatal("Config must be nil for an unknown field")
	}

	// The alias is reused as `push`, but the decoder reports the unknown field
	// at its definition line; the test must exercise that line.
	found := false
	for _, d := range diags.Errors {
		if d.ID != ErrUnknownField {
			continue
		}
		if d.Message != "unknown field" {
			t.Errorf("message = %q, want %q", d.Message, "unknown field")
		}
		if d.File == "" {
			t.Error("File = \"\", want the source file")
		}
		if d.Line == 0 {
			t.Error("Line = 0, want the decoder's line number")
		}
		if d.Path != "" {
			t.Errorf("Path = %q, want no path for an unknown field (line %d)", d.Path, d.Line)
		}
		for _, secret := range []string{"sekrit-token", token} {
			if strings.Contains(d.Message, secret) {
				t.Errorf("message = %q leaks the anchor key", d.Message)
			}
			if strings.Contains(d.Path, secret) {
				t.Errorf("path = %q leaks the anchor key", d.Path)
			}
		}
		if d.Line == bogusLine {
			found = true
		}
	}
	if !found {
		t.Fatalf("no %s diagnostic at the anchor definition line %d; errors = %+v",
			ErrUnknownField, bogusLine, diags.Errors)
	}
}
