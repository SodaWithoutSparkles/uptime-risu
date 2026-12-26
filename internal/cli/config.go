package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"gopkg.in/yaml.v3"
)

// redactedValue is what `risu config show` writes wherever the resolved
// configuration holds a secret. It is never derived from the value itself: a
// prefix or a suffix of a credential is still a credential (§11.1, §14.2).
const redactedValue = "<redacted>"

// risuConfigPath implements `risu config path`: the configuration file(s) the
// loader would use, one per line, sorted.
//
// Discovery is exactly `risu config validate`'s and the daemon's
// (env.discoverConfig), and the file list comes from the shared loader
// (config.Load), so a directory merge names every *.yaml/*.yml entry in load
// order — there is no second discovery or file-listing path that could drift
// (D19). Nothing is validated beyond what loading requires, and no daemon is
// contacted.
func risuConfigPath(e env, args []string) int {
	explicit, _, code, ok := configInspectFlags(e, "path", false, args)
	if !ok {
		return code
	}
	path, err := e.discoverConfig(explicit)
	if err != nil {
		// cli.md's configuration-not-found diagnostic: the path is a usage
		// error (2), and the message names the order that was searched.
		fmt.Fprintf(e.stderr, "risu: %v\n", err)
		return ExitUsage
	}

	cfg, diags := config.Load(path, config.Options{})
	if cfg == nil {
		// There is no resolved configuration, so there is no file list either.
		// The loader's diagnostics are the actionable answer; stdout stays
		// clean so a caller can always read it as a path list.
		renderDiagnostics(e.stderr, validateSummary(countsOf(diags.Counts)), diags)
		return ExitUsage
	}
	for _, file := range cfg.Files {
		fmt.Fprintln(e.stdout, file)
	}
	return ExitOK
}

// risuConfigShow implements `risu config show`: the fully resolved
// configuration as YAML, with every secret redacted (§19.2, §16 Phase 6).
//
// The document is built field by field from an explicit view type, never by
// marshalling config's internal structs. That is the guarantee: a new field in
// internal/config cannot appear in this output until it is added here, so a
// credential cannot leak by accident (§11.1, §14.2).
func risuConfigShow(e env, args []string) int {
	explicit, reveal, code, ok := configInspectFlags(e, "show", true, args)
	if !ok {
		return code
	}
	path, err := e.discoverConfig(explicit)
	if err != nil {
		fmt.Fprintf(e.stderr, "risu: %v\n", err)
		return ExitUsage
	}

	cfg, diags := config.Load(path, config.Options{})
	if cfg == nil {
		// A structural error rejects the whole configuration (§4.2), so there is
		// no resolved document to print. The diagnostics are the text form
		// `risu config validate` uses; the exit code is 2 because the command
		// could not render what was asked for.
		renderDiagnostics(e.stdout, validateSummary(countsOf(diags.Counts)), diags)
		return ExitUsage
	}

	if err := renderConfigView(e.stdout, cfg, reveal); err != nil {
		fmt.Fprintf(e.stderr, "risu: render configuration: %v\n", err)
		return ExitFailure
	}
	return ExitOK
}

// configInspectFlags parses the flags `risu config show` and `risu config path`
// share. Both read the same configuration as `risu config validate`, so both
// accept the same --config selector. --reveal is registered only where the
// caller allows it: `path` prints no document, so a flag that selects how to
// render one has no meaning there.
func configInspectFlags(e env, sub string, allowReveal bool, args []string) (string, bool, int, bool) {
	usage := fmt.Sprintf("usage: risu config %s [--config PATH]\n", sub)
	if allowReveal {
		usage = fmt.Sprintf("usage: risu config %s [--config PATH] [--reveal]\n", sub)
	}

	fs := flag.NewFlagSet("risu config "+sub, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(fs.Output(), usage) }

	var (
		configPath string
		reveal     bool
	)
	fs.StringVar(&configPath, "config", "", "configuration file or directory (default: the cli.md discovery order)")
	if allowReveal {
		fs.BoolVar(&reveal, "reveal", false, "print secrets to stdout")
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", false, ExitOK, false
		}
		return "", false, ExitUsage, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(e.stderr, "risu: unexpected argument %q\n%s", fs.Arg(0), usage)
		return "", false, ExitUsage, false
	}
	return configPath, reveal, ExitOK, true
}

// ---------------------------------------------------------------------------
// the rendered document
// ---------------------------------------------------------------------------

// configView is the explicit, redacted shape `risu config show` emits. It is a
// view, not config.Config: only fields named here can ever be printed.
type configView struct {
	Risu          risuView          `yaml:"risu"`
	Defaults      defaultsView      `yaml:"defaults"`
	Monitors      []monitorView     `yaml:"monitors"`
	Groups        []groupView       `yaml:"groups"`
	Notifications notificationsView `yaml:"notifications"`
	Access        accessView        `yaml:"access"`
}

type risuView struct {
	Name              string         `yaml:"name"`
	Listen            string         `yaml:"listen"`
	DataDir           string         `yaml:"data_dir"`
	Concurrency       int            `yaml:"concurrency"`
	ScriptConcurrency int            `yaml:"script_concurrency"`
	Timezone          string         `yaml:"timezone"`
	CORSOrigins       []string       `yaml:"cors_origins"`
	PublicURL         string         `yaml:"public_url"`
	OverdueGrace      string         `yaml:"overdue_grace"`
	Networking        networkingView `yaml:"networking"`
}

// networkingView renders the resolved inbound timeouts as duration strings, like
// the other duration-valued fields, and the outbound source-address default in
// its canonical spelling ("" means the route default).
type networkingView struct {
	ReadTimeout           string `yaml:"read_timeout"`
	IdleTimeout           string `yaml:"idle_timeout"`
	OutboundSourceAddress string `yaml:"outbound_source_address"`
}

type defaultsView struct {
	Interval string `yaml:"interval"`
	Timeout  string `yaml:"timeout"`
	MaxAge   string `yaml:"max_age"`
}

// monitorView carries the common fields, then the block of the monitor's type.
// Only the matching type's fields are populated, so an http monitor never shows
// a target and a tcp monitor never shows a URL.
type monitorView struct {
	ID                string `yaml:"id"`
	Type              string `yaml:"type"`
	Name              string `yaml:"name"`
	Enabled           bool   `yaml:"enabled"`
	Published         bool   `yaml:"published"`
	Interval          string `yaml:"interval"`
	Timeout           string `yaml:"timeout"`
	MaxAge            string `yaml:"max_age"`
	FailureThreshold  int    `yaml:"failure_threshold"`
	RecoveryThreshold int    `yaml:"recovery_threshold"`
	RichMetadata      string `yaml:"rich_metadata"`
	AllowPrivate      bool   `yaml:"allow_private"`
	SourceAddress     string `yaml:"source_address,omitempty"`

	// http.
	URL             string            `yaml:"url,omitempty"`
	ExpectStatus    []any             `yaml:"expect_status,omitempty"`
	ExpectBody      string            `yaml:"expect_body,omitempty"`
	ExpectBodyRegex string            `yaml:"expect_body_regex,omitempty"`
	FollowRedirects *bool             `yaml:"follow_redirects,omitempty"`
	MaxRedirects    *int              `yaml:"max_redirects,omitempty"`
	Headers         map[string]string `yaml:"headers,omitempty"`
	Body            string            `yaml:"body,omitempty"`

	// tcp.
	Socket string `yaml:"socket,omitempty"`

	// tcp and icmp.
	Target string `yaml:"target,omitempty"`
	Port   int    `yaml:"port,omitempty"`
	Count  int    `yaml:"count,omitempty"`

	// icmp.
	Dialect string `yaml:"dialect,omitempty"`

	// dns.
	RecordType    string   `yaml:"record_type,omitempty"`
	Server        string   `yaml:"server,omitempty"`
	ExpectRCode   string   `yaml:"expect_rcode,omitempty"`
	ExpectAnswers []string `yaml:"expect_answers,omitempty"`
	MinAnswers    int      `yaml:"min_answers,omitempty"`

	// tls. Port is shared with tcp; ServerName and MinDays are tls-only.
	// MinDays is a pointer so an explicit `min_days: 0` renders as 0 rather
	// than disappearing while still being omitted for every other type.
	ServerName string `yaml:"server_name,omitempty"`
	MinDays    *int   `yaml:"min_days,omitempty"`

	// script.
	Command string   `yaml:"command,omitempty"`
	Args    []string `yaml:"args,omitempty"`

	// push.
	Push *pushView `yaml:"push,omitempty"`
}

// pushView renders a push monitor's ingest configuration. The token is never a
// field: a literal prints as redactedValue, and a file or environment source
// prints the non-secret path or variable name that was configured, exactly as
// access tokens do (§11.1, §14.2). Under --reveal the resolved secret prints in
// `token` whatever its source.
type pushView struct {
	Source    string   `yaml:"source"`
	Token     string   `yaml:"token,omitempty"`
	TokenFile string   `yaml:"token_file,omitempty"`
	TokenEnv  string   `yaml:"token_env,omitempty"`
	Extract   []string `yaml:"extract,omitempty"`
}

// groupView carries the resolved group fields. TolerateDegraded is a pointer so
// that an omitted budget renders as null and stays distinguishable from an
// explicit 0 (§6.4). For `any`, an omitted value behaves as 0.
type groupView struct {
	ID               string         `yaml:"id"`
	Name             string         `yaml:"name"`
	Enabled          bool           `yaml:"enabled"`
	Published        bool           `yaml:"published"`
	Policy           string         `yaml:"policy"`
	Members          []string       `yaml:"members"`
	QuorumThreshold  int            `yaml:"quorum_threshold"`
	DegradedFloor    int            `yaml:"degraded_floor"`
	TolerateDegraded *int           `yaml:"tolerate_degraded"`
	Weights          map[string]int `yaml:"weights,omitempty"`
	RollUp           bool           `yaml:"roll_up"`
}

type notificationsView struct {
	CoalesceWindow  string            `yaml:"coalesce_window"`
	RateLimit       int               `yaml:"rate_limit"`
	RateLimitWindow string            `yaml:"rate_limit_window"`
	MaxAttempts     int               `yaml:"max_attempts"`
	RetryDelay      string            `yaml:"retry_delay"`
	Incidents       incidentRulesView `yaml:"incidents"`
	Destinations    []destinationView `yaml:"destinations,omitempty"`
}

type incidentRulesView struct {
	Monitors bool `yaml:"monitors"`
	Groups   bool `yaml:"groups"`
	Degraded bool `yaml:"degraded"`
	Unknown  bool `yaml:"unknown"`
}

// destinationView is one resolved notification target. URL is withheld whole
// without --reveal (a provider webhook secret can live in the host, path or
// query) and Token is a secret by definition (§9.2).
type destinationView struct {
	ID           string            `yaml:"id"`
	Type         string            `yaml:"type"`
	URL          string            `yaml:"url,omitempty"`
	Token        string            `yaml:"token,omitempty"`
	Headers      map[string]string `yaml:"headers,omitempty"`
	Body         string            `yaml:"body,omitempty"`
	Command      string            `yaml:"command,omitempty"`
	Args         []string          `yaml:"args,omitempty"`
	Timeout      string            `yaml:"timeout"`
	MaxAttempts  int               `yaml:"max_attempts"`
	RetryDelay   string            `yaml:"retry_delay"`
	AllowPrivate bool              `yaml:"allow_private"`
	Resources    []string          `yaml:"resources,omitempty"`
	Events       []string          `yaml:"events,omitempty"`
}

type accessView struct {
	PublicStatus         bool        `yaml:"public_status"`
	PublicStatusCacheTTL string      `yaml:"public_status_cache_ttl"`
	Tokens               []tokenView `yaml:"tokens,omitempty"`
}

// tokenView names the credential and its source. The secret itself is never a
// separate field: without --reveal a literal `token:` prints as redactedValue
// and a file or environment source prints the non-secret path or variable name
// that was configured. With --reveal the resolved secret is printed in `token`
// whatever its source, alongside the source reference (§11.1).
type tokenView struct {
	Name      string      `yaml:"name"`
	Role      string      `yaml:"role"`
	Source    string      `yaml:"source"`
	Token     string      `yaml:"token,omitempty"`
	TokenFile string      `yaml:"token_file,omitempty"`
	TokenEnv  string      `yaml:"token_env,omitempty"`
	Grants    []grantView `yaml:"grants,omitempty"`
}

type grantView struct {
	// Type is the grant type: group (descending) or resource (one resource).
	Type string `yaml:"type"`
	// Kind is present only on a resource grant; a group grant implies the kind.
	Kind string `yaml:"kind,omitempty"`
	ID   string `yaml:"id"`
}

// renderConfigView writes the document with two-space indentation. Unless reveal
// is set, every value the configuration knows or strongly suspects to be a
// secret is replaced with redactedValue.
func renderConfigView(w io.Writer, cfg *config.Config, reveal bool) error {
	view := configView{
		Risu: risuView{
			Name:              cfg.Risu.Name,
			Listen:            cfg.Risu.Listen,
			DataDir:           cfg.Risu.DataDir,
			Concurrency:       cfg.Risu.Concurrency,
			ScriptConcurrency: cfg.Risu.ScriptConcurrency,
			Timezone:          cfg.Risu.Timezone,
			CORSOrigins:       append([]string{}, cfg.Risu.CORSOrigins...),
			PublicURL:         cfg.Risu.PublicURL,
			OverdueGrace:      cfg.Risu.OverdueGrace.String(),
			Networking: networkingView{
				ReadTimeout:           cfg.Risu.Networking.ReadTimeout.String(),
				IdleTimeout:           cfg.Risu.Networking.IdleTimeout.String(),
				OutboundSourceAddress: cfg.Risu.Networking.OutboundSourceAddress,
			},
		},
		Defaults: defaultsView{
			Interval: cfg.Defaults.Interval.String(),
			Timeout:  cfg.Defaults.Timeout.String(),
			MaxAge:   cfg.Defaults.MaxAge.String(),
		},
		Monitors:      make([]monitorView, 0, len(cfg.Monitors)),
		Groups:        make([]groupView, 0, len(cfg.Groups)),
		Notifications: notificationsViewOf(cfg.Notifications, reveal),
		Access:        accessViewOf(cfg.Access, reveal),
	}
	for _, m := range cfg.Monitors {
		view.Monitors = append(view.Monitors, monitorViewOf(m, reveal))
	}
	for _, g := range cfg.Groups {
		view.Groups = append(view.Groups, groupViewOf(g))
	}

	enc := yaml.NewEncoder(w)
	enc.SetIndent(2)
	if err := enc.Encode(view); err != nil {
		return err
	}
	return enc.Close()
}

func monitorViewOf(m *config.Monitor, reveal bool) monitorView {
	v := monitorView{
		ID:                m.ID,
		Type:              string(m.Type),
		Name:              m.Name,
		Enabled:           m.Enabled,
		Published:         m.Published,
		Interval:          m.Interval.String(),
		Timeout:           m.Timeout.String(),
		MaxAge:            m.MaxAge.String(),
		FailureThreshold:  m.FailureThreshold,
		RecoveryThreshold: m.RecoveryThreshold,
		RichMetadata:      string(m.RichMetadata),
		// The private-target policy is displayed, not redacted: it is not a
		// secret, and an operator must be able to see why a check is refused.
		AllowPrivate: m.AllowPrivate,
		// The effective outbound source address is what the check actually
		// binds, including the inherited global default. Empty is omitted.
		SourceAddress: m.SourceAddress,
	}
	switch {
	case m.HTTP != nil:
		// A monitor URL can carry credentials in its userinfo just like a
		// destination URL, so it gets the same treatment (§5.2, §14.2).
		v.URL = showURL(m.HTTP.URL, reveal)
		v.ExpectStatus = showStatusRanges(m.HTTP.ExpectStatus)
		v.ExpectBody = showSecret(m.HTTP.ExpectBody, reveal)
		if m.HTTP.ExpectBodyRegex != nil {
			v.ExpectBodyRegex = showSecret(m.HTTP.ExpectBodyRegex.String(), reveal)
		}
		follow := m.HTTP.FollowRedirects
		maxRedirects := m.HTTP.MaxRedirects
		v.FollowRedirects = &follow
		v.MaxRedirects = &maxRedirects
		v.Headers = showHeaders(m.HTTP.Headers, reveal)
		// A request body is as likely to carry a credential as a header:
		// a bearer token in JSON or a form login is routine, so the whole body
		// is withheld rather than guessed at (§5.2, §14.2).
		v.Body = showSecret(m.HTTP.Body, reveal)
	case m.TCP != nil:
		v.Socket = m.TCP.Socket
		v.Target = m.TCP.Target
		v.Port = m.TCP.Port
	case m.ICMP != nil:
		v.Target = m.ICMP.Target
		v.Count = m.ICMP.Count
		v.Dialect = m.ICMP.Dialect
	case m.DNS != nil:
		v.Target = m.DNS.Target
		v.RecordType = m.DNS.RecordType
		v.Server = m.DNS.Server
		v.ExpectRCode = m.DNS.ExpectRCode
		v.ExpectAnswers = m.DNS.ExpectAnswers
		v.MinAnswers = m.DNS.MinAnswers
	case m.TLS != nil:
		v.Target = m.TLS.Target
		v.Port = m.TLS.Port
		v.ServerName = m.TLS.ServerName
		v.MinDays = &m.TLS.MinDays
	case m.Script != nil:
		v.Command = m.Script.Command
		// An argument is part of the command line and routinely carries a
		// credential (--password, --token); the argv is withheld as a whole
		// rather than partially redacted (§5.2, §5.3, §14.2).
		v.Args = showSecretList(m.Script.Args, reveal)
	case m.Push != nil:
		// Keyed on block presence, not on Type: a hand-built or partially
		// resolved monitor still renders whatever block it carries.
		pv := &pushView{Source: string(m.Push.Token.Source), Extract: m.Push.Extract}
		switch m.Push.Token.Source {
		case config.SecretSourceLiteral:
			if reveal {
				pv.Token = m.Push.Token.Secret
			} else {
				pv.Token = redactedValue
			}
		case config.SecretSourceFile:
			pv.TokenFile = m.Push.Token.SecretFile
			if reveal {
				pv.Token = m.Push.Token.Secret
			}
		case config.SecretSourceEnv:
			pv.TokenEnv = m.Push.Token.SecretEnv
			if reveal {
				pv.Token = m.Push.Token.Secret
			}
		}
		v.Push = pv
	}
	return v
}

// showStatusRanges renders accepted statuses in the configuration's own
// spelling: a single code as an integer, a range as a "lo-hi" string. []any is
// what the YAML encoder needs to emit both shapes in one list.
func showStatusRanges(ranges []config.Range) []any {
	if len(ranges) == 0 {
		return nil
	}
	out := make([]any, 0, len(ranges))
	for _, r := range ranges {
		if r.Lo == r.Hi {
			out = append(out, r.Lo)
		} else {
			out = append(out, fmt.Sprintf("%d-%d", r.Lo, r.Hi))
		}
	}
	return out
}

func groupViewOf(g *config.Group) groupView {
	v := groupView{
		ID: g.ID,
		// Groups have no display-name field in the configuration schema; the
		// stable id is the only name there is, and it is what consumers show.
		Name:             g.ID,
		Enabled:          g.Enabled,
		Published:        g.Published,
		Policy:           string(g.Policy),
		Members:          make([]string, 0, len(g.Members)),
		QuorumThreshold:  g.QuorumThreshold,
		DegradedFloor:    g.DegradedFloor,
		TolerateDegraded: g.TolerateDegraded,
		Weights:          make(map[string]int, len(g.Members)),
		RollUp:           g.RollUp,
	}
	for _, m := range g.Members {
		v.Members = append(v.Members, m.ID)
		v.Weights[m.ID] = m.Weight
	}
	return v
}

func notificationsViewOf(n *config.Notifications, reveal bool) notificationsView {
	v := notificationsView{
		CoalesceWindow:  n.CoalesceWindow.String(),
		RateLimit:       n.RateLimit,
		RateLimitWindow: n.RateLimitWindow.String(),
		MaxAttempts:     n.MaxAttempts,
		RetryDelay:      n.RetryDelay.String(),
		Incidents: incidentRulesView{
			Monitors: n.Incidents.Monitors,
			Groups:   n.Incidents.Groups,
			Degraded: n.Incidents.Degraded,
			Unknown:  n.Incidents.Unknown,
		},
		Destinations: make([]destinationView, 0, len(n.Destinations)),
	}
	for _, d := range n.Destinations {
		dv := destinationView{
			ID:          d.ID,
			Type:        string(d.Type),
			URL:         showWebhookURL(d.URL, reveal),
			Headers:     showHeaders(d.Headers, reveal),
			Body:        showSecret(d.Body, reveal),
			Command:     d.Command,
			Args:        showSecretList(d.Args, reveal),
			Timeout:     d.Timeout.String(),
			MaxAttempts: d.MaxAttempts,
			RetryDelay:  d.RetryDelay.String(),
			// The private-target policy is displayed, not redacted.
			AllowPrivate: d.AllowPrivate,
			Resources:    d.Resources,
			Events:       d.Events,
		}
		if d.Token != "" {
			if reveal {
				dv.Token = d.Token
			} else {
				dv.Token = redactedValue
			}
		}
		v.Destinations = append(v.Destinations, dv)
	}
	return v
}

func accessViewOf(a config.Access, reveal bool) accessView {
	v := accessView{
		PublicStatus:         a.PublicStatus,
		PublicStatusCacheTTL: a.PublicStatusCacheTTL.String(),
		Tokens:               make([]tokenView, 0, len(a.Tokens)),
	}
	for _, t := range a.Tokens {
		tv := tokenView{
			Name:   t.Name,
			Role:   string(t.Role),
			Source: string(t.Source),
		}
		switch t.Source {
		case config.SecretSourceLiteral:
			if reveal {
				tv.Token = t.Secret
			} else {
				tv.Token = redactedValue
			}
		case config.SecretSourceFile:
			// A path is not a secret; it is what the operator configured.
			tv.TokenFile = t.SecretFile
			if reveal {
				tv.Token = t.Secret
			}
		case config.SecretSourceEnv:
			// A variable name is not a secret either.
			tv.TokenEnv = t.SecretEnv
			if reveal {
				tv.Token = t.Secret
			}
		}
		for _, g := range t.Grants {
			gv := grantView{Type: string(g.Type), ID: g.ID}
			if g.Kind != "" {
				gv.Kind = string(g.Kind)
			}
			tv.Grants = append(tv.Grants, gv)
		}
		v.Tokens = append(v.Tokens, tv)
	}
	return v
}

// secretQueryKey matches query parameter names whose value is withheld by
// default. The case-insensitive substring test is deliberately broad because a
// name such as access_token, api_key or signature is a credential whatever its
// value looks like, and over-redacting a harmless parameter costs one lookup
// (§14.2). "code" is included because Azure Functions puts its function access
// key in `?code=`.
var secretQueryKey = regexp.MustCompile(`(?i)token|key|secret|auth|pass|sig|code`)

// showURL renders a URL for `config show`. Without --reveal it withholds the
// userinfo password, every credential-named query value and any non-empty
// fragment, keeping the scheme, host, path and non-sensitive parameters so the
// operator can still recognise the endpoint. A fragment is withheld as a whole
// because it is opaque browser-side state: an OAuth implicit-flow fragment such
// as #access_token=… is a credential, and no name test can see the difference
// between that and a harmless anchor without guessing (§14.2).
func showURL(raw string, reveal bool) string {
	if reveal {
		return raw
	}
	return redactURLQuery(redactURLCredentials(raw))
}

// showWebhookURL renders a notification destination's URL for `config show`.
// A provider webhook secret can be anywhere in the URL: Slack-style
// /services/T00/B00/<token> in the path, a unique workflow key in the hostname,
// or a credential in the query. Without --reveal the whole URL is therefore
// withheld as redactedValue — not even its origin survives, because the secret
// may be the host. Nothing is guessed at or partially kept, so no secret part
// can slip through (§14.2). An absent URL stays absent, and --reveal prints the
// configured URL verbatim. Monitor URLs keep showURL, which preserves the path.
func showWebhookURL(raw string, reveal bool) string {
	if reveal || raw == "" {
		return raw
	}
	return redactedValue
}

// showHeaders preserves the configured header names. Any header can carry a
// credential, so its value is only shown under --reveal.
func showHeaders(headers map[string]string, reveal bool) map[string]string {
	if reveal || len(headers) == 0 {
		return headers
	}
	out := make(map[string]string, len(headers))
	for name := range headers {
		out[name] = redactedValue
	}
	return out
}

// showSecret renders one possibly-secret string: unchanged under --reveal or
// when it is empty, redacted otherwise.
func showSecret(value string, reveal bool) string {
	if reveal || value == "" {
		return value
	}
	return redactedValue
}

// showSecretList renders an argv. Every element is withheld without --reveal:
// one credential-bearing argument is enough to make the whole command line
// sensitive, and a list with some elements replaced would still show the shape
// and position of the secret.
func showSecretList(args []string, reveal bool) []string {
	if reveal || len(args) == 0 {
		return args
	}
	out := make([]string, len(args))
	for i := range args {
		out[i] = redactedValue
	}
	return out
}

// redactURLQuery replaces the value of every credential-named query parameter
// with redactedValue, and replaces any non-empty fragment with redactedValue. It
// keeps the parameter name, its position and every other parameter's exact
// spelling, which url.Values.Encode would not: sorting and percent-encoding
// would rewrite a URL the operator configured.
func redactURLQuery(raw string) string {
	base, fragment, hasFragment := strings.Cut(raw, "#")
	if hasFragment && fragment != "" {
		// A fragment is not parsed into parameters: it can be an OAuth
		// #access_token=… payload, so the whole non-empty value is withheld.
		// The empty fragment keeps its exact spelling: it carries no value.
		fragment = redactedValue
	}
	prefix, query, hasQuery := strings.Cut(base, "?")
	if !hasQuery {
		if !hasFragment {
			return raw
		}
		return base + "#" + fragment
	}
	parts := strings.Split(query, "&")
	for i, part := range parts {
		name, _, hasValue := strings.Cut(part, "=")
		if !hasValue {
			continue
		}
		decoded, err := url.QueryUnescape(name)
		if err != nil {
			decoded = name
		}
		if secretQueryKey.MatchString(decoded) {
			parts[i] = name + "=" + redactedValue
		}
	}
	out := prefix + "?" + strings.Join(parts, "&")
	if hasFragment {
		out += "#" + fragment
	}
	return out
}

// redactURLCredentials replaces the password of a URL's userinfo with
// redactedValue, keeping scheme, user, host, path and query intact:
// scheme://user:<redacted>@host/...
//
// A URL with userinfo but no password (scheme://user@host) is returned exactly
// as configured: there is no password to hide, and rebuilding it could change
// its spelling for no benefit. A URL that url.Parse rejects is still scrubbed by
// redactRawUserinfo, so a malformed escape cannot smuggle a password through.
//
// It rebuilds the URL by hand instead of using url.UserPassword so the literal
// marker survives: url.URL.String would percent-encode the angle brackets.
func redactURLCredentials(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return redactRawUserinfo(raw)
	}
	if u.User == nil {
		return raw
	}
	if _, ok := u.User.Password(); !ok {
		// User without a password: nothing to hide, keep the original text.
		return raw
	}
	username := u.User.Username()
	u.User = nil
	if scheme, rest, ok := strings.Cut(u.String(), "://"); ok {
		return scheme + "://" + username + ":" + redactedValue + "@" + rest
	}
	return username + ":" + redactedValue + "@" + u.String()
}

// redactRawUserinfo is redactURLCredentials's fallback for strings url.Parse
// rejects. It redacts only an unambiguous scheme://user:password@ prefix; a
// string with no scheme, no "@", or a path/query/fragment inside the candidate
// userinfo is returned unchanged rather than guessed at.
func redactRawUserinfo(raw string) string {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return raw
	}
	at := strings.Index(rest, "@")
	if at < 0 || strings.ContainsAny(rest[:at], "/?#") {
		return raw
	}
	user, _, hasPassword := strings.Cut(rest[:at], ":")
	if !hasPassword {
		return raw
	}
	return scheme + "://" + user + ":" + redactedValue + "@" + rest[at+1:]
}
