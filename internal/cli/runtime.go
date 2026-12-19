package cli

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/api"
	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/maintenance"
	"github.com/sodawithoutsparkles/uptime-risu/internal/notify"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// reloadDebounce is D-REL's window: a burst of SIGHUPs yields one load, and a
// signal that arrives while a reload is already running opens exactly one more.
const reloadDebounce = 500 * time.Millisecond

// daemonRuntime owns every piece a reload can swap: the engine's configuration
// (through Reconfigure), the live access resolver, the API's configuration and
// public-status switch, and the notification manager and dispatcher.
//
// It implements reload.Applier. Apply serialises all swaps under mu, so two
// reloads can never interleave and a failed attempt never leaves a partially
// applied configuration. The new notification manager is installed on the
// engine, and the old dispatcher stopped, before Reconfigure runs: a group pass
// inside Reconfigure must be recorded by the new manager. Reconfigure owns the
// generation and its persistence, so a store failure aborts the reload before
// access, API or the runtime's configuration change, and Apply restores the
// previous notification stack (D-REL, §4.2).
type daemonRuntime struct {
	mu     sync.Mutex // serialises Apply, Start and Stop
	cfg    *config.Config
	eng    *engine.Engine
	st     *store.DB
	clk    clock.Clock
	access *authz.Swapper
	api    *api.Server
	log    *slog.Logger

	// runCtx is the daemon's run context, recorded by Start. A failed Apply
	// restarts the previous dispatcher on it, exactly as the replacement would
	// have run; the dispatcher is a child of the daemon, not of a reload.
	runCtx context.Context

	// sink is the transition sink this runtime most recently installed on the
	// engine. Apply remembers it before installing the new manager so a failed
	// Reconfigure can put the last-known-good notification stack back.
	sink engine.TransitionSink

	// window is the late-commit high-water mark shared with the maintenance
	// policy closure. Apply observes every configuration it installs, so the
	// mark does not depend on maintenance asking for a policy while a slow
	// monitor happens to be configured (D12.6).
	window *repairWindow

	// fingerprint and presentationFingerprint are the digests of the
	// configuration currently applied. Apply consults them before touching the
	// dispatcher: an identical reload must not stop (and restart) it, while
	// c-e of the reload sequence must happen before Reconfigure runs, i.e.
	// before Reconfigure could report whether it applied anything.
	fingerprint             string
	presentationFingerprint string
	// startNotifications starts the dispatcher for cfg, returning a stop func.
	// The stop func's argument is drain: true for shutdown, false for a reload.
	// It cancels the dispatcher and waits for it to return. The runtime
	// installs the manager on the engine itself, before the previous
	// dispatcher is stopped (D-REL); this seam only owns the dispatcher. It is
	// a field so a test can count restarts without a real dispatcher.
	startNotifications func(ctx context.Context, cfg *config.Config) (stop func(drain bool))
	stopNotifications  func(drain bool)
	stopped            bool
}

// newDaemonRuntime builds the runtime around an already-constructed engine,
// store, clock, access swapper and API server. The caller owns their lifetime;
// the runtime only stops the notification dispatcher.
func newDaemonRuntime(
	cfg *config.Config,
	eng *engine.Engine,
	st *store.DB,
	clk clock.Clock,
	access *authz.Swapper,
	apiServer *api.Server,
	log *slog.Logger,
	startNotifications func(ctx context.Context, cfg *config.Config) (stop func(drain bool)),
) *daemonRuntime {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var fingerprint, presentationFingerprint string
	if cfg != nil {
		fingerprint = cfg.Fingerprint()
		presentationFingerprint = cfg.PresentationFingerprint()
	}
	window := newRepairWindow(clk)
	if cfg != nil && clk != nil {
		// The boot configuration is an applied configuration too: observe it
		// before a reload can remove its slow monitor, so a shutdown-style
		// quick reload cannot leave the mark unraised.
		window.Observe(cfg, clk.Now())
	}
	return &daemonRuntime{
		cfg:                     cfg,
		eng:                     eng,
		st:                      st,
		clk:                     clk,
		access:                  access,
		api:                     apiServer,
		log:                     log,
		window:                  window,
		startNotifications:      startNotifications,
		fingerprint:             fingerprint,
		presentationFingerprint: presentationFingerprint,
	}
}

// Start begins the dispatcher for the construction-time configuration. It is
// separate from newDaemonRuntime because the dispatcher runs on the daemon's
// run context, which exists only once signal handling is wired up.
func (r *daemonRuntime) Start(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || r.startNotifications == nil || r.stopNotifications != nil {
		return
	}
	if ctx != nil {
		r.runCtx = ctx
	}
	r.swapNotificationsLocked(r.runContext(), r.cfg)
}

// runContext returns the context a newly started dispatcher should run on. It
// is the context Start recorded; Apply before Start (which only tests do) falls
// back to Background so a dispatcher still has a valid parent.
func (r *daemonRuntime) runContext() context.Context {
	if r.runCtx != nil {
		return r.runCtx
	}
	return context.Background()
}

// Current returns the configuration the runtime is serving: the
// construction-time configuration before the first Apply, then the last
// successfully applied one. A failed Apply leaves it untouched. It keeps
// returning that value after Stop, so a background worker (the maintenance
// runner) can read the current policy while the runtime is shutting down
// without a nil dereference. A runtime built without a configuration returns
// nil, which callers treat as "no policy". The returned pointer is the one the
// engine and API hold, so callers must treat it as read-only.
func (r *daemonRuntime) Current() *config.Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cfg
}

// maintenancePolicy maps a configuration's resolved retention block onto the
// maintenance runner's policy (D-RET, D-RUP). A nil configuration disables
// maintenance with a zero policy; a zero policy on a non-nil configuration is
// still meaningful, so the two cases stay distinct.
//
// The runner re-reads this once per cycle, which is what makes the retention
// block reloadable: Apply swaps r.cfg and the next cycle uses the new numbers
// without recreating the runner.
func maintenancePolicy(cfg *config.Config) maintenance.Policy {
	if cfg == nil {
		return maintenance.Policy{}
	}
	r := cfg.Retention
	return maintenance.Policy{
		Results:          r.Results,
		Intervals:        r.Intervals,
		Rollups:          r.Rollups,
		Transitions:      r.Transitions,
		Incidents:        r.Incidents,
		Silences:         r.Silences,
		CleanupInterval:  r.CleanupInterval,
		Bucket:           r.RollupBucket,
		LateCommitWindow: maxCheckTimeout(cfg),
		AttemptsWindow:   attemptsLedgerWindow(cfg),
	}
}

// attemptsLedgerWindow is how long notification attempt rows are retained.
//
// The ledger is the rate-limit budget, so it must live at least as long as the
// window the dispatcher counts: deleting an attempt inside that window would
// hand the destination a fresh budget mid-window. With an enabled limit the
// window is therefore exactly rate_limit_window.
//
// With no limit nothing reads the ledger; a fixed day keeps its growth bounded
// without tying cleanup to a feature that is off.
func attemptsLedgerWindow(cfg *config.Config) time.Duration {
	if cfg.Notifications != nil && cfg.Notifications.RateLimit > 0 && cfg.Notifications.RateLimitWindow > 0 {
		return cfg.Notifications.RateLimitWindow
	}
	return unusedAttemptsLedgerWindow
}

// unusedAttemptsLedgerWindow bounds the attempt ledger when the rate limit is
// disabled and nothing reads it.
const unusedAttemptsLedgerWindow = 24 * time.Hour

// maxCheckTimeout is the widest timeout among the monitors that run a check.
//
// A check that starts inside a closed warm bucket can commit its transition
// long after the maintenance cycle read that bucket, and the delay is bounded by
// the check's timeout, not by the bucket width. The rollup watermark therefore
// has to lag that far behind to re-roll the bucket the late transition lands in
// (D10.7). Push monitors run no check, and a disabled monitor is never
// evaluated, so neither can delay a commit; a configuration with no enabled
// check returns zero, which leaves the lag at one bucket.
func maxCheckTimeout(cfg *config.Config) time.Duration {
	var widest time.Duration
	for _, m := range cfg.Monitors {
		if m == nil || !m.Enabled || m.Type == config.MonitorTypePush {
			continue
		}
		if m.Timeout > widest {
			widest = m.Timeout
		}
	}
	return widest
}

// repairWindow keeps the maintenance policy's late-commit window from shrinking
// while a check that started under the wider value can still commit (D11.7,
// D12.6).
//
// maintenancePolicy derives the window from the current configuration — the
// widest enabled check timeout. Removing or disabling a slow monitor therefore
// shrinks it on the next cycle, but a check that started under the old value is
// still in flight, and its transition can land in a bucket the runner has
// already read and closed. The window is a high-water mark instead: it rises as
// soon as a configuration demands it, and falls only after the whole held value
// has elapsed since the smaller configuration was first seen. Measuring the
// hold from the shrink, not from the raise, is what covers a check that started
// at the last moment the wider timeout was still configured.
//
// The mark is observed twice: daemonRuntime calls Observe for every applied
// configuration, and the maintenance goroutine calls policy once per cycle
// through the closure passed to maintenance.New. Both run the same rules, so a
// slow monitor introduced and removed between two cycles is still recorded —
// otherwise the cycle would only ever see configurations that no longer
// mention it (D12.6). One mutex guards the mark; neither method calls the store
// while holding it, so an Apply and a maintenance cycle cannot deadlock.
// Politeness for lock ordering: callers read Current() before entering policy,
// so r.mu is never held while waiting for w.mu except in Apply, which never
// waits for r.mu again.
//
// The clock is the daemon's, so the window is measured on the same timeline as
// the checks and the runner.
type repairWindow struct {
	mu     sync.Mutex
	clk    clock.Clock
	window time.Duration // the held high-water mark
	since  time.Time     // when window was last changed
	// shrinkingSince is when a smaller configuration was first seen while
	// window was held. Zero while no shrink is pending.
	shrinkingSince time.Time
}

// newRepairWindow returns a window that starts closed: the first observation
// adopts its configuration's value.
func newRepairWindow(clk clock.Clock) *repairWindow {
	return &repairWindow{clk: clk}
}

// policy returns cfg's maintenance policy with the late-commit window replaced
// by the high-water mark. Every other field stays the current configuration's,
// so a reloaded retention block still applies while the window is held.
func (w *repairWindow) policy(cfg *config.Config) maintenance.Policy {
	next := maintenancePolicy(cfg)

	w.mu.Lock()
	defer w.mu.Unlock()
	next.LateCommitWindow = w.observeLocked(next.LateCommitWindow, w.clk.Now())
	return next
}

// Observe records cfg's late-commit window as seen at now, without producing a
// policy. daemonRuntime calls it for every applied configuration, so the mark
// rises while a slow monitor is configured even if no maintenance cycle runs
// then: maintenance is the only producer of a policy, and it may not ask again
// until after the monitor was removed.
func (w *repairWindow) Observe(cfg *config.Config, now time.Time) {
	next := maintenancePolicy(cfg).LateCommitWindow

	w.mu.Lock()
	defer w.mu.Unlock()
	w.observeLocked(next, now)
}

// observeLocked applies the raise/hold/decay rules for a configuration that
// wants desired, as of now, and returns the held mark. The caller holds mu.
func (w *repairWindow) observeLocked(desired time.Duration, now time.Time) time.Duration {
	switch {
	case desired > w.window:
		// A wider timeout needs the whole window from now on, so waiting
		// would leave the bucket its first check can commit into cold. A new
		// window also ends any pending shrink: the first shrink after it
		// starts the hold again.
		w.window = desired
		w.since = now
		w.shrinkingSince = time.Time{}
	case desired < w.window:
		if w.shrinkingSince.IsZero() {
			// The first observation to see the smaller configuration starts
			// the hold. A hold that already covers the shrink keeps running.
			w.shrinkingSince = now
		}
		if now.Sub(w.shrinkingSince) >= w.window {
			// One held window has passed since the shrink was first seen, so
			// no check started under it can still commit. Follow the
			// configuration again; the next shrink is measured from here.
			w.window = desired
			w.since = now
			w.shrinkingSince = time.Time{}
		}
	default:
		// The configuration is back at the held width, so nothing is
		// shrinking: drop a pending hold. Checks that started under the held
		// width from now on still need the full window, which the next shrink
		// will measure from its own start.
		w.shrinkingSince = time.Time{}
	}
	return w.window
}

// Apply installs cfg atomically (D-REL, §4.2).
//
// The notification stack is replaced before the engine is reconfigured. A
// semantic reload runs the group pass inside Reconfigure, and that pass can
// commit transitions; they must be recorded by the manager built from cfg, not
// by the outgoing one, whose destination map the reload may just have removed.
// Concretely:
//
//  1. build the new manager and install it on the engine (the sink gap is
//     closed before anything is torn down);
//  2. stop the old dispatcher without its final drain, so it cannot decide a
//     queued job under the destination map being replaced;
//  3. reconfigure the engine; jobs enqueued during the stop and the group pass
//     stay durable;
//  4. on success, swap the remaining subsystems and start the new dispatcher,
//     which drains those jobs; on failure, restore the previous sink, restart
//     the old dispatcher and leave every other piece untouched.
//
// Reconfigure owns the configuration generation and its persistence, so a store
// failure still aborts the reload before access, API or r.cfg change. A
// fingerprint-identical reload never stops the dispatcher: the reload decision
// is made from the cached digests because step 2 must precede step 3. The
// manager is rebuilt for any applied change, including a name-only one, so a
// rename is reflected by the next payload.
func (r *daemonRuntime) Apply(ctx context.Context, cfg *config.Config) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.stopped {
		return errors.New("cli: apply after the runtime stopped")
	}
	if cfg == nil {
		return errors.New("cli: apply with a nil configuration")
	}

	// A change to anything the engine evaluates or presents, or to a subsystem
	// with its own swap path, replaces the notification stack. The fingerprints
	// mirror the engine's decision (and are kept in step with it below); the
	// access/notification comparisons cover blocks the engine does not
	// fingerprint.
	semanticChanged := r.cfg == nil || cfg.Fingerprint() != r.fingerprint
	presentationChanged := r.cfg == nil || cfg.PresentationFingerprint() != r.presentationFingerprint
	accessChanged := r.cfg == nil || !reflect.DeepEqual(r.cfg.Access, cfg.Access)
	notificationsChanged := r.cfg == nil || !reflect.DeepEqual(r.cfg.Notifications, cfg.Notifications)
	swapNotifications := semanticChanged || presentationChanged || accessChanged || notificationsChanged

	var newMgr *notify.Manager
	var previousSink engine.TransitionSink
	hadDispatcher := r.stopNotifications != nil
	if swapNotifications {
		// 1. The new manager observes every transition from here on, including
		// the group pass Reconfigure may run in step 3.
		newMgr = notify.NewManager(cfg, r.st, r.clk, r.log)
		previousSink = r.sink
		r.eng.SetTransitionSink(newMgr)

		// 2. Cancel and join the old dispatcher without its final tick: the
		// replacement owns the durable queue. Jobs it would have decided under
		// the old destination map stay queued for the new dispatcher.
		r.stopDispatcherLocked(false)
	}

	// 3. The engine persists the new generation before mutating its runtime, so
	// a failure here leaves the last-known-good configuration intact.
	applied, err := r.eng.Reconfigure(ctx, cfg)
	if err != nil {
		if swapNotifications {
			// Restore the last-known-good notification stack. The previous
			// manager records transitions again, and the old dispatcher is
			// restarted on the daemon's run context with its shutdown drain
			// enabled. Construction has no previous sink, so nothing to put
			// back.
			if previousSink != nil {
				r.eng.SetTransitionSink(previousSink)
				r.sink = previousSink
			}
			if hadDispatcher && r.startNotifications != nil && r.cfg != nil {
				r.stopNotifications = r.startNotifications(r.runContext(), r.cfg)
			}
		}
		return err
	}
	if swapNotifications {
		r.sink = newMgr
	}

	// A token/role/grant change takes effect at the next request and on the
	// next SSE heartbeat. The resolver also caches what AuthzResolverConfig
	// snapshots beyond the Access block: the group descendants a group grant
	// expands to (from Groups[].Members, covered by Fingerprint) and the set of
	// published monitors and groups (covered by PresentationFingerprint). Any of
	// the three inputs changing means the cached resolver is stale, so it is
	// rebuilt; all three unchanged keeps the current one.
	resolverChanged := accessChanged || semanticChanged || presentationChanged
	if resolverChanged {
		r.access.Swap(authz.NewResolver(cfg.AuthzResolverConfig()))
	}

	// The API reads both atomically through its own pointers, so in-flight
	// requests see either value, never a torn one (§10.2, §12.1).
	r.api.SetConfig(cfg)
	r.api.SetPublicStatus(cfg.Access.PublicStatus)

	// 4. Start the new dispatcher. Restarting only here is what makes an
	// identical reload a true no-op: the old dispatcher was never stopped.
	if swapNotifications && r.startNotifications != nil {
		r.stopNotifications = r.startNotifications(r.runContext(), cfg)
	}

	// The configuration becomes current only after every swap succeeded.
	r.cfg = cfg
	r.fingerprint = cfg.Fingerprint()
	r.presentationFingerprint = cfg.PresentationFingerprint()

	// The repair window observes every applied configuration here, under the
	// daemon's clock, not only when maintenance next asks for a policy. A slow
	// monitor that is introduced and removed between two cycles would otherwise
	// never be seen, and its in-flight check could commit into a bucket the
	// runner already shrank past (D12.6). Observe takes only the window's own
	// mutex and does no store work.
	r.window.Observe(cfg, r.clk.Now())

	// One indexed metadata read on an operator-initiated path. If it fails,
	// the reload itself has already succeeded; report it without a generation
	// rather than turning a log field into a second failure.
	if gen, err := r.st.ConfigGeneration(ctx); err == nil {
		r.log.Info("configuration applied", "config_generation", gen, "changed", applied)
	} else {
		r.log.Info("configuration applied", "changed", applied)
	}
	return nil
}

// Stop ends the dispatcher and joins it. The daemon calls it before closing the
// store, so an in-flight delivery is not abandoned mid-attempt and no goroutine
// touches a closing database (§3.2, §9.3). The dispatcher keeps its final drain
// enabled: shutdown is the last chance to attempt a due job. It is idempotent.
func (r *daemonRuntime) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	r.stopDispatcherLocked(true)
}

// stopDispatcherLocked cancels the current dispatcher and waits for Run to
// return. drain selects whether Run may perform its final tick: true on
// shutdown, false on a reload, where the replacement dispatcher owns the queue.
// The caller holds mu.
func (r *daemonRuntime) stopDispatcherLocked(drain bool) {
	if r.stopNotifications == nil {
		return
	}
	r.stopNotifications(drain)
	r.stopNotifications = nil
}

// swapNotificationsLocked replaces the notification stack for cfg. The order is
// the fix for the reload's sink gap (D-REL):
//
//  1. install the new manager on the engine, so every transition committed from
//     here on is recorded under the new incident rules and destination;
//  2. cancel and join the old dispatcher without its final drain tick: the new
//     dispatcher, not the old configuration, owns the queue from here on;
//  3. start the new dispatcher.
//
// A transition committed in step 2 enqueues a durable job, which the new
// dispatcher drains in step 3. Installing the manager after the drain instead
// would let the old manager record that transition against the old
// configuration, including a destination the reload just removed.
//
// The caller holds mu.
func (r *daemonRuntime) swapNotificationsLocked(ctx context.Context, cfg *config.Config) {
	mgr := notify.NewManager(cfg, r.st, r.clk, r.log)
	r.eng.SetTransitionSink(mgr)
	r.sink = mgr
	r.stopDispatcherLocked(false)
	r.stopNotifications = r.startNotifications(ctx, cfg)
}

// notificationStarter returns the runtime's startNotifications implementation.
// The dispatcher is a child of the daemon's run context, so shutdown cancels it
// like the old inline goroutine did, and a reload can stop one generation
// without touching the daemon's context. The manager is installed on the engine
// by the runtime, before the previous dispatcher is stopped (D-REL). The
// returned stop func sets the dispatcher's drain mode before cancelling:
// shutdown drains a due job once, a reload leaves the queue to its replacement.
func notificationStarter(st *store.DB, clk clock.Clock, log *slog.Logger) func(context.Context, *config.Config) func(drain bool) {
	return func(ctx context.Context, cfg *config.Config) func(drain bool) {
		dispatcher := notify.NewDispatcher(cfg, st, clk, log)
		dispatchCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			dispatcher.Run(dispatchCtx)
		}()
		return func(drain bool) {
			dispatcher.SetDrainOnCancel(drain)
			cancel()
			<-done
		}
	}
}
