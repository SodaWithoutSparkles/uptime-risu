package check

// Phase 21 item A tests for the checkers: a source address is judged before any
// external command or socket is used, ICMP turns a numeric IPv6 zone into the
// interface name iputils expects, and a TCP family mismatch stays unreachable.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

// localDirectedBroadcast returns the IPv4 broadcast address of one local
// interface, computed as addr | ^mask. The tests skip when the host has no
// interface with a real broadcast (a /32 point-to-point link has none).
func localDirectedBroadcast(t *testing.T) string {
	t.Helper()

	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("interfaces: %v", err)
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			if ip4 == nil {
				continue
			}
			mask := ipnet.Mask
			if len(mask) == net.IPv6len {
				mask = mask[12:]
			}
			if len(mask) != net.IPv4len {
				continue
			}
			broadcast := make(net.IP, net.IPv4len)
			for i := range broadcast {
				broadcast[i] = ip4[i] | ^mask[i]
			}
			// A /32 has no directed broadcast (broadcast == address), and the
			// limited broadcast is refused by ParseSource instead.
			if broadcast.Equal(ip4) || broadcast.Equal(net.IPv4bcast) {
				continue
			}
			return broadcast.String()
		}
	}
	t.Skip("no local IPv4 interface with a directed broadcast")
	return ""
}

// localUnicast returns one assigned non-broadcast IPv4 address of this host.
func localUnicast(t *testing.T) string {
	t.Helper()

	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("interfaces: %v", err)
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			if ip4 := ipnet.IP.To4(); ip4 != nil && !ip4.Equal(net.IPv4bcast) {
				return ip4.String()
			}
		}
	}
	t.Skip("no local IPv4 unicast address")
	return ""
}

// TestICMPBroadcastSourceIsConfigError: a local interface's broadcast is a bind
// fault, so it is refused before ping is launched.
func TestICMPBroadcastSourceIsConfigError(t *testing.T) {
	broadcast := localDirectedBroadcast(t)
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath: ping,
		Target:   "2001:4860:4860::8888",
		Timeout:  2 * time.Second,
		Source:   mustSource(t, broadcast),
	})
	checkICMPClass(t, o, model.ResultConfigError)
	if o.Err == "" {
		t.Error("Err is empty, want the bind-fault diagnostic")
	}
	if _, err := os.Stat(argvPath); err == nil {
		t.Fatalf("ping ran with a broadcast source (argv file exists)")
	}
}

// TestDNSBroadcastSourceIsConfigError is the same rule for dig's -b path.
func TestDNSBroadcastSourceIsConfigError(t *testing.T) {
	broadcast := localDirectedBroadcast(t)
	argvPath := filepath.Join(t.TempDir(), "argv")
	dig := fakeDig(t, dnsFixture(t, "a.yaml"), 0, argvPath)

	o := DNS(context.Background(), DNSCheck{
		Target:     "example.com",
		RecordType: "A",
		Server:     "1.1.1.1",
		Timeout:    2 * time.Second,
		DigPath:    dig,
		Source:     mustSource(t, broadcast),
	})
	checkDNSClass(t, o, model.ResultConfigError)
	if _, err := os.Stat(argvPath); err == nil {
		t.Fatalf("dig ran with a broadcast source (argv file exists)")
	}
}

// TestICMPAssignedSourcePasses: being a local broadcast is the fault, not being
// absent. An assigned unicast address is accepted and reaches -I unchanged.
func TestICMPAssignedSourcePasses(t *testing.T) {
	local := localUnicast(t)
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath:     ping,
		Target:       local,
		Timeout:      2 * time.Second,
		AllowPrivate: true,
		Source:       mustSource(t, local),
	})
	checkICMPClass(t, o, model.ResultOK)

	want := []string{"-c", "4", "-I", local, local}
	if got := readArgv(t, argvPath); len(got) != len(want) || got[2] != want[2] || got[4] != want[4] {
		t.Errorf("ping argv = %q, want %q", got, want)
	}
}

// TestICMPNumericZoneUsesInterfaceName: iputils reads an all-digit -I zone as
// an interface name, not an index, so the index must be rendered as the name.
func TestICMPNumericZoneUsesInterfaceName(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skipf("no loopback interface: %v", err)
	}
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath: ping,
		Target:   "2001:4860:4860::8888",
		Timeout:  2 * time.Second,
		Source:   mustSource(t, "fe80::1%"+strconv.Itoa(lo.Index)),
	})
	checkICMPClass(t, o, model.ResultOK)

	want := []string{"-c", "4", "-I", "fe80::1%" + lo.Name, "2001:4860:4860::8888"}
	got := readArgv(t, argvPath)
	if len(got) != len(want) {
		t.Fatalf("ping argv = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("ping argv[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestICMPMissingNumericZoneIsConfigError: an index that names no interface is
// a configuration fault and ping never runs.
func TestICMPMissingNumericZoneIsConfigError(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath: ping,
		Target:   "2001:4860:4860::8888",
		Timeout:  2 * time.Second,
		Source:   mustSource(t, "fe80::1%999999"),
	})
	checkICMPClass(t, o, model.ResultConfigError)
	if _, err := os.Stat(argvPath); err == nil {
		t.Fatalf("ping ran with a missing interface index (argv file exists)")
	}
}

// TestTCPFamilyMismatchIsUnreachable: the TCP checker keeps the http/tls
// classification for a target with no address in the source's family.
func TestTCPFamilyMismatchIsUnreachable(t *testing.T) {
	t.Run("classifier", func(t *testing.T) {
		err := fmt.Errorf("dial: %w", netguard.ErrNoMatchingFamily)
		if got := classifyTCP(err, "tcp"); got != model.ResultUnreachable {
			t.Errorf("classifyTCP = %q, want unreachable", got)
		}
	})

	t.Run("end to end name", func(t *testing.T) {
		stubLookup(t, func(context.Context, string, *netguard.Source) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		})

		o := TCP(context.Background(), TCPCheck{
			Target:  "v4only.test",
			Port:    9,
			Timeout: time.Second,
			Source:  mustSource(t, "2001:db8::2"),
		})
		if o.Class != model.ResultUnreachable {
			t.Fatalf("Class = %q, Err = %q, want unreachable", o.Class, o.Err)
		}
	})

	// A literal of the other family used to reach net.Dialer, whose
	// "no suitable address found" is a *net.AddrError and read as config_error.
	t.Run("literal", func(t *testing.T) {
		o := TCP(context.Background(), TCPCheck{
			Target:       "127.0.0.1",
			Port:         9,
			Timeout:      time.Second,
			AllowPrivate: true,
			Source:       mustSource(t, "2001:db8::2"),
		})
		if o.Class != model.ResultUnreachable {
			t.Fatalf("Class = %q, Err = %q, want unreachable", o.Class, o.Err)
		}
	})
}

// TestTCPFamilyMismatchIsNotConfigError guards the ordering in classifyTCP: a
// family mismatch is never a configuration fault.
func TestTCPFamilyMismatchIsNotConfigError(t *testing.T) {
	err := fmt.Errorf("dial: %w", netguard.ErrNoMatchingFamily)
	if got := classifyTCP(err, "tcp"); got == model.ResultConfigError {
		t.Errorf("classifyTCP = %q, want anything but config_error", got)
	}
	if !errors.Is(err, netguard.ErrNoMatchingFamily) {
		t.Errorf("test error does not wrap ErrNoMatchingFamily: %v", err)
	}
}
