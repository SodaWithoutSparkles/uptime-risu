package config

import "errors"

// Severity classifies a Diagnostic (§4.3).
type Severity string

const (
	// SeverityError rejects the configuration: Load returns a nil *Config, the
	// reload is rejected and the last-known-good configuration is kept (§4.2).
	SeverityError Severity = "error"
	// SeverityWarning accepts the configuration: it applies, the warning is
	// recorded and surfaced through the API and the panel (§4.3).
	SeverityWarning Severity = "warning"
)

// Warning identifiers. These are the warnings §4.3 defines, plus the push
// heartbeat warning this phase adds, and the complete set accepted in
// `warnings.suppressed`; suppression is durable and outlives a release, so an
// identifier here is stable API. Do not add, rename or reuse one without a spec
// change.
const (
	// WarnStaleMaxAgeBelowRuntime fires when max_age < interval + timeout:
	// checks expire before they can complete (§5.4.4).
	WarnStaleMaxAgeBelowRuntime = "stale.max_age_below_runtime"
	// WarnStaleLongUnknownWindow fires when max_age > 24h: the monitor will
	// spend long expected windows UNKNOWN (§5.4.4).
	WarnStaleLongUnknownWindow = "stale.long_unknown_window"
	// WarnQuorumNoRedundancy fires when a configured quorum threshold equals
	// the enabled member count, so no member failure can be absorbed (§6.2.1).
	WarnQuorumNoRedundancy = "quorum.no_redundancy_headroom"
	// WarnAnyNoFailoverHeadroom fires for an ANY group with exactly one enabled
	// child: the policy's whole degradation band is unreachable (§6.2).
	WarnAnyNoFailoverHeadroom = "any.no_failover_headroom"
	// WarnExecMissingDependency fires when a configured executable is absent
	// from PATH or is not executable (§4.2, §5.2, §5.3).
	WarnExecMissingDependency = "exec.missing_dependency"
	// WarnICMPUnknownDialect fires when `rich_metadata: icmp` is configured and
	// the declared ping dialect is unknown or the ping binary is absent (§5.2).
	WarnICMPUnknownDialect = "icmp.unknown_ping_dialect"
	// WarnPushIntervalNotSet fires when a push monitor sets no interval and no
	// valid `defaults.interval` supplies one, so the expected heartbeat
	// cadence is unknown (§5.2).
	WarnPushIntervalNotSet = "push.interval_not_set"
	// WarnDataDirUnwritable fires when `risu.data_dir`, or the parent of a
	// not-yet-created data directory, cannot be used: it is not a directory or
	// its owner has no write bit. It is environmental, so the configuration
	// still loads and the daemon reports the failure when it creates the
	// directory at startup. It is deliberately not in knownWarningIDs: it
	// describes the host at load time rather than a monitor's configuration, so
	// there is nothing durable for `warnings.suppressed` to accept.
	WarnDataDirUnwritable = "config.data_dir_unwritable"
	// WarnSourceBindingLoopbackResolver fires when an effective outbound source
	// address is configured and every nameserver the host's resolver
	// configuration lists is a loopback address. A loopback stub such as
	// systemd-resolved only answers queries that arrive from loopback, so a
	// check or webhook that binds a non-loopback source cannot resolve a name
	// and times out. It is environmental and non-suppressible for the same
	// reason as WarnDataDirUnwritable: it describes the host, not the
	// configuration, and it never rejects the configuration.
	WarnSourceBindingLoopbackResolver = "networking.source_binding_loopback_resolver"
)

// Error identifiers. The spec names the first nine cases directly (§4.3) and
// the loader needs the rest to be able to reject a configuration at all; every
// identifier here is stable for the same reason warnings are — tooling keys on
// it.
const (
	// ErrGroupUnknownMember: a member reference resolves to nothing (§4.3).
	ErrGroupUnknownMember = "group.unknown_member"
	// ErrGroupDuplicateMember: the same child listed twice in one group's
	// members. Membership in two *different* groups is legal and is never this
	// error (§6.1).
	ErrGroupDuplicateMember = "group.duplicate_member"
	// ErrGroupCycle: the group graph is not acyclic (§6.1).
	ErrGroupCycle = "group.cycle"
	// ErrMonitorDuplicateID: two monitors declare the same stable ID (§4.4).
	ErrMonitorDuplicateID = "monitor.duplicate_id"
	// ErrGroupDuplicateID: two groups declare the same stable ID, or a group
	// reuses a monitor's ID. Membership references would be ambiguous, so an ID
	// shared across kinds is reported here, once (§4.4).
	ErrGroupDuplicateID = "group.duplicate_id"
	// ErrMonitorUnknownType: `type` is not http, tcp, icmp, dns, tls, script or
	// push (§5.2).
	ErrMonitorUnknownType = "monitor.unknown_type"
	// ErrMonitorPushMissingBlock: a push monitor has no `push:` block. The
	// block holds the ingest credential, and without it the monitor has no
	// endpoint credential at all (§5.2).
	ErrMonitorPushMissingBlock = "monitor.push_missing_block"
	// ErrMonitorPushBadID: a push monitor's id is not one URL-safe path
	// segment. The id is the /api/v1/push/{id} route segment (§5.2).
	ErrMonitorPushBadID = "monitor.push_bad_id"
	// ErrMonitorPushShortToken: a push token shorter than
	// MinPushTokenLength. The ingest endpoint is public, so a short token is
	// brute-forceable (§5.2).
	ErrMonitorPushShortToken = "monitor.push_short_token"
	// ErrMonitorPushMaxAgeBelowInterval: a push monitor's deadline expires
	// inside one heartbeat period, so it would report DOWN between expected
	// reports (§5.4.4).
	ErrMonitorPushMaxAgeBelowInterval = "monitor.push_maxage_below_interval"
	// ErrMonitorPushMaxAgeZero: a push monitor disables staleness with
	// max_age: 0. The deadline is the point of a push monitor, so §5.4.4
	// forbids that sentinel here.
	ErrMonitorPushMaxAgeZero = "monitor.push_maxage_zero"
	// ErrMonitorPushRichMetadata: a push monitor declares rich_metadata.
	// push.extract is the push equivalent, and two extraction mechanisms would
	// leave the effective one ambiguous (§5.2).
	ErrMonitorPushRichMetadata = "monitor.push_rich_metadata"
	// ErrMonitorPushExtractInvalid: push.extract holds an empty key or mixes
	// "*" with named keys (§5.2).
	ErrMonitorPushExtractInvalid = "monitor.push_extract_invalid"
	// ErrGroupUnknownPolicy: `policy` is not all, any, quorum or weighted
	// (§6.2).
	ErrGroupUnknownPolicy = "group.unknown_policy"
	// ErrGroupNoEnabledChildren: a group with no enabled children asserts
	// availability over nothing (§4.3, §6.2 "The empty group").
	ErrGroupNoEnabledChildren = "group.no_enabled_children"
	// ErrThresholdOutOfBounds: a threshold outside its valid bounds — including
	// a required threshold that is missing (quorum k, weighted T) (§5.4.2,
	// §6.2.1).
	ErrThresholdOutOfBounds = "threshold.out_of_bounds"
	// ErrWeightNonPositive: a child weight that is not a positive integer
	// (§6.2).
	ErrWeightNonPositive = "weight.non_positive"
	// ErrWeightOverflow: the weights of a group's enabled children sum past the
	// weight type's maximum, so the total is not representable (§4.3).
	ErrWeightOverflow = "weight.overflow"
	// ErrThresholdPercentage: a percentage where an absolute count or weight is
	// required. Percentages must not be accepted (§6.2).
	ErrThresholdPercentage = "threshold.percentage_unsupported"
	// ErrUnknownField: a key the schema does not define. Decoding is strict
	// (§4.2 step 2).
	ErrUnknownField = "config.unknown_field"
	// ErrSuppressionUnknownID: `warnings.suppressed` names an identifier that
	// is not a warning (§4.3).
	ErrSuppressionUnknownID = "config.suppression_unknown_id"
	// ErrUnsupportedSection: a top-level section that exists in the spec but
	// not in this phase. No section uses it today: `notifications:` was added
	// in Phase 4 and `access:` in Phase 6 (§9, §11, §16), and an unknown
	// top-level key is still config.unknown_field via strict decoding. The
	// identifier is kept because diagnostics are stable API.
	ErrUnsupportedSection = "config.unsupported_section"
	// ErrInvalidValue: a value that is malformed for its field — a malformed
	// duration, a non-integer count, a missing required per-type field, a YAML
	// syntax error, a required id. §4.2 step 2 requires syntax validation but
	// names no identifier for it; this one is stable for the same reason the
	// others are.
	ErrInvalidValue = "config.invalid_value"
	// ErrNotFound: the path does not exist or cannot be read, or a directory
	// holds no *.yaml/*.yml file. The CLI maps it to exit 2 ("usage or
	// configuration error", cli.md "Exit codes").
	ErrNotFound = "config.not_found"
	// ErrMultipleDocuments: one file contains more than one YAML document.
	// Holding a configuration to a single document per file is what makes a
	// configuration file's path unambiguous; multi-file merging is a
	// directory-level operation (§2.3), and silently ignoring the extra
	// documents would discard configuration without a diagnostic (§4.2 step 2).
	ErrMultipleDocuments = "config.multiple_documents"
	// ErrNotificationDuplicateID: two notification destinations declare the
	// same id, which would make delivery outcomes and rate limits ambiguous
	// (§9.2).
	ErrNotificationDuplicateID = "notification.duplicate_id"
	// ErrNotificationUnknownType: a destination `type` that is not webhook or
	// script (§9.2).
	ErrNotificationUnknownType = "notification.unknown_type"
	// ErrNotificationUnknownResource: a destination `resources` entry that
	// names no declared monitor or group (§9.2).
	ErrNotificationUnknownResource = "notification.unknown_resource"
	// ErrNotificationUnknownEvent: a destination `events` entry that is not
	// "opened" or "resolved" (§9.2).
	ErrNotificationUnknownEvent = "notification.unknown_event"
	// ErrAccessDuplicateToken: two access tokens declare the same name, which
	// would make the credential's identity ambiguous (§11.1).
	ErrAccessDuplicateToken = "access.duplicate_token"
	// ErrAccessUnknownRole: a token `role` that is not one of the four built-in
	// roles. Roles are a closed set: a reserved or invented role name is not
	// assignable (§11.3).
	ErrAccessUnknownRole = "access.unknown_role"
	// ErrAccessUnknownResource: a grant that names no declared resource of the
	// matching kind. Grants are resource scopes, so a scope that resolves to
	// nothing would silently see nothing (§11.4).
	ErrAccessUnknownResource = "access.unknown_resource"
	// ErrAccessDuplicateGrant: the same grant — same type, kind and id —
	// granted twice to one token (§11.4).
	ErrAccessDuplicateGrant = "access.duplicate_grant"
	// ErrAccessInvalidGrant: a grant's shape is invalid — a missing or unknown
	// `type`, a kind on a descending group grant, or a resource grant with no
	// kind. Type and kind are independent axes (§11.4), so an incoherent
	// combination is rejected rather than guessed.
	ErrAccessInvalidGrant = "access.invalid_grant"
	// ErrAccessGrantsForAdmin: an admin token carries grants. Admin already
	// sees every resource, so a grant contradicts the role (§11.3).
	ErrAccessGrantsForAdmin = "access.grants_for_admin"
	// ErrAccessSecretInvalid: the secret cannot be resolved — zero or several
	// of token/token_file/token_env, an unreadable file, or an empty value.
	// It is structural because a reload must not apply an unusable credential
	// (§11.1). The message never contains the secret.
	ErrAccessSecretInvalid = "access.secret_invalid"
	// ErrAccessTokenShort: an access secret shorter than MinTokenLength. The
	// API is network-reachable, so a short bearer token is brute-forceable
	// (§11.1). The message names the principal (and, for token_file, the path)
	// and never quotes the secret.
	ErrAccessTokenShort = "access.token_short"
	// ErrRisuConcurrencyOutOfRange: risu.concurrency outside 1–64 (§3.1).
	ErrRisuConcurrencyOutOfRange = "risu.concurrency_out_of_range"
	// ErrRisuReadTimeoutOutOfRange: risu.networking.read_timeout outside
	// 10s–10m (§4.5). The floor is the daemon's fixed ReadHeaderTimeout: a
	// shorter read timeout would expire before the request headers arrived.
	ErrRisuReadTimeoutOutOfRange = "risu.read_timeout_out_of_range"
	// ErrRisuIdleTimeoutOutOfRange: risu.networking.idle_timeout outside
	// 5s–1h (§4.5).
	ErrRisuIdleTimeoutOutOfRange = "risu.idle_timeout_out_of_range"
	// ErrMonitorIntervalOutOfRange: a monitor interval outside 1s–24h
	// (§5.4.2).
	ErrMonitorIntervalOutOfRange = "monitor.interval_out_of_range"
	// ErrMonitorTimeoutOutOfRange: a monitor timeout outside 1ms–1h (§5.4.2).
	ErrMonitorTimeoutOutOfRange = "monitor.timeout_out_of_range"
	// ErrMonitorTimeoutExceedsInterval: an active monitor whose timeout is
	// longer than its interval, so every check would still be running when the
	// next one is due (§5.4.2). Push monitors have no check and are exempt.
	ErrMonitorTimeoutExceedsInterval = "monitor.timeout_exceeds_interval"
	// ErrNotificationMaxAttemptsOutOfRange: notifications.max_attempts or a
	// destination override outside 1–10 (§9.3).
	ErrNotificationMaxAttemptsOutOfRange = "notification.max_attempts_out_of_range"
	// ErrMonitorICMPCountOutOfRange: an icmp count outside 1–20 (§5.2).
	ErrMonitorICMPCountOutOfRange = "monitor.icmp_count_out_of_range"
	// ErrRisuListenInvalid: `risu.listen` is not a host:port address with a
	// numeric port. The daemon binds exactly this string, so a typo would
	// otherwise fail only at startup (§3.1).
	ErrRisuListenInvalid = "risu.listen_invalid"
	// ErrRisuTimezoneInvalid: `risu.timezone` is not a zone the host's tz
	// database knows. A zone that silently falls back to UTC would misdate
	// every rendered timestamp (§3.1).
	ErrRisuTimezoneInvalid = "risu.timezone_invalid"
	// ErrMonitorHTTPURLInvalid: an http monitor's url is not an absolute
	// http/https URL with a host. The check would fail at run time, but the
	// configuration is what is wrong (§5.2).
	ErrMonitorHTTPURLInvalid = "monitor.http_url_invalid"
	// ErrMonitorHTTPMethodInvalid: an http monitor's method is not an RFC 7230
	// token, so it cannot be sent as a request method (§5.2).
	ErrMonitorHTTPMethodInvalid = "monitor.http_method_invalid"
	// ErrMonitorHTTPExpectStatusInvalid: an expect_status entry is not an
	// integer or a "lo-hi" range with endpoints in 100–599 and lo <= hi (§5.2).
	ErrMonitorHTTPExpectStatusInvalid = "monitor.http_expect_status_invalid"
	// ErrMonitorHTTPBodyRegexInvalid: expect_body_regex does not compile. It is
	// structural because a pattern that cannot compile would fail every check at
	// run time instead of being rejected at load (§5.2).
	ErrMonitorHTTPBodyRegexInvalid = "monitor.http_body_regex_invalid"
	// ErrMonitorHTTPMaxRedirectsOutOfRange: max_redirects is outside 0–20
	// (§5.2).
	ErrMonitorHTTPMaxRedirectsOutOfRange = "monitor.http_max_redirects_out_of_range"
	// ErrMonitorRichMetadataUnsupported: `rich_metadata` names an extractor the
	// monitor's type cannot produce (tls on a dns monitor, json on icmp). The
	// declaration would silently record nothing (§5.1, §5.5).
	ErrMonitorRichMetadataUnsupported = "monitor.rich_metadata_unsupported"
	// ErrMonitorRichMetadataCSVUnsupported: `rich_metadata: csv` has no defined
	// contract, so every monitor type rejects it rather than accepting a
	// declaration that records nothing (§5.1, §5.5).
	ErrMonitorRichMetadataCSVUnsupported = "monitor.rich_metadata_csv_unsupported"
	// ErrRisuOutboundSourceAddressInvalid: `risu.networking.outbound_source_address`
	// is not an IP literal (optionally with an IPv6 %zone). A hostname cannot be
	// bound as a source, and an invalid value would fail only at check time.
	ErrRisuOutboundSourceAddressInvalid = "risu.outbound_source_address_invalid"
	// ErrMonitorSourceAddressInvalid: a monitor's `source_address` is not an IP
	// literal (optionally with an IPv6 %zone).
	ErrMonitorSourceAddressInvalid = "monitor.source_address_invalid"
	// ErrRisuOutboundSourceAddressZone: the global source address carries an
	// IPv6 zone and a dns monitor would inherit it. dig's -b option cannot bind
	// a scoped address, so the declaration can never work.
	ErrRisuOutboundSourceAddressZone = "risu.outbound_source_address_zone_unsupported"
	// ErrMonitorSourceAddressZone: a dns monitor's `source_address` carries an
	// IPv6 zone, which dig's -b option cannot bind.
	ErrMonitorSourceAddressZone = "monitor.source_address_zone_unsupported"
)

// Sentinel errors for the outbound-target policy. They are declared next to the
// error identifiers above because they describe the same structural refusals;
// unlike an identifier, a sentinel can be matched with errors.Is by a caller
// that only sees an error value.
var (
	// ErrAllowPrivateUnsupported is the classification of a structural error:
	// allow_private is accepted only where an outbound connection is dialled,
	// so it has no meaning on a push or script monitor, or on a script
	// destination.
	ErrAllowPrivateUnsupported = errors.New("allow_private is only supported for http, tcp, tls, dns and icmp monitors and webhook destinations")
	// ErrMonitorICMPTargetDash is the classification of a structural error: an
	// icmp target that starts with "-" would be read by ping as an option
	// rather than as the host to probe.
	ErrMonitorICMPTargetDash = errors.New("icmp target must not start with '-'")
	// ErrSourceAddressUnsupported is the classification of a structural error:
	// source_address is accepted only where the daemon binds an outbound socket,
	// so it has no meaning on a push or script monitor.
	ErrSourceAddressUnsupported = errors.New("source_address is only supported for http, tcp, tls, dns and icmp monitors")
	// ErrSourceAddressZoneUnsupported is the classification of a structural
	// error: a dns monitor's source address must not carry an IPv6 zone,
	// because dig's -b option cannot bind a scoped address.
	ErrSourceAddressZoneUnsupported = errors.New("a dns monitor's source address must not carry an IPv6 zone: dig's -b option cannot bind a scoped address")
)

// Diagnostic identifiers for the allow_private structural refusals. They are
// unexported because the exported sentinel errors above carry the
// classification; the identifier is what `risu config validate --format json`
// prints, and it follows the section prefix of the other identifiers.
const (
	allowPrivateUnsupportedMonitorID     = "monitor.allow_private_unsupported"
	allowPrivateUnsupportedDestinationID = "notification.allow_private_unsupported"
	// monitorICMPTargetDashID names the ICMP leading-dash refusal; the export
	// surface is ErrMonitorICMPTargetDash.
	monitorICMPTargetDashID = "monitor.icmp_target_leading_dash"
	// sourceAddressUnsupportedMonitorID names the source_address refusal on
	// script and push monitors; the export surface is
	// ErrSourceAddressUnsupported.
	sourceAddressUnsupportedMonitorID = "monitor.source_address_unsupported"
)

// knownWarningIDs is the closed set of §4.3 warning identifiers.
var knownWarningIDs = []string{
	WarnStaleMaxAgeBelowRuntime,
	WarnStaleLongUnknownWindow,
	WarnQuorumNoRedundancy,
	WarnAnyNoFailoverHeadroom,
	WarnExecMissingDependency,
	WarnICMPUnknownDialect,
	WarnPushIntervalNotSet,
}

// WarningIDs returns the warning identifiers in the order §4.3 lists them, with
// the push heartbeat warning last. The returned slice is a copy; callers may not
// mutate the set.
func WarningIDs() []string {
	return append([]string(nil), knownWarningIDs...)
}

// IsKnownWarningID reports whether id is one of the known warning identifiers
// and therefore a legal `warnings.suppressed` entry.
func IsKnownWarningID(id string) bool {
	for _, known := range knownWarningIDs {
		if known == id {
			return true
		}
	}
	return false
}

// Diagnostic is one validation finding (§4.3). It carries a stable identifier,
// the resource it concerns where one is known, a configuration path of the form
// groups[2].members, and a file and 1-based line where one is known. cli.md
// fixes that shape for `risu config validate --format json`.
//
// File and Line are zero when the finding is not attached to a source location
// (a directory with no configuration files, for example). Suppressed is set
// only on warnings an operator suppressed; such a warning is still reported
// (§4.3).
type Diagnostic struct {
	ID         string   `json:"id"`
	Severity   Severity `json:"severity"`
	Resource   string   `json:"resource,omitempty"`
	Path       string   `json:"path"`
	Message    string   `json:"message"`
	Suppressed bool     `json:"suppressed"`
	File       string   `json:"file,omitempty"`
	Line       int      `json:"line,omitempty"`
	// NodeLevel marks a warning that describes the node as a whole rather than
	// a local resource or file. The local location stays on the diagnostic for
	// CLI/diagnostic output; the API projection omits the resource, file and
	// line for such a warning (see api.handleWarnings). It is not itself a JSON
	// field.
	NodeLevel bool `json:"-"`
}

// Diagnostics is the complete result of one load: the structural errors that
// would reject it, the environmental warnings that would not, and the resource
// counts the JSON output reports (cli.md "risu config validate").
//
// Counts is filled even when Config is nil: an invalid configuration still
// declares monitors and groups, and `risu config validate --format json`
// reports `valid: false` with both counts and error paths like
// `groups[2].members`.
type Diagnostics struct {
	Errors   []Diagnostic `json:"errors"`
	Warnings []Diagnostic `json:"warnings"`
	Counts   Counts       `json:"counts"`
}

// HasErrors reports whether the configuration is structurally invalid, which is
// exactly when Load returns a nil *Config.
func (d Diagnostics) HasErrors() bool { return len(d.Errors) > 0 }

// HasWarnings reports whether any diagnostic was recorded as a warning. It
// includes suppressed warnings: they are recorded, not hidden (§4.3).
func (d Diagnostics) HasWarnings() bool { return len(d.Warnings) > 0 }

// SuppressedWarnings counts warnings flagged as suppressed, which is what the
// `risud -check` summary line reports (cli.md).
func (d Diagnostics) SuppressedWarnings() int {
	n := 0
	for _, w := range d.Warnings {
		if w.Suppressed {
			n++
		}
	}
	return n
}
