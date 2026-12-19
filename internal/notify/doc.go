// Package notify records incidents and delivers their notifications (§9).
//
// # Lifecycle
//
// Manager observes committed transitions through the engine's TransitionSink
// (§9.4). It writes an incident and its notification jobs in one store
// transaction, before any delivery is attempted (§9.3); a later transition
// either dedups against the open incident or resolves it. A failure in this
// package is logged and never returned: the transition it describes has already
// committed and notification problems must not change resource state.
//
// Dispatcher drains the queued jobs of §9.3 in oldest-first order, delivering
// to a bounded number of destinations concurrently while keeping each
// destination's jobs serialized. Before each delivery it applies, in order: an
// active silence, group roll-up, the coalescing window — keyed per destination,
// incident and event type — and the per-destination rate limit. Every
// suppression is a terminal job outcome and is never deferred, because deferring
// a storm would merely move it one window later (§9.3, §14.3). Delivery
// failures are retried within a bounded budget and recorded as last_error; they
// never propagate out of Tick.
//
// Silence suppresses delivery only. It never prevents an incident or a job from
// being written, and it never changes monitor or group state (§9.1).
//
// # Template variables
//
// Webhook URL, header values and body, and every script argument, are
// text/template templates evaluated with TemplateData. Exactly these variables
// are exposed (§9.2); no other process state is reachable:
//
//	.Event          "opened" or "resolved"
//	.ResourceID     monitor or group id
//	.ResourceKind   "monitor" or "group"
//	.ResourceName   display name (the id for a group)
//	.PreviousState  state before the transition, "" when none
//	.NewState       state after the transition
//	.At             transition time (time.Time, UTC)
//	.IncidentID     incident id (int64)
//	.ResultClass    result_class of the observation (§5.4.3)
//	.Class          derived incident class: "config_error" or "target_unreachable"
//	.Diagnostic     bounded diagnostic, already redacted by the checker
//	.Cause          what produced the transition: "check", "staleness",
//	                "deadline" or "reload" (§6.6)
//	.Probe          probe name (the configured risu.name, or "local")
//
// # Canonical payload
//
// The default webhook body, RISU_EVENT_JSON and the script's stdin are the
// canonical JSON event, with these keys (§9.3):
//
//	event, incident_id,
//	resource{id,kind,name},
//	previous_state, new_state, at,
//	result_class, class, diagnostic, cause,
//	probe{id,name}
//
// diagnostic is bounded to 500 bytes. at is RFC 3339 in UTC (§10.1). cause is
// what distinguishes a missed heartbeat deadline from a reported failure.
//
// # Credentials
//
// Delivery outcomes and logs name destinations by id and never include tokens,
// URL userinfo or a full payload. last_error is bounded to 500 bytes.
package notify
