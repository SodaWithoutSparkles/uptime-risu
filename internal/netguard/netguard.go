// Package netguard gates outbound connections and lookups so a monitor or a
// notification destination cannot reach a private address unless its
// configuration opts in with allow_private: true.
//
// The policy is enforced at dial time rather than when the configuration is
// loaded: a hostname that resolved to a public address at load time may resolve
// to a private one when the check actually runs, so only the address that is
// dialled is authoritative.
//
// Transport is direct-only: its Proxy field is always nil, so a monitor or a
// webhook never connects through HTTP_PROXY, HTTPS_PROXY or NO_PROXY. The
// destination named in the configuration is the destination that is validated.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// ErrBlockedPrivate is returned (wrapped in a descriptive error) when a
// connection or lookup targets a private address and allowPrivate is false.
var ErrBlockedPrivate = errors.New("blocked private address")

// ErrNoMatchingFamily is returned when the target has no address in the family
// of the configured source address. An external tool silently ignores a source
// of the other family, so the check would otherwise probe from the wrong
// network. It is a resolution fault, not a configuration fault: the checkers
// classify it unreachable, like any other failed resolution.
var ErrNoMatchingFamily = errors.New("target has no address in the source address family")

// ErrInvalidSourceZone is returned when a source address carries an IPv6 zone
// that names no network interface on this host. No target recovery can make
// such a source usable, so the checkers classify it as a configuration fault
// through IsBindFailure.
var ErrInvalidSourceZone = errors.New("source address zone does not name an existing network interface")

// ErrInvalidSourceAddress is returned when a source address cannot be used as a
// socket source: it is unspecified, multicast, the limited broadcast, or one of
// this host's IPv4 interface broadcast addresses. The last case cannot be told
// from the address alone, which is why it is judged when the source is used
// rather than when it is parsed.
var ErrInvalidSourceAddress = errors.New("source address is not a usable unicast address")

// ErrMissingHost is returned when a dial address has no host at all, such as
// ":8080". net.Dialer would resolve the empty host to the local machine and the
// private-address policy would never see an address, so the dial is refused
// instead of delegated.
var ErrMissingHost = errors.New("dial address has no host")

// resolverDialTimeout bounds one connection to a configured nameserver, so a
// silent nameserver cannot hold a lookup beyond its context indefinitely.
const resolverDialTimeout = 5 * time.Second

// transportDialTimeout mirrors net/http's DefaultTransport dial timeout, so
// Transport keeps the same connection bound it had before the guard was added.
const transportDialTimeout = 30 * time.Second

// Private reports whether ip is loopback, RFC1918, CGNAT 100.64/10,
// link-local (169.254/16, fe80::/10), ULA fc00::/7, unspecified
// (0.0.0.0, ::), another IANA special-purpose range that is not globally
// reachable, or an IPv4-mapped form of any of those. An IPv4 address embedded
// in 64:ff9b::/96, 64:ff9b:1::/48 or 2002::/16 is judged by the IPv4 rules.
func Private(ip net.IP) bool {
	if ip == nil {
		return false
	}
	// To4 converts every IPv4 form, including an IPv4-mapped IPv6 address, to a
	// 4-byte address, so mapped forms are judged by the IPv4 rules below.
	if v4 := ip.To4(); v4 != nil {
		switch {
		case v4[0] == 0: // 0.0.0.0/8
			return true
		case v4[0] == 127: // 127.0.0.0/8
			return true
		case v4[0] == 10: // 10.0.0.0/8
			return true
		case v4[0] == 172 && v4[1]&0xf0 == 16: // 172.16.0.0/12
			return true
		case v4[0] == 192 && v4[1] == 168: // 192.168.0.0/16
			return true
		case v4[0] == 100 && v4[1]&0xc0 == 64: // 100.64.0.0/10
			return true
		case v4[0] == 169 && v4[1] == 254: // 169.254.0.0/16
			return true
		case v4[0] == 192 && v4[1] == 0 && v4[2] == 0: // 192.0.0.0/24
			// 192.0.0.9 and 192.0.0.10 are anycast addresses that are
			// globally reachable; the rest of the /24 is special-purpose.
			return v4[3] != 9 && v4[3] != 10
		case v4[0] == 192 && v4[1] == 0 && v4[2] == 2: // 192.0.2.0/24
			return true
		case v4[0] == 192 && v4[1] == 88 && v4[2] == 99: // 192.88.99.0/24
			return true
		case v4[0] == 198 && (v4[1] == 18 || v4[1] == 19): // 198.18.0.0/15
			return true
		case v4[0] == 198 && v4[1] == 51 && v4[2] == 100: // 198.51.100.0/24
			return true
		case v4[0] == 203 && v4[1] == 0 && v4[2] == 113: // 203.0.113.0/24
			return true
		case v4[0]&0xf0 == 240: // 240.0.0.0/4
			return true
		}
		return false
	}

	if len(ip) != net.IPv6len {
		// Neither a valid IPv4 nor a valid IPv6 address; there is no rule to
		// apply, so it is not reported as private.
		return false
	}

	switch {
	case ip.IsUnspecified(): // ::
		return true
	case ip.IsLoopback(): // ::1
		return true
	case ip[0] == 0xfe && ip[1]&0xc0 == 0x80: // fe80::/10
		return true
	case ip[0]&0xfe == 0xfc: // fc00::/7
		return true
	case ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b &&
		ip[4] == 0 && ip[5] == 0 && ip[6] == 0 && ip[7] == 0 &&
		ip[8] == 0 && ip[9] == 0 && ip[10] == 0 && ip[11] == 0: // 64:ff9b::/96
		// The embedded IPv4 address is the last 4 bytes. It is a 4-byte form,
		// so the recursive call takes the IPv4 branch and cannot recurse again.
		return Private(net.IPv4(ip[12], ip[13], ip[14], ip[15]))
	case ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b &&
		ip[4] == 0 && ip[5] == 0x01: // 64:ff9b:1::/48
		// A /48 translation embeds the IPv4 address at bits 48..79 (bytes
		// 6..9), not in the last 4 bytes as the /96 well-known prefix does:
		// judging the suffix would pass an address whose embedded address is
		// private whenever the suffix happens to look public.
		return Private(net.IPv4(ip[6], ip[7], ip[8], ip[9]))
	case ip[0] == 0x20 && ip[1] == 0x02: // 2002::/16 (6to4)
		// The embedded IPv4 address is bytes 2..5 of the 16-byte form.
		return Private(net.IPv4(ip[2], ip[3], ip[4], ip[5]))
	case ip[0] == 0x01 && ip[1] == 0 && ip[2] == 0 && ip[3] == 0 &&
		ip[4] == 0 && ip[5] == 0 && ip[6] == 0 && ip[7] == 0: // 100::/64
		return true
	case ip[0] == 0x01 && ip[1] == 0 && ip[2] == 0 && ip[3] == 0 &&
		ip[4] == 0 && ip[5] == 0 && ip[6] == 0 && ip[7] == 0x01: // 100:0:0:1::/64
		return true
	case ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0 && ip[3] == 0: // 2001::/32 (Teredo)
		return true
	case ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0 && ip[3] == 0x02 &&
		ip[4] == 0 && ip[5] == 0: // 2001:2::/48
		return true
	case ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0 &&
		(ip[3]&0xf0 == 0x10 || ip[3]&0xf0 == 0x20): // 2001:10::/28 (ORCHIDv1) and 2001:20::/28 (ORCHIDv2)
		return true
	case ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0x0d && ip[3] == 0xb8: // 2001:db8::/32
		return true
	case ip[0] == 0x3f && ip[1] == 0xff && ip[2]&0xf0 == 0x00: // 3fff::/20
		return true
	case ip[0] == 0x5f && ip[1] == 0: // 5f00::/16
		return true
	}
	return false
}

// blockedError names the address that was refused. Unwrap exposes
// ErrBlockedPrivate so a caller can classify the fault with errors.Is.
type blockedError struct {
	ip net.IP
}

func (e *blockedError) Error() string {
	return fmt.Sprintf("blocked private address %s: allow_private is false", e.ip)
}

func (e *blockedError) Unwrap() error { return ErrBlockedPrivate }

// CheckIP returns nil when allowPrivate is true or ip is public. Otherwise it
// returns an error matching errors.Is(err, ErrBlockedPrivate) whose message is
// "blocked private address <ip>: allow_private is false".
func CheckIP(ip net.IP, allowPrivate bool) error {
	if allowPrivate || ip == nil {
		return nil
	}
	if !Private(ip) {
		return nil
	}
	return &blockedError{ip: ip}
}

// LookupIPAddr resolves host to every address the system returns, using a
// resolver bound to src. It is a package-level variable so tests can substitute
// a fake resolver and observe the source it is handed without touching the
// network; production code never reassigns it.
var LookupIPAddr = func(ctx context.Context, host string, src *Source) ([]net.IPAddr, error) {
	return Resolver(src).LookupIPAddr(ctx, host)
}

// Resolver returns a resolver whose own socket is bound to src, so a lookup
// leaves through the configured source rather than the route default.
// PreferGo is required: only the Go resolver can be given a bound dialer.
//
// A nil src resolves through the route default, exactly like
// net.DefaultResolver. The nameserver address itself is not policy-checked: it
// comes from the host's resolver configuration, not from a monitor.
func Resolver(src *Source) *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := &net.Dialer{Timeout: resolverDialTimeout}
			if src != nil {
				// The resolver's own socket binds the configured source, so it
				// is judged here too: a broadcast or otherwise non-unicast
				// source would fail the bind after the lookup started, and the
				// check would read as unreachable instead of a configuration
				// fault.
				if err := ValidateSource(src); err != nil {
					return nil, err
				}
				// The Go resolver opens both UDP and TCP sockets (a truncated
				// answer is retried over TCP), and net.Dialer rejects a local
				// address of the other socket type.
				switch {
				case strings.HasPrefix(network, "tcp"):
					d.LocalAddr = &net.TCPAddr{IP: src.IP, Zone: src.Zone}
				default:
					d.LocalAddr = &net.UDPAddr{IP: src.IP, Zone: src.Zone}
				}
			}
			return d.DialContext(ctx, network, address)
		},
	}
}

// ValidateZone reports whether an IPv6 zone names an existing network
// interface: an interface name, or a decimal index that exists. An empty zone
// is the unscoped case and is valid.
//
// Go's socket code reads a numeric zone as an interface index and its own
// fallback is not enough here: dig and ping each apply their own
// interpretation, so the zone is validated before it reaches any of them.
func ValidateZone(zone string) error {
	_, err := ZoneInterfaceName(zone)
	return err
}

// ZoneInterfaceName returns the interface name an IPv6 zone denotes, resolving
// a decimal index to its name. It reports ErrInvalidSourceZone when the index
// or name does not exist, and returns "" for the unscoped case.
//
// iputils reads the -I argument as a name first, so a numeric zone must be
// rendered as the interface's name before it is handed to ping.
func ZoneInterfaceName(zone string) (string, error) {
	if zone == "" {
		return "", nil
	}
	if idx, ok := decimalIndex(zone); ok {
		iface, err := net.InterfaceByIndex(idx)
		if err != nil {
			return "", fmt.Errorf("%w: interface index %d does not exist", ErrInvalidSourceZone, idx)
		}
		return iface.Name, nil
	}
	if _, err := net.InterfaceByName(zone); err != nil {
		return "", fmt.Errorf("%w: no interface has that name", ErrInvalidSourceZone)
	}
	return zone, nil
}

// decimalIndex reports whether zone is a non-empty run of ASCII digits and
// returns it. An all-digit value too large for an int is reported as -1, which
// no interface carries, so it is rejected like any other missing index.
func decimalIndex(zone string) (int, bool) {
	if zone == "" {
		return 0, false
	}
	for i := 0; i < len(zone); i++ {
		if zone[i] < '0' || zone[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(zone)
	if err != nil {
		return -1, true
	}
	return n, true
}

// localInterfaceNetworks reports the address prefixes of this host's
// interfaces. It is a package-level variable so tests can inject interface
// data; production code never reassigns it. Interfaces are read on each call
// because an address can appear while the daemon runs.
var localInterfaceNetworks = func() []*net.IPNet { return interfaceNetworks() }

// configuredBroadcastAddrs reports the IPv4 broadcast addresses this host's
// interfaces registered explicitly. Linux lets IFA_BROADCAST differ from
// addr | ^mask, so these cannot be derived from the interface prefixes. It is a
// package-level variable so tests can inject addresses; production code never
// reassigns it.
var configuredBroadcastAddrs = platformBroadcastAddrs

// interfaceNetworks returns the address prefix of every local interface
// address.
func interfaceNetworks() []*net.IPNet {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []*net.IPNet
	for i := range ifaces {
		addrs, err := ifaces[i].Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok {
				out = append(out, ipnet)
			}
		}
	}
	return out
}

// localBroadcastAddrs returns the IPv4 directed broadcast address of every
// local interface prefix.
func localBroadcastAddrs() []net.IP {
	var out []net.IP
	for _, ipnet := range localInterfaceNetworks() {
		if broadcast := directedBroadcast(ipnet); broadcast != nil {
			out = append(out, broadcast)
		}
	}
	return out
}

// directedBroadcast computes addr | ^mask for one interface prefix. A prefix
// with fewer than two host bits has no directed broadcast: RFC 3021 defines a
// /31 point-to-point pair with no broadcast address, and a /32 names a single
// host. Both contribute nothing, so neither address of a /31 is mistaken for a
// broadcast.
func directedBroadcast(ipnet *net.IPNet) net.IP {
	if ipnet == nil {
		return nil
	}
	ip4 := ipnet.IP.To4()
	if ip4 == nil {
		return nil
	}
	mask := ipnet.Mask
	if len(mask) == net.IPv6len {
		mask = mask[12:]
	}
	if len(mask) != net.IPv4len {
		return nil
	}
	ones, bits := mask.Size()
	if bits != net.IPv4len*8 || ones > 30 {
		return nil
	}
	broadcast := make(net.IP, net.IPv4len)
	for j := range broadcast {
		broadcast[j] = ip4[j] | ^mask[j]
	}
	return broadcast
}

// ValidateSource reports whether src can be bound as an outbound socket
// source: its zone must name an existing interface and its address must be
// unicast and not one of this host's IPv4 broadcast addresses. A nil source is
// the route default and is always valid.
//
// The address does not have to be assigned right now: a VPN that comes up after
// the monitor is configured must still be usable, and the bind itself reports
// EADDRNOTAVAIL when it is genuinely absent. Only address classes no bind can
// use are refused here.
//
// Every error matches ErrInvalidSourceZone or ErrInvalidSourceAddress, so
// IsBindFailure reports it and the checkers classify it as config_error.
func ValidateSource(src *Source) error {
	if src == nil || src.IP == nil {
		return nil
	}
	if err := ValidateZone(src.Zone); err != nil {
		return err
	}
	return validateSourceAddress(src.IP)
}

// validateSourceAddress rejects the address classes a socket cannot bind as a
// source. The messages are fixed text and never echo the configured value,
// which an operator could otherwise mistake for a credential in a log line.
func validateSourceAddress(ip net.IP) error {
	if v4 := ip.To4(); v4 != nil {
		if v4.Equal(net.IPv4zero) {
			return fmt.Errorf("%w: it must be a specific address, not an unspecified one", ErrInvalidSourceAddress)
		}
		if v4.IsMulticast() {
			return fmt.Errorf("%w: it must not be a multicast address", ErrInvalidSourceAddress)
		}
		if v4.Equal(net.IPv4bcast) {
			return fmt.Errorf("%w: it must not be the limited broadcast address", ErrInvalidSourceAddress)
		}
		configured, err := configuredBroadcastAddrs()
		if err != nil {
			return fmt.Errorf("%w: could not verify local IPv4 broadcast addresses", ErrInvalidSourceAddress)
		}
		broadcasts := append(localBroadcastAddrs(), configured...)
		for _, broadcast := range broadcasts {
			if b4 := broadcast.To4(); b4 != nil && b4.Equal(v4) {
				return fmt.Errorf("%w: it must not be a local interface's broadcast address", ErrInvalidSourceAddress)
			}
		}
		return nil
	}

	switch {
	case ip.IsUnspecified():
		return fmt.Errorf("%w: it must be a specific address, not an unspecified one", ErrInvalidSourceAddress)
	case ip.IsMulticast():
		return fmt.Errorf("%w: it must not be a multicast address", ErrInvalidSourceAddress)
	}
	return nil
}

// sourceWantsIPv4 reports the address family the configured source selects. A
// nil source is the route default and selects no family.
func sourceWantsIPv4(src *Source) bool {
	return src != nil && src.IP.To4() != nil
}

// selectFamily returns the first answer whose family matches src, or the first
// answer when no source is configured.
func selectFamily(addrs []net.IPAddr, src *Source) *net.IPAddr {
	if len(addrs) == 0 {
		return nil
	}
	if src == nil {
		return &addrs[0]
	}
	want4 := sourceWantsIPv4(src)
	for i := range addrs {
		if (addrs[i].IP.To4() != nil) == want4 {
			return &addrs[i]
		}
	}
	return nil
}

// noMatchingFamilyError names the family the source requires. The text is fixed
// apart from the family name and never echoes a configured value.
func noMatchingFamilyError(src *Source) error {
	family := "IPv6"
	if sourceWantsIPv4(src) {
		family = "IPv4"
	}
	return fmt.Errorf("%w: the configured source address is %s, so the target must have an %s address",
		ErrNoMatchingFamily, family, family)
}

// ipAddrHost renders a resolved address for a dial, keeping an IPv6 zone.
func ipAddrHost(addr *net.IPAddr) string {
	if addr.Zone != "" && addr.IP.To4() == nil {
		return addr.IP.String() + "%" + addr.Zone
	}
	return addr.IP.String()
}

// CheckHost resolves a literal IP, bracketed IPv6 literal, or hostname and
// applies CheckIP to every answer. When allowPrivate is true it returns nil
// without resolving. A resolver failure is returned unchanged, so the caller
// keeps its existing classification for an unresolvable name.
//
// A hostname is resolved through a resolver bound to src, so the lookup itself
// leaves through the configured source. A nil src uses the route default.
//
// A zone suffix on an IPv6 literal (fe80::1%eth0) is not part of the address
// and is stripped before parsing; otherwise the literal would fail to parse and
// would slip past the policy.
func CheckHost(ctx context.Context, host string, allowPrivate bool, src *Source) error {
	if allowPrivate {
		return nil
	}

	host = normalizeHost(host)

	if ip := parseLiteral(host); ip != nil {
		return CheckIP(ip, allowPrivate)
	}

	addrs, err := LookupIPAddr(ctx, host, src)
	if err != nil {
		return err
	}
	for _, addr := range addrs {
		if err := CheckIP(addr.IP, allowPrivate); err != nil {
			return err
		}
	}
	return nil
}

// Pin resolves host (literal, bracketed IPv6, or name) and returns a single
// validated numeric address suitable for passing to an external command.
// With allowPrivate true it still resolves (the caller needs the address)
// but performs no policy check.
//
// The return value is always built from the parsed address, never from the
// input: ip.String() for IPv4, or ip.String()+"%"+zone for an IPv6 literal
// that carries an acceptable zone. A literal whose address part does not parse
// is resolved as a name. A "%" suffix is a zone only on IPv6: on IPv4 it is
// rejected, because ping and dig would interpret it however the host's libc
// does. A zone must be non-empty and free of "%", whitespace and "/", so it
// cannot change how the command parses the argument. A name is resolved once
// through a resolver bound to src; every answer is policy-checked, then the
// first answer whose family matches src is selected. Resolver errors are
// returned unchanged so the caller can keep its own classification.
//
// A source of the other family is an error (ErrNoMatchingFamily) rather than a
// silent fallback: BusyBox ping drops an incompatible -I and probes from the
// route default. No source configured keeps the previous behaviour: the first
// answer is returned.
func Pin(ctx context.Context, host string, allowPrivate bool, src *Source) (string, error) {
	host = normalizeHost(host)

	// One parse decides everything: the address part of the optional zone
	// suffix, the family, and the returned spelling.
	addr, zone, hasZone := strings.Cut(host, "%")
	if ip := net.ParseIP(addr); ip != nil {
		if err := CheckIP(ip, allowPrivate); err != nil {
			return "", err
		}
		// A literal is a single answer, so the family rule applies to it too.
		if src != nil && (ip.To4() != nil) != sourceWantsIPv4(src) {
			return "", noMatchingFamilyError(src)
		}
		if !hasZone {
			return ip.String(), nil
		}
		if ip.To4() != nil {
			return "", fmt.Errorf("address %q has a %% suffix: a zone is only meaningful on an IPv6 address", host)
		}
		if !validZone(zone) {
			return "", fmt.Errorf("address %q has an invalid IPv6 zone: it must not be empty or contain %%, whitespace or /", host)
		}
		return ip.String() + "%" + zone, nil
	}

	addrs, err := LookupIPAddr(ctx, host, src)
	if err != nil {
		return "", err
	}
	if len(addrs) == 0 {
		return "", &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
	}
	for _, addr := range addrs {
		if err := CheckIP(addr.IP, allowPrivate); err != nil {
			return "", err
		}
	}
	selected := selectFamily(addrs, src)
	if selected == nil {
		return "", noMatchingFamilyError(src)
	}
	return selected.IP.String(), nil
}

// validZone reports whether zone is acceptable as an IPv6 scope: non-empty and
// free of the characters that could change how an external command parses the
// address (% would introduce a second zone, whitespace could split the
// argument, / is not part of an interface name).
func validZone(zone string) bool {
	if zone == "" {
		return false
	}
	for _, r := range zone {
		if r == '%' || r == '/' || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// normalizeHost trims surrounding space and removes one pair of brackets around
// an IPv6 literal.
func normalizeHost(host string) string {
	host = strings.TrimSpace(host)
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	return host
}

// parseLiteral parses a literal address, ignoring an IPv6 zone suffix. It
// returns nil when host is a name rather than a literal. It exists for the
// callers that only classify an address (CheckHost, the dialer); Pin builds its
// return value from the parsed address instead and does not use it.
func parseLiteral(host string) net.IP {
	addr, _, _ := strings.Cut(host, "%")
	return net.ParseIP(addr)
}

// BoundDialer is a guarded outbound dialer: it applies the private-address
// policy, binds the socket to the configured source address, and resolves a
// hostname through a resolver bound to the same source.
type BoundDialer struct {
	// KeepAlive is the TCP keep-alive period, mirroring net.Dialer. Zero means
	// net.Dialer's default period.
	KeepAlive time.Duration

	allowPrivate bool
	src          *Source
	base         *net.Dialer
}

// Dialer returns a BoundDialer with the given timeout whose ControlContext hook
// applies CheckIP to the resolved address before the connection completes.
//
// When src is non-nil, the dialer binds the socket to src through the
// underlying net.Dialer's LocalAddr: a *net.TCPAddr carrying the parsed IP and,
// on IPv6, the zone. A nil src leaves LocalAddr unset, so the kernel picks the
// source address from the route — the behaviour every configuration had before
// this key existed. Binding never changes the private-target policy: the
// ControlContext hook, which sees the destination address, still runs unchanged.
func Dialer(allowPrivate bool, timeout time.Duration, src *Source) *BoundDialer {
	d := &net.Dialer{
		Timeout: timeout,
		ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				// A non host:port address (a unix socket path, for example) has
				// no IP to judge; the dial itself decides.
				return nil
			}
			// A scoped IPv6 address arrives as [fe80::1%eth0]:443. The zone is
			// not part of the address, and net.ParseIP rejects it, so it must
			// be stripped before the policy can see the address.
			ip := parseLiteral(host)
			if ip == nil {
				return nil
			}
			return CheckIP(ip, allowPrivate)
		},
	}
	if src != nil {
		d.LocalAddr = &net.TCPAddr{IP: src.IP, Zone: src.Zone}
	}
	return &BoundDialer{allowPrivate: allowPrivate, src: src, base: d}
}

// DialContext dials network address. A non host:port address (a unix socket)
// and a literal host are handed to the guarded net.Dialer unchanged; the
// ControlContext hook still applies the policy to the literal.
//
// Only a tcp network carries a host:port address. Any other network is
// delegated without splitting or resolving, so a colon inside a unix socket
// path stays part of the path and never triggers a lookup.
//
// An address with no host (":8080", as a URL "http://:8080" yields) is refused:
// net.Dialer resolves the empty host to the local machine, so delegating it
// would reach a local listener without the policy ever seeing an address.
//
// A hostname is resolved through the source-bound resolver instead of
// net.Dialer's implicit resolution: net.Dialer would look the name up over the
// route default before LocalAddr could apply, and it might select an address of
// the other family. Every answer is validated with CheckIP, then every answer
// of the source's family becomes a candidate. The candidates are tried in order
// under one shared deadline; the first success wins and otherwise the last
// error is returned, so one dead address in a rotated answer set does not fail
// the check.
func (d *BoundDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	// The source is judged before anything is opened. A broadcast or
	// non-unicast source cannot be bound even though ParseSource could not
	// recognise it, and a zone that names no interface has the same effect.
	if err := ValidateSource(d.src); err != nil {
		return nil, err
	}

	if !strings.HasPrefix(network, "tcp") {
		return d.dialer().DialContext(ctx, network, address)
	}

	host, port, err := net.SplitHostPort(address)
	if err != nil {
		// A non host:port address (a unix socket path, for example) has no IP
		// to judge; the dial itself decides.
		return d.dialer().DialContext(ctx, network, address)
	}
	if host == "" {
		return nil, ErrMissingHost
	}
	if ip := parseLiteral(host); ip != nil {
		// A literal is a single answer, so the family rule applies to it too.
		// Delegating a mismatched literal to net.Dialer would fail with an
		// address error ("no suitable address found"), which reads as a
		// configuration fault; the right verdict is the same resolution fault
		// Pin reports.
		if d.src != nil && (ip.To4() != nil) != sourceWantsIPv4(d.src) {
			return nil, noMatchingFamilyError(d.src)
		}
		return d.dialer().DialContext(ctx, network, address)
	}

	addrs, err := LookupIPAddr(ctx, host, d.src)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
	}
	for _, addr := range addrs {
		if err := CheckIP(addr.IP, d.allowPrivate); err != nil {
			return nil, err
		}
	}
	candidates := familyCandidates(addrs, d.src)
	if len(candidates) == 0 {
		return nil, noMatchingFamilyError(d.src)
	}
	return d.dialCandidates(ctx, network, candidates, port)
}

// dialOne opens one outbound connection. It is a package-level variable so tests
// can drive candidate failover without opening sockets; production code never
// reassigns it.
var dialOne = func(ctx context.Context, d *net.Dialer, network, address string) (net.Conn, error) {
	return d.DialContext(ctx, network, address)
}

// familyCandidates returns the answers that can be reached from src, preserving
// the resolver's order. With no source every answer is a candidate.
func familyCandidates(addrs []net.IPAddr, src *Source) []net.IPAddr {
	if src == nil {
		return addrs
	}
	want4 := sourceWantsIPv4(src)
	out := make([]net.IPAddr, 0, len(addrs))
	for i := range addrs {
		if (addrs[i].IP.To4() != nil) == want4 {
			out = append(out, addrs[i])
		}
	}
	return out
}

// dialCandidates tries each candidate in order. The dialer's timeout is turned
// into one overall context deadline before the first attempt, so a slow attempt
// does not grant the next a fresh timeout. Each attempt except the last is given
// a fair share of the time remaining, so an address that stalls without failing
// cannot consume the whole budget and hide a healthy later address; the last
// attempt receives the overall deadline. The last failure is reported when every
// candidate fails.
func (d *BoundDialer) dialCandidates(ctx context.Context, network string, candidates []net.IPAddr, port string) (net.Conn, error) {
	base := d.dialer()
	if base.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, base.Timeout)
		defer cancel()
		base.Timeout = 0
	}
	overallDeadline, hasDeadline := ctx.Deadline()

	var lastErr error
	for i := range candidates {
		attemptCtx := ctx
		var cancel context.CancelFunc
		if remaining := len(candidates) - i; hasDeadline && remaining > 1 {
			attemptCtx, cancel = context.WithTimeout(ctx, time.Until(overallDeadline)/time.Duration(remaining))
		}
		conn, err := dialOne(attemptCtx, base, network, net.JoinHostPort(ipAddrHost(&candidates[i]), port))
		if cancel != nil {
			cancel()
		}
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

// dialer returns the underlying net.Dialer with the current KeepAlive applied.
// The copy keeps the ControlContext guard and the bound LocalAddr.
func (d *BoundDialer) dialer() *net.Dialer {
	base := *d.base
	base.KeepAlive = d.KeepAlive
	return &base
}

// Transport clones base (or http.DefaultTransport when base is nil) and
// installs the guarded dialer. It serves one request and its redirects using
// the absolute deadline from ctx. All hops connect directly through the guard,
// including HTTPS.
//
// When src is non-nil the dialer binds every hop's socket to it, so a redirect
// keeps the same outbound source.
func Transport(ctx context.Context, allowPrivate bool, src *Source, base *http.Transport) *http.Transport {
	if base == nil {
		base = http.DefaultTransport.(*http.Transport)
	}
	tr := base.Clone()
	d := Dialer(allowPrivate, transportDialTimeout, src)
	d.KeepAlive = transportDialTimeout
	tr.DialContext = d.DialContext
	if deadline, ok := ctx.Deadline(); ok {
		// net/http strips the request deadline so a dial can outlive the
		// request that started it. Restore the deadline so DNS and candidate
		// dials share the request's remaining time, including on redirects.
		tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			ctx, cancel := context.WithDeadline(ctx, deadline)
			defer cancel()
			return d.DialContext(ctx, network, address)
		}
	}
	tr.Proxy = nil
	tr.DialTLSContext = nil
	tr.DialTLS = nil
	return tr
}

// Source is one resolved outbound source address: an IP literal and, on IPv6,
// an optional zone. It is the parsed form of a monitor's effective
// `source_address` or the global `risu.networking.outbound_source_address`.
//
// The zero value is not a source: a nil *Source means "use the route default",
// which is why the loaders and the checkers pass a pointer.
type Source struct {
	// IP is the parsed address. It is always non-nil on a *Source returned by
	// ParseSource.
	IP net.IP
	// Zone is the IPv6 scope (an interface name such as eth0). It is empty for
	// IPv4 and for an unscoped IPv6 address.
	Zone string
}

// String renders the source in the spelling the checkers hand to an external
// command: ip.String() for IPv4, or ip.String()+"%"+zone for a scoped IPv6
// address. The output is always built from the parsed address, never from the
// configuration text.
func (s *Source) String() string {
	if s == nil || s.IP == nil {
		return ""
	}
	if s.Zone == "" {
		return s.IP.String()
	}
	return s.IP.String() + "%" + s.Zone
}

// ParseSource parses an outbound source address: an IP literal, with an optional
// non-empty %zone on IPv6 only. "" (or whitespace) is the route default and
// returns (nil, nil). A hostname, a malformed address, a bracketed literal or a
// zone on IPv4 is an error.
//
// The error messages are fixed text: they never echo the configured value, which
// an operator could otherwise mistake for a credential in a log line.
func ParseSource(raw string) (*Source, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}

	addr, zone, hasZone := strings.Cut(s, "%")
	ip := net.ParseIP(addr)
	if ip == nil {
		return nil, errors.New("source address must be an IP literal")
	}
	// An unspecified address is a wildcard bind: the kernel chooses the source
	// from the route, so the configured value would be silently ignored. That is
	// not a specific address and is rejected rather than accepted as a no-op.
	if ip.IsUnspecified() {
		return nil, errors.New("source address must be a specific address, not an unspecified one")
	}
	// Linux clears the transmit source for a multicast or broadcast bind, so
	// the configured value would be silently ignored, exactly like an
	// unspecified address.
	if ip.IsMulticast() {
		return nil, errors.New("source address must not be a multicast address")
	}
	if v4 := ip.To4(); v4 != nil && v4.Equal(net.IPv4bcast) {
		return nil, errors.New("source address must not be the limited broadcast address")
	}
	if hasZone {
		if ip.To4() != nil {
			return nil, errors.New("source address must not carry a zone on IPv4")
		}
		if !validZone(zone) {
			return nil, errors.New("source address zone must not be empty or contain %, whitespace or /")
		}
	}
	return &Source{IP: ip, Zone: zone}, nil
}

// IsBindFailure reports whether err is a socket bind failure rather than a
// reachability fault: the configured source address does not exist on this host
// (EADDRNOTAVAIL), the kernel rejected it (EINVAL), it is not a usable unicast
// source (ErrInvalidSourceAddress), or its IPv6 zone names no interface
// (ErrInvalidSourceZone). The checkers classify it as config_error, because no
// amount of target recovery can make an address the host does not carry usable.
//
// The errno alone is not enough: a connect can fail with EADDRNOTAVAIL too, and
// that is a routing fault. Only a syscall that names the bind operation counts.
// The Go resolver drops the syscall and keeps only its text in *net.DNSError,
// so a matching message there counts too.
func IsBindFailure(err error) bool {
	if errors.Is(err, ErrInvalidSourceZone) || errors.Is(err, ErrInvalidSourceAddress) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		text := strings.ToLower(dnsErr.Err)
		if strings.Contains(text, "cannot assign requested address") || strings.Contains(text, "bind:") {
			return true
		}
	}
	var sysErr *os.SyscallError
	if errors.As(err, &sysErr) && sysErr.Syscall == "bind" {
		return errors.Is(sysErr.Err, syscall.EADDRNOTAVAIL) || errors.Is(sysErr.Err, syscall.EINVAL)
	}
	return false
}
