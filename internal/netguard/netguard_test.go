// Tests for the outbound private-address policy.
//
// Every expectation is a transcription of the Phase 1 action plan's "Contract"
// section: the blocked sentinel is matched with errors.Is, the diagnostic names
// the address, and the policy is applied at dial time so a resolved address is
// authoritative. The tests never leave the loopback interface.
package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestPrivate is the address table from the action plan. Private covers
// loopback, RFC1918, CGNAT, link-local, ULA, unspecified, the other IANA
// special-purpose ranges that are not globally reachable, and the IPv4-mapped
// form of any of those; everything else is public.
func TestPrivate(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"127.0.0.1", true},
		{"::1", true},
		{"10.0.0.1", true},
		{"172.16.0.5", true},
		{"172.31.255.255", true},
		{"192.168.1.1", true},
		{"169.254.1.1", true},
		{"169.254.169.254", true},
		{"fe80::1", true},
		{"fd00::1", true},
		{"100.64.0.1", true},
		{"0.0.0.0", true},
		{"::", true},
		{"::ffff:127.0.0.1", true},

		// IANA special-purpose IPv4 ranges that are not globally reachable.
		{"0.1.2.3", true},         // 0.0.0.0/8
		{"0.255.255.255", true},   // 0.0.0.0/8, last address
		{"192.0.0.1", true},       // 192.0.0.0/24
		{"192.0.0.255", true},     // 192.0.0.0/24, last address
		{"192.0.2.1", true},       // 192.0.2.0/24
		{"192.0.2.255", true},     // 192.0.2.0/24, last address
		{"192.88.99.1", true},     // 192.88.99.0/24
		{"198.18.0.1", true},      // 198.18.0.0/15
		{"198.19.255.255", true},  // 198.18.0.0/15, last address
		{"198.51.100.1", true},    // 198.51.100.0/24
		{"203.0.113.1", true},     // 203.0.113.0/24
		{"240.0.0.1", true},       // 240.0.0.0/4
		{"255.255.255.255", true}, // 240.0.0.0/4, last address

		// The globally reachable exceptions inside the denied IPv4 ranges.
		{"192.0.0.9", false},
		{"192.0.0.10", false},
		{"192.31.196.1", false},
		{"192.52.193.1", false},
		{"192.175.48.1", false},

		// IANA special-purpose IPv6 ranges that are not globally reachable.
		{"100::1", true},                                 // 100::/64
		{"100:0:0:1::1", true},                           // 100:0:0:1::/64
		{"2001::1", true},                                // 2001::/32 (Teredo)
		{"2001:2::1", true},                              // 2001:2::/48
		{"2001:10::1", true},                             // 2001:10::/28 (ORCHIDv1)
		{"2001:1f:ffff::1", true},                        // 2001:10::/28, last /28
		{"2001:20::1", true},                             // 2001:20::/28 (ORCHIDv2)
		{"2001:2f:ffff::1", true},                        // 2001:20::/28, last /28
		{"2001:db8::1", true},                            // 2001:db8::/32
		{"3fff::1", true},                                // 3fff::/20
		{"3fff:fff:ffff:ffff:ffff:ffff:ffff:ffff", true}, // 3fff::/20, last address
		{"5f00::1", true},                                // 5f00::/16

		// Globally reachable exceptions in the neighbouring 2001::/16 space.
		{"2001:1::1", false},
		{"2001:3::1", false},
		{"2001:4:112::1", false},
		{"100:0:0:2::1", false}, // outside both 100::/64 prefixes
		{"3fff:1000::1", false}, // just past the 3fff::/20 prefix

		// An IPv4 address embedded in a NAT64 or 6to4 prefix is judged by the
		// IPv4 rules.
		{"64:ff9b::a9fe:a9fe", true},        // 64:ff9b::/96, embeds 169.254.169.254
		{"64:ff9b:1:a00:1::", true},         // 64:ff9b:1::/48, embeds 10.0.0.1 at bits 48..79
		{"64:ff9b:1:a00:1:0:808:808", true}, // 64:ff9b:1::/48, embeds 10.0.0.1; public-looking suffix
		{"2002:7f00:1::", true},             // 2002::/16, embeds 127.0.0.1
		{"2002:a00:1::", true},              // 2002::/16, embeds 10.0.0.1
		{"64:ff9b::808:808", false},         // 64:ff9b::/96, embeds 8.8.8.8
		{"64:ff9b:1:808:808::", false},      // 64:ff9b:1::/48, embeds 8.8.8.8 at bits 48..79
		{"2002:808:808::", false},           // 2002::/16, embeds 8.8.8.8

		{"8.8.8.8", false},
		{"1.1.1.1", false},
		{"93.184.216.34", false},
		{"2001:4860:4860::8888", false},
	}

	for _, tc := range cases {
		t.Run(tc.ip, func(t *testing.T) {
			ip := net.ParseIP(tc.ip)
			if ip == nil {
				t.Fatalf("net.ParseIP(%q) returned nil; the table is malformed", tc.ip)
			}
			if got := Private(ip); got != tc.want {
				t.Errorf("Private(%s) = %v, want %v", tc.ip, got, tc.want)
			}
		})
	}
}

func TestCheckIP(t *testing.T) {
	t.Run("private address is blocked", func(t *testing.T) {
		err := CheckIP(net.ParseIP("127.0.0.1"), false)
		if err == nil {
			t.Fatal("CheckIP(127.0.0.1, false) = nil, want a blocked-private error")
		}
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Errorf("errors.Is(%v, ErrBlockedPrivate) = false, want true", err)
		}
		const want = "blocked private address 127.0.0.1: allow_private is false"
		if err.Error() != want {
			t.Errorf("message = %q, want %q", err.Error(), want)
		}
	})

	t.Run("public address is allowed", func(t *testing.T) {
		if err := CheckIP(net.ParseIP("8.8.8.8"), false); err != nil {
			t.Errorf("CheckIP(8.8.8.8, false) = %v, want nil", err)
		}
	})

	t.Run("allow private short-circuits the check", func(t *testing.T) {
		if err := CheckIP(net.ParseIP("10.0.0.1"), true); err != nil {
			t.Errorf("CheckIP(10.0.0.1, true) = %v, want nil", err)
		}
	})

	// A nil address is what a caller passes when it has no resolved address to
	// judge. The policy blocks addresses, not the absence of one, so this is
	// deliberately not a blocked-private error. Documented in the test name
	// because the choice is part of the contract.
	t.Run("nil address is not blocked", func(t *testing.T) {
		if err := CheckIP(nil, false); err != nil {
			t.Errorf("CheckIP(nil, false) = %v, want nil", err)
		}
	})
}

// TestDialer proves the guard is enforced at dial time against the address that
// is actually connected to, not against a configuration string.
func TestDialer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	defer ln.Close()

	t.Run("loopback is blocked by default", func(t *testing.T) {
		d := Dialer(false, time.Second, nil)
		if d.base.Timeout != time.Second {
			t.Errorf("Timeout = %s, want %s", d.base.Timeout, time.Second)
		}
		conn, err := d.DialContext(context.Background(), "tcp", ln.Addr().String())
		if conn != nil {
			conn.Close()
			t.Fatal("dial reached a private address with allow_private false")
		}
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Fatalf("dial error = %v, want errors.Is(err, ErrBlockedPrivate)", err)
		}
	})

	t.Run("allow private connects", func(t *testing.T) {
		d := Dialer(true, time.Second, nil)
		if d.base.Timeout != time.Second {
			t.Errorf("Timeout = %s, want %s", d.base.Timeout, time.Second)
		}
		conn, err := d.DialContext(context.Background(), "tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("dial with allow_private true: %v", err)
		}
		conn.Close()
	})
}

// TestTransport proves an HTTP client built on Transport inherits the guard,
// which is also what makes redirect hops guarded.
func TestTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Run("loopback is blocked by default", func(t *testing.T) {
		tr := Transport(context.Background(), false, nil, nil)
		defer tr.CloseIdleConnections()

		client := &http.Client{Transport: tr, Timeout: 2 * time.Second}
		resp, err := client.Get(srv.URL)
		if err == nil {
			resp.Body.Close()
			t.Fatalf("GET %s succeeded, want a blocked-private error", srv.URL)
		}
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Fatalf("GET error = %v, want errors.Is(err, ErrBlockedPrivate)", err)
		}
	})

	t.Run("allow private returns 200", func(t *testing.T) {
		tr := Transport(context.Background(), true, nil, nil)
		defer tr.CloseIdleConnections()

		client := &http.Client{Transport: tr, Timeout: 2 * time.Second}
		resp, err := client.Get(srv.URL)
		if err != nil {
			t.Fatalf("GET with allow_private true: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("status = %d, want 200", resp.StatusCode)
		}
	})
}

// TestDialerScopedIPv6 proves the dial-time hook sees through the "[addr]:port"
// form and an IPv6 zone suffix. Without the zone strip, net.ParseIP fails and
// the address would slip past the policy.
func TestDialerScopedIPv6(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		address   string
		wantBlock bool
	}{
		{"scoped link-local", "[fe80::1%eth0]:443", true},
		{"scoped public", "[2001:4860:4860::8888%eth0]:443", false},
		{"bracketed loopback", "[::1]:443", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Dialer(false, time.Second, nil)
			err := d.base.ControlContext(ctx, "tcp", tc.address, nil)
			if tc.wantBlock {
				if !errors.Is(err, ErrBlockedPrivate) {
					t.Fatalf("ControlContext(%q) = %v, want ErrBlockedPrivate", tc.address, err)
				}
				return
			}
			if err != nil {
				t.Errorf("ControlContext(%q) = %v, want nil", tc.address, err)
			}
		})
	}
}

// TestPin pins the resolver contract Pin adds for external commands: the
// returned address is numeric and built from the parsed address, every answer
// is checked, an IPv6 zone is preserved, and an IPv4 "%" suffix is refused.
func TestPin(t *testing.T) {
	ctx := context.Background()

	t.Run("private literal is blocked", func(t *testing.T) {
		_, err := Pin(ctx, "127.0.0.1", false, nil)
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Fatalf("Pin(127.0.0.1, false) = %v, want ErrBlockedPrivate", err)
		}
	})

	t.Run("public literal is returned unchanged", func(t *testing.T) {
		got, err := Pin(ctx, "8.8.8.8", false, nil)
		if err != nil {
			t.Fatalf("Pin(8.8.8.8, false): %v", err)
		}
		if got != "8.8.8.8" {
			t.Errorf("Pin(8.8.8.8, false) = %q, want 8.8.8.8", got)
		}
	})

	t.Run("scoped link-local literal is blocked", func(t *testing.T) {
		_, err := Pin(ctx, "fe80::1%eth0", false, nil)
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Fatalf("Pin(fe80::1%%eth0, false) = %v, want ErrBlockedPrivate", err)
		}
	})

	// An allowed literal passes through with its zone intact: a numeric address
	// with a zone is what an external command needs for a link-local target.
	t.Run("allowed scoped literal passes through unchanged", func(t *testing.T) {
		got, err := Pin(ctx, "fe80::1%eth0", true, nil)
		if err != nil {
			t.Fatalf("Pin(fe80::1%%eth0, true): %v", err)
		}
		if got != "fe80::1%eth0" {
			t.Errorf("Pin(fe80::1%%eth0, true) = %q, want fe80::1%%eth0", got)
		}
	})

	t.Run("scoped public literal is returned unchanged", func(t *testing.T) {
		const want = "2001:4860:4860::8888%eth0"
		got, err := Pin(ctx, want, false, nil)
		if err != nil {
			t.Fatalf("Pin(%s, false): %v", want, err)
		}
		if got != want {
			t.Errorf("Pin(%s, false) = %q, want %q", want, got, want)
		}
	})

	t.Run("scoped literal is rebuilt from the parsed address", func(t *testing.T) {
		got, err := Pin(ctx, "fe80:0:0:0:0:0:0:1%eth0", true, nil)
		if err != nil {
			t.Fatalf("Pin(fe80:0:0:0:0:0:0:1%%eth0, true): %v", err)
		}
		if want := "fe80::1%eth0"; got != want {
			t.Errorf("Pin(fe80:0:0:0:0:0:0:1%%eth0, true) = %q, want the parsed spelling %q", got, want)
		}
	})

	t.Run("bracketed literal loses its brackets", func(t *testing.T) {
		got, err := Pin(ctx, "[::1]", true, nil)
		if err != nil {
			t.Fatalf("Pin([::1], true): %v", err)
		}
		if got != "::1" {
			t.Errorf("Pin([::1], true) = %q, want ::1", got)
		}
	})

	t.Run("bracketed public literal loses its brackets", func(t *testing.T) {
		got, err := Pin(ctx, "[2001:db8::1]", true, nil)
		if err != nil {
			t.Fatalf("Pin([2001:db8::1], true): %v", err)
		}
		if got != "2001:db8::1" {
			t.Errorf("Pin([2001:db8::1], true) = %q, want 2001:db8::1", got)
		}
	})

	// A %suffix on an IPv4 address is not a zone: ping and dig would interpret
	// it however the host's libc does. The raw host must never come back, even
	// when the address is permitted.
	t.Run("IPv4 zone suffix is never returned", func(t *testing.T) {
		cases := []struct {
			host         string
			allowPrivate bool
		}{
			{"127.0.0.1%eth0", true},
			{"1.2.3.4%x%y", true},
			{"1.2.3.4%x", false},
		}
		for _, tc := range cases {
			got, err := Pin(ctx, tc.host, tc.allowPrivate, nil)
			if err == nil && got == tc.host {
				t.Errorf("Pin(%q, %v) = %q, want an error or a normalised address", tc.host, tc.allowPrivate, got)
			}
			if err == nil && net.ParseIP(got) == nil {
				t.Errorf("Pin(%q, %v) = %q, want a numeric address", tc.host, tc.allowPrivate, got)
			}
		}
	})

	// A zone is only meaningful on IPv6, and only when the kernel could accept
	// it as an interface name: empty, embedded "%", whitespace and "/" are
	// rejected rather than handed to an external command.
	t.Run("malformed IPv6 zone is rejected", func(t *testing.T) {
		for _, host := range []string{"fe80::1%%", "fe80::1%", "fe80::1%eth 0", "fe80::1%eth0/x"} {
			if _, err := Pin(ctx, host, true, nil); err == nil {
				t.Errorf("Pin(%q, true) = nil error, want the zone rejected", host)
			}
		}
	})

	t.Run("name is pinned to a numeric answer", func(t *testing.T) {
		got, err := Pin(ctx, "localhost", true, nil)
		if err != nil {
			t.Fatalf("Pin(localhost, true): %v", err)
		}
		if got == "localhost" || net.ParseIP(got) == nil {
			t.Errorf("Pin(localhost, true) = %q, want a numeric address", got)
		}
	})

	t.Run("private name is blocked", func(t *testing.T) {
		_, err := Pin(ctx, "localhost", false, nil)
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Fatalf("Pin(localhost, false) = %v, want ErrBlockedPrivate", err)
		}
	})

	t.Run("resolver error is returned unchanged", func(t *testing.T) {
		// A cancelled context makes the resolver fail without network access, so
		// the test stays hermetic and fast.
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := Pin(cancelled, "this-name-does-not-exist-risu-test.invalid", false, nil)
		if err == nil {
			t.Fatal("Pin of an unresolvable name = nil error, want the resolver error")
		}
		if errors.Is(err, ErrBlockedPrivate) {
			t.Errorf("Pin of an unresolvable name = %v, want a resolver error, not a blocked address", err)
		}
	})
}

// TestTransportIsDirectOnly: the guarded transport must not inherit
// http.DefaultTransport's ProxyFromEnvironment, or the hook would validate the
// proxy instead of the destination.
func TestTransportIsDirectOnly(t *testing.T) {
	for _, allowPrivate := range []bool{false, true} {
		if proxy := Transport(context.Background(), allowPrivate, nil, nil).Proxy; proxy != nil {
			t.Errorf("Transport(%v).Proxy is set, want nil (direct connections only)", allowPrivate)
		}
	}
}

// TestTransportIgnoresEnvironmentProxy proves the direct-only contract
// behaviourally, not just by inspecting Proxy: with HTTP_PROXY and HTTPS_PROXY
// set, a permitted destination is still reached directly and the proxy records
// no request.
func TestTransportIgnoresEnvironmentProxy(t *testing.T) {
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()

	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)

	tr := Transport(context.Background(), true, nil, nil)
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("GET %s: %v", target.URL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if got := targetHits.Load(); got != 1 {
		t.Errorf("target saw %d request(s), want 1", got)
	}
	if got := proxyHits.Load(); got != 0 {
		t.Errorf("proxy saw %d request(s), want 0 (the transport must be direct-only)", got)
	}
}

// TestTransportRedirectToPrivateBlocked proves a redirect hop reuses the same
// DialContext hook, so hop 2 is subject to the policy even when hop 1 was
// allowed. The first dial is deliberately allowed and the second is guarded;
// the redirect destination (the metadata service) is never contacted.
func TestTransportRedirectToPrivateBlocked(t *testing.T) {
	const privateURL = "http://169.254.169.254/latest/meta-data/"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, privateURL, http.StatusFound)
	}))
	defer srv.Close()

	tr := Transport(context.Background(), true, nil, nil)
	firstAllowed := Dialer(true, time.Second, nil)
	guarded := Dialer(false, time.Second, nil)
	var mu sync.Mutex
	first := true
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		hop := first
		first = false
		mu.Unlock()
		if hop {
			return firstAllowed.DialContext(ctx, network, address)
		}
		return guarded.DialContext(ctx, network, address)
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	resp, err := client.Get(srv.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("GET followed a redirect to a private address, want ErrBlockedPrivate")
	}
	if !errors.Is(err, ErrBlockedPrivate) {
		t.Fatalf("GET error = %v, want errors.Is(err, ErrBlockedPrivate)", err)
	}
}

func TestCheckHost(t *testing.T) {
	ctx := context.Background()

	t.Run("localhost is blocked", func(t *testing.T) {
		err := CheckHost(ctx, "localhost", false, nil)
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Fatalf("CheckHost(localhost, false) = %v, want ErrBlockedPrivate", err)
		}
	})

	t.Run("ipv4 literal is blocked", func(t *testing.T) {
		err := CheckHost(ctx, "127.0.0.1", false, nil)
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Fatalf("CheckHost(127.0.0.1, false) = %v, want ErrBlockedPrivate", err)
		}
	})

	t.Run("bracketed ipv6 literal is blocked", func(t *testing.T) {
		err := CheckHost(ctx, "[::1]", false, nil)
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Fatalf("CheckHost([::1], false) = %v, want ErrBlockedPrivate", err)
		}
	})

	// A zone suffix is not part of the address. net.ParseIP rejects it, so a
	// naive literal check would skip the policy entirely.
	t.Run("scoped link-local literal is blocked", func(t *testing.T) {
		err := CheckHost(ctx, "fe80::1%eth0", false, nil)
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Fatalf("CheckHost(fe80::1%%eth0, false) = %v, want ErrBlockedPrivate", err)
		}
	})

	t.Run("bracketed scoped link-local literal is blocked", func(t *testing.T) {
		err := CheckHost(ctx, "[fe80::1%eth0]", false, nil)
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Fatalf("CheckHost([fe80::1%%eth0], false) = %v, want ErrBlockedPrivate", err)
		}
	})

	// A zone on a public address is still a public address.
	t.Run("scoped public literal is allowed", func(t *testing.T) {
		if err := CheckHost(ctx, "2001:4860:4860::8888%eth0", false, nil); err != nil {
			t.Errorf("CheckHost(2001:4860:4860::8888%%eth0, false) = %v, want nil", err)
		}
	})

	t.Run("allow private resolves a loopback name", func(t *testing.T) {
		if err := CheckHost(ctx, "127.0.0.1", true, nil); err != nil {
			t.Errorf("CheckHost(127.0.0.1, true) = %v, want nil", err)
		}
	})

	// A literal public address needs no resolver, so this case stays hermetic.
	t.Run("public literal is allowed", func(t *testing.T) {
		if err := CheckHost(ctx, "8.8.8.8", false, nil); err != nil {
			t.Errorf("CheckHost(8.8.8.8, false) = %v, want nil", err)
		}
	})
}
