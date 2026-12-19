package config

import (
	"regexp"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// Defaults and bounds applied when the configuration does not say otherwise
// (§5.4.2, §5.4.4, §6.2.1).
const (
	// DefaultInterval is the check interval when neither `defaults.interval`
	// nor the monitor sets one (§5.4.2).
	DefaultInterval = 30 * time.Second
	// DefaultTimeout is the execution timeout when nothing sets one (§5.4.2).
	DefaultTimeout = 10 * time.Second
	// DefaultFailureThreshold and DefaultRecoveryThreshold are both 1: fail
	// loud on the first failed check rather than smoothing blips away, which is
	// what §5.4.3's "execution errors are DOWN" implies (§5.4.2).
	DefaultFailureThreshold  = 1
	DefaultRecoveryThreshold = 1
	// DefaultDegradedFloor is the permissive floor of 1 (§6.2.1).
	DefaultDegradedFloor = 1
	// MinThreshold and MaxThreshold bound failure_threshold and
	// recovery_threshold (§5.4.2); values outside them are structural errors.
	MinThreshold = 1
	MaxThreshold = 10
	// MaxAgeMultiple and MaxAgeFloor define the default observation age,
	// max(3 × interval, 60s) (§5.4.4).
	MaxAgeMultiple = 3
	MaxAgeFloor    = 60 * time.Second
	// LongUnknownWindow is the max_age above which
	// WarnStaleLongUnknownWindow is recorded (§4.3, §5.4.4).
	LongUnknownWindow = 24 * time.Hour
	// DefaultPushMaxAgeGrace is added to a push monitor's interval to derive
	// its max_age when neither the monitor nor `defaults:` sets one: the
	// heartbeat deadline is one grace period past the expected cadence
	// (§5.4.4).
	DefaultPushMaxAgeGrace = time.Hour
	// MinTokenLength is the minimum length of an access credential's secret,
	// whether written as `token:` or read from `token_file:`. A short bearer
	// token is brute-forceable, and the API is reachable from the network the
	// daemon is deployed on (§11.1).
	MinTokenLength = 32
	// MinPushTokenLength is the minimum length of a push ingest token. The
	// endpoint is public, so a short token is brute-forceable (§5.2). It shares
	// the access floor so the two credentials cannot drift apart.
	MinPushTokenLength = MinTokenLength
	// MinConcurrency and MaxConcurrency bound `risu.concurrency`. One worker is
	// the smallest useful schedule and 64 is the point past which a single
	// daemon's check fan-out stops fitting any sane container (§3.1, §4.5).
	MinConcurrency = 1
	MaxConcurrency = 64
	// MinInterval and MaxInterval bound a monitor's `interval`. Below one
	// second a check cannot complete and cannot be scheduled meaningfully;
	// above a day the monitor no longer monitors anything time-relevant
	// (§5.4.2).
	MinInterval = time.Second
	MaxInterval = 24 * time.Hour
	// MinTimeout and MaxTimeout bound a monitor's `timeout`. Below a
	// millisecond no network operation can finish; above an hour a stuck
	// check pins a worker for longer than any interval bound allows
	// (§5.4.2).
	MinTimeout = time.Millisecond
	MaxTimeout = time.Hour
	// MinNotificationAttempts and MaxNotificationAttempts bound
	// `notifications.max_attempts` and a destination's override. Zero would
	// skip delivery instead of retrying it, and more than ten attempts inside
	// a coalescing window is a storm bound of its own (§9.3).
	MinNotificationAttempts = 1
	MaxNotificationAttempts = 10
	// MinICMPCount and MaxICMPCount bound an icmp monitor's `count`: one probe
	// is the minimum that produces a measurement, and twenty is the point past
	// which one check would outlast a sane interval (§5.2).
	MinICMPCount = 1
	MaxICMPCount = 20
	// DefaultDNSRecordType, DefaultDNSExpectRCode and DefaultDNSMinAnswers are
	// the dns monitor defaults for omitted keys (§5.2).
	DefaultDNSRecordType  = "A"
	DefaultDNSExpectRCode = "NOERROR"
	DefaultDNSMinAnswers  = 1
	// MaxDNSAnswers bounds min_answers: an assertion above this would never be
	// satisfiable and is far past any useful response (§5.2).
	MaxDNSAnswers = 1024
	// MinHTTPStatus and MaxHTTPStatus bound the endpoints of an expect_status
	// entry. A code outside them is not a status an HTTP response can carry
	// (§5.2).
	MinHTTPStatus = 100
	MaxHTTPStatus = 599
	// DefaultMaxRedirects is the redirect hop budget when `max_redirects` is
	// omitted; MaxRedirectsLimit is the largest accepted value. Zero is legal
	// and means "refuse the first redirect" (§5.2).
	DefaultMaxRedirects = 10
	MaxRedirectsLimit   = 20
	// DefaultTLSPort and DefaultTLSMinDays are the tls monitor defaults for
	// omitted keys (§5.2): 443 is the conventional TLS port, and 14 days is the
	// usual renewal window.
	DefaultTLSPort    = 443
	DefaultTLSMinDays = 14
	// MaxTLSMinDays bounds min_days: ten years is already longer than any
	// certificate lifetime an operator can usefully alert on (§5.2).
	MaxTLSMinDays = 3650
	// MaxTLSServerNameLength bounds server_name. A DNS name is at most 253
	// bytes in presentation form, so a longer value can never name a
	// certificate (§5.2).
	MaxTLSServerNameLength = 253
	// DefaultConcurrency and DefaultScriptConcurrency are the defaults applied
	// when `risu.concurrency` and `risu.script_concurrency` are omitted. §4.5
	// gives neither key a required value, and §3.1 requires the operator to
	// bound both so that peak subprocess memory fits their container limit.
	// These are MVP defaults; Phase 2 owns the caps. Zero or negative is still
	// rejected, because a count that schedules nothing is malformed rather than
	// a request for a default.
	DefaultConcurrency       = 8
	DefaultScriptConcurrency = 2
	// MaxCORSOrigins and MaxCORSOriginLength bound `risu.cors_origins` input.
	// The list is consulted for every request that carries an Origin header and
	// a browser origin is short, so an unbounded list or entry is a
	// denial-of-service surface rather than a configuration. Both limits apply
	// to the normalized value.
	MaxCORSOrigins      = 32
	MaxCORSOriginLength = 512
	// MaxPublicURLLength bounds `risu.public_url` input, applied to the
	// normalized origin. It matches the CORS entry bound: the URL is rendered
	// into every snapshot, so an unbounded value is a response-size surface.
	MaxPublicURLLength = 512
	// DefaultOverdueGrace is the panel's overdue grace when `risu.overdue_grace`
	// is omitted: a monitor is flagged overdue only once its next check is more
	// than this late. The default absorbs the daemon's sub-second scheduling
	// jitter without hiding a genuinely missed check. Zero is legal and disables
	// the grace.
	DefaultOverdueGrace = 5 * time.Second
	// MaxOverdueGrace bounds `risu.overdue_grace`. A longer grace would hide a
	// missed check for longer than any useful schedule, so it is a configuration
	// error rather than a value the panel silently clamps.
	MaxOverdueGrace = time.Hour
	// ReadHeaderTimeout is the daemon's fixed budget for reading request
	// headers. It is also the lower bound of `risu.networking.read_timeout`:
	// net/http starts the read deadline when the connection is accepted, so a
	// shorter read timeout would expire before the headers could arrive.
	ReadHeaderTimeout = 10 * time.Second
	// DefaultReadTimeout and DefaultIdleTimeout are the inbound HTTP timeouts
	// when `risu.networking` omits them: a request must arrive within 30s, and a
	// kept-alive idle connection closes after 2m.
	DefaultReadTimeout = 30 * time.Second
	DefaultIdleTimeout = 2 * time.Minute
	// MinReadTimeout is the fixed ReadHeaderTimeout: a smaller body deadline
	// would expire before the headers could arrive. MaxReadTimeout bounds how
	// long one client may hold a handler.
	MinReadTimeout = ReadHeaderTimeout
	MaxReadTimeout = 10 * time.Minute
	// MinIdleTimeout and MaxIdleTimeout bound `risu.networking.idle_timeout`.
	// Below five seconds a keep-alive connection is hardly reusable; above an
	// hour it pins a file descriptor past any useful client cadence.
	MinIdleTimeout = 5 * time.Second
	MaxIdleTimeout = time.Hour
)

// DefaultMaxAge returns the §5.4.4 default max_age for an effective interval:
// max(3 × interval, 60s).
func DefaultMaxAge(interval time.Duration) time.Duration {
	d := MaxAgeMultiple * interval
	if d < MaxAgeFloor {
		return MaxAgeFloor
	}
	return d
}

// Options configures one Load.
//
// Strict exists for API stability only. It is the CLI's `--strict` flag, which
// turns warnings into a non-zero exit code (cli.md). It deliberately does not
// change loader behaviour: `risu config validate --strict` and a plain
// `risud -check` must produce the same diagnostics for the same file, or the
// deployment gate and the daemon would disagree about what is wrong (§19.2).
type Options struct {
	Strict bool

	// lookPath locates an executable in PATH and defaults to exec.LookPath. It
	// exists so that tests can make the environmental dependency warnings
	// (exec.missing_dependency, icmp.unknown_ping_dialect) deterministic on a
	// host that does or does not ship `ping`, without changing the production
	// default (§4.2, §5.2). It is unexported: only this package's tests need
	// to replace it, and the loader's public behaviour must stay the host's.
	lookPath func(string) (string, error)

	// resolvConfPath is the resolver configuration the source-binding warning
	// reads. It defaults to /etc/resolv.conf and exists so that tests can make
	// the host's nameserver list deterministic without editing the host's file
	// (see warnSourceBindingLoopbackResolver).
	resolvConfPath string
}

// Counts is the resource count `risu config validate --format json` reports
// under "counts" (cli.md). It counts what the configuration declares, not what
// resolved, so it is meaningful for an invalid configuration too.
type Counts struct {
	Monitors int `json:"monitors"`
	Groups   int `json:"groups"`
	// Routes is the number of declared notification destinations, the
	// "notification route" count cli.md fixes in `risu config validate`
	// (§9.2, §19.2). The JSON key stays "routes".
	Routes int `json:"routes"`
}

// Config is a fully resolved configuration: defaults applied, references
// resolved, thresholds validated, effective durations computed. It is non-nil
// exactly when the load produced no structural error (§4.2, §4.3).
type Config struct {
	// Risu is the resolved `risu:` probe block (§4.5).
	Risu Risu
	// SuppressedWarnings are the identifiers declared in
	// `warnings.suppressed`. Matching warnings are still reported, with
	// Diagnostic.Suppressed set (§4.3).
	SuppressedWarnings []string
	// Warnings is the environmental warnings this generation produced, already
	// reported through Diagnostics.Warnings. It travels with the configuration
	// so the running daemon can serve GET /api/v1/warnings from the generation
	// that is actually applied (§4.3).
	//
	// Suppressed warnings are included, with Diagnostic.Suppressed set: a
	// suppression accepts a warning, it never hides it. The slice is a copy of
	// the Diagnostics list, so the caller's Diagnostics cannot mutate the
	// configuration.
	//
	// Warnings is not part of Fingerprint or PresentationFingerprint: a change
	// in the environment (a missing executable appearing or disappearing) is
	// not a change to the configuration's semantic or presented content.
	Warnings []Diagnostic
	// Defaults is the resolved `defaults:` block, with the §5.4.2 and §5.4.4
	// fallbacks applied.
	Defaults Defaults
	// Monitors and Groups are in configuration order: Monitors[i] is
	// `monitors[i]`, the index every diagnostic path and the JSON output uses.
	// Disabled resources are present; they are excluded from evaluation, not
	// from the configuration (§5.4.5).
	Monitors []*Monitor
	Groups   []*Group
	// MonitorByID and GroupByID index the same values by stable ID (§4.4).
	MonitorByID map[string]*Monitor
	GroupByID   map[string]*Group
	// Files lists the configuration files in load order: one entry for a file
	// path, every sorted *.yaml/*.yml entry for a directory (§2.3).
	Files []string
	// Notifications is the resolved `notifications:` block (§9). It is non-nil
	// after a successful load, with the documented defaults applied even when
	// the section is absent.
	Notifications *Notifications
	// Access is the resolved `access:` block (§11). The zero value — no
	// tokens, no public status — is the fail-closed configuration a missing
	// section resolves to, so it is a value: every protected route answers 401
	// and the anonymous status route is 404.
	Access Access
	// Retention is the resolved `retention:` block (§8, D-RET). An absent
	// section resolves to the documented defaults, including "keep forever" for
	// transitions and incidents, so it is a value: the zero value does not
	// occur after a successful load.
	Retention Retention
}

// Counts returns the configured resource counts. It is safe on a nil *Config,
// which is what the CLI has when the configuration is structurally invalid.
func (c *Config) Counts() Counts {
	if c == nil {
		return Counts{}
	}
	routes := 0
	if c.Notifications != nil {
		routes = len(c.Notifications.Destinations)
	}
	return Counts{Monitors: len(c.Monitors), Groups: len(c.Groups), Routes: routes}
}

// Risu is the `risu:` block: probe and daemon settings (§4.1, §4.5).
//
// Concurrency, ScriptConcurrency and OverdueGrace have documented defaults
// (§3.1, §12.2), and so do the Networking timeouts (§4.5), so an omitted key
// resolves to DefaultConcurrency, DefaultScriptConcurrency, DefaultOverdueGrace,
// DefaultReadTimeout or DefaultIdleTimeout. The other keys have no spec
// default, so a zero value means "not configured" and the daemon flag or
// built-in fallback decides (cli.md: `-listen`, `-data`). This package resolves
// defaults only where the spec states one; inventing a listen address or a data
// directory would silently override a deployment choice.
type Risu struct {
	// Name is the probe's display name, e.g. edge-1.
	Name string
	// Listen is the panel/API bind address, host:port.
	Listen string
	// DataDir is the database and state directory.
	DataDir string
	// Concurrency bounds all checks at once; ScriptConcurrency bounds the
	// subset that spawns a child process, because that is the subset that can
	// exhaust a container's memory while the daemon stays inside its own target
	// (§3.1). Each is positive: an explicit value overrides the default, and the
	// defaults apply only when the key is omitted.
	Concurrency       int
	ScriptConcurrency int
	// Timezone is the zone used for display and scheduling presentation.
	Timezone string
	// CORSOrigins lists the exact browser origins allowed to call the API
	// cross-origin, e.g. https://panel.example.com. An empty list means no CORS
	// headers are sent, so a same-origin deployment is unchanged. It is a
	// transport permission, not authentication: it says which origins a browser
	// may read responses from, not who may call the API. Wildcards are not
	// accepted because an origin is an exact scheme-plus-host-plus-port triple.
	CORSOrigins []string `yaml:"cors_origins" json:"cors_origins"`
	// PublicURL is the externally reachable base URL of this probe (§4.1),
	// e.g. https://probe.example.com. It is advertised in the snapshot so a
	// panel can link to the probe that produced it. It is an origin only —
	// scheme, host and optional port, with no path, query, fragment or
	// userinfo — normalized like a CORS origin. Empty means not configured.
	PublicURL string `yaml:"public_url" json:"public_url"`
	// OverdueGrace is how long past `next_check_at` the panel waits before it
	// flags a monitor as overdue (§12.2). It is presentation only: it changes
	// when the panel labels a scheduled check late, never what the engine runs,
	// evaluates or records. The snapshot advertises it as
	// `probe.overdue_grace_ms`; zero disables the grace.
	OverdueGrace time.Duration
	// Networking is the resolved `risu.networking` block: the inbound HTTP
	// timeouts (§4.5). Both are restart-only, because the server is built once
	// at startup.
	Networking Networking
}

// Networking is the `risu.networking` block: the inbound HTTP server's timeouts
// and the outbound source-address default (§4.5).
//
// ReadTimeout bounds one request from the first byte through the last body byte,
// so a slow or stalled client cannot hold a handler open. IdleTimeout bounds how
// long a kept-alive connection may sit idle between requests. The server's
// ReadHeaderTimeout is fixed at ReadHeaderTimeout and is not configurable: it is
// also ReadTimeout's lower bound, so the header budget can never outlast the
// whole-request budget.
type Networking struct {
	// ReadTimeout is the whole-request read deadline, 10s–10m, default 30s.
	ReadTimeout time.Duration
	// IdleTimeout is the keep-alive idle deadline, 5s–1h, default 2m.
	IdleTimeout time.Duration
	// OutboundSourceAddress is the default source address every outbound check
	// and webhook delivery binds, in the canonical spelling of the parsed
	// address. Empty means the route default. A monitor's `source_address`
	// overrides it; `script` and `push` monitors cannot bind. It is restart-only,
	// because running dialers cannot have their LocalAddr changed under them.
	OutboundSourceAddress string
}

// Defaults is the resolved `defaults:` block (§4.5): the base values a monitor
// inherits when it does not set its own.
//
// MaxAge is the global default: explicitly configured, or derived as
// max(3 × Interval, 60s) from the global interval (§5.4.4). A monitor that
// overrides interval and sets no max_age derives its own from its own interval,
// which is why Monitor.MaxAge — not this field — is authoritative per monitor.
type Defaults struct {
	Interval time.Duration
	Timeout  time.Duration
	MaxAge   time.Duration
}

// MonitorType is a supported monitor type (§5.2).
type MonitorType string

const (
	// MonitorTypeHTTP covers HTTP and HTTPS; both are `type: http` (§4.5,
	// §5.2).
	MonitorTypeHTTP MonitorType = "http"
	// MonitorTypeTCP is a TCP connect check (§5.2).
	MonitorTypeTCP MonitorType = "tcp"
	// MonitorTypeICMP shells out to `ping`; the daemon never uses a raw socket
	// and requires no privileges (§5.2).
	MonitorTypeICMP MonitorType = "icmp"
	// MonitorTypeDNS shells out to `dig` and asserts the response code and
	// answers (§5.2).
	MonitorTypeDNS MonitorType = "dns"
	// MonitorTypeTLS connects to the target and asserts the certificate's
	// remaining lifetime (§5.2).
	MonitorTypeTLS MonitorType = "tls"
	// MonitorTypeScript runs a configured program with an explicit argv (§5.2,
	// §5.3).
	MonitorTypeScript MonitorType = "script"
	// MonitorTypePush has no active probe: external automations report their
	// own state to the monitor's ingest endpoint (§5.2).
	MonitorTypePush MonitorType = "push"
)

// RichMetadata is the declared rich-metadata kind of a monitor (§5.1). Rich
// metadata are optional and never affect state: a failed extraction records
// icmp.unknown_ping_dialect and nothing else (§5.2, §5.5).
type RichMetadata string

const (
	// RichMetadataOff is the default: no extraction.
	RichMetadataOff RichMetadata = ""
	// RichMetadataCSV is the CSV declaration. It has no defined extractor
	// contract, so validation rejects it for every monitor type (§5.5).
	RichMetadataCSV RichMetadata = "csv"
	// RichMetadataJSON extracts the top-level scalar keys of an HTTP response
	// body or a script's stdout.
	RichMetadataJSON RichMetadata = "json"
	// RichMetadataICMP extracts min/avg/max/mdev from a `ping` summary line and
	// therefore requires a declared dialect (§5.2).
	RichMetadataICMP RichMetadata = "icmp"
	// RichMetadataDNS extracts the DNS response code and answer records.
	RichMetadataDNS RichMetadata = "dns"
	// RichMetadataTLS extracts the certificate subject, issuer and validity
	// dates.
	RichMetadataTLS RichMetadata = "tls"
)

// Ping output dialects. The declared dialect is configuration; parsing it is
// Phase 2 work (§5.2, §16). Declaring one matters because reading `mdev` out of
// a busybox line is worse than reporting nothing, so an unknown or missing
// declaration is reported at load as WarnICMPUnknownDialect rather than guessed
// at run time.
const (
	DialectIPUtils = "iputils"
	DialectBusyBox = "busybox"
)

// KnownPingDialect reports whether name is a dialect this package recognises as
// declared (§5.2).
func KnownPingDialect(name string) bool {
	return name == DialectIPUtils || name == DialectBusyBox
}

// Monitor is one fully resolved monitor definition (§5.1).
type Monitor struct {
	// ID is the stable, user-defined identity used by membership, history,
	// API paths and incidents. It is never derived from Name, the URL or the
	// monitor's position (§4.4).
	ID string
	// Name is the display name; it defaults to ID when omitted.
	Name string
	// Type selects which of HTTP, TCP, ICMP, DNS, TLS, Script and Push is
	// populated (§5.2).
	Type MonitorType
	// Enabled defaults to true. A disabled monitor is excluded from its
	// parents' evaluation and is never DOWN (§5.4.5).
	Enabled bool
	// Published defaults to false: nothing is public until an operator says so
	// (§5.1, §12.1).
	Published bool
	// Interval, Timeout and MaxAge are the effective values, with the global
	// `defaults:` block and then the §5.4.2/§5.4.4 fallbacks applied. MaxAge
	// zero disables staleness for this monitor (§5.4.2).
	Interval time.Duration
	Timeout  time.Duration
	MaxAge   time.Duration
	// FailureThreshold and RecoveryThreshold are the effective hysteresis
	// counters, each in MinThreshold–MaxThreshold (§5.4.2).
	FailureThreshold  int
	RecoveryThreshold int
	// RichMetadata is the declared extraction kind, off by default (§5.1).
	RichMetadata RichMetadata
	// AllowPrivate opts this monitor out of the outbound private-address
	// policy. It defaults to false, so a monitor may not reach loopback,
	// RFC1918, link-local or metadata addresses unless its author says so; an
	// http, tcp, tls, dns or icmp monitor may set it.
	AllowPrivate bool
	// SourceAddress is the effective outbound source address, resolved at load
	// time: the monitor's own `source_address` when it sets one, otherwise
	// `risu.networking.outbound_source_address`. Empty means the route default.
	// It is a plain canonical string (the parsed spelling), so the engine and the
	// probe never re-resolve it. `script` and `push` monitors are always empty:
	// they dial no source of their own, and declaring the key on them is a
	// structural error.
	SourceAddress string
	// HTTP, TCP, ICMP, DNS, TLS, Script and Push hold the type-specific block
	// matching Type. Exactly the matching one is non-nil.
	HTTP   *HTTP
	TCP    *TCP
	ICMP   *ICMP
	DNS    *DNS
	TLS    *TLS
	Script *Script
	Push   *Push
	// Index is this monitor's position in the configuration tree: its path is
	// `monitors[Index]` in every diagnostic (cli.md).
	Index int
	// File and Line locate the declaration in its source file, where known.
	File string
	Line int
}

// Range is one inclusive interval of accepted HTTP status codes. A single
// status such as 200 resolves to Range{200, 200}; the configuration's "lo-hi"
// spelling resolves to Range{lo, hi} with both endpoints inclusive (§5.2).
//
// The field order is (Lo, Hi): callers construct it with unkeyed literals, and
// a range's lower bound always comes first.
type Range struct {
	Lo int
	Hi int
}

// HTTP is the type-specific configuration of an http monitor (§5.2).
type HTTP struct {
	// Method defaults to GET.
	Method string
	// URL is the absolute URL to request. It is required.
	URL string
	// Headers are sent verbatim with the request.
	Headers map[string]string
	// Body is the optional request body.
	Body string
	// ExpectStatus is the accepted status list, e.g. [200, 204] or
	// [200, 204-299]; an empty list means any 2xx is accepted. A successful
	// HTTP response is not sufficient if configured health assertions fail
	// (§5.2), and "no assertion" would be fail-silent: a 500 would be healthy
	// unless the operator listed statuses.
	ExpectStatus []Range
	// ExpectBody is a substring the response body must contain.
	ExpectBody string
	// ExpectBodyRegex is the compiled regular expression the response body must
	// match. It is compiled during resolution, so a malformed pattern rejects
	// the configuration instead of failing every check at run time. When both
	// ExpectBody and ExpectBodyRegex are set, both must pass (§5.2).
	ExpectBodyRegex *regexp.Regexp
	// FollowRedirects is the redirect policy. It defaults to true; when false,
	// a 3xx response is the final response and ExpectStatus decides.
	FollowRedirects bool
	// MaxRedirects is the redirect hop budget, 0–20, defaulting to 10.
	MaxRedirects int
}

// TCP is the type-specific configuration of a tcp monitor (§5.2): connect to
// Target:Port, or to a unix-domain Socket. The two modes are mutually
// exclusive. The spec defines no additional assertions, so a completed
// connection is healthy.
type TCP struct {
	// Socket is the path of a unix-domain socket to connect to. It is
	// mutually exclusive with Target and Port: when it is set, both are zero.
	Socket string
	// Target is the host or address to connect to. It is required in TCP
	// mode and empty in socket mode.
	Target string
	// Port is the destination port, 1–65535. It is required in TCP mode and
	// zero in socket mode.
	Port int
}

// ICMP is the type-specific configuration of an icmp monitor (§5.2): invoke
// `ping` from PATH with an explicit argument array. The daemon never opens a
// raw socket and never requires elevated privileges.
type ICMP struct {
	// Target is the host to ping. It is required.
	Target string
	// Count is the number of echo requests. The spec gives no default and
	// Phase 2 builds the argument array, so zero means not configured.
	Count int
	// Dialect is the declared ping output dialect (DialectIPUtils or
	// DialectBusyBox). It is required when RichMetadata is RichMetadataICMP;
	// a missing or unknown declaration is reported at load as
	// WarnICMPUnknownDialect (§5.2).
	Dialect string
}

// DNS is the type-specific configuration of a dns monitor (§5.2): query
// RecordType for Target against Server and assert the response code and
// answer count. The daemon shells out to `dig`, so no raw socket or privilege
// is involved.
type DNS struct {
	// Target is the name to resolve. It is required.
	Target string
	// RecordType is the DNS record type, uppercased (for example A or AAAA).
	// It defaults to A.
	RecordType string
	// Server is the resolver to query, for example 1.1.1.1. Empty means the
	// host's default resolver.
	Server string
	// ExpectRCode is the accepted DNS response code, uppercased. It defaults
	// to NOERROR.
	ExpectRCode string
	// ExpectAnswers are substrings or values each expected in the response.
	// An empty list asserts nothing beyond the response code.
	ExpectAnswers []string
	// MinAnswers is the minimum number of answer records. It defaults to 1.
	MinAnswers int
}

// TLS is the type-specific configuration of a tls monitor (§5.2): connect to
// Target:Port, verify the certificate chain against ServerName, and assert that
// the certificate has at least MinDays of lifetime left. The check runs in
// process, so it needs no external binary.
type TLS struct {
	// Target is the hostname or IP to connect to. It is required. It carries no
	// scheme, path or port: Port is a separate key.
	Target string
	// Port is the destination port, 1–65535. It defaults to 443.
	Port int
	// ServerName is the SNI name and the name the certificate is verified
	// against. It defaults to Target; for an IPv6 literal it stays empty,
	// because the checker derives the verification name from Target itself.
	ServerName string
	// MinDays is the minimum remaining certificate lifetime, in whole days.
	// It defaults to 14; zero makes the expiry assertion pass for any
	// certificate that chain and hostname verification accept.
	MinDays int
}

// Script is the type-specific configuration of a script monitor (§5.2, §5.3):
// an executable and its argument array, never a shell line. Shell behaviour has
// to be requested explicitly by naming the interpreter as Command.
type Script struct {
	// Command is the executable path or name looked up in PATH. It is
	// required. Lookup failure is environmental, not structural: it is a
	// WarnExecMissingDependency at load and a config_error DOWN at run time
	// (§4.2, §5.4.3).
	Command string
	// Args is the argument array passed verbatim.
	Args []string
}

// Push is the type-specific configuration of a push monitor (§5.2): the ingest
// credential and the list of report keys recorded as metadata.
//
// Token reuses the access-credential shape so the three secret sources
// (token/token_file/token_env) resolve, redact and render identically (§11.1).
// Name is the monitor id and Role/Grants are unused: the token authenticates
// this one monitor's ingest endpoint, not a principal.
type Push struct {
	// Token is the resolved ingest credential. Secret is memory only; the
	// tags on Token.Secret keep it out of both encoders.
	Token Token
	// Extract names the report keys recorded in the observation's metadata.
	// An absent or empty list records nothing; "*" explicitly captures all
	// extras (§5.2).
	Extract []string
}

// Group is one fully resolved group definition (§6.1, §6.2).
type Group struct {
	// ID is the stable, user-defined identity (§4.4).
	ID string
	// Policy is the evaluation policy (§6.2).
	Policy model.Policy
	// Enabled defaults to true. A disabled group is excluded from its parents'
	// evaluation (§5.4.5, §6.2 "EXCLUDED").
	Enabled bool
	// Published defaults to false: a group is not part of the anonymous public
	// status view until an operator says so (§12.1).
	Published bool
	// RollUp defaults to true: a DOWN group opens one group-level incident
	// that covers its children, and notifications for resources inside it are
	// suppressed (§9.3, D28).
	RollUp bool
	// Members are the resolved children in configuration order. A child may
	// appear in several groups; it may not appear twice in one (§6.1).
	Members []Member
	// QuorumThreshold is k for QUORUM and T for WEIGHTED. ALL and ANY have a
	// derived quorum of n, the enabled member count (§6.2.1).
	QuorumThreshold int
	// DegradedFloor is f (a count) or F (a weight sum depending on the policy),
	// the effective lower edge of the DEGRADED band: DefaultDegradedFloor when
	// the operator omitted it, and n for ALL, whose band is empty by
	// construction (§6.2.1). It is the value the §10.2 snapshot exposes.
	//
	// DegradedFloorSet records whether the operator actually configured a floor.
	// The two are not interchangeable for presentation and validation: an
	// omitted floor resolves to DefaultDegradedFloor for the snapshot while the
	// evaluator receives the unset value. Since spec decision 3 the ANY policy
	// table is uniform, so the bit no longer selects a collapsed branch — a
	// floor at the derived quorum threshold does not change ANY's verdict.
	// Consumers feeding internal/eval still use EvaluatorDegradedFloor so
	// "unset" stays distinguishable from an explicit 1.
	DegradedFloor    int
	DegradedFloorSet bool
	// TolerateDegraded is the §6.4 budget of degraded children, in children.
	// nil means unlimited — the default — and is not the same as an explicit 0,
	// which is the strict setting. Tolerance can only lower UP to DEGRADED; it
	// is the parent's allowance, not the group's own band.
	TolerateDegraded *int
	// Index is this group's position in the configuration tree: its path is
	// `groups[Index]` in every diagnostic (cli.md).
	Index int
	// File and Line locate the declaration in its source file, where known.
	File string
	Line int
}

// EvaluatorDegradedFloor returns the degraded floor in the form
// internal/eval's GroupSpec expects (§6.2.1): 0 when the operator omitted
// degraded_floor, so the evaluator applies §6.2's default floor and the snapshot
// keeps the effective value distinguishable from an unset one, and the
// configured value when the operator set one. DegradedFloor itself stays the
// effective value the §10.2 snapshot exposes; this is the conversion a consumer
// building an evaluation spec must apply. ANY's table is uniform since spec
// decision 3, so the set/unset bit never changes the ANY verdict.
func (g *Group) EvaluatorDegradedFloor() int {
	if !g.DegradedFloorSet {
		return 0
	}
	return g.DegradedFloor
}

// Member is one resolved child of a group. Kind tells the evaluator whether to
// read a monitor state or a group state; Weight is the child's weight, 1 when
// unset, which is what WEIGHTED sums (§6.2); Enabled is carried so that the
// resolved membership is self-contained — a disabled child is EXCLUDED from
// evaluation and never counted in n (§5.4.5, §6.2).
type Member struct {
	ID      string
	Kind    model.ResourceKind
	Weight  int
	Enabled bool
}
