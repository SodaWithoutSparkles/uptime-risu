package config

import (
	"fmt"
	"strings"
	"testing"
)

func TestHTTPHeadersHostAndCanonicalDuplicates(t *testing.T) {
	t.Run("valid Host values", func(t *testing.T) {
		cases := []struct {
			name   string
			header string
			value  string
		}{
			{name: "hostname", header: "Host", value: "service.example"},
			{name: "lowercase hostname", header: "host", value: "service.example"},
			{name: "uppercase HOST", header: "HOST", value: "service.example"},
			{name: "trailing dot FQDN", header: "Host", value: "service.example."},
			{name: "trailing dot FQDN with port", header: "Host", value: "service.example.:8080"},
			{name: "hostname with port", header: "Host", value: "service.example:8443"},
			{name: "bracketed IPv6", header: "Host", value: "[::1]"},
			{name: "bracketed IPv6 with port", header: "Host", value: "[::1]:8080"},
			{name: "IPv4 with port", header: "Host", value: "127.0.0.1:8080"},
			{name: "label length 63", header: "Host", value: strings.Repeat("a", 63) + ".example"},
			{name: "hostname length 253", header: "Host", value: strings.Repeat("a.", 126) + "a"},
			{name: "hostname length 254 with trailing dot", header: "Host", value: strings.Repeat("a.", 126) + "a."},
			{name: "unspecified IPv4", header: "Host", value: "0.0.0.0"},
			{name: "uppercase bracketed IPv6", header: "Host", value: "[2001:DB8::1]"},
			{name: "empty Host", header: "Host", value: ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				src := fmt.Sprintf("monitors:\n  - id: web\n    type: http\n    url: https://example.com/health\n    headers:\n      %s: %q\n", tc.header, tc.value)
				cfg, diags := loadString(t, src)
				if diags.HasErrors() {
					t.Fatalf("unexpected errors: %v (%v)", errorIDs(diags), messages(diags.Errors))
				}
				if cfg == nil || cfg.MonitorByID["web"] == nil || cfg.MonitorByID["web"].HTTP == nil {
					t.Fatalf("expected resolved http monitor, got %+v", cfg)
				}
				if got := cfg.MonitorByID["web"].HTTP.Headers[tc.header]; got != tc.value {
					t.Errorf("Headers[%q] = %q, want %q", tc.header, got, tc.value)
				}
			})
		}
	})

	t.Run("invalid Host values", func(t *testing.T) {
		cases := []struct {
			name  string
			value string
		}{
			{name: "leading space", value: " service.example"},
			{name: "trailing space", value: "service.example "},
			{name: "whitespace only", value: "   "},
			{name: "path", value: "service.example/path"},
			{name: "backslash", value: `service.example\path`},
			{name: "query", value: "service.example?x=1"},
			{name: "fragment", value: "service.example#frag"},
			{name: "userinfo", value: "user@service.example"},
			{name: "empty port", value: "service.example:"},
			{name: "port zero", value: "service.example:0"},
			{name: "leading-zero port", value: "service.example:00080"},
			{name: "port too large", value: "service.example:65536"},
			{name: "port overflow", value: "service.example:999999999999999999999"},
			{name: "non-digit port", value: "service.example:abc"},
			{name: "non-ASCII", value: "café.example"},
			{name: "unbracketed IPv6", value: "::1"},
			{name: "scoped IPv6", value: "[fe80::1%eth0]"},
			{name: "percent-encoded scoped IPv6", value: "[fe80::1%25eth0]"},
			{name: "IPv4-mapped IPv6", value: "[::ffff:127.0.0.1]"},
			{name: "IPv4-mapped IPv6 hex", value: "[::ffff:7f00:1]"},
			{name: "empty bracketed IPv6", value: "[]"},
			{name: "bracketed IPv4", value: "[127.0.0.1]"},
			{name: "bracketed IPv6 empty port", value: "[::1]:"},
			{name: "bracketed IPv6 bad trailing", value: "[::1]extra"},
			{name: "leading dot", value: ".service.example"},
			{name: "double dot", value: "a..b.example"},
			{name: "double trailing dot", value: "service.example.."},
			{name: "single dot", value: "."},
			{name: "bare hyphen label", value: "-"},
			{name: "leading hyphen label", value: "-foo.example"},
			{name: "trailing hyphen label", value: "foo-.example"},
			{name: "middle hyphen label", value: "foo.-.bar"},
			{name: "IPv4 trailing dot", value: "127.0.0.1."},
			{name: "unspecified IPv4 trailing dot", value: "0.0.0.0."},
			{name: "IPv4 trailing dot with port", value: "127.0.0.1.:8080"},
			{name: "two-label IPv4 shorthand", value: "127.1"},
			{name: "three-label IPv4 shorthand", value: "127.0.1"},
			{name: "integer IPv4 shorthand", value: "2130706433"},
			{name: "all-numeric three labels", value: "999.999.999"},
			{name: "all-numeric five labels", value: "1.2.3.4.5"},
			{name: "IPv4 octet overflow", value: "256.256.256.256"},
			{name: "IPv4 leading zero", value: "127.0.0.01"},
			{name: "IPv4 leading zeros", value: "01.02.03.04"},
			{name: "label too long", value: strings.Repeat("a", 64) + ".example"},
			{name: "hostname too long", value: strings.Repeat("a.", 126) + "aa"},
			{name: "hostname too long with trailing dot", value: strings.Repeat("a.", 126) + "aa."},
			{name: "empty host with port", value: ":8080"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				src := fmt.Sprintf("monitors:\n  - id: web\n    type: http\n    url: https://example.com/health\n    headers:\n      Host: %q\n", tc.value)
				cfg, diags := loadString(t, src)
				if cfg != nil {
					t.Fatalf("expected nil Config for invalid Host %q", tc.value)
				}
				d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
				if d.Path != "monitors[0].headers.Host" {
					t.Errorf("Path = %q, want monitors[0].headers.Host", d.Path)
				}
				// "." appears in the fixed "(§5.2)" citation, not as an echoed value.
				if trimmed := strings.TrimSpace(tc.value); trimmed != "" && trimmed != "." && strings.Contains(d.Message, trimmed) {
					t.Errorf("diagnostic echoed Host value %q: %q", tc.value, d.Message)
				}
			})
		}
	})

	t.Run("duplicate canonical header names", func(t *testing.T) {
		cases := []struct {
			name     string
			headers  string
			wantPath string
		}{
			{
				name:     "Host and host",
				headers:  "      host: a.example\n      Host: b.example\n",
				wantPath: "monitors[0].headers.host",
			},
			{
				name:     "HOST and Host",
				headers:  "      Host: b.example\n      HOST: a.example\n",
				wantPath: "monitors[0].headers.Host",
			},
			{
				name:     "X-Probe and x-probe",
				headers:  "      x-probe: one\n      X-Probe: two\n",
				wantPath: "monitors[0].headers.x-probe",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				src := "monitors:\n  - id: web\n    type: http\n    url: https://example.com/health\n    headers:\n" + tc.headers
				cfg, diags := loadString(t, src)
				if cfg != nil {
					t.Fatal("expected nil Config for duplicate canonical headers")
				}
				d := findDiagnostic(t, diags.Errors, ErrInvalidValue)
				if d.Path != tc.wantPath {
					t.Errorf("Path = %q, want %q", d.Path, tc.wantPath)
				}
				if !strings.Contains(d.Message, "duplicate header") {
					t.Errorf("Message = %q, want duplicate header diagnostic", d.Message)
				}
			})
		}
	})

	t.Run("first invalid and second duplicate Host", func(t *testing.T) {
		src := "monitors:\n  - id: web\n    type: http\n    url: https://example.com/health\n    headers:\n      host: service.example\n      Host: service.example/path\n"
		cfg, diags := loadString(t, src)
		if cfg != nil {
			t.Fatal("expected nil Config for invalid and duplicate Host headers")
		}
		if len(diags.Errors) != 2 {
			t.Fatalf("got %d errors (%v), want 2", len(diags.Errors), messages(diags.Errors))
		}
		first, second := diags.Errors[0], diags.Errors[1]
		if first.ID != ErrInvalidValue || first.Path != "monitors[0].headers.Host" || !strings.Contains(first.Message, "invalid value for header") {
			t.Errorf("first diagnostic = %+v, want invalid value at monitors[0].headers.Host", first)
		}
		if strings.Contains(first.Message, "service.example/path") {
			t.Errorf("first diagnostic echoed Host value: %q", first.Message)
		}
		if second.ID != ErrInvalidValue || second.Path != "monitors[0].headers.host" || !strings.Contains(second.Message, "duplicate header") {
			t.Errorf("second diagnostic = %+v, want duplicate header at monitors[0].headers.host", second)
		}
	})
}

func TestReservedHistoryResourceID(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		wantPath string
	}{
		{
			name:     "monitor",
			src:      "monitors:\n  - id: history\n    type: http\n    url: https://example.com\n",
			wantPath: "monitors[0].id",
		},
		{
			name:     "group",
			src:      "monitors:\n  - id: web\n    type: http\n    url: https://example.com\ngroups:\n  - id: history\n    policy: all\n    members: [web]\n",
			wantPath: "groups[0].id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, diags := loadString(t, tc.src)
			if cfg != nil {
				t.Fatal("expected nil Config for reserved id history")
			}
			if got := errorIDs(diags); len(got) != 1 || got[0] != ErrInvalidValue {
				t.Fatalf("error ids = %v, want [%s] (%v)", got, ErrInvalidValue, messages(diags.Errors))
			}
			if diags.Errors[0].Path != tc.wantPath {
				t.Errorf("path = %q, want %q", diags.Errors[0].Path, tc.wantPath)
			}
		})
	}
}
