package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

const (
	// pendingJobLimit is the §9.3 drain batch. It matches the store's maximum
	// page size, so a storm greater than this is drained over successive ticks
	// rather than in one unbounded read.
	pendingJobLimit = 500
	// tickInterval is the dispatcher cadence. Delivery latency is dominated by
	// the coalescing window, not by this.
	tickInterval = time.Second
	// drainTimeout bounds the final Tick Run performs after ctx is cancelled.
	drainTimeout = 5 * time.Second
	// dispatcherWorkers is the maximum number of destinations one tick delivers
	// to concurrently (§3d). It is a constant, not a configuration key: the pool
	// keeps one hung provider from serializing every other destination, while
	// four is small enough that a slow provider is not multiplied across the
	// whole configuration. A destination's jobs stay serialized within its
	// worker, so ordering per destination is preserved.
	dispatcherWorkers = 4
	// jobDead is the terminal state of a queued job whose destination is no
	// longer in the configuration (D-REL). It is not a delivery failure: no
	// provider was called and no retry can ever succeed, so the job is never
	// picked up again.
	jobDead = "dead"
	// attemptsExhaustedDiagnostic is the fixed last_error of a queued job whose
	// attempt budget was already spent when it came up. It is a local
	// diagnostic, not a provider error: no provider was called.
	attemptsExhaustedDiagnostic = "attempt budget exhausted"
	// sendDeadlineElapsedDiagnostic is the fixed last_error of a job whose charge
	// committed after its send deadline had already passed. It is a local
	// diagnostic, not a provider error: the provider was never started.
	sendDeadlineElapsedDiagnostic = "delivery deadline elapsed before the send started"
	// destinationFilterDiagnostic is the fixed last_error of a queued job whose
	// destination was replaced by a reload with a filter that no longer covers
	// it. It is a local diagnostic, not a provider error: the job's resource is
	// excluded now, so it must not be sent. It names no resource.
	destinationFilterDiagnostic = "destination filter no longer matches"
	// payloadEventMismatchDiagnostic is the fixed last_error of a job whose
	// decoded payload event disagrees with the durable row event. The payload is
	// what the provider would receive while routing used the row, so a
	// disagreement could deliver an event the destination excludes.
	payloadEventMismatchDiagnostic = "job payload event does not match the queued event"
)

// delivery is one rendered job handed to a provider.
type delivery struct {
	destination *config.Destination
	data        TemplateData
	// payload is the canonical JSON body, with incident_id already patched
	// from the durable job row.
	payload string
	// sendDeadline is the absolute instant the provider call is bounded by. The
	// store computes it inside the charge transaction (charge instant + timeout)
	// and the reservation's fallback retry deadline is based on the same instant,
	// so a writer wait is not spent against the allowance and a lost outcome
	// write cannot reschedule the retry before the attempt could have finished.
	// A zero value means the caller did not charge a send (a direct provider
	// call); the destination's own timeout then applies.
	sendDeadline time.Time
}

// Dispatcher drains notification jobs and delivers them (§9.3). It runs on its
// own goroutine; a delivery failure is recorded on the job and never reaches
// the engine.
type Dispatcher struct {
	cfg     *config.Config
	st      Store
	clk     clock.Clock
	log     *slog.Logger
	dests   map[string]*config.Destination
	parents map[resourceKey][]string

	// httpClient is the base client for webhook deliveries; the per-request
	// timeout comes from the destination. It is a seam for tests.
	httpClient *http.Client

	// source is the global outbound source address, resolved once at
	// construction: webhook deliveries inherit it, and there is no
	// per-destination key. nil means the route default. It is resolved here
	// rather than per delivery because the value is restart-only in the
	// configuration; a reload builds a new Dispatcher.
	source *netguard.Source

	// badSource records that the configured global source did not parse. The
	// loader rejects such a value, so this can only come from a hand-built
	// configuration. Every webhook attempt then fails closed: falling back to
	// the route default would deliver from an address the operator did not ask
	// for.
	badSource bool

	// send is the provider seam. It defaults to sendDelivery, which dispatches
	// on destination type; tests replace it with a fake provider.
	send func(ctx context.Context, req delivery) error

	// drainOnCancel controls whether Run performs a final Tick after ctx is
	// cancelled. It is true by default, for shutdown: the dispatcher is the
	// last drain of the durable queue before the store closes. A reload sets
	// it false before cancelling, because a replacement dispatcher with the
	// new configuration is about to take over; draining here would decide
	// jobs under the old destinations (possibly dead-lettering one whose
	// destination exists only in the new configuration).
	drainOnCancel atomic.Bool

	// tickMu serializes Tick. Without it, two callers could read the same
	// queued job before either finishes it and both deliver — a double-send.
	// The per-destination-batch coalescing set only lives inside one worker, so
	// it cannot replace this lock. The lock is not tied to ctx: a caller whose
	// context is cancelled still returns normally (its workers skip new work),
	// and the next tick is free to run.
	tickMu sync.Mutex
}

// resourceKey identifies a monitor or group inside the parent index.
type resourceKey struct {
	kind model.ResourceKind
	id   string
}

// NewDispatcher returns a Dispatcher over cfg, st and clk (D23).
func NewDispatcher(cfg *config.Config, st Store, clk clock.Clock, log *slog.Logger) *Dispatcher {
	if log == nil {
		log = slog.Default()
	}
	d := &Dispatcher{
		cfg:        cfg,
		st:         st,
		clk:        clk,
		log:        log,
		dests:      map[string]*config.Destination{},
		parents:    map[resourceKey][]string{},
		httpClient: &http.Client{},
	}
	if cfg != nil && cfg.Notifications != nil {
		for _, dest := range cfg.Notifications.Destinations {
			if dest != nil {
				d.dests[dest.ID] = dest
			}
		}
	}
	// The global outbound source is restart-only, so resolving it once here is
	// correct for the dispatcher's whole lifetime: a reload constructs a new
	// one with the new configuration. An unparsable value cannot survive Load;
	// a hand-built config that carries one fails every webhook attempt rather
	// than silently delivering from the route default.
	if cfg != nil {
		src, err := netguard.ParseSource(cfg.Risu.Networking.OutboundSourceAddress)
		if err != nil {
			d.badSource = true
		} else {
			d.source = src
		}
	}
	d.buildParentIndex()
	d.send = d.sendDelivery
	d.drainOnCancel.Store(true)
	return d
}

// SetDrainOnCancel controls the final Tick Run performs after ctx is cancelled.
//
// It is true by default and must stay true for shutdown, where that tick is the
// last chance to attempt a due job before the store closes. A reload sets it to
// false before cancelling the old dispatcher: the replacement dispatcher with
// the new configuration owns the queue from then on, so a final tick here would
// route jobs using the configuration being replaced. It is safe to call while
// Run is executing; callers must set it before cancelling ctx.
func (d *Dispatcher) SetDrainOnCancel(drain bool) {
	d.drainOnCancel.Store(drain)
}

// buildParentIndex indexes each enabled member under its enabled parent group.
// Roll-up follows the same enabled membership as group evaluation; a disabled
// group can still have an open incident from before the reload.
func (d *Dispatcher) buildParentIndex() {
	if d.cfg == nil {
		return
	}
	for _, g := range d.cfg.Groups {
		if g == nil || !g.Enabled {
			continue
		}
		for _, m := range g.Members {
			if !m.Enabled {
				continue
			}
			k := resourceKey{kind: m.Kind, id: m.ID}
			d.parents[k] = append(d.parents[k], g.ID)
		}
	}
}

// Run ticks the dispatcher every second until ctx is cancelled. On
// cancellation it performs one final drain when drainOnCancel is set (the
// default), so a shutdown does not leave a due job queued; a reload disables
// that drain because the replacement dispatcher owns the queue.
func (d *Dispatcher) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			if d.drainOnCancel.Load() {
				drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainTimeout)
				if err := d.Tick(drainCtx, d.clk.Now()); err != nil {
					d.log.Error("notify: final dispatch drain", "err", err)
				}
				cancel()
			}
			return
		case <-d.clk.After(tickInterval):
			if err := d.Tick(ctx, d.clk.Now()); err != nil {
				d.log.Error("notify: dispatch tick", "err", err)
			}
		}
	}
}

// Tick processes every due job once, oldest first (§9.3). Jobs are grouped by
// destination and delivered by a bounded pool of dispatcherWorkers workers, one
// destination per worker: a destination's jobs keep their order, and a slow
// provider can hold only its own worker (§3d). Delivery failures are recorded
// on their jobs and never returned: the loop must survive a broken destination.
// The returned error reports only that the pending queue itself could not be
// read.
func (d *Dispatcher) Tick(ctx context.Context, now time.Time) error {
	d.tickMu.Lock()
	defer d.tickMu.Unlock()

	jobs, err := d.st.PendingJobs(ctx, now, pendingJobLimit)
	if err != nil {
		d.log.Error("notify: list pending jobs", "err", err)
		return err
	}

	// PendingJobs returned the jobs oldest first. Splitting them into batches by
	// first appearance in that order keeps the global oldest-first selection and
	// the per-destination order; only the delivery of distinct destinations now
	// interleaves.
	order := make([]string, 0, len(jobs))
	batches := make(map[string][]*store.NotificationJob, len(jobs))
	for i := range jobs {
		id := jobs[i].Destination
		if _, ok := batches[id]; !ok {
			order = append(order, id)
		}
		batches[id] = append(batches[id], &jobs[i])
	}

	workers := dispatcherWorkers
	if workers > len(order) {
		workers = len(order)
	}

	work := make(chan []*store.NotificationJob)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for batch := range work {
				// Each destination belongs to one worker for the entire tick.
				attempted := make(map[store.DeliveryKey]bool)
				for _, job := range batch {
					// A cancelled context stops new work; jobs that were not
					// started stay queued for a later tick.
					if ctx.Err() != nil {
						return
					}
					d.tickJob(ctx, job, attempted)
				}
			}
		}()
	}

feed:
	for _, id := range order {
		select {
		case work <- batches[id]:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	return nil
}

// tickJob applies the §9.3 suppression order. A batch can take minutes, so
// each job needs current timestamps and current incident and silence decisions.
func (d *Dispatcher) tickJob(ctx context.Context, job *store.NotificationJob, attempted map[store.DeliveryKey]bool) {
	now := d.clk.Now()

	ev, err := decodePayload(job.Payload)
	if err != nil {
		d.finish(ctx, now, job, store.JobOutcome{
			State:     store.JobFailed,
			Attempts:  job.Attempts,
			LastError: bound(fmt.Sprintf("invalid job payload: %v", err), maxLastError),
		})
		d.log.Error("notify: invalid job payload", "job", job.ID, "destination", job.Destination, "err", err)
		return
	}
	// The job row is authoritative for the incident id: an opened payload was
	// encoded before the store assigned one.
	ev.IncidentID = job.IncidentID
	if job.LegacyDiagnostic {
		ev.Diagnostic = ""
	}

	// The payload is what the provider would receive, while routing and the
	// destination filter use the row's event. They are written together in the
	// enqueue transaction, so a non-empty disagreement means the row was
	// rewritten or corrupted; delivering it could send an event the destination
	// excludes. Reject it before any incident, silence, roll-up or charge work.
	// Fill an omitted legacy payload event from the row before delivery.
	if ev.Event != "" && ev.Event != job.Event {
		d.finish(ctx, now, job, store.JobOutcome{
			State:     jobDead,
			Attempts:  job.Attempts,
			LastError: payloadEventMismatchDiagnostic,
		})
		d.log.Error("notify: job payload event does not match the queued event",
			"job", job.ID, "destination", job.Destination)
		return
	}
	ev.Event = job.Event

	dest := d.dests[job.Destination]
	if dest == nil {
		// D-REL: a destination removed by a reload makes this job permanently
		// undeliverable. Finalize it terminally as dead — with no recorded
		// attempt and no next_attempt_at — so PendingJobs never returns it
		// again. No provider was contacted, so dead-lettering is not a delivery
		// attempt and must not consume retry budget (N3). Recording it as
		// failed would suggest a retry budget that does not exist, and leaving
		// it queued would spin forever.
		d.finish(ctx, now, job, store.JobOutcome{
			State:     jobDead,
			Attempts:  job.Attempts,
			LastError: bound(fmt.Sprintf("unknown destination %q", job.Destination), maxLastError),
		})
		d.log.Error("notify: unknown destination", "job", job.ID, "destination", job.Destination)
		return
	}

	// Filters are applied when the job is enqueued, but dest is the *current*
	// destination looked up by id. A reload may reuse the id for a destination
	// with different resources/events, so re-check the filters here, before any
	// incident, silence, roll-up or charge work. An older job that no longer
	// matches is terminal: sending it would disclose a resource the current
	// destination excludes. No provider is contacted and no attempt is spent; the
	// diagnostic is fixed text and names no resource. The payload event was
	// checked above, so job.Event is the event the provider would receive.
	if !destinationMatches(dest, ev.Resource.ID, job.Event) {
		d.finish(ctx, now, job, store.JobOutcome{
			State:     jobDead,
			Attempts:  job.Attempts,
			LastError: destinationFilterDiagnostic,
		})
		d.log.Info("notify: destination filter no longer matches",
			"job", job.ID, "destination", dest.ID)
		return
	}

	kind := model.ResourceKind(ev.Resource.Kind)

	// 0. An opening job whose incident has already resolved is obsolete: a
	// delayed retry must not tell recipients about an outage that is over. The
	// incident row is the durable truth, so a job whose row is gone is dropped
	// the same way. A failed read is not evidence either way: the job stays
	// queued and the next tick retries (D10.4). A resolved job is checked in
	// the other direction by 0b below.
	//
	// The check needs an incident id. The store stamps one into every job it
	// writes, so a row without one is synthetic or older than the stamp; it
	// keeps the ordinary path rather than being dropped on a missing id.
	if job.Event == "opened" && job.IncidentID > 0 {
		in, err := d.st.IncidentByID(ctx, job.IncidentID)
		if err != nil {
			if errors.Is(err, store.ErrIncidentNotFound) {
				d.finish(ctx, now, job, store.JobOutcome{State: store.JobObsolete, Attempts: job.Attempts})
				d.log.Info("notify: opening obsolete, incident missing",
					"job", job.ID, "destination", dest.ID, "incident", job.IncidentID)
				return
			}
			d.log.Error("notify: read incident for opening job",
				"job", job.ID, "destination", dest.ID, "incident", job.IncidentID, "err", err)
			return
		}
		if in == nil || !in.ResolvedAt.IsZero() {
			d.finish(ctx, now, job, store.JobOutcome{State: store.JobObsolete, Attempts: job.Attempts})
			d.log.Info("notify: opening obsolete, incident resolved",
				"job", job.ID, "destination", dest.ID, "incident", job.IncidentID)
			return
		}
	}

	// 0b. A recovery job whose resource has a newer open incident is obsolete:
	// open → failed recovery → second open leaves the first recovery queued,
	// and delivering it would tell recipients the resource is up while it is
	// down again. This is the same "is this still true?" question as 0, asked
	// in the other direction (D11.4). Only a different, newer incident
	// supersedes the recovery; an open incident with the job's own id is not a
	// new outage and keeps the ordinary path. A failed read is not evidence
	// either way, so the job stays queued and the next tick retries. As in 0, a
	// job without an incident id is synthetic and keeps the ordinary path.
	if job.Event == "resolved" && job.IncidentID > 0 {
		in, open, err := d.st.OpenIncidentFor(ctx, kind, ev.Resource.ID)
		if err != nil {
			d.log.Error("notify: read open incident for resolved job",
				"job", job.ID, "destination", dest.ID, "resource", ev.Resource.ID, "err", err)
			return
		}
		if open && in != nil && in.ID != job.IncidentID {
			d.finish(ctx, now, job, store.JobOutcome{State: store.JobObsolete, Attempts: job.Attempts})
			d.log.Info("notify: recovery obsolete, newer incident open",
				"job", job.ID, "destination", dest.ID, "incident", job.IncidentID, "open", in.ID)
			return
		}
	}

	// 1. Silence suppresses delivery only (§9.1); the incident and this job
	// already exist and stay untouched.
	//
	// The clock is read immediately before the lookup and again after it. A slow
	// store read can outlast the silence, and deciding on the pre-read instant
	// would terminally silence a job the silence no longer covers. When the
	// returned silence has expired by the post-read clock, ask once more at the
	// fresh instant: overlapping silences are allowed, and the store's answer
	// (longest coverage) may still have run out while another one covers the
	// delivery. One re-query bounds the work; a second stale answer is treated
	// as no silence rather than looping.
	now = d.clk.Now()
	silence, silenced, err := d.st.ActiveSilence(ctx, kind, ev.Resource.ID, now)
	if err != nil {
		// Without a reliable silence answer, leave the job queued rather than
		// risk notifying through a silence; the next tick retries.
		d.log.Error("notify: read active silence", "job", job.ID, "kind", kind, "id", ev.Resource.ID, "err", err)
		return
	}
	now = d.clk.Now()
	if silenced && (silence == nil || !silence.Until.After(now)) {
		silence, silenced, err = d.st.ActiveSilence(ctx, kind, ev.Resource.ID, now)
		if err != nil {
			d.log.Error("notify: re-read active silence", "job", job.ID, "kind", kind, "id", ev.Resource.ID, "err", err)
			return
		}
		now = d.clk.Now()
		if silenced && (silence == nil || !silence.Until.After(now)) {
			// Still expired at the fresh instant: it is not evidence for
			// suppressing now.
			silenced = false
		}
	}
	// Suppression is terminal. A silence or parent incident can end before
	// the job is eligible, so wait out the enqueue window before deciding.
	rolledUp := false
	if !silenced {
		var cancelled bool
		rolledUp, cancelled = d.rolledUp(ctx, kind, ev.Resource.ID)
		if cancelled {
			return
		}
		now = d.clk.Now()
	}
	coalesceWindow := d.coalesceWindow()
	if coalesceWindow > 0 && now.Before(job.CreatedAt.Add(coalesceWindow)) {
		return
	}
	if silenced {
		d.finish(ctx, now, job, store.JobOutcome{State: store.JobSilenced, Attempts: job.Attempts})
		d.log.Info("notify: delivery silenced", "job", job.ID, "destination", dest.ID, "resource", ev.Resource.ID)
		return
	}

	// 2. Roll-up: a child inside a group with an open incident is covered by
	// the group's notification (§9.3). A group is never rolled up by itself.
	if rolledUp {
		d.finish(ctx, now, job, store.JobOutcome{State: store.JobRolledUp, Attempts: job.Attempts})
		d.log.Info("notify: delivery rolled up", "job", job.ID, "destination", dest.ID, "resource", ev.Resource.ID)
		return
	}

	// 3. Coalescing absorbs a correlated storm: one delivery per destination
	// per incident per event type per window, and the excess is discarded
	// rather than deferred (§9.3, §14.3, D3). The incident id and event type
	// are part of the key, so a busy incident never absorbs another incident's
	// transition. A later job in the same window is coalesced too.
	key := store.DeliveryKey{Destination: dest.ID, IncidentID: job.IncidentID, Event: job.Event}
	if coalesceWindow > 0 {
		if attempted[key] {
			d.coalesce(ctx, now, job, dest)
			return
		}
		last, ok, err := d.st.LastDelivery(ctx, key)
		if err != nil {
			d.log.Error("notify: last delivery", "job", job.ID, "destination", dest.ID, "err", err)
			return
		}
		// The read can be slow: measure the window from the decision instant, not
		// from the sample taken before it, or a delivery that has just left the
		// window would still absorb this job.
		now = d.clk.Now()
		if ok && !last.Before(now.Add(-coalesceWindow)) {
			d.coalesce(ctx, now, job, dest)
			return
		}
	}

	// 4. Deliver. The charge, the budget check and the job's attempt counter are
	// one writer transaction immediately before egress: a provider that receives
	// the request followed by a cancellation or a failed outcome write must still
	// consume the rate-limit budget, and the check cannot race the charge. The
	// store reads the clock inside that transaction, so a long writer wait cannot
	// age the charge out of the window (§9.3), and it derives the send deadline
	// from the same reading, so the wait is not spent against the send allowance.
	//
	// A queued row can already have spent the whole retry budget: an older
	// release left it at the old count after a lost outcome write. Sending it
	// would exceed max_attempts, and no retry can repair that, so it is finished
	// failed here without contacting the provider.
	if attempts := job.Attempts; attempts >= d.maxAttempts(dest) {
		d.finish(ctx, now, job, store.JobOutcome{
			State:     store.JobFailed,
			Attempts:  attempts,
			LastError: attemptsExhaustedDiagnostic,
		})
		d.log.Error("notify: attempt budget exhausted",
			"job", job.ID, "destination", dest.ID, "attempts", attempts)
		return
	}

	data := templateData(ev, probeName(d.probeName()))
	limit, window := d.rateLimit()
	// One absolute deadline for the whole attempt, computed by the store inside
	// the writer transaction that charges it: it starts when the attempt is
	// charged, so a wait behind the single writer is not charged against the send
	// allowance. The same instant bounds the provider call and bases the
	// reservation's fallback, so a lost outcome write cannot be retried while the
	// attempt (and its cleanup tail) could still be running.
	charged, sendDeadline, err := d.st.ReserveAttempt(ctx, job.ID, window, limit, d.sendTimeout(dest), d.retryDelay(dest))
	if err != nil {
		// Without a durable charge the send would escape the budget, so it is
		// suppressed and retried by a later tick.
		d.log.Error("notify: reserve attempt", "job", job.ID, "destination", dest.ID, "err", err)
		return
	}
	if !charged {
		// The budget was spent inside the same transaction that would have
		// charged this attempt. It is terminal, not a deferral, and the outcome
		// carries the decision time rather than the tick label.
		decidedAt := d.clk.Now()
		d.finish(ctx, decidedAt, job, store.JobOutcome{
			State:    store.JobRateLimited,
			Attempts: job.Attempts,
		})
		d.log.Info("notify: delivery rate limited", "job", job.ID, "destination", dest.ID)
		return
	}
	// Mark attempted only once the charge commits so a transient reservation
	// failure or rate-limit rejection cannot coalesce sibling jobs in this tick.
	attempted[key] = true
	// The deadline is a gate, not only a context bound: a context that has
	// already expired does not stop a provider from starting, and a script's
	// side effects are exactly what the bound exists to prevent. The charge
	// already committed, so the attempt stays spent; the job is queued at the
	// reservation's fallback (deadline + cleanup allowance + retryDelay, rounded
	// up by the store) and the provider is not contacted.
	if startedAt := d.clk.Now(); !startedAt.Before(sendDeadline) {
		attempts := job.Attempts + 1
		if attempts >= d.maxAttempts(dest) {
			d.finish(ctx, startedAt, job, store.JobOutcome{
				State:     store.JobFailed,
				Attempts:  attempts,
				LastError: sendDeadlineElapsedDiagnostic,
			})
			d.log.Error("notify: send deadline elapsed",
				"job", job.ID, "destination", dest.ID, "attempts", attempts)
			return
		}
		d.finish(ctx, startedAt, job, store.JobOutcome{
			State:         store.JobQueued,
			At:            startedAt,
			NextAttemptAt: sendDeadline.Add(d.retryDelay(dest)),
			Attempts:      attempts,
			LastError:     sendDeadlineElapsedDiagnostic,
		})
		d.log.Warn("notify: send deadline elapsed",
			"job", job.ID, "destination", dest.ID, "attempts", attempts)
		return
	}
	err = d.send(ctx, delivery{
		destination:  dest,
		data:         data,
		payload:      ev.canonical(),
		sendDeadline: sendDeadline,
	})
	// The send is the slow step: the outcome belongs to the instant the provider
	// answered, not to the tick's start, so the retry deadline is measured from
	// here.
	completed := d.clk.Now()
	attempts := job.Attempts + 1
	if err == nil {
		d.finish(ctx, now, job, store.JobOutcome{
			State:       store.JobDelivered,
			At:          completed,
			Attempts:    attempts,
			DeliveredAt: completed,
		})
		d.log.Info("notify: delivered", "job", job.ID, "destination", dest.ID, "attempts", attempts)
		return
	}

	lastErr := d.safeError(err, dest)
	maxAttempts := d.maxAttempts(dest)
	if attempts >= maxAttempts {
		d.finish(ctx, now, job, store.JobOutcome{
			State:     store.JobFailed,
			At:        completed,
			Attempts:  attempts,
			LastError: lastErr,
		})
		d.log.Error("notify: delivery failed",
			"job", job.ID, "destination", dest.ID, "attempts", attempts, "err", lastErr)
		return
	}

	next := completed.Add(d.retryDelay(dest))
	d.finish(ctx, now, job, store.JobOutcome{
		State:         store.JobQueued,
		At:            completed,
		NextAttemptAt: next,
		Attempts:      attempts,
		LastError:     lastErr,
	})
	d.log.Warn("notify: delivery retry scheduled",
		"job", job.ID, "destination", dest.ID, "attempts", attempts, "err", lastErr)
}

// coalesce records a job absorbed by the coalescing window.
func (d *Dispatcher) coalesce(ctx context.Context, now time.Time, job *store.NotificationJob, dest *config.Destination) {
	d.finish(ctx, now, job, store.JobOutcome{State: store.JobCoalesced, Attempts: job.Attempts})
	d.log.Info("notify: delivery coalesced", "job", job.ID, "destination", dest.ID)
}

// finish records an outcome, logging rather than propagating a store failure: a
// job that cannot be updated is retried by the next tick because it is still
// queued.
func (d *Dispatcher) finish(ctx context.Context, now time.Time, job *store.NotificationJob, o store.JobOutcome) {
	if o.At.IsZero() {
		o.At = now
	}
	if err := d.st.FinishJob(ctx, job.ID, o); err != nil {
		d.log.Error("notify: record job outcome",
			"job", job.ID, "destination", job.Destination, "state", o.State, "err", err)
	}
}

// rolledUp reports whether any enabled ancestor group reached through enabled
// membership has an open incident and roll_up enabled (§9.3). The walk starts
// at the resource's direct parents, so a group is never rolled up by itself.
// cancelled is true when ctx ends during the walk, so the caller leaves the
// job queued instead of falling through.
func (d *Dispatcher) rolledUp(ctx context.Context, kind model.ResourceKind, id string) (rolled, cancelled bool) {
	start := d.parents[resourceKey{kind: kind, id: id}]
	if len(start) == 0 {
		return false, false
	}
	seen := map[string]bool{}
	queue := append([]string(nil), start...)
	for len(queue) > 0 {
		if ctx.Err() != nil {
			return false, true
		}
		groupID := queue[0]
		queue = queue[1:]
		if seen[groupID] {
			continue
		}
		seen[groupID] = true

		g := d.group(groupID)
		if g != nil && g.RollUp {
			open, cancelled := d.groupOpen(ctx, groupID)
			if cancelled {
				return false, true
			}
			if open {
				return true, false
			}
		}
		// Continue upward even when this group does not roll up: a higher
		// ancestor with roll_up covers the resource transitively.
		queue = append(queue, d.parents[resourceKey{kind: model.KindGroup, id: groupID}]...)
	}
	if ctx.Err() != nil {
		return false, true
	}
	return false, false
}

// group returns a configured group.
func (d *Dispatcher) group(id string) *config.Group {
	if d.cfg == nil {
		return nil
	}
	return d.cfg.GroupByID[id]
}

// groupOpen reports whether the group has an open incident now.
// A read failure is logged and treated as "not open" unless ctx ended:
// suppressing on an unreliable read would silently drop notifications.
func (d *Dispatcher) groupOpen(ctx context.Context, id string) (open, cancelled bool) {
	open, err := d.st.HasOpenIncident(ctx, model.KindGroup, id)
	if err != nil {
		if ctx.Err() != nil {
			return false, true
		}
		d.log.Error("notify: read group incident", "group", id, "err", err)
		return false, false
	}
	return open, false
}

// canonical re-encodes the event with the patched incident id.
func (ev payloadEvent) canonical() string {
	data := templateData(ev, ev.Probe.Name)
	raw, err := encodePayload(data)
	if err != nil {
		return ""
	}
	return raw
}

// coalesceWindow is the configured window; the resolved configuration always
// sets it, but a hand-built config may not.
func (d *Dispatcher) coalesceWindow() time.Duration {
	if d.cfg == nil || d.cfg.Notifications == nil {
		return 0
	}
	return d.cfg.Notifications.CoalesceWindow
}

// rateLimit returns the resolved per-destination budget.
func (d *Dispatcher) rateLimit() (int, time.Duration) {
	if d.cfg == nil || d.cfg.Notifications == nil {
		return 0, 0
	}
	return d.cfg.Notifications.RateLimit, d.cfg.Notifications.RateLimitWindow
}

// maxAttempts is the destination's budget, falling back to the block default
// when a hand-built config omits it.
func (d *Dispatcher) maxAttempts(dest *config.Destination) int {
	if dest.MaxAttempts > 0 {
		return dest.MaxAttempts
	}
	if d.cfg != nil && d.cfg.Notifications != nil && d.cfg.Notifications.MaxAttempts > 0 {
		return d.cfg.Notifications.MaxAttempts
	}
	return config.DefaultNotificationAttempts
}

// retryDelay is the destination's delay, falling back to the block default.
func (d *Dispatcher) retryDelay(dest *config.Destination) time.Duration {
	if dest.RetryDelay > 0 {
		return dest.RetryDelay
	}
	if d.cfg != nil && d.cfg.Notifications != nil && d.cfg.Notifications.RetryDelay > 0 {
		return d.cfg.Notifications.RetryDelay
	}
	return config.DefaultNotificationRetryDelay
}

// sendTimeout is the send allowance: the destination's timeout, or
// config.DefaultNotificationTimeout when it omits one. The store turns it into
// the one absolute send deadline at the charge — the charge instant plus this
// duration — after which every post-charge step has already paid for itself. It
// is not applied again per provider call.
func (d *Dispatcher) sendTimeout(dest *config.Destination) time.Duration {
	if dest != nil && dest.Timeout > 0 {
		return dest.Timeout
	}
	return config.DefaultNotificationTimeout
}

// probeName is the probe identity for template data.
func (d *Dispatcher) probeName() string {
	if d.cfg != nil {
		return d.cfg.Risu.Name
	}
	return ""
}

// providerContext bounds one provider call. The delivery's absolute send
// deadline is the bound whenever the dispatcher charged the send: it was
// computed inside the charge, so every step since then has already consumed part
// of the allowance and cannot extend the call. Only a direct provider call that
// never charged (a zero deadline) falls back to the destination's own timeout,
// because such a call has no shared instant to honour.
func providerContext(ctx context.Context, deadline time.Time, fallback time.Duration) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return context.WithTimeout(ctx, fallback)
	}
	return context.WithDeadline(ctx, deadline)
}

// sendDelivery dispatches on the destination type.
func (d *Dispatcher) sendDelivery(ctx context.Context, req delivery) error {
	if req.destination == nil {
		return errors.New("notify: nil destination")
	}
	switch req.destination.Type {
	case config.DestinationTypeWebhook:
		return d.deliverWebhook(ctx, req)
	case config.DestinationTypeScript:
		return d.deliverScript(ctx, req)
	default:
		return fmt.Errorf("notify: destination %s has unsupported type %q", req.destination.ID, req.destination.Type)
	}
}

// userinfoPattern matches the userinfo component of any URL, which may carry a
// credential. Delivery errors are scrubbed before they are persisted or logged.
var userinfoPattern = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://)[^/@\s]+@`)

// safeError renders a delivery error for last_error and the log: bounded, and
// never including the destination token or any URL userinfo (§9.2, §9.3).
func (d *Dispatcher) safeError(err error, dest *config.Destination) string {
	msg := err.Error()
	if dest != nil && dest.Token != "" {
		msg = strings.ReplaceAll(msg, dest.Token, "[redacted]")
	}
	msg = userinfoPattern.ReplaceAllString(msg, "${1}[redacted]@")
	return bound(msg, maxLastError)
}
