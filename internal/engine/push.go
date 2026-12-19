package engine

import (
	"context"
	"errors"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// Push heartbeat admission limits (§10.1). They are deliberately not
// configurable: the cap exists to keep one misbehaving sender from turning its
// heartbeat stream into an unbounded write load, not to tune per deployment.
const (
	// pushBurst is the bucket's capacity: a fresh monitor accepts this many
	// reports immediately.
	pushBurst = 10
	// pushRefillPerInterval is how many tokens are restored per monitor
	// interval, so an interval of 1s admits 2 reports per second in steady
	// state.
	pushRefillPerInterval = 2
)

// ErrPushRateLimited is returned by RecordPush when a monitor has already
// accepted its burst and has not refilled a token yet. The report was not an
// observation: nothing was stored and no state moved. The caller must answer it
// distinctly (429) so a sender backs off instead of retrying immediately.
var ErrPushRateLimited = errors.New("engine: push heartbeat rate limited")

// pushTokenBucket limits one push monitor's inbound heartbeats. It is a token
// bucket refilled from the engine's monotonic clock, never from the report's
// receive time: admission is an in-process decision, so a sender must not be
// able to influence it by choosing a timestamp.
//
// The zero value is a full bucket that starts counting at its first admission.
// rebuildRuns resets the bucket when a reload is applied, so a monitor starts
// with its whole burst again even when the reload reuses and mutates the same
// *config.Monitor pointer.
type pushTokenBucket struct {
	tokens      float64
	last        clock.Mono
	initialized bool
}

// reset makes the next admission start from a full bucket. The caller holds
// e.mu.
func (b *pushTokenBucket) reset() { *b = pushTokenBucket{} }

// allow refills the bucket for the monotonic elapsed time and, if a token is
// available, consumes one and reports true. It must be called under e.mu.
//
// Refill is continuous: elapsed/interval * pushRefillPerInterval tokens, capped
// at pushBurst. A zero or negative interval cannot come from the loader
// (MinInterval is 1s) but a hand-built configuration can carry one; it is
// treated as 1s so the bucket still refills instead of dividing by zero.
func (b *pushTokenBucket) allow(now clock.Mono, interval time.Duration) bool {
	if interval <= 0 {
		interval = time.Second
	}
	if !b.initialized {
		b.tokens, b.last, b.initialized = pushBurst, now, true
	} else if elapsed := now.Since(b.last); elapsed > 0 {
		b.tokens += pushRefillPerInterval * float64(elapsed) / float64(interval)
		if b.tokens > pushBurst {
			b.tokens = pushBurst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// RecordPush records one inbound heartbeat of a push monitor as an ordinary
// observation (§5.2, §5.4.4).
//
// A heartbeat is not a second writer path: it builds the check.Outcome the
// report implies and hands it to applyOutcome, so §5.4.2 hysteresis, the
// transition write, publication to the bus, the group roll-up and the
// notification sink are all reused exactly as they are for a probe result. The
// §3.2 rule that only a completed observation changes state still holds: the
// report *is* the observation for a monitor with no active probe.
//
// The reported state maps to a diagnostic without inventing one. A successful
// report is ResultOK; a reported failure is ResultAssertionFailed, because the
// sender asserted that its own work failed — it is not a probe error, so
// config_error and internal_error are never produced here. No latency is
// recorded (a heartbeat carries no round trip), and no synthetic error text is
// written: diagnostics come only from the report's metadata extras (§5.2).
//
// at is the report's receive time, and it is the instant the result row and any
// transition carry. A zero value is replaced with the engine clock's current
// reading: year 1 is not a persisted observation, and boot aging would treat it
// as fresh because no usable timestamp would survive (§5.4.4 "Boot").
//
// accepted is false, with a nil error, for an unknown id, a disabled monitor, a
// monitor that is not of type push, or a heartbeat dropped because a reload
// replaced or reconfigured the monitor between the guard and the apply path. The
// caller must map the first three to the same response and must not learn which
// (§10.1): a heartbeat is an ordinary observation for exactly the one kind of
// monitor that accepts it.
//
// A heartbeat above the monitor's admission rate is refused before any store
// write: accepted=false with ErrPushRateLimited, so the report is not an
// observation and its observed/state/history fields do not move. A monitor
// accepts pushBurst reports in a burst and then refills pushRefillPerInterval
// tokens per interval from the engine's monotonic clock, so the cap is
// independent of the report's at.
//
// The guard reads e.monitors under e.mu and releases it before entering the
// apply path, which takes e.mu itself (recursively locking it would deadlock).
// That leaves a narrow TOCTOU window: a reload may replace or reconfigure the
// monitor between the guard and applyOutcome's identity check. Such a heartbeat
// is dropped exactly like an in-flight check whose monitor was replaced — it
// says nothing about the new configuration — and accepted=false tells the
// sender its report was not recorded.
//
// accepted=true therefore means the observation was adopted: its state is live
// and its result row is durable. An error means the observation was not fully
// applied — the state change was not adopted, or the write itself failed — and
// the caller must not acknowledge the heartbeat: for a dead-man's switch that
// would let the sender stop retrying and the monitor go DOWN over a lost
// heartbeat. An error does not mean nothing was stored: applyOutcome can fail
// after RecordCheck has written the result row, so a retry may store a second
// result row for the same heartbeat. That duplicate is expected and harmless;
// history accepts it.
func (e *Engine) RecordPush(ctx context.Context, monitorID string, ok bool, metadata map[string]any, at time.Time) (bool, error) {
	e.mu.Lock()
	m := e.monitors[monitorID]
	if m == nil || !m.cfg.Enabled || m.cfg.Type != config.MonitorTypePush {
		e.mu.Unlock()
		return false, nil
	}
	// Admission is decided under the same guard as eligibility, on the engine's
	// monotonic axis. A refused heartbeat is not an observation: it consumes no
	// token and reaches neither the store nor the state machine.
	if !m.pushBucket.allow(e.clk.Monotonic(), m.cfg.Interval) {
		e.mu.Unlock()
		return false, ErrPushRateLimited
	}
	// Capture the configuration the heartbeat is judged against and the
	// configuration generation in force on ingest, while the lock is held
	// (D12.2). applyOutcomeWithGeneration's identity check decides whether the
	// configuration is still the one in force; the generation captured here is
	// recorded regardless, so a reload landing between judgment and apply cannot
	// relabel a heartbeat judged under the previous configuration.
	cfg := m.cfg
	generation := e.configGeneration
	e.mu.Unlock()

	if at.IsZero() {
		// Year 1 is not an observation: storing it would make boot aging treat
		// the heartbeat as fresh. The engine clock is the only fallback; a state
		// path must never read time.Now() (§5.4.4, invariant 9).
		at = e.clk.Now()
	}

	class := model.ResultOK
	if !ok {
		class = model.ResultAssertionFailed
	}

	return e.applyOutcomeWithGeneration(ctx, m, cfg, at, check.Outcome{
		OK:       ok,
		Class:    class,
		Latency:  0,
		Err:      "",
		Metadata: metadata,
	}, generation)
}
