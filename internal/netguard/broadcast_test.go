package netguard

// Phase 24, item 2: Linux lets an interface register an IPv4 IFA_BROADCAST that
// differs from addr | ^mask. Binding a socket to it makes the kernel silently
// choose the transmit source, exactly like a computed prefix broadcast, so it is
// refused when the source is used.
//
// The tests inject the explicit broadcast list through the seam, so they never
// depend on the host's interface configuration.

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

// stubConfiguredBroadcasts replaces the explicit-broadcast seam for one test.
func stubConfiguredBroadcasts(t *testing.T, ips ...string) {
	t.Helper()
	prev := configuredBroadcastAddrs
	addrs := make([]net.IP, 0, len(ips))
	for _, raw := range ips {
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("bad test broadcast address %q", raw)
		}
		addrs = append(addrs, ip)
	}
	configuredBroadcastAddrs = func() ([]net.IP, error) { return addrs, nil }
	t.Cleanup(func() { configuredBroadcastAddrs = prev })
}

// TestValidateSourceConfiguredBroadcast: an explicitly configured broadcast that
// is not the prefix broadcast is a bind fault; ordinary unicast addresses are
// still accepted.
func TestValidateSourceConfiguredBroadcast(t *testing.T) {
	stubNetworks(t, "192.168.7.10/24")
	stubConfiguredBroadcasts(t, "192.168.7.200")

	err := ValidateSource(mustParseSource(t, "192.168.7.200"))
	if !errors.Is(err, ErrInvalidSourceAddress) {
		t.Fatalf("ValidateSource(configured broadcast) = %v, want ErrInvalidSourceAddress", err)
	}
	if !IsBindFailure(err) {
		t.Errorf("IsBindFailure(%v) = false, want true (an explicit broadcast source is a bind fault)", err)
	}

	for _, raw := range []string{"192.168.7.10", "192.168.7.201", "2001:db8::2"} {
		t.Run("accept "+raw, func(t *testing.T) {
			if err := ValidateSource(mustParseSource(t, raw)); err != nil {
				t.Errorf("ValidateSource(%s) = %v, want nil", raw, err)
			}
		})
	}
}

// TestDialerRejectsConfiguredBroadcastSource: the dialer refuses an explicitly
// configured broadcast source before any socket is opened.
func TestDialerRejectsConfiguredBroadcastSource(t *testing.T) {
	stubNetworks(t, "192.168.7.10/24")
	stubConfiguredBroadcasts(t, "192.168.7.200")

	withFakeDial(t, func(context.Context, *net.Dialer, string, string) (net.Conn, error) {
		t.Error("a broadcast-source dial must be refused before any socket is opened")
		return nil, errors.New("unexpected dial")
	})

	d := Dialer(true, time.Second, mustParseSource(t, "192.168.7.200"))
	conn, err := d.DialContext(context.Background(), "tcp", "192.0.2.1:443")
	if conn != nil {
		conn.Close()
		t.Fatal("the configured-broadcast-source dial connected, want a refusal")
	}
	if !errors.Is(err, ErrInvalidSourceAddress) {
		t.Fatalf("dial error = %v, want ErrInvalidSourceAddress", err)
	}
	if !IsBindFailure(err) {
		t.Errorf("IsBindFailure(%v) = false, want true", err)
	}
}

func TestDialerRejectsSourceWhenBroadcastDiscoveryFails(t *testing.T) {
	stubNetworks(t, "192.168.7.10/24")
	prev := configuredBroadcastAddrs
	configuredBroadcastAddrs = func() ([]net.IP, error) {
		return nil, errors.New("private discovery detail")
	}
	t.Cleanup(func() { configuredBroadcastAddrs = prev })
	withLookup(t, func(context.Context, string, *Source) ([]net.IPAddr, error) {
		t.Error("source validation must fail before resolution")
		return nil, errors.New("unexpected lookup")
	})

	d := Dialer(true, time.Second, mustParseSource(t, "192.168.7.200"))
	conn, err := d.DialContext(context.Background(), "tcp", "target.test:443")
	if conn != nil {
		conn.Close()
		t.Fatal("dial connected with unverified source")
	}
	if !IsBindFailure(err) || err.Error() != "source address is not a usable unicast address: could not verify local IPv4 broadcast addresses" {
		t.Errorf("dial error = %v, want fixed IPv4 source validation error", err)
	}
	if err := ValidateSource(mustParseSource(t, "2001:db8::2")); err != nil {
		t.Errorf("IPv6 source validation: %v", err)
	}
}
