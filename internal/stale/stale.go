package stale

import (
	"context"
	"log/slog"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
)

// Cadence is the fixed short cadence of the staleness pass. One sweep runs at
// the end of each full cadence, never early.
const Cadence = time.Second

// Expired is the pure stale boundary: an observation is stale iff elapsed >
// maxAge (§5.4.4). elapsed == maxAge is NOT stale — the observation is stale
// only once it has aged past max_age.
//
// maxAge <= 0 disables staleness, so max_age: 0 keeps the last observed state
// indefinitely (§5.4.2, §5.4.4). Negative elapsed time is not stale under a
// positive max_age.
func Expired(elapsed, maxAge time.Duration) bool {
	if maxAge <= 0 {
		return false
	}
	return elapsed > maxAge
}

// Pass runs the staleness sweep on a fixed cadence. It owns no resource state
// and writes nothing itself: sweep performs the expiry and returns the number
// of resources it transitioned, which the pass logs for observability.
//
// Pass is intentionally separate from the check path so that the single
// no-check transition remains auditable (§3.2, §5.4.6 invariant 8). It imports
// neither the store nor the engine, and nothing in a check, scheduler, storage
// or notifier failure path can reach it.
type Pass struct {
	clk   clock.Clock
	log   *slog.Logger
	sweep func(context.Context, time.Time) int
}

// New returns a staleness pass driven by clk. It panics if clk or sweep is nil.
// A nil log is accepted and discards output.
func New(clk clock.Clock, log *slog.Logger, sweep func(context.Context, time.Time) int) *Pass {
	if clk == nil {
		panic("stale: nil clock")
	}
	if sweep == nil {
		panic("stale: nil sweep")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Pass{clk: clk, log: log, sweep: sweep}
}

// Run drives the pass until ctx is canceled. On each full cadence it calls
// sweep with the current wall time, which the sweep uses as the transition
// timestamp; the age decision itself stays on the monotonic axis inside the
// engine. Sweep is never called once ctx is done, and Run returns normally.
//
// Run must be called at most once per Pass. Timing uses only clk.After, so a
// Fake clock fully controls the cadence in tests.
func (p *Pass) Run(ctx context.Context) {
	for {
		timer := p.clk.After(Cadence)
		select {
		case <-ctx.Done():
			return
		case <-timer:
		}

		// The timer and cancellation can become ready together. Observed
		// cancellation wins: no sweep may run after ctx is done.
		if ctx.Err() != nil {
			return
		}

		now := p.clk.Now()
		if n := p.sweep(ctx, now); n > 0 {
			p.log.Debug("staleness pass transitioned resources", "count", n, "at", now)
		}
	}
}
