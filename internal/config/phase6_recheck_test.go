package config

// Targeted re-verification: a literal token with leading/trailing whitespace is
// a structural error (§11.1), while a token_file or token_env ending in a line
// ending is still accepted with exactly that line ending removed.

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPhase6RecheckLiteralWhitespaceRejected(t *testing.T) {
	cases := []struct {
		name  string
		token string // already YAML-quoted content, quotes included
	}{
		{"leading space", `"  secret"`},
		{"trailing space", `"secret  "`},
		{"surrounding spaces", `" secret "`},
		{"leading tab", "\"\tsecret\""},
		{"trailing newline", "\"secret\\n\""},
		{"whitespace only", `"   "`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, accessToken("admin", "      token: "+tc.token+"\n"))
			if cfg != nil && !diags.HasErrors() {
				t.Fatalf("whitespace literal %s accepted with secret %q", tc.token, cfg.Access.Tokens[0].Secret)
			}
			if !hasID(errorIDs(diags), ErrAccessSecretInvalid) {
				t.Errorf("diagnostics = %v, want %s", errorIDs(diags), ErrAccessSecretInvalid)
			}
		})
	}

	// Control: an exact literal is still accepted.
	cfg, diags := loadString(t, accessToken("admin", "      token: exact-secret-0123456789abcdef012345\n"))
	if diags.HasErrors() {
		t.Fatalf("exact literal rejected: %v", errorIDs(diags))
	}
	if cfg == nil || cfg.Access.Tokens[0].Secret != "exact-secret-0123456789abcdef012345" {
		t.Fatalf("exact literal = %+v, want exact-secret-0123456789abcdef012345", cfg)
	}
}

func TestPhase6RecheckFileAndEnvTrailingLineEndingAccepted(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}
	lf := write("lf.token", "file-secret-0123456789abcdef01234567\n")
	crlf := write("crlf.token", "file-secret-0123456789abcdef01234567\r\n")
	t.Setenv("PV6_RECHECK_TOKEN", "env-secret-0123456789abcdef0123456789\n")

	cases := []struct {
		name       string
		secretYAML string
	}{
		{"file LF", "      token_file: " + lf + "\n"},
		{"file CRLF", "      token_file: " + crlf + "\n"},
		{"env newline", "      token_env: PV6_RECHECK_TOKEN\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, accessToken("admin", tc.secretYAML))
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if cfg == nil || len(cfg.Access.Tokens) != 1 {
				t.Fatalf("cfg = %+v, want one token", cfg)
			}
			tok := cfg.Access.Tokens[0]
			want := "file-secret-0123456789abcdef01234567"
			if tok.Source == SecretSourceEnv {
				want = "env-secret-0123456789abcdef0123456789"
			}
			if tok.Secret != want {
				t.Errorf("Secret = %q, want %q", tok.Secret, want)
			}
		})
	}
}
