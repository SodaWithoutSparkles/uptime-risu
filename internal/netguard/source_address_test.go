package netguard

// Tests for outbound source-address binding (Phase 19). The address is an IP
// literal, optionally with an IPv6 %zone; a hostname is not an address, and a
// zone is only meaningful on IPv6. The dialer must set LocalAddr from the parsed
// source, and the private-target guard must still run unchanged.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParseSource(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want *Source
	}{
		{"empty means route default", "", nil},
		{"spaces are trimmed", "  10.8.0.2  ", &Source{IP: net.ParseIP("10.8.0.2")}},
		{"IPv4 literal", "10.8.0.2", &Source{IP: net.ParseIP("10.8.0.2")}},
		{"IPv6 literal", "2001:db8::1", &Source{IP: net.ParseIP("2001:db8::1")}},
		{"IPv6 literal with zone", "fe80::1%eth0", &Source{IP: net.ParseIP("fe80::1"), Zone: "eth0"}},
		{"IPv6 zone case is preserved", "fe80::1%ETH0", &Source{IP: net.ParseIP("fe80::1"), Zone: "ETH0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseSource(tc.in)
			if err != nil {
				t.Fatalf("ParseSource(%q) error = %v, want nil", tc.in, err)
			}
			if tc.want == nil {
				if got != nil {
					t.Fatalf("ParseSource(%q) = %+v, want nil", tc.in, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("ParseSource(%q) = nil, want %+v", tc.in, tc.want)
			}
			if !got.IP.Equal(tc.want.IP) || got.Zone != tc.want.Zone {
				t.Errorf("ParseSource(%q) = {IP:%v Zone:%q}, want {IP:%v Zone:%q}",
					tc.in, got.IP, got.Zone, tc.want.IP, tc.want.Zone)
			}
		})
	}

	invalid := []struct {
		name string
		in   string
	}{
		{"hostname", "vpn.example.com"},
		{"hostname that looks numeric", "10.8.0"},
		{"out of range IPv4", "999.1.1.1"},
		{"brackets are not a literal", "[::1]"},
		{"IPv4 with a zone", "10.8.0.2%eth0"},
		{"empty IPv6 zone", "fe80::1%"},
		{"zone with whitespace", "fe80::1%eth 0"},
		{"zone with a second percent", "fe80::1%eth%0"},
		{"zone with a slash", "fe80::1%eth0/1"},
		{"only a zone", "%eth0"},
		// An unspecified address is a wildcard bind: the kernel picks the
		// source from the route, so the configured value would be silently
		// ignored. It is not a specific address.
		{"IPv4 unspecified", "0.0.0.0"},
		{"IPv6 unspecified", "::"},
		{"IPv4-mapped unspecified", "::ffff:0.0.0.0"},
		{"unspecified with a zone", "::%eth0"},
		// Linux clears the transmit source for a multicast or broadcast bind,
		// so the configured value would be silently ignored.
		{"IPv4 multicast", "224.0.0.1"},
		{"IPv4 link-local multicast", "224.0.0.251"},
		{"IPv6 multicast", "ff02::1"},
		{"limited broadcast", "255.255.255.255"},
		{"IPv4-mapped limited broadcast", "::ffff:255.255.255.255"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseSource(tc.in)
			if err == nil {
				t.Fatalf("ParseSource(%q) = %+v, want an error", tc.in, got)
			}
			if got != nil {
				t.Errorf("ParseSource(%q) returned a source with an error: %+v", tc.in, got)
			}
			if msg := err.Error(); strings.Contains(msg, tc.in) {
				t.Errorf("error %q echoes the input %q", msg, tc.in)
			}
		})
	}
}

func TestSourceString(t *testing.T) {
	plain, err := ParseSource("10.8.0.2")
	if err != nil {
		t.Fatal(err)
	}
	if got := plain.String(); got != "10.8.0.2" {
		t.Errorf("String() = %q, want 10.8.0.2", got)
	}
	scoped, err := ParseSource("fe80::1%eth0")
	if err != nil {
		t.Fatal(err)
	}
	if got := scoped.String(); got != "fe80::1%eth0" {
		t.Errorf("String() = %q, want fe80::1%%eth0", got)
	}
}

func TestIsBindFailure(t *testing.T) {
	bindErr := func(errno error) error {
		return &net.OpError{
			Op:  "dial",
			Net: "tcp",
			Err: &os.SyscallError{Syscall: "bind", Err: errno},
		}
	}

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"EADDRNOTAVAIL from bind", bindErr(syscall.EADDRNOTAVAIL), true},
		{"EINVAL from bind", bindErr(syscall.EINVAL), true},
		{"invalid source zone", fmt.Errorf("dial: %w", ErrInvalidSourceZone), true},
		// Without the bind context the errno is ambiguous: a connect can fail
		// with EADDRNOTAVAIL too, and that is a reachability fault.
		{"bare EADDRNOTAVAIL", syscall.EADDRNOTAVAIL, false},
		{"EADDRNOTAVAIL from connect", &net.OpError{Op: "dial", Err: &os.SyscallError{Syscall: "connect", Err: syscall.EADDRNOTAVAIL}}, false},
		{"EINVAL from another syscall is not a bind", &os.SyscallError{Syscall: "connect", Err: syscall.EINVAL}, false},
		{"connection refused", &net.OpError{Op: "dial", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}, false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsBindFailure(tc.err); got != tc.want {
				t.Errorf("IsBindFailure(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestDialerSetsLocalAddr(t *testing.T) {
	src, err := ParseSource("127.0.0.2")
	if err != nil {
		t.Fatal(err)
	}

	d := Dialer(true, time.Second, src)
	addr, ok := d.base.LocalAddr.(*net.TCPAddr)
	if !ok {
		t.Fatalf("LocalAddr = %T, want *net.TCPAddr", d.base.LocalAddr)
	}
	if !addr.IP.Equal(net.ParseIP("127.0.0.2")) {
		t.Errorf("LocalAddr.IP = %v, want 127.0.0.2", addr.IP)
	}
	if addr.Zone != "" {
		t.Errorf("LocalAddr.Zone = %q, want empty for IPv4", addr.Zone)
	}

	if plain := Dialer(true, time.Second, nil); plain.base.LocalAddr != nil {
		t.Errorf("Dialer without a source has LocalAddr = %v, want nil (route default)", plain.base.LocalAddr)
	}
}

// TestDialerBindsSource proves the source reaches the socket: the listener sees
// 127.0.0.2, which Linux treats as local even when only 127.0.0.1 is assigned.
func TestDialerBindsSource(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	defer ln.Close()

	src, err := ParseSource("127.0.0.2")
	if err != nil {
		t.Fatal(err)
	}

	accepted := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			accepted <- "accept error"
			return
		}
		defer conn.Close()
		host, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
		accepted <- host
	}()

	d := Dialer(true, 2*time.Second, src)
	conn, err := d.DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial with a bound source: %v", err)
	}
	conn.Close()

	if got := <-accepted; got != "127.0.0.2" {
		t.Errorf("listener saw source %q, want 127.0.0.2", got)
	}
}

// TestDialerStillGuardsPrivateTargets: binding a source never bypasses the
// private-address policy.
func TestDialerStillGuardsPrivateTargets(t *testing.T) {
	src, err := ParseSource("127.0.0.2")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	d := Dialer(false, time.Second, src)
	conn, err := d.DialContext(context.Background(), "tcp", ln.Addr().String())
	if conn != nil {
		conn.Close()
		t.Fatal("a bound dialer reached a private target with allow_private false")
	}
	if !errors.Is(err, ErrBlockedPrivate) {
		t.Fatalf("dial error = %v, want errors.Is(err, ErrBlockedPrivate)", err)
	}
}
