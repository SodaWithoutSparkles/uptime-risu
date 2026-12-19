package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/eval"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// Reconfigure atomically applies a new resolved configuration to a running
// engine (D-REL, §6.6).
//
// It compares two fingerprints. The semantic one (Config.Fingerprint) covers
// everything that can alter evaluation or history; the presentation one
// (Config.PresentationFingerprint) adds the fields that are only displayed — a
// monitor's name and the published flags. It returns applied=false and a nil
// error only when both match the configuration currently applied: reloading an
// identical configuration changes nothing observable, not even
// config_generation. Environmental warnings are the one exception: they are not
// part of either fingerprint and always reflect the most recent successful
// load, so a no-op reload still adopts the incoming configuration's Warnings
// (§4.3) without replacing the configuration or bumping the generation.
//
// When the semantic fingerprint differs, it bumps the generation exactly once,
// persists the new generation, semantic fingerprint and generation boundary —
// the start instant and the results.id watermark — in one store transaction
// (D11.2), and only then swaps the runtime state. A store failure therefore
// leaves the last-known-good runtime fully intact and returns an error; there is
// no partially applied configuration. When only the presentation fingerprint
// differs, the new configuration is applied — so the snapshot and the public
// view show the new name or published state — but the generation is unchanged
// and the stored fingerprint and boundary are untouched, because no transition
// or state interval depends on it. Either way a reload is one atomic swap.
//
// Unchanged monitor and group ids keep their runtime state: the state machine,
// last observation and scheduler bookkeeping survive, and only the
// configuration pointer is replaced. The hysteresis counters survive too,
// unless the reload changes the check's own semantics — type, target/request
// identity, an assertion or the timeout — in which case they are cleared
// (sameCheckSemantics). The monitor's current state is never rewritten by the
// reload itself; the next result re-evaluates from the first observation. A
// changed interval, timeout or max_age reschedules a schedulable monitor from
// its last observation; new and newly schedulable monitors (disabled → enabled
// for a probe type, or an enabled push → active type transition) are due
// immediately; removed monitors disappear from the schedule. Groups keep their
// state, evidence and degraded-child count, with membership and policy
// recomputed from the new configuration.
//
// After a semantic swap, one full child-before-parent group pass runs while
// e.mu is still held, so a snapshot can never observe the new graph with the old
// group verdicts. It writes a transition only where the verdict really changed.
// A presentation-only swap runs no group pass: no verdict can depend on it.
//
// A check that was in flight when its monitor was removed, replaced or
// reconfigured still records its result row, but applyOutcomeWithGeneration
// detects the pointer mismatch under e.mu and adopts no state and publishes
// nothing. The check observed the old URL, thresholds or cadence, so its
// outcome says nothing about the new semantics. Waiting for a superseded
// in-flight check also clears its recorded lag and, when the replacement slot
// is already due, treats that replacement like a fresh due slot.
//
// Reconfigure serialises with Run and with every check on e.mu, so it must not
// be called concurrently with itself. The daemon's reload path already
// serialises reloads (D-REL).
func (e *Engine) Reconfigure(ctx context.Context, cfg *config.Config) (bool, error) {
	if cfg == nil {
		return false, errors.New("engine: reconfigure with nil configuration")
	}
	fingerprint := cfg.Fingerprint()
	presentationFingerprint := cfg.PresentationFingerprint()

	e.mu.Lock()
	defer e.mu.Unlock()

	semanticChanged := fingerprint != e.configFingerprint
	presentationChanged := presentationFingerprint != e.configPresentationFingerprint
	if !semanticChanged && !presentationChanged {
		// Warnings are environmental, not part of the fingerprints: a reload
		// that found the same configuration may still have produced different
		// diagnostics (a command appeared in PATH, a host changed). Adopt them
		// in place — the configuration pointer, the generation and every
		// runtime graph stay exactly as they are. e.cfg is never nil: New
		// rejects a nil configuration.
		e.cfg.Warnings = append([]config.Diagnostic(nil), cfg.Warnings...)
		return false, nil
	}

	generation := e.configGeneration
	now := e.clk.Now()
	var generationWatermark int64
	if semanticChanged {
		generation++
		// The start of the new generation is stamped with the bump in one
		// transaction (D11.2) — the instant plus the results.id watermark, so a
		// result recorded in the same wall second but before the reload is not
		// mistaken for post-reload evidence. It is read here, under e.mu, where
		// no new check can be admitted.
		watermark, err := e.stampGenerationBoundary(ctx, generation, fingerprint, now)
		if err != nil {
			// Nothing has been mutated yet: the caller keeps the last-known-good
			// runtime and may retry the reload.
			return false, fmt.Errorf("engine: persist configuration state: %w", err)
		}
		generationWatermark = watermark
	}

	e.cfg = cfg
	e.rebuildRuns(cfg, generation, now)
	e.configGeneration = generation
	e.configPresentationFingerprint = presentationFingerprint
	if semanticChanged {
		e.configFingerprint = fingerprint
		e.generationStartedAt = now
		e.generationResultID = generationWatermark
		e.reevaluateAllGroups(ctx, now, model.CauseReload)
	}

	// A new monitor is due immediately, and a shortened interval may already be
	// due; the scheduler may be sleeping until the old earliest slot.
	e.signal()
	return true, nil
}

// rebuildRuns swaps the runtime graph in place, preserving the state of every
// unchanged id. The caller holds e.mu and, when the semantic fingerprint
// changed, has already persisted the new generation; generation is the value new
// groups and runs report, so a presentation-only swap passes the current one.
func (e *Engine) rebuildRuns(cfg *config.Config, generation int64, now time.Time) {
	monitors := make(map[string]*monitorRun, len(cfg.Monitors))
	monitorOrder := make([]string, 0, len(cfg.Monitors))
	for _, mc := range cfg.Monitors {
		run := e.monitors[mc.ID]
		if run == nil {
			// New monitor: due now, and flagged as the first execution because
			// there was no earlier slot it was promised against (§7).
			run = &monitorRun{cfg: mc, next: now, firstDue: true}
		} else {
			previous := run.cfg
			wasSchedulable := run.schedulable()
			if !sameCheckSemantics(previous, mc) {
				// The counters tallied results of a different check. Clear them
				// only; the monitor's current state is not rewritten by the
				// reload, so the next result re-evaluates from the first
				// observation under the new semantics (§5.1, spec decision 1).
				run.ms.ConsecutiveOK = 0
				run.ms.ConsecutiveFail = 0
			}
			run.cfg = mc
			cadenceChanged := previous.Interval != mc.Interval || previous.Timeout != mc.Timeout || previous.MaxAge != mc.MaxAge
			switch {
			case !wasSchedulable && run.schedulable():
				// A newly schedulable monitor has no earlier probe slot.
				run.next = now
				run.firstDue = true
				run.lag = 0
				run.blocked = false
			case run.schedulable() && ((run.running && previous != mc) || cadenceChanged):
				// An in-flight check against the old configuration cannot
				// supply the next observation. Only its scheduler releases it.
				if run.running && run.firstDue && previous.Interval == mc.Interval {
					// Preserve an already-pending immediate check while the old
					// execution drains instead of pushing it out from lastAt;
					// an interval change supersedes it.
					run.next = now
					run.lag = 0
				} else {
					run.next = reschedule(now, run.lastAt, mc.Interval)
					switch {
					case run.next.After(now):
						run.firstDue = false
						if run.running && previous != mc {
							// Clear stale lag from the superseded check while
							// keeping firstDue false so future slots still
							// report saturation lag.
							run.lag = 0
						}
					case run.running && previous != mc:
						// Waiting for the superseded check to finish is not
						// scheduler lag.
						run.firstDue = true
						run.lag = 0
					}
				}
				run.blocked = false
			}
		}
		// A reload loads the monitor again, so its heartbeat bucket starts full
		// (§10.1). This is explicit rather than keyed on the configuration
		// pointer: a reload may reuse and mutate the same *config.Monitor.
		run.pushBucket.reset()
		monitors[mc.ID] = run
		monitorOrder = append(monitorOrder, mc.ID)
	}

	groups := make(map[string]*groupRun, len(cfg.Groups))
	groupOrder := make([]string, 0, len(cfg.Groups))
	for _, gc := range cfg.Groups {
		run := e.groups[gc.ID]
		if run == nil {
			run = &groupRun{configGeneration: generation}
		}
		run.cfg = gc
		run.spec = eval.GroupSpec{
			Policy:          gc.Policy,
			QuorumThreshold: gc.QuorumThreshold,
			// The evaluator needs "unset" (0), not the effective display value
			// (§6.2.1); see buildRuns.
			DegradedFloor:    gc.EvaluatorDegradedFloor(),
			TolerateDegraded: gc.TolerateDegraded,
		}
		run.members = make([]memberRun, 0, len(gc.Members))
		for _, mem := range gc.Members {
			if !mem.Enabled {
				// EXCLUDED: contributes nothing to n or to any threshold (§5.4.5).
				continue
			}
			weight := mem.Weight
			if weight < 1 {
				weight = 1
			}
			run.members = append(run.members, memberRun{id: mem.ID, weight: weight})
		}
		groups[gc.ID] = run
		groupOrder = append(groupOrder, gc.ID)
	}

	e.monitors = monitors
	e.monitorOrder = monitorOrder
	e.groups = groups

	// Rebuild the reverse child→parents index from the new membership,
	// including disabled members, exactly as buildRuns does: it is also the
	// dependency graph orderGroups sorts.
	e.parents = make(map[string][]string)
	for _, gc := range cfg.Groups {
		for _, mem := range gc.Members {
			if !knownKind(mem.Kind) {
				continue
			}
			e.parents[mem.ID] = append(e.parents[mem.ID], gc.ID)
		}
	}
	e.groupOrder = e.orderGroups()

	// A group that has no open interval reports the current generation (§10.2),
	// matching what boot does for a group the store has no row for.
	for _, g := range e.groups {
		if g.configGeneration == 0 {
			g.configGeneration = generation
		}
	}
}

// reschedule returns when a monitor with the given new interval is next due:
// max(now, last observation + interval). A monitor that has never been observed
// is due now.
func reschedule(now, lastAt time.Time, interval time.Duration) time.Time {
	if lastAt.IsZero() {
		return now
	}
	next := lastAt.Add(interval)
	if next.Before(now) {
		return now
	}
	return next
}

// sameCheckSemantics reports whether a reload leaves the monitor's check
// semantics unchanged, which is what decides whether the hysteresis counters
// survive it (§5.1, spec decision 1).
//
// It is a deliberate, explicit comparison. The global configuration fingerprint
// answers a different question — "may any evaluation or history field differ?" —
// and is far too coarse here: it also moves for interval, max_age, rich
// metadata, thresholds and group membership, none of which changes what the
// check observes.
//
// A changed check is a different observation stream, so the counters that
// tallied the old stream are cleared. Reset fields:
//
//   - type, timeout and allow_private (the last can turn a config_error for a
//     private target into a real observation, which is a different result);
//   - the target/request identity of the selected block: HTTP url, method,
//     headers, body, redirect policy; TCP target, port, unix socket; TLS
//     target, port, server_name; DNS target, record_type, server; ICMP target,
//     count; script command, args;
//   - the health assertions: HTTP expect_status, expect_body,
//     expect_body_regex; TLS min_days; DNS expect_rcode, expect_answers,
//     min_answers. (The script exit-code contract is fixed: exit 0 is healthy,
//     so only command and args can change it.)
//
// Everything else is preserved: interval, max_age, name, published, enabled,
// rich_metadata, the failure/recovery thresholds, notification routing, the
// monitor's position in the configuration, and the metadata-only fields — the
// ICMP dialect and the push extract list. Both select what rich metadata is
// recorded, not what the check observes: push health comes from the state in
// the report, and the dialect only tells the metadata parser how to read the
// ping output. A nil monitor or a mismatched block cannot come from the
// loader; the comparison is total regardless, and a hand-built configuration
// with a missing block compares by presence alone.
func sameCheckSemantics(a, b *config.Monitor) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Type != b.Type || a.Timeout != b.Timeout || a.AllowPrivate != b.AllowPrivate ||
		a.SourceAddress != b.SourceAddress {
		return false
	}
	switch a.Type {
	case config.MonitorTypeHTTP:
		return sameHTTPCheck(a.HTTP, b.HTTP)
	case config.MonitorTypeTCP:
		return sameTCPCheck(a.TCP, b.TCP)
	case config.MonitorTypeICMP:
		return sameICMPCheck(a.ICMP, b.ICMP)
	case config.MonitorTypeDNS:
		return sameDNSCheck(a.DNS, b.DNS)
	case config.MonitorTypeTLS:
		return sameTLSCheck(a.TLS, b.TLS)
	case config.MonitorTypeScript:
		return sameScriptCheck(a.Script, b.Script)
	case config.MonitorTypePush:
		return samePushCheck(a.Push, b.Push)
	default:
		// An unrecognised type is rejected by configuration validation. Its
		// only check-semantic field is the type itself, compared above.
		return true
	}
}

func sameHTTPCheck(a, b *config.HTTP) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.URL == b.URL &&
		a.Method == b.Method &&
		a.Body == b.Body &&
		sameStringMap(a.Headers, b.Headers) &&
		a.ExpectBody == b.ExpectBody &&
		sameRegexp(a.ExpectBodyRegex, b.ExpectBodyRegex) &&
		sameStatusRanges(a.ExpectStatus, b.ExpectStatus) &&
		a.FollowRedirects == b.FollowRedirects &&
		a.MaxRedirects == b.MaxRedirects
}

func sameTCPCheck(a, b *config.TCP) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Socket == b.Socket && a.Target == b.Target && a.Port == b.Port
}

func sameICMPCheck(a, b *config.ICMP) bool {
	if a == nil || b == nil {
		return a == b
	}
	// Dialect selects the ping output parser used for rich metadata only; it
	// never changes OK or Class (§5.2, §5.5), so it is not check semantics.
	return a.Target == b.Target && a.Count == b.Count
}

func sameDNSCheck(a, b *config.DNS) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Target == b.Target &&
		a.RecordType == b.RecordType &&
		a.Server == b.Server &&
		a.ExpectRCode == b.ExpectRCode &&
		sameStringMultiset(a.ExpectAnswers, b.ExpectAnswers) &&
		a.MinAnswers == b.MinAnswers
}

func sameTLSCheck(a, b *config.TLS) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Target == b.Target &&
		a.Port == b.Port &&
		a.ServerName == b.ServerName &&
		a.MinDays == b.MinDays
}

func sameScriptCheck(a, b *config.Script) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Command != b.Command || len(a.Args) != len(b.Args) {
		return false
	}
	for i := range a.Args {
		// Arguments are positional: order is part of the command.
		if a.Args[i] != b.Args[i] {
			return false
		}
	}
	return true
}

func samePushCheck(a, b *config.Push) bool {
	if a == nil || b == nil {
		return a == b
	}
	// A push monitor's health comes from the state in the report; extract only
	// selects which report keys are recorded as metadata (§5.2, §5.5). Token is
	// the ingest credential, not part of the observation. No push field changes
	// what the check observes, so no push change resets the counters.
	return true
}

// sameStringMap compares two string maps by content, not by iteration order.
func sameStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// sameStringMultiset compares two string slices as multisets: reordering the
// same assertions (or extraction keys) changes nothing about the check.
func sameStringMultiset(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, s := range a {
		counts[s]++
	}
	for _, s := range b {
		counts[s]--
		if counts[s] < 0 {
			return false
		}
	}
	return true
}

// sameStatusRanges compares two accepted-status lists as sets of ranges. The
// order in which an operator lists them is not part of the assertion, and a
// duplicate range is the same assertion twice: writing "200" or "200-200" and
// then adding it again cannot change which responses are accepted, so it must
// not reset the counters. Both sides are deduplicated before they are compared.
func sameStatusRanges(a, b []config.Range) bool {
	setA := rangeSet(a)
	setB := rangeSet(b)
	if len(setA) != len(setB) {
		return false
	}
	for r := range setA {
		if _, ok := setB[r]; !ok {
			return false
		}
	}
	return true
}

// rangeSet collapses a status list to the set of ranges it asserts, discarding
// duplicates in the process.
func rangeSet(ranges []config.Range) map[config.Range]struct{} {
	set := make(map[config.Range]struct{}, len(ranges))
	for _, r := range ranges {
		set[r] = struct{}{}
	}
	return set
}

// sameRegexp compares two compiled body patterns by their source text. Two
// patterns with the same source are the same assertion; a nil pattern is the
// empty assertion and never equals a compiled one.
func sameRegexp(a, b *regexp.Regexp) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.String() == b.String()
}
