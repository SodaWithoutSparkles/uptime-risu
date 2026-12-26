package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

// reservedResourceIDHistory collides with GET /api/v1/status/history, which
// Go's ServeMux routes before GET /api/v1/status/{id}.
const reservedResourceIDHistory = "history"

// resolveMonitors resolves every monitor definition, reports duplicate ids, and
// indexes the survivors by stable id (§4.4).
//
// The slice keeps configuration order and index alignment: Monitors[i] is
// `monitors[i]` in every diagnostic path, including for entries that failed to
// resolve, so a path printed by one command still names the same entry in the
// next (cli.md).
func (l *loader) resolveMonitors() ([]*Monitor, map[string]*Monitor) {
	monitors := make([]*Monitor, 0, len(l.raw.Monitors))
	byID := make(map[string]*Monitor, len(l.raw.Monitors))
	for i, rm := range l.raw.Monitors {
		if rm == nil {
			l.errAt(ErrInvalidValue, fieldRef{path: monitorPath(i)}, "monitors[%d] must be a mapping", i)
			monitors = append(monitors, &Monitor{Index: i})
			continue
		}
		m := l.resolveMonitor(rm, i)
		switch {
		case m.ID == "":
			// Reported while resolving; nothing to index.
		case byID[m.ID] != nil:
			first := byID[m.ID]
			l.errAt(ErrMonitorDuplicateID, ref(rm.src, monitorPath(i)+".id", m.ID, "id"),
				"duplicate monitor id %q; it is already declared at %s:%d. History is attributed by id, so two monitors may not share one (§4.4)",
				m.ID, first.File, first.Line)
		default:
			byID[m.ID] = m
		}
		monitors = append(monitors, m)
	}
	return monitors, byID
}

// resolveMonitor resolves one monitor: the common fields with their defaults
// (§5.1, §5.4.2, §5.4.4), then the block for its type (§5.2).
func (l *loader) resolveMonitor(rm *rawMonitor, i int) *Monitor {
	path := monitorPath(i)
	m := &Monitor{
		ID:      rm.ID,
		Name:    rm.Name,
		Type:    MonitorType(rm.Type),
		Enabled: rm.Enabled == nil || *rm.Enabled,
		Index:   i,
		File:    rm.file,
		Line:    nodeLine(rm.src),
		// allow_private defaults to false: the private-address policy is the
		// opt-in exception, not the rule (see internal/netguard).
		AllowPrivate: rm.AllowPrivate,
	}
	if rm.Published != nil {
		m.Published = *rm.Published
	}
	if m.ID == "" {
		l.errAt(ErrInvalidValue, ref(rm.src, path+".id", "", "id"),
			"monitor id is required: it is the stable identity that history, membership and incidents refer to, independent of the display name (§4.4)")
	} else if m.ID == reservedResourceIDHistory {
		l.errAt(ErrInvalidValue, ref(rm.src, path+".id", m.ID, "id"),
			"monitor id %q is reserved: it conflicts with GET /api/v1/status/history", m.ID)
	}
	if m.Name == "" {
		// §5.1 lists a display name for every monitor; an omitted one falls back
		// to the id rather than being an error, because the id is already the
		// stable identity and a name is presentation only (§4.4).
		m.Name = m.ID
	}

	// Effective runtime (the `defaults:` block, then the §5.4.2 fallbacks).
	//
	// intervalOK and timeoutOK record whether the effective value is a valid
	// one, so the ordering rule below can stay silent when a bound has already
	// rejected the value: two diagnoses of one mistake would hide which bound
	// the operator actually crossed.
	interval := l.defaults.Interval
	intervalOK := true
	if present(&rm.Interval) {
		if v, ok := l.boundedDuration(&rm.Interval, ref(rm.src, path+".interval", m.ID, "interval"), "interval", MinInterval, MaxInterval, ErrMonitorIntervalOutOfRange, "§5.4.2"); ok {
			interval = v
		} else {
			intervalOK = false
		}
	}
	m.Interval = interval
	m.Timeout = l.defaults.Timeout
	timeoutOK := true
	if present(&rm.Timeout) {
		if v, ok := l.boundedDuration(&rm.Timeout, ref(rm.src, path+".timeout", m.ID, "timeout"), "timeout", MinTimeout, MaxTimeout, ErrMonitorTimeoutOutOfRange, "§5.4.2"); ok {
			m.Timeout = v
		} else {
			timeoutOK = false
		}
	}
	// A check must fit inside its own schedule. Push monitors have no check, so
	// their "interval" is just the expected heartbeat cadence and the ordering
	// rule does not apply (§5.2, §5.4.4).
	//
	// A monitor that overrides neither key inherits an ordering the defaults
	// block already reported: repeating it here would point at a
	// monitors[i].timeout the operator never wrote. A monitor that overrides
	// either key still gets its own merged check.
	inheritsInvalidDefaultsOrder := l.defaultsOrderInvalid && !present(&rm.Interval) && !present(&rm.Timeout)
	if m.Type != MonitorTypePush && !inheritsInvalidDefaultsOrder && intervalOK && timeoutOK && m.Timeout > m.Interval {
		l.errAt(ErrMonitorTimeoutExceedsInterval, ref(rm.src, path+".timeout", m.ID, "timeout"),
			"timeout %s exceeds interval %s, so every check would still be running when the next one is due; lower timeout or raise interval (§5.4.2)",
			m.Timeout, m.Interval)
	}
	switch {
	case present(&rm.MaxAge):
		// An explicit value, including 0, which disables staleness (§5.4.2).
		m.MaxAge = l.defaults.MaxAge
		if v, ok := l.maxAgeDuration(&rm.MaxAge, ref(rm.src, path+".max_age", m.ID, "max_age"), "max_age"); ok {
			m.MaxAge = v
		}
	case l.defaultMaxAgeSet:
		m.MaxAge = l.defaults.MaxAge
	case m.Type == MonitorTypePush:
		// A push monitor's deadline is one grace period past its expected
		// heartbeat cadence (§5.4.4).
		m.MaxAge = interval + DefaultPushMaxAgeGrace
	default:
		// max(3 × interval, 60s) for *this monitor's* effective interval
		// (§5.4.4), not the global block's.
		m.MaxAge = DefaultMaxAge(interval)
	}

	m.FailureThreshold = l.resolveHysteresis(&rm.FailureThreshold, rm, path, m.ID, "failure_threshold", DefaultFailureThreshold)
	m.RecoveryThreshold = l.resolveHysteresis(&rm.RecoveryThreshold, rm, path, m.ID, "recovery_threshold", DefaultRecoveryThreshold)

	if present(&rm.RichMetadata) {
		m.RichMetadata = l.resolveRichMetadata(&rm.RichMetadata, ref(rm.src, path+".rich_metadata", m.ID, "rich_metadata"))
	}

	if m.Type == MonitorTypePush {
		// §5.2: the endpoint puts the id in one URL path segment, so only a
		// push monitor is restricted to URL-safe characters. Existing types
		// keep their unrestricted ids.
		//
		// "." and ".." match the character class but are not usable segments:
		// ServeMux canonicalises dot segments before routing, so /api/v1/push/.
		// is redirected rather than delivered and no monitor could ever receive
		// a heartbeat under that id. Refusing them here means the configuration
		// cannot declare an endpoint that does not exist.
		if m.ID != "" && (!pushIDPattern.MatchString(m.ID) || m.ID == "." || m.ID == "..") {
			l.errAt(ErrMonitorPushBadID, ref(rm.src, path+".id", m.ID, "id"),
				"push monitor id %q must be one URL-safe path segment matching %s; it is the /api/v1/push/{id} route segment (§5.2)",
				m.ID, pushIDPattern.String())
		}
	}

	switch m.Type {
	case MonitorTypeHTTP:
		m.HTTP = l.resolveHTTP(rm, m, path)
	case MonitorTypeTCP:
		m.TCP = l.resolveTCP(rm, m, path)
	case MonitorTypeICMP:
		m.ICMP = l.resolveICMP(rm, m, path)
	case MonitorTypeDNS:
		m.DNS = l.resolveDNS(rm, m, path)
	case MonitorTypeTLS:
		m.TLS = l.resolveTLS(rm, m, path)
	case MonitorTypeScript:
		m.Script = l.resolveScript(rm, m, path)
	case MonitorTypePush:
		m.Push = l.resolvePush(rm, m, path)
	default:
		if rm.Type == "" {
			l.errAt(ErrMonitorUnknownType, ref(rm.src, path+".type", m.ID, "type"),
				"monitor type is required; supported types are http, tcp, icmp, dns, tls, script and push (§5.2)")
		} else {
			l.errAt(ErrMonitorUnknownType, ref(rm.src, path+".type", m.ID, "type"),
				"unknown monitor type %q; supported types are http, tcp, icmp, dns, tls, script and push (§5.2)", rm.Type)
		}
	}

	// Outbound source address. The effective value is resolved here, so the
	// engine and the probe receive a plain canonical string on the monitor and
	// never re-parse configuration. A monitor's own key overrides the global
	// default; script and push monitors dial no source and are always empty.
	switch m.Type {
	case MonitorTypeScript, MonitorTypePush:
		m.SourceAddress = ""
		if rm.SourceAddress != "" {
			l.errAt(sourceAddressUnsupportedMonitorID, ref(rm.src, path+".source_address", m.ID, "source_address"),
				"%s", ErrSourceAddressUnsupported)
		}
	default:
		m.SourceAddress = l.globalSource
		if rm.SourceAddress != "" {
			m.SourceAddress = l.monitorSourceAddress(rm.SourceAddress,
				ref(rm.src, path+".source_address", m.ID, "source_address"))
		}
	}
	// The first effective source address locates the environmental
	// loopback-resolver warning; any non-loopback one arms it. The global key
	// wins the location because it is the single value webhook delivery binds
	// too, and because resolveRisu records it first.
	if rm.SourceAddress != "" && m.SourceAddress != "" {
		l.noteSourceBinding(ref(rm.src, path+".source_address", m.ID, "source_address"), m.SourceAddress)
	}

	// A dns monitor binds its query socket with dig's -b option, which cannot
	// carry an IPv6 zone. The effective source may be the monitor's own or the
	// inherited global default, so both are refused at load time; the
	// diagnostic points at whichever value the operator wrote. Every other
	// type accepts a scoped source: Go sockets validate the zone at dial time
	// and ping receives the scoped spelling.
	if m.Type == MonitorTypeDNS {
		if src, err := netguard.ParseSource(m.SourceAddress); err == nil && src != nil && src.Zone != "" {
			if rm.SourceAddress != "" {
				l.errAt(ErrMonitorSourceAddressZone, ref(rm.src, path+".source_address", m.ID, "source_address"),
					"%s", ErrSourceAddressZoneUnsupported)
			} else if !l.globalSourceZoneReported {
				l.globalSourceZoneReported = true
				l.errAt(ErrRisuOutboundSourceAddressZone, l.globalSourceRef,
					"%s", ErrSourceAddressZoneUnsupported)
			}
		}
	}

	// §5.1/§5.5: a rich-metadata extractor must match the monitor type. csv is
	// rejected for every type: its contract is not defined, so accepting it
	// would record nothing. json is the generic body/stdout extractor and runs
	// only for http and script. resolvePush reports the type-specific kinds on
	// a push monitor, so richMetadataMatchesType leaves that combination to it.
	switch {
	case m.RichMetadata == RichMetadataCSV:
		l.errAt(ErrMonitorRichMetadataCSVUnsupported, ref(rm.src, path+".rich_metadata", m.ID, "rich_metadata"),
			"rich_metadata: csv is not supported: it has no defined extractor contract. Use json for an http or script monitor, or the type-specific icmp, dns and tls extractors (§5.1, §5.5)")
	case m.RichMetadata == RichMetadataJSON && m.Type != MonitorTypeHTTP && m.Type != MonitorTypeScript:
		l.errAt(ErrMonitorRichMetadataUnsupported, ref(rm.src, path+".rich_metadata", m.ID, "rich_metadata"),
			"rich_metadata %q requires an http or script monitor: those are the types whose response body or stdout it can parse (§5.1, §5.5)",
			m.RichMetadata)
	case !richMetadataMatchesType(m.Type, m.RichMetadata):
		l.errAt(ErrMonitorRichMetadataUnsupported, ref(rm.src, path+".rich_metadata", m.ID, "rich_metadata"),
			"rich_metadata %q is not supported for a %s monitor: its extractor cannot run, so the declaration would record nothing (§5.1, §5.5)",
			m.RichMetadata, m.Type)
	}

	// allow_private only has a meaning where the monitor dials a target, so
	// declaring it on a push or script monitor is a structural error rather
	// than a key the daemon silently ignores: its author would believe a
	// policy is in force that does not apply.
	if m.AllowPrivate && (m.Type == MonitorTypePush || m.Type == MonitorTypeScript) {
		l.errAt(allowPrivateUnsupportedMonitorID, ref(rm.src, path+".allow_private", m.ID, "allow_private"),
			"%s", ErrAllowPrivateUnsupported)
	}

	l.monitorWarnings(rm, m)
	return m
}

// monitorSourceAddress validates a monitor's `source_address` override. Like the
// global default it is an IP literal (optionally with an IPv6 %zone) and ""
// inherits the global value. The message never echoes the configured text.
func (l *loader) monitorSourceAddress(raw string, r fieldRef) string {
	src, err := netguard.ParseSource(raw)
	if err != nil {
		l.errAt(ErrMonitorSourceAddressInvalid, r,
			"source_address must be an IP literal: an IPv4 address, or an IPv6 address with an optional non-empty %%zone free of %%, whitespace and /")
		return ""
	}
	if src == nil {
		return l.globalSource
	}
	return src.String()
}

// resolveHysteresis reads failure_threshold or recovery_threshold, which are
// bounded to 1–10 and default to 1 (§5.4.2). A value outside the range is
// structural: it would make the monitor's state unreadable rather than
// unavailable, which is not a state the model has (§4.3).
func (l *loader) resolveHysteresis(n *yaml.Node, rm *rawMonitor, path, id, key string, fallback int) int {
	if !present(n) {
		return fallback
	}
	r := ref(rm.src, path+"."+key, id, key)
	v, ok := l.integer(n, r, key)
	if !ok {
		return fallback
	}
	if v < MinThreshold || v > MaxThreshold {
		l.errAt(ErrThresholdOutOfBounds, r, "%s must be between %d and %d, got %d (§5.4.2)", key, MinThreshold, MaxThreshold, v)
		return fallback
	}
	return v
}

// resolveRichMetadata reads the rich-metadata declaration (§5.1). The spec
// enumerates the supported kinds; an unknown one is rejected rather than
// ignored, because a declaration the daemon silently drops is a configuration
// whose author believes extraction is happening when it is not (§5.5).
func (l *loader) resolveRichMetadata(n *yaml.Node, r fieldRef) RichMetadata {
	text, ok := scalarText(n)
	if !ok {
		l.errAt(ErrInvalidValue, r, "rich_metadata must be false, json, icmp, dns or tls, got %s", nodeShape(n))
		return RichMetadataOff
	}
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "", "false", "off", "none":
		return RichMetadataOff
	case string(RichMetadataCSV):
		return RichMetadataCSV
	case string(RichMetadataJSON):
		return RichMetadataJSON
	case string(RichMetadataICMP):
		return RichMetadataICMP
	case string(RichMetadataDNS):
		return RichMetadataDNS
	case string(RichMetadataTLS):
		return RichMetadataTLS
	default:
		l.errAt(ErrInvalidValue, r, "unknown rich_metadata %q; supported values are false (the default), json, icmp, dns and tls. csv is not supported (§5.1)", text)
		return RichMetadataOff
	}
}

// resolveHTTP resolves an http monitor (§5.2).
func (l *loader) resolveHTTP(rm *rawMonitor, m *Monitor, path string) *HTTP {
	h := &HTTP{
		Method:          rm.Method,
		URL:             rm.URL,
		Headers:         rm.Headers,
		Body:            rm.Body,
		ExpectBody:      rm.ExpectBody,
		FollowRedirects: true,
		MaxRedirects:    DefaultMaxRedirects,
	}
	if h.Method == "" {
		h.Method = "GET"
	}
	if h.URL == "" {
		l.errAt(ErrInvalidValue, ref(rm.src, path+".url", m.ID, "url"), "an http monitor requires url (§5.2)")
	} else if reason, ok := validateHTTPMonitorURL(h.URL); !ok {
		// The reason is a fixed phrase: the url is never echoed here (§14.2).
		l.errAt(ErrMonitorHTTPURLInvalid, ref(rm.src, path+".url", m.ID, "url"),
			"invalid url: %s; an http monitor requires an absolute http or https URL with a host (§5.2)",
			reason)
	}
	if !httpMethodPattern.MatchString(h.Method) {
		l.errAt(ErrMonitorHTTPMethodInvalid, ref(rm.src, path+".method", m.ID, "method"),
			"invalid method %q: a request method is a non-empty RFC 7230 token, for example GET, POST or PROPFIND (§5.2)",
			h.Method)
	}

	// Header names and values are checked here because the transport rejects
	// them at request time. A typo would otherwise turn into a runtime failure
	// on every probe instead of a structural error at load (§4.3).
	headerNames := make([]string, 0, len(h.Headers))
	for name := range h.Headers {
		headerNames = append(headerNames, name)
	}
	sort.Strings(headerNames) // deterministic diagnostic order
	seenHeaders := make(map[string]string, len(headerNames))
	for _, name := range headerNames {
		r := ref(rm.src, path+".headers."+name, m.ID, "headers")
		if !validHeaderName(name) {
			l.errAt(ErrInvalidValue, r,
				"invalid header name %q: a header name is a non-empty RFC 7230 token (§5.2)", name)
			continue
		}
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if prev, dup := seenHeaders[canonical]; dup {
			l.errAt(ErrInvalidValue, r,
				"duplicate header %q (conflicts with %q): HTTP header names are case-insensitive (§5.2)", name, prev)
			continue
		}
		seenHeaders[canonical] = name
		val := h.Headers[name]
		if !validHeaderValue(val) {
			l.errAt(ErrInvalidValue, r,
				"invalid value for header %q: a header value must not contain CR, LF, other control bytes or DEL (§5.2)", name)
			continue
		}
		if canonical == "Host" && val != "" && !netguard.ValidHostHeader(val) {
			l.errAt(ErrInvalidValue, r,
				"invalid value for header %q: Host must be an ASCII host (or bracketed IPv6 literal) with an optional port in 1–65535 (§5.2)", name)
		}
	}

	h.ExpectStatus = l.resolveHTTPExpectStatus(&rm.ExpectStatus, ref(rm.src, path+".expect_status", m.ID, "expect_status"))

	if rm.ExpectBodyRegex != "" {
		re, err := regexp.Compile(rm.ExpectBodyRegex)
		if err != nil {
			// The diagnostic names the field, never the pattern: a pattern can
			// itself carry a credential, and regexp's own error text quotes it.
			l.errAt(ErrMonitorHTTPBodyRegexInvalid, ref(rm.src, path+".expect_body_regex", m.ID, "expect_body_regex"),
				"expect_body_regex is not a valid regular expression; use an RE2 pattern such as \"ok:\\s+\\d+\" (§5.2)")
		} else {
			h.ExpectBodyRegex = re
		}
	}

	if rm.FollowRedirects != nil {
		h.FollowRedirects = *rm.FollowRedirects
	}

	if present(&rm.MaxRedirects) {
		r := ref(rm.src, path+".max_redirects", m.ID, "max_redirects")
		if v, ok := l.boundedInt(&rm.MaxRedirects, r, "max_redirects", 0, MaxRedirectsLimit, ErrMonitorHTTPMaxRedirectsOutOfRange, "§5.2"); ok {
			h.MaxRedirects = v
		}
	}
	return h
}

// resolveHTTPExpectStatus parses the expect_status list. Each entry is either a
// status code or a "lo-hi" range with inclusive endpoints in 100–599 and
// lo <= hi. A range is kept as a range rather than expanded, so the resolved
// configuration stays small and the diagnostic can name the endpoint that is
// wrong. Any malformed entry rejects the configuration: silently dropping one
// would leave a monitor asserting less than its author wrote (§5.2).
func (l *loader) resolveHTTPExpectStatus(n *yaml.Node, r fieldRef) []Range {
	if !present(n) {
		return nil
	}
	n = docRoot(n)
	if n.Kind != yaml.SequenceNode {
		l.errAt(ErrMonitorHTTPExpectStatusInvalid, r,
			"expect_status must be a list of status codes or \"lo-hi\" ranges, got %s (§5.2)", nodeShape(n))
		return nil
	}
	out := make([]Range, 0, len(n.Content))
	for _, item := range n.Content {
		rng, ok := parseHTTPStatusRange(item)
		if !ok {
			l.errAt(ErrMonitorHTTPExpectStatusInvalid, r,
				"each expect_status entry must be an integer or a \"lo-hi\" range with endpoints in %d–%d and lo <= hi (§5.2)",
				MinHTTPStatus, MaxHTTPStatus)
			return nil
		}
		out = append(out, rng)
	}
	return out
}

// parseHTTPStatusRange parses one expect_status entry: an ASCII integer code,
// or "lo-hi" with ASCII digits on both sides and exactly one dash.
func parseHTTPStatusRange(n *yaml.Node) (Range, bool) {
	if n == nil || n.Kind != yaml.ScalarNode {
		return Range{}, false
	}
	text := n.Value
	if isASCIIDigits(text) {
		// The contract spells an entry as either an untagged integer code or a
		// "lo-hi" string. A quoted scalar such as "200" is a string, so it is
		// rejected rather than read as the code 200 (§5.2).
		if n.ShortTag() != "!!int" {
			return Range{}, false
		}
		v, err := strconv.Atoi(text)
		if err != nil || v < MinHTTPStatus || v > MaxHTTPStatus {
			return Range{}, false
		}
		return Range{v, v}, true
	}
	lo, hi, ok := strings.Cut(text, "-")
	if !ok || !isASCIIDigits(lo) || !isASCIIDigits(hi) {
		return Range{}, false
	}
	loV, err := strconv.Atoi(lo)
	if err != nil {
		return Range{}, false
	}
	hiV, err := strconv.Atoi(hi)
	if err != nil {
		return Range{}, false
	}
	if loV < MinHTTPStatus || hiV > MaxHTTPStatus || loV > hiV {
		return Range{}, false
	}
	return Range{loV, hiV}, true
}

// isASCIIDigits reports whether s is non-empty and consists only of '0'-'9'.
// strconv accepts signs and other spellings; the configuration contract does
// not (§5.2).
func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// httpMethodPattern is RFC 7230's token production (tchar+). Lowercase stays
// valid: the method is sent exactly as written, and HTTP methods are
// case-sensitive. Digits are tchars too, so extension methods such as M2 are
// accepted.
var httpMethodPattern = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")

// validHeaderName reports whether name is a non-empty RFC 7230 token, the class
// the HTTP transport accepts for a header name. It is the same production as
// httpMethodPattern.
func validHeaderName(name string) bool {
	return httpMethodPattern.MatchString(name)
}

// validHeaderValue reports whether v is a header value the HTTP transport
// accepts: horizontal tab, visible ASCII and obs-text (0x80–0xFF) are allowed;
// CR, LF, the other control bytes and DEL are not. The check is per byte
// because the transport's rule is expressed over bytes, not runes.
func validHeaderValue(v string) bool {
	for i := 0; i < len(v); i++ {
		b := v[i]
		if b == '\t' || (b >= 0x20 && b <= 0x7e) || b >= 0x80 {
			continue
		}
		return false
	}
	return true
}

// validateHTTPMonitorURL accepts the URLs an http check can actually dial: an
// absolute http or https URL with a host. The check would fail at request time
// otherwise, which turns a configuration typo into a monitor outage.
//
// It returns a fixed reason and never the value or url.Parse's error text: a
// configured URL can carry a userinfo password and query or fragment tokens,
// and url.Parse quotes its whole input when it rejects a malformed escape.
// §14.2 redacts exactly those parts in every rendering, so a diagnostic that
// repeated the value would print what the renderer withholds.
func validateHTTPMonitorURL(raw string) (reason string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "the URL cannot be parsed as a URL", false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "the scheme must be http or https", false
	}
	if u.Host == "" || u.Hostname() == "" {
		return "the URL must include a host", false
	}
	return "", true
}

// richMetadataMatchesType reports whether the extractor can produce anything for
// the monitor type. An extractor the type cannot run would silently record no
// metadata, so declaring it is a configuration error rather than a no-op (§5.1,
// §5.5). Off always matches.
//
// csv and json are handled by their own rules: csv is rejected for every type,
// and json is limited to http and script. A push monitor has its own, more
// specific refusal (push.extract is the push equivalent), reported by
// resolvePush, so every kind matches here for push.
func richMetadataMatchesType(t MonitorType, kind RichMetadata) bool {
	switch kind {
	case RichMetadataOff, RichMetadataCSV, RichMetadataJSON:
		return true
	}
	if t == MonitorTypePush {
		return true
	}
	switch t {
	case MonitorTypeICMP:
		return kind == RichMetadataICMP
	case MonitorTypeDNS:
		return kind == RichMetadataDNS
	case MonitorTypeTLS:
		return kind == RichMetadataTLS
	default:
		return false
	}
}

// maxUnixSocketPath is the longest unix-domain socket path Linux accepts: the
// sun_path field is 108 bytes including the terminating NUL (§5.2).
const maxUnixSocketPath = 107

// resolveTCP resolves a tcp monitor (§5.2). A monitor connects either to a
// Target:Port pair or to a unix-domain Socket, never both: the two addressing
// modes are mutually exclusive, so a socket with an explicit target or port is
// an error rather than a silently ignored key. The spec defines no additional
// assertions, so a completed connection is what makes the check healthy.
func (l *loader) resolveTCP(rm *rawMonitor, m *Monitor, path string) *TCP {
	t := &TCP{}
	if rm.Socket != "" {
		t.Socket = l.resolveUnixSocket(rm, m, path)
		if rm.Target != "" {
			l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"),
				"socket and target are mutually exclusive: a tcp monitor connects either to target:port or to a unix socket (§5.2)")
		}
		if rm.Port.Kind != 0 {
			l.errAt(ErrInvalidValue, ref(rm.src, path+".port", m.ID, "port"),
				"socket and port are mutually exclusive: a tcp monitor connects either to target:port or to a unix socket (§5.2)")
		}
		return t
	}

	if rm.Target == "" && rm.Port.Kind == 0 {
		l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"),
			"a tcp monitor requires target and port, or socket (§5.2)")
		return t
	}
	t.Target = rm.Target
	if t.Target == "" {
		l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"), "a tcp monitor requires target (§5.2)")
	}
	if rm.Port.Kind == 0 {
		l.errAt(ErrInvalidValue, ref(rm.src, path+".port", m.ID, "port"), "a tcp monitor requires port (§5.2)")
	} else {
		r := ref(rm.src, path+".port", m.ID, "port")
		if v, ok := l.integer(&rm.Port, r, "port"); ok {
			if v < 1 || v > 65535 {
				l.errAt(ErrInvalidValue, r, "port must be between 1 and 65535, got %d", v)
			}
			t.Port = v
		}
	}
	return t
}

// resolveUnixSocket validates a unix-domain socket path. Abstract sockets are
// rejected: a leading "@" names a socket in the abstract namespace, which has
// no filesystem entry to monitor and is not portable. The path is bounded by
// Linux's sun_path, so a configuration that could never be dialled is rejected
// while it is being loaded rather than turning every check into a config_error.
func (l *loader) resolveUnixSocket(rm *rawMonitor, m *Monitor, path string) string {
	r := ref(rm.src, path+".socket", m.ID, "socket")
	switch {
	case strings.HasPrefix(rm.Socket, "@"):
		l.errAt(ErrInvalidValue, r, "socket %q must be a filesystem path: abstract sockets are not supported (§5.2)", rm.Socket)
	case !filepath.IsAbs(rm.Socket):
		l.errAt(ErrInvalidValue, r, "socket %q must be an absolute path (§5.2)", rm.Socket)
	case strings.IndexFunc(rm.Socket, unicode.IsSpace) >= 0:
		l.errAt(ErrInvalidValue, r, "socket %q must not contain whitespace (§5.2)", rm.Socket)
	case strings.ContainsRune(rm.Socket, '\x00'):
		l.errAt(ErrInvalidValue, r, "socket must not contain NUL (§5.2)")
	case len(rm.Socket) > maxUnixSocketPath:
		l.errAt(ErrInvalidValue, r, "socket path is %d bytes; the maximum is %d (§5.2)", len(rm.Socket), maxUnixSocketPath)
	default:
		return rm.Socket
	}
	return ""
}

// resolveICMP resolves an icmp monitor (§5.2). A target beginning with "-"
// would be read by ping as an option rather than as the host to probe, so it is
// rejected here rather than passed through (R1 §4.9); the runtime trim and
// emptiness rule stays in check.ICMP.
func (l *loader) resolveICMP(rm *rawMonitor, m *Monitor, path string) *ICMP {
	c := &ICMP{Dialect: rm.ICMPDialect}
	target := strings.TrimSpace(rm.Target)
	switch {
	case target == "":
		if rm.Target == "" {
			l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"), "an icmp monitor requires target (§5.2)")
		} else {
			l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"),
				"target must not be empty or whitespace-only (§5.2)")
		}
	case strings.HasPrefix(target, "-"):
		l.errAt(monitorICMPTargetDashID, ref(rm.src, path+".target", m.ID, "target"),
			"%s", ErrMonitorICMPTargetDash)
	default:
		c.Target = target
	}
	if present(&rm.Count) {
		r := ref(rm.src, path+".count", m.ID, "count")
		if v, ok := l.boundedInt(&rm.Count, r, "count", MinICMPCount, MaxICMPCount, ErrMonitorICMPCountOutOfRange, "§5.2"); ok {
			c.Count = v
		}
	}
	return c
}

// resolveDNS resolves a dns monitor (§5.2): the target is required, the
// record type and response code are normalized to uppercase, and min_answers
// is bounded to a non-negative count. Options that would be read by `dig` as a
// flag (`-x`) or an option (`+trace`) or a batch directive (`@server`) are
// rejected rather than passed through as a resolver.
func (l *loader) resolveDNS(rm *rawMonitor, m *Monitor, path string) *DNS {
	d := &DNS{
		RecordType:    DefaultDNSRecordType,
		ExpectRCode:   DefaultDNSExpectRCode,
		ExpectAnswers: append([]string(nil), rm.ExpectAnswers...),
		MinAnswers:    DefaultDNSMinAnswers,
	}
	// The target is a name to resolve, not an argument: a leading "-", "+" or
	// "@" would make dig read it as an option (+trace walks from the roots) or
	// a server, and whitespace would split a single argument into several.
	target := strings.TrimSpace(rm.Target)
	switch {
	case target == "":
		if rm.Target == "" {
			l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"), "a dns monitor requires target (§5.2)")
		} else {
			l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"),
				"target must not be empty or whitespace-only (§5.2)")
		}
	case strings.IndexFunc(target, unicode.IsSpace) >= 0:
		l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"),
			"target must not contain whitespace, got %q (§5.2)", rm.Target)
	case strings.HasPrefix(target, "-") || strings.HasPrefix(target, "@") || strings.HasPrefix(target, "+"):
		l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"),
			"target must not start with %q: it is a name to resolve, not a dig option or server, got %q (§5.2)",
			target[:1], rm.Target)
	default:
		d.Target = target
	}
	if rm.RecordType != "" {
		r := ref(rm.src, path+".record_type", m.ID, "record_type")
		if !dnsRecordTypePattern.MatchString(rm.RecordType) {
			l.errAt(ErrInvalidValue, r,
				"record_type must start with a letter and contain only letters and digits, got %q (§5.2)", rm.RecordType)
		} else {
			d.RecordType = strings.ToUpper(rm.RecordType)
		}
	}
	if rm.Server != "" {
		r := ref(rm.src, path+".server", m.ID, "server")
		server := strings.TrimSpace(rm.Server)
		switch {
		case server == "":
			l.errAt(ErrInvalidValue, r, "server must not be empty when it is set (§5.2)")
		case strings.IndexFunc(server, unicode.IsSpace) >= 0:
			l.errAt(ErrInvalidValue, r, "server must not contain whitespace, got %q (§5.2)", rm.Server)
		case strings.HasPrefix(server, "-") || strings.HasPrefix(server, "@") || strings.HasPrefix(server, "+"):
			l.errAt(ErrInvalidValue, r,
				"server must not start with %q: it is a resolver, not a dig option, got %q (§5.2)", server[:1], rm.Server)
		default:
			d.Server = server
		}
	}
	if rm.ExpectRCode != "" {
		r := ref(rm.src, path+".expect_rcode", m.ID, "expect_rcode")
		if !dnsRCodePattern.MatchString(rm.ExpectRCode) {
			l.errAt(ErrInvalidValue, r, "expect_rcode must contain only letters and digits, got %q (§5.2)", rm.ExpectRCode)
		} else {
			d.ExpectRCode = strings.ToUpper(rm.ExpectRCode)
		}
	}
	for _, answer := range rm.ExpectAnswers {
		if strings.TrimSpace(answer) == "" {
			l.errAt(ErrInvalidValue, ref(rm.src, path+".expect_answers", m.ID, "expect_answers"),
				"expect_answers entries must not be empty (§5.2)")
			break
		}
	}
	if present(&rm.MinAnswers) {
		r := ref(rm.src, path+".min_answers", m.ID, "min_answers")
		if v, ok := l.integer(&rm.MinAnswers, r, "min_answers"); ok {
			if v < 0 || v > MaxDNSAnswers {
				l.errAt(ErrInvalidValue, r, "min_answers must be between 0 and %d, got %d (§5.2)", MaxDNSAnswers, v)
			} else {
				d.MinAnswers = v
			}
		}
	}
	return d
}

// resolveTLS resolves a tls monitor (§5.2): the target is a hostname or IP with
// no scheme, path or port of its own, port defaults to 443, server_name is an
// optional SNI/verification name (defaulting to the target, empty for an IPv6
// literal), and min_days is the remaining-lifetime threshold. The check runs in
// process, so there is no external dependency to warn about.
func (l *loader) resolveTLS(rm *rawMonitor, m *Monitor, path string) *TLS {
	t := &TLS{Port: DefaultTLSPort, MinDays: DefaultTLSMinDays}

	// The target is a hostname or IP, not a URL: a scheme, path or port would
	// be silently reinterpreted by a dialer, and a leading "-" or "@" is a
	// fragment of a command line rather than an address. A colon is accepted
	// only as part of an IPv6 literal, which check.parseTCPTarget also allows.
	target := strings.TrimSpace(rm.Target)
	switch {
	case target == "":
		if rm.Target == "" {
			l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"), "a tls monitor requires target (§5.2)")
		} else {
			l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"),
				"target must not be empty or whitespace-only (§5.2)")
		}
	case strings.IndexFunc(target, unicode.IsSpace) >= 0:
		l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"),
			"target must not contain whitespace (§5.2)")
	case strings.ContainsAny(target, "/\\"):
		l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"),
			"target must be a hostname or IP without a scheme, path or backslash (§5.2)")
	case strings.HasPrefix(target, "-") || strings.HasPrefix(target, "@"):
		l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"),
			"target must not start with '-' or '@': it is a hostname or IP, not an option (§5.2)")
	default:
		if host, ok := normalizeTLSTarget(target); ok {
			t.Target = host
		} else {
			l.errAt(ErrInvalidValue, ref(rm.src, path+".target", m.ID, "target"),
				"target must be a hostname or IP without a scheme, path or port (§5.2)")
		}
	}

	// server_name defaults to the target: without an override, the certificate
	// is verified against the name that was dialled. An IPv6 literal stays
	// empty instead: the checker derives its verification name from Target
	// itself, and rejects a colon in an explicit server_name.
	t.ServerName = t.Target
	if strings.Contains(t.Target, ":") {
		t.ServerName = ""
	}
	if rm.ServerName != "" {
		r := ref(rm.src, path+".server_name", m.ID, "server_name")
		serverName := strings.TrimSpace(rm.ServerName)
		switch {
		case serverName == "":
			l.errAt(ErrInvalidValue, r, "server_name must not be empty when it is set (§5.2)")
		case strings.IndexFunc(serverName, unicode.IsSpace) >= 0:
			l.errAt(ErrInvalidValue, r, "server_name must not contain whitespace (§5.2)")
		case strings.ContainsAny(serverName, "/:"):
			l.errAt(ErrInvalidValue, r,
				"server_name must be a hostname without a scheme, path or port (§5.2)")
		case strings.HasPrefix(serverName, "-"):
			l.errAt(ErrInvalidValue, r,
				"server_name must not start with '-': it is a hostname (§5.2)")
		case len(serverName) > MaxTLSServerNameLength:
			l.errAt(ErrInvalidValue, r, "server_name is %d bytes; the maximum is %d (§5.2)",
				len(serverName), MaxTLSServerNameLength)
		default:
			t.ServerName = serverName
		}
	}

	if present(&rm.Port) {
		r := ref(rm.src, path+".port", m.ID, "port")
		if v, ok := l.integer(&rm.Port, r, "port"); ok {
			if v < 1 || v > 65535 {
				l.errAt(ErrInvalidValue, r, "port must be between 1 and 65535, got %d", v)
			} else {
				t.Port = v
			}
		}
	}

	if present(&rm.MinDays) {
		r := ref(rm.src, path+".min_days", m.ID, "min_days")
		if v, ok := l.integer(&rm.MinDays, r, "min_days"); ok {
			if v < 0 || v > MaxTLSMinDays {
				l.errAt(ErrInvalidValue, r, "min_days must be between 0 and %d, got %d (§5.2)", MaxTLSMinDays, v)
			} else {
				t.MinDays = v
			}
		}
	}
	return t
}

// normalizeTLSTarget returns the dialable host for a tls target. A bracketed
// IPv6 literal loses its brackets, because net.JoinHostPort adds them back. A
// colon is accepted only as part of a valid IPv6 address, so a host:port mix-up
// such as "example.com:443" is a configuration fault rather than a dial
// failure. The rules mirror check.parseTCPTarget, so both layers accept exactly
// the same targets.
func normalizeTLSTarget(target string) (string, bool) {
	host := target
	if strings.HasPrefix(host, "[") || strings.HasSuffix(host, "]") {
		if !strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]") {
			return "", false
		}
		host = host[1 : len(host)-1]
		if host == "" {
			return "", false
		}
	}
	if strings.ContainsAny(host, "[]") {
		return "", false
	}
	if strings.Contains(host, ":") {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() {
			return "", false
		}
	}
	return host, true
}

// resolveScript resolves a script monitor (§5.2, §5.3). The command is an
// executable and the arguments are an array: §5.3 forbids shell interpretation,
// so there is nothing to parse here.
func (l *loader) resolveScript(rm *rawMonitor, m *Monitor, path string) *Script {
	s := &Script{Command: rm.Command, Args: rm.Args}
	if s.Command == "" {
		l.errAt(ErrInvalidValue, ref(rm.src, path+".command", m.ID, "command"), "a script monitor requires command (§5.2)")
	}
	return s
}

// pushIDPattern is the §5.2 rule for push monitor ids: one URL-safe path
// segment, because the id is the /api/v1/push/{id} route segment. It is applied
// to push monitors only; other monitor types keep unrestricted ids.
var pushIDPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

// DNS validation patterns (§5.2): a record type starts with a letter and holds
// only alphanumerics, and a response code is alphanumeric. Both are normalized
// to uppercase after validation.
var (
	dnsRecordTypePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)
	dnsRCodePattern      = regexp.MustCompile(`^[A-Za-z0-9]+$`)
)

// resolvePush resolves a push monitor (§5.2): a required `push:` block holding
// exactly one token source and the opt-in extraction list.
func (l *loader) resolvePush(rm *rawMonitor, m *Monitor, path string) *Push {
	if rm.Push == nil {
		l.errAt(ErrMonitorPushMissingBlock, ref(rm.src, path+".push", m.ID, "push"),
			"a push monitor requires a push block with exactly one token source (§5.2)")
		return nil
	}

	p := &Push{Extract: normalizePushExtract(rm.Push.Extract)}
	p.Token.Name = m.ID
	// Reuse the access-secret resolver rather than forking it: the three
	// sources, their diagnostics and the redaction rules are identical (§11.1).
	l.resolveSecret(&p.Token, &rawToken{
		Token:     rm.Push.Token,
		TokenFile: rm.Push.TokenFile,
		TokenEnv:  rm.Push.TokenEnv,
		src:       rm.Push.src,
	}, path+".push")

	if p.Token.Secret != "" && utf8.RuneCountInString(p.Token.Secret) < MinPushTokenLength {
		key := pushTokenKey(p.Token.Source)
		l.errAt(ErrMonitorPushShortToken, ref(rm.Push.src, path+".push."+key, m.ID, key),
			"push token is %d characters; it must be at least %d so the public ingest endpoint cannot be brute-forced (§5.2)",
			utf8.RuneCountInString(p.Token.Secret), MinPushTokenLength)
	}

	// §5.2: push.extract is the push equivalent of rich metadata, so declaring
	// the rich-metadata kinds too would be two mechanisms for one job. csv and
	// json are excluded because their own rules report a more specific
	// diagnostic: csv is rejected for every type, and json is limited to http
	// and script.
	if m.RichMetadata != RichMetadataOff && m.RichMetadata != RichMetadataJSON && m.RichMetadata != RichMetadataCSV {
		l.errAt(ErrMonitorPushRichMetadata, ref(rm.src, path+".rich_metadata", m.ID, "rich_metadata"),
			"rich_metadata must be false for a push monitor: push.extract is the push equivalent (§5.2)")
	}

	// A deadline shorter than one heartbeat period would expire before the next
	// expected report could arrive (§5.4.4). Zero is the "staleness off"
	// sentinel for active probes and is explicitly forbidden for push.
	if m.MaxAge < m.Interval {
		if m.MaxAge == 0 {
			l.errAt(ErrMonitorPushMaxAgeZero, ref(rm.src, path+".max_age", m.ID, "max_age"),
				"max_age: 0 is not allowed on a push monitor: the deadline is the whole point of a push monitor (§5.4.4)")
		} else {
			l.errAt(ErrMonitorPushMaxAgeBelowInterval, ref(rm.src, path+".max_age", m.ID, "max_age"),
				"max_age %s is below interval %s for a push monitor, so its deadline would expire inside one heartbeat period (§5.4.4)",
				m.MaxAge, m.Interval)
		}
	}

	extractRef := ref(rm.Push.src, path+".push.extract", m.ID, "extract")
	for _, key := range p.Extract {
		if key == "" {
			l.errAt(ErrMonitorPushExtractInvalid, extractRef,
				"push.extract must not contain an empty key: name a report key or omit the list to record nothing (§5.2)")
			break
		}
	}
	if len(p.Extract) > 1 && slices.Contains(p.Extract, "*") {
		l.errAt(ErrMonitorPushExtractInvalid, extractRef,
			"push.extract: %q means every key and cannot be combined with named keys; list only * to capture all extras (§5.2)", "*")
	}
	return p
}

// normalizePushExtract copies the configured list so the resolved Push does not
// share the raw tree's backing array. An absent list and an explicit empty list
// both mean "record nothing" (§5.2).
func normalizePushExtract(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	return append([]string(nil), keys...)
}

// pushTokenKey names the source key a resolved push token came from, so a
// length diagnostic points at the field the operator wrote.
func pushTokenKey(source SecretSource) string {
	switch source {
	case SecretSourceFile:
		return "token_file"
	case SecretSourceEnv:
		return "token_env"
	default:
		return "token"
	}
}

// monitorWarnings records the environmental warnings a monitor produces: the
// staleness pair (§5.4.4) and the dependency checks (§4.2 step 5, §5.2).
//
// None of these reject the configuration: a missing executable in particular is
// environmental, and reporting it as an error would let one broken script path
// block the reload of every other monitor (§4.2).
func (l *loader) monitorWarnings(rm *rawMonitor, m *Monitor) {
	at := itemRef(rm.src, monitorPath(m.Index), m.ID)

	if m.MaxAge > 0 {
		// max_age: 0 disables staleness and is not a warning (§5.4.2).
		//
		// The "expires before the check completes" premise only exists for an
		// active probe. A push monitor's deadline is not an in-flight check, so
		// max_age == interval is valid there (§5.4.4).
		if m.Type != MonitorTypePush && m.MaxAge < m.Interval+m.Timeout {
			l.warnAt(WarnStaleMaxAgeBelowRuntime, at,
				"max_age %s is below interval %s + timeout %s, so a check can expire before it completes (§5.4.4)",
				m.MaxAge, m.Interval, m.Timeout)
		}
		if m.MaxAge > LongUnknownWindow {
			l.warnAt(WarnStaleLongUnknownWindow, at,
				"max_age %s exceeds 24h: the monitor stays UNKNOWN for long expected windows, and an outage shorter than its interval is not detectable (§5.4.4, §8.3.1)",
				m.MaxAge)
		}
	}

	switch m.Type {
	case MonitorTypeScript:
		if m.Script != nil && m.Script.Command != "" {
			// The message is exactly the shape cli.md renders after the warning
			// id, e.g. "exec.missing_dependency (not executable: /opt/...)".
			if reason, ok := l.executableProblem(m.Script.Command); !ok {
				l.warnAt(WarnExecMissingDependency, at, "%s", reason)
			}
		}
	case MonitorTypePush:
		// A global `defaults.interval` is a deliberate operator setting, not an
		// omission; warn only when neither the monitor nor the defaults block
		// supplies one (§5.2, §5.4.4).
		if !present(&rm.Interval) && !l.defaultIntervalSet {
			l.warnAt(WarnPushIntervalNotSet, at,
				"push monitor has no interval; it inherits %s, so the default heartbeat deadline is %s (§5.2, §5.4.4)",
				m.Interval, m.MaxAge)
		}
	case MonitorTypeICMP:
		_, pingErr := l.lookPath("ping")
		if pingErr != nil {
			// §5.2: `risu config validate` checks for the ping binary and
			// reports its absence as exec.missing_dependency. A host that does
			// not run ICMP checks at all can suppress it durably.
			l.warnAt(WarnExecMissingDependency, at, "not found in PATH: ping")
		}
		if m.RichMetadata == RichMetadataICMP {
			// §5.2 requires a declared dialect and forbids silently parsing the
			// other one. Load time cannot inspect real output — that inspection
			// is Phase 2 — so this is decided from the configuration and the
			// presence of the binary: an unknown or missing declaration, or an
			// absent ping, is what can be established here.
			switch {
			case !KnownPingDialect(m.ICMP.Dialect):
				l.warnAt(WarnICMPUnknownDialect, at,
					"rich_metadata: icmp requires a declared ping dialect (%s or %s), got %q: extraction will not run rather than risk mis-parsing the other dialect (§5.2)",
					DialectIPUtils, DialectBusyBox, m.ICMP.Dialect)
			case pingErr != nil:
				l.warnAt(WarnICMPUnknownDialect, at,
					"the declared ping dialect %q cannot be confirmed because ping is not available on this host (§5.2)", m.ICMP.Dialect)
			}
		}
	case MonitorTypeDNS:
		if _, digErr := l.lookPath("dig"); digErr != nil {
			// The dns check shells out to dig, so its absence is environmental
			// and becomes a config_error DOWN at run time (§4.2, §5.2).
			l.warnAt(WarnExecMissingDependency, at, "not found in PATH: dig")
		}
	}
}

// executableProblem checks that a configured executable can be started (§4.2
// step 5). It returns ok when it can, and otherwise the message cli.md shows:
// "not found in PATH: ping" or "not executable: /opt/risu/checks/nag.sh".
//
// A missing interpreter, a bad shebang or a lost capability is not detectable
// here; those are run-time config_error results (§5.3). This is deliberately a
// warning and never an error (§4.2).
func (l *loader) executableProblem(name string) (string, bool) {
	if strings.ContainsRune(name, os.PathSeparator) {
		// A path, absolute or relative: the spec's examples are absolute
		// script paths (§4.5).
		info, err := os.Stat(name)
		if err != nil {
			return "not found in PATH: " + name, false
		}
		if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			return "not executable: " + name, false
		}
		return "", true
	}
	if _, err := l.lookPath(name); err != nil {
		// exec.LookPath reports ErrPermission when it found a file that is not
		// executable, which is a different operator problem from a missing one.
		if errors.Is(err, fs.ErrPermission) {
			return "not executable: " + name, false
		}
		return "not found in PATH: " + name, false
	}
	return "", true
}

// monitorPath and groupPath render the index-based paths diagnostics use, e.g.
// groups[2].members (cli.md).
func monitorPath(i int) string { return fmt.Sprintf("monitors[%d]", i) }

func groupPath(i int) string { return fmt.Sprintf("groups[%d]", i) }
