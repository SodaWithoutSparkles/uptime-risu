package check

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

// TCPCheck is the type-specific input of a TCP check (§5.2). It is a plain
// struct, deliberately independent of internal/config, so the engine can fill
// it from a resolved monitor without an import cycle.
//
// A check runs in exactly one of two modes. When Socket is empty it dials
// Target:Port over TCP; when Socket is set it dials that unix-domain socket and
// Target and Port must be zero.
type TCPCheck struct {
	// Socket is the path of a unix-domain socket to connect to. It must be an
	// absolute filesystem path: abstract sockets (a leading "@") are not
	// supported. When it is set, Target and Port must be zero.
	Socket string
	// Target is the host to connect to: a DNS name, an IPv4 literal, or an
	// IPv6 literal (with an optional zone). Brackets around an IPv6 literal are
	// accepted and normalised away. An empty or unparsable target is a
	// config_error. It is ignored in socket mode and must be empty there.
	Target string
	// Port is the destination port, 1..65535. Anything else is a config_error.
	// It is ignored in socket mode and must be zero there.
	Port int
	// Timeout bounds the connection attempt, including name resolution. Zero
	// means DefaultTimeout; negative is a config_error.
	Timeout time.Duration
	// AllowPrivate permits the connection to reach a private address
	// (loopback, RFC1918, CGNAT, link-local, ULA or unspecified). It is the
	// resolved per-monitor allow_private and defaults to false; the guard is
	// applied when the connection is dialled. Socket mode does not dial over
	// the network and ignores it.
	AllowPrivate bool
	// Source binds the outbound socket to this address. nil means the route
	// default. Socket mode does not dial over the network and ignores it.
	Source *netguard.Source
}

// maxUnixSocketPath is the longest unix-domain socket path Linux accepts: the
// sun_path field is 108 bytes including the terminating NUL.
const maxUnixSocketPath = 107

// TCP executes one TCP or unix-domain-socket check and classifies the outcome
// per §5.4.3:
//
//   - a completed connection                  -> ResultOK, OK=true
//   - DNS failure, connection refused,        -> ResultUnreachable
//     no route, connection reset, missing
//     socket file
//   - context deadline or dial timeout        -> ResultTimeout
//   - empty/unparsable target, invalid port,  -> ResultConfigError
//     invalid socket path, permission denied,
//     negative timeout
//   - any other unexpected fault              -> ResultInternalError
//
// §5.2 defines no further assertions for TCP: a successful connection is
// healthy, so the connection is closed immediately and no byte is read from or
// written to it. Latency is the wall duration of the dial. Err is a bounded,
// human-readable diagnostic and never contains a secret: the target and the
// socket path are not secret material.
//
// The check performs no retries and holds no package-level mutable state, so it
// is safe for concurrent use. A timeout is always enforced: the caller's
// context and the dialer both carry one, and the earlier of the two wins, so a
// check can never hang the scheduler (§3.1).
func TCP(ctx context.Context, c TCPCheck) (out Outcome) {
	// §3.2: a monitor fault must not crash the daemon. A panic inside the
	// checker surfaces as the §5.4.3 internal_error class instead.
	defer func() {
		if r := recover(); r != nil {
			out = result(model.ResultInternalError, 0, fmt.Sprintf("panic: %v", r))
		}
	}()

	if ctx == nil {
		ctx = context.Background()
	}

	timeout := c.Timeout
	switch {
	case timeout < 0:
		return configError("timeout must not be negative")
	case timeout == 0:
		timeout = DefaultTimeout
	}

	network, addr, err := tcpDialAddress(c)
	if err != nil {
		return configError(err.Error())
	}

	// A derived deadline guarantees a bound even when the caller's context has
	// none; when the caller's deadline is earlier, WithTimeout keeps it.
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dialer := netguard.Dialer(c.AllowPrivate, timeout, tcpSource(c.Source, network))

	start := time.Now()
	conn, err := dialer.DialContext(runCtx, network, addr)
	if err != nil {
		// result caps the diagnostic; neither the target nor the socket path is
		// secret material, so no redaction is required here.
		return result(classifyTCP(err, network), time.Since(start), err.Error())
	}
	// A completed handshake is the whole assertion (§5.2); there is nothing to
	// exchange. The close is unconditional and its error is irrelevant.
	conn.Close()

	return result(model.ResultOK, time.Since(start), "")
}

// tcpDialAddress validates a check and returns the network and address to dial.
// The two addressing modes are mutually exclusive, so a socket with a target or
// port is a configuration fault rather than a silently ignored field.
func tcpDialAddress(c TCPCheck) (network, addr string, err error) {
	if c.Socket != "" {
		if c.Target != "" || c.Port != 0 {
			return "", "", errors.New("socket and target/port are mutually exclusive")
		}
		if err := validateUnixSocketPath(c.Socket); err != nil {
			return "", "", err
		}
		return "unix", c.Socket, nil
	}

	target, err := parseTCPTarget(c.Target)
	if err != nil {
		return "", "", err
	}
	if c.Port < 1 || c.Port > 65535 {
		return "", "", fmt.Errorf("port %d is outside 1..65535", c.Port)
	}
	return "tcp", net.JoinHostPort(target, strconv.Itoa(c.Port)), nil
}

// tcpSource returns the source to bind, or nil for socket mode. A unix-domain
// socket has no IP source, so a configured source is ignored there (as
// allow_private is): setting LocalAddr to a *net.TCPAddr would make net.Dial
// reject the mismatched address family.
func tcpSource(src *netguard.Source, network string) *netguard.Source {
	if network != "tcp" {
		return nil
	}
	return src
}

// validateUnixSocketPath rejects paths that could never name a socket the
// daemon can dial, so they surface as config_error before the kernel has to
// answer with an errno that would otherwise read as a reachability failure.
func validateUnixSocketPath(path string) error {
	switch {
	case path == "":
		return errors.New("empty socket path")
	case strings.HasPrefix(path, "@"):
		return fmt.Errorf("invalid socket path %q: abstract sockets are not supported", path)
	case !filepath.IsAbs(path):
		return fmt.Errorf("invalid socket path %q: it must be absolute", path)
	case strings.IndexFunc(path, unicode.IsSpace) >= 0:
		return fmt.Errorf("invalid socket path %q: it must not contain whitespace", path)
	case strings.ContainsRune(path, '\x00'):
		return fmt.Errorf("invalid socket path: it must not contain NUL")
	case len(path) > maxUnixSocketPath:
		return fmt.Errorf("invalid socket path: it is %d bytes, the maximum is %d", len(path), maxUnixSocketPath)
	}
	return nil
}

// parseTCPTarget validates the host part of the target enough to distinguish a
// configuration fault from a network fault before any connection is attempted.
// It returns the normalised host used for dialling.
func parseTCPTarget(raw string) (string, error) {
	target := strings.TrimSpace(raw)
	if target == "" {
		return "", errors.New("empty target host")
	}
	if strings.ContainsAny(target, " \t\r\n/\\") {
		return "", fmt.Errorf("invalid target host %q", raw)
	}

	// Accept a bracketed IPv6 literal and remove the brackets, because
	// JoinHostPort adds them back. Any other bracket use is malformed.
	unbracketed := target
	if strings.HasPrefix(target, "[") || strings.HasSuffix(target, "]") {
		if !strings.HasPrefix(target, "[") || !strings.HasSuffix(target, "]") {
			return "", fmt.Errorf("invalid target host %q", raw)
		}
		unbracketed = target[1 : len(target)-1]
		if unbracketed == "" {
			return "", fmt.Errorf("invalid target host %q", raw)
		}
	}
	if strings.ContainsAny(unbracketed, "[]") {
		return "", fmt.Errorf("invalid target host %q", raw)
	}

	// A colon is only valid in an IPv6 literal. A host:port mix-up such as
	// "example.com:80" is a configuration fault, not a reachability failure.
	if strings.Contains(unbracketed, ":") {
		addr, err := netip.ParseAddr(unbracketed)
		if err != nil || !addr.Is6() {
			return "", fmt.Errorf("invalid target host %q: colon is only valid in an IPv6 literal", raw)
		}
	}

	return unbracketed, nil
}

// classifyTCP maps a dial error to its §5.4.3 diagnostic. An address that
// cannot be parsed is a configuration fault and is tested before the general
// classifier, which would otherwise see its *net.OpError wrapper as a network
// fault. Unix-domain sockets have their own errno mapping, because permission
// failures on a socket path are configuration faults rather than
// reachability failures.
func classifyTCP(err error, network string) model.ResultClass {
	if network == "unix" {
		return classifyUnix(err)
	}
	// A target with no address in the source's family is a resolution fault,
	// exactly as it is for http and tls: the name resolved, but not to an
	// address this source can reach.
	if errors.Is(err, netguard.ErrNoMatchingFamily) {
		return model.ResultUnreachable
	}
	var addrErr *net.AddrError
	if errors.As(err, &addrErr) {
		return model.ResultConfigError
	}
	return classify(err)
}

// classifyUnix maps a unix-domain dial error to its §5.4.3 diagnostic. A
// missing socket file, a refused connection and a non-socket file are
// reachability faults: the monitor exists and the endpoint is not answering.
// A permission failure or an unusable path is a configuration fault: no amount
// of endpoint recovery will make the daemon allowed to dial it, and a symlink
// loop will never resolve.
// Timeout is tested first because it is also a *net.OpError.
func classifyUnix(err error) model.ResultClass {
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return model.ResultTimeout
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return model.ResultTimeout
	}
	for _, sentinel := range []error{
		syscall.EACCES,
		syscall.EPERM,
		syscall.EINVAL,
		syscall.ENOTDIR,
		syscall.ELOOP,
	} {
		if errors.Is(err, sentinel) {
			return model.ResultConfigError
		}
	}
	for _, sentinel := range []error{
		syscall.ENOENT,
		syscall.ECONNREFUSED,
		syscall.ECONNRESET,
		syscall.ENOTSOCK,
	} {
		if errors.Is(err, sentinel) {
			return model.ResultUnreachable
		}
	}
	// Anything else is a network-level fault, matching the TCP classifier: a
	// *net.OpError in a non-listed errno is not a configuration problem.
	return classify(err)
}
