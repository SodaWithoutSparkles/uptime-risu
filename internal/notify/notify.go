package notify

import (
	"context"
	"encoding/json"
	"time"
	"unicode/utf8"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// Store is the slice of the store API the notify package needs. *store.DB
// satisfies it. Keeping it narrow lets the lifecycle and dispatcher tests run
// against an in-memory fake without a database.
type Store interface {
	OpenIncident(ctx context.Context, in store.Incident, jobs []store.NotificationJob) (int64, error)
	OpenIncidentFor(ctx context.Context, kind model.ResourceKind, id string) (*store.Incident, bool, error)
	HasOpenIncident(ctx context.Context, kind model.ResourceKind, id string) (bool, error)
	IncidentByID(ctx context.Context, id int64) (*store.Incident, error)
	ResolveIncident(ctx context.Context, kind model.ResourceKind, id string, at time.Time, jobs []store.NotificationJob) (*store.Incident, error)
	PendingJobs(ctx context.Context, now time.Time, limit int) ([]store.NotificationJob, error)
	FinishJob(ctx context.Context, id int64, o store.JobOutcome) error
	// ReserveAttempt durably charges one delivery attempt before egress and
	// checks the destination's rate-limit budget in the same writer transaction.
	// It returns charged=false (and writes nothing) when the budget is spent.
	// The charge's timestamp and the send deadline are read inside the
	// transaction: the deadline is that instant + timeout, so a wait for the
	// writer is not charged against the send allowance. The returned deadline
	// bounds the provider call and bases the fallback next_attempt_at
	// (deadline + cleanup allowance + retryDelay), so a lost outcome write
	// cannot make the retry due before the provider and its cleanup are done.
	ReserveAttempt(ctx context.Context, jobID int64, window time.Duration, limit int, timeout, retryDelay time.Duration) (charged bool, sendDeadline time.Time, err error)
	LastDelivery(ctx context.Context, key store.DeliveryKey) (time.Time, bool, error)
	ActiveSilence(ctx context.Context, kind model.ResourceKind, id string, at time.Time) (*store.Silence, bool, error)
}

// The real store is the production implementation of the seam.
var _ Store = (*store.DB)(nil)

// Bounds shared by the lifecycle and the providers.
const (
	// maxDiagnostic bounds the diagnostic carried by a job, a template and the
	// canonical payload (§9.2 "bounded diagnostics", §8.4).
	maxDiagnostic = 500
	// maxLastError bounds notification_jobs.last_error (§9.3).
	maxLastError = 500
	// maxProviderOutput bounds what a webhook response or script output can
	// contribute to an error; the rest is discarded.
	maxProviderOutput = 4 << 10
)

// TemplateData is the complete set of variables a notification template may
// read (§9.2). The field set is deliberate: templates must not be able to reach
// secrets or arbitrary process state, so this struct is the only value passed
// to text/template.
type TemplateData struct {
	Event         string
	ResourceID    string
	ResourceKind  model.ResourceKind
	ResourceName  string
	PreviousState model.State
	NewState      model.State
	At            time.Time
	IncidentID    int64
	ResultClass   model.ResultClass
	Class         string
	Diagnostic    string
	// Cause is what produced the transition (§6.6): check, staleness,
	// deadline or reload. It is what distinguishes a missed heartbeat
	// (deadline) from a reported failure (check) on a push monitor.
	Cause model.Cause
	Probe string
}

// payloadEvent is the canonical JSON notification body (§9.3). It is built once
// per event and stored on every job that carries it; the dispatcher patches
// IncidentID from the durable job row for opened events, whose incident id is
// assigned by the same store transaction that writes the jobs.
type payloadEvent struct {
	Event         string          `json:"event"`
	IncidentID    int64           `json:"incident_id"`
	Resource      payloadResource `json:"resource"`
	PreviousState string          `json:"previous_state"`
	NewState      string          `json:"new_state"`
	At            string          `json:"at"`
	ResultClass   string          `json:"result_class"`
	Class         string          `json:"class"`
	Diagnostic    string          `json:"diagnostic"`
	Cause         string          `json:"cause"`
	Probe         payloadProbe    `json:"probe"`
}

type payloadResource struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type payloadProbe struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// classOf derives an incident class from a result class (§9.1). Every value
// other than config_error — empty included — is target_unreachable: a missing
// diagnostic is not evidence of a configuration fault.
func classOf(rc model.ResultClass) string {
	if rc == model.ResultConfigError {
		return "config_error"
	}
	return "target_unreachable"
}

// probeName is the probe identity exposed to templates and the payload. The
// configured name is both id and display name (D17, §4.4); an unnamed probe
// reports "local", matching the snapshot API.
func probeName(cfgProbeName string) string {
	if cfgProbeName == "" {
		return "local"
	}
	return cfgProbeName
}

// encodePayload renders the canonical JSON for one event. The value is bounded
// because Diagnostic is already bounded; encoding a plain struct cannot fail in
// practice, but the error is returned so callers can record rather than panic.
func encodePayload(data TemplateData) (string, error) {
	b, err := json.Marshal(payloadEvent{
		Event:      data.Event,
		IncidentID: data.IncidentID,
		Resource: payloadResource{
			ID:   data.ResourceID,
			Kind: string(data.ResourceKind),
			Name: data.ResourceName,
		},
		PreviousState: string(data.PreviousState),
		NewState:      string(data.NewState),
		At:            data.At.UTC().Format(time.RFC3339),
		ResultClass:   string(data.ResultClass),
		Class:         data.Class,
		Diagnostic:    boundDiagnostic(data.Diagnostic),
		Cause:         string(data.Cause),
		Probe: payloadProbe{
			ID:   data.Probe,
			Name: data.Probe,
		},
	})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// decodePayload parses a persisted job payload.
func decodePayload(raw string) (payloadEvent, error) {
	var ev payloadEvent
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		return payloadEvent{}, err
	}
	return ev, nil
}

// templateData converts a persisted event to the documented template variables.
func templateData(ev payloadEvent, probe string) TemplateData {
	return TemplateData{
		Event:         ev.Event,
		ResourceID:    ev.Resource.ID,
		ResourceKind:  model.ResourceKind(ev.Resource.Kind),
		ResourceName:  ev.Resource.Name,
		PreviousState: model.State(ev.PreviousState),
		NewState:      model.State(ev.NewState),
		At:            parseAt(ev.At),
		IncidentID:    ev.IncidentID,
		ResultClass:   model.ResultClass(ev.ResultClass),
		Class:         ev.Class,
		Diagnostic:    ev.Diagnostic,
		Cause:         model.Cause(ev.Cause),
		Probe:         probe,
	}
}

// parseAt is the inverse of the payload's RFC 3339 encoding; a malformed value
// becomes the zero time rather than an error, because a delivery must not be
// lost to a cosmetic timestamp problem.
func parseAt(raw string) time.Time {
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}
	}
	return t
}

// bound truncates s to at most max bytes without splitting a UTF-8 rune. A
// trailing partial rune is dropped so persisted strings stay valid.
func bound(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 0 {
		return ""
	}
	s = s[:max]
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		if r != utf8.RuneError || size > 1 {
			break
		}
		s = s[:len(s)-1]
	}
	return s
}

// boundDiagnostic is bound with the §9.2 diagnostic limit.
func boundDiagnostic(s string) string { return bound(s, maxDiagnostic) }
