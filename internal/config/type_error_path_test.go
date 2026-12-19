package config

import (
	"strings"
	"testing"
)

// TestTypeErrorReportsNoPath proves a type mismatch reports no path. The
// decoder's line is all that is needed to localise it: a line-based path
// lookup would find the raw mapping key, which can carry a credential. The
// fixed reason, the file and the decoder's line remain.
func TestTypeErrorReportsNoPath(t *testing.T) {
	const (
		token      = "sekrit-token-0123456789abcdef"
		monitorKey = "secret-id-0123456789abcdef"
	)
	tests := []struct {
		name    string
		src     string
		secrets []string
	}{
		{
			name: "access tokens as a mapping",
			src: `access:
  tokens:
    ` + token + `:
      role: admin
`,
			secrets: []string{"sekrit-token", token},
		},
		{
			name: "monitors as a mapping",
			src: `monitors:
  ` + monitorKey + `:
    type: http
    url: https://example.com/healthz
`,
			secrets: []string{"secret-id", monitorKey},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)
			if cfg != nil {
				t.Fatal("Config must be nil for a type mismatch")
			}
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if d.Message != "field has the wrong type" {
				t.Errorf("message = %q, want %q", d.Message, "field has the wrong type")
			}
			if d.Line == 0 {
				t.Error("Line = 0, want the decoder's line number")
			}
			if d.Path != "" {
				t.Errorf("Path = %q, want no path for a type mismatch", d.Path)
			}
			for _, secret := range tc.secrets {
				if strings.Contains(d.Message, secret) {
					t.Errorf("message = %q leaks the mapping key", d.Message)
				}
				if strings.Contains(d.Path, secret) {
					t.Errorf("path = %q leaks the mapping key", d.Path)
				}
			}
		})
	}
}
