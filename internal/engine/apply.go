package engine

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
	"github.com/sodawithoutsparkles/uptime-risu/internal/state"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// runCheck executes one check and applies its outcome (§2.2 steps 4–6).
//
// cfg is the monitor configuration captured by the scheduler under e.mu when
// the execution was admitted. An applied reload replaces a run's cfg pointer,
// so the execution completes against the configuration it started with rather
// than racing the swap; applyOutcome then decides whether the run is still the
// one the engine owns before adopting anything.
//
// The execution timestamp is the instant the scheduler started the monitor, not
// the instant the result came back: it is the same instant the result row and
// the transition it may produce carry, so the interval boundary and the
// observation agree (§8.1).
//
// The monitor's declared type selects the checker (§5.2). Each check gets a
// deadline of its own on top of the caller's context, so a target that never
// answers cannot hold an execution slot forever (§3.1 bounded execution, §7).
//
// generation is the configuration generation startDue captured when it admitted
// this execution (D12.2). It is carried through unchanged so the result row is
// attributed to the configuration the check actually ran against, whether that
// configuration is still the one in force, was replaced, or its monitor was
// removed.
func (e *Engine) runCheck(ctx context.Context, m *monitorRun, cfg *config.Monitor, at time.Time, generation int64) {
	// The check gets a deadline of its own on top of the caller's context: a
	// target that never answers must not hold an execution slot forever
	// (§3.1 bounded execution, §7).
	runCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	var out check.Outcome
	// The effective source is a plain canonical string on the resolved monitor;
	// parse it once per execution. The loader is the validating gate, so a parse
	// failure here can only mean a hand-built configuration. Fail closed with a
	// config_error instead of running the check from the route default: a source
	// the operator asked for must never be silently dropped.
	source, sourceErr := checkSource(cfg.SourceAddress)
	if sourceErr != nil {
		out = sourceConfigError()
	} else {
		switch cfg.Type {
		case config.MonitorTypeHTTP:
			out = check.HTTP(runCtx, check.HTTPCheck{
				URL:    cfg.HTTP.URL,
				Method: cfg.HTTP.Method,
				// An empty ExpectStatus means any 2xx, not "no assertion" (§5.2): a
				// successful HTTP response is not sufficient if configured health
				// assertions fail.
				Headers:         cfg.HTTP.Headers,
				Body:            cfg.HTTP.Body,
				ExpectStatus:    checkStatusRanges(cfg.HTTP.ExpectStatus),
				ExpectBody:      cfg.HTTP.ExpectBody,
				ExpectBodyRegex: cfg.HTTP.ExpectBodyRegex,
				FollowRedirects: cfg.HTTP.FollowRedirects,
				MaxRedirects:    cfg.HTTP.MaxRedirects,
				Timeout:         cfg.Timeout,
				AllowPrivate:    cfg.AllowPrivate,
				Source:          source,
				JSONMetadata:    cfg.RichMetadata == config.RichMetadataJSON,
			})
		case config.MonitorTypeTCP:
			out = check.TCP(runCtx, check.TCPCheck{
				Socket:       cfg.TCP.Socket,
				Target:       cfg.TCP.Target,
				Port:         cfg.TCP.Port,
				Timeout:      cfg.Timeout,
				AllowPrivate: cfg.AllowPrivate,
				Source:       source,
			})
		case config.MonitorTypeICMP:
			// PingPath is empty: the checker resolves `ping` from PATH itself,
			// which is the §5.2 contract and the only form the engine needs.
			out = check.ICMP(runCtx, check.ICMPCheck{
				Target:       cfg.ICMP.Target,
				Count:        cfg.ICMP.Count,
				Timeout:      cfg.Timeout,
				Dialect:      cfg.ICMP.Dialect,
				RichMetadata: cfg.RichMetadata == config.RichMetadataICMP,
				AllowPrivate: cfg.AllowPrivate,
				Source:       source,
			})
		case config.MonitorTypeDNS:
			// DigPath is empty: the checker resolves `dig` from PATH itself,
			// mirroring ICMP's ping resolution above.
			out = check.DNS(runCtx, check.DNSCheck{
				Target:        cfg.DNS.Target,
				RecordType:    cfg.DNS.RecordType,
				Server:        cfg.DNS.Server,
				ExpectRCode:   cfg.DNS.ExpectRCode,
				ExpectAnswers: cfg.DNS.ExpectAnswers,
				MinAnswers:    cfg.DNS.MinAnswers,
				Timeout:       cfg.Timeout,
				RichMetadata:  cfg.RichMetadata == config.RichMetadataDNS,
				AllowPrivate:  cfg.AllowPrivate,
				Source:        source,
			})
		case config.MonitorTypeTLS:
			// The TLS check runs in process (§5.2): no Roots are injected here, so
			// the chain is verified against the system trust store and the child-
			// process budget is not involved.
			out = check.TLS(runCtx, check.TLSCheck{
				Target:       cfg.TLS.Target,
				Port:         cfg.TLS.Port,
				ServerName:   cfg.TLS.ServerName,
				MinDays:      cfg.TLS.MinDays,
				Timeout:      cfg.Timeout,
				RichMetadata: cfg.RichMetadata == config.RichMetadataTLS,
				AllowPrivate: cfg.AllowPrivate,
				Source:       source,
			})
		case config.MonitorTypeScript:
			out = check.Script(runCtx, check.ScriptCheck{
				Command:      cfg.Script.Command,
				Args:         cfg.Script.Args,
				Timeout:      cfg.Timeout,
				JSONMetadata: cfg.RichMetadata == config.RichMetadataJSON,
			})
		default:
			// Defensive: schedulable() populates exactly the block matching the
			// declared type, so this is unreachable for a scheduled monitor. It
			// exists so a mis-resolved monitor costs one execution, not a panic.
			e.log.Warn("monitor has no check block for its type; execution skipped",
				"monitor", cfg.ID, "type", cfg.Type)
			return
		}
	}

	// §3.2: a shutdown must never look like a mass timeout or DOWN. A result
	// that arrives while the daemon is stopping is neither recorded nor
	// stepped, because the check did not observe anything the operator asked
	// for — the daemon cancelled it.
	if ctx.Err() != nil {
		e.log.Info("check finished during shutdown; not recorded", "monitor", cfg.ID)
		return
	}

	// §5.5: a warning is diagnostic, not health. It is logged with the monitor
	// id and never changes OK, Class or the monitor's state. The same warning on
	// the same monitor is logged at most once per warningLogInterval: it repeats
	// on every check until the configuration is fixed, and the repeat says
	// nothing new while it buries unrelated lines.
	if out.Warning != "" && e.warnLimiter.allow(e.clk.Monotonic(), cfg.ID, out.Warning) {
		e.log.Warn("check produced a warning", "monitor", cfg.ID, "warning", out.Warning)
	}

	e.applyOutcomeWithGeneration(ctx, m, cfg, at, out, generation)
}

// generationCurrent is the sentinel that tells applyOutcomeWithGeneration to
// record the configuration generation in force at apply time. Real generations
// are 1 or more (0 is the legacy value of a row written before the column
// existed), so a negative value cannot collide with one.
//
// Only synthetic callers — tests driving the apply path directly — use it. The
// scheduled and push paths always pass the generation they captured when they
// admitted the observation (D12.2).
const generationCurrent int64 = -1

// applyOutcome records one result for the configuration currently in force and
// steps the monitor's state machine (§2.2 steps 5–6).
//
// It is the synthetic-caller wrapper: it resolves the generation under e.mu at
// apply time and delegates to applyOutcomeWithGeneration. The scheduler and the
// push ingest path call that method directly with the generation they captured
// when they admitted the observation, because "the generation now" is the wrong
// answer for a check that was admitted earlier — in particular for a late result
// of a monitor a reload has since REMOVED, whose run keeps its configuration
// pointer and would otherwise be mistaken for a current one.
func (e *Engine) applyOutcome(ctx context.Context, m *monitorRun, cfg *config.Monitor, at time.Time, out check.Outcome) (bool, error) {
	return e.applyOutcomeWithGeneration(ctx, m, cfg, at, out, generationCurrent)
}

// applyOutcomeWithGeneration records one result, attributed to generation, and
// steps the monitor's state machine (§2.2 steps 5–6).
//
// generation is the configuration generation the observation was admitted under,
// captured at admission by the caller (D12.2). It is recorded on the result row
// whether or not the outcome is adopted, so a check that started under the
// previous configuration — including one whose monitor was removed or replaced —
// stays evidence about that configuration and never seeds the next one's
// hysteresis counters.
//
// cfg is the monitor configuration the scheduler captured when it admitted this
// execution. It is not re-read from the run: an applied reload may have replaced
// the run's configuration while the check was in flight, and this outcome was
// produced against the configuration the check started with. The identity check
// below is what decides whether that outcome may still be adopted.
//
// Every fault in this path is logged and left for the next check, because
// §3.2/invariant 4 require exactly that: a storage fault must never be able to
// transition a monitor, so a state change is adopted only after it is durable.
//
// §3.2 also closes the shutdown window here: the check's own result is an
// observation that is kept, but adopting the state change it would produce is
// exactly what a shutdown must not do (see the re-check below).
//
// recorded reports whether the observation was adopted for the live
// configuration, i.e. whether a caller may report success. It is not a
// statement about the result row: RecordCheck also stores outcomes rejected by
// the identity check. The push ingest route must not acknowledge a
// heartbeat whose observation was not adopted: for a dead-man's switch a
// silently lost heartbeat is a false "still alive".
//
// So false is not the same as "nothing was written". The reload/replaced guard
// returns (false, nil) after the result row was stored — the row is durable,
// the monitor was just replaced or reconfigured mid-flight, so the state was
// not adopted. Only a shutdown or store fault returns false with a non-nil err,
// which carries the fault so the caller can answer 5xx and let the sender
// retry. A transition failure is (true, err): the history row is durable, the
// state change is not, and the next observation retries it.
func (e *Engine) applyOutcomeWithGeneration(ctx context.Context, m *monitorRun, cfg *config.Monitor, at time.Time, out check.Outcome, generation int64) (bool, error) {
	// Re-check the run context at the top, before anything is written. A
	// SIGTERM that landed between runCheck's check and this call must not let a
	// cancelled observation into the store at all (§3.2).
	if ctx.Err() != nil {
		e.log.Info("check finished during shutdown; not recorded", "monitor", cfg.ID)
		return false, ctx.Err()
	}

	result := store.CheckResult{
		MonitorID:        cfg.ID,
		At:               at,
		LatencyMS:        out.Latency.Milliseconds(),
		Class:            out.Class,
		OK:               out.OK,
		Err:              out.Err,
		Metadata:         metadataJSON(out.Metadata),
		ConfigGeneration: generation,
	}

	// Decide and persist the outcome under the same lock as a reload or
	// deadline. A presentation-only reload can replace cfg without changing
	// generation. A deadline while already DOWN resets recovery without
	// writing a transition.
	e.mu.Lock()
	defer e.mu.Unlock()
	if generation == generationCurrent {
		result.ConfigGeneration = e.configGeneration
	}
	if e.monitors[cfg.ID] != m || m.cfg != cfg {
		result.Disposition = store.ResultSuperseded
	} else if cfg.Type == config.MonitorTypePush && m.ms.State == model.StateDown && !m.observed {
		result.Disposition = store.ResultAfterDeadline
	}
	if err := e.st.RecordCheck(ctx, result); err != nil {
		e.log.Error("record check failed; keeping the previous state",
			"monitor", cfg.ID, "error", err)
		return false, err
	}

	if result.Disposition == store.ResultSuperseded {
		e.log.Info("recorded result for a superseded monitor configuration", "monitor", cfg.ID)
		return false, nil
	}

	prev := m.ms
	next := state.Step(prev, out.OK, out.Class, thresholds(cfg))
	recordObservation := func() {
		// The diagnostic fields describe the latest result and are updated even
		// when it does not change the state: result_class never alters state
		// (§5.4.3). The observation is also what staleness ages from: recording
		// a result is exactly recording that the monitor was observed now, on
		// the monotonic axis, so the runtime age decision starts from this
		// instant (§5.4.4).
		m.observed = true
		m.observedMono = e.clk.Monotonic()
		m.lastClass, m.lastAt = out.Class, at
		m.latencyMS, m.errText = out.Latency.Milliseconds(), out.Err
	}
	// pending is the committed monitor transition, if any, with the committed id
	// the durable sink work needs. The sink is called only after the ancestor
	// pass, so a parent group's incident exists before the child's notification
	// job can be dispatched (§9.3 roll-up).
	var pending *model.Transition
	var pendingID int64
	var pendingSink *sinkRef
	// transitionErr is reported after the ancestor pass: the result row above is
	// durable, so the outcome is "recorded, state not adopted".
	var transitionErr error
	// groupAt is the observation time the ancestor pass runs with. It is the
	// transition's clamped time when this outcome committed one, so a group
	// transition can never be dated before the child transition that caused it
	// (D10.3); otherwise it is the plain execution time.
	groupAt := at
	if next.State == prev.State {
		recordObservation()
		// Held: only the counters advance, so the raw result never leaks into
		// group evaluation (§5.4.2).
		m.ms = next
	} else {
		// §3.2, second shutdown re-check: the result row just written is a
		// historical observation of a check that did complete, so it is kept,
		// but adopting the state change it implies during shutdown is exactly
		// what §3.2 forbids — a stopping daemon must never appear to change
		// state. The transition is therefore skipped (nothing is adopted, and
		// nothing is published) and the next check re-derives the state from
		// the observations, so no information is lost. The group pass is
		// skipped for the same reason: it too can adopt a state change.
		if e.beforeApplyTransition != nil {
			e.beforeApplyTransition()
		}
		// The seam above is a test hook that can simulate a reload swap at the
		// exact instant between deciding and writing. Production reloads take
		// e.mu, so they cannot interleave here; the identity check keeps the
		// forced test honest about the same rule.
		if e.monitors[cfg.ID] != m || m.cfg != cfg {
			e.log.Info("monitor was removed, replaced or reconfigured before its transition could be written; keeping the previous state",
				"monitor", cfg.ID, "from", prev.State, "to", next.State)
			return false, nil
		}
		if err := ctx.Err(); err != nil {
			e.log.Info("shutdown between recording and transition; keeping the previous state",
				"monitor", cfg.ID, "from", prev.State, "to", next.State)
			return false, err
		}
		recordObservation()
		// D10.3: a transition's At is clamped to the open interval's start. A
		// slow check can complete after the staleness pass already committed a
		// newer transition; applying its earlier execution time would close
		// that newer interval before it opened (end < start). The result row
		// keeps the execution time — only the transition moves forward. The
		// interval's start is the resource's last committed transition time, so
		// this makes the reconstructed intervals monotonic.
		trAt := at
		if !m.intervalStart.IsZero() && trAt.Before(m.intervalStart) {
			trAt = m.intervalStart
		}
		t := model.Transition{
			ResourceKind: model.KindMonitor,
			ResourceID:   cfg.ID,
			// "" when the monitor was never checked: there is a first state,
			// and it has no predecessor (§6.6, §5.4.4).
			FromState:        prev.State,
			ToState:          next.State,
			At:               trAt,
			ConfigGeneration: e.configGeneration,
			Cause:            model.CauseCheck,
		}
		// ONE sink snapshot decides both the durable pending row and, after the
		// group pass, whether this transition enters the delivery queue. Reading
		// it again at delivery time would let a swap between the write and the
		// queue decision lose the work (see recordTransition).
		pendingSink = e.sink.Load()
		id, err := e.applyTransition(ctx, t, sinkWork(pendingSink, out.Class, out.Err))
		if err != nil {
			// The write path is broken: no state change is adopted and nothing
			// is published, so the snapshot and the durable log cannot
			// disagree. The next check retries from the same previous state
			// (§3.2, §10.3).
			e.log.Error("monitor transition failed; keeping the previous state",
				"monitor", cfg.ID, "from", prev.State, "to", next.State, "error", err)
			transitionErr = err
		} else {
			m.ms = next
			m.intervalStart = t.At
			groupAt = t.At
			e.publish(t, id)
			pending = &t
			pendingID = id
		}
	}

	// §2.2 step 6, §6.6: every recorded check makes its ancestors observable,
	// even when the monitor's own state did not move. A group transition that
	// a storage fault left unwritten is retried by the next completed check
	// (§3.2), instead of waiting for a child transition that may never come.
	// reevaluateGroups writes nothing when the evaluated group state already
	// matches the adopted one, so this adds no duplicate rows.
	//
	// The child's transition sink call runs AFTER this pass: the group incident
	// a child belongs to must exist before the dispatcher can see the child's
	// job, or roll-up would race the delivery (§9.3).
	e.reevaluateGroups(ctx, cfg.ID, groupAt, model.CauseCheck)

	if pending != nil {
		e.recordTransition(ctx, pendingID, pendingSink, *pending, out.Class, out.Err)
	}

	// The observation is durable and adopted: it is now safe to hand it to the
	// live result stream (§10.3). Publishing happens after the transition write
	// and the group pass so a client never learns of a result whose state the
	// snapshot cannot yet show. A transition write failure still publishes: the
	// result row and the diagnostic fields were adopted, and the event reports
	// the state the engine actually holds.
	e.publishResult(m, at, out.Class, out.Latency.Milliseconds(), out.Err)
	return true, transitionErr
}

// publish hands one committed transition to the bus (§10.3). It is called only
// after the transaction that wrote the transition committed, so a rolled-back
// write produces no event.
func (e *Engine) publish(t model.Transition, id int64) {
	e.bus.Publish(bus.Event{
		ID:         id,
		Kind:       t.ResourceKind,
		ResourceID: t.ResourceID,
		From:       t.FromState,
		To:         t.ToState,
		At:         t.At,
		Cause:      t.Cause,
	})
}

// publishResult hands one committed, adopted result to the live result stream
// (§10.3). It must be called with e.mu held: m.ms, m.next and schedulability
// are read here, and the state is the one this result left behind.
//
// A result is published only after RecordCheck committed and the outcome was
// adopted; a result rejected by the in-flight identity check returns before this
// point and is never published. NextCheckAt is the scheduled slot for an active
// probe and the zero time for a monitor that is not scheduled (push, disabled).
func (e *Engine) publishResult(m *monitorRun, at time.Time, class model.ResultClass, latencyMS int64, errText string) {
	var next time.Time
	if m.schedulable() {
		next = m.next
	}
	e.bus.PublishResult(bus.Result{
		MonitorID:   m.cfg.ID,
		At:          at,
		State:       m.ms.State,
		Class:       class,
		LatencyMS:   latencyMS,
		Err:         model.BoundedDiagnostic(errText),
		NextCheckAt: next,
	})
}

// recordTransition is the single funnel from a committed transition to the
// optional sink (§9.3, finding 1). id is the committed transitions.id; class and
// diagnostic describe the observation that produced it and are both empty for a
// group transition. ref is the sink snapshot taken at the transition write — the
// SAME snapshot that decided whether a durable pending row was written.
//
// ref nil means no sink existed at the write: no pending row was written and
// this call queues nothing, even if a sink has since been installed. ref
// non-nil means the work is durable and must enter the queue even if the
// currently installed sink has changed or been removed; deliverSink resolves
// the current sink when it actually delivers.
//
// Splitting these two decisions — snapshot for queueing, current sink for
// delivery — is what closes the two loss windows: work cannot be delivered
// without a durable row, and work with a durable row cannot be forgotten in
// memory when SetTransitionSink(nil) races the commit.
func (e *Engine) recordTransition(ctx context.Context, id int64, ref *sinkRef, t model.Transition, class model.ResultClass, diagnostic string) {
	if ref == nil {
		return
	}
	e.enqueueSink(ctx, sinkResource{kind: t.ResourceKind, id: t.ResourceID}, pendingSinkTransition{
		id:         id,
		t:          t,
		class:      class,
		diagnostic: diagnostic,
	})
}

// checkSource parses a resolved monitor's effective source address. Empty means
// the route default. The configuration layer validated the literal, so an error
// here can only come from a hand-built configuration; the caller must fail
// closed rather than silently use the route default.
func checkSource(raw string) (*netguard.Source, error) {
	if raw == "" {
		return nil, nil
	}
	return netguard.ParseSource(raw)
}

// sourceConfigError is the fixed, non-echoing outcome for an unparsable
// source_address on a hand-built configuration. No check is executed: the
// configured egress is unknown, so any result would describe a different
// connection than the one the operator asked for.
func sourceConfigError() check.Outcome {
	return check.Outcome{
		OK:       false,
		Class:    model.ResultConfigError,
		Err:      "source_address is not a valid address; the configuration layer rejected it",
		Metadata: map[string]any{},
	}
}

// checkStatusRanges converts the resolved config ranges into the checker's
// plain Range type. The two types are deliberately separate so internal/check
// does not import internal/config.
func checkStatusRanges(ranges []config.Range) []check.Range {
	if len(ranges) == 0 {
		return nil
	}
	out := make([]check.Range, len(ranges))
	for i, r := range ranges {
		out[i] = check.Range{Lo: r.Lo, Hi: r.Hi}
	}
	return out
}

// metadataByteLimit is the stored rich-metadata cap (§5.5). The history API
// enforces the same bound when projecting a result; storing above it would make
// the row invisible there instead of merely oversized.
const metadataByteLimit = 8 << 10

// metadataJSON renders a check's rich metadata (§5.5) for the results row.
// Most checks extract none, so the common case stores "" rather than an empty
// object, and an unrenderable map is dropped rather than failing the check.
// ICMP, DNS, TLS and JSON metadata are the producers (§5.2, §5.5).
//
// The serializer enforces the 8 KiB cap itself rather than relying on the
// history projection: a stored row above the API cap would disappear from
// include=results entirely. When an oversize map arrives, keys are considered
// in sorted order and dropped when the object would exceed the cap, so which
// keys survive is deterministic; a single value that cannot fit alone leaves
// no metadata.
func metadataJSON(md map[string]any) string {
	if len(md) == 0 {
		return ""
	}
	encoded, err := json.Marshal(md)
	if err != nil {
		return ""
	}
	if len(encoded) <= metadataByteLimit {
		return string(encoded)
	}

	keys := make([]string, 0, len(md))
	for key := range md {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	fitted := make(map[string]any, len(md))
	for _, key := range keys {
		fitted[key] = md[key]
		encoded, err := json.Marshal(fitted)
		if err != nil {
			return ""
		}
		if len(encoded) > metadataByteLimit {
			delete(fitted, key)
		}
	}
	if len(fitted) == 0 {
		return ""
	}
	encoded, err = json.Marshal(fitted)
	if err != nil {
		return ""
	}
	return string(encoded)
}
