package config

import (
	"fmt"
	"sort"
	"strings"
	"text/template"
	"time"

	"gopkg.in/yaml.v3"
)

// Defaults for the `notifications:` block (§9.3, D28). They are exported so the
// dispatcher and the tests can agree on the numbers without restating them.
const (
	// DefaultCoalesceWindow is the default notification.coalesce_window: a
	// transition is queued for this long before dispatch, which absorbs a
	// correlated burst without delaying the incident record (D28).
	DefaultCoalesceWindow = 10 * time.Second
	// DefaultRateLimit is the default maximum number of deliveries per
	// destination per result_class per rate-limit window (§9.3).
	DefaultRateLimit = 10
	// DefaultRateLimitWindow is the window the rate limit is counted over.
	DefaultRateLimitWindow = 60 * time.Second
	// DefaultNotificationAttempts is the default number of delivery attempts,
	// including the first (§9.3 "bounded retries").
	DefaultNotificationAttempts = 3
	// DefaultNotificationRetryDelay is the default delay between attempts.
	DefaultNotificationRetryDelay = 10 * time.Second
	// DefaultNotificationTimeout is the default per-delivery timeout.
	DefaultNotificationTimeout = 10 * time.Second
)

// DestinationType is the delivery mechanism of one notification destination
// (§9.2).
type DestinationType string

const (
	// DestinationTypeWebhook is a templated HTTP request (§9.2).
	DestinationTypeWebhook DestinationType = "webhook"
	// DestinationTypeScript runs an executable with an explicit argv, never a
	// shell line (§9.2, §5.3).
	DestinationTypeScript DestinationType = "script"
)

// Notifications is the resolved `notifications:` block (§9.1–§9.4).
//
// It is non-nil after every successful load, even when the section is absent:
// the defaults and the incident rules are what the daemon applies in that case,
// and a nil check at every use site would obscure that.
type Notifications struct {
	// CoalesceWindow delays dispatch, never recording (§9.3, D28). Its default
	// is DefaultCoalesceWindow and it must be positive: coalescing is one of the
	// three required storm bounds, so a zero would disable a mechanism the spec
	// requires rather than configure it.
	CoalesceWindow time.Duration
	// RateLimit and RateLimitWindow bound deliveries per destination per
	// result_class (§9.3). RateLimit must be at least 1: a limit of zero would
	// silently disable every notification, which is what silence is for (D16).
	RateLimit       int
	RateLimitWindow time.Duration
	// MaxAttempts and RetryDelay are the defaults for each destination's own
	// fields, which may override them (§9.3).
	MaxAttempts int
	RetryDelay  time.Duration
	// Incidents selects which transitions open an incident (§9.1, §9.4).
	Incidents IncidentRules
	// Destinations are the configured delivery targets in configuration order.
	Destinations []*Destination
}

// IncidentRules selects the transitions that open an incident (§9.1). The
// defaults keep monitor and group availability events, and UNKNOWN, which
// includes staleness (§5.4.4), while group DEGRADED is opt-in.
type IncidentRules struct {
	// Monitors: a monitor DOWN/UNKNOWN opens an incident. Default true.
	Monitors bool
	// Groups: a group DOWN opens an incident. Default true.
	Groups bool
	// Degraded: a group DEGRADED opens an incident. Default false.
	Degraded bool
	// Unknown: UNKNOWN (including staleness) opens an incident. Default true.
	Unknown bool
}

// Destination is one resolved notification target (§9.2).
type Destination struct {
	// ID is the destination's stable identity, unique within the block.
	ID string
	// Type selects webhook or script (§9.2).
	Type DestinationType
	// URL, Token, Headers and Body configure a webhook. URL may contain
	// {{.Var}} templates; an empty Body means the canonical JSON payload.
	URL     string
	Token   string
	Headers map[string]string
	Body    string
	// Command and Args configure a script. Each arg is templated; the command
	// is an executable, never a shell line (§9.2, §5.3).
	Command string
	Args    []string
	// Timeout bounds one delivery. MaxAttempts and RetryDelay default from the
	// enclosing Notifications block when omitted (§9.3).
	Timeout     time.Duration
	MaxAttempts int
	RetryDelay  time.Duration
	// Resources filters by monitor or group id. Empty means every resource.
	Resources []string
	// Events filters by event kind ("opened" or "resolved"). Empty means both.
	Events []string
	// AllowPrivate opts a webhook destination out of the outbound
	// private-address policy. It defaults to false, so a webhook may not reach
	// loopback, RFC1918, link-local or metadata addresses unless its author
	// says so. A script destination does not dial and may not set it.
	AllowPrivate bool
}

// rawNotifications is the YAML shape of `notifications:` before resolution and
// merging. Durations and counts are yaml.Node values so that this package, not
// the YAML decoder, decides what a malformed value means and reports it with a
// configuration path.
type rawNotifications struct {
	CoalesceWindow  yaml.Node         `yaml:"coalesce_window"`
	RateLimit       yaml.Node         `yaml:"rate_limit"`
	RateLimitWindow yaml.Node         `yaml:"rate_limit_window"`
	MaxAttempts     yaml.Node         `yaml:"max_attempts"`
	RetryDelay      yaml.Node         `yaml:"retry_delay"`
	Incidents       *rawIncidentRules `yaml:"incidents"`
	Destinations    []*rawDestination `yaml:"destinations"`

	src  *yaml.Node
	file string
}

// rawIncidentRules is the `notifications.incidents:` mapping (§9.1). The
// booleans are pointers so that an omitted key keeps its default while an
// explicit false overrides it.
type rawIncidentRules struct {
	Monitors *bool `yaml:"monitors"`
	Groups   *bool `yaml:"groups"`
	Degraded *bool `yaml:"degraded"`
	Unknown  *bool `yaml:"unknown"`

	src *yaml.Node
}

// rawDestination is one entry of `notifications.destinations:` (§9.2).
type rawDestination struct {
	ID          string            `yaml:"id"`
	Type        string            `yaml:"type"`
	URL         string            `yaml:"url"`
	Token       string            `yaml:"token"`
	Headers     map[string]string `yaml:"headers"`
	Body        string            `yaml:"body"`
	Command     string            `yaml:"command"`
	Args        []string          `yaml:"args"`
	Timeout     yaml.Node         `yaml:"timeout"`
	MaxAttempts yaml.Node         `yaml:"max_attempts"`
	RetryDelay  yaml.Node         `yaml:"retry_delay"`
	Resources   []string          `yaml:"resources"`
	Events      []string          `yaml:"events"`
	// AllowPrivate opts a webhook destination out of the outbound
	// private-address policy. Absent and explicit false are the same decision.
	AllowPrivate bool `yaml:"allow_private"`

	src  *yaml.Node
	file string
}

// resolveNotifications resolves `notifications:` (§9.1–§9.4). It always returns
// a non-nil block: a configuration that omits the section still has the
// documented defaults and incident rules, and Config.Notifications is therefore
// non-nil exactly when the load succeeded.
func (l *loader) resolveNotifications(monitors map[string]*Monitor, groups map[string]*Group) *Notifications {
	n := &Notifications{
		CoalesceWindow:  DefaultCoalesceWindow,
		RateLimit:       DefaultRateLimit,
		RateLimitWindow: DefaultRateLimitWindow,
		MaxAttempts:     DefaultNotificationAttempts,
		RetryDelay:      DefaultNotificationRetryDelay,
		Incidents: IncidentRules{
			Monitors: true,
			Groups:   true,
			Degraded: false,
			Unknown:  true,
		},
	}
	raw := l.raw.Notifications
	if raw == nil {
		return n
	}

	if present(&raw.CoalesceWindow) {
		if v, ok := l.positiveDuration(&raw.CoalesceWindow, refIn(&raw.CoalesceWindow, "notifications.coalesce_window", "", raw.file), "coalesce_window"); ok {
			n.CoalesceWindow = v
		}
	}
	if present(&raw.RateLimit) {
		r := refIn(&raw.RateLimit, "notifications.rate_limit", "", raw.file)
		if v, ok := l.notificationInt(&raw.RateLimit, r, "rate_limit"); ok {
			if v < 1 {
				l.errAt(ErrInvalidValue, r,
					"rate_limit must be at least 1; a limit of zero would drop every notification, and silence is the way to suppress delivery (D16, §9.3)")
			} else {
				n.RateLimit = v
			}
		}
	}
	if present(&raw.RateLimitWindow) {
		if v, ok := l.positiveDuration(&raw.RateLimitWindow, refIn(&raw.RateLimitWindow, "notifications.rate_limit_window", "", raw.file), "rate_limit_window"); ok {
			n.RateLimitWindow = v
		}
	}
	if present(&raw.MaxAttempts) {
		r := refIn(&raw.MaxAttempts, "notifications.max_attempts", "", raw.file)
		if v, ok := l.notificationInt(&raw.MaxAttempts, r, "max_attempts"); ok {
			if v < MinNotificationAttempts || v > MaxNotificationAttempts {
				l.errAt(ErrNotificationMaxAttemptsOutOfRange, r,
					"max_attempts must be between %d and %d, got %d (§9.3)", MinNotificationAttempts, MaxNotificationAttempts, v)
			} else {
				n.MaxAttempts = v
			}
		}
	}
	if present(&raw.RetryDelay) {
		if v, ok := l.nonNegativeDuration(&raw.RetryDelay, refIn(&raw.RetryDelay, "notifications.retry_delay", "", raw.file), "retry_delay"); ok {
			n.RetryDelay = v
		}
	}
	if raw.Incidents != nil {
		r := raw.Incidents
		if r.Monitors != nil {
			n.Incidents.Monitors = *r.Monitors
		}
		if r.Groups != nil {
			n.Incidents.Groups = *r.Groups
		}
		if r.Degraded != nil {
			n.Incidents.Degraded = *r.Degraded
		}
		if r.Unknown != nil {
			n.Incidents.Unknown = *r.Unknown
		}
	}

	n.Destinations = l.resolveDestinations(raw, n, monitors, groups)
	return n
}

// resolveDestinations resolves and validates every destination (§9.2). Values a
// destination omits fall back to the enclosing block's MaxAttempts and
// RetryDelay, and to DefaultNotificationTimeout.
func (l *loader) resolveDestinations(raw *rawNotifications, n *Notifications, monitors map[string]*Monitor, groups map[string]*Group) []*Destination {
	if len(raw.Destinations) == 0 {
		return nil
	}
	out := make([]*Destination, 0, len(raw.Destinations))
	seen := make(map[string]bool, len(raw.Destinations))
	for i, rd := range raw.Destinations {
		path := fmt.Sprintf("notifications.destinations[%d]", i)
		if rd == nil {
			l.errAt(ErrInvalidValue, fieldRef{path: path}, "notifications.destinations[%d] must be a mapping", i)
			continue
		}
		d := &Destination{
			ID:           rd.ID,
			Type:         DestinationType(rd.Type),
			URL:          rd.URL,
			Token:        rd.Token,
			Headers:      rd.Headers,
			Body:         rd.Body,
			Command:      rd.Command,
			Args:         rd.Args,
			Timeout:      DefaultNotificationTimeout,
			MaxAttempts:  n.MaxAttempts,
			RetryDelay:   n.RetryDelay,
			Resources:    rd.Resources,
			Events:       rd.Events,
			AllowPrivate: rd.AllowPrivate,
		}

		if d.ID == "" {
			l.errAt(ErrInvalidValue, ref(rd.src, path+".id", "", "id"),
				"destination id is required: it is the stable identity notification jobs and delivery outcomes refer to (§9.2)")
		} else if seen[d.ID] {
			l.errAt(ErrNotificationDuplicateID, ref(rd.src, path+".id", d.ID, "id"),
				"duplicate destination id %q; delivery outcomes and rate limits are keyed by id, so two destinations may not share one (§9.2)", d.ID)
		} else {
			seen[d.ID] = true
		}

		switch d.Type {
		case DestinationTypeWebhook:
			l.resolveWebhook(rd, d, path)
		case DestinationTypeScript:
			l.resolveDestinationScript(rd, d, path)
		default:
			if rd.Type == "" {
				l.errAt(ErrNotificationUnknownType, ref(rd.src, path+".type", d.ID, "type"),
					"destination type is required; supported types are webhook and script (§9.2)")
			} else {
				l.errAt(ErrNotificationUnknownType, ref(rd.src, path+".type", d.ID, "type"),
					"unknown destination type %q; supported types are webhook and script (§9.2)", rd.Type)
			}
		}

		if present(&rd.Timeout) {
			if v, ok := l.positiveDuration(&rd.Timeout, ref(rd.src, path+".timeout", d.ID, "timeout"), "timeout"); ok {
				d.Timeout = v
			}
		}
		if present(&rd.MaxAttempts) {
			r := ref(rd.src, path+".max_attempts", d.ID, "max_attempts")
			if v, ok := l.notificationInt(&rd.MaxAttempts, r, "max_attempts"); ok {
				if v < MinNotificationAttempts || v > MaxNotificationAttempts {
					l.errAt(ErrNotificationMaxAttemptsOutOfRange, r,
						"max_attempts must be between %d and %d, got %d (§9.3)", MinNotificationAttempts, MaxNotificationAttempts, v)
				} else {
					d.MaxAttempts = v
				}
			}
		}
		if present(&rd.RetryDelay) {
			if v, ok := l.nonNegativeDuration(&rd.RetryDelay, ref(rd.src, path+".retry_delay", d.ID, "retry_delay"), "retry_delay"); ok {
				d.RetryDelay = v
			}
		}

		l.resolveDestinationResources(rd, d, path, monitors, groups)
		l.resolveDestinationEvents(rd, d, path)

		out = append(out, d)
	}
	return out
}

// resolveWebhook validates a webhook destination's required URL and its
// templates (§9.2). Templates are parsed here so a malformed one is a structural
// error at load, not a delivery failure discovered during an incident.
//
// None of these diagnostics echo the configured value. A webhook URL is a bearer
// credential, so the scheme refusal states the rule without it; a body and the
// header values are redacted by `risu config show` (§14.2), and a template error
// can quote template source that carries a credential. The header name is not
// secret, so it keeps the finding locatable.
func (l *loader) resolveWebhook(rd *rawDestination, d *Destination, path string) {
	switch {
	case d.URL == "":
		l.errAt(ErrInvalidValue, ref(rd.src, path+".url", d.ID, "url"), "a webhook destination requires url (§9.2)")
	case !strings.HasPrefix(d.URL, "http://") && !strings.HasPrefix(d.URL, "https://"):
		l.errAt(ErrInvalidValue, ref(rd.src, path+".url", d.ID, "url"),
			"webhook url must start with http:// or https:// (§9.2)")
	}

	if d.Body != "" {
		if _, err := template.New("body").Parse(d.Body); err != nil {
			l.errAt(ErrInvalidValue, ref(rd.src, path+".body", d.ID, "body"),
				"webhook body must be a valid text/template (§9.2)")
		}
	}

	names := make([]string, 0, len(d.Headers))
	for name := range d.Headers {
		names = append(names, name)
	}
	sort.Strings(names) // deterministic diagnostic order
	for _, name := range names {
		if !validHeaderName(name) {
			// The header name is not secret, so it keeps the finding locatable
			// (§14.2).
			l.errAt(ErrInvalidValue, ref(rd.src, path+".headers."+name, d.ID, "headers"),
				"invalid webhook header name %q: a header name is a non-empty RFC 7230 token (§9.2)", name)
			continue
		}
		// The literal template text is checked, not its rendering: a CR or LF
		// written in the configuration can never render to a legal header
		// value, and the transport would reject it on every delivery. A
		// rendering that assembles a control byte from template data is
		// still refused by the transport at send time.
		if !validHeaderValue(d.Headers[name]) {
			l.errAt(ErrInvalidValue, ref(rd.src, path+".headers."+name, d.ID, "headers"),
				"invalid value for webhook header %q: a header value must not contain CR, LF, other control bytes or DEL (§9.2)", name)
		}
		if _, err := template.New(name).Parse(d.Headers[name]); err != nil {
			l.errAt(ErrInvalidValue, ref(rd.src, path+".headers."+name, d.ID, "headers"),
				"webhook header %q must be a valid text/template (§9.2)", name)
		}
	}
}

// resolveDestinationScript validates a script destination (§9.2). A missing
// executable is environmental, not structural: it is the same
// exec.missing_dependency warning a script monitor gets, and D21 exists so that
// one broken path does not block the reload of everything else (§4.2).
func (l *loader) resolveDestinationScript(rd *rawDestination, d *Destination, path string) {
	// A script destination runs an executable instead of dialling a URL, so
	// allow_private has nothing to govern here. It is structural because the
	// author would otherwise believe a network policy applies to the
	// destination.
	if d.AllowPrivate {
		l.errAt(allowPrivateUnsupportedDestinationID, ref(rd.src, path+".allow_private", d.ID, "allow_private"),
			"%s", ErrAllowPrivateUnsupported)
	}
	if d.Command == "" {
		l.errAt(ErrInvalidValue, ref(rd.src, path+".command", d.ID, "command"), "a script destination requires command (§9.2)")
		return
	}
	if reason, ok := l.executableProblem(d.Command); !ok {
		l.warnAt(WarnExecMissingDependency, ref(rd.src, path+".command", d.ID, "command"), "%s", reason)
	}
}

// resolveDestinationResources checks the optional resource filter: every entry
// must name a declared monitor or group, because a filter that matches nothing
// silently disables the destination for the resource its author meant (§9.2).
func (l *loader) resolveDestinationResources(rd *rawDestination, d *Destination, path string, monitors map[string]*Monitor, groups map[string]*Group) {
	for _, id := range d.Resources {
		if monitors[id] != nil || groups[id] != nil {
			continue
		}
		l.errAt(ErrNotificationUnknownResource, ref(rd.src, path+".resources", d.ID, "resources"),
			"unknown resource %q in destination %q: no monitor or group declares that id (§9.2)", id, d.ID)
	}
}

// resolveDestinationEvents checks the optional event filter: empty means both
// event kinds, and anything other than "opened" and "resolved" is a typo that
// would silently filter out every notification the author meant to keep (§9.2).
func (l *loader) resolveDestinationEvents(rd *rawDestination, d *Destination, path string) {
	for _, event := range d.Events {
		if event == "opened" || event == "resolved" {
			continue
		}
		l.errAt(ErrNotificationUnknownEvent, ref(rd.src, path+".events", d.ID, "events"),
			"unknown event %q in destination %q; supported events are opened and resolved (§9.2)", event, d.ID)
	}
}

// nonNegativeDuration is duration plus "not negative". Zero is legal where the
// setting can be disabled, such as coalescing (D28).
func (l *loader) nonNegativeDuration(n *yaml.Node, r fieldRef, what string) (time.Duration, bool) {
	if n == nil {
		return 0, false
	}
	d, ok := l.duration(n, r, what)
	if !ok {
		return 0, false
	}
	if d < 0 {
		l.errAt(ErrInvalidValue, r, "%s must not be negative", what)
		return 0, false
	}
	return d, true
}

// notificationInt reads an integer count for the notifications block. It
// deliberately does not reuse integer(): a percentage is malformed here, not
// §6.2's threshold.percentage_unsupported, so it is reported as
// config.invalid_value like every other malformed notification value.
func (l *loader) notificationInt(n *yaml.Node, r fieldRef, what string) (int, bool) {
	text, ok := scalarText(n)
	if !ok {
		l.errAt(ErrInvalidValue, r, "%s must be an integer, got %s", what, nodeShape(n))
		return 0, false
	}
	v, ok := atoi(text)
	if !ok {
		l.errAt(ErrInvalidValue, r, "%s must be an integer, got %q", what, text)
		return 0, false
	}
	return v, true
}
