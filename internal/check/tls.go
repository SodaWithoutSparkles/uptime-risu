package check

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

const (
	// tlsMetadataTotalLimit is the hard cap on the JSON-encoded metadata map
	// (§5.5): a TLS certificate is attacker-controlled input, so every field is
	// bounded and the whole map is bounded again.
	tlsMetadataTotalLimit = 8 << 10

	// tlsMetadataNameLimit bounds tls_dns_names to the first 32 SANs.
	tlsMetadataNameLimit = 32

	// tlsMetadataNamesByteLimit keeps the SAN array well inside the 8 KiB
	// metadata bound even when each name is at its 255-byte maximum.
	tlsMetadataNamesByteLimit = 4 << 10

	// Per-field bounds. A certificate's Subject and Issuer are arbitrary
	// ASN.1 strings, and a serial number can be arbitrarily long.
	tlsSubjectLimit = 255
	tlsIssuerLimit  = 255
	tlsSerialLimit  = 128
	tlsNameLimit    = 255

	// maxTLSServerNameLen bounds ServerName. A DNS name is at most 253 bytes in
	// presentation form, so a longer value can never name a certificate. The
	// configuration layer applies the same bound; the checker repeats it so a
	// direct caller cannot turn a configuration fault into a handshake failure.
	maxTLSServerNameLen = 253
)

// TLSCheck is the type-specific input of a TLS check (§5.2). It is a plain
// struct, deliberately independent of internal/config, so the engine can fill
// it from a resolved monitor without an import cycle.
//
// The check runs in-process: it opens a TCP connection, performs the TLS
// handshake, and requires the server's chain to verify against Roots (or the
// system roots when Roots is nil). It never uses an external binary and never
// disables verification.
type TLSCheck struct {
	// Target is the host to connect to: a DNS name, an IPv4 literal, or an
	// IPv6 literal (with an optional zone). Brackets around an IPv6 literal are
	// accepted and normalised away. An empty or unparsable target is a
	// config_error.
	Target string
	// Port is the destination port, 1..65535. Anything else is a config_error.
	Port int
	// ServerName is the SNI name and the name the certificate is verified
	// against. Empty means Target. It is sent verbatim: a scheme, path, port,
	// whitespace or a leading "-" is a config_error, and a value longer than
	// 253 bytes is a config_error.
	ServerName string
	// MinDays is the expiry threshold in days. A certificate with fewer than
	// MinDays left is an assertion failure. Zero accepts any certificate the
	// chain verification accepts; negative is a config_error.
	MinDays int
	// Timeout bounds the dial and the handshake. Zero means DefaultTimeout;
	// negative is a config_error.
	Timeout time.Duration
	// RichMetadata asks for certificate fields to be recorded in Metadata.
	// When false no fields are recorded and Metadata stays empty.
	RichMetadata bool
	// AllowPrivate permits the connection to reach a private address
	// (loopback, RFC1918, CGNAT, link-local, ULA or unspecified). It is the
	// resolved per-monitor allow_private and defaults to false; the guard is
	// applied when the connection is dialled.
	AllowPrivate bool
	// Source binds the outbound socket to this address. nil means the route
	// default. The private-address guard still applies to the destination.
	Source *netguard.Source
	// Roots overrides the trust store. It exists for tests that use a local
	// CA; nil means the system roots.
	Roots *x509.CertPool
	// Now overrides the clock used for the days-remaining calculation. It does
	// not affect chain verification, which always uses the real clock. Zero
	// means time.Now().
	Now time.Time
}

// TLS executes one TLS check and classifies the outcome per §5.4.3:
//
//   - a completed, verified handshake that meets MinDays -> ResultOK, OK=true
//   - certificate verification failure (expired, not  -> ResultAssertionFailed
//     yet valid, unknown authority, hostname
//     mismatch, unusable chain) or a non-verification
//     TLS handshake failure, or a certificate closer to
//     expiry than MinDays
//   - context deadline or dial/handshake timeout      -> ResultTimeout
//   - DNS failure, connection refused, reset, no      -> ResultUnreachable
//     route
//   - empty/unparsable target, bad port, invalid    -> ResultConfigError
//     server_name, negative MinDays, negative
//     timeout, unusable system roots
//   - any other unexpected fault                      -> ResultInternalError
//   - panic inside the checker                        -> ResultInternalError
//
// Verification is always on: InsecureSkipVerify is never set. A chain failure
// is an assertion failure because the operator asserted that the endpoint
// presents a valid certificate for the configured name; it is not a
// reachability fault, so it must not be folded into unreachable.
//
// The check performs no retries and holds no package-level mutable state, so it
// is safe for concurrent use. The deadline is enforced twice, by the caller's
// context and by the dialer, and the earlier of the two wins (§3.1).
func TLS(ctx context.Context, c TLSCheck) (out Outcome) {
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

	if c.MinDays < 0 {
		return configError("min days must not be negative")
	}

	host, err := parseTCPTarget(c.Target)
	if err != nil {
		return configError(err.Error())
	}
	// A leading "-" or "@" is a command-line fragment, not a host name. The
	// configuration layer rejects it for the same reason; a dial on it would
	// otherwise read as a reachability fault.
	if strings.HasPrefix(host, "-") || strings.HasPrefix(host, "@") {
		return configError(fmt.Sprintf("invalid target host %q", c.Target))
	}
	if c.Port < 1 || c.Port > 65535 {
		return configError(fmt.Sprintf("port %d is outside 1..65535", c.Port))
	}

	serverName := strings.TrimSpace(c.ServerName)
	if serverName == "" {
		if c.ServerName != "" {
			return configError("server_name must not be empty when it is set")
		}
		serverName = host
	} else if err := validateTLSServerName(serverName); err != nil {
		return configError(err.Error())
	}

	// A derived deadline guarantees a bound even when the caller's context has
	// none; when the caller's deadline is earlier, WithTimeout keeps it.
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dialer := netguard.Dialer(c.AllowPrivate, timeout, c.Source)

	start := time.Now()
	raw, err := dialer.DialContext(runCtx, "tcp", net.JoinHostPort(host, strconv.Itoa(c.Port)))
	if err != nil {
		return result(classifyTLSError(err), time.Since(start), tlsDiagnostic(err))
	}
	// The guarded dialer only opens the socket, so it does not own the
	// handshake. A handshake failure must close the connection here; the
	// success path defers its own close below.
	tlsConn := tls.Client(raw, &tls.Config{
		ServerName: serverName,
		RootCAs:    c.Roots,
	})
	if err := tlsConn.HandshakeContext(runCtx); err != nil {
		raw.Close()
		return result(classifyTLSError(err), time.Since(start), tlsDiagnostic(err))
	}
	elapsed := time.Since(start)

	// A completed handshake is the whole assertion; nothing is read or written
	// over the connection afterwards. The close is unconditional.
	defer tlsConn.Close()

	state := tlsConn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return result(model.ResultAssertionFailed, elapsed, "server presented no certificate")
	}
	leaf := state.PeerCertificates[0]

	now := c.Now
	if now.IsZero() {
		now = time.Now()
	}
	// Truncation toward zero is deliberate: a certificate with 4.9 days left
	// reports 4, so the reported value never rounds up into a false pass.
	daysRemaining := int(leaf.NotAfter.Sub(now).Hours() / 24)

	out = result(model.ResultOK, elapsed, "")
	if c.RichMetadata {
		out.Metadata = tlsMetadata(state, leaf, daysRemaining)
	}

	if daysRemaining < c.MinDays {
		failed := result(model.ResultAssertionFailed, elapsed,
			fmt.Sprintf("certificate expires in %d days (minimum %d)", daysRemaining, c.MinDays))
		failed.Metadata = out.Metadata
		return failed
	}

	return out
}

// validateTLSServerName rejects a name that can never be a certificate name.
// SNI is sent verbatim, so a scheme, path, port or whitespace in it would
// surface as a confusing handshake or verification failure instead of the
// configuration fault it is. The rules match the configuration layer.
func validateTLSServerName(name string) error {
	switch {
	case strings.IndexFunc(name, unicode.IsSpace) >= 0:
		return fmt.Errorf("invalid server_name %q: it must not contain whitespace", name)
	case strings.ContainsAny(name, "/:"):
		return fmt.Errorf("invalid server_name %q: it must be a hostname without a scheme, path or port", name)
	case strings.HasPrefix(name, "-"):
		return fmt.Errorf("invalid server_name %q: it must not start with \"-\"", name)
	case len(name) > maxTLSServerNameLen:
		return fmt.Errorf("invalid server_name: it is %d bytes, the maximum is %d", len(name), maxTLSServerNameLen)
	}
	return nil
}

// classifyTLSError maps a dial or handshake error to its §5.4.3 diagnostic.
//
// The order is load-bearing. System roots are tested before verification:
// x509.SystemRootsError carries an "x509:" message, so the verification text
// fallback would otherwise turn an unusable trust store into an assertion
// failure instead of the environment fault it is. Verification failures come
// next: they are *tls.CertificateVerificationError values wrapping an x509
// error, and they must not be mistaken for a network fault. Timeouts follow
// because a timeout is also a net.Error. TLS protocol failures are tested
// before the generic network classifier, because isUnreachable matches any
// *net.OpError and any message containing "tls:", which would misreport an
// alert or a non-TLS peer as a routing fault.
func classifyTLSError(err error) model.ResultClass {
	if errors.Is(err, netguard.ErrBlockedPrivate) {
		return model.ResultConfigError
	}
	// A bind failure is a configuration fault: the configured source address is
	// not usable on this host, and target recovery cannot change that. It is
	// tested before isUnreachable, whose *net.OpError match would hide it.
	if netguard.IsBindFailure(err) {
		return model.ResultConfigError
	}
	// No answer in the source's family is a resolution fault, like any other
	// failed lookup.
	if errors.Is(err, netguard.ErrNoMatchingFamily) {
		return model.ResultUnreachable
	}
	if isSystemRootsError(err) {
		return model.ResultConfigError
	}

	if isTLSVerificationError(err) {
		return model.ResultAssertionFailed
	}

	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return model.ResultTimeout
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return model.ResultTimeout
	}

	if isTLSProtocolFailure(err) {
		return model.ResultAssertionFailed
	}
	if isUnreachable(err) {
		return model.ResultUnreachable
	}
	return model.ResultInternalError
}

// isSystemRootsError reports an unusable system trust store. The typed check
// covers x509.SystemRootsError, including one wrapped in a
// *tls.CertificateVerificationError; the text fallback covers an error flattened
// to a string by an intermediate layer.
func isSystemRootsError(err error) bool {
	var rootsErr x509.SystemRootsError
	if errors.As(err, &rootsErr) {
		return true
	}
	return strings.Contains(err.Error(), "failed to load system roots")
}

// isTLSVerificationError reports whether err is a fault in the certificate
// itself. A system trust-store failure is not one, even when the handshake
// wraps it in a *tls.CertificateVerificationError: it is an environment fault.
// It is excluded here as well as in classifyTLSError, so the helper's answer
// never disagrees with the classification.
func isTLSVerificationError(err error) bool {
	if isSystemRootsError(err) {
		return false
	}

	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &verifyErr) {
		return true
	}
	var hostErr x509.HostnameError
	if errors.As(err, &hostErr) {
		return true
	}
	var authErr x509.UnknownAuthorityError
	if errors.As(err, &authErr) {
		return true
	}
	var invalidErr x509.CertificateInvalidError
	if errors.As(err, &invalidErr) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "x509:") ||
		strings.Contains(msg, "failed to verify certificate")
}

// tlsDiagnostic builds a bounded, human-readable reason for a failed check. A
// verification failure is named by category — expired, unknown authority,
// hostname mismatch, invalid — so an operator can act without decoding the
// whole x509 message. Everything is capped by result → bounded, so a hostile
// certificate cannot inflate the diagnostic.
func tlsDiagnostic(err error) string {
	// The trust store is tested before the verification categories and before
	// the CertificateVerificationError wrapper: its message contains "x509:",
	// and the fault is environmental rather than a bad certificate.
	if isSystemRootsError(err) {
		var rootsErr x509.SystemRootsError
		if errors.As(err, &rootsErr) {
			return "system certificate roots are unusable: " + rootsErr.Error()
		}
		return "system certificate roots are unusable: " + err.Error()
	}

	var invalidErr x509.CertificateInvalidError
	if errors.As(err, &invalidErr) {
		if invalidErr.Reason == x509.Expired {
			return "certificate verification failed: certificate has expired or is not yet valid"
		}
		return "certificate verification failed: invalid certificate: " + invalidErr.Error()
	}

	var hostErr x509.HostnameError
	if errors.As(err, &hostErr) {
		return fmt.Sprintf("certificate verification failed: hostname mismatch for %q", hostErr.Host)
	}

	var authErr x509.UnknownAuthorityError
	if errors.As(err, &authErr) {
		return "certificate verification failed: unknown certificate authority"
	}

	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &verifyErr) {
		if verifyErr.Err != nil {
			return "certificate verification failed: " + verifyErr.Err.Error()
		}
		return "certificate verification failed"
	}

	if isTLSProtocolFailure(err) {
		return "TLS handshake failed: " + err.Error()
	}
	return err.Error()
}

// isTLSProtocolFailure reports a handshake that failed for a reason other than
// the chain: the peer is not a TLS server, speaks an unsupported version, or
// aborted with an alert.
func isTLSProtocolFailure(err error) bool {
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return true
	}
	var alertErr tls.AlertError
	if errors.As(err, &alertErr) {
		return true
	}
	return strings.Contains(err.Error(), "tls:")
}

// tlsMetadata builds the rich metadata map. Every field is bounded before it is
// stored; the map as a whole is then fitted to the 8 KiB cap.
func tlsMetadata(state tls.ConnectionState, leaf *x509.Certificate, daysRemaining int) map[string]any {
	md := map[string]any{
		"tls_subject":        tlsField(leaf.Subject.String(), tlsSubjectLimit),
		"tls_issuer":         tlsField(leaf.Issuer.String(), tlsIssuerLimit),
		"tls_not_before":     leaf.NotBefore.UTC().Format(time.RFC3339),
		"tls_not_after":      leaf.NotAfter.UTC().Format(time.RFC3339),
		"tls_days_remaining": daysRemaining,
		"tls_serial":         tlsSerial(leaf),
		"tls_dns_names":      tlsDNSNames(leaf.DNSNames),
		"tls_version":        tlsVersionName(state.Version),
	}
	return fitTLSMetadata(md)
}

// tlsSerial renders the certificate serial number as lowercase hex. A
// certificate without a serial (only reachable with a hand-built certificate)
// yields "" rather than a panic.
func tlsSerial(leaf *x509.Certificate) string {
	if leaf.SerialNumber == nil {
		return ""
	}
	return tlsField(leaf.SerialNumber.Text(16), tlsSerialLimit)
}

// tlsDNSNames caps the SAN list at 32 names of at most 255 bytes each, then
// applies the aggregate byte budget. The budget is measured on the
// JSON-encoded name because escaping can make a stored name larger than its
// raw string.
func tlsDNSNames(names []string) []string {
	if len(names) > tlsMetadataNameLimit {
		names = names[:tlsMetadataNameLimit]
	}
	out := make([]string, 0, len(names))
	size := 0
	for _, name := range names {
		name = tlsField(name, tlsNameLimit)
		encoded, err := json.Marshal(name)
		if err != nil {
			continue
		}
		if size+len(encoded) > tlsMetadataNamesByteLimit {
			break
		}
		out = append(out, name)
		size += len(encoded)
	}
	return out
}

// fitTLSMetadata enforces the hard 8 KiB metadata cap. The per-field bounds
// should keep the map well below it; this guard is the backstop for an
// unexpectedly large combination. The expiry facts (days remaining, version)
// always survive, because they are the load-bearing fields of the check.
func fitTLSMetadata(md map[string]any) map[string]any {
	if tlsMetadataSize(md) < tlsMetadataTotalLimit {
		return md
	}
	for _, key := range []string{
		"tls_dns_names",
		"tls_serial",
		"tls_subject",
		"tls_issuer",
		"tls_not_before",
		"tls_not_after",
	} {
		delete(md, key)
		if tlsMetadataSize(md) < tlsMetadataTotalLimit {
			break
		}
	}
	return md
}

// tlsMetadataSize returns the JSON-encoded size of the metadata map.
func tlsMetadataSize(md map[string]any) int {
	encoded, err := json.Marshal(md)
	if err != nil {
		return 0
	}
	return len(encoded)
}

// tlsField truncates s to at most limit bytes without splitting a UTF-8 rune.
func tlsField(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// tlsVersionName renders the negotiated protocol version. The table is spelled
// out rather than delegated so the metadata value is stable across Go
// releases.
func tlsVersionName(version uint16) string {
	switch version {
	case tls.VersionTLS13:
		return "TLS 1.3"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS10:
		return "TLS 1.0"
	}
	return fmt.Sprintf("0x%04x", version)
}
