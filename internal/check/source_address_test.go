package check

// Outbound source-address binding in the checkers (Phase 19). HTTP, TCP and TLS
// bind their dialer's LocalAddr; ICMP passes -I <address> to ping and DNS passes
// -b <address> to dig. A bind failure is a configuration fault, not an
// unreachable target, because no amount of target recovery makes a source
// address that is not present on the host usable.

import (
	"context"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

// nonLocalSource is an address in TEST-NET-1. It is a valid IP literal, so
// configuration accepts it, but no host interface carries it: binding fails with
// EADDRNOTAVAIL on Linux.
const nonLocalSource = "192.0.2.1"

func mustSource(t *testing.T, raw string) *netguard.Source {
	t.Helper()
	src, err := netguard.ParseSource(raw)
	if err != nil {
		t.Fatalf("ParseSource(%q): %v", raw, err)
	}
	return src
}

// remoteHost starts a loopback listener and reports the source address of the
// first accepted connection.
func remoteHost(t *testing.T) (addr string, seen <-chan string, closeFn func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ch := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		host, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
		ch <- host
	}()
	return ln.Addr().String(), ch, func() { ln.Close() }
}

func TestHTTPBindsSourceAddress(t *testing.T) {
	seen := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		seen <- host
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		URL:          srv.URL,
		Timeout:      2 * time.Second,
		AllowPrivate: true,
		Source:       mustSource(t, "127.0.0.2"),
	})
	if o.Class != model.ResultOK || !o.OK {
		t.Fatalf("Class = %q, Err = %q, want ok", o.Class, o.Err)
	}
	if got := <-seen; got != "127.0.0.2" {
		t.Errorf("server saw source %q, want 127.0.0.2", got)
	}
}

func TestHTTPPassesDeadlineToDNSFailover(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	addr := srv.Listener.Addr().(*net.TCPAddr)
	deadline := time.Now().Add(2 * time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	stubLookup(t, func(ctx context.Context, _ string, _ *netguard.Source) ([]net.IPAddr, error) {
		if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
			t.Errorf("lookup deadline = %v, want %v", got, deadline)
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.2")}, {IP: addr.IP}}, nil
	})

	out := HTTP(ctx, HTTPCheck{
		URL:          "http://multi.test:" + strconv.Itoa(addr.Port),
		AllowPrivate: true,
	})
	if !out.OK {
		t.Fatalf("HTTP outcome = %+v, want success", out)
	}
}

func TestHTTPNonLocalSourceIsConfigError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	o := HTTP(context.Background(), HTTPCheck{
		URL:          srv.URL,
		Timeout:      2 * time.Second,
		AllowPrivate: true,
		Source:       mustSource(t, nonLocalSource),
	})
	if o.Class != model.ResultConfigError {
		t.Fatalf("Class = %q, Err = %q, want config_error", o.Class, o.Err)
	}
}

func TestTCPBindsSourceAddress(t *testing.T) {
	addr, seen, closeFn := remoteHost(t)
	defer closeFn()
	port := mustPort(t, addr)

	o := TCP(context.Background(), TCPCheck{
		Target:       "127.0.0.1",
		Port:         port,
		Timeout:      2 * time.Second,
		AllowPrivate: true,
		Source:       mustSource(t, "127.0.0.2"),
	})
	if o.Class != model.ResultOK {
		t.Fatalf("Class = %q, Err = %q, want ok", o.Class, o.Err)
	}
	if got := <-seen; got != "127.0.0.2" {
		t.Errorf("server saw source %q, want 127.0.0.2", got)
	}
}

func TestTCPNonLocalSourceIsConfigError(t *testing.T) {
	addr, _, closeFn := remoteHost(t)
	defer closeFn()

	o := TCP(context.Background(), TCPCheck{
		Target:       "127.0.0.1",
		Port:         mustPort(t, addr),
		Timeout:      2 * time.Second,
		AllowPrivate: true,
		Source:       mustSource(t, nonLocalSource),
	})
	if o.Class != model.ResultConfigError {
		t.Fatalf("Class = %q, Err = %q, want config_error", o.Class, o.Err)
	}
}

func TestTLSBindsSourceAddress(t *testing.T) {
	seen := make(chan string, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state != http.StateNew {
			return
		}
		host, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
		select {
		case seen <- host:
		default:
		}
	}
	srv.StartTLS()
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	port := srv.Listener.Addr().(*net.TCPAddr).Port

	o := TLS(context.Background(), TLSCheck{
		Target:       "127.0.0.1",
		Port:         port,
		ServerName:   "127.0.0.1",
		Timeout:      2 * time.Second,
		AllowPrivate: true,
		Roots:        roots,
		Source:       mustSource(t, "127.0.0.2"),
	})
	if o.Class != model.ResultOK {
		t.Fatalf("Class = %q, Err = %q, want ok", o.Class, o.Err)
	}
	if got := <-seen; got != "127.0.0.2" {
		t.Errorf("server saw source %q, want 127.0.0.2", got)
	}
}

func TestTLSNonLocalSourceIsConfigError(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.StartTLS()
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	o := TLS(context.Background(), TLSCheck{
		Target:       "127.0.0.1",
		Port:         srv.Listener.Addr().(*net.TCPAddr).Port,
		ServerName:   "127.0.0.1",
		Timeout:      2 * time.Second,
		AllowPrivate: true,
		Roots:        roots,
		Source:       mustSource(t, nonLocalSource),
	})
	if o.Class != model.ResultConfigError {
		t.Fatalf("Class = %q, Err = %q, want config_error", o.Class, o.Err)
	}
}

func TestICMPPassesSourceToPing(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, "64 bytes from 10.0.0.9: icmp_seq=1 ttl=64 time=1.000 ms\n", argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		AllowPrivate: true,
		PingPath:     ping,
		Target:       "10.0.0.9",
		Timeout:      2 * time.Second,
		Source:       mustSource(t, "10.8.0.2"),
	})
	if o.Class != model.ResultOK {
		t.Fatalf("Class = %q, Err = %q, want ok", o.Class, o.Err)
	}

	want := []string{"-c", "4", "-I", "10.8.0.2", "10.0.0.9"}
	if got := readArgv(t, argvPath); !reflect.DeepEqual(got, want) {
		t.Errorf("ping argv = %q, want %q", got, want)
	}
}

func TestICMPBindFailureIsConfigError(t *testing.T) {
	ping := fakePing(t, "", "ping: bind: Cannot assign requested address\n", 2)

	o := ICMP(context.Background(), ICMPCheck{
		AllowPrivate: true,
		PingPath:     ping,
		Target:       "10.0.0.9",
		Timeout:      2 * time.Second,
		Source:       mustSource(t, nonLocalSource),
	})
	if o.Class != model.ResultConfigError {
		t.Fatalf("Class = %q, Err = %q, want config_error", o.Class, o.Err)
	}
	if !strings.Contains(o.Err, "Cannot assign requested address") {
		t.Errorf("Err = %q, want the captured bind diagnostic", o.Err)
	}
}

func TestDNSPassesSourceToDig(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	dig := fakeDig(t, dnsFixture(t, "a.yaml"), 0, argvPath)

	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Server:     "1.1.1.1",
		MinAnswers: 1,
		Timeout:    2 * time.Second,
		DigPath:    dig,
		Source:     mustSource(t, "10.8.0.2"),
	})
	if o.Class != model.ResultOK {
		t.Fatalf("Class = %q, Err = %q, want ok", o.Class, o.Err)
	}

	argv := readArgv(t, argvPath)
	wantPrefix := []string{"@1.1.1.1", "-b", "10.8.0.2", "-q", "example.com"}
	if len(argv) < len(wantPrefix) || !reflect.DeepEqual(argv[:len(wantPrefix)], wantPrefix) {
		t.Errorf("dig argv = %q, want it to start with %q", argv, wantPrefix)
	}
}

func TestDNSBindFailureIsConfigError(t *testing.T) {
	dig := fakeDigStderr(t, "dig: cannot assign requested address\n", 9)

	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Timeout:    2 * time.Second,
		DigPath:    dig,
		Source:     mustSource(t, nonLocalSource),
	})
	if o.Class != model.ResultConfigError {
		t.Fatalf("Class = %q, Err = %q, want config_error", o.Class, o.Err)
	}
}

// fakeDigStderr installs a dig that writes stderr and exits with code. The
// existing fakeDig helper only emits stdout.
func fakeDigStderr(t *testing.T, stderr string, code int) string {
	t.Helper()
	script := "#!/bin/sh\ncat >&2 <<'RISU_STDERR'\n" + stderr + "RISU_STDERR\nexit " + fmt.Sprint(code) + "\n"
	path := filepath.Join(t.TempDir(), "dig")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake dig: %v", err)
	}
	return path
}

func mustPort(t *testing.T, addr string) int {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("split %q: %v", addr, err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("parse port %q: %v", port, err)
	}
	return n
}

// stubLookup replaces netguard's resolution seam for one test, so no check test
// needs a real DNS server or network.
func stubLookup(t *testing.T, fn func(context.Context, string, *netguard.Source) ([]net.IPAddr, error)) {
	t.Helper()
	prev := netguard.LookupIPAddr
	netguard.LookupIPAddr = fn
	t.Cleanup(func() { netguard.LookupIPAddr = prev })
}

func TestExternalCheckTimeoutIncludesResolution(t *testing.T) {
	const timeout = 20 * time.Millisecond
	for _, tt := range []struct {
		name string
		run  func(context.Context) Outcome
	}{
		{"ICMP", func(ctx context.Context) Outcome {
			return ICMP(ctx, ICMPCheck{Target: "icmp.test", Timeout: timeout})
		}},
		{"DNS", func(ctx context.Context) Outcome {
			return DNS(ctx, DNSCheck{Target: "example.test", Server: "resolver.test", RecordType: "A", Timeout: timeout})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stubLookup(t, func(ctx context.Context, _ string, _ *netguard.Source) ([]net.IPAddr, error) {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > timeout {
					t.Fatalf("lookup deadline = %v (set: %t), want at most %v remaining", deadline, ok, timeout)
				}
				<-ctx.Done()
				return nil, ctx.Err()
			})
			if got := tt.run(context.Background()); got.Class != model.ResultTimeout {
				t.Fatalf("outcome = %+v, want timeout", got)
			}
		})
	}
}

// TestICMPSelectsSourceFamily: a dual-stack target is pinned to the address of
// the configured source's family. BusyBox ping would silently drop an -I of the
// other family and use the route default, so selecting the wrong answer would
// probe the wrong network.
func TestICMPSelectsSourceFamily(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	stubLookup(t, func(_ context.Context, host string, src *netguard.Source) ([]net.IPAddr, error) {
		if host != "dual.test" {
			t.Errorf("lookup host = %q, want dual.test", host)
		}
		if src == nil || !src.IP.Equal(net.ParseIP("10.8.0.2")) {
			t.Errorf("lookup source = %v, want 10.8.0.2", src)
		}
		return []net.IPAddr{
			{IP: net.ParseIP("2001:4860:4860::8888")},
			{IP: net.ParseIP("93.184.216.34")},
		}, nil
	})

	o := ICMP(context.Background(), ICMPCheck{
		PingPath: ping,
		Target:   "dual.test",
		Timeout:  2 * time.Second,
		Source:   mustSource(t, "10.8.0.2"),
	})
	checkICMPClass(t, o, model.ResultOK)

	want := []string{"-c", "4", "-I", "10.8.0.2", "93.184.216.34"}
	if got := readArgv(t, argvPath); !reflect.DeepEqual(got, want) {
		t.Errorf("ping argv = %q, want %q", got, want)
	}
}

// TestICMPNoMatchingFamilyDoesNotLaunch: no answer of the source's family is a
// resolution fault, reported without running ping at all.
func TestICMPNoMatchingFamilyDoesNotLaunch(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	stubLookup(t, func(context.Context, string, *netguard.Source) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
	})

	o := ICMP(context.Background(), ICMPCheck{
		PingPath: ping,
		Target:   "v4only.test",
		Timeout:  2 * time.Second,
		Source:   mustSource(t, "2001:db8::2"),
	})
	checkICMPClass(t, o, model.ResultUnreachable)
	if !strings.Contains(o.Err, "IPv6") {
		t.Errorf("Err = %q, want the required family named", o.Err)
	}
	if _, err := os.Stat(argvPath); err == nil {
		t.Fatalf("ping ran despite the family mismatch (argv file exists)")
	}
}

// TestICMPUnknownSourceZoneIsConfigError: a zone that names no interface is a
// configuration fault, and ping is not launched with an argument the kernel
// cannot resolve.
func TestICMPUnknownSourceZoneIsConfigError(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath:     ping,
		Target:       "2001:4860:4860::8888",
		Timeout:      2 * time.Second,
		AllowPrivate: true,
		Source:       mustSource(t, "fe80::1%risu-no-such-if"),
	})
	checkICMPClass(t, o, model.ResultConfigError)
	if _, err := os.Stat(argvPath); err == nil {
		t.Fatalf("ping ran with an unknown zone (argv file exists)")
	}
}

// TestICMPSourceZoneInterfaceAccepted: an existing interface name is a valid
// scope and reaches ping unchanged.
func TestICMPSourceZoneInterfaceAccepted(t *testing.T) {
	if _, err := net.InterfaceByName("lo"); err != nil {
		t.Skipf("no loopback interface: %v", err)
	}
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath: ping,
		Target:   "2001:4860:4860::8888",
		Timeout:  2 * time.Second,
		Source:   mustSource(t, "fe80::1%lo"),
	})
	checkICMPClass(t, o, model.ResultOK)

	want := []string{"-c", "4", "-I", "fe80::1%lo", "2001:4860:4860::8888"}
	if got := readArgv(t, argvPath); !reflect.DeepEqual(got, want) {
		t.Errorf("ping argv = %q, want %q", got, want)
	}
}

// TestTCPUnknownSourceZoneIsConfigError: the Go socket path validates the zone
// itself instead of relying on Go's numeric-index fallback.
func TestTCPUnknownSourceZoneIsConfigError(t *testing.T) {
	addr, _, closeFn := remoteHost(t)
	defer closeFn()

	o := TCP(context.Background(), TCPCheck{
		Target:       "127.0.0.1",
		Port:         mustPort(t, addr),
		Timeout:      2 * time.Second,
		AllowPrivate: true,
		Source:       mustSource(t, "fe80::1%risu-no-such-if"),
	})
	if o.Class != model.ResultConfigError {
		t.Fatalf("Class = %q, Err = %q, want config_error", o.Class, o.Err)
	}
}

// TestTCPUnresolvableNameStaysUnreachable: a name lookup failure keeps its
// existing classification; only a family mismatch is a fixed resolution fault.
func TestTCPUnresolvableNameStaysUnreachable(t *testing.T) {
	stubLookup(t, func(context.Context, string, *netguard.Source) ([]net.IPAddr, error) {
		return nil, &net.DNSError{Err: "no such host", Name: "missing.test", IsNotFound: true}
	})

	o := TCP(context.Background(), TCPCheck{
		Target:  "missing.test",
		Port:    9,
		Timeout: time.Second,
	})
	if o.Class != model.ResultUnreachable {
		t.Fatalf("Class = %q, Err = %q, want unreachable", o.Class, o.Err)
	}
}

// TestDNSServerFamilyMismatchIsUnreachable: the resolver server is pinned like
// an ICMP target, so a server of the other family fails before dig runs.
func TestDNSServerFamilyMismatchIsUnreachable(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	dig := fakeDig(t, dnsFixture(t, "a.yaml"), 0, argvPath)

	stubLookup(t, func(context.Context, string, *netguard.Source) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
	})

	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Server:     "resolver.test",
		Timeout:    2 * time.Second,
		DigPath:    dig,
		Source:     mustSource(t, "2001:db8::2"),
	})
	if o.Class != model.ResultUnreachable {
		t.Fatalf("Class = %q, Err = %q, want unreachable", o.Class, o.Err)
	}
	if _, err := os.Stat(argvPath); err == nil {
		t.Fatalf("dig ran despite the family mismatch (argv file exists)")
	}
}

// TestFamilyMismatchClassifiesUnreachable: a target with no address in the
// source's family is a resolution fault, so every in-process classifier maps it
// to unreachable rather than internal_error.
func TestFamilyMismatchClassifiesUnreachable(t *testing.T) {
	err := fmt.Errorf("dial: %w", netguard.ErrNoMatchingFamily)
	if got := classify(err); got != model.ResultUnreachable {
		t.Errorf("classify = %q, want unreachable", got)
	}
	if got := classifyTLSError(err); got != model.ResultUnreachable {
		t.Errorf("classifyTLSError = %q, want unreachable", got)
	}
	if got := classifyTCP(err, "tcp"); got != model.ResultUnreachable {
		t.Errorf("classifyTCP = %q, want unreachable", got)
	}
}

// resolverBindFailure is what a source-bound lookup returns when the resolver's
// own socket cannot bind the configured source (EADDRNOTAVAIL from its dial).
func resolverBindFailure() error {
	return &net.OpError{
		Op:  "dial",
		Net: "udp",
		Err: &os.SyscallError{Syscall: "bind", Err: syscall.EADDRNOTAVAIL},
	}
}

// TestICMPResolverBindFailureIsConfigError: the target's lookup itself binds the
// configured source. If that bind fails, the fault is the source address, not
// the target, so it is a configuration error and ping never runs.
func TestICMPResolverBindFailureIsConfigError(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	stubLookup(t, func(context.Context, string, *netguard.Source) ([]net.IPAddr, error) {
		return nil, resolverBindFailure()
	})

	o := ICMP(context.Background(), ICMPCheck{
		PingPath: ping,
		Target:   "target.test",
		Timeout:  2 * time.Second,
		Source:   mustSource(t, nonLocalSource),
	})
	checkICMPClass(t, o, model.ResultConfigError)
	if _, err := os.Stat(argvPath); err == nil {
		t.Fatalf("ping ran despite the source bind failure (argv file exists)")
	}
}

// TestDNSResolverBindFailureIsConfigError is the same rule for the resolver
// server: a source that cannot be bound is a configuration fault, and dig is
// not launched.
func TestDNSResolverBindFailureIsConfigError(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	dig := fakeDig(t, dnsFixture(t, "a.yaml"), 0, argvPath)

	stubLookup(t, func(context.Context, string, *netguard.Source) ([]net.IPAddr, error) {
		return nil, resolverBindFailure()
	})

	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Server:     "resolver.test",
		Timeout:    2 * time.Second,
		DigPath:    dig,
		Source:     mustSource(t, nonLocalSource),
	})
	if o.Class != model.ResultConfigError {
		t.Fatalf("Class = %q, Err = %q, want config_error", o.Class, o.Err)
	}
	if _, err := os.Stat(argvPath); err == nil {
		t.Fatalf("dig ran despite the source bind failure (argv file exists)")
	}
}

// TestICMPUnresolvableNameStaysUnreachable: an ordinary lookup failure is still
// a reachability fault, not a configuration one.
func TestICMPUnresolvableNameStaysUnreachable(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	stubLookup(t, func(context.Context, string, *netguard.Source) ([]net.IPAddr, error) {
		return nil, &net.DNSError{Err: "no such host", Name: "missing.test", IsNotFound: true}
	})

	o := ICMP(context.Background(), ICMPCheck{
		PingPath: ping,
		Target:   "missing.test",
		Timeout:  2 * time.Second,
	})
	checkICMPClass(t, o, model.ResultUnreachable)
	if _, err := os.Stat(argvPath); err == nil {
		t.Fatalf("ping ran despite the resolution failure (argv file exists)")
	}
}
