package netguard

// Tests for family-matched pinning, source-bound resolution and IPv6 zone
// validation (Phase 20, items 1, 3 and 4).
//
// A configured source address has a family. BusyBox ping silently drops an -I
// argument of the other family and uses the route default, so a check could
// pass from the wrong network. Every resolved answer must therefore be selected
// by the source's family, and a lookup must leave through the source, not the
// default route.
//
// The tests are hermetic: resolution is replaced through the LookupIPAddr seam,
// and the few sockets they open live on the loopback interface.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// withLookup replaces the resolution seam for one test.
func withLookup(t *testing.T, fn func(context.Context, string, *Source) ([]net.IPAddr, error)) {
	t.Helper()
	prev := LookupIPAddr
	LookupIPAddr = fn
	t.Cleanup(func() { LookupIPAddr = prev })
}

// answers builds a resolution result from literal addresses.
func answers(ips ...string) []net.IPAddr {
	out := make([]net.IPAddr, 0, len(ips))
	for _, raw := range ips {
		ip := net.ParseIP(raw)
		if ip == nil {
			panic("bad test address " + raw)
		}
		out = append(out, net.IPAddr{IP: ip})
	}
	return out
}

func TestPinFamilySelection(t *testing.T) {
	ctx := context.Background()
	v4, err := ParseSource("10.8.0.2")
	if err != nil {
		t.Fatal(err)
	}
	v6, err := ParseSource("2001:db8::2")
	if err != nil {
		t.Fatal(err)
	}

	// A dual-stack answer: the AAAA comes first, so returning "the first
	// answer" would pick the wrong network for an IPv4 source.
	dual := func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return answers("2001:4860:4860::9", "93.184.216.34"), nil
	}
	only4 := func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return answers("93.184.216.34"), nil
	}
	only6 := func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return answers("2001:4860:4860::9"), nil
	}

	t.Run("IPv4 source selects the A answer", func(t *testing.T) {
		withLookup(t, dual)
		got, err := Pin(ctx, "example.test", false, v4)
		if err != nil {
			t.Fatalf("Pin: %v", err)
		}
		if got != "93.184.216.34" {
			t.Errorf("Pin = %q, want the IPv4 answer 93.184.216.34", got)
		}
	})

	t.Run("IPv6 source selects the AAAA answer", func(t *testing.T) {
		withLookup(t, dual)
		got, err := Pin(ctx, "example.test", false, v6)
		if err != nil {
			t.Fatalf("Pin: %v", err)
		}
		if got != "2001:4860:4860::9" {
			t.Errorf("Pin = %q, want the IPv6 answer 2001:4860:4860::9", got)
		}
	})

	t.Run("no source keeps the first answer", func(t *testing.T) {
		withLookup(t, dual)
		got, err := Pin(ctx, "example.test", false, nil)
		if err != nil {
			t.Fatalf("Pin: %v", err)
		}
		if got != "2001:4860:4860::9" {
			t.Errorf("Pin = %q, want the first answer 2001:4860:4860::9", got)
		}
	})

	// A fixed error names the family the source requires so an operator can
	// tell the two families apart without reading the log twice.
	t.Run("single-family A with an IPv6 source fails", func(t *testing.T) {
		withLookup(t, only4)
		_, err := Pin(ctx, "example.test", false, v6)
		if !errors.Is(err, ErrNoMatchingFamily) {
			t.Fatalf("Pin error = %v, want ErrNoMatchingFamily", err)
		}
		if !strings.Contains(err.Error(), "IPv6") {
			t.Errorf("message %q does not name the required IPv6 family", err)
		}
	})

	t.Run("single-family AAAA with an IPv4 source fails", func(t *testing.T) {
		withLookup(t, only6)
		_, err := Pin(ctx, "example.test", false, v4)
		if !errors.Is(err, ErrNoMatchingFamily) {
			t.Fatalf("Pin error = %v, want ErrNoMatchingFamily", err)
		}
		if !strings.Contains(err.Error(), "IPv4") {
			t.Errorf("message %q does not name the required IPv4 family", err)
		}
	})

	// A literal is a single answer: a ping -I of the other family would be
	// dropped just the same, so it is refused before the tool runs.
	t.Run("literal of the wrong family fails", func(t *testing.T) {
		_, err := Pin(ctx, "2001:4860:4860::9", true, v4)
		if !errors.Is(err, ErrNoMatchingFamily) {
			t.Fatalf("Pin error = %v, want ErrNoMatchingFamily", err)
		}
		if !strings.Contains(err.Error(), "IPv4") {
			t.Errorf("message %q does not name the required IPv4 family", err)
		}
	})

	// The policy is applied to every answer before the family is selected, so a
	// blocked answer cannot be hidden behind a compatible one.
	t.Run("policy is checked before family selection", func(t *testing.T) {
		withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
			return answers("2001:4860:4860::9", "10.0.0.5"), nil
		})
		_, err := Pin(ctx, "example.test", false, v6)
		if !errors.Is(err, ErrBlockedPrivate) {
			t.Fatalf("Pin error = %v, want ErrBlockedPrivate", err)
		}
	})
}

// TestPinUsesSourceBoundLookup proves Pin resolves through the configured
// source: the seam receives the source it must bind.
func TestPinUsesSourceBoundLookup(t *testing.T) {
	src, err := ParseSource("10.8.0.2")
	if err != nil {
		t.Fatal(err)
	}
	var seen *Source
	withLookup(t, func(_ context.Context, _ string, s *Source) ([]net.IPAddr, error) {
		seen = s
		return answers("93.184.216.34"), nil
	})

	if _, err := Pin(context.Background(), "example.test", false, src); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	if seen != src {
		t.Errorf("lookup source = %v, want the configured %v", seen, src)
	}
}

func TestCheckHostUsesSourceBoundLookup(t *testing.T) {
	src, err := ParseSource("10.8.0.2")
	if err != nil {
		t.Fatal(err)
	}
	var seen *Source
	withLookup(t, func(_ context.Context, _ string, s *Source) ([]net.IPAddr, error) {
		seen = s
		return answers("93.184.216.34"), nil
	})

	if err := CheckHost(context.Background(), "example.test", false, src); err != nil {
		t.Fatalf("CheckHost: %v", err)
	}
	if seen != src {
		t.Errorf("lookup source = %v, want the configured %v", seen, src)
	}
}

// TestResolverBindsSource proves the resolver's own socket leaves through the
// configured source. A UDP connect on loopback needs no peer to observe the
// bound local address.
func TestResolverBindsSource(t *testing.T) {
	src, err := ParseSource("127.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := Resolver(src).Dial(context.Background(), "udp", "127.0.0.1:53")
	if err != nil {
		t.Fatalf("resolver dial: %v", err)
	}
	defer conn.Close()

	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		t.Fatalf("local address = %T, want *net.UDPAddr", conn.LocalAddr())
	}
	if !addr.IP.Equal(net.ParseIP("127.0.0.2")) {
		t.Errorf("resolver bound to %v, want 127.0.0.2", addr.IP)
	}
}

// TestDialerSelectsSourceFamily: a name target is resolved through the bound
// lookup, every answer is validated, and the answer of the source's family is
// the one dialled. The listener is IPv4-only, so dialling the IPv6 answer would
// fail: a successful connection proves the A answer was selected.
func TestDialerSelectsSourceFamily(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	accepted := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		host, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
		accepted <- host
	}()

	src, err := ParseSource("127.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	var seen *Source
	withLookup(t, func(_ context.Context, host string, s *Source) ([]net.IPAddr, error) {
		seen = s
		if host != "target.test" {
			return nil, fmt.Errorf("unexpected lookup host %q", host)
		}
		return answers("::1", "127.0.0.1"), nil
	})

	d := Dialer(true, 2*time.Second, src)
	conn, err := d.DialContext(context.Background(), "tcp", net.JoinHostPort("target.test", port))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	conn.Close()

	if seen != src {
		t.Errorf("lookup source = %v, want the configured %v", seen, src)
	}
	select {
	case got := <-accepted:
		if got != "127.0.0.2" {
			t.Errorf("listener saw source %q, want 127.0.0.2", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the listener accepted no connection")
	}
}

// TestDialerFamilyMismatchFailsBeforeConnecting: no answer of the source's
// family means no socket is opened at all.
func TestDialerFamilyMismatchFailsBeforeConnecting(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	accepted := make(chan struct{}, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		conn.Close()
		accepted <- struct{}{}
	}()

	src, err := ParseSource("2001:db8::2")
	if err != nil {
		t.Fatal(err)
	}
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return answers("127.0.0.1"), nil
	})

	d := Dialer(true, time.Second, src)
	_, err = d.DialContext(context.Background(), "tcp", net.JoinHostPort("target.test", port))
	ln.Close()
	if !errors.Is(err, ErrNoMatchingFamily) {
		t.Fatalf("dial error = %v, want ErrNoMatchingFamily", err)
	}
	if !strings.Contains(err.Error(), "IPv6") {
		t.Errorf("message %q does not name the required IPv6 family", err)
	}
	select {
	case <-accepted:
		t.Fatal("the dial reached the target despite the family mismatch")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestDialerUnresolvableName: a resolver failure is returned unchanged, so the
// caller keeps its existing unreachable classification.
func TestDialerUnresolvableName(t *testing.T) {
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return nil, &net.DNSError{Err: "no such host", Name: "missing.test", IsNotFound: true}
	})

	d := Dialer(true, time.Second, nil)
	_, err := d.DialContext(context.Background(), "tcp", "missing.test:9")
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) {
		t.Fatalf("dial error = %v, want a *net.DNSError", err)
	}
	if errors.Is(err, ErrNoMatchingFamily) {
		t.Errorf("dial error = %v, want the resolver error", err)
	}
}

// TestDialerValidatesEveryAnswer: a blocked answer anywhere in the set fails the
// dial, even when a public answer would have been selected.
func TestDialerValidatesEveryAnswer(t *testing.T) {
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return answers("1.1.1.1", "10.0.0.5"), nil
	})

	d := Dialer(false, time.Second, nil)
	_, err := d.DialContext(context.Background(), "tcp", "example.test:9")
	if !errors.Is(err, ErrBlockedPrivate) {
		t.Fatalf("dial error = %v, want ErrBlockedPrivate", err)
	}
}

// TestTransportResolvesThroughBoundLookup proves the HTTP transport inherits the
// bound resolution: the URL names a host that only the fake resolver knows.
func TestTransportResolvesThroughBoundLookup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		calls++
		return answers("127.0.0.1"), nil
	})

	tr := Transport(context.Background(), true, nil, nil)
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	resp, err := client.Get("http://web.test:" + port + "/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if calls == 0 {
		t.Error("the transport dialled without going through the bound lookup")
	}
}

// TestDialerLiteralSkipsLookup: a literal needs no resolution and is dialled
// unchanged; the guard still runs.
func TestDialerLiteralSkipsLookup(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		t.Error("a literal target must not be resolved")
		return nil, errors.New("unexpected lookup")
	})

	d := Dialer(true, time.Second, nil)
	conn, err := d.DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	conn.Close()

	// The same literal through the guarded dialer reaches ControlContext: no
	// resolution is involved, yet the destination address is still judged.
	guarded := Dialer(false, time.Second, nil)
	gconn, err := guarded.DialContext(context.Background(), "tcp", ln.Addr().String())
	if gconn != nil {
		gconn.Close()
		t.Fatal("the guarded dialer reached a private literal")
	}
	if !errors.Is(err, ErrBlockedPrivate) {
		t.Fatalf("guarded literal dial error = %v, want ErrBlockedPrivate", err)
	}
}

func TestValidateZone(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skipf("no loopback interface: %v", err)
	}

	valid := []string{"", "lo", strconv.Itoa(lo.Index)}
	for _, zone := range valid {
		t.Run("accept "+zone, func(t *testing.T) {
			if err := ValidateZone(zone); err != nil {
				t.Errorf("ValidateZone(%q) = %v, want nil", zone, err)
			}
		})
	}

	// Index 0 never names an interface, and a name that does not exist must not
	// fall back to the numeric interpretation Go's socket code would try.
	invalid := []string{"risu-no-such-if", "0", "999999"}
	for _, zone := range invalid {
		t.Run("reject "+zone, func(t *testing.T) {
			err := ValidateZone(zone)
			if !errors.Is(err, ErrInvalidSourceZone) {
				t.Fatalf("ValidateZone(%q) = %v, want ErrInvalidSourceZone", zone, err)
			}
			if !IsBindFailure(err) {
				t.Errorf("IsBindFailure(%v) = false, want true (a zone fault is a bind fault)", err)
			}
		})
	}
}

// TestDialerRejectsEmptyHost: an address such as ":8080" (a URL like
// "http://:8080") has no host at all. net.Dialer would resolve the empty host
// to the local machine and connect without the policy ever seeing an address,
// so the dial is refused before any socket is opened.
func TestDialerRejectsEmptyHost(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	accepted := make(chan struct{}, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		conn.Close()
		accepted <- struct{}{}
	}()

	for _, allowPrivate := range []bool{false, true} {
		d := Dialer(allowPrivate, time.Second, nil)
		conn, err := d.DialContext(context.Background(), "tcp", ":"+port)
		if conn != nil {
			conn.Close()
			t.Fatalf("DialContext(:%s) with allowPrivate=%v connected, want a refusal", port, allowPrivate)
		}
		if !errors.Is(err, ErrMissingHost) {
			t.Fatalf("DialContext(:%s) error = %v, want ErrMissingHost", port, err)
		}
	}

	ln.Close()
	select {
	case <-accepted:
		t.Fatal("the empty-host dial reached the local listener")
	case <-time.After(100 * time.Millisecond):
	}
}
