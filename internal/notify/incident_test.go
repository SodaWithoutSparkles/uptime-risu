package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

var t0 = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestManager(cfg *config.Config, st Store, clk clock.Clock) *Manager {
	return NewManager(cfg, st, clk, discardLogger())
}

func monitorDown(id string, at time.Time) model.Transition {
	return model.Transition{
		ResourceKind: model.KindMonitor,
		ResourceID:   id,
		FromState:    model.StateUp,
		ToState:      model.StateDown,
		At:           at,
		Cause:        model.CauseCheck,
	}
}

func monitorUp(id string, at time.Time) model.Transition {
	return model.Transition{
		ResourceKind: model.KindMonitor,
		ResourceID:   id,
		FromState:    model.StateDown,
		ToState:      model.StateUp,
		At:           at,
		Cause:        model.CauseCheck,
	}
}

// TestManagerDownOpensIncidentAndJobPerDestination covers §9.1/§9.2 routing: one
// incident, and one job for each destination whose filters match.
func TestManagerDownOpensIncidentAndJobPerDestination(t *testing.T) {
	cfg := newTestConfig()
	cfg.MonitorByID["web"] = &config.Monitor{ID: "web", Name: "Web"}
	all := webhookDest("all")
	otherResource := webhookDest("db-only")
	otherResource.Resources = []string{"db"}
	resolvedOnly := webhookDest("resolved-only")
	resolvedOnly.Events = []string{"resolved"}
	matching := webhookDest("web-opened")
	matching.Resources = []string{"web"}
	matching.Events = []string{"opened"}
	cfg.Notifications.Destinations = []*config.Destination{all, otherResource, resolvedOnly, matching}

	st := &fakeStore{}
	m := newTestManager(cfg, st, clock.NewFake(t0))

	m.RecordTransition(context.Background(), monitorDown("web", t0), model.ResultConfigError, "no such file")

	if got := st.openIncidentCount(); got != 1 {
		t.Fatalf("open incidents = %d, want 1", got)
	}
	in := st.incidentList()[0]
	if in.ResourceKind != model.KindMonitor || in.ResourceID != "web" {
		t.Errorf("incident resource = %s/%s, want monitor/web", in.ResourceKind, in.ResourceID)
	}
	if in.ResultClass != model.ResultConfigError {
		t.Errorf("incident result_class = %q, want config_error", in.ResultClass)
	}
	if in.Class != "config_error" {
		t.Errorf("incident class = %q, want config_error", in.Class)
	}
	if in.Cause != model.CauseCheck {
		t.Errorf("incident cause = %q, want check", in.Cause)
	}

	jobs := st.jobList()
	if len(jobs) != 2 {
		t.Fatalf("jobs = %d, want 2 (%v)", len(jobs), destIDs(jobs))
	}
	for _, j := range jobs {
		if j.Destination != "all" && j.Destination != "web-opened" {
			t.Errorf("unexpected destination %q", j.Destination)
		}
		if j.Event != "opened" || j.State != store.JobQueued {
			t.Errorf("job = %+v, want opened/queued", j)
		}
		if j.ResultClass != model.ResultConfigError {
			t.Errorf("job result_class = %q, want config_error", j.ResultClass)
		}
		if !j.CreatedAt.Equal(t0) {
			t.Errorf("job created_at = %s, want %s", j.CreatedAt, t0)
		}
	}

	var ev payloadEvent
	if err := json.Unmarshal([]byte(jobs[0].Payload), &ev); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if ev.Event != "opened" || ev.Resource.ID != "web" || ev.Resource.Kind != "monitor" || ev.Resource.Name != "Web" {
		t.Errorf("payload = %+v", ev)
	}
	if ev.PreviousState != "UP" || ev.NewState != "DOWN" {
		t.Errorf("payload states = %s -> %s", ev.PreviousState, ev.NewState)
	}
	if ev.Class != "config_error" || ev.ResultClass != "config_error" {
		t.Errorf("payload class = %q/%q", ev.Class, ev.ResultClass)
	}
	if ev.Diagnostic != "no such file" {
		t.Errorf("payload diagnostic = %q", ev.Diagnostic)
	}
	if ev.Probe.ID != "edge-1" || ev.Probe.Name != "edge-1" {
		t.Errorf("payload probe = %+v", ev.Probe)
	}
	if ev.At != t0.Format(time.RFC3339) {
		t.Errorf("payload at = %q, want %q", ev.At, t0.Format(time.RFC3339))
	}
}

// TestPayloadCarriesTransitionCause covers §9.2/§9.3: the canonical payload and
// the template data name what produced the transition, so a receiver can tell a
// missed heartbeat deadline (deadline) from a reported failure (check) on the
// same DOWN.
func TestPayloadCarriesTransitionCause(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause model.Cause
		want  string
	}{
		{name: "check", cause: model.CauseCheck, want: "check"},
		{name: "deadline", cause: model.CauseDeadline, want: "deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newTestConfig()
			cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
			st := &fakeStore{}
			tr := monitorDown("beat", t0)
			tr.Cause = tc.cause

			newTestManager(cfg, st, clock.NewFake(t0)).
				RecordTransition(context.Background(), tr, model.ResultTimeout, "")

			jobs := st.jobList()
			if len(jobs) != 1 {
				t.Fatalf("jobs = %d, want 1", len(jobs))
			}
			var ev payloadEvent
			if err := json.Unmarshal([]byte(jobs[0].Payload), &ev); err != nil {
				t.Fatalf("payload: %v", err)
			}
			if ev.Cause != tc.want {
				t.Errorf("payload cause = %q, want %q", ev.Cause, tc.want)
			}
			if got := templateData(ev, "edge-1").Cause; string(got) != tc.want {
				t.Errorf("template .Cause = %q, want %q", got, tc.want)
			}
		})
	}
}

func destIDs(jobs []store.NotificationJob) []string {
	out := make([]string, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.Destination)
	}
	return out
}

// TestManagerDedupsRepeatedDown covers §9.1 deduplication: one incident and one
// job set per failure period.
func TestManagerDedupsRepeatedDown(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	m := newTestManager(cfg, st, clock.NewFake(t0))

	m.RecordTransition(context.Background(), monitorDown("web", t0), model.ResultUnreachable, "connection refused")
	jobsAfterFirst := len(st.jobList())
	m.RecordTransition(context.Background(), monitorDown("web", t0.Add(time.Second)), model.ResultUnreachable, "connection refused")

	if got := st.openIncidentCount(); got != 1 {
		t.Errorf("open incidents = %d, want 1", got)
	}
	if got := len(st.jobList()); got != jobsAfterFirst {
		t.Errorf("jobs = %d, want %d (dedup must not add a second notification)", got, jobsAfterFirst)
	}
}

// TestManagerResolvesOnUp covers recovery: the open incident closes and the
// resolved-event destinations each get one job.
func TestManagerResolvesOnUp(t *testing.T) {
	cfg := newTestConfig()
	all := webhookDest("all")
	resolvedOnly := webhookDest("resolved-only")
	resolvedOnly.Events = []string{"resolved"}
	openedOnly := webhookDest("opened-only")
	openedOnly.Events = []string{"opened"}
	cfg.Notifications.Destinations = []*config.Destination{all, resolvedOnly, openedOnly}
	st := &fakeStore{}
	m := newTestManager(cfg, st, clock.NewFake(t0))

	m.RecordTransition(context.Background(), monitorDown("web", t0), model.ResultUnreachable, "connection refused")
	upAt := t0.Add(5 * time.Minute)
	m.RecordTransition(context.Background(), monitorUp("web", upAt), model.ResultOK, "")

	if got := st.openIncidentCount(); got != 0 {
		t.Errorf("open incidents = %d, want 0", got)
	}
	in := st.incidentList()[0]
	if !in.ResolvedAt.Equal(upAt) {
		t.Errorf("resolved_at = %s, want %s", in.ResolvedAt, upAt)
	}
	var resolved int
	for _, j := range st.jobList() {
		if j.Event != "resolved" {
			continue
		}
		resolved++
		if j.Destination == "opened-only" {
			t.Errorf("opened-only destination received a resolved job")
		}
	}
	if resolved != 2 {
		t.Errorf("resolved jobs = %d, want 2", resolved)
	}
}

// TestManagerResolveWithoutIncidentIsNoOp covers the normal case of a resource
// that recovers without ever having opened an incident.
func TestManagerResolveWithoutIncidentIsNoOp(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	m := newTestManager(cfg, st, clock.NewFake(t0))

	m.RecordTransition(context.Background(), monitorUp("web", t0), model.ResultOK, "")

	if got := len(st.incidentList()) + len(st.jobList()); got != 0 {
		t.Errorf("wrote %d rows for a recovery without an incident, want 0", got)
	}
}

// TestManagerUnknownRules covers §5.4.4: staleness UNKNOWN opens an incident
// like any other non-available transition, unless the rule disables it.
func TestManagerUnknownRules(t *testing.T) {
	unknown := model.Transition{
		ResourceKind: model.KindMonitor,
		ResourceID:   "web",
		FromState:    model.StateUp,
		ToState:      model.StateUnknown,
		At:           t0,
		Cause:        model.CauseStaleness,
	}

	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	newTestManager(cfg, st, clock.NewFake(t0)).
		RecordTransition(context.Background(), unknown, model.ResultTimeout, "check exceeded timeout")
	if got := st.openIncidentCount(); got != 1 {
		t.Errorf("unknown with rule enabled: open incidents = %d, want 1", got)
	}

	disabled := newTestConfig()
	disabled.Notifications.Incidents.Unknown = false
	disabled.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	stDisabled := &fakeStore{}
	newTestManager(disabled, stDisabled, clock.NewFake(t0)).
		RecordTransition(context.Background(), unknown, model.ResultTimeout, "check exceeded timeout")
	if got := stDisabled.openIncidentCount(); got != 0 {
		t.Errorf("unknown with rule disabled: open incidents = %d, want 0", got)
	}
}

// TestManagerDegradedRules covers §9.1's group DEGRADED opt-in and the resolve
// side of the same switch.
func TestManagerDegradedRules(t *testing.T) {
	groupDown := model.Transition{
		ResourceKind: model.KindGroup, ResourceID: "edge",
		FromState: model.StateUp, ToState: model.StateDown, At: t0, Cause: model.CauseCheck,
	}
	groupDegraded := model.Transition{
		ResourceKind: model.KindGroup, ResourceID: "edge",
		FromState: model.StateUp, ToState: model.StateDegraded, At: t0, Cause: model.CauseCheck,
	}

	// Degraded disabled: DEGRADED resolves an incident opened by DOWN.
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	m := newTestManager(cfg, st, clock.NewFake(t0))
	m.RecordTransition(context.Background(), groupDown, model.ResultUnreachable, "")
	m.RecordTransition(context.Background(), groupDegraded, model.ResultUnreachable, "")
	if got := st.openIncidentCount(); got != 0 {
		t.Errorf("degraded disabled: open incidents = %d, want 0 (DEGRADED resolves)", got)
	}

	// Degraded enabled: DEGRADED opens, and a repeated DEGRADED dedups.
	enabled := newTestConfig()
	enabled.Notifications.Incidents.Degraded = true
	enabled.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	stEnabled := &fakeStore{}
	mEnabled := newTestManager(enabled, stEnabled, clock.NewFake(t0))
	mEnabled.RecordTransition(context.Background(), groupDegraded, model.ResultUnreachable, "")
	mEnabled.RecordTransition(context.Background(), groupDegraded, model.ResultUnreachable, "")
	if got := stEnabled.openIncidentCount(); got != 1 {
		t.Errorf("degraded enabled: open incidents = %d, want 1", got)
	}
}

// TestManagerGroupDownRule covers the Groups switch.
func TestManagerGroupDownRule(t *testing.T) {
	groupDown := model.Transition{
		ResourceKind: model.KindGroup, ResourceID: "edge",
		FromState: model.StateUp, ToState: model.StateDown, At: t0,
	}
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	newTestManager(cfg, st, clock.NewFake(t0)).
		RecordTransition(context.Background(), groupDown, model.ResultUnreachable, "")
	if got := st.openIncidentCount(); got != 1 {
		t.Errorf("groups enabled: open incidents = %d, want 1", got)
	}

	disabled := newTestConfig()
	disabled.Notifications.Incidents.Groups = false
	disabled.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	stDisabled := &fakeStore{}
	newTestManager(disabled, stDisabled, clock.NewFake(t0)).
		RecordTransition(context.Background(), groupDown, model.ResultUnreachable, "")
	if got := stDisabled.openIncidentCount(); got != 0 {
		t.Errorf("groups disabled: open incidents = %d, want 0", got)
	}
}

// TestManagerMonitorRules covers the Monitors switch.
func TestManagerMonitorRules(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Incidents.Monitors = false
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	newTestManager(cfg, st, clock.NewFake(t0)).
		RecordTransition(context.Background(), monitorDown("web", t0), model.ResultUnreachable, "")
	if got := st.openIncidentCount(); got != 0 {
		t.Errorf("monitors disabled: open incidents = %d, want 0", got)
	}
}

// TestManagerSilenceDoesNotBlockCreation is the §9.1 silence invariant: an
// active silence never prevents the incident or its jobs from being written;
// only the dispatcher suppresses delivery.
func TestManagerSilenceDoesNotBlockCreation(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{}
	st.addSilence(model.KindMonitor, "web", t0.Add(time.Hour))
	m := newTestManager(cfg, st, clock.NewFake(t0))

	m.RecordTransition(context.Background(), monitorDown("web", t0), model.ResultUnreachable, "connection refused")

	if got := st.openIncidentCount(); got != 1 {
		t.Errorf("open incidents = %d, want 1 despite silence", got)
	}
	if got := len(st.jobList()); got != 1 {
		t.Errorf("jobs = %d, want 1 despite silence", got)
	}
}

// TestManagerEmptyConfigIsSafe covers a hand-built or partially resolved
// configuration: recording must not panic and must write nothing.
func TestManagerEmptyConfigIsSafe(t *testing.T) {
	m := newTestManager(&config.Config{}, &fakeStore{}, clock.NewFake(t0))
	m.RecordTransition(context.Background(), monitorDown("web", t0), model.ResultUnreachable, "x")

	mNil := NewManager(nil, &fakeStore{}, clock.NewFake(t0), nil)
	mNil.RecordTransition(context.Background(), monitorDown("web", t0), model.ResultUnreachable, "x")
}

// TestRecordTransitionReturnsStoreErrors covers finding 1's sink contract: a
// store read failure is returned so the engine keeps the durable pending row and
// retries, instead of the incident and its jobs disappearing silently.
func TestRecordTransitionReturnsStoreErrors(t *testing.T) {
	boom := errors.New("store down")
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("all")}
	st := &fakeStore{openIncidentForErr: boom}
	m := newTestManager(cfg, st, clock.NewFake(t0))

	err := m.RecordTransition(context.Background(), monitorDown("web", t0), model.ResultUnreachable, "connection refused")
	if !errors.Is(err, boom) {
		t.Fatalf("RecordTransition error = %v, want %v", err, boom)
	}
}

// A queued job's CreatedAt is the enqueue time, not the observation time: the
// coalescing window delays dispatch from when the job became visible to the
// dispatcher. Using the transition's at would let a check that itself ran longer
// than the window be delivered immediately (§9.3, D28).
func TestOpenedJobCreatedAtIsEnqueueTime(t *testing.T) {
	cfg := newTestConfig()
	cfg.Notifications.Destinations = []*config.Destination{webhookDest("hooks")}

	st := &fakeStore{}
	enqueuedAt := t0.Add(time.Hour)
	m := newTestManager(cfg, st, clock.NewFake(enqueuedAt))

	// The observation happened an hour ago; the notification is enqueued now.
	m.RecordTransition(context.Background(), monitorDown("api", t0), model.ResultUnreachable, "connection refused")

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(st.jobs))
	}
	if !st.jobs[0].CreatedAt.Equal(enqueuedAt) {
		t.Errorf("job CreatedAt = %s, want the enqueue time %s (not the transition time %s)",
			st.jobs[0].CreatedAt, enqueuedAt, t0)
	}
}
