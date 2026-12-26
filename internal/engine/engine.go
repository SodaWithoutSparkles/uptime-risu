// Package engine wires the phase-1 monitoring pipeline together. It restores
// persisted state at boot (§2.2 step 2, §5.4.4 "Boot"), schedules the checks of
// every enabled monitor (§7), runs each result through the pure state machine
// of §5.4.2, persists the transition a check implies in the unified transitions
// table together with the state_intervals row it closes (§6.6, §8.1), evaluates
// the affected ancestor groups (§6.1, §6.5, §6.6) and publishes to the bus only
// after the transaction that wrote the event committed (§10.3).
//
// Two rules shape every write path here:
//
//   - Only a completed check changes state (§3.2, §5.4.6 invariant 2). A
//     storage, scheduler or shutdown fault is logged; it never transitions a
//     monitor or a group (invariant 4). The single exception the spec allows is
//     the staleness pass (§5.4.4): this package supplies its sweep, but it is
//     driven by the distinct internal/stale component and is unreachable from
//     the check, scheduler and storage-fault paths (invariant 8).
//   - A state change is durable before anything observes it: the store write
//     comes first, and the in-memory state and the bus event follow only on
//     success, so a rolled-back transition is invisible to a reader and is
//     retried by the next check (§8.1, §10.3).
//
// Scope (§16): the six active monitor types (http, tcp, icmp, dns, tls, script)
// are scheduled; push monitors are reported by inbound heartbeats, never probed
// (§5.2), and their silence is a staleness deadline (§5.4.4). Concurrent
// execution is bounded by two caps — all checks, and the child-process subset —
// and the staleness pass ages observations on the monotonic clock, including at
// boot. A reload is applied atomically in process by Reconfigure (D-REL).
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/eval"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/sched"
	"github.com/sodawithoutsparkles/uptime-risu/internal/stale"
	"github.com/sodawithoutsparkles/uptime-risu/internal/state"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// MonitorView is one monitor's entry in a Snapshot (§10.2).
type MonitorView struct {
	ID   string
	Name string
	// State is the monitor's state, EXCLUDED for a disabled monitor (§5.4.5)
	// and UNKNOWN when it has never been checked (§5.4.4).
	State model.State
	// ResultClass is the class of the most recent result (§5.4.3), "" when the
	// monitor has never been checked.
	ResultClass model.ResultClass
	// LastCheckAt is the execution time of the most recent result; the zero
	// time when there is none.
	LastCheckAt time.Time
	// NextCheckAt is when the next execution is due (§7); the zero time for a
	// monitor that is not scheduled (disabled, or enabled with no resolved
	// check block for its declared type).
	NextCheckAt time.Time
	LatencyMS   int64
	// Error is the most recent result's bounded diagnostic, "" when there is
	// none or the check succeeded.
	Error string
	// SchedulerLag is how much later the last execution started than
	// NextCheckAt implied at the time (§7): 0 when it started on time, and 0
	// for a monitor that has not run yet. It is what makes a saturated
	// scheduler observable instead of silently absorbed.
	SchedulerLag time.Duration
	Enabled      bool
	Published    bool
	// Type is the monitor's declared check type (§5.2). It is carried through
	// so the API can publish it without reaching into the configuration, and
	// so a client can tell a push monitor from an actively probed one.
	Type config.MonitorType
	// Interval is the effective check / heartbeat period (§5.4.2). For a push
	// monitor it is the expected report cadence.
	Interval time.Duration
	// MaxAge is the effective staleness window (§5.4.4). For a push monitor it
	// is the missed-heartbeat deadline; zero means staleness is disabled.
	MaxAge time.Duration
}

// GroupView is one group's entry in a Snapshot (§10.2).
type GroupView struct {
	ID string
	// Name mirrors the id: the configuration declares no display name for a
	// group (§4.5), and the snapshot's key set is fixed (§10.2).
	Name   string
	State  model.State
	Policy model.Policy
	// Published reports whether the group is part of the anonymous public
	// status view (§12.1). It is carried through so the API projection can
	// filter without reaching into the configuration.
	Published bool
	// TolerateDegraded is the §6.4 budget as configured: nil means the operator
	// omitted it. For every policy except ANY that is unlimited; for ANY it
	// behaves as 0 (§6.2). The evaluator resolves the effective value.
	TolerateDegraded *int
	// DegradedFloor is the effective display value (§6.2.1, §10.2), not the
	// evaluator's "unset" form.
	DegradedFloor int
	// DegradedChildren is the number of enabled children currently DEGRADED,
	// from the group's most recent evaluation (§6.4).
	DegradedChildren int
	// ConfigGeneration is the generation under which the group's open interval
	// was opened, or the current generation when it has none (§6.6).
	ConfigGeneration int64
	// Children are the group's resolved enabled member ids, in configuration
	// order. Disabled members are EXCLUDED and absent (§5.4.5).
	Children []string
	// Weights is the configured weight of every enabled child, keyed by child
	// id, in weight units (1 when unset; §6.2). Disabled children are EXCLUDED
	// and absent, mirroring Children (§5.4.5, §6.5).
	Weights map[string]int
	// AvailableWeight, UnknownWeight and TotalWeight are the WEIGHTED decision
	// inputs of the group's most recent evaluation, in weight units (§6.2):
	// AvailableWeight is Σw(UP) + Σw(DEGRADED), UnknownWeight is Σw(UNKNOWN)
	// and TotalWeight is Σw over every enabled child. They come from the same
	// evaluation as State (§6.4's presentation rule).
	AvailableWeight int
	UnknownWeight   int
	TotalWeight     int
}

// Snapshot is the current state of every configured resource (§10.2).
type Snapshot struct {
	GeneratedAt time.Time
	Monitors    []MonitorView
	Groups      []GroupView
}

// monitorRun is the engine's runtime state for one configured monitor.
type monitorRun struct {
	cfg *config.Monitor

	// ms is the §5.4.2 state machine: the state and the hysteresis counters.
	// State is "" until the monitor has been observed — restored from the store
	// or resolved by its first check — which is where §5.4.2's diagram starts.
	ms state.MonitorState

	// The latest observation, for the snapshot's diagnostic fields (§5.4.3,
	// §10.2). These describe a result, not a state: they are updated even when
	// the result does not change the state.
	lastClass model.ResultClass
	lastAt    time.Time
	latencyMS int64
	errText   string

	// intervalStart is the time of the monitor's last committed transition: the
	// persisted start of its open state interval, advanced on every transition
	// this process commits. It is restored at boot (used by boot aging when no
	// result row survives retention, §5.4.4 "Boot") and it is the monotonicity
	// floor for the next transition: a transition's At is clamped to it so a
	// slow check cannot write a timestamp before an interval that already
	// opened (D10.3). It is the zero time for a monitor with no persisted row.
	intervalStart time.Time

	// observed records whether observedMono is a trustworthy observation
	// instant. It is set on every applied result and by boot aging for a
	// monitor whose persisted observation has not expired; it is cleared when
	// the staleness pass transitions the monitor to UNKNOWN. observedMono is
	// the monotonic instant of that observation and is the ONLY input to the
	// runtime age decision (§5.4.4, invariant 9).
	observed     bool
	observedMono clock.Mono

	// pushBucket rate-limits inbound heartbeats for a push monitor (§10.1). It
	// is full when a run is built and is reset by rebuildRuns when a reload is
	// applied. It is only read by RecordPush, under Engine.mu.
	pushBucket pushTokenBucket

	// Scheduler bookkeeping (§7), guarded by Engine.mu.
	next     time.Time     // next_check_at
	running  bool          // at most one pending execution per monitor
	firstDue bool          // the boot execution is due now and cannot be late
	lag      time.Duration // how late the last execution started
	// blocked records that the last startDue pass found this monitor due but
	// unable to acquire a concurrency slot. It is what lets nextWake avoid a
	// zero-delay timer that would busy-spin on a monitor no slot can run, and
	// what makes the next scan start at this monitor when an admission later in
	// the pass only needed the global budget (D11.1).
	blocked bool
}

// schedulable reports whether this monitor has a check the engine can run. The
// six active-probe types of §5.2 are scheduled; a push monitor is not, because
// its observations arrive on its ingest endpoint instead (§5.2, RecordPush). A
// monitor whose resolved configuration has no block matching its declared type
// is not scheduled either (which configuration validation prevents, but the
// scheduler must not dereference a nil block regardless).
func (m *monitorRun) schedulable() bool {
	if !m.cfg.Enabled {
		return false
	}
	switch m.cfg.Type {
	case config.MonitorTypeHTTP:
		return m.cfg.HTTP != nil
	case config.MonitorTypeTCP:
		return m.cfg.TCP != nil
	case config.MonitorTypeICMP:
		return m.cfg.ICMP != nil
	case config.MonitorTypeDNS:
		return m.cfg.DNS != nil
	case config.MonitorTypeTLS:
		return m.cfg.TLS != nil
	case config.MonitorTypeScript:
		return m.cfg.Script != nil
	case config.MonitorTypePush:
		// Deliberate: a push monitor has no active probe (§5.2).
		return false
	default:
		return false
	}
}

// subprocess reports whether this monitor's check spawns a child process and so
// must also acquire the child-process concurrency slot (§3.1, §5.2). ICMP
// shells out to ping, DNS to dig, and script runs a configured program; HTTP,
// TCP and TLS do not. TLS is an in-process handshake, so it draws only on the
// global budget.
func (m *monitorRun) subprocess() bool {
	return m.cfg.Type == config.MonitorTypeICMP ||
		m.cfg.Type == config.MonitorTypeDNS ||
		m.cfg.Type == config.MonitorTypeScript
}

// memberRun is one enabled member of a group, with the weight WEIGHTED sums
// (§6.2).
type memberRun struct {
	id     string
	weight int
}

// groupRun is the engine's runtime state for one configured group.
type groupRun struct {
	cfg     *config.Group
	spec    eval.GroupSpec
	members []memberRun

	// state is the group's current state; "" until it has been observed. A
	// group with a persisted row restores that row (§10.2); otherwise it takes
	// the first evaluation over its restored children (§6.5).
	state    model.State
	observed bool
	// degradedChildren is from the most recent evaluation (§6.4).
	degradedChildren int
	// intervalStart is the persisted start of the group's open state interval,
	// advanced on every transition this process commits. It is the
	// monotonicity floor for the next group transition, so a pass that runs
	// with an observation time older than an interval that already opened
	// cannot close it before it started (D10.3). The zero time for a group
	// with no persisted row.
	intervalStart time.Time
	// availableWeight, unknownWeight and totalWeight are the weight figures of
	// the most recent evaluation (§6.2). They are refreshed on every
	// evaluation, including when the group's state does not change, so the
	// snapshot never pairs a state with weight sums from a different
	// evaluation.
	availableWeight  int
	unknownWeight    int
	totalWeight      int
	configGeneration int64
}

// adoptEvaluation records the decision inputs of one evaluation on the group's
// runtime state. It is called when the evaluation is adopted: always when the
// state is unchanged, and after a successful transition write. A failed write
// keeps both the previous state and the previous evidence, so a snapshot can
// never pair a state with decision inputs that do not produce it (§6.2, §6.4).
func (g *groupRun) adoptEvaluation(res eval.Result) {
	g.degradedChildren = res.DegradedChildren
	g.availableWeight = res.AvailableWeight
	g.unknownWeight = res.UnknownWeight
	g.totalWeight = res.TotalWeight
}

// TransitionSink observes committed transitions after they are published.
//
// RecordTransition is called only after the transaction that wrote the
// transition committed and the bus event was published, so a rolled-back write
// is never observed. Implementations must not call back into the engine: the
// call runs with the engine mutex held, and a callback into a method that takes
// it would deadlock.
//
// A non-nil error is a delivery failure. The engine keeps the transition in
// memory and retries it on every staleness sweep and at the next boot, so a sink
// must tolerate receiving the same transition more than once (at-least-once).
// Per resource, the engine delivers transitions in transitions.id order: the
// incident manager looks up the open incident by resource, and an old transition
// that arrives after a newer one could act on the wrong incident. A sink that
// returns nil for an already-applied transition is therefore safe.
type TransitionSink interface {
	RecordTransition(ctx context.Context, t model.Transition, class model.ResultClass, diagnostic string) error
}

// sinkRef boxes a TransitionSink so the engine can swap it atomically with
// atomic.Pointer. A nil pointer means no sink is installed.
type sinkRef struct {
	sink TransitionSink
}

// Engine runs the monitoring pipeline of one resolved configuration.
//
// It is safe for concurrent use. One mutex guards every observed state, the
// scheduler's bookkeeping and the group evaluations: a check's apply path holds
// it across the store writes, so a snapshot can never observe a state whose
// transition has not committed and the group pass can never interleave with
// another check's. The cost is that a snapshot waits for an in-flight database
// write, which is a local SQLite write; narrowing the critical section would
// require the group pass to take a consistent view of its children, and that is
// not worth a second source of truth.
//
// Run is the only method that starts checks and must be called at most once.
type Engine struct {
	cfg *config.Config
	st  *store.DB
	bus *bus.Bus
	clk clock.Clock
	log *slog.Logger

	// applyTransition is the store seam for the one write that changes state.
	// Production wraps store.DB.ApplyTransition and
	// ApplyTransitionWithSinkWork; the field exists so the §3.2/invariant 4
	// storage-fault path can be asserted without a second store implementation.
	// A non-nil work is what puts the durable sink promise in the same
	// transaction as the transition; nil means no sink was installed at the time
	// of the transition, which writes no pending row.
	applyTransition func(context.Context, model.Transition, *store.SinkWork) (int64, error)

	// sink observes every committed transition after the bus event is
	// published. It is an atomic pointer because a reload installs the
	// notification manager built from the new configuration while Run is
	// active: a publication racing the swap sees exactly one sink (the old or
	// the new one), and a call already in progress may still use the old one.
	// SetTransitionSink never waits for a sink call, and the engine never waits
	// for delivery. Sink calls run under e.mu, so a sink must not call back
	// into the engine.
	sink atomic.Pointer[sinkRef]

	// beforeApplyTransition is a test seam that runs after the result row has
	// been recorded and immediately before the §3.2 shutdown re-check that
	// guards the transition. It lets a test cancel the run context at the exact
	// instant the production window is open. It is nil in production.
	beforeApplyTransition func()

	// onStartDue is a test seam called at the top of every startDue pass. It
	// lets a test count scheduling passes to assert the run loop blocks instead
	// of busy-spinning when every due monitor is saturation-blocked. It is nil
	// in production.
	onStartDue func()

	// lim bounds concurrent check executions: the global cap and, for a check
	// that spawns a child process, the child-process cap (§3.1, §7). A TLS
	// check is in process, so it draws only on the global cap.
	lim *sched.Limiter

	// stalePass is the §5.4.4 staleness pass. It is built at boot and started
	// exactly once by Run; sweepStale is the engine's half of it.
	stalePass *stale.Pass

	// warnLimiter throttles repeated per-check warning logs to one line per
	// (monitor, warning) pair per warningLogInterval. It has its own mutex, so
	// logging a warning never waits for an in-flight state write.
	warnLimiter warningLimiter

	// stepDetector samples wall and monotonic time on the staleness pass
	// cadence and reports material divergence at warn level. It is diagnostic
	// only: nothing on the check, group or transition path reads its result
	// (§5.4.4, spec decision 5). It is sampled from the single pass goroutine
	// and needs no lock.
	stepDetector *clock.StepDetector

	mu           sync.Mutex
	monitors     map[string]*monitorRun
	monitorOrder []string
	// scheduleCursor is the index in monitorOrder where the next startDue
	// admission scan begins (§7). It rotates so a monitor that just used a
	// concurrency slot cannot re-admit itself ahead of a monitor that has been
	// due for longer; a monitor that was due but blocked on a slot takes
	// precedence, so an admission later in the pass cannot skip past it
	// (D11.1). The zero value starts at the head of the order. It is
	// kept modulo len(monitorOrder), so a reload that changes the order can
	// only move the starting point, never fault.
	scheduleCursor int
	groups         map[string]*groupRun
	groupOrder     []string // children before parents
	parents        map[string][]string

	// pendingGroups records the groups whose transition write failed, with the
	// cause that pass carried, so a later staleness sweep can retry them even
	// when no future child check happens (D10.5, §3.2, §6.6). It is guarded by
	// mu and is written by the failed-write branch of applyGroupEvaluation; an
	// entry clears when that group's evaluation next writes nothing or commits.
	pendingGroups map[string]model.Cause

	// pendingSink holds committed transitions whose sink call has not completed,
	// keyed by resource and held in id order. A resource's queue blocks newer
	// transitions of the same resource until the head is delivered and its
	// durable row deleted, which is what makes the sink see id order per
	// resource. Different resources never block each other. It is guarded by mu
	// and is the in-memory mirror of pending_sink_transitions (finding 1).
	pendingSink map[sinkResource][]pendingSinkTransition

	// configGeneration is the single global counter of §6.6.
	configGeneration int64

	// configFingerprint is the semantic fingerprint of the configuration
	// currently applied. It is the reload identity (D-REL): an incoming
	// configuration with the same semantic and presentation fingerprints is a
	// no-op, and a differing semantic one bumps configGeneration exactly once.
	// It is persisted next to the generation so a restart can tell a changed
	// configuration from a resumed one.
	configFingerprint string

	// configPresentationFingerprint covers the semantic fingerprint plus the
	// presentation-only fields (monitor name, monitor and group published). A
	// reload that changes only those applies — the snapshot and the public view
	// must show the new value — but it neither bumps configGeneration nor
	// rewrites the stored semantic fingerprint. It is in-memory only: the
	// stored fingerprint is always the semantic one.
	configPresentationFingerprint string

	// generationStartedAt is the persisted instant the current semantic
	// generation started (D11.2). Boot re-derives hysteresis counters from the
	// results observed at or after max(open interval start, this instant), so a
	// failure recorded after a mid-interval reload keeps counting across a
	// restart, while the previous generation's results stay excluded. It is
	// zero only before boot resolves it; boot always stamps a real value.
	generationStartedAt time.Time

	// generationResultID is the insertion watermark stored with
	// generationStartedAt: the largest results.id that existed when the
	// generation started (D11.2). results.at has second precision, so a result
	// recorded just before a reload in the same wall second would pass the
	// timestamp bound; "id > generationResultID" excludes it, because ids are
	// strictly increasing. Zero means no result existed at the boundary, which
	// is also the "no id bound" value.
	//
	// D12.2 keeps it as a compatibility bound beside the per-result generation:
	// a check admitted before a reload completes after it with an id above this
	// watermark, so the watermark cannot attribute every row by itself.
	generationResultID int64

	// wg tracks in-flight checks and the staleness pass so Run can drain them
	// before returning, and wake lets a finishing check tell the loop to
	// reconsider a monitor that became due — or was saturation-blocked — while
	// that check was in flight (§7).
	wg   sync.WaitGroup
	wake chan struct{}
}

// Option configures an Engine between construction and boot. An option runs
// before boot, so it can install state that boot's state-writing steps
// (§5.4.4 "Boot", ageAtBoot) need to observe.
type Option func(*Engine)

// WithTransitionSink installs s before boot, so a transition committed by boot
// aging reaches the incident manager like any other transition. Without it the
// engine boots with no sink and those transitions would be persisted and
// published but never turned into incidents or notification jobs.
//
// It is equivalent to calling SetTransitionSink immediately after New, except
// that boot has already run by then. A nil sink is ignored. The sink contract
// of SetTransitionSink applies unchanged: RecordTransition runs under e.mu and
// must not call back into the engine.
func WithTransitionSink(s TransitionSink) Option {
	return func(e *Engine) {
		if s == nil {
			return
		}
		e.sink.Store(&sinkRef{sink: s})
	}
}

// New builds an Engine and boots it: persisted state is restored, the
// configuration generation is seeded, every group is evaluated once and the
// first check of every enabled monitor is made due. Boot reads the store, so it
// can fail; a caller that cannot read the state it is supposed to restore must
// not start monitoring.
//
// opts are applied after the engine is built and before boot, so a sink passed
// through WithTransitionSink observes the boot transitions.
//
// log may be nil, in which case nothing is logged.
func New(cfg *config.Config, st *store.DB, b *bus.Bus, clk clock.Clock, log *slog.Logger, opts ...Option) (*Engine, error) {
	switch {
	case cfg == nil:
		return nil, errors.New("engine: nil configuration")
	case st == nil:
		return nil, errors.New("engine: nil store")
	case b == nil:
		return nil, errors.New("engine: nil bus")
	case clk == nil:
		return nil, errors.New("engine: nil clock")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	e := &Engine{
		cfg:           cfg,
		st:            st,
		bus:           b,
		clk:           clk,
		log:           log,
		wake:          make(chan struct{}, 1),
		stepDetector:  clock.NewStepDetector(),
		pendingGroups: make(map[string]model.Cause),
		pendingSink:   make(map[sinkResource][]pendingSinkTransition),
	}
	e.applyTransition = func(ctx context.Context, t model.Transition, work *store.SinkWork) (int64, error) {
		if work == nil {
			return st.ApplyTransition(ctx, t)
		}
		return st.ApplyTransitionWithSinkWork(ctx, t, *work)
	}

	// §3.1: the two concurrency caps are configuration, defaulted by the
	// loader. A hand-built configuration that skipped the loader still gets the
	// documented defaults rather than a scheduler that can admit nothing.
	total, subprocess := cfg.Risu.Concurrency, cfg.Risu.ScriptConcurrency
	if total < 1 {
		total = config.DefaultConcurrency
	}
	if subprocess < 1 {
		subprocess = config.DefaultScriptConcurrency
	}
	e.lim = sched.New(total, subprocess)
	e.stalePass = stale.New(clk, log, e.sweepStale)

	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}

	if err := e.boot(context.Background()); err != nil {
		return nil, err
	}
	return e, nil
}

// SetTransitionSink installs the observer of committed transitions. It may be
// called before Run and it may be called again while Run is active: a reload
// installs the notification manager built from the new configuration (D-REL).
//
// The swap is atomic and safe against concurrent publication. The write path
// takes ONE snapshot of the installed sink to decide whether the transition gets
// a durable pending row; that snapshot decides queueing, not the delivery
// target. Each delivery attempt resolves the CURRENT installed sink in
// deliverSink, so a swap can neither duplicate nor drop a transition. If no sink
// is installed at a delivery attempt, queued work and its durable row are
// retained for a later sweep or boot to deliver. A sink call runs with e.mu
// held, so it must not call back into the engine (in particular, it must not
// call SetTransitionSink).
func (e *Engine) SetTransitionSink(s TransitionSink) {
	if s == nil {
		e.sink.Store(nil)
		return
	}
	e.sink.Store(&sinkRef{sink: s})
}

// boot restores what the store already knows and prepares the schedule. It is
// called once, before Run, so that the first snapshot a client can fetch is
// already the restored state (§3.2, §5.4.4 "Boot", §14.2).
//
// Excluding the staleness pass, only a completed check changes state (§3.2,
// §5.4.6 invariant 2), and boot is not a check. Boot's state-writing steps are
// therefore the boot aging of §5.4.4 "Boot" (ageAtBoot), which is the same
// distinct staleness component that runs at runtime, the one-time retry of a
// group repair that a previous process could not commit (D11.3), and the group
// pass a reload would run when the semantic configuration changed while the
// process was stopped (§5.4.4 "Reload re-evaluation"): all are staleness,
// repair or named group work, not a new observation. The configuration state
// rows (generation, fingerprint and generation start) are the only other rows
// boot may write.
func (e *Engine) boot(ctx context.Context) error {
	e.buildRuns()

	// The configuration generation is resolved BEFORE any resource state is
	// restored. A monitor's restored counters are bounded by the instant this
	// generation started (D11.2), and a semantic change while the process was
	// stopped both moves the generation and stamps that instant, so the
	// generation has to be known first. The reads and the bump below are boot's
	// only other writes beside boot aging and a pending group retry; they come
	// first so the transitions boot aging writes carry the resolved generation
	// (§6.6).
	storedGen, storedFingerprint, hasFingerprint, err := e.st.ConfigState(ctx)
	if err != nil {
		return fmt.Errorf("engine: read config state: %w", err)
	}
	generationStartedAt, generationResultID, hasGenerationStartedAt, err := e.st.ConfigGenerationBoundary(ctx)
	if err != nil {
		return fmt.Errorf("engine: read config generation boundary: %w", err)
	}
	currentFingerprint := e.cfg.Fingerprint()
	currentPresentationFingerprint := e.cfg.PresentationFingerprint()
	bootAt := e.clk.Now()
	gen := storedGen
	configurationChanged := false
	if gen == 0 {
		// §6.6: one global counter, incremented when a configuration is
		// applied. A store that has never seen one starts at 1; a store that
		// has one keeps it.
		gen = 1
	}
	switch {
	case !hasFingerprint:
		// Upgrade path: a database written before the reload phase knows its
		// generation but not the configuration that produced it. Adopt the
		// current fingerprint under the existing generation; this restart is
		// not evidence of a configuration change.
		if err := e.st.SetConfigState(ctx, gen, currentFingerprint); err != nil {
			return fmt.Errorf("engine: record config fingerprint: %w", err)
		}
	case storedFingerprint != currentFingerprint:
		// The semantic configuration changed while the process was stopped.
		// That is one applied configuration, so the generation moves exactly
		// once, and it is persisted before boot aging so the transitions boot
		// writes carry the new generation (§6.6). A difference that is only
		// presentational (a monitor name or a published flag) does not reach
		// here: the stored fingerprint is semantic, so it matches and boot
		// does not bump.
		//
		// The generation's start is this boot (D11.2): nothing can have been
		// observed under it yet, so every restored result predates the new
		// boundary and the counters start at zero.
		gen++
		configurationChanged = true
		watermark, err := e.stampGenerationBoundary(ctx, gen, currentFingerprint, bootAt)
		if err != nil {
			return fmt.Errorf("engine: record changed configuration: %w", err)
		}
		generationStartedAt, generationResultID, hasGenerationStartedAt = bootAt, watermark, true
		e.log.Info("configuration changed while stopped; incremented config_generation",
			"config_generation", gen, "previous_fingerprint", storedFingerprint,
			"fingerprint", currentFingerprint)
	case storedGen == 0:
		// Defensive normalisation: a store whose generation is the seeded 0 but
		// which somehow carries a fingerprint is brought onto generation 1
		// without a bump.
		if err := e.st.SetConfigState(ctx, gen, currentFingerprint); err != nil {
			return fmt.Errorf("engine: normalise config state: %w", err)
		}
	}

	// D11.2 upgrade path: a database written before the generation boundary
	// existed has no start for the generation already in force, and that start
	// cannot be reconstructed from the rows. Stamp this boot as the boundary and
	// let it exclude every pre-existing result — the timestamp excludes the ones
	// observed earlier, the result watermark the ones recorded in the same wall
	// second — so the restored counters start at zero exactly once; from the next
	// restart on the boundary is exact. The stamp is a generation write, not a
	// bump: the generation itself is unchanged.
	if !hasGenerationStartedAt {
		watermark, err := e.stampGenerationBoundary(ctx, gen, currentFingerprint, bootAt)
		if err != nil {
			return fmt.Errorf("engine: record config generation start: %w", err)
		}
		generationStartedAt, generationResultID = bootAt, watermark
	}
	e.generationStartedAt = generationStartedAt
	e.generationResultID = generationResultID
	e.configGeneration = gen
	e.configFingerprint = currentFingerprint
	e.configPresentationFingerprint = currentPresentationFingerprint

	states, err := e.st.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("engine: restore persisted state: %w", err)
	}
	for _, rs := range states {
		switch rs.ResourceKind {
		case model.KindMonitor:
			if err := e.restoreMonitor(ctx, rs); err != nil {
				return err
			}
		case model.KindGroup:
			e.restoreGroup(rs)
		}
	}

	for _, g := range e.groups {
		if g.configGeneration == 0 {
			g.configGeneration = gen
		}
	}

	// Finding 1: work that a previous process committed but did not deliver is
	// loaded and delivered once BEFORE boot writes anything. The order is
	// load-bearing: the sink must see a resource's transitions in id order, and
	// the pending rows carry ids lower than every transition boot is about to
	// write. Delivering after ageAtBoot would let a newer boot transition reach
	// the sink first. The read is fatal like the pending-group load: a daemon
	// that cannot read the deliveries it owes would silently lose them.
	if err := e.loadPendingSink(ctx); err != nil {
		return err
	}

	// Load repairs before the first evaluation. A failed first transition
	// has no state row and must not be mistaken for an unobserved group.
	e.pendingGroups, err = e.st.PendingGroups(ctx)
	if err != nil {
		return fmt.Errorf("engine: load pending group evaluations: %w", err)
	}

	// §5.4.4 "Boot": a restored observation is aged immediately, before the
	// first snapshot is served and before any check is due. The wall-clock
	// comparison here is the one documented age use of the wall axis (§5.4.4
	// "Boot"): a persisted timestamp predates this process and has no monotonic
	// reading, so only the boot comparison may use it. Runtime ageing stays on
	// the monotonic axis. The pass writes the UNKNOWN transitions (cause
	// staleness) and reevaluates the affected groups.
	// An upgrade stamp is bookkeeping, not evidence that the current
	// configuration first took effect today.
	var generationFloor time.Time
	if hasGenerationStartedAt {
		generationFloor = generationStartedAt
	}
	deferred, immediateSinks, bootExpiredSinks := e.ageAtBoot(ctx, generationFloor)

	// Groups are evaluated once at boot so the first snapshot already reports
	// degraded_children, and so a group the store has no row for still reports
	// the verdict its restored children imply (§6.5). This evaluation writes no
	// transition: it changes no observed state, it *is* the state of the graph.
	e.evaluateAll()

	// Keep all boot group commits in order until retries and deferred
	// evaluations finish. Delivering a retry immediately could overtake
	// an earlier transition for the same group from ageAtBoot.
	e.mu.Lock()
	groupSinks := immediateSinks
	if len(e.pendingGroups) > 0 {
		// A deferred parent already sees every expired monitor and every
		// immediate child commit. A child's interval start can clamp its
		// transition later than the monitor expiry after a wall clock step.
		floors := make(map[string]time.Time)
		raiseFloor := func(id string, at time.Time) {
			if prev, ok := floors[id]; !ok || at.After(prev) {
				floors[id] = at
			}
		}
		for _, d := range deferred {
			for id := range d.affected {
				raiseFloor(id, d.at)
			}
		}
		for _, s := range immediateSinks {
			for _, parent := range e.parents[s.t.ResourceID] {
				raiseFloor(parent, s.t.At)
			}
		}

		// Retry first to retain the original repair cause (D11.3). Skip
		// failed repairs during replay so expiry cannot replace that cause.
		groupSinks = append(groupSinks, e.retryPendingGroupsCollect(ctx, bootAt, floors)...)
		for _, d := range deferred {
			for id := range e.pendingGroups {
				delete(d.affected, id)
			}
			if len(d.affected) > 0 {
				groupSinks = append(groupSinks, e.reevaluateAffectedCollect(ctx, d.affected, d.at, d.cause, floors)...)
			}
		}
	}
	// Reverse the dependency order for roll-up (§9.3), preserving commit
	// order within each resource, then deliver the monitor transitions.
	if len(groupSinks) > 0 {
		byGroup := make(map[string][]groupSinkTransition)
		for _, s := range groupSinks {
			byGroup[s.t.ResourceID] = append(byGroup[s.t.ResourceID], s)
		}
		for i := len(e.groupOrder) - 1; i >= 0; i-- {
			for _, s := range byGroup[e.groupOrder[i]] {
				e.recordTransition(ctx, s.id, s.sink, s.t, "", "")
			}
		}
	}
	for _, p := range bootExpiredSinks {
		e.recordTransition(ctx, p.id, p.sink, p.t, p.class, p.diagnostic)
	}
	e.mu.Unlock()

	// A semantic change while the process was stopped is an applied
	// configuration, so the group verdicts are re-evaluated exactly as a reload
	// re-evaluates them (§5.4.4 "Reload re-evaluation", §6.6): the restored
	// verdicts belong to the previous membership graph, and a push member that
	// is already DOWN observes nothing later that could correct them. The pass
	// runs after the boot evaluation, pending-repair retry and deferred
	// boot-expiry replay and before the engine is readable, and it writes only
	// a verdict that differs from the persisted one, like every other group
	// pass (D-REL). Groups that are still pending after the retry above are
	// skipped so a second attempt in the same boot cannot overwrite their
	// original repair cause with CauseReload.
	if configurationChanged {
		e.mu.Lock()
		affected := make(map[string]bool, len(e.groups))
		for id := range e.groups {
			if _, pending := e.pendingGroups[id]; pending {
				continue
			}
			affected[id] = true
		}
		e.reevaluateAffected(ctx, affected, bootAt, model.CauseReload)
		e.mu.Unlock()
	}

	// §7: the first execution of every enabled monitor is due immediately, so a
	// restart resolves the persisted state without waiting a full interval. It
	// is flagged as the first execution because it cannot be late — there was
	// no earlier slot it was promised against — and reporting boot-startup time
	// as scheduler lag would make every restart look like a saturated scheduler.
	now := e.clk.Now()
	for _, id := range e.monitorOrder {
		m := e.monitors[id]
		if !m.cfg.Enabled {
			continue
		}
		if !m.schedulable() {
			if m.cfg.Type == config.MonitorTypePush {
				// Deliberate, not defensive: a push monitor is reported, never
				// probed, so it is never due and has no timer (§5.2). Silence
				// is the staleness deadline's business, not the scheduler's.
				continue
			}
			// Defensive: the resolver populates exactly the block matching the
			// declared type, so this should not happen for a validated
			// configuration. An enabled monitor with no runnable check cannot be
			// scheduled and stays UNKNOWN rather than panicking the scheduler.
			e.log.Warn("enabled monitor has no check block for its type and is not scheduled",
				"monitor", id, "type", m.cfg.Type)
			continue
		}
		m.next = now
		m.firstDue = true
	}

	e.log.Info("engine ready", "config_generation", gen,
		"monitors", len(e.monitors), "groups", len(e.groups))
	return nil
}

// stampGenerationBoundary persists the start of a generation: its timestamp and
// the insertion watermark of the results that already exist (D11.2). The
// watermark is read immediately before the atomic write, while the caller can
// admit no new check (boot runs before Run; a reload holds e.mu), so every
// result already committed sits at or below it and every later result above it.
//
// The timestamp alone is not enough: results.at has second precision, so a
// failure recorded just before a reload in the same wall second would compare
// equal to the boundary and be restored as evidence for the new configuration.
// The id bound is what makes that row's exclusion exact.
func (e *Engine) stampGenerationBoundary(ctx context.Context, gen int64, fingerprint string, at time.Time) (int64, error) {
	watermark, err := e.st.MaxResultID(ctx)
	if err != nil {
		return 0, err
	}
	if err := e.st.SetConfigStateStarted(ctx, gen, fingerprint, at, watermark); err != nil {
		return 0, err
	}
	return watermark, nil
}

// buildRuns indexes the resolved configuration into runtime state: one run per
// configured monitor and group (disabled resources included — they are
// configured, and the snapshot reports them as EXCLUDED, §5.4.5), the reverse
// child→parents index a change is propagated through (§6.1), and the
// child-before-parent order groups are evaluated in.
func (e *Engine) buildRuns() {
	e.monitors = make(map[string]*monitorRun, len(e.cfg.Monitors))
	e.groups = make(map[string]*groupRun, len(e.cfg.Groups))
	e.parents = make(map[string][]string)

	for _, m := range e.cfg.Monitors {
		e.monitors[m.ID] = &monitorRun{cfg: m}
		e.monitorOrder = append(e.monitorOrder, m.ID)
	}
	for _, g := range e.cfg.Groups {
		gr := &groupRun{
			cfg: g,
			spec: eval.GroupSpec{
				Policy:          g.Policy,
				QuorumThreshold: g.QuorumThreshold,
				// The evaluator needs "unset" (0), not the effective display
				// value, so the default floor stays distinguishable from an
				// explicit one. ANY's table is uniform either way (spec
				// decision 3).
				DegradedFloor:    g.EvaluatorDegradedFloor(),
				TolerateDegraded: g.TolerateDegraded,
			},
		}
		for _, mem := range g.Members {
			if !mem.Enabled {
				// EXCLUDED: it contributes nothing to n or to any threshold
				// (§5.4.5, §6.2).
				continue
			}
			// The loader resolves every weight to a positive integer. A
			// hand-built Config may leave it zero, and the evaluator would then
			// sum 0 while the snapshot defaults the display weight to 1; the
			// engine normalizes once so state, sums and weights agree (§6.2).
			weight := mem.Weight
			if weight < 1 {
				weight = 1
			}
			gr.members = append(gr.members, memberRun{id: mem.ID, weight: weight})
		}
		e.groups[g.ID] = gr
		e.groupOrder = append(e.groupOrder, g.ID)
	}

	// The reverse index maps a child to every group that contains it. It covers
	// disabled membership too, so it is also the dependency graph orderGroups
	// sorts; reevaluateGroups skips disabled groups explicitly, because a
	// disabled group is EXCLUDED and never changes.
	for _, g := range e.cfg.Groups {
		for _, mem := range g.Members {
			if !knownKind(mem.Kind) {
				continue
			}
			e.parents[mem.ID] = append(e.parents[mem.ID], g.ID)
		}
	}
	e.groupOrder = e.orderGroups()
}

// knownKind reports whether a member reference names a resource this package
// evaluates. Configuration validation resolves every reference to one of the
// two kinds (§4.3); anything else is ignored rather than guessed at.
func knownKind(k model.ResourceKind) bool {
	return k == model.KindMonitor || k == model.KindGroup
}

// restoreMonitor adopts the persisted state of one monitor and re-derives its
// hysteresis counters.
//
// The counters describe the run of results that produced the open state
// interval, so they are re-derived from the results observed at or after the
// later of two boundaries (D10.6, D11.2):
//
//   - the open interval's start: a result from before it belongs to a previous
//     interval and is not evidence about this one;
//   - the start of the semantic configuration generation in force: a semantic
//     change on the check's own semantics is a counter reset, because the old
//     URL's, threshold's or cadence's failures say nothing about the new
//     configuration.
//
// The generation boundary — not the open interval's own generation — is what
// decides. A reload bumps the generation and stamps its start without closing
// any interval, so a failure recorded after the reload is valid evidence for the
// configuration now in force even though the interval is older, and a restart
// keeps it (D11.2). The persisted state is always kept (the store's last-known
// state is the honest first snapshot); only the counter is bounded. When another
// monitor's change caused the bump, the reset is conservative — one extra
// observation before a transition, never a premature one.
//
// The boundary has two halves, and both are applied: the timestamp, plus the
// generation's result-id watermark. A result recorded just before a reload in
// the same wall second passes the timestamp bound (second precision), so the
// watermark is what excludes it; a result recorded after the reload has a
// greater id and is counted.
//
// D12.2 adds the decisive bound: only results recorded under the generation in
// force are read at all. The timestamp and watermark remain as a compatibility
// bound, because neither can place a check that was admitted before a reload and
// completed after it — that row has an id above the watermark and an at inside
// the reload's wall second, so only its stored config_generation excludes it.
//
// A missing boundary (a database written before D11.2) is stamped by boot to the
// boot instant with the current result id: every pre-existing result is excluded
// — by time, or by id when it shares the boot second — so the counters start at
// zero once, and from then on the boundary is exact.
func (e *Engine) restoreMonitor(ctx context.Context, rs store.ResourceState) error {
	m := e.monitors[rs.ResourceID]
	if m == nil {
		// A resource the configuration no longer declares. Its history stays
		// attributable to its id (§5.4.5); there is nothing to run.
		return nil
	}
	m.lastClass, m.lastAt = rs.ResultClass, rs.LastCheckAt
	m.latencyMS, m.errText = rs.LatencyMS, rs.Error
	m.intervalStart = rs.IntervalStartAt

	// The counters are not persisted anywhere (§8.1 lists current state, not
	// counters), so they are re-derived from the results observed at or after
	// the boundary and recorded after its watermark, bounded by the threshold
	// that could still move the state (§5.4.2). A zero boundary means "no
	// bound"; boot has always resolved a real generation start by this point.
	//
	// The read is also filtered to the generation in force (D12.2). A check
	// admitted before a reload can complete after it, with an id above the
	// watermark and an at inside the reload's wall second, so neither of the
	// compatibility bounds excludes it; the generation it was admitted under
	// does.
	boundary := rs.IntervalStartAt
	if e.generationStartedAt.After(boundary) {
		boundary = e.generationStartedAt
	}
	th := thresholds(m.cfg)
	newest, err := e.st.RecentResultsForGeneration(ctx, m.cfg.ID, e.configGeneration, boundary, e.generationResultID, thresholdBound(th))
	if err != nil {
		return fmt.Errorf("engine: restore hysteresis for %s: %w", m.cfg.ID, err)
	}
	m.ms = bootMonitorState(rs.State, newest, th)
	return nil
}

// restoreGroup adopts the persisted state of one group (§10.2: storage supplies
// the last-known state). Its degraded_children count comes from the boot
// evaluation, which is a fact about the children rather than about the state.
func (e *Engine) restoreGroup(rs store.ResourceState) {
	g := e.groups[rs.ResourceID]
	if g == nil {
		return
	}
	g.state = rs.State
	g.observed = true
	g.configGeneration = rs.ConfigGeneration
	g.intervalStart = rs.IntervalStartAt
}

// thresholds reads a monitor's effective hysteresis counters (§5.4.2).
func thresholds(m *config.Monitor) state.Thresholds {
	return state.Thresholds{Failure: m.FailureThreshold, Recovery: m.RecoveryThreshold}
}

// thresholdBound is how many recent results are needed to re-derive the
// counters: at most the larger threshold, because a run at or beyond it would
// already have moved the state (§5.4.2).
func thresholdBound(th state.Thresholds) int {
	if th.Failure > th.Recovery {
		return th.Failure
	}
	return th.Recovery
}

// bootMonitorState seeds the state machine of a restored monitor.
//
// Only the counter that can still produce a transition is restored: UP is
// damped by consecutive failures towards DOWN, DOWN by consecutive successes
// towards UP, and after UNKNOWN §5.4.4 bypasses hysteresis entirely, so a count
// there is unreachable and stays zero. The walk stops at the threshold for the
// same reason — a longer run is a state the store would not have reported.
func bootMonitorState(st model.State, newest []store.CheckResult, th state.Thresholds) state.MonitorState {
	held := 0
	switch st {
	case model.StateUp:
		for held < len(newest) && held < th.Failure && !newest[held].OK {
			held++
		}
		return state.MonitorState{State: model.StateUp, ConsecutiveFail: held}
	case model.StateDown:
		for _, result := range newest {
			if !result.OK || held >= th.Recovery {
				break
			}
			held++
			if result.Disposition == store.ResultAfterDeadline {
				break
			}
		}
		return state.MonitorState{State: model.StateDown, ConsecutiveOK: held}
	default:
		// UNKNOWN, or a state a leaf monitor cannot hold: §5.4.4 resolves the
		// next result directly, without consulting a threshold, and boot has no
		// observation to count, so no counter is derived.
		return state.MonitorState{State: st}
	}
}

// Snapshot composes the current state of every configured resource from the
// resolved configuration, the restored and observed state, the group
// evaluations and the scheduler (§10.2). It is safe to call concurrently with
// Run: both read and write the same state under one mutex.
//
// Ordering is by id, so two snapshots of an unchanged system are byte-identical
// apart from generated_at.
func (e *Engine) Snapshot(ctx context.Context) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	snap := Snapshot{
		GeneratedAt: e.clk.Now(),
		Monitors:    make([]MonitorView, 0, len(e.monitors)),
		Groups:      make([]GroupView, 0, len(e.groups)),
	}

	for _, id := range sortedIDs(e.monitorOrder) {
		m := e.monitors[id]
		view := MonitorView{
			ID:          id,
			Name:        m.cfg.Name,
			ResultClass: m.lastClass,
			LastCheckAt: m.lastAt,
			LatencyMS:   m.latencyMS,
			Error:       m.errText,
			Enabled:     m.cfg.Enabled,
			Published:   m.cfg.Published,
			Type:        m.cfg.Type,
			Interval:    m.cfg.Interval,
			MaxAge:      m.cfg.MaxAge,
		}
		switch {
		case !m.cfg.Enabled:
			// §5.4.5: excluded from evaluation and never DOWN.
			view.State = model.StateExcluded
		case m.ms.State == "":
			// §5.4.4: no successful observation yet.
			view.State = model.StateUnknown
		default:
			view.State = m.ms.State
		}
		if m.schedulable() {
			view.NextCheckAt = m.next
			view.SchedulerLag = m.lag
		}
		snap.Monitors = append(snap.Monitors, view)
	}

	for _, id := range sortedIDs(e.groupOrder) {
		g := e.groups[id]
		view := GroupView{
			ID:               id,
			Name:             id,
			Policy:           g.cfg.Policy,
			Published:        g.cfg.Published,
			TolerateDegraded: g.cfg.TolerateDegraded,
			DegradedFloor:    g.cfg.DegradedFloor,
			DegradedChildren: g.degradedChildren,
			ConfigGeneration: g.configGeneration,
			Children:         make([]string, 0, len(g.members)),
			Weights:          make(map[string]int, len(g.members)),
			AvailableWeight:  g.availableWeight,
			UnknownWeight:    g.unknownWeight,
			TotalWeight:      g.totalWeight,
		}
		for _, mem := range g.members {
			view.Children = append(view.Children, mem.id)
			// A member with no configured weight reports 1, the §6.2 default;
			// the loaded configuration already resolves it that way, and this
			// keeps a hand-built configuration honest in the snapshot.
			w := mem.weight
			if w == 0 {
				w = 1
			}
			view.Weights[mem.id] = w
		}
		switch {
		case !g.cfg.Enabled:
			view.State = model.StateExcluded
		case g.state == "":
			view.State = model.StateUnknown
		default:
			view.State = g.state
		}
		snap.Groups = append(snap.Groups, view)
	}

	return snap, nil
}

// sortedIDs returns a copy of ids sorted so snapshots are deterministic.
func sortedIDs(ids []string) []string {
	out := append([]string(nil), ids...)
	sort.Strings(out)
	return out
}
