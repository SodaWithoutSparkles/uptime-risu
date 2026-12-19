package netguard

// Phase 21 item A: the source address is judged when it is used, not only when
// it is parsed, and a resolved name fails over between the validated addresses
// of the source's family.
//
// The tests inject interface data through the localInterfaceNetworks seam and the
// one-connection dial seam, so they never depend on the host's network layout
// and never open a socket they do not need.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// stubNetworks replaces the local-interface prefix table for one test. The host
// address in each CIDR is preserved, so both addresses of a /31 pair can be
// modelled.
func stubNetworks(t *testing.T, cidrs ...string) {
	t.Helper()
	prev := localInterfaceNetworks
	networks := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		ip, ipnet, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatalf("bad test network %q: %v", cidr, err)
		}
		ipnet.IP = ip
		networks = append(networks, ipnet)
	}
	localInterfaceNetworks = func() []*net.IPNet { return networks }
	t.Cleanup(func() { localInterfaceNetworks = prev })
}

func mustParseSource(t *testing.T, raw string) *Source {
	t.Helper()
	src, err := ParseSource(raw)
	if err != nil {
		t.Fatalf("ParseSource(%q): %v", raw, err)
	}
	return src
}

// TestValidateSourceDirectedBroadcast: a source equal to a local interface's
// IPv4 broadcast (addr | ^mask) is a bind fault even though no non-unicast bit
// can be recognised from the address alone. An address the host does not carry
// is still accepted: a VPN may appear later.
func TestValidateSourceDirectedBroadcast(t *testing.T) {
	stubNetworks(t, "192.168.7.10/24")

	broadcast := mustParseSource(t, "192.168.7.255")
	err := ValidateSource(broadcast)
	if !errors.Is(err, ErrInvalidSourceAddress) {
		t.Fatalf("ValidateSource(broadcast) = %v, want ErrInvalidSourceAddress", err)
	}
	if !IsBindFailure(err) {
		t.Errorf("IsBindFailure(%v) = false, want true (a broadcast source is a bind fault)", err)
	}

	for _, raw := range []string{"192.168.7.10", "127.0.0.2", "10.8.0.2", "2001:db8::2"} {
		t.Run("accept "+raw, func(t *testing.T) {
			if err := ValidateSource(mustParseSource(t, raw)); err != nil {
				t.Errorf("ValidateSource(%s) = %v, want nil", raw, err)
			}
		})
	}
}

// TestValidateSourceRFC3021PointToPoint: a /31 pair has no broadcast address,
// so both of its addresses are usable sources. A /30 still has one, and a /32
// still contributes nothing.
func TestValidateSourceRFC3021PointToPoint(t *testing.T) {
	t.Run("/31 pair accepted", func(t *testing.T) {
		stubNetworks(t, "10.20.30.0/31", "10.20.30.1/31")
		for _, raw := range []string{"10.20.30.0", "10.20.30.1"} {
			if err := ValidateSource(mustParseSource(t, raw)); err != nil {
				t.Errorf("ValidateSource(%s) = %v, want nil", raw, err)
			}
		}
	})

	t.Run("/30 broadcast rejected", func(t *testing.T) {
		stubNetworks(t, "10.20.30.1/30")
		if err := ValidateSource(mustParseSource(t, "10.20.30.3")); !errors.Is(err, ErrInvalidSourceAddress) {
			t.Errorf("ValidateSource(10.20.30.3) = %v, want ErrInvalidSourceAddress", err)
		}
		for _, raw := range []string{"10.20.30.1", "10.20.30.2"} {
			if err := ValidateSource(mustParseSource(t, raw)); err != nil {
				t.Errorf("ValidateSource(%s) = %v, want nil", raw, err)
			}
		}
	})

	t.Run("/32 unchanged", func(t *testing.T) {
		stubNetworks(t, "10.20.30.7/32")
		if err := ValidateSource(mustParseSource(t, "10.20.30.7")); err != nil {
			t.Errorf("ValidateSource(10.20.30.7) = %v, want nil", err)
		}
	})
}

// TestValidateSourceNonUnicast: an explicitly constructed Source (bypassing
// ParseSource) is still refused at execution for every non-unicast class.
func TestValidateSourceNonUnicast(t *testing.T) {
	stubNetworks(t)

	cases := []net.IP{
		net.IPv4zero,
		net.IPv6unspecified,
		net.ParseIP("224.0.0.1"),
		net.ParseIP("ff02::1"),
		net.IPv4bcast,
		net.ParseIP("::ffff:255.255.255.255"),
	}
	for _, ip := range cases {
		err := ValidateSource(&Source{IP: ip})
		if !errors.Is(err, ErrInvalidSourceAddress) {
			t.Errorf("ValidateSource(%v) = %v, want ErrInvalidSourceAddress", ip, err)
		}
		if !IsBindFailure(err) {
			t.Errorf("IsBindFailure(%v) = false, want true", err)
		}
	}
}

// TestDialerRejectsBroadcastSource: the dialer refuses a broadcast source before
// any socket is opened.
func TestDialerRejectsBroadcastSource(t *testing.T) {
	stubNetworks(t, "192.168.7.10/24")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	d := Dialer(true, time.Second, mustParseSource(t, "192.168.7.255"))
	conn, err := d.DialContext(context.Background(), "tcp", ln.Addr().String())
	if conn != nil {
		conn.Close()
		t.Fatal("the broadcast-source dial connected, want a refusal")
	}
	if !errors.Is(err, ErrInvalidSourceAddress) {
		t.Fatalf("dial error = %v, want ErrInvalidSourceAddress", err)
	}
	if !IsBindFailure(err) {
		t.Errorf("IsBindFailure(%v) = false, want true", err)
	}
}

// TestResolverRejectsBroadcastSource: the bound resolver's own dial refuses the
// broadcast source too, so a lookup cannot leave through it.
func TestResolverRejectsBroadcastSource(t *testing.T) {
	stubNetworks(t, "192.168.7.10/24")

	_, err := Resolver(mustParseSource(t, "192.168.7.255")).Dial(context.Background(), "udp", "127.0.0.1:53")
	if !errors.Is(err, ErrInvalidSourceAddress) {
		t.Fatalf("resolver dial error = %v, want ErrInvalidSourceAddress", err)
	}
	if !IsBindFailure(err) {
		t.Errorf("IsBindFailure(%v) = false, want true", err)
	}
}

// withFakeDial replaces the one-connection dial seam for one test.
func withFakeDial(t *testing.T, fn func(ctx context.Context, d *net.Dialer, network, address string) (net.Conn, error)) {
	t.Helper()
	prev := dialOne
	dialOne = fn
	t.Cleanup(func() { dialOne = prev })
}

func pipeConn(t *testing.T) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { server.Close() })
	return client
}

// TestDialerLiteralFamilyMismatch: a literal of the other family is a
// resolution fault, not a configuration one, so the dialer refuses it before
// net.Dialer turns it into an address error.
func TestDialerLiteralFamilyMismatch(t *testing.T) {
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		t.Error("a literal target must not be resolved")
		return nil, errors.New("unexpected lookup")
	})

	d := Dialer(true, time.Second, mustParseSource(t, "2001:db8::2"))
	_, err := d.DialContext(context.Background(), "tcp", "127.0.0.1:9")
	if !errors.Is(err, ErrNoMatchingFamily) {
		t.Fatalf("dial error = %v, want ErrNoMatchingFamily", err)
	}
	var addrErr *net.AddrError
	if errors.As(err, &addrErr) {
		t.Errorf("dial error = %v, must not be a *net.AddrError (that reads as config_error)", err)
	}
}

// TestDialerFailsOverCandidates: every family-matched answer is a candidate,
// tried in order. A refused first address must not hide a working second one.
func TestDialerFailsOverCandidates(t *testing.T) {
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return answers("10.9.0.1", "10.9.0.2"), nil
	})

	conn := pipeConn(t)
	var attempts []string
	withFakeDial(t, func(_ context.Context, _ *net.Dialer, _, address string) (net.Conn, error) {
		attempts = append(attempts, address)
		if len(attempts) == 1 {
			return nil, syscall.ECONNREFUSED
		}
		return conn, nil
	})

	d := Dialer(true, time.Second, nil)
	got, err := d.DialContext(context.Background(), "tcp", "multi.test:443")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	got.Close()

	want := []string{"10.9.0.1:443", "10.9.0.2:443"}
	if len(attempts) != len(want) {
		t.Fatalf("attempts = %v, want %v", attempts, want)
	}
	for i := range want {
		if attempts[i] != want[i] {
			t.Errorf("attempt[%d] = %q, want %q", i, attempts[i], want[i])
		}
	}
}

// TestDialerFailoverReturnsLastError: when every candidate fails, the last
// error is the one reported, so the operator sees the final attempt's reason.
func TestDialerFailoverReturnsLastError(t *testing.T) {
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return answers("10.9.0.1", "10.9.0.2"), nil
	})

	firstErr := errors.New("first candidate failed")
	lastErr := errors.New("last candidate failed")
	var n int
	withFakeDial(t, func(context.Context, *net.Dialer, string, string) (net.Conn, error) {
		n++
		if n == 1 {
			return nil, firstErr
		}
		return nil, lastErr
	})

	d := Dialer(true, time.Second, nil)
	if _, err := d.DialContext(context.Background(), "tcp", "multi.test:443"); !errors.Is(err, lastErr) {
		t.Fatalf("dial error = %v, want the last candidate error %v", err, lastErr)
	}
}

// TestDialerFailoverSharesDeadline: the attempts share one overall deadline. A
// slow first attempt gets only its fair share of the time left, so the last
// attempt still sees the overall deadline rather than a fresh timeout.
func TestDialerFailoverSharesDeadline(t *testing.T) {
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return answers("10.9.0.1", "10.9.0.2"), nil
	})

	const timeout = 2 * time.Second
	start := time.Now()
	var deadlines []time.Time
	withFakeDial(t, func(ctx context.Context, _ *net.Dialer, _, _ string) (net.Conn, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("candidate dial has no deadline")
		}
		deadlines = append(deadlines, deadline)
		if len(deadlines) == 1 {
			time.Sleep(50 * time.Millisecond)
		}
		return nil, syscall.ECONNREFUSED
	})

	d := Dialer(true, timeout, nil)
	if _, err := d.DialContext(context.Background(), "tcp", "multi.test:443"); err == nil {
		t.Fatal("dial succeeded, want every candidate refused")
	}
	if len(deadlines) != 2 {
		t.Fatalf("got %d attempts, want 2", len(deadlines))
	}
	if !deadlines[0].Before(deadlines[1]) {
		t.Errorf("deadlines are not shared fairly: first %v, second %v (the first attempt must get only its share)", deadlines[0], deadlines[1])
	}
	if share := deadlines[1].Sub(deadlines[0]); share < timeout/4 {
		t.Errorf("first attempt's share = %v, want roughly half of %v", share, timeout)
	}
	if overall := start.Add(timeout); deadlines[1].After(overall.Add(50 * time.Millisecond)) {
		t.Errorf("last deadline %v extends past the overall bound %v", deadlines[1], overall)
	}
}

// TestDialerFailoverStalledCandidate: an address that accepts the attempt but
// never completes consumes only its share, so the next address is still tried
// within the overall bound.
func TestDialerFailoverStalledCandidate(t *testing.T) {
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return answers("10.9.0.1", "10.9.0.2"), nil
	})

	const timeout = 200 * time.Millisecond
	conn := pipeConn(t)
	var attempts []string
	withFakeDial(t, func(ctx context.Context, _ *net.Dialer, _, address string) (net.Conn, error) {
		attempts = append(attempts, address)
		if len(attempts) == 1 {
			// Stall until the attempt's share expires; a shared deadline must
			// stop this before the healthy address's turn.
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return conn, nil
	})

	d := Dialer(true, timeout, nil)
	start := time.Now()
	got, err := d.DialContext(context.Background(), "tcp", "stall.test:443")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("dial: %v (a stalled first address must not starve the second)", err)
	}
	got.Close()

	want := []string{"10.9.0.1:443", "10.9.0.2:443"}
	if len(attempts) != len(want) {
		t.Fatalf("attempts = %v, want %v", attempts, want)
	}
	for i := range want {
		if attempts[i] != want[i] {
			t.Errorf("attempt[%d] = %q, want %q", i, attempts[i], want[i])
		}
	}
	if elapsed > timeout {
		t.Errorf("dial took %v, want within the overall %v bound", elapsed, timeout)
	}
}

func TestTransportFailoverUsesRequestDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return answers("127.0.0.2", host), nil
	})

	deadline := time.Now().Add(time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	var attempts int
	withFakeDial(t, func(ctx context.Context, d *net.Dialer, network, address string) (net.Conn, error) {
		attempts++
		got, ok := ctx.Deadline()
		if attempts == 1 {
			if !ok || !got.Before(deadline) {
				t.Errorf("first dial deadline = %v, want a share of %v", got, deadline)
				return nil, syscall.ECONNREFUSED
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if !ok || !got.Equal(deadline) {
			t.Errorf("last dial deadline = %v, want %v", got, deadline)
		}
		return d.DialContext(ctx, network, address)
	})

	tr := Transport(ctx, true, nil, nil)
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://multi.test:"+port, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || attempts != 2 {
		t.Errorf("response status = %d after %d dials, want 204 after 2 dials", resp.StatusCode, attempts)
	}
}

// TestDialerFailoverFiltersFamily: only the answers of the source's family are
// candidates; an answer of the other family is never dialled.
func TestDialerFailoverFiltersFamily(t *testing.T) {
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		return answers("2001:db8::9", "10.9.0.1", "10.9.0.2"), nil
	})

	conn := pipeConn(t)
	var attempts []string
	withFakeDial(t, func(_ context.Context, _ *net.Dialer, _, address string) (net.Conn, error) {
		attempts = append(attempts, address)
		if len(attempts) == 1 {
			return nil, syscall.ECONNREFUSED
		}
		return conn, nil
	})

	d := Dialer(true, time.Second, mustParseSource(t, "10.8.0.2"))
	got, err := d.DialContext(context.Background(), "tcp", "dual.test:443")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	got.Close()

	want := []string{"10.9.0.1:443", "10.9.0.2:443"}
	if len(attempts) != len(want) {
		t.Fatalf("attempts = %v, want %v", attempts, want)
	}
	for i := range want {
		if attempts[i] != want[i] {
			t.Errorf("attempt[%d] = %q, want %q", i, attempts[i], want[i])
		}
	}
}

// TestDialerUnixPathWithColonIsNotResolved: only tcp networks carry a host:port
// address. A colon inside a socket path must not be split, so the dial is
// delegated as a unix connect and the resolver is never consulted.
func TestDialerUnixPathWithColonIsNotResolved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sock:with:colon")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		t.Error("a unix socket path must not be resolved")
		return nil, errors.New("unexpected lookup")
	})

	d := Dialer(true, time.Second, nil)
	conn, err := d.DialContext(context.Background(), "unix", path)
	if err != nil {
		t.Fatalf("dial unix %q: %v", path, err)
	}
	conn.Close()
}

// TestIsBindFailureDNSError: Go drops the syscall for a resolver bind failure
// and leaves only its text in *net.DNSError, so the text is the last evidence.
func TestIsBindFailureDNSError(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"dial udp 1.1.1.1:53: bind: cannot assign requested address", true},
		{"cannot assign requested address", true},
		{"bind: invalid argument", true},
		{"no such host", false},
		{"server misbehaving", false},
		{"i/o timeout", false},
	}
	for _, tc := range cases {
		t.Run(tc.text, func(t *testing.T) {
			err := &net.DNSError{Err: tc.text, Name: "resolver.test"}
			if got := IsBindFailure(err); got != tc.want {
				t.Errorf("IsBindFailure(%v) = %v, want %v", err, got, tc.want)
			}
		})
	}
}
