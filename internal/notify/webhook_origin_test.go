package notify

import (
	"net/url"
	"testing"
)

// TestSameOriginCanonical pins the redirect rule at the predicate: the
// comparison is scheme + canonical hostname + effective port, not the textual
// URL.Host. An omitted default port and its explicit spelling are the same
// origin (in both directions); anything else is refused.
func TestSameOriginCanonical(t *testing.T) {
	tests := []struct {
		name string
		orig string
		hop  string
		want bool
	}{
		// Default port omitted on one side, explicit on the other.
		{"http omitted vs explicit", "http://example.com/a", "http://example.com:80/a", true},
		{"http explicit vs omitted", "http://example.com:80/a", "http://example.com/a", true},
		{"https omitted vs explicit", "https://example.com/a", "https://example.com:443/a", true},
		{"https explicit vs omitted", "https://example.com:443/a", "https://example.com/a", true},
		// The effective port is numeric: leading zeros are the same port.
		{"https zero-padded default", "https://example.com:0443/a", "https://example.com/b", true},
		{"http zero-padded default", "http://example.com:080/a", "http://example.com/b", true},

		// Port zero is not a default: it is compared like any other number.
		{"port zero is not the default", "https://example.com:0/a", "https://example.com/a", false},
		{"port zero equals port zero", "https://example.com:0/a", "https://example.com:0/b", true},

		// Scheme and host are case-insensitive in the URL grammar.
		{"scheme and host case", "HTTPS://Example.COM/a", "https://example.com:443/b", true},

		// Userinfo, path, query and fragment are not part of the authority.
		{"userinfo path query fragment", "http://user:pass@example.com/a?x=1#f", "http://example.com:80/b?y=2", true},

		// IPv6: brackets are literal syntax, Hostname() yields the address.
		{"ipv6 default port", "https://[2001:db8::1]/a", "https://[2001:db8::1]:443/b", true},
		{"ipv6 loopback", "http://[::1]:80/a", "http://[::1]/b", true},
		{"ipv6 loopback default https", "https://[2001:db8::1]:443/a", "https://[2001:db8::1]/b", true},

		// A zone is an interface name, and the OS resolves it case-sensitively:
		// two spellings can reach different hosts at the same address, so any
		// scoped authority refuses the hop — even a byte-identical one.
		{"ipv6 zone case differs", "http://[fe80::1%25eth0]/a", "http://[fe80::1%25ETH0]/b", false},
		{"ipv6 zone identical", "http://[fe80::1%25eth0]/a", "http://[fe80::1%25eth0]/b", false},
		{"ipv6 zone on original only", "http://[fe80::1%25eth0]/a", "http://[fe80::1]/b", false},
		{"ipv6 zone on hop only", "http://[fe80::1]/a", "http://[fe80::1%25eth0]/b", false},

		// Different port is a different origin.
		{"different port", "http://example.com:80/a", "http://example.com:8080/a", false},
		{"different https port", "https://example.com:443/a", "https://example.com:444/a", false},
		{"https to http", "https://example.com/a", "http://example.com/a", false},
		{"default port vs other scheme default", "https://example.com:443/a", "http://example.com:443/a", false},

		// A subdomain is another hostname, not another spelling.
		{"subdomain", "https://example.com/a", "https://api.example.com/a", false},
		{"parent domain", "https://api.example.com/a", "https://example.com/a", false},

		// A non-ASCII spelling is refused even against itself: the transport
		// may resolve it through IDNA to a name this comparison never sees.
		{"non-ascii hostname", "https://bücher.example/a", "https://bücher.example/a", false},
		{"non-ascii against punycode", "https://bücher.example/a", "https://xn--bcher-kva.example/a", false},
		// U+212A lowercases to ASCII "k"; the non-ASCII check must run first.
		{"non-ascii that lowercases to ascii", "https://\u212aelvin.example/a", "https://kelvin.example/a", false},

		// Only http and https can be compared.
		{"ftp scheme", "ftp://example.com/a", "ftp://example.com/a", false},
		{"empty scheme", "/relative", "/relative", false},

		// No hostname means no authority to compare.
		{"empty hostname", "http:///a", "http:///b", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig, err := url.Parse(tt.orig)
			if err != nil {
				t.Fatalf("parse original %q: %v", tt.orig, err)
			}
			hop, err := url.Parse(tt.hop)
			if err != nil {
				t.Fatalf("parse hop %q: %v", tt.hop, err)
			}
			if got := sameOrigin(orig, hop); got != tt.want {
				t.Errorf("sameOrigin(%q, %q) = %v, want %v", tt.orig, tt.hop, got, tt.want)
			}
		})
	}
}

// TestSameOriginRefusesInvalidPort covers URLs that reach the predicate without
// a usable numeric port. url.Parse rejects these spellings, but a hand-built
// *url.URL (or a future parser change) must not be treated as a default port.
func TestSameOriginRefusesInvalidPort(t *testing.T) {
	tests := []struct {
		name string
		host string
	}{
		{"non-numeric port", "example.com:abc"},
		{"empty port with colon", "example.com:"},
		{"negative port", "example.com:-1"},
		{"out of range port", "example.com:65536"},
		{"ipv6 empty port with colon", "[2001:db8::1]:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := &url.URL{Scheme: "https", Host: tt.host}
			if sameOrigin(u, u) {
				t.Errorf("sameOrigin(%q, %q) = true, want false", tt.host, tt.host)
			}
		})
	}
}

// TestSameOriginRefusesInvalidHopScheme proves a hop whose scheme is not
// http/https is refused even when the original is valid.
func TestSameOriginRefusesInvalidHopScheme(t *testing.T) {
	orig, err := url.Parse("https://example.com/a")
	if err != nil {
		t.Fatalf("parse original: %v", err)
	}
	hop, err := url.Parse("ftp://example.com/a")
	if err != nil {
		t.Fatalf("parse hop: %v", err)
	}
	if sameOrigin(orig, hop) {
		t.Error("sameOrigin accepted an ftp hop")
	}
}
