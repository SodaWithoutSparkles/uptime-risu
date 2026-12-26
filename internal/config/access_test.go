package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"gopkg.in/yaml.v3"
)

// accessResources is the smallest valid tree a grant can refer to: one monitor
// `api` and one group `web` that contains it.
const accessResources = `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz

groups:
  - id: web
    policy: all
    members: [api]
`

// accessToken renders a one-token access block around secretFields, which is
// the token's secret key(s) already indented for the list item.
func accessToken(role, secretFields string) string {
	return accessResources + `
access:
  tokens:
    - name: alice
      role: ` + role + `
` + secretFields
}

// TestAccessMinimal pins the smallest accepted block: public_status defaults to
// false and a literal secret without surrounding whitespace resolves as written
// (only a file's one trailing newline is stripped, §11.1).
func TestAccessMinimal(t *testing.T) {
	tests := []struct {
		name   string
		src    string
		public bool
		secret string
	}{
		{
			name:   "literal",
			src:    accessToken("admin", "      token: literal-secret-0123456789abcdef01234567\n"),
			public: false,
			secret: "literal-secret-0123456789abcdef01234567",
		},
		{
			name:   "public status enabled",
			src:    accessResources + "\naccess:\n  public_status: true\n  tokens:\n    - name: alice\n      role: admin\n      token: literal-secret-0123456789abcdef01234567\n",
			public: true,
			secret: "literal-secret-0123456789abcdef01234567",
		},
		{
			name:   "quoted literal",
			src:    accessToken("admin", "      token: \"literal-secret-0123456789abcdef01234567\"\n"),
			public: false,
			secret: "literal-secret-0123456789abcdef01234567",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if cfg == nil {
				t.Fatal("Config is nil with no errors")
			}
			if cfg.Access.PublicStatus != tt.public {
				t.Errorf("PublicStatus = %v, want %v", cfg.Access.PublicStatus, tt.public)
			}
			if len(cfg.Access.Tokens) != 1 {
				t.Fatalf("len(Tokens) = %d, want 1", len(cfg.Access.Tokens))
			}
			tok := cfg.Access.Tokens[0]
			if tok.Name != "alice" || tok.Role != authz.RoleAdmin {
				t.Errorf("token = %+v, want alice/admin", tok)
			}
			if tok.Secret != tt.secret {
				t.Errorf("Secret = %q, want %q", tok.Secret, tt.secret)
			}
		})
	}
}

// TestAccessSecretSources exercises all three sources and every way one can
// fail (§11.1). file/env whitespace is trimmed; a literal with surrounding
// whitespace is rejected because bearer extraction would trim it.
func TestAccessSecretSources(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return path
	}

	plain := writeFile("plain.token", "file-secret-0123456789abcdef01234567")
	lf := writeFile("lf.token", "file-secret-0123456789abcdef01234567\n")
	crlf := writeFile("crlf.token", "file-secret-0123456789abcdef01234567\r\n")
	empty := writeFile("empty.token", "")
	missing := filepath.Join(dir, "missing.token")
	t.Setenv("RISU_TEST_TOKEN", "  env-secret-0123456789abcdef0123456789\n")
	t.Setenv("RISU_TEST_EMPTY", "")

	tests := []struct {
		name       string
		secretYAML string
		wantSecret string
		wantErr    string
		wantPath   string
	}{
		{
			name:       "file without newline",
			secretYAML: "      token_file: " + plain + "\n",
			wantSecret: "file-secret-0123456789abcdef01234567",
		},
		{
			name:       "file trims one LF",
			secretYAML: "      token_file: " + lf + "\n",
			wantSecret: "file-secret-0123456789abcdef01234567",
		},
		{
			name:       "file trims one CRLF",
			secretYAML: "      token_file: " + crlf + "\n",
			wantSecret: "file-secret-0123456789abcdef01234567",
		},
		{
			name:       "env is trimmed",
			secretYAML: "      token_env: RISU_TEST_TOKEN\n",
			wantSecret: "env-secret-0123456789abcdef0123456789",
		},
		{
			name:       "missing file",
			secretYAML: "      token_file: " + missing + "\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token_file",
		},
		{
			name:       "unreadable file",
			secretYAML: "      token_file: " + dir + "\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token_file",
		},
		{
			name:       "empty file",
			secretYAML: "      token_file: " + empty + "\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token_file",
		},
		{
			name:       "empty file path",
			secretYAML: "      token_file: \"\"\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token_file",
		},
		{
			name:       "unset env",
			secretYAML: "      token_env: RISU_TEST_NOT_SET\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token_env",
		},
		{
			name:       "empty env",
			secretYAML: "      token_env: RISU_TEST_EMPTY\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token_env",
		},
		{
			name:       "empty env name",
			secretYAML: "      token_env: \"\"\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token_env",
		},
		{
			name:       "empty literal",
			secretYAML: "      token: \"\"\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token",
		},
		{
			name:       "literal with leading space",
			secretYAML: "      token: \" leading-secret\"\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token",
		},
		{
			name:       "literal with trailing space",
			secretYAML: "      token: \"trailing-secret \"\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token",
		},
		{
			name:       "literal with leading and trailing spaces",
			secretYAML: "      token: \" spaced-secret \"\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token",
		},
		{
			name:       "literal with trailing tab",
			secretYAML: "      token: \"tabbed-secret\\t\"\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token",
		},
		{
			name:       "literal with trailing newline",
			secretYAML: "      token: \"newlined-secret\\n\"\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0].token",
		},
		{
			name:       "no source",
			secretYAML: "",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0]",
		},
		{
			name:       "two sources",
			secretYAML: "      token: literal-token-0123456789abcdef0123\n      token_env: RISU_TEST_TOKEN\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0]",
		},
		{
			name:       "all three sources",
			secretYAML: "      token: literal-token-0123456789abcdef0123\n      token_file: " + plain + "\n      token_env: RISU_TEST_TOKEN\n",
			wantErr:    ErrAccessSecretInvalid,
			wantPath:   "access.tokens[0]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, accessToken("admin", tt.secretYAML))
			if tt.wantErr == "" {
				if diags.HasErrors() {
					t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
				}
				if cfg == nil || len(cfg.Access.Tokens) != 1 {
					t.Fatal("token did not resolve")
				}
				if got := cfg.Access.Tokens[0].Secret; got != tt.wantSecret {
					t.Errorf("Secret = %q, want %q", got, tt.wantSecret)
				}
				return
			}
			if cfg != nil {
				t.Fatal("Config must be nil when a secret cannot be resolved (§4.2, §11.1)")
			}
			if got := errorIDs(diags); len(got) != 1 || got[0] != tt.wantErr {
				t.Fatalf("error ids = %v, want [%s]", got, tt.wantErr)
			}
			if d := diags.Errors[0]; d.Path != tt.wantPath {
				t.Errorf("Path = %q, want %q", d.Path, tt.wantPath)
			}
			for _, d := range diags.Errors {
				for _, secret := range []string{
					"file-secret-0123456789abcdef01234567", "env-secret-0123456789abcdef0123456789",
					"leading-secret", "trailing-secret", "spaced-secret",
					"tabbed-secret", "newlined-secret",
				} {
					if strings.Contains(d.Message, secret) {
						t.Errorf("diagnostic message leaks the secret: %q", d.Message)
					}
				}
			}
		})
	}
}

// TestAccessStructuralErrors walks every access validation rule (§11.1, §11.3,
// §11.4). Each is structural: Config is nil and the diagnostic carries the
// stable id, the configuration path and, where it describes a credential, the
// token name as Resource.
func TestAccessStructuralErrors(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		wantErr  string
		wantPath string
		wantRes  string
	}{
		{
			name: "duplicate token name",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: admin
      token: one-0123456789abcdef0123456789ab
    - name: alice
      role: admin
      token: two-0123456789abcdef0123456789ab
`,
			wantErr:  ErrAccessDuplicateToken,
			wantPath: "access.tokens[1].name",
			wantRes:  "alice",
		},
		{
			name:     "unknown role",
			src:      accessToken("superuser", "      token: literal-token-0123456789abcdef0123\n"),
			wantErr:  ErrAccessUnknownRole,
			wantPath: "access.tokens[0].role",
			wantRes:  "alice",
		},
		{
			name:     "missing role",
			src:      accessResources + "\naccess:\n  tokens:\n    - name: alice\n      token: literal-token-0123456789abcdef0123\n",
			wantErr:  ErrAccessUnknownRole,
			wantPath: "access.tokens[0].role",
			wantRes:  "alice",
		},
		{
			name:     "missing token name",
			src:      accessResources + "\naccess:\n  tokens:\n    - role: admin\n      token: literal-token-0123456789abcdef0123\n",
			wantErr:  ErrInvalidValue,
			wantPath: "access.tokens[0].name",
		},
		{
			name: "missing grant type",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - id: web
`,
			wantErr:  ErrAccessInvalidGrant,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name: "unknown grant type",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - type: tree
          id: web
`,
			wantErr:  ErrAccessInvalidGrant,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name: "group grant with a kind",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - type: group
          kind: group
          id: web
`,
			wantErr:  ErrAccessInvalidGrant,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name: "resource grant without a kind",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - type: resource
          id: api
`,
			wantErr:  ErrAccessInvalidGrant,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name: "direct group grant naming a monitor",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - type: resource
          kind: group
          id: api
`,
			wantErr:  ErrAccessUnknownResource,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name: "grant of the wrong kind",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - type: group
          id: api
`,
			wantErr:  ErrAccessUnknownResource,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name: "missing grant id",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - type: group
`,
			wantErr:  ErrAccessUnknownResource,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name: "unknown grant resource",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - type: resource
          kind: monitor
          id: nope
`,
			wantErr:  ErrAccessUnknownResource,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name: "unknown grant kind",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - type: resource
          kind: cluster
          id: web
`,
			wantErr:  ErrAccessUnknownResource,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name: "duplicate grant",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - type: group
          id: web
        - type: group
          id: web
`,
			wantErr:  ErrAccessDuplicateGrant,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name: "admin with grants",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: admin
      token: literal-token-0123456789abcdef0123
      grants:
        - type: group
          id: web
`,
			wantErr:  ErrAccessGrantsForAdmin,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name: "non-admin without grants",
			src:  accessToken("viewer", "      token: literal-token-0123456789abcdef0123\n"),
			// The frozen Phase 6 id set has no access.missing_grants, so a
			// missing required scope is config.invalid_value.
			wantErr:  ErrInvalidValue,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
		{
			name:     "status-only without grants",
			src:      accessToken("status-only", "      token: literal-token-0123456789abcdef0123\n"),
			wantErr:  ErrInvalidValue,
			wantPath: "access.tokens[0].grants",
			wantRes:  "alice",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			if cfg != nil {
				t.Fatal("Config must be nil when the access block is invalid (§4.2)")
			}
			if got := errorIDs(diags); len(got) != 1 || got[0] != tt.wantErr {
				t.Fatalf("error ids = %v, want [%s] (%v)", got, tt.wantErr, messages(diags.Errors))
			}
			d := diags.Errors[0]
			if d.Path != tt.wantPath {
				t.Errorf("Path = %q, want %q", d.Path, tt.wantPath)
			}
			if d.Resource != tt.wantRes {
				t.Errorf("Resource = %q, want %q", d.Resource, tt.wantRes)
			}
		})
	}
}

// TestAccessValidGrants pins the accepted scopes: a group grant naming a group
// and a monitor grant naming a monitor, for the three non-admin roles.
func TestAccessValidGrants(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []Grant
	}{
		{
			name: "group grant descends",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - type: group
          id: web
`,
			want: []Grant{{Type: authz.GrantGroup, ID: "web"}},
		},
		{
			name: "monitor grant",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: operator
      token: literal-token-0123456789abcdef0123
      grants:
        - type: resource
          kind: monitor
          id: api
`,
			want: []Grant{{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "api"}},
		},
		{
			name: "group grant and direct grant of the same group",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: viewer
      token: literal-token-0123456789abcdef0123
      grants:
        - type: group
          id: web
        - type: resource
          kind: group
          id: web
`,
			want: []Grant{{Type: authz.GrantGroup, ID: "web"}, {Type: authz.GrantResource, Kind: model.KindGroup, ID: "web"}},
		},
		{
			name: "both kinds",
			src: accessResources + `
access:
  tokens:
    - name: alice
      role: status-only
      token: literal-token-0123456789abcdef0123
      grants:
        - type: resource
          kind: monitor
          id: api
        - type: group
          id: web
`,
			want: []Grant{{Type: authz.GrantResource, Kind: model.KindMonitor, ID: "api"}, {Type: authz.GrantGroup, ID: "web"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
			}
			if cfg == nil || len(cfg.Access.Tokens) != 1 {
				t.Fatal("token did not resolve")
			}
			got := cfg.Access.Tokens[0].Grants
			if len(got) != len(tt.want) {
				t.Fatalf("Grants = %+v, want %+v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("Grants[%d] = %+v, want %+v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// TestAccessAbsentIsFailClosed pins decision 6-8: a missing section is valid and
// resolves to the zero Access — no tokens, no public status.
func TestAccessAbsentIsFailClosed(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{"absent", accessResources},
		{"empty mapping", accessResources + "\naccess: {}\n"},
		{"null", accessResources + "\naccess:\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v", errorIDs(diags))
			}
			if cfg == nil {
				t.Fatal("Config is nil with no errors")
			}
			if cfg.Access.PublicStatus || len(cfg.Access.Tokens) != 0 {
				t.Errorf("Access = %+v, want the zero value", cfg.Access)
			}
		})
	}
}

// TestGroupPublished pins the group-level `published` flag: false by default,
// and both explicit values are honoured (§12.1).
func TestGroupPublished(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want bool
	}{
		{"default", "", false},
		{"explicit true", "    published: true\n", true},
		{"explicit false", "    published: false\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz

groups:
  - id: web
    policy: all
    members: [api]
` + tt.src
			cfg, diags := loadString(t, src)
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
			}
			if cfg == nil {
				t.Fatal("Config is nil with no errors")
			}
			g := cfg.GroupByID["web"]
			if g == nil {
				t.Fatal("group web did not resolve")
			}
			if g.Published != tt.want {
				t.Errorf("Published = %v, want %v", g.Published, tt.want)
			}
		})
	}
}

// TestAccessMergeAcrossFiles pins §2.3 for the section: a later file overrides
// `public_status` per key while `tokens:` appends in file order.
func TestAccessMergeAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"10-base.yaml": accessResources + `
access:
  public_status: true
  tokens:
    - name: alice
      role: admin
      token: one-0123456789abcdef0123456789ab
`,
		"20-override.yaml": `
access:
  public_status: false
  tokens:
    - name: bob
      role: admin
      token: two-0123456789abcdef0123456789ab
`,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	cfg, diags := Load(dir, Options{})
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
	}
	if cfg == nil {
		t.Fatal("Config is nil with no errors")
	}
	if cfg.Access.PublicStatus {
		t.Error("public_status = true; the later file's false must win")
	}
	if len(cfg.Access.Tokens) != 2 || cfg.Access.Tokens[0].Name != "alice" || cfg.Access.Tokens[1].Name != "bob" {
		t.Fatalf("Tokens = %+v, want alice then bob in file order", cfg.Access.Tokens)
	}
	if cfg.Access.Tokens[0].Secret != "one-0123456789abcdef0123456789ab" || cfg.Access.Tokens[1].Secret != "two-0123456789abcdef0123456789ab" {
		t.Errorf("secrets resolved to the wrong tokens: %q, %q", cfg.Access.Tokens[0].Secret, cfg.Access.Tokens[1].Secret)
	}
}

// TestAccessSecretSourceFields pins the source metadata: the resolved token
// says which of the three sources produced its secret, and carries the
// non-secret file path or variable name for the file and env cases. A
// configuration renderer needs this to redact without inventing a value.
func TestAccessSecretSourceFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "alice.token")
	if err := os.WriteFile(path, []byte("file-secret-0123456789abcdef01234567\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	t.Setenv("RISU_TEST_TOKEN", "env-secret-0123456789abcdef0123456789")

	tests := []struct {
		name   string
		secret string
		want   Token // only the source fields, Name/Role are checked separately
	}{
		{
			name:   "literal",
			secret: "      token: literal-secret-0123456789abcdef01234567\n",
			want:   Token{Source: SecretSourceLiteral},
		},
		{
			name:   "file",
			secret: "      token_file: " + path + "\n",
			want:   Token{Source: SecretSourceFile, SecretFile: path},
		},
		{
			name:   "env",
			secret: "      token_env: RISU_TEST_TOKEN\n",
			want:   Token{Source: SecretSourceEnv, SecretEnv: "RISU_TEST_TOKEN"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, accessToken("admin", tt.secret))
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
			}
			if cfg == nil || len(cfg.Access.Tokens) != 1 {
				t.Fatal("token did not resolve")
			}
			got := cfg.Access.Tokens[0]
			if got.Source != tt.want.Source {
				t.Errorf("Source = %q, want %q", got.Source, tt.want.Source)
			}
			if got.SecretFile != tt.want.SecretFile {
				t.Errorf("SecretFile = %q, want %q", got.SecretFile, tt.want.SecretFile)
			}
			if got.SecretEnv != tt.want.SecretEnv {
				t.Errorf("SecretEnv = %q, want %q", got.SecretEnv, tt.want.SecretEnv)
			}
			if got.Secret == "" {
				t.Error("Secret is empty after a successful load")
			}
		})
	}
}

// TestAuthzResolverConfig pins the conversion boundary (§11.5): credentials
// carry names, roles, resolved secrets and grants; Children returns a group's
// direct members including disabled ones and nothing for a non-group kind;
// Published holds exactly the resources flagged published.
func TestAuthzResolverConfig(t *testing.T) {
	const src = `
monitors:
  - id: api
    type: http
    url: https://example.com/healthz
    published: true
  - id: db
    type: tcp
    target: 10.0.0.9
    port: 5432
    enabled: false
  - id: internal
    type: http
    url: https://internal.example.com/healthz

groups:
  - id: web
    policy: all
    members: [api, db]
    published: true
  - id: hidden
    policy: all
    members: [internal]

access:
  public_status: true
  tokens:
    - name: alice
      role: viewer
      token: alice-secret-0123456789abcdef0123
      grants:
        - type: group
          id: web
        - type: resource
          kind: monitor
          id: internal
    - name: root
      role: admin
      token_env: RISU_TEST_ROOT
`
	t.Setenv("RISU_TEST_ROOT", "root-secret-0123456789abcdef0123456789")

	cfg, diags := loadString(t, src)
	if diags.HasErrors() {
		t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
	}
	if cfg == nil {
		t.Fatal("Config is nil with no errors")
	}

	rc := cfg.AuthzResolverConfig()
	if !rc.PublicStatus {
		t.Error("PublicStatus = false, want true")
	}

	if len(rc.Credentials) != 2 {
		t.Fatalf("len(Credentials) = %d, want 2", len(rc.Credentials))
	}
	alice := rc.Credentials[0]
	if alice.Name != "alice" || alice.Role != authz.RoleViewer || alice.Secret != "alice-secret-0123456789abcdef0123" {
		t.Errorf("Credentials[0] = %+v, want alice/viewer with its secret", alice)
	}
	wantGrants := []authz.Grant{{Type: authz.GrantGroup, ID: "web"}, {Type: authz.GrantResource, Kind: model.KindMonitor, ID: "internal"}}
	if len(alice.Grants) != len(wantGrants) {
		t.Fatalf("alice grants = %+v, want %+v", alice.Grants, wantGrants)
	}
	for i := range wantGrants {
		if alice.Grants[i] != wantGrants[i] {
			t.Errorf("alice.Grants[%d] = %+v, want %+v", i, alice.Grants[i], wantGrants[i])
		}
	}
	if root := rc.Credentials[1]; root.Name != "root" || root.Role != authz.RoleAdmin || root.Secret != "root-secret-0123456789abcdef0123456789" || len(root.Grants) != 0 {
		t.Errorf("Credentials[1] = %+v, want root/admin with no grants", root)
	}

	if rc.Children == nil {
		t.Fatal("Children is nil on a non-nil Config")
	}
	gotChildren := rc.Children(model.KindGroup, "web")
	wantChildren := []authz.ResourceRef{{Kind: model.KindMonitor, ID: "api"}, {Kind: model.KindMonitor, ID: "db"}}
	if len(gotChildren) != len(wantChildren) {
		t.Fatalf("Children(group, web) = %+v, want %+v", gotChildren, wantChildren)
	}
	for i := range wantChildren {
		if gotChildren[i] != wantChildren[i] {
			t.Errorf("Children(group, web)[%d] = %+v, want %+v", i, gotChildren[i], wantChildren[i])
		}
	}
	if got := rc.Children(model.KindMonitor, "api"); got != nil {
		t.Errorf("Children(monitor, api) = %+v, want nil", got)
	}
	if got := rc.Children(model.KindGroup, "nope"); got != nil {
		t.Errorf("Children(group, nope) = %+v, want nil", got)
	}

	wantPublished := map[authz.ResourceRef]bool{
		{Kind: model.KindMonitor, ID: "api"}: true,
		{Kind: model.KindGroup, ID: "web"}:   true,
	}
	if len(rc.Published) != len(wantPublished) {
		t.Fatalf("Published = %v, want %v", rc.Published, wantPublished)
	}
	for ref := range wantPublished {
		if !rc.Published[ref] {
			t.Errorf("Published is missing %+v", ref)
		}
	}
}

// TestAuthzResolverConfigNil pins nil-safety: a nil *Config yields the empty
// resolver config rather than a panic, which is what a caller that kept going
// after a structural error needs.
func TestAuthzResolverConfigNil(t *testing.T) {
	var cfg *Config
	rc := cfg.AuthzResolverConfig()
	if rc.PublicStatus || len(rc.Credentials) != 0 || rc.Children != nil || len(rc.Published) != 0 {
		t.Errorf("nil Config yielded %+v, want the zero ResolverConfig", rc)
	}

	empty := (&Config{}).AuthzResolverConfig()
	if empty.PublicStatus || len(empty.Credentials) != 0 || len(empty.Published) != 0 {
		t.Errorf("empty Config yielded %+v, want empty collections", empty)
	}
	if empty.Children == nil {
		t.Error("Children is nil for an empty but non-nil Config")
	}
	if got := empty.Children(model.KindGroup, "web"); got != nil {
		t.Errorf("empty Children returned %+v, want nil", got)
	}
}

// TestTokenSecretIsNeverSerialised pins the tags on Token.Secret: neither JSON
// nor YAML can emit the resolved value (§11.1, §14.2 gate 6).
func TestTokenSecretIsNeverSerialised(t *testing.T) {
	const secret = "s3cret-value"
	tok := Token{Name: "alice", Role: authz.RoleAdmin, Secret: secret, Grants: nil}

	yamlBytes, err := yaml.Marshal(tok)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	if strings.Contains(string(yamlBytes), secret) {
		t.Errorf("yaml output leaks the secret: %s", yamlBytes)
	}

	jsonBytes, err := json.Marshal(tok)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(jsonBytes), secret) {
		t.Errorf("json output leaks the secret: %s", jsonBytes)
	}
}

// TestAccessTokenMinimumLength pins the 32-character principal-token floor
// (Phase 2, §11.1). A shorter secret is a structural error naming the token; a
// 32-character secret loads; and a short token_file reports its path without
// echoing the secret it read.
func TestAccessTokenMinimumLength(t *testing.T) {
	const wantID = "access.token_short"

	short := strings.Repeat("a", 31)
	long := strings.Repeat("b", 32)

	dir := t.TempDir()
	shortFile := filepath.Join(dir, "alice.token")
	if err := os.WriteFile(shortFile, []byte(short+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}

	tests := []struct {
		name         string
		src          string
		wantID       string
		wantSecret   string
		wantContains []string
		wantMissing  []string
	}{
		{
			name:         "31-char literal is rejected",
			src:          accessToken("admin", "      token: "+short+"\n"),
			wantID:       wantID,
			wantContains: []string{"alice"},
		},
		{
			name:       "32-char literal is accepted",
			src:        accessToken("admin", "      token: "+long+"\n"),
			wantSecret: long,
		},
		{
			name:         "31-char token_file is rejected",
			src:          accessToken("admin", "      token_file: "+shortFile+"\n"),
			wantID:       wantID,
			wantContains: []string{"alice", shortFile},
			wantMissing:  []string{short},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, diags := loadString(t, tt.src)
			if tt.wantID == "" {
				if diags.HasErrors() {
					t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
				}
				if cfg == nil || len(cfg.Access.Tokens) != 1 {
					t.Fatal("token did not resolve")
				}
				if got := cfg.Access.Tokens[0].Secret; got != tt.wantSecret {
					t.Errorf("Secret = %q, want the %d-character token", got, len(tt.wantSecret))
				}
				return
			}

			if cfg != nil {
				t.Fatal("Config must be nil when a token violates the minimum length (§4.2)")
			}
			if got := errorIDs(diags); len(got) != 1 || got[0] != tt.wantID {
				t.Fatalf("error ids = %v, want [%s] (%v)", got, tt.wantID, messages(diags.Errors))
			}
			msg := diags.Errors[0].Message
			for _, want := range tt.wantContains {
				if !strings.Contains(msg, want) {
					t.Errorf("message %q does not contain %q", msg, want)
				}
			}
			for _, secret := range tt.wantMissing {
				if strings.Contains(msg, secret) {
					t.Errorf("message leaks the secret: %q", msg)
				}
			}
		})
	}
}

// TestAccessTokenEnvMinimumLength pins the 32-character floor on a principal
// secret sourced from `token_env:` (Phase 2, §11.1). The floor is the source's
// resolved value, not the variable name: a 31-character value is a structural
// error naming the principal and the variable (never the value), a 32-character
// value loads, and an unset variable keeps its existing missing-source
// diagnostic instead of being reported as short.
func TestAccessTokenEnvMinimumLength(t *testing.T) {
	const (
		envName  = "RISU_TEST_PRINCIPAL_TOKEN"
		wantID   = "access.token_short"
		wantPath = "access.tokens[0].token_env"
	)
	short := strings.Repeat("a", 31)
	long := strings.Repeat("b", 32)

	t.Run("31-char env value is rejected", func(t *testing.T) {
		t.Setenv(envName, short)
		cfg, diags := loadString(t, accessToken("admin", "      token_env: "+envName+"\n"))

		if cfg != nil {
			t.Fatal("Config must be nil when a token violates the minimum length (§4.2)")
		}
		if got := errorIDs(diags); len(got) != 1 || got[0] != wantID {
			t.Fatalf("error ids = %v, want [%s] (%v)", got, wantID, messages(diags.Errors))
		}
		d := findDiagnostic(t, diags.Errors, wantID)
		if d.Path != wantPath {
			t.Errorf("path = %q, want %q", d.Path, wantPath)
		}
		for _, want := range []string{"alice", envName, "31", "at least 32"} {
			if !strings.Contains(d.Message, want) {
				t.Errorf("message %q does not contain %q", d.Message, want)
			}
		}
		if strings.Contains(d.Message, short) {
			t.Errorf("message leaks the secret: %q", d.Message)
		}
	})

	t.Run("32-char env value is accepted", func(t *testing.T) {
		t.Setenv(envName, long)
		cfg, diags := loadString(t, accessToken("admin", "      token_env: "+envName+"\n"))

		if diags.HasErrors() {
			t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
		}
		if cfg == nil || len(cfg.Access.Tokens) != 1 {
			t.Fatal("token did not resolve")
		}
		if got := cfg.Access.Tokens[0].Secret; got != long {
			t.Errorf("Secret = %q, want the 32-character env value", got)
		}
		if got := cfg.Access.Tokens[0].Source; got != SecretSourceEnv {
			t.Errorf("Source = %q, want %q", got, SecretSourceEnv)
		}
	})

	t.Run("unset env keeps its missing-source diagnostic", func(t *testing.T) {
		// Set then unset so the temporary environment never leaks the variable
		// into another test and the testing package still restores the original.
		t.Setenv(envName, "placeholder")
		if err := os.Unsetenv(envName); err != nil {
			t.Fatalf("unset %s: %v", envName, err)
		}

		cfg, diags := loadString(t, accessToken("admin", "      token_env: "+envName+"\n"))

		if cfg != nil {
			t.Fatal("Config must be nil when the source is missing (§4.2)")
		}
		got := errorIDs(diags)
		if len(got) != 1 || got[0] != ErrAccessSecretInvalid {
			t.Fatalf("error ids = %v, want [%s] (%v)", got, ErrAccessSecretInvalid, messages(diags.Errors))
		}
		msg := diags.Errors[0].Message
		for _, want := range []string{envName, "not set"} {
			if !strings.Contains(msg, want) {
				t.Errorf("message %q does not contain %q", msg, want)
			}
		}
	})
}

func TestAccessPublicStatusCacheTTL(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		want    time.Duration
		wantErr string
	}{
		{name: "default when omitted", yaml: "", want: DefaultPublicStatusCacheTTL},
		{name: "explicit zero disables cache", yaml: "  public_status_cache_ttl: 0\n", want: 0},
		{name: "duration string", yaml: "  public_status_cache_ttl: 45s\n", want: 45 * time.Second},
		{name: "bare integer seconds", yaml: "  public_status_cache_ttl: 15\n", want: 15 * time.Second},
		{name: "max allowed", yaml: "  public_status_cache_ttl: 1h\n", want: MaxPublicStatusCacheTTL},
		{name: "negative rejected", yaml: "  public_status_cache_ttl: -1s\n", wantErr: ErrInvalidValue},
		{name: "above max rejected", yaml: "  public_status_cache_ttl: 2h\n", wantErr: ErrInvalidValue},
		{name: "invalid string rejected", yaml: "  public_status_cache_ttl: soon\n", wantErr: ErrInvalidValue},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := accessResources + "\naccess:\n  public_status: true\n" + tt.yaml
			cfg, diags := loadString(t, src)
			if tt.wantErr != "" {
				if cfg != nil {
					t.Fatal("expected nil config on invalid public_status_cache_ttl")
				}
				if got := errorIDs(diags); len(got) != 1 || got[0] != tt.wantErr {
					t.Fatalf("error ids = %v, want [%s] (%v)", got, tt.wantErr, messages(diags.Errors))
				}
				if diags.Errors[0].Path != "access.public_status_cache_ttl" {
					t.Errorf("path = %q, want access.public_status_cache_ttl", diags.Errors[0].Path)
				}
				return
			}
			if diags.HasErrors() {
				t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
			}
			if cfg.Access.PublicStatusCacheTTL != tt.want {
				t.Errorf("PublicStatusCacheTTL = %s, want %s", cfg.Access.PublicStatusCacheTTL, tt.want)
			}
		})
	}
}
