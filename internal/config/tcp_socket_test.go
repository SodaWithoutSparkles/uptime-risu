// Tests for the unix-domain-socket mode of the tcp monitor type (§5.2).
//
// A tcp monitor addresses exactly one endpoint: either target:port or a
// filesystem socket. The two are mutually exclusive, and a socket path is
// validated at load time so a configuration that could never be dialled is
// rejected as a structural error rather than turning every check into a
// config_error.
package config

import (
	"strings"
	"testing"
)

func TestTCPSocketResolves(t *testing.T) {
	cfg, diags := loadString(t, `
monitors:
  - id: docker
    type: tcp
    socket: /var/run/docker.sock
`)
	if len(diags.Errors) != 0 {
		t.Fatalf("errors = %v, want none", errorIDs(diags))
	}
	if len(cfg.Monitors) != 1 {
		t.Fatalf("monitors = %d, want 1", len(cfg.Monitors))
	}
	m := cfg.Monitors[0]
	if m.TCP == nil {
		t.Fatal("TCP block is nil")
	}
	if m.TCP.Socket != "/var/run/docker.sock" {
		t.Errorf("Socket = %q, want /var/run/docker.sock", m.TCP.Socket)
	}
	if m.TCP.Target != "" || m.TCP.Port != 0 {
		t.Errorf("Target/Port = %q/%d, want zero in socket mode", m.TCP.Target, m.TCP.Port)
	}
}

func TestTCPSocketRejectsInvalidConfiguration(t *testing.T) {
	long := "/run/" + strings.Repeat("a", maxUnixSocketPath)
	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "socket and target",
			src: `
monitors:
  - id: docker
    type: tcp
    socket: /var/run/docker.sock
    target: 127.0.0.1
`,
			want: "mutually exclusive",
		},
		{
			name: "socket and port",
			src: `
monitors:
  - id: docker
    type: tcp
    socket: /var/run/docker.sock
    port: 2375
`,
			want: "mutually exclusive",
		},
		{
			name: "neither mode",
			src: `
monitors:
  - id: docker
    type: tcp
`,
			want: "requires target and port, or socket",
		},
		{
			name: "relative path",
			src: `
monitors:
  - id: docker
    type: tcp
    socket: var/run/docker.sock
`,
			want: "absolute",
		},
		{
			name: "abstract socket",
			src: `
monitors:
  - id: docker
    type: tcp
    socket: "@risu"
`,
			want: "abstract",
		},
		{
			name: "whitespace",
			src: `
monitors:
  - id: docker
    type: tcp
    socket: "/var/run/do cker.sock"
`,
			want: "whitespace",
		},
		{
			name: "NUL",
			src: `
monitors:
  - id: docker
    type: tcp
    socket: "/var/run/docker\u0000.sock"
`,
			want: "NUL",
		},
		{
			name: "path too long",
			src: `
monitors:
  - id: docker
    type: tcp
    socket: "` + long + `"
`,
			want: "maximum",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)
			if cfg != nil {
				t.Fatal("Config must be nil when the socket block is invalid")
			}
			d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
			if !strings.Contains(d.Message, tc.want) {
				t.Errorf("message %q should mention %q", d.Message, tc.want)
			}
		})
	}
}

// TestTCPSocketMaxPathResolves: exactly 107 bytes is the Linux limit and must
// be accepted; only longer paths are rejected.
func TestTCPSocketMaxPathResolves(t *testing.T) {
	path := "/" + strings.Repeat("a", maxUnixSocketPath-1) // 107 bytes
	if len(path) != maxUnixSocketPath {
		t.Fatalf("fixture path is %d bytes, want %d", len(path), maxUnixSocketPath)
	}

	cfg, diags := loadString(t, `
monitors:
  - id: max-socket
    type: tcp
    socket: `+path+`
`)
	if len(diags.Errors) != 0 {
		t.Fatalf("errors = %v, want none", errorIDs(diags))
	}
	if got := cfg.Monitors[0].TCP.Socket; got != path {
		t.Errorf("Socket = %q, want the 107-byte path unchanged", got)
	}
}

// TestFingerprintTCPEmptySocketKeepsLegacyDigest pins the upgrade guarantee:
// the digest of a target:port monitor that predates unix-socket support must
// not move, or every existing installation would bump config_generation on
// upgrade (§6.6). The constants were computed with the pre-socket encoder.
func TestFingerprintTCPEmptySocketKeepsLegacyDigest(t *testing.T) {
	const src = `
monitors:
  - id: db
    type: tcp
    target: 127.0.0.1
    port: 5432
`
	const (
		legacyFingerprint             = "df8a3bd20ed7b6e5c062c79182cc960a09908b2c8e48ddd20734fecd595bd160"
		legacyPresentationFingerprint = "41eafcef853d0f4724ff229a7a6528189a975475336191481aa48dfa932c69d3"
	)
	cfg := loadFingerprintConfig(t, src)
	if got := cfg.Fingerprint(); got != legacyFingerprint {
		t.Errorf("Fingerprint = %q, want the pre-socket digest %q", got, legacyFingerprint)
	}
	if got := cfg.PresentationFingerprint(); got != legacyPresentationFingerprint {
		t.Errorf("PresentationFingerprint = %q, want the pre-socket digest %q", got, legacyPresentationFingerprint)
	}
}

// TestFingerprintTCPDistinguishesSocket pins the reload identity: switching a
// monitor between target:port and a socket, or changing the socket path, is a
// configuration change and must change the fingerprint.
func TestFingerprintTCPDistinguishesSocket(t *testing.T) {
	base := `
monitors:
  - id: db
    type: tcp
    socket: /var/run/docker.sock
`
	other := `
monitors:
  - id: db
    type: tcp
    socket: /run/docker.sock
`
	same := base

	a := loadFingerprintConfig(t, base).Fingerprint()
	b := loadFingerprintConfig(t, other).Fingerprint()
	c := loadFingerprintConfig(t, same).Fingerprint()

	if a == b {
		t.Error("fingerprint does not change when the socket path changes")
	}
	if a != c {
		t.Error("fingerprint changed for an identical socket configuration")
	}
}
