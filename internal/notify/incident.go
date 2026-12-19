package notify

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// Manager turns committed transitions into incidents and notification jobs
// (§9.1, §9.4). It is the engine's TransitionSink: RecordTransition is called
// after the transition has committed (§9.3). A store failure is returned so the
// engine can retry the delivery from its durable pending row; the error is also
// logged, because the engine may not be the only caller.
//
// Manager is safe for sequential engine calls. The engine's publish path holds
// its own mutex while calling the sink, so calls are already serialized; the
// mutex here protects the dedup read-then-write from a future caller that is
// not, and keeps the invariant "one open incident per resource" honest.
type Manager struct {
	mu  sync.Mutex
	cfg *config.Config
	st  Store
	clk clock.Clock
	log *slog.Logger
}

// NewManager returns a Manager over cfg, st and clk (D23). A nil logger falls
// back to slog.Default.
func NewManager(cfg *config.Config, st Store, clk clock.Clock, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{cfg: cfg, st: st, clk: clk, log: log}
}

// RecordTransition applies the §9.4 incident rules to one committed transition.
// class is the result_class of the observation that produced it ("" for a group
// transition) and diagnostic its bounded explanatory text.
//
// It returns a store error so the engine keeps the transition's durable pending
// row and retries the delivery. The branches that intentionally do nothing —
// no incident to resolve, an incident already open, no notifications block —
// return nil. A resolve that finds no open incident is logged and also returns
// nil: another transition already ended it, which is the terminal state the call
// wanted. Repeated delivery of one transition is safe as long as the transitions
// of a resource arrive in id order, which the engine guarantees.
func (m *Manager) RecordTransition(ctx context.Context, t model.Transition, class model.ResultClass, diagnostic string) error {
	if m == nil {
		return nil
	}
	if t.ResourceKind == "" || t.ResourceID == "" {
		return nil
	}
	rules, ok := m.incidentRules()
	if !ok {
		// No notifications block: nothing to record, but never panic.
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	at := t.At
	if at.IsZero() {
		at = m.clk.Now()
	}

	open, hasOpen, err := m.st.OpenIncidentFor(ctx, t.ResourceKind, t.ResourceID)
	if err != nil {
		m.log.Error("notify: read open incident",
			"kind", t.ResourceKind, "id", t.ResourceID, "err", err)
		return err
	}

	switch {
	case resolvesTransition(t, rules):
		if !hasOpen {
			// Nothing to resolve: a transition into an available state without
			// an incident is the normal case, not an error.
			return nil
		}
		jobs := m.buildJobs("resolved", t, class, boundDiagnostic(diagnostic), open.ID, at)
		resolved, err := m.st.ResolveIncident(ctx, t.ResourceKind, t.ResourceID, at, jobs)
		if err != nil {
			m.log.Error("notify: resolve incident",
				"kind", t.ResourceKind, "id", t.ResourceID, "incident", open.ID, "err", err)
			// Another transition already ended the incident: the resolve is not
			// needed, so this delivery is complete, not retryable.
			if errors.Is(err, store.ErrIncidentNotFound) {
				return nil
			}
			return err
		}
		m.log.Info("notify: incident resolved",
			"kind", t.ResourceKind, "id", t.ResourceID,
			"incident", resolved.ID, "jobs", len(jobs))

	case opensTransition(t, rules):
		if hasOpen {
			// Dedup (§9.1): one incident per failure period. The first
			// transition opened it; later transitions into the same failure
			// period add nothing.
			return nil
		}
		// The incident id is assigned by OpenIncident, so the opened payload
		// carries 0 here; the dispatcher patches it from the job row, which
		// stores the real id.
		jobs := m.buildJobs("opened", t, class, boundDiagnostic(diagnostic), 0, at)
		id, err := m.st.OpenIncident(ctx, store.Incident{
			ResourceKind: t.ResourceKind,
			ResourceID:   t.ResourceID,
			OpenedAt:     at,
			ResultClass:  class,
			Cause:        t.Cause,
		}, jobs)
		if err != nil {
			m.log.Error("notify: open incident",
				"kind", t.ResourceKind, "id", t.ResourceID, "err", err)
			return err
		}
		m.log.Info("notify: incident opened",
			"kind", t.ResourceKind, "id", t.ResourceID,
			"incident", id, "class", classOf(class), "cause", t.Cause, "jobs", len(jobs))
	}
	return nil
}

// incidentRules returns the resolved incident rules.
func (m *Manager) incidentRules() (config.IncidentRules, bool) {
	if m.cfg == nil || m.cfg.Notifications == nil {
		return config.IncidentRules{}, false
	}
	return m.cfg.Notifications.Incidents, true
}

// opensTransition reports whether t opens an incident (§9.1, §9.4): monitor
// DOWN and UNKNOWN, group DOWN, DEGRADED and UNKNOWN, each gated by its rule.
func opensTransition(t model.Transition, rules config.IncidentRules) bool {
	switch t.ResourceKind {
	case model.KindMonitor:
		switch t.ToState {
		case model.StateDown:
			return rules.Monitors
		case model.StateUnknown:
			return rules.Unknown
		}
	case model.KindGroup:
		switch t.ToState {
		case model.StateDown:
			return rules.Groups
		case model.StateDegraded:
			return rules.Degraded
		case model.StateUnknown:
			return rules.Unknown
		}
	}
	return false
}

// resolvesTransition reports whether t ends the open incident (§9.1): a
// transition to UP always resolves, and DEGRADED resolves only when degraded
// incidents are disabled (otherwise DEGRADED is itself an opening state).
func resolvesTransition(t model.Transition, rules config.IncidentRules) bool {
	if t.ToState == model.StateUp {
		return true
	}
	return t.ToState == model.StateDegraded && !rules.Degraded
}

// buildJobs builds one queued job per matching destination (§9.2). The
// canonical payload is encoded once for the event: every job of one incident
// carries the same body, and only the destination id differentiates them.
//
// Silence is deliberately not consulted here: it suppresses delivery only, so
// an incident and its jobs exist regardless (§9.1).
func (m *Manager) buildJobs(event string, t model.Transition, class model.ResultClass, diagnostic string, incidentID int64, at time.Time) []store.NotificationJob {
	if m.cfg == nil || m.cfg.Notifications == nil {
		return nil
	}
	data := TemplateData{
		Event:         event,
		ResourceID:    t.ResourceID,
		ResourceKind:  t.ResourceKind,
		ResourceName:  m.resourceName(t.ResourceKind, t.ResourceID),
		PreviousState: t.FromState,
		NewState:      t.ToState,
		At:            at,
		IncidentID:    incidentID,
		ResultClass:   class,
		Class:         classOf(class),
		Diagnostic:    diagnostic,
		Cause:         t.Cause,
		Probe:         probeName(m.cfg.Risu.Name),
	}
	payload, err := encodePayload(data)
	if err != nil {
		m.log.Error("notify: encode payload", "kind", t.ResourceKind, "id", t.ResourceID, "err", err)
		return nil
	}

	var jobs []store.NotificationJob
	for _, d := range m.cfg.Notifications.Destinations {
		if d == nil || !destinationMatches(d, t.ResourceID, event) {
			continue
		}
		jobs = append(jobs, store.NotificationJob{
			Destination: d.ID,
			Event:       event,
			State:       store.JobQueued,
			Payload:     payload,
			// CreatedAt is the ENQUEUE time, not the observation time: the
			// coalescing window delays dispatch from when the job became
			// visible to the dispatcher. Using t.At would let a check that
			// itself ran longer than the window be delivered immediately
			// (§9.3, D28).
			CreatedAt:   m.clk.Now().UTC(),
			ResultClass: class,
		})
	}
	return jobs
}

// destinationMatches applies a destination's resource and event filters (§9.2):
// an empty list means "all".
func destinationMatches(d *config.Destination, resourceID, event string) bool {
	if len(d.Resources) > 0 && !containsString(d.Resources, resourceID) {
		return false
	}
	if len(d.Events) > 0 && !containsString(d.Events, event) {
		return false
	}
	return true
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// resourceName is the display name for a resource: a monitor's configured name,
// a group's id (groups have no separate display name).
func (m *Manager) resourceName(kind model.ResourceKind, id string) string {
	if m.cfg != nil {
		if kind == model.KindMonitor {
			if mon := m.cfg.MonitorByID[id]; mon != nil && mon.Name != "" {
				return mon.Name
			}
		}
	}
	return id
}
