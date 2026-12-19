package check

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

const (
	// DefaultBodyLimit is the response-body read cap used when HTTPCheck's
	// BodyLimit is zero (§3.1: response-body limits are mandatory, so there is
	// always a bound).
	DefaultBodyLimit int64 = 64 << 10

	// DefaultTimeout is the execution timeout used when HTTPCheck's Timeout is
	// zero. It mirrors the configuration default (§5.4.2); the engine always
	// passes an explicit timeout, so this only keeps the package from ever
	// running unbounded.
	DefaultTimeout = 10 * time.Second

	// maxErrLen bounds the human-readable diagnostic (§5.4.3: bounded
	// diagnostics). A response body is never copied into an error; even so, the
	// message is capped so an unexpected fault cannot produce an unbounded
	// string.
	maxErrLen = 200
)

// Range is one inclusive interval of accepted HTTP status codes. A single
// status such as 200 is Range{200, 200}; a configured "lo-hi" range keeps both
// endpoints inclusive. The field order is (Lo, Hi).
type Range struct {
	Lo int
	Hi int
}

// HTTPCheck is the type-specific input of an HTTP/HTTPS check (§5.2). It is a
// plain struct, deliberately independent of internal/config, so the engine can
// fill it from a resolved monitor without an import cycle.
type HTTPCheck struct {
	// URL is the absolute target. It must have an http or https scheme and a
	// host; anything else is a config_error.
	URL string
	// Method is the request method; "" means GET.
	Method string
	// Headers are sent verbatim with the request. A Host header overrides
	// Request.Host (while URL selects the connection target) and persists
	// across same-origin redirects.
	Headers map[string]string
	// Body is the optional request body. "" sends no body.
	Body string
	// ExpectStatus is the accepted status list. Empty means "any 2xx" (§5.2);
	// a response outside that set is an assertion failure.
	ExpectStatus []Range
	// ExpectBody is a substring the response body must contain within the
	// bounded read. "" disables the body assertion.
	ExpectBody string
	// ExpectBodyRegex is the compiled pattern the response body must match
	// within the bounded read. nil disables it. When both ExpectBody and
	// ExpectBodyRegex are set, both must pass.
	ExpectBodyRegex *regexp.Regexp
	// FollowRedirects is the redirect policy. It is resolved from the
	// configuration, where it defaults to true. When false, a 3xx response is
	// the final response and ExpectStatus decides the outcome; the Location
	// target is never contacted.
	FollowRedirects bool
	// MaxRedirects is the redirect hop budget. A chain longer than this is an
	// assertion failure whose diagnostic names the redirect limit. Zero
	// refuses the first redirect even when FollowRedirects is true.
	MaxRedirects int
	// Timeout bounds the whole request (connect, redirects, headers and the
	// bounded body read). Zero means DefaultTimeout; negative is a
	// config_error.
	Timeout time.Duration
	// AllowPrivate permits the request to reach a private address (loopback,
	// RFC1918, CGNAT, link-local, ULA or unspecified). It is the resolved
	// per-monitor allow_private and defaults to false; the guard is applied
	// when the connection is dialled.
	AllowPrivate bool
	// Source binds the outbound socket to this address. nil means the route
	// default. The private-address guard still applies to the destination; the
	// source only decides where the connection leaves from.
	Source *netguard.Source
	// BodyLimit is the maximum number of response-body bytes read (one
	// additional byte is consumed only to detect that the body continues past
	// the limit, and is never kept). Zero means DefaultBodyLimit; negative is
	// a config_error.
	BodyLimit int64
	// JSONMetadata asks for the bounded response body to be parsed as one JSON
	// object and its top-level string, number and boolean values recorded in
	// Metadata (§5.5). It is set from `rich_metadata: json`. A parse failure
	// records a warning and no metadata; it never changes OK or Class.
	JSONMetadata bool
}

// Outcome is one check execution's result. OK is true only when every
// configured assertion passed; Class is the §5.4.3 diagnostic and is
// model.ResultOK exactly when OK is true. Latency is measured around the
// request, including the bounded body read. Err is a bounded, human-readable
// diagnostic ("" when OK) and never contains a response body or a configured
// secret: URL userinfo passwords, query strings and fragments are redacted
// before the diagnostic is stored (§11.5). Metadata holds the optional rich
// metadata of §5.5; it is a non-nil map, empty when the check extracted none.
type Outcome struct {
	OK       bool
	Class    model.ResultClass
	Latency  time.Duration
	Err      string
	Metadata map[string]any
	// Warning is "" or a stable warning identifier (§4.3) recorded when an
	// optional part of the check failed without changing OK or Class. For
	// example, ICMP sets "icmp.unknown_ping_dialect" when rich metadata could
	// not be parsed. A warning never makes a check unhealthy (§5.5).
	Warning string
}

// HTTP executes one HTTP/HTTPS check and classifies the outcome per §5.4.3:
//
//   - status or body assertion miss          -> ResultAssertionFailed
//   - DNS failure, connection refused,       -> ResultUnreachable
//     no route, TLS handshake/certificate failure
//   - context deadline or client timeout     -> ResultTimeout
//   - malformed configuration detectable at  -> ResultConfigError
//     run time (empty/invalid URL, unsupported
//     scheme, missing host, negative timeout
//     or body limit, invalid method)
//   - any other unexpected fault             -> ResultInternalError
//   - every assertion passed                 -> ResultOK, OK=true
//
// It performs no retries. Redirects follow the configured policy: when
// FollowRedirects is false a 3xx response is final, and otherwise at most
// MaxRedirects hops are followed. A hop never carries the Referer header, and a
// request with configured Headers or a non-empty Body is refused a hop to a
// different origin (scheme, lowercased hostname and effective port), because the
// credential is intended for the configured origin only. No cookies, no jar, no
// global state — it is safe for concurrent use.
//
// Body handling. The response body is read only when ExpectBody,
// ExpectBodyRegex or JSONMetadata is set, and then through io.LimitReader one
// byte past BodyLimit: the extra byte is never kept, it only distinguishes a
// body that ends at the cap from a longer body whose tail was discarded. The
// assertions are evaluated against the bounded prefix: if the limit is reached
// and an assertion is not satisfied by that prefix, the check fails with
// ResultAssertionFailed. Absence within the bounded prefix is what the operator
// asserted; a body longer than the limit is never silently treated as a pass.
// When both body assertions are configured, both must pass. JSONMetadata parses
// the same bounded read once; a truncated body is refused with
// WarningJSONMetadataInvalid, because a valid-looking prefix that ends exactly
// at the cap may be only the head of a longer document.
//
// Metadata is extracted independently of the verdict: a failing status or body
// assertion still records the body's values when they parse, because the
// metadata describes the response rather than the monitor's health (§5.5).
func HTTP(ctx context.Context, c HTTPCheck) (out Outcome) {
	// §3.2: a monitor fault must not crash the daemon. A panic inside the
	// checker surfaces as the §5.4.3 internal_error class instead.
	defer func() {
		if r := recover(); r != nil {
			out = result(model.ResultInternalError, 0,
				redactText(fmt.Sprintf("panic: %v", r), c.URL))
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

	limit := c.BodyLimit
	switch {
	case limit < 0:
		return configError("body limit must not be negative")
	case limit == 0:
		limit = DefaultBodyLimit
	}

	u, err := parseTarget(c.URL)
	if err != nil {
		return configError(redactText(err.Error(), c.URL))
	}

	method := c.Method
	if method == "" {
		method = http.MethodGet
	}

	// The deadline is enforced by the caller's context and, below, by the
	// client timeout. Deriving a context here guarantees a bound even when the
	// caller's context has none (§3.1).
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var body io.Reader
	if c.Body != "" {
		body = strings.NewReader(c.Body)
	}
	req, err := http.NewRequestWithContext(runCtx, method, u.String(), body)
	if err != nil {
		return configError(redactText(fmt.Sprintf("invalid request: %v", err), c.URL))
	}
	if c.Body != "" {
		req.ContentLength = int64(len(c.Body))
	}
	headerNames := make([]string, 0, len(c.Headers))
	for k := range c.Headers {
		headerNames = append(headerNames, k)
	}
	sort.Strings(headerNames) // deterministic diagnostic order
	var host string
	hostSeen := false
	for _, k := range headerNames {
		v := c.Headers[k]
		if textproto.CanonicalMIMEHeaderKey(k) == "Host" {
			if hostSeen {
				return configError("duplicate Host header")
			}
			hostSeen = true
			if v != "" && !netguard.ValidHostHeader(v) {
				return configError("invalid Host header")
			}
			host = v
			continue
		}
		req.Header.Set(k, v)
	}
	// net/http takes the virtual host from Request.Host. The URL still
	// selects the connection target.
	if host != "" {
		req.Host = host
	}

	// Redirects reuse this transport, so every hop is subject to the same
	// private-target policy as the first request. The policy below decides
	// whether a redirect is followed at all and how many hops are allowed.
	//
	// A hop is a new authority, and net/http's defaults are unsafe for a
	// credentialed monitor: it carries the original path and query to the next
	// host in Referer, and resends the body on 307/308. Referer is dropped on
	// every hop (same-origin included), and a hop to another origin is refused
	// before it is sent when the request carries configured headers or a body.
	// The private-address guard still applies to every hop, because every hop
	// dials through the guarded transport.
	client := &http.Client{
		Timeout:   timeout,
		Transport: netguard.Transport(runCtx, c.AllowPrivate, c.Source, nil),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// The header is set by net/http before this callback, from the
			// previous request's URL; delete it unconditionally so no hop ever
			// reveals the original path or query.
			req.Header.Del("Referer")
			if !c.FollowRedirects {
				// The 3xx response is final; ExpectStatus decides.
				return http.ErrUseLastResponse
			}
			// via holds the requests already made; on the k-th redirect it has
			// length k. Allowing MaxRedirects hops therefore refuses the next
			// one when its index would exceed the budget.
			if len(via) > c.MaxRedirects {
				return errRedirectLimit
			}
			// A configured header or a body is a credential the monitor chose
			// to send to the configured origin only, so it must not follow a
			// hop to a different authority.
			if (len(c.Headers) > 0 || c.Body != "") && !sameOrigin(u, req.URL) {
				return errCrossOriginRedirect
			}
			if host != "" {
				req.Host = host
			}
			return nil
		},
	}
	defer client.CloseIdleConnections()

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errRedirectLimit) {
			return result(model.ResultAssertionFailed, time.Since(start),
				fmt.Sprintf("redirect limit of %d exceeded", c.MaxRedirects))
		}
		// The refusal is reported as fixed text. http.Client wraps a
		// CheckRedirect error in a *url.Error that names the redirect target,
		// and that URL may carry a credential.
		if errors.Is(err, errCrossOriginRedirect) {
			return result(model.ResultAssertionFailed, time.Since(start),
				"cross-origin redirect refused")
		}
		// Everything else is reported as a fixed category. net/http quotes a
		// malformed Location header verbatim, and a *url.Error names the request
		// URL and dial address; either may carry a signed credential.
		return result(classify(err), time.Since(start), httpFailure(err))
	}
	defer resp.Body.Close()

	// The status assertion decides health, but the body is read either way: the
	// body assertions need it, and §5.5 metadata are recorded independently of
	// the verdict, so an unhealthy response that still carries a parseable body
	// keeps its values.
	statusOK := statusAccepted(resp.StatusCode, c.ExpectStatus)
	var statusErr string
	if !statusOK {
		statusErr = statusMessage(resp.StatusCode, c.ExpectStatus)
	}

	var respBody []byte
	truncated := false
	assertBody := c.ExpectBody != "" || c.ExpectBodyRegex != nil
	if assertBody || c.JSONMetadata {
		respBody, truncated, err = readBoundedBody(resp.Body, limit)
		if err != nil {
			readErr := err
			if !isTimeoutOrCanceled(readErr) {
				if ctxErr := runCtx.Err(); ctxErr != nil {
					readErr = ctxErr
				}
			}
			if statusOK && (assertBody || (c.JSONMetadata && isTimeoutOrCanceled(readErr))) {
				return result(classify(readErr), time.Since(start), httpFailure(readErr))
			}
			if !statusOK && isTimeoutOrCanceled(readErr) {
				return result(model.ResultAssertionFailed, time.Since(start), statusErr)
			}
			// A short read or other non-timeout I/O error does not override a
			// decided status verdict (or a failing status); it only invalidates
			// metadata extraction. Timeouts and cancellations (including custom
			// WithCancelCause/WithDeadlineCause errors via runCtx.Err()) return
			// above without a metadata warning.
			truncated = true
		}
	}

	// Extracted once, then attached to whichever verdict this response gets.
	metadata, warning := jsonBodyMetadata(c.JSONMetadata, respBody, truncated)
	withMetadata := func(o Outcome) Outcome {
		o.Metadata, o.Warning = metadata, warning
		return o
	}

	if !statusOK {
		return withMetadata(result(model.ResultAssertionFailed, time.Since(start), statusErr))
	}

	if c.ExpectBody != "" && !bytes.Contains(respBody, []byte(c.ExpectBody)) {
		return withMetadata(result(model.ResultAssertionFailed, time.Since(start),
			fmt.Sprintf("response body does not contain the expected substring (read %d bytes of at most %d)", len(respBody), limit)))
	}
	if c.ExpectBodyRegex != nil && !c.ExpectBodyRegex.Match(respBody) {
		// The pattern is never echoed: it can itself carry a credential.
		return withMetadata(result(model.ResultAssertionFailed, time.Since(start),
			fmt.Sprintf("response body does not match the expected regular expression (read %d bytes of at most %d)", len(respBody), limit)))
	}

	return withMetadata(result(model.ResultOK, time.Since(start), ""))
}

// readBoundedBody reads at most limit bytes from r and reports whether more
// remained. One extra byte is consumed: without it, a body that ends exactly at
// the limit and one that continues past it are indistinguishable, so a
// complete-looking prefix could be accepted while the rest was discarded. The
// extra byte is never returned.
func readBoundedBody(r io.Reader, limit int64) (data []byte, truncated bool, err error) {
	read := limit
	if read < math.MaxInt64 {
		read++
	}
	data, err = io.ReadAll(io.LimitReader(r, read))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return data[:limit], true, nil
	}
	return data, false, nil
}

// jsonBodyMetadata extracts §5.5 metadata from the bounded body, independently
// of the assertion verdict. A truncated read — or a short-read I/O error that
// the caller mapped to truncated because status already decided the verdict —
// never yields keys: the retained prefix can be a complete object only by
// accident, and accepting it would record values selected by the body cap or a
// broken stream rather than by the document. It is reported like malformed
// JSON, which is also a warning and does not change health. Timeouts and
// cancellations while reading the body are returned by HTTP before this
// function runs.
func jsonBodyMetadata(enabled bool, body []byte, truncated bool) (map[string]any, string) {
	if !enabled {
		return map[string]any{}, ""
	}
	if truncated {
		return map[string]any{}, WarningJSONMetadataInvalid
	}
	return jsonMetadata(body)
}

// redactURL returns the diagnostic-safe form of a URL: scheme, host (including
// any port) and path are kept; the userinfo password is replaced with "***",
// and the query and fragment are dropped. An unparsable input is reduced with
// the same string-level rules so redaction itself can never fail.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return redactUnparsable(raw)
	}
	if u.Opaque != "" {
		// An opaque URL (for example mailto:) has no host/path split. Keep
		// only the scheme: nothing opaque can be shown to be secret-free.
		return u.Scheme + ":"
	}

	var b strings.Builder
	if u.Scheme != "" {
		b.WriteString(u.Scheme)
		b.WriteString("://")
	}
	if u.User != nil {
		b.WriteString(u.User.Username())
		if _, hasPassword := u.User.Password(); hasPassword {
			b.WriteString(":***")
		}
		b.WriteString("@")
	}
	b.WriteString(u.Host)
	b.WriteString(u.EscapedPath())
	return b.String()
}

// redactUnparsable is the string-level fallback for a URL that url.Parse
// rejects. It drops the query and fragment, and masks a password in userinfo.
func redactUnparsable(raw string) string {
	s := raw
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}

	prefix := ""
	rest := s
	if scheme, after, ok := strings.Cut(s, "://"); ok {
		prefix = scheme + "://"
		rest = after
	}

	authority, path, hasPath := strings.Cut(rest, "/")
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		user := authority[:at]
		if colon := strings.IndexByte(user, ':'); colon >= 0 {
			user = user[:colon] + ":***"
		}
		authority = user + "@" + authority[at+1:]
	}

	out := prefix + authority
	if hasPath {
		out += "/" + path
	}
	return out
}

// redactText removes the configured target's secrets from a diagnostic. It
// replaces the raw URL with its redacted form first, then scrubs any userinfo,
// password, query or fragment substring that appears on its own. Redaction is
// always applied before the diagnostic is capped by result.
func redactText(text, raw string) string {
	if text == "" || raw == "" {
		return text
	}

	text = strings.ReplaceAll(text, raw, redactURL(raw))

	userinfo, query, fragment := rawURLParts(raw)
	if userinfo != "" {
		text = strings.ReplaceAll(text, userinfo, redactUserinfo(userinfo))
		if colon := strings.IndexByte(userinfo, ':'); colon >= 0 {
			if password := userinfo[colon+1:]; password != "" {
				text = strings.ReplaceAll(text, password, "***")
			}
		}
	}
	if query != "" {
		text = strings.ReplaceAll(text, query, "redacted")
	}
	if fragment != "" {
		text = strings.ReplaceAll(text, fragment, "redacted")
	}

	// A decoded password may appear in an error message even when the encoded
	// form does not. Scrub it too, without relying on URL parsing.
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		if password, ok := u.User.Password(); ok && password != "" {
			text = strings.ReplaceAll(text, password, "***")
		}
	}
	return text
}

// rawURLParts extracts the raw userinfo, query and fragment text from a URL
// without failing on malformed input.
func rawURLParts(raw string) (userinfo, query, fragment string) {
	s := raw
	if i := strings.IndexByte(s, '#'); i >= 0 {
		fragment = s[i+1:]
		s = s[:i]
	}
	if i := strings.IndexByte(s, '?'); i >= 0 {
		query = s[i+1:]
		s = s[:i]
	}
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	if at := strings.LastIndexByte(s, '@'); at >= 0 {
		userinfo = s[:at]
	}
	return userinfo, query, fragment
}

// redactUserinfo masks the password in a raw userinfo string, keeping the
// username so diagnostics remain recognisable.
func redactUserinfo(userinfo string) string {
	if i := strings.IndexByte(userinfo, ':'); i >= 0 {
		return userinfo[:i] + ":***"
	}
	return userinfo
}

// isTimeoutOrCanceled reports whether err represents a timeout or context
// cancellation.
func isTimeoutOrCanceled(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// parseTarget validates the URL enough to distinguish a configuration fault
// from a network fault before any connection is attempted.
func parseTarget(raw string) (*url.URL, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("empty URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %v", err)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("unsupported URL scheme %q: want http or https", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("URL has no host")
	}
	return u, nil
}

// errRedirectLimit is returned by CheckRedirect when a chain exceeds
// MaxRedirects. net/http wraps it in *url.Error; the checker classifies it as an
// assertion failure because the policy is part of the monitor's declared
// expectations, not a transport fault.
var errRedirectLimit = errors.New("redirect limit exceeded")

// errCrossOriginRedirect is returned by CheckRedirect when a credential-bearing
// request (configured headers or a body) would cross to another origin. It is a
// sentinel so the diagnostic can be fixed text: net/http wraps a CheckRedirect
// error in a *url.Error whose message names the redirect target, and that URL
// may carry a credential.
var errCrossOriginRedirect = errors.New("cross-origin redirect refused")

// sameOrigin reports whether hop targets the same scheme, hostname and effective
// port as the monitor's configured URL. The comparison is over canonical parts,
// not the textual URL.Host: an omitted default port, an explicit ":80"/":443" and
// a zero-padded ":0443" are the same origin, and userinfo, path, query and
// fragment are not part of the authority.
//
// Hostnames are compared as lowercased ASCII only. A non-ASCII spelling is
// refused even when it repeats the original: net/http hands the hostname to the
// transport, which may resolve it through IDNA to a different ASCII name, so a
// byte comparison cannot establish that the two spellings reach the same
// authority. Refusing is the conservative choice and avoids an IDNA dependency.
// An IPv6 zone is refused on either side for the same reason: it names an
// interface, the OS matches it case-sensitively, and two zone spellings at one
// link-local address can be different hosts.
func sameOrigin(orig, hop *url.URL) bool {
	oScheme, oHost, oPort, ok := canonicalOrigin(orig)
	if !ok {
		return false
	}
	hScheme, hHost, hPort, ok := canonicalOrigin(hop)
	if !ok {
		return false
	}
	return oScheme == hScheme && oHost == hHost && oPort == hPort
}

// canonicalOrigin decomposes u into a comparable scheme, hostname and effective
// port. It reports false for a scheme other than http/https, an empty hostname, a
// scoped (zoned) IPv6 authority, a hostname containing any non-ASCII byte, or a
// port that is present but not a usable number. The port defaults to 80/443 by
// scheme and is compared as a number, so ":0443" and an omitted HTTPS port are the
// same origin. Port 0 is not a default: it is compared like any other number, so
// it matches only itself.
func canonicalOrigin(u *url.URL) (scheme, host string, port int, ok bool) {
	scheme = strings.ToLower(u.Scheme)
	switch scheme {
	case "http":
		port = 80
	case "https":
		port = 443
	default:
		return "", "", 0, false
	}
	host = u.Hostname()
	if host == "" {
		return "", "", 0, false
	}
	// An IPv6 zone is an interface name, and the OS resolves it
	// case-sensitively: fe80::1%ETH0 and fe80::1%eth0 can reach different hosts
	// at the same link-local address, and lowercasing would erase the
	// difference. The zone is percent-encoded as %25 in the URL grammar but
	// decoded into both Host and Hostname, so both are checked; any scoped
	// authority refuses.
	if strings.ContainsRune(u.Host, '%') || strings.ContainsRune(host, '%') {
		return "", "", 0, false
	}
	// Check before lowercasing: ToLower maps some non-ASCII runes (e.g. U+212A
	// KELVIN SIGN) onto ASCII, which would let a non-ASCII spelling through.
	for i := 0; i < len(host); i++ {
		if host[i] >= utf8.RuneSelf {
			return "", "", 0, false
		}
	}
	host = strings.ToLower(host)

	literal := u.Port()
	if literal == "" {
		// URL.Port returns "" both for an absent port and for a malformed one,
		// so presence has to be read from the authority text.
		if hasPort(u.Host) {
			return "", "", 0, false
		}
		return scheme, host, port, true
	}
	p, err := strconv.Atoi(literal)
	if err != nil || p < 0 || p > 65535 {
		return "", "", 0, false
	}
	return scheme, host, p, true
}

// hasPort reports whether authority carries a port delimiter. It is only called
// after URL.Hostname returned a non-empty host, so a ':' is either a real port
// separator or part of an unbracketed IPv6 address — the latter only occurs in a
// hand-built URL, where refusing is the conservative answer.
func hasPort(authority string) bool {
	if i := strings.LastIndexByte(authority, ']'); i >= 0 {
		return i+1 < len(authority) && authority[i+1] == ':'
	}
	return strings.LastIndexByte(authority, ':') >= 0
}

// statusAccepted reports whether code satisfies the assertion. An empty range
// list accepts any 2xx (§5.2); otherwise some range must contain the code, and
// both endpoints are inclusive.
func statusAccepted(code int, expect []Range) bool {
	if len(expect) == 0 {
		return code >= 200 && code < 300
	}
	for _, r := range expect {
		if code >= r.Lo && code <= r.Hi {
			return true
		}
	}
	return false
}

func statusMessage(code int, expect []Range) string {
	if len(expect) == 0 {
		return fmt.Sprintf("unexpected status %d %s: want any 2xx", code, http.StatusText(code))
	}
	return fmt.Sprintf("unexpected status %d %s: want one of [%s]", code, http.StatusText(code), formatStatusRanges(expect))
}

// formatStatusRanges renders ranges the way the configuration spells them: a
// single code stays an integer, a range is "lo-hi".
func formatStatusRanges(ranges []Range) string {
	var b strings.Builder
	for i, r := range ranges {
		if i > 0 {
			b.WriteString(", ")
		}
		if r.Lo == r.Hi {
			fmt.Fprintf(&b, "%d", r.Lo)
		} else {
			fmt.Fprintf(&b, "%d-%d", r.Lo, r.Hi)
		}
	}
	return b.String()
}

// classify maps a transport or read error to its §5.4.3 diagnostic. Timeout is
// tested first because a timeout is also a net.Error (and often a *net.OpError).
// A blocked private target is a configuration fault and is tested before the
// network faults: its *net.OpError wrapper would otherwise read as unreachable.
func classify(err error) model.ResultClass {
	if errors.Is(err, netguard.ErrBlockedPrivate) {
		return model.ResultConfigError
	}
	// A bind failure means the configured source address is not usable on this
	// host. No amount of target recovery changes that, so it is a configuration
	// fault rather than an unreachable target. It is tested before the network
	// faults because its *net.OpError wrapper reads as unreachable.
	if netguard.IsBindFailure(err) {
		return model.ResultConfigError
	}
	// No answer in the source's family is a resolution fault: the target could
	// not be resolved to an address that can be reached from the configured
	// source.
	if errors.Is(err, netguard.ErrNoMatchingFamily) {
		return model.ResultUnreachable
	}
	// A redirect-limit breach is part of the declared expectations, not a
	// transport fault: the target answered with more hops than the monitor
	// allows.
	if errors.Is(err, errRedirectLimit) {
		return model.ResultAssertionFailed
	}
	// A refused credentialed cross-origin hop is also a policy outcome, not a
	// transport fault.
	if errors.Is(err, errCrossOriginRedirect) {
		return model.ResultAssertionFailed
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return model.ResultTimeout
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return model.ResultTimeout
	}
	if isUnreachable(err) {
		return model.ResultUnreachable
	}
	return model.ResultInternalError
}

// isUnreachable recognises the network-level faults §5.4.3 groups as
// unreachable: DNS failure, connection refused, no route and TLS handshake or
// certificate failure.
func isUnreachable(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	for _, sentinel := range []error{
		syscall.ECONNREFUSED,
		syscall.ECONNRESET,
		syscall.ENETUNREACH,
		syscall.EHOSTUNREACH,
		io.EOF,
		io.ErrUnexpectedEOF,
	} {
		if errors.Is(err, sentinel) {
			return true
		}
	}
	// crypto/tls and crypto/x509 errors surface as several concrete types, and
	// net/http wraps them in a *url.Error. Their messages are stable and always
	// carry the package prefix; this catches the handshake and verification
	// failures the typed checks above do not enumerate.
	msg := err.Error()
	return strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:")
}

// httpFailure maps a transport or redirect error to fixed diagnostic text. No
// part of err.Error() is returned: net/http quotes a malformed Location header
// verbatim, and a *url.Error names the request URL and the dial address, either
// of which may carry a signed credential. classify still inspects the original
// error; this helper decides only what is stored in Outcome.Err.
func httpFailure(err error) string {
	// A netguard refusal or bind fault keeps its own fixed text. It is tested
	// before the network categories because its *net.OpError wrapper would
	// otherwise read as a generic fault, and before *net.DNSError because the
	// Go resolver reports a bind failure in the DNS error's text.
	switch {
	case errors.Is(err, netguard.ErrBlockedPrivate):
		return netguard.ErrBlockedPrivate.Error()
	case errors.Is(err, netguard.ErrInvalidSourceAddress):
		return netguard.ErrInvalidSourceAddress.Error()
	case errors.Is(err, netguard.ErrInvalidSourceZone):
		return netguard.ErrInvalidSourceZone.Error()
	case errors.Is(err, netguard.ErrMissingHost):
		return netguard.ErrMissingHost.Error()
	case errors.Is(err, netguard.ErrNoMatchingFamily):
		return netguard.ErrNoMatchingFamily.Error()
	case netguard.IsBindFailure(err):
		// The failing bind names the configured source address, so it cannot be
		// echoed; the unusable-source text is the closest fixed diagnostic.
		return netguard.ErrInvalidSourceAddress.Error()
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "request timed out"
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return "request timed out"
	}
	if errors.Is(err, context.Canceled) {
		return "request canceled"
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "name resolution failed"
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection reset"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "network unreachable"
	}
	// crypto/tls and crypto/x509 errors surface as several concrete types. Only
	// the message is inspected, never returned.
	msg := err.Error()
	if strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:") {
		return "TLS failure"
	}
	return "request failed"
}

func configError(msg string) Outcome {
	return result(model.ResultConfigError, 0, msg)
}

// result builds an Outcome from a class, latency and raw diagnostic. Metadata is
// a non-nil empty map so a marshaler serialises {} rather than null.
func result(class model.ResultClass, latency time.Duration, errMsg string) Outcome {
	return Outcome{
		OK:       class == model.ResultOK,
		Class:    class,
		Latency:  latency,
		Err:      bounded(errMsg),
		Metadata: map[string]any{},
	}
}

// bounded caps a diagnostic at maxErrLen bytes without splitting a UTF-8 rune.
func bounded(s string) string {
	if len(s) <= maxErrLen {
		return s
	}
	cut := maxErrLen - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}
