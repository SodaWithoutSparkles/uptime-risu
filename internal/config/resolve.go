package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

// resolve turns the merged raw tree into a resolved *Config, recording
// structural errors and environmental warnings as it goes. It keeps going after
// an error wherever it can: `risu config validate` reports every problem it can
// find in one run, not the first one (§19.2), and the counts and warnings of an
// invalid configuration are still reported (cli.md).
func (l *loader) resolve() *Config {
	cfg := &Config{Files: l.files}

	cfg.Risu = l.resolveRisu()
	cfg.Defaults = l.resolveDefaults()
	l.defaults = cfg.Defaults
	cfg.Monitors, cfg.MonitorByID = l.resolveMonitors()
	// The loopback-resolver warning describes the host and the source addresses
	// the configuration actually resolves to, so it runs after the monitors have
	// recorded their effective sources (§4.5).
	l.warnSourceBindingLoopbackResolver()
	cfg.Groups, cfg.GroupByID = l.resolveGroups(cfg.MonitorByID)
	cfg.Notifications = l.resolveNotifications(cfg.MonitorByID, cfg.GroupByID)
	// Access is resolved after monitors and groups: every grant is checked
	// against them (§11.4).
	cfg.Access = l.resolveAccess(cfg.MonitorByID, cfg.GroupByID)
	cfg.Retention = l.resolveRetention()
	cfg.SuppressedWarnings = l.resolveSuppression()
	l.applySuppression(cfg.SuppressedWarnings)
	return cfg
}

// resolveRisu reads the `risu:` block (§4.5). Concurrency,
// script_concurrency, overdue_grace and the two networking timeouts default to
// DefaultConcurrency, DefaultScriptConcurrency, DefaultOverdueGrace,
// DefaultReadTimeout and DefaultIdleTimeout (§3.1, §12.2, §4.5): those keys are
// optional, and a config that omits them is not an error. No other key has a
// spec default, so an omitted one stays zero and the daemon's flag or built-in
// fallback decides.
func (l *loader) resolveRisu() Risu {
	r := Risu{
		Concurrency:       DefaultConcurrency,
		ScriptConcurrency: DefaultScriptConcurrency,
		OverdueGrace:      DefaultOverdueGrace,
		Networking: Networking{
			ReadTimeout: DefaultReadTimeout,
			IdleTimeout: DefaultIdleTimeout,
		},
	}
	raw := l.raw.Risu
	if raw == nil {
		l.globalSource = r.Networking.OutboundSourceAddress
		return r
	}
	if raw.Name != nil {
		r.Name = *raw.Name
	}
	if raw.Listen != nil {
		r.Listen = *raw.Listen
		if r.Listen != "" {
			l.validateListen(r.Listen, raw.keyRef("listen", "risu.listen", ""))
		}
	}
	if raw.DataDir != nil {
		r.DataDir = *raw.DataDir
		if r.DataDir != "" {
			l.validateDataDir(r.DataDir, raw.keyRef("data_dir", "risu.data_dir", ""))
		}
	}
	if raw.Timezone != nil {
		r.Timezone = *raw.Timezone
		if r.Timezone != "" {
			if _, err := time.LoadLocation(r.Timezone); err != nil {
				l.errAt(ErrRisuTimezoneInvalid, raw.keyRef("timezone", "risu.timezone", ""),
					"unknown timezone %q: %v; use a zone from the IANA database such as UTC or Asia/Hong_Kong (§3.1)",
					r.Timezone, err)
			}
		}
	}
	// Both fields are yaml.Node values, so their address is never nil; presence
	// is whether the key was declared, which is what present() tests. An
	// omitted key keeps the default instead of being validated as malformed.
	if present(&raw.Concurrency) {
		if v, ok := l.boundedInt(&raw.Concurrency, refIn(&raw.Concurrency, "risu.concurrency", "", raw.file), "concurrency", MinConcurrency, MaxConcurrency, ErrRisuConcurrencyOutOfRange, "§3.1"); ok {
			r.Concurrency = v
		}
	}
	if present(&raw.ScriptConcurrency) {
		if v, ok := l.positiveInt(&raw.ScriptConcurrency, refIn(&raw.ScriptConcurrency, "risu.script_concurrency", "", raw.file), "script_concurrency"); ok {
			r.ScriptConcurrency = v
		}
	}
	if present(&raw.OverdueGrace) {
		if v, ok := l.overdueGrace(&raw.OverdueGrace, refIn(&raw.OverdueGrace, "risu.overdue_grace", "", raw.file), "overdue_grace"); ok {
			r.OverdueGrace = v
		}
	}
	// Both networking timeouts are yaml.Node values too: an omitted key keeps
	// its default, and only a declared one is validated.
	if nw := raw.Networking; nw != nil {
		if present(&nw.ReadTimeout) {
			if v, ok := l.readTimeout(&nw.ReadTimeout, refIn(&nw.ReadTimeout, "risu.networking.read_timeout", "", raw.file)); ok {
				r.Networking.ReadTimeout = v
			}
		}
		if present(&nw.IdleTimeout) {
			if v, ok := l.boundedDuration(&nw.IdleTimeout, refIn(&nw.IdleTimeout, "risu.networking.idle_timeout", "", raw.file), "idle_timeout", MinIdleTimeout, MaxIdleTimeout, ErrRisuIdleTimeoutOutOfRange, "§4.5"); ok {
				r.Networking.IdleTimeout = v
			}
		}
		if present(&nw.OutboundSourceAddress) {
			l.globalSourceRef = refIn(&nw.OutboundSourceAddress, "risu.networking.outbound_source_address", "", raw.file)
			if text, ok := scalarText(&nw.OutboundSourceAddress); ok {
				r.Networking.OutboundSourceAddress = l.outboundSourceAddress(text,
					refIn(&nw.OutboundSourceAddress, "risu.networking.outbound_source_address", "", raw.file))
			} else {
				l.errAt(ErrInvalidValue, refIn(&nw.OutboundSourceAddress, "risu.networking.outbound_source_address", "", raw.file),
					"outbound_source_address must be an IP literal, got %s", nodeShape(&nw.OutboundSourceAddress))
			}
		}
	}
	l.globalSource = r.Networking.OutboundSourceAddress
	l.noteSourceBinding(l.globalSourceRef, l.globalSource)
	r.CORSOrigins = l.resolveCORSOrigins(raw)
	r.PublicURL = l.resolvePublicURL(raw)
	return r
}

// outboundSourceAddress validates the global source-address default. The value
// is an IP literal, optionally with an IPv6 %zone; "" is the route default. On
// failure it returns "" so the rest of the configuration still resolves — the
// diagnostic already rejects the load — and the message never echoes the
// configured text.
func (l *loader) outboundSourceAddress(raw string, r fieldRef) string {
	src, err := netguard.ParseSource(raw)
	if err != nil {
		l.errAt(ErrRisuOutboundSourceAddressInvalid, r,
			"outbound_source_address must be an IP literal: an IPv4 address, or an IPv6 address with an optional non-empty %%zone free of %%, whitespace and /")
		return ""
	}
	if src == nil {
		return ""
	}
	return src.String()
}

// validateListen checks `risu.listen` as the daemon will use it:
// net.SplitHostPort parses it, the port is numeric and inside 0–65535. The host
// may be empty (":8080" binds every interface; "127.0.0.1:8080" is the usual
// deployment). Port 0 is accepted because it asks the kernel for an ephemeral
// port, which tests and ephemeral hosts use; a real deployment names a fixed
// one.
//
// The upper bound is checked here rather than left to the bind: listenTCP would
// report the same typo, but only after a valid configuration has been accepted.
func (l *loader) validateListen(addr string, r fieldRef) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		l.errAt(ErrRisuListenInvalid, r,
			"listen %q is not a host:port address: %v; use an address such as 127.0.0.1:8080 or :8080 (§3.1)",
			addr, err)
		return
	}
	n, err := strconv.Atoi(port)
	if !allDigits(port) || err != nil || n < 0 || n > 65535 {
		l.errAt(ErrRisuListenInvalid, r,
			"listen %q has port %q; the port must be a number between 0 and 65535 (§3.1)",
			addr, port)
	}
}

// allDigits reports whether s is a non-empty run of ASCII decimal digits. It
// guards the port before Atoi, because Atoi accepts a leading sign and might
// accept spaces in other contexts: "+8080", "-1" and " 8080" are not ports even
// when they parse as an integer. Port 0 remains valid; it asks the kernel for an
// ephemeral port.
func allDigits(s string) bool {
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

// validateDataDir checks `risu.data_dir` against the filesystem without writing
// anything. If the directory exists it must be a directory; if it does not, its
// parent must exist and be a directory. The owner write bit is checked in both
// cases, because that is what the daemon needs to create the directory, the
// database and its WAL files.
//
// A failure is a warning, not an error: the path may be created and mounted
// later in a deployment sequence, and refusing the whole configuration would
// make `risu config validate` unusable on a build host. The daemon still fails
// loudly when it actually cannot create the directory.
func (l *loader) validateDataDir(dir string, r fieldRef) {
	info, err := os.Stat(dir)
	switch {
	case err == nil:
		if !info.IsDir() {
			l.warnAt(WarnDataDirUnwritable, r, "data_dir %q exists but is not a directory", dir)
			return
		}
		if info.Mode().Perm()&0o200 == 0 {
			l.warnAt(WarnDataDirUnwritable, r,
				"data_dir %q is not writable by its owner (mode %04o); the daemon cannot create its database there",
				dir, info.Mode().Perm())
		}
		return
	case !errors.Is(err, fs.ErrNotExist):
		l.warnAt(WarnDataDirUnwritable, r, "data_dir %q cannot be inspected: %v", dir, err)
		return
	}

	parent := filepath.Dir(dir)
	parentInfo, err := os.Stat(parent)
	switch {
	case err != nil:
		l.warnAt(WarnDataDirUnwritable, r,
			"data_dir %q does not exist and its parent %q cannot be inspected: %v", dir, parent, err)
	case !parentInfo.IsDir():
		l.warnAt(WarnDataDirUnwritable, r,
			"data_dir %q does not exist and its parent %q is not a directory", dir, parent)
	case parentInfo.Mode().Perm()&0o200 == 0:
		l.warnAt(WarnDataDirUnwritable, r,
			"data_dir %q does not exist and its parent %q is not writable by its owner (mode %04o); the daemon cannot create the directory",
			dir, parent, parentInfo.Mode().Perm())
	}
}

// resolvePublicURL validates and normalizes `risu.public_url`, the externally
// reachable origin this probe advertises in the snapshot. An omitted key and an
// explicit empty string both mean "not configured": the field is then empty and
// the snapshot omits it.
func (l *loader) resolvePublicURL(raw *rawRisu) string {
	if raw == nil || raw.PublicURL == nil || *raw.PublicURL == "" {
		return ""
	}
	origin, reason, ok := normalizePublicURL(*raw.PublicURL)
	if !ok {
		// The reason is a fixed phrase: the value is never echoed here, because
		// public_url can carry userinfo and a query token (§14.2).
		l.errAt(ErrInvalidValue, raw.keyRef("public_url", "risu.public_url", ""),
			"invalid public_url: %s", reason)
		return ""
	}
	return origin
}

// resolveCORSOrigins validates and normalizes `risu.cors_origins`, the browser
// origins allowed to call the API cross-origin. An omitted key and an explicit
// empty list both resolve to nil: no origins means no CORS headers, so a
// same-origin deployment is unchanged.
func (l *loader) resolveCORSOrigins(raw *rawRisu) []string {
	if raw == nil || raw.CORSOrigins == nil {
		return nil
	}
	r := raw.keyRef("cors_origins", "risu.cors_origins", "")
	seen := make(map[string]bool, len(raw.CORSOrigins))
	out := make([]string, 0, len(raw.CORSOrigins))
	for _, entry := range raw.CORSOrigins {
		origin, reason, ok := normalizeOrigin(entry)
		if !ok {
			// The entry is dropped and the reason is a fixed phrase: an entry
			// can carry userinfo and a query token, so it is never echoed
			// (§4.5, §14.2).
			l.errAt(ErrInvalidValue, r, "invalid cors_origins entry: %s (§4.5)", reason)
			continue
		}
		if seen[origin] {
			// Only a normalized origin reaches here: no userinfo, path or
			// query, so naming it cannot leak a credential.
			l.errAt(ErrInvalidValue, r, "duplicate cors_origins entry %q (normalizes to %q); list each origin once (§4.5)", entry, origin)
			continue
		}
		seen[origin] = true
		out = append(out, origin)
	}
	if len(out) > MaxCORSOrigins {
		l.errAt(ErrInvalidValue, r, "risu.cors_origins lists %d origins; at most %d are allowed (§4.5)", len(out), MaxCORSOrigins)
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// normalizeOrigin validates one `risu.cors_origins` entry and returns its
// canonical form. An origin is a scheme plus a host (and optional port) and
// nothing else: no userinfo, path, query or fragment. Normalization lowercases
// the scheme and host, drops the scheme's default port and strips a trailing
// slash, so two spellings of the same origin compare equal for the duplicate
// check and for the middleware that will match requests against them.
//
// On rejection it returns a fixed reason and ok is false. The reason never
// embeds the entry or a parser error: an entry can carry userinfo and a query
// token, and url.Parse quotes its whole input on a malformed escape, while
// §14.2 withholds exactly those parts from every rendering.
func normalizeOrigin(entry string) (origin, reason string, ok bool) {
	return normalizeAbsoluteOrigin(entry, MaxCORSOriginLength)
}

// normalizePublicURL validates `risu.public_url` with exactly the origin rules:
// an advertised base URL is a scheme-plus-host-plus-port triple, so a path,
// query, fragment, userinfo or wildcard is a configuration error rather than a
// prefix the panel would have to guess how to join. Its reason is fixed for the
// same reason as normalizeOrigin's: public_url can carry a credential.
func normalizePublicURL(entry string) (origin, reason string, ok bool) {
	return normalizeAbsoluteOrigin(entry, MaxPublicURLLength)
}

// normalizeAbsoluteOrigin is the shared validation and canonicalization behind
// both origin-valued settings. limit bounds the raw spelling first and the
// canonical form second.
//
// Every rejection returns a fixed reason that embeds no input: no entry, no
// parsed field (scheme, path) and no url.Parse error text. Lengths are numbers,
// not content, so the over-limit reasons may report them.
func normalizeAbsoluteOrigin(entry string, limit int) (origin, reason string, ok bool) {
	// Bound the raw spelling first: nothing longer than the limit may reach the
	// URL parser, even if normalization would drop a default port or slash and
	// bring the canonical form under the limit.
	if len(entry) > limit {
		return "", fmt.Sprintf("entry is %d characters; the limit is %d", len(entry), limit), false
	}
	// Wildcards are rejected explicitly: a browser CORS origin is never a
	// pattern, and accepting one would silently match nothing or, worse, invite
	// a substring implementation later.
	if strings.Contains(entry, "*") {
		return "", "wildcards are not allowed; list each origin exactly", false
	}
	u, err := url.Parse(entry)
	if err != nil {
		return "", "not a valid URL", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "scheme must be http or https", false
	}
	if u.Opaque != "" {
		return "", "must be an absolute origin, not an opaque URL", false
	}
	if u.User != nil {
		return "", "must not contain user information", false
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", "must include a host", false
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", "must not end with an empty port", false
	}
	if p := u.EscapedPath(); p != "" && p != "/" {
		return "", "must not contain a path", false
	}
	// The raw delimiters are checked as well as the parsed fields: url.Parse
	// records a trailing "?" as ForceQuery but leaves an empty "#" invisible
	// (Fragment and RawFragment are both empty), and both still spell a URL that
	// is not an origin. A literal "?" or "#" is never valid anywhere in an
	// origin, so rejecting the byte is exact.
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(entry, "?") {
		return "", "must not contain a query", false
	}
	if u.Fragment != "" || strings.Contains(entry, "#") {
		return "", "must not contain a fragment", false
	}
	host := strings.ToLower(u.Host)
	if p := u.Port(); (scheme == "http" && p == "80") || (scheme == "https" && p == "443") {
		host = strings.TrimSuffix(host, ":"+p)
	}
	origin = scheme + "://" + host
	if len(origin) > limit {
		return "", fmt.Sprintf("origin is %d characters after normalization; the limit is %d", len(origin), limit), false
	}
	return origin, "", true
}

// resolveDefaults reads the global `defaults:` block and applies the §5.4.2 and
// §5.4.4 fallbacks. It records whether max_age was configured, because an
// omitted max_age is derived per monitor from that monitor's own effective
// interval, not from this block's interval (§5.4.4).
//
// The interval and timeout bounds are enforced here, at their own keys, not only
// when a monitor inherits them: a monitor that sets neither would otherwise
// carry an out-of-range effective value with no diagnostic naming the defaults
// entry that caused it. The identifiers are the monitor-level ones because the
// value is the same value a monitor would have declared (§5.4.2). The ordering
// rule is deferred to the monitors: the defaults block is only rejected when at
// least one active monitor actually inherits both values. A defaults block that
// every active monitor overrides describes no effective runtime, and push
// monitors are exempt from the rule entirely, so neither case may fail here.
func (l *loader) resolveDefaults() Defaults {
	d := Defaults{Interval: DefaultInterval, Timeout: DefaultTimeout}
	if raw := l.raw.Defaults; raw != nil {
		intervalOK, timeoutOK := true, true
		intervalSet, timeoutSet := present(&raw.Interval), present(&raw.Timeout)
		if intervalSet {
			if v, ok := l.boundedDuration(&raw.Interval, refIn(&raw.Interval, "defaults.interval", "", raw.file), "interval", MinInterval, MaxInterval, ErrMonitorIntervalOutOfRange, "§5.4.2"); ok {
				d.Interval = v
				l.defaultIntervalSet = true
			} else {
				intervalOK = false
			}
		}
		if timeoutSet {
			if v, ok := l.boundedDuration(&raw.Timeout, refIn(&raw.Timeout, "defaults.timeout", "", raw.file), "timeout", MinTimeout, MaxTimeout, ErrMonitorTimeoutOutOfRange, "§5.4.2"); ok {
				d.Timeout = v
			} else {
				timeoutOK = false
			}
		}
		if intervalSet && timeoutSet && intervalOK && timeoutOK && d.Timeout > d.Interval && l.defaultsOrderInherited() {
			l.errAt(ErrMonitorTimeoutExceedsInterval, refIn(&raw.Timeout, "defaults.timeout", "", raw.file),
				"timeout %s exceeds interval %s, so every check would still be running when the next one is due; lower timeout or raise interval (§5.4.2)",
				d.Timeout, d.Interval)
			l.defaultsOrderInvalid = true
		}
		if present(&raw.MaxAge) {
			if v, ok := l.maxAgeDuration(&raw.MaxAge, refIn(&raw.MaxAge, "defaults.max_age", "", raw.file), "max_age"); ok {
				d.MaxAge = v
				l.defaultMaxAgeSet = true
			}
		}
	}
	if !l.defaultMaxAgeSet {
		d.MaxAge = DefaultMaxAge(d.Interval)
	}
	return d
}

// defaultsOrderInherited reports whether at least one active monitor inherits
// both defaults-level values, i.e. overrides neither interval nor timeout. The
// defaults-level ordering rule is only about the ordering those monitors would
// actually run with; when every active monitor overrides at least one of the
// two values, the per-monitor merged check reports the effective result instead,
// and push-only configurations never trigger the rule at all (§5.2, §5.4.4).
//
// Presence, not the resolved value, decides who inherits: that is the same test
// the per-monitor suppression uses, so a monitor counted here is exactly one
// that would otherwise repeat the diagnostic at monitors[i].timeout.
//
// A null entry is skipped. `defaults:` is resolved before `monitors:` (§4.2), so
// resolveMonitors has not yet reported `monitors[i] must be a mapping`; this
// scan runs first and must not dereference the entry. A null entry declares no
// monitor and inherits nothing, so it is never a reason to report the
// defaults-level ordering error — the structural error alone rejects the
// configuration.
func (l *loader) defaultsOrderInherited() bool {
	for _, rm := range l.raw.Monitors {
		if rm == nil {
			continue
		}
		// Push monitors have no check, so the ordering rule does not apply to
		// them; an unknown type is not exempt and is checked per monitor.
		if rm.Type == string(MonitorTypePush) || present(&rm.Interval) || present(&rm.Timeout) {
			continue
		}
		return true
	}
	return false
}

// resolveSuppression validates and records `warnings.suppressed` (§4.3).
//
// An identifier that matches no known warning is an error: a suppression that
// suppresses nothing is almost always a typo, and a typo that silently does
// nothing is exactly the kind of durable mistake suppression exists to avoid —
// the operator would believe a warning had been accepted when it will still be
// reported (and, under --strict, still fail the deployment gate).
func (l *loader) resolveSuppression() []string {
	raw := l.raw.Warnings
	if raw == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, id := range raw.Suppressed {
		if !IsKnownWarningID(id) {
			l.errAt(ErrSuppressionUnknownID, fieldRef{path: "warnings.suppressed", node: raw.suppressedNode(id)},
				"unknown warning id %q in warnings.suppressed; known ids are %s", id, strings.Join(WarningIDs(), ", "))
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// applySuppression flags matching warnings as suppressed. It never removes
// them: a suppressed warning stays in Diagnostics.Warnings and in every output
// so that the next operator can see the tradeoff was accepted (§4.3).
func (l *loader) applySuppression(ids []string) {
	if len(ids) == 0 {
		return
	}
	suppressed := make(map[string]bool, len(ids))
	for _, id := range ids {
		suppressed[id] = true
	}
	for i := range l.diags.Warnings {
		if suppressed[l.diags.Warnings[i].ID] {
			l.diags.Warnings[i].Suppressed = true
		}
	}
}

// loopbackResolverMessage is the fixed text of
// WarnSourceBindingLoopbackResolver: what the stub does, what it costs, and the
// two ways to fix the host or the configuration.
const loopbackResolverMessage = "a loopback stub such as systemd-resolved discards queries from a non-loopback source, so hostname checks and webhooks may time out; configure a non-loopback resolver or remove the binding"

// noteSourceBinding records one effective outbound source address for the
// loopback-resolver warning. The first source locates the warning (the global
// default wins because resolveRisu runs first), and any source that is not a
// loopback address arms it: a loopback stub resolver answers loopback-sourced
// queries, so only a non-loopback source is unusable through it (§4.5).
func (l *loader) noteSourceBinding(r fieldRef, source string) {
	if source == "" {
		return
	}
	if !l.sourceBindingSet {
		l.sourceBindingRef = r
		l.sourceBindingSet = true
	}
	if addr, err := netip.ParseAddr(source); err == nil && !addr.IsLoopback() {
		l.sourceBindingNonLoopback = true
	}
}

// warnSourceBindingLoopbackResolver reports a host configuration that makes a
// configured source address unusable for name resolution: the resolver only
// listens on loopback, and a bound non-loopback source sends its queries from a
// non-loopback address, which the stub discards (§4.5).
//
// It is environmental — the configuration still applies — and it is reported
// once, at the first effective source address: the global default when one is
// configured, otherwise the first monitor's own override. Nothing is reported
// when no source is configured, when every effective source is a loopback
// address (the stub answers those), when the resolver file cannot be read or
// holds no nameserver line (the host's resolver is then unknown), or when at
// least one nameserver is not a loopback address.
func (l *loader) warnSourceBindingLoopbackResolver() {
	if !l.sourceBindingNonLoopback {
		return
	}
	nameservers, ok := readNameservers(l.resolvConf)
	if !ok || len(nameservers) == 0 {
		return
	}
	for _, ns := range nameservers {
		if !ns.IsLoopback() {
			return
		}
	}
	// This warning describes the node, not a local resource: NodeLevel lets the
	// API projection omit the monitor id and file, while CLI output keeps them.
	l.warnNodeAt(WarnSourceBindingLoopbackResolver, l.sourceBindingRef, "%s", loopbackResolverMessage)
}

// readNameservers parses the `nameserver` lines of a resolver configuration.
// ok is false when the file cannot be read or a nameserver line does not hold an
// IP address the loader can classify: the host's resolver is then unknown, and
// guessing would either invent a warning or hide one.
func readNameservers(path string) ([]netip.Addr, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var addrs []netip.Addr
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		addr, err := netip.ParseAddr(fields[1])
		if err != nil {
			return nil, false
		}
		addrs = append(addrs, addr)
	}
	return addrs, true
}

// integer reads an integer scalar, rejecting a percentage wherever a count or a
// weight is expected (§6.2). A mapping or sequence in an integer's place is an
// error too, reported as a malformed value rather than as a YAML type failure,
// so that the diagnostic carries this package's path and identifier.
func (l *loader) integer(n *yaml.Node, r fieldRef, what string) (int, bool) {
	text, ok := scalarText(n)
	if !ok {
		l.errAt(ErrInvalidValue, r, "%s must be an integer, got %s", what, nodeShape(n))
		return 0, false
	}
	if hasPercent(text) {
		l.errAt(ErrThresholdPercentage, r,
			"%s must be an absolute count, not a percentage (%q): a percentage needs a denominator, and every choice of denominator changes meaning when a member is disabled (§6.2)",
			what, text)
		return 0, false
	}
	v, ok := atoi(text)
	if !ok {
		l.errAt(ErrInvalidValue, r, "%s must be an integer, got %q", what, text)
		return 0, false
	}
	return v, true
}

// positiveInt is integer plus a "greater than zero" rule, for counts that bound
// concurrency. Callers pass the address of a yaml.Node struct value, so the
// pointer is never nil; whether the key was declared is the caller's question,
// asked with present() before the call. An absent node is therefore not a value
// this function is asked to read.
func (l *loader) positiveInt(n *yaml.Node, r fieldRef, what string) (int, bool) {
	if n == nil {
		return 0, false
	}
	v, ok := l.integer(n, r, what)
	if !ok {
		return 0, false
	}
	if v <= 0 {
		l.errAt(ErrInvalidValue, r, "%s must be greater than zero, got %d", what, v)
		return 0, false
	}
	return v, true
}

// boundedInt is integer plus a closed range. The range is the contract, so it
// gets its own stable identifier rather than reusing config.invalid_value: a
// value that is well-formed but out of range is a different operator mistake
// from a malformed one.
func (l *loader) boundedInt(n *yaml.Node, r fieldRef, what string, min, max int, id, spec string) (int, bool) {
	v, ok := l.integer(n, r, what)
	if !ok {
		return 0, false
	}
	if v < min || v > max {
		l.errAt(id, r, "%s must be between %d and %d, got %d (%s)", what, min, max, v, spec)
		return 0, false
	}
	return v, true
}

// duration reads a duration scalar. A bare integer is seconds, because §5.4.2
// writes the disabled-staleness setting as `max_age: 0`; everything else is a
// Go duration string such as 30s or 48h (§4.5).
func (l *loader) duration(n *yaml.Node, r fieldRef, what string) (time.Duration, bool) {
	text, ok := scalarText(n)
	if !ok {
		l.errAt(ErrInvalidValue, r, "%s must be a duration such as 30s, got %s", what, nodeShape(n))
		return 0, false
	}
	text = strings.TrimSpace(text)
	if v, ok := atoi(text); ok {
		return time.Duration(v) * time.Second, true
	}
	d, err := time.ParseDuration(text)
	if err != nil {
		l.errAt(ErrInvalidValue, r, "%s must be a duration such as 30s, got %q", what, text)
		return 0, false
	}
	return d, true
}

// positiveDuration is duration plus "greater than zero": an interval or a
// timeout of zero would schedule a monitor that either never runs or can never
// finish.
func (l *loader) positiveDuration(n *yaml.Node, r fieldRef, what string) (time.Duration, bool) {
	if n == nil {
		return 0, false
	}
	d, ok := l.duration(n, r, what)
	if !ok {
		return 0, false
	}
	if d <= 0 {
		l.errAt(ErrInvalidValue, r, "%s must be greater than zero", what)
		return 0, false
	}
	return d, true
}

// boundedDuration is positiveDuration plus a closed upper and lower bound. Like
// boundedInt, an in-range value passes untouched; an out-of-range one is
// reported with the key's own identifier and keeps the caller's fallback.
func (l *loader) boundedDuration(n *yaml.Node, r fieldRef, what string, min, max time.Duration, id, spec string) (time.Duration, bool) {
	if n == nil {
		return 0, false
	}
	d, ok := l.duration(n, r, what)
	if !ok {
		return 0, false
	}
	if d < min || d > max {
		l.errAt(id, r, "%s must be between %s and %s, got %s (%s)", what, min, max, d, spec)
		return 0, false
	}
	return d, true
}

// maxAgeDuration is duration plus "not negative". Zero is legal here and means
// staleness is disabled for the monitor (§5.4.2).
func (l *loader) maxAgeDuration(n *yaml.Node, r fieldRef, what string) (time.Duration, bool) {
	if n == nil {
		return 0, false
	}
	d, ok := l.duration(n, r, what)
	if !ok {
		return 0, false
	}
	if d < 0 {
		l.errAt(ErrInvalidValue, r, "%s must not be negative; use 0 to disable staleness (§5.4.2)", what)
		return 0, false
	}
	return d, true
}

// overdueGrace is duration plus the documented 0..MaxOverdueGrace range
// (§12.2). Zero is legal and disables the panel's grace; a negative grace is
// malformed, and a longer one would hide a missed check rather than absorb
// scheduling jitter.
func (l *loader) overdueGrace(n *yaml.Node, r fieldRef, what string) (time.Duration, bool) {
	if n == nil {
		return 0, false
	}
	d, ok := l.duration(n, r, what)
	if !ok {
		return 0, false
	}
	if d < 0 {
		l.errAt(ErrInvalidValue, r, "%s must be between 0 and %s; use 0 to disable the grace (§12.2)", what, MaxOverdueGrace)
		return 0, false
	}
	if d > MaxOverdueGrace {
		l.errAt(ErrInvalidValue, r, "%s must be between 0 and %s, got %s (§12.2)", what, MaxOverdueGrace, d)
		return 0, false
	}
	return d, true
}

// readTimeout is duration plus the documented 10s–10m range for
// `risu.networking.read_timeout` (§4.5). The lower bound is not arbitrary: the
// daemon's ReadHeaderTimeout is fixed at 10s and the read deadline covers the
// headers too, so a shorter read timeout would expire before the headers could
// arrive. That is why the floor is stated in the message rather than left as a
// bare number.
func (l *loader) readTimeout(n *yaml.Node, r fieldRef) (time.Duration, bool) {
	d, ok := l.duration(n, r, "read_timeout")
	if !ok {
		return 0, false
	}
	if d < MinReadTimeout {
		l.errAt(ErrRisuReadTimeoutOutOfRange, r,
			"read_timeout must be between %s and %s, got %s: the lower bound is the daemon's fixed %s ReadHeaderTimeout, so a shorter read timeout would expire before the request headers could arrive (§4.5)",
			MinReadTimeout, MaxReadTimeout, d, ReadHeaderTimeout)
		return 0, false
	}
	if d > MaxReadTimeout {
		l.errAt(ErrRisuReadTimeoutOutOfRange, r,
			"read_timeout must be between %s and %s, got %s (§4.5)", MinReadTimeout, MaxReadTimeout, d)
		return 0, false
	}
	return d, true
}

// nodeShape names a node's kind for a diagnostic message.
//
// An absent key leaves the zero yaml.Node behind (Kind == 0), which has no kind
// and no tag: it is named "nothing" rather than rendered as an untagged "a ".
// The same applies to a nil node.
func nodeShape(n *yaml.Node) string {
	if n == nil || n.Kind == 0 {
		return "nothing"
	}
	switch n.Kind {
	case yaml.MappingNode:
		return "a mapping"
	case yaml.SequenceNode:
		return "a sequence"
	case yaml.AliasNode:
		return "an alias"
	case yaml.ScalarNode:
		if tag := strings.TrimPrefix(n.Tag, "!!"); tag != "" {
			return "a " + tag
		}
		return "a scalar"
	default:
		return "a node"
	}
}
