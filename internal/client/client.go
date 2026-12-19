// Package client is the shared daemon HTTP client `risu` and `risuc` use
// (§19.4, §19.5, cli.md "Connecting to a daemon").
//
// It resolves the daemon endpoint in cli.md's order — explicit flags, then
// $RISU_URL/$RISU_TOKEN, then ~/.config/risu/client.toml — and issues bounded
// requests with a timeout. Everything here is deliberately small: no retries,
// no connection pooling configuration, no dependency beyond the standard
// library, because the CLI is a thin consumer of the same API the panel uses
// (§10, D18).
package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// DefaultTimeout bounds one request. A CLI query is interactive: an answer that
// takes longer than this is a daemon that is not answering.
const DefaultTimeout = 10 * time.Second

// maxBody bounds how much of a response is read into memory. The snapshot and
// history documents are bounded by construction (§8.4, §13); this cap is the
// client's own guarantee, so a malicious or broken daemon cannot exhaust the
// CLI's memory (cli.md's bounded-body requirement).
const maxBody = 4 << 20 // 4 MiB

// maxRequest bounds a JSON request body. The operational documents the CLI
// sends — an acknowledgement, a silence — are tiny; the cap keeps a bug from
// turning a CLI call into an unbounded upload.
const maxRequest = 64 << 10 // 64 KiB

// Config is a resolved daemon endpoint: cli.md's URL plus the read-only token.
type Config struct {
	URL   string
	Token string
}

// Env is the outside world Resolve reads. It is a struct rather than direct
// os calls so the CLI can supply its own test harness environment and so the
// resolution order is testable without touching the real filesystem.
type Env struct {
	// LookupEnv reads $RISU_URL and $RISU_TOKEN. nil means "no environment".
	LookupEnv func(string) (string, bool)
	// HomeDir is where .config/risu/client.toml is looked up. Empty skips the
	// file tier.
	HomeDir string
	// ReadFile reads the client.toml file. nil skips the file tier.
	ReadFile func(string) ([]byte, error)
}

// RealEnv returns the environment of a real invocation.
func RealEnv() Env {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	return Env{
		LookupEnv: os.LookupEnv,
		HomeDir:   home,
		ReadFile:  os.ReadFile,
	}
}

// errURLUnresolved is what Resolve returns when no tier supplied a URL. The CLI
// maps it to cli.md's exit 3 ("network error"): the command cannot reach a
// daemon it cannot even name.
var errURLUnresolved = errors.New(
	"daemon URL is unresolved: pass --url, set $RISU_URL, or write url to ~/.config/risu/client.toml")

// UnresolvedURL reports whether err is the missing-URL error, so a caller can
// phrase it without re-deriving the condition from a string.
func UnresolvedURL(err error) bool { return errors.Is(err, errURLUnresolved) }

// clientFile is the third tier of cli.md's resolution order.
const clientFile = "client.toml"

// Resolve selects the daemon endpoint in cli.md's order:
//
//  1. explicit --url / --token (the flags Config carries)
//  2. $RISU_URL / $RISU_TOKEN
//  3. ~/.config/risu/client.toml (url, token)
//
// An inherited token can only be used on its configured daemon origin. An
// explicit --token applies to the selected URL. With no matching token, the
// client makes an anonymous request and the daemon decides whether to allow it.
func Resolve(flags Config, e Env) (Config, *Client, error) {
	envURL := envValue(e, "RISU_URL")
	envToken := envValue(e, "RISU_TOKEN")
	cfg := Config{URL: flags.URL, Token: flags.Token}
	if cfg.URL == "" {
		cfg.URL = envURL
	}
	if cfg.Token == "" && envToken != "" && sameConfiguredOrigin(cfg.URL, envURL) {
		cfg.Token = envToken
	}

	if cfg.URL == "" || cfg.Token == "" {
		file := readClientFile(e)
		if cfg.URL == "" {
			cfg.URL = file.URL
		}
		if cfg.Token == "" {
			fileOriginMatches := sameConfiguredOrigin(cfg.URL, file.URL)
			switch {
			case envToken != "" && envURL == "" && (file.URL == "" || fileOriginMatches):
				// RISU_TOKEN alone can supply credentials for the configured
				// default, or for --url when there is no default URL.
				cfg.Token = envToken
			case fileOriginMatches:
				cfg.Token = file.Token
			}
		}
	}

	if cfg.URL == "" {
		return Config{}, nil, errURLUnresolved
	}
	return cfg, New(cfg), nil
}

// sameConfiguredOrigin compares two daemon URLs using the redirect policy's
// origin rules. Empty or invalid URLs cannot bind an inherited token.
func sameConfiguredOrigin(selected, configured string) bool {
	a, errA := url.Parse(selected)
	b, errB := url.Parse(configured)
	return errA == nil && errB == nil && sameOrigin(a, b)
}

// Client issues bounded GET requests against one daemon. Construct it with New;
// the zero value is not usable.
type Client struct {
	baseURL string
	token   string
	// origin is the configured daemon's scheme, host and port. It is the only
	// authority a bearer token may be sent to.
	origin *url.URL
	http   *http.Client
}

// New builds a Client for an already-resolved Config. The URL is stored without
// a trailing slash so path joining is unambiguous.
func New(cfg Config) *Client {
	baseURL := strings.TrimRight(cfg.URL, "/")
	c := &Client{
		baseURL: baseURL,
		token:   cfg.Token,
		http:    &http.Client{Timeout: DefaultTimeout},
	}
	if origin, err := url.Parse(baseURL); err == nil {
		c.origin = origin
	}
	if cfg.Token != "" {
		// A bearer token is bound to the daemon origin it was configured for.
		// net/http follows redirects by default, and its header-copy rules
		// still carry Authorization to a subdomain or across an HTTPS→HTTP
		// downgrade. Refuse any other origin before the hop is sent.
		c.http.CheckRedirect = c.checkRedirect
	}
	return c
}

// maxRedirects is net/http's default redirect cap. Installing CheckRedirect
// replaces the default policy, so the callback enforces the same ten hops.
const maxRedirects = 10

// errCrossOriginRedirect and errRedirectLimit are sentinels so the transport
// error can be reported as fixed text: http.Client wraps a CheckRedirect error
// in a *url.Error that names the redirect target, and that URL is daemon
// controlled (it may carry a secret in its query).
var (
	errCrossOriginRedirect = errors.New("daemon redirect to another origin refused")
	errRedirectLimit       = errors.New("daemon redirect limit exceeded")
)

// checkRedirect keeps a token-bearing request on the configured daemon origin
// and bounds the chain like net/http's default. It runs after a redirect
// response is received and before the next request is sent.
func (c *Client) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errRedirectLimit
	}
	if c.origin == nil || !sameOrigin(c.origin, req.URL) {
		return errCrossOriginRedirect
	}
	return nil
}

// sameOrigin reports whether a and b name the same origin: the same scheme,
// lowercased hostname and effective port. It compares canonical parts rather
// than the textual URL.Host, so an omitted default port, an explicit ":443" and
// a zero-padded ":0443" are the same authority.
func sameOrigin(a, b *url.URL) bool {
	aScheme, aHost, aPort, ok := canonicalOrigin(a)
	if !ok {
		return false
	}
	bScheme, bHost, bPort, ok := canonicalOrigin(b)
	if !ok {
		return false
	}
	return aScheme == bScheme && aHost == bHost && aPort == bPort
}

// canonicalOrigin decomposes u into a comparable scheme, hostname and effective
// port. It reports false for a scheme other than http/https, an empty hostname,
// a scoped IPv6 authority, a non-ASCII hostname, or a port it cannot parse, so
// the caller refuses rather than guesses. The port defaults to 80/443 by scheme
// and is compared as a number. url.URL.Hostname unbrackets an IPv6 literal, so
// "[::1]" and "::1" compare equal.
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
	if host == "" || strings.ContainsRune(host, '%') {
		// A zone names an interface and is matched case-sensitively by the
		// OS, so two spellings can reach different hosts.
		return "", "", 0, false
	}
	// Check before lowercasing: ToLower maps some non-ASCII runes onto ASCII.
	for i := 0; i < len(host); i++ {
		if host[i] >= utf8.RuneSelf {
			return "", "", 0, false
		}
	}
	host = strings.ToLower(host)

	if literal := u.Port(); literal != "" {
		p, err := strconv.Atoi(literal)
		if err != nil || p < 0 || p > 65535 {
			return "", "", 0, false
		}
		port = p
	} else if hasPort(u.Host) {
		// URL.Port returns "" for an absent port and for a malformed one;
		// presence has to come from the authority text.
		return "", "", 0, false
	}
	return scheme, host, port, true
}

// hasPort reports whether authority carries a port delimiter. It is only called
// after URL.Hostname returned a non-empty host, so a trailing ':' after an IPv6
// bracket is a port separator and any other ':' is a real delimiter.
func hasPort(authority string) bool {
	if i := strings.LastIndexByte(authority, ']'); i >= 0 {
		return i+1 < len(authority) && authority[i+1] == ':'
	}
	return strings.LastIndexByte(authority, ':') >= 0
}

// Transport-failure categories reported by daemonTransportError. They are fixed
// text: a net/http transport error can quote the request URL, the dial address,
// a TLS certificate, or a redirect's Location header value, and every one of
// those is daemon-controlled.
var (
	errDaemonTimeout            = errors.New("daemon request timed out")
	errDaemonCanceled           = errors.New("daemon request canceled")
	errDaemonNameResolution     = errors.New("daemon name resolution failed")
	errDaemonConnectionRefused  = errors.New("daemon connection refused")
	errDaemonConnectionReset    = errors.New("daemon connection reset")
	errDaemonNetworkUnreachable = errors.New("daemon network unreachable")
	errDaemonTLSFailure         = errors.New("daemon TLS failure")
	errDaemonRequestFailed      = errors.New("daemon request failed")
)

// daemonTransportError classifies a failed request without copying any text
// from err. The result is one of the fixed categories above: a timeout or
// cancellation keeps its own label, a name-resolution failure is recognised
// before the generic network errors, and a TLS/X.509 failure is recognised by
// type. Anything unrecognised — including net/http's "failed to parse Location
// header" error, which quotes the header — is the generic request failure.
func daemonTransportError(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errDaemonTimeout
	case errors.Is(err, context.Canceled):
		return errDaemonCanceled
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return errDaemonTimeout
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return errDaemonNameResolution
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return errDaemonConnectionRefused
	case errors.Is(err, syscall.ECONNRESET):
		return errDaemonConnectionReset
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return errDaemonNetworkUnreachable
	}
	if isTLSError(err) {
		return errDaemonTLSFailure
	}
	return errDaemonRequestFailed
}

// isTLSError reports whether err's chain carries a TLS handshake or X.509
// verification failure. The types cover the ordinary paths; a handshake failure
// wrapped as an opaque error is classified as the generic request failure,
// which is still fixed text.
func isTLSError(err error) bool {
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return true
	}
	var recordErr tls.RecordHeaderError
	if errors.As(err, &recordErr) {
		return true
	}
	var alertErr tls.AlertError
	if errors.As(err, &alertErr) {
		return true
	}
	var rootsErr *x509.SystemRootsError
	if errors.As(err, &rootsErr) {
		return true
	}
	var unknownAuthority x509.UnknownAuthorityError
	if errors.As(err, &unknownAuthority) {
		return true
	}
	var hostnameErr x509.HostnameError
	if errors.As(err, &hostnameErr) {
		return true
	}
	var invalidErr x509.CertificateInvalidError
	if errors.As(err, &invalidErr) {
		return true
	}
	return false
}

// HTTPError is a non-2xx response. It carries the numeric status and request
// path, so daemon-controlled status text and body stay out of CLI diagnostics.
type HTTPError struct {
	Method     string
	Path       string
	StatusCode int
}

func (e *HTTPError) Error() string {
	status := strconv.Itoa(e.StatusCode)
	if text := http.StatusText(e.StatusCode); text != "" {
		status += " " + text
	}
	return fmt.Sprintf("daemon returned %s for %s %s", status, e.Method, e.Path)
}

// StatusCode reports the HTTP status of a failed response, or 0 when err is not
// an HTTPError. It is what the CLI maps to cli.md's exit codes.
func StatusCode(err error) int {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.StatusCode
	}
	return 0
}

// Get fetches path (an API route such as /api/v1/state), appends query, and
// decodes the JSON body into out. out may be nil to discard the body, or
// *json.RawMessage to capture it verbatim.
//
// A network failure, timeout or malformed body is returned as-is; a non-2xx
// response is an *HTTPError. The body is read through io.LimitReader, so a
// response larger than maxBody is an error rather than a memory exhaustion.
func (c *Client) Get(ctx context.Context, path string, query url.Values, out any) error {
	return c.Do(ctx, http.MethodGet, path, query, nil, out)
}

// Do issues one request and decodes a JSON response into out. It is Get
// generalised for the operational routes (acknowledgements, silences): the
// method and optional JSON body vary, while the endpoint resolution, bearer
// token, bounded body and *HTTPError behaviour stay identical.
//
// A nil body sends no request body. An empty or 204 response is not an error
// even when out is non-nil: DELETE and some acknowledgement routes have nothing
// to decode.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	if c.baseURL == "" {
		return errURLUnresolved
	}
	if method == "" {
		method = http.MethodGet
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	requestURL := c.baseURL + path
	if len(query) > 0 {
		requestURL += "?" + query.Encode()
	}

	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode %s %s request: %w", method, path, err)
		}
		if len(encoded) > maxRequest {
			return fmt.Errorf("%s %s request exceeds %d bytes", method, path, maxRequest)
		}
		payload = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, requestURL, payload)
	if err != nil {
		// The parse error quotes the request URL, and the configured URL may
		// carry userinfo. Report fixed text rather than daemon-operator input.
		return errDaemonRequestFailed
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		// Return the fixed sentinels rather than the *url.Error net/http builds:
		// its message names the redirect target, which is daemon-controlled.
		switch {
		case errors.Is(err, errCrossOriginRedirect):
			return errCrossOriginRedirect
		case errors.Is(err, errRedirectLimit):
			return errRedirectLimit
		}
		return daemonTransportError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Drain a bounded amount so the connection can be reused; the bytes are
		// discarded, never surfaced.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return &HTTPError{
			Method:     method,
			Path:       path,
			StatusCode: resp.StatusCode,
		}
	}

	// One byte over the cap is enough to know the body is oversized, without
	// reading the rest of it.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		// A truncated or reset body is a transport failure whose raw text can
		// name the connection; classify it like any other transport error.
		return daemonTransportError(err)
	}
	if int64(len(data)) > maxBody {
		return fmt.Errorf("daemon response for %s exceeds %d bytes", path, maxBody)
	}
	if out == nil {
		return nil
	}
	// 204 No Content and an empty body are valid for an action route; there is
	// simply nothing to decode.
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode %s response: %w", path, err)
	}
	return nil
}

// readClientFile reads and parses ~/.config/risu/client.toml. A missing or
// unreadable file is not an error: the file tier simply contributed nothing.
func readClientFile(e Env) Config {
	if e.ReadFile == nil || e.HomeDir == "" {
		return Config{}
	}
	data, err := e.ReadFile(filepath.Join(e.HomeDir, ".config", "risu", clientFile))
	if err != nil {
		return Config{}
	}
	return parseTOML(data)
}

// parseTOML reads the tiny client.toml subset cli.md documents: `key = "value"`
// lines, `#` comments, and optional surrounding quotes. Unknown keys, tables
// and blank lines are ignored rather than rejected — a file an operator edited
// with an extra key must not stop the CLI.
func parseTOML(data []byte) Config {
	var cfg Config
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		key, rest, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value := tomlValue(strings.TrimSpace(rest))
		switch strings.TrimSpace(key) {
		case "url":
			cfg.URL = value
		case "token":
			cfg.Token = value
		}
	}
	return cfg
}

// tomlValue extracts a scalar from the right-hand side of `key = ...`. A quoted
// value ends at its closing quote (so an inline `#` inside quotes is kept); a
// bare value ends at the first whitespace or `#`.
func tomlValue(s string) string {
	if s == "" {
		return ""
	}
	if q := s[0]; q == '"' || q == '\'' {
		if end := strings.IndexByte(s[1:], q); end >= 0 {
			return s[1 : 1+end]
		}
		return s[1:]
	}
	if i := strings.IndexAny(s, " \t#"); i >= 0 {
		return s[:i]
	}
	return s
}

// envValue reads one environment variable through the supplied Env.
func envValue(e Env, key string) string {
	if e.LookupEnv == nil {
		return ""
	}
	v, _ := e.LookupEnv(key)
	return v
}
