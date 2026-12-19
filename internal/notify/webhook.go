package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

// deliverWebhook posts one notification (§9.2, §9.3). The URL, header values
// and body are text/template resources rendered with the documented variables;
// an empty configured body means the canonical JSON payload. The response is
// read bounded and discarded, and a non-2xx status is a failed attempt named by
// its status alone — never by body content, which may be large or sensitive.
func (d *Dispatcher) deliverWebhook(ctx context.Context, req delivery) error {
	dest := req.destination

	// A hand-built configuration with an unparsable global source fails closed.
	// The fixed text names the destination only: the configured value is
	// internal network detail and is never echoed.
	if d.badSource {
		return fmt.Errorf("notify: webhook %s: invalid outbound source address", dest.ID)
	}

	rawURL, err := renderTemplate("url", dest.URL, req.data)
	if err != nil {
		return err
	}
	target, err := url.Parse(rawURL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") {
		return fmt.Errorf("notify: webhook %s: invalid URL after templating", dest.ID)
	}

	body := req.payload
	if dest.Body != "" {
		if body, err = renderTemplate("body", dest.Body, req.data); err != nil {
			return err
		}
	}

	// The attempt is bounded by the delivery's absolute send deadline, which
	// the dispatcher read at the charge: preparation uses the same allowance.
	timeout := dest.Timeout
	if timeout <= 0 {
		timeout = config.DefaultNotificationTimeout
	}
	ctx, cancel := providerContext(ctx, req.sendDeadline, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("notify: webhook %s: build request failed", dest.ID)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	for name, tmpl := range dest.Headers {
		value, err := renderTemplate("header "+name, tmpl, req.data)
		if err != nil {
			return err
		}
		httpReq.Header.Set(name, value)
	}
	// The configured token always wins: it is the documented credential and
	// must not be shadowed by a header template (§9.2).
	if dest.Token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+dest.Token)
	}

	// Tests may supply a base transport with custom TLS settings. The guard
	// always replaces its dial hooks and applies the same policy and deadline.
	var base *http.Transport
	if d.httpClient != nil {
		base, _ = d.httpClient.Transport.(*http.Transport)
	}
	transport := netguard.Transport(ctx, dest.AllowPrivate, d.source, base)
	// Every attempt builds its own transport, so the attempt must close what it
	// opened: an idle connection would otherwise survive until the transport's
	// idle timeout (90s), and a burst of notifications would hold one live
	// connection per attempt until then. The defer is registered as soon as the
	// transport is selected and before the client is used, so no return path
	// after that point can leak the connection.
	defer transport.CloseIdleConnections()

	// A redirect is a new authority, and net/http's defaults are unsafe for a
	// credentialed hook: it copies non-sensitive custom headers (X-Api-Key, …)
	// to the redirected host, sets Referer across HTTPS→HTTPS (leaking a secret
	// path or query), and resends the body on 307/308. Only the original
	// templated target is trusted, so a hop to another origin is refused before
	// it is sent. Same-origin hops are followed, still capped like the
	// transport's own default, with Referer dropped so the original path and
	// query do not reach the next handler. The private-address guard still
	// applies to every hop, because every hop dials through the guarded
	// transport.
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if !sameOrigin(target, req.URL) {
				return errCrossOriginRedirect
			}
			if len(via) >= maxWebhookRedirects {
				return errRedirectLimit
			}
			// A permitted hop is still a different handler, possibly another
			// tenant on the same origin. net/http sets Referer to the original
			// URL, whose path and query may carry a secret, so it is dropped here
			// on every hop, same-origin included.
			req.Header.Del("Referer")
			return nil
		},
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		// The refusal is reported as fixed text. http.Client wraps a
		// CheckRedirect error in a *url.Error that names the redirect target,
		// and that URL may carry a credential.
		switch {
		case errors.Is(err, errCrossOriginRedirect):
			return fmt.Errorf("notify: webhook %s: cross-origin redirect refused", dest.ID)
		case errors.Is(err, errRedirectLimit):
			return fmt.Errorf("notify: webhook %s: redirect limit exceeded", dest.ID)
		}
		return fmt.Errorf("notify: webhook %s: %s", dest.ID, webhookFailure(err))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxProviderOutput))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("notify: webhook %s returned HTTP %d", dest.ID, resp.StatusCode)
	}
	return nil
}

// maxWebhookRedirects is the cap net/http applies to a redirect chain by
// default; same-origin hops keep it.
const maxWebhookRedirects = 10

// errCrossOriginRedirect and errRedirectLimit are sentinels so the delivery
// error can be fixed text: http.Client wraps a CheckRedirect error in a
// *url.Error whose message names the redirect target, and that URL may carry a
// credential in its userinfo or query.
var (
	errCrossOriginRedirect = errors.New("notify: cross-origin redirect refused")
	errRedirectLimit       = errors.New("notify: webhook redirect limit exceeded")
)

// sameOrigin reports whether hop targets the same scheme, hostname and effective
// port as the original templated webhook URL. The comparison is over canonical
// parts, not the textual URL.Host: an omitted default port, an explicit
// ":80"/":443" and a zero-padded ":0443" are the same origin, and userinfo, path,
// query and fragment are not part of the authority.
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

// webhookFailure maps a transport error to fixed diagnostic text. No part of
// err.Error() is returned: a *url.Error names the request URL and dial address
// (either may carry a signed credential in its userinfo, query or hostname), a
// *net.DNSError names the host, and net/http quotes a malformed Location header
// verbatim. A netguard refusal keeps only its fixed sentinel text, because its
// concrete error names the address. The categories are the only difference an
// operator needs between a provider outage and a local network fault.
func webhookFailure(err error) string {
	// A netguard refusal is a local policy outcome, not a transport fault, and
	// its concrete error names the address. Report the sentinel's fixed text so
	// the refusal is distinguishable without echoing the address; this mirrors
	// the HTTP monitor classifier.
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
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "request timed out"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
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
