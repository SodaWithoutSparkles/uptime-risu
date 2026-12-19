// Package model holds the vocabulary shared by every other package: resource
// kinds, monitor and group states, check result classes and the persisted row
// shapes for the transition log and the state interval table.
//
// It has no dependencies beyond the standard library, so it can be imported by
// the pure evaluator, the configuration loader and the store alike. The spec is
// normative (§5.4.1, §5.4.3, §6.6, §8.1); conflicting definitions must not be
// forked into other packages.
package model

import (
	"time"
	"unicode/utf8"
)

// MaxDiagnosticLen bounds every diagnostic string the API exposes or the bus
// carries (§13: bounded diagnostics). The checkers bound their own messages;
// this cap is the shared guarantee so no producer can widen a response.
const MaxDiagnosticLen = 200

// BoundedDiagnostic caps s at MaxDiagnosticLen bytes without splitting a UTF-8
// rune (§5.4.3 bounded diagnostics, §13).
func BoundedDiagnostic(s string) string {
	if len(s) <= MaxDiagnosticLen {
		return s
	}
	cut := MaxDiagnosticLen - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// State is the reported state of a monitor or group (§5.4.1).
type State string

const (
	// StateUp: the latest accepted check succeeded (§5.4.1).
	StateUp State = "UP"
	// StateDown: the latest accepted check failed, or the check could not be
	// executed at all — execution errors are DOWN, not UNKNOWN (§5.4.3); a push
	// monitor also reaches DOWN when it misses its heartbeat deadline (§5.4.4).
	StateDown State = "DOWN"
	// StateUnknown: no trustworthy observation exists. An active-probe monitor
	// holds it when it has never completed a check, or when its last result
	// aged past max_age (§5.4.4); a push monitor holds it only before its first
	// heartbeat, because a missed heartbeat deadline is DOWN, not UNKNOWN
	// (§5.4.4).
	StateUnknown State = "UNKNOWN"
	// StateDegraded is group-only (§5.4.1): the resource is available but has
	// lost configured redundancy, or exceeds the parent's tolerate_degraded
	// budget (§6.4). A leaf monitor has no redundancy to lose and never holds
	// this state.
	StateDegraded State = "DEGRADED"
	// StateExcluded: the resource is disabled or removed, contributes nothing
	// to group evaluation, and is never DOWN (§5.4.5). It is a presentation
	// state for a configured resource, not an evaluated one.
	StateExcluded State = "EXCLUDED"
)

// ResultClass is the diagnostic classification of one check execution
// (§5.4.3). It is stored with the result, exposed by the API and available to
// notification templates; it never alters state — every non-ok class is DOWN.
type ResultClass string

const (
	// ResultOK: the check completed and all assertions passed.
	ResultOK ResultClass = "ok"
	// ResultAssertionFailed: HTTP status, body match or exit code indicates
	// unhealthy.
	ResultAssertionFailed ResultClass = "assertion_failed"
	// ResultUnreachable: connection refused, DNS failure, no route, ICMP no
	// reply.
	ResultUnreachable ResultClass = "unreachable"
	// ResultTimeout: the check exceeded its timeout.
	ResultTimeout ResultClass = "timeout"
	// ResultConfigError: missing executable, bad path, invalid configuration,
	// lost capability.
	ResultConfigError ResultClass = "config_error"
	// ResultInternalError: an unexpected daemon fault during the check.
	ResultInternalError ResultClass = "internal_error"
)

// ResourceKind discriminates the two row owners of the shared transition table
// and of state_intervals (§6.6, §8.1).
type ResourceKind string

const (
	// KindMonitor is a leaf monitor.
	KindMonitor ResourceKind = "monitor"
	// KindGroup is a group evaluated over its children (§6.2).
	KindGroup ResourceKind = "group"
)

// ResourceRef identifies one monitor or group by kind and stable identifier.
// Monitors and groups share identifier space nowhere they could be confused —
// both transitions and state_intervals carry the kind — so a bare ID is never
// enough to name a resource (§4.4, §6.6).
type ResourceRef struct {
	Kind ResourceKind
	ID   string
}

// Policy is a group's evaluation policy (§6.2).
type Policy string

const (
	// PolicyAll is fail-closed: DOWN if any child is DOWN, UNKNOWN if any child
	// is UNKNOWN, UP when every child is UP or DEGRADED (§6.2).
	PolicyAll Policy = "all"
	// PolicyAny is satisfied by availability: UP when every enabled child is UP
	// or DEGRADED, DEGRADED when the available count reaches the floor, UNKNOWN
	// when only the UNKNOWN children reach it, and DOWN otherwise (§6.2). Lost
	// redundancy is reported by the §6.4 tolerance pass, whose default for ANY
	// is 0.
	PolicyAny Policy = "any"
	// PolicyQuorum is satisfied by k enabled children (§6.2).
	PolicyQuorum Policy = "quorum"
	// PolicyWeighted is quorum expressed as a sum of child weights (§6.2).
	PolicyWeighted Policy = "weighted"
)

// Cause is transitions.cause: what produced a transition (§6.6). It is what
// makes a transition attributable — in particular, a monitor that went UNKNOWN
// without a check carries CauseStaleness (§5.4.4).
type Cause string

const (
	// CauseCheck: the transition was produced by a completed check.
	CauseCheck Cause = "check"
	// CauseStaleness: the transition was produced by the staleness pass because
	// an active probe's observation aged past max_age. With CauseDeadline it is
	// one of the two expiry transitions that require no check execution
	// (§5.4.4, D5); the staleness pass writes both.
	CauseStaleness Cause = "staleness"
	// CauseReload: the transition was produced by applying configuration.
	CauseReload Cause = "reload"
	// CauseDeadline: the transition was produced by a push monitor's missed
	// heartbeat deadline (§5.4.2, §5.4.4).
	CauseDeadline Cause = "deadline"
)

// Transition mirrors one row of the unified transitions table (§6.6). Monitors
// and groups share this table so that the SSE stream has a single monotonic
// event ID across both resource kinds; ID is that event ID.
type Transition struct {
	ID               int64
	ResourceKind     ResourceKind
	ResourceID       string
	FromState        State // "" when there is no previous state
	ToState          State
	At               time.Time // UTC
	ConfigGeneration int64
	Cause            Cause
}

// Interval mirrors one row of state_intervals (§8.1). Availability is computed
// by summing closed intervals, not by counting result rows, so the interval row
// that a transition closes is written in the same transaction as the transition
// row (§8.1).
type Interval struct {
	ResourceKind     ResourceKind
	ResourceID       string
	State            State
	StartAt          time.Time
	EndAt            time.Time // zero = open interval
	ConfigGeneration int64
}
