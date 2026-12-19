package notify

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// fakeStore is an in-memory Store. It mirrors the observable semantics of the
// SQLite implementation: one open incident per (kind,id), jobs written in the
// same call as their incident, and terminal states excluded from PendingJobs.
type fakeStore struct {
	mu             sync.Mutex
	nextIncidentID int64
	nextJobID      int64
	incidents      []store.Incident
	jobs           []store.NotificationJob
	silences       []store.Silence
	// attempts records one event per real delivery attempt, mirroring the
	// notification_attempts table: a job retried several times appears once per
	// attempt, which is what the rate limit counts.
	attempts []fakeAttempt
	// clk is the clock the reservation reads inside its "transaction", so the
	// fake timestamps a charge exactly as the store does. newTestDispatcher wires
	// it; a nil clock falls back to the real one.
	clk clock.Clock
	// incidentByIDErr, when set, makes IncidentByID fail. It is the seam for
	// the "a read failure leaves the job queued" rule.
	incidentByIDErr error
	// openIncidentForErr, when set, makes OpenIncidentFor fail. It is the seam
	// for the recovery-suppression guard's "a read failure leaves the job
	// queued" rule.
	openIncidentForErr error
}

var _ Store = (*fakeStore)(nil)

func classForTest(rc model.ResultClass) string {
	if rc == model.ResultConfigError {
		return "config_error"
	}
	return "target_unreachable"
}

func (f *fakeStore) OpenIncident(_ context.Context, in store.Incident, jobs []store.NotificationJob) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.incidents {
		if x.ResolvedAt.IsZero() && x.ResourceKind == in.ResourceKind && x.ResourceID == in.ResourceID {
			return 0, fmt.Errorf("fake: open incident: %w", store.ErrIncidentOpen)
		}
	}
	f.nextIncidentID++
	in.ID = f.nextIncidentID
	in.Class = classForTest(in.ResultClass)
	f.incidents = append(f.incidents, in)
	f.appendJobs(in.ID, jobs)
	return in.ID, nil
}

func (f *fakeStore) ResolveIncident(_ context.Context, kind model.ResourceKind, id string, at time.Time, jobs []store.NotificationJob) (*store.Incident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.incidents {
		in := &f.incidents[i]
		if in.ResolvedAt.IsZero() && in.ResourceKind == kind && in.ResourceID == id {
			in.ResolvedAt = at
			f.appendJobs(in.ID, jobs)
			out := *in
			return &out, nil
		}
	}
	return nil, fmt.Errorf("fake: resolve %s %s: %w", kind, id, store.ErrIncidentNotFound)
}

// IncidentByID returns one incident, or ErrIncidentNotFound.
func (f *fakeStore) IncidentByID(_ context.Context, id int64) (*store.Incident, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.incidentByIDErr != nil {
		return nil, f.incidentByIDErr
	}
	for i := range f.incidents {
		if f.incidents[i].ID == id {
			in := f.incidents[i]
			return &in, nil
		}
	}
	return nil, fmt.Errorf("fake: incident %d: %w", id, store.ErrIncidentNotFound)
}

func (f *fakeStore) OpenIncidentFor(_ context.Context, kind model.ResourceKind, id string) (*store.Incident, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.openIncidentForErr != nil {
		return nil, false, f.openIncidentForErr
	}
	for i := len(f.incidents) - 1; i >= 0; i-- {
		in := f.incidents[i]
		if in.ResolvedAt.IsZero() && in.ResourceKind == kind && in.ResourceID == id {
			return &in, true, nil
		}
	}
	return nil, false, nil
}

func (f *fakeStore) HasOpenIncident(ctx context.Context, kind model.ResourceKind, id string) (bool, error) {
	_, open, err := f.OpenIncidentFor(ctx, kind, id)
	return open, err
}

func (f *fakeStore) PendingJobs(_ context.Context, now time.Time, limit int) ([]store.NotificationJob, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit <= 0 {
		return nil, nil
	}
	out := make([]store.NotificationJob, 0, len(f.jobs))
	for _, j := range f.jobs {
		if j.State != store.JobQueued {
			continue
		}
		if !j.NextAttemptAt.IsZero() && j.NextAttemptAt.After(now) {
			continue
		}
		out = append(out, j)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeStore) FinishJob(_ context.Context, id int64, o store.JobOutcome) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.jobs {
		if f.jobs[i].ID != id {
			continue
		}
		f.jobs[i].State = o.State
		f.jobs[i].Attempts = o.Attempts
		f.jobs[i].NextAttemptAt = o.NextAttemptAt
		f.jobs[i].LastError = o.LastError
		f.jobs[i].DeliveredAt = o.DeliveredAt
		return nil
	}
	return fmt.Errorf("fake: job %d not found", id)
}

// fakeAttempt is one row of the fake's notification_attempts equivalent.
type fakeAttempt struct {
	destination string
	class       model.ResultClass
	at          time.Time
}

// ReserveAttempt charges one attempt against the job's routing, mirroring the
// store: the budget check, the immutable event, the job's attempts counter and
// the fallback next_attempt_at all happen in one "transaction". The event
// timestamp and the send deadline (charge instant + timeout) both come from the
// clock read at the charge point, never from the caller. The fallback mirrors the
// real store: deadline + the script cleanup allowance + retryDelay.
func (f *fakeStore) ReserveAttempt(_ context.Context, jobID int64, window time.Duration, limit int, timeout, retryDelay time.Duration) (bool, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var job *store.NotificationJob
	for i := range f.jobs {
		if f.jobs[i].ID == jobID {
			job = &f.jobs[i]
			break
		}
	}
	if job == nil {
		return false, time.Time{}, fmt.Errorf("fake: job %d not found", jobID)
	}

	clk := f.clk
	if clk == nil {
		clk = clock.Real()
	}
	at := clk.Now()

	if limit > 0 && window > 0 {
		since := at.Add(-window)
		n := 0
		for _, a := range f.attempts {
			if a.destination == job.Destination && a.class == job.ResultClass &&
				!a.at.Before(since) && !a.at.After(at) {
				n++
			}
		}
		if n >= limit {
			return false, time.Time{}, nil
		}
	}

	sendDeadline := at.Add(timeout)
	f.attempts = append(f.attempts, fakeAttempt{
		destination: job.Destination,
		class:       job.ResultClass,
		at:          at,
	})
	job.Attempts++
	next, err := store.ParseTime(store.FormatTimeCeil(sendDeadline.Add(scriptWaitDelay).Add(retryDelay)))
	if err != nil {
		return false, time.Time{}, err
	}
	job.NextAttemptAt = next
	return true, sendDeadline, nil
}

func (f *fakeStore) AttemptsSince(_ context.Context, destination string, class model.ResultClass, since time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, a := range f.attempts {
		if a.destination == destination && a.class == class && !a.at.Before(since) {
			n++
		}
	}
	return n, nil
}

func (f *fakeStore) LastDelivery(_ context.Context, key store.DeliveryKey) (time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var last time.Time
	found := false
	for _, j := range f.jobs {
		if j.State == store.JobDelivered && j.Destination == key.Destination &&
			j.IncidentID == key.IncidentID && j.Event == key.Event && !j.DeliveredAt.IsZero() {
			if !found || j.DeliveredAt.After(last) {
				last = j.DeliveredAt
				found = true
			}
		}
	}
	return last, found, nil
}

func (f *fakeStore) ActiveSilence(_ context.Context, kind model.ResourceKind, id string, at time.Time) (*store.Silence, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.silences) - 1; i >= 0; i-- {
		s := f.silences[i]
		if s.ResourceKind == kind && s.ResourceID == id && s.Until.After(at) {
			return &s, true, nil
		}
	}
	return nil, false, nil
}

func (f *fakeStore) appendJobs(incidentID int64, jobs []store.NotificationJob) {
	for i := range jobs {
		j := jobs[i]
		j.IncidentID = incidentID
		f.nextJobID++
		j.ID = f.nextJobID
		if j.State == "" {
			j.State = store.JobQueued
		}
		f.jobs = append(f.jobs, j)
	}
}

// ensureOpenIncident returns the id of the open incident for (kind,id),
// creating one when absent. A real store writes an `opened` job in the same
// transaction as its incident, so fixtures mirror that invariant: without it a
// seeded opening job would look like one whose incident is gone.
func (f *fakeStore) ensureOpenIncident(kind model.ResourceKind, id string, at time.Time) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.incidents {
		in := &f.incidents[i]
		if in.ResolvedAt.IsZero() && in.ResourceKind == kind && in.ResourceID == id {
			return in.ID
		}
	}
	f.nextIncidentID++
	in := store.Incident{
		ID:           f.nextIncidentID,
		ResourceKind: kind,
		ResourceID:   id,
		OpenedAt:     at,
		Class:        classForTest(""),
	}
	f.incidents = append(f.incidents, in)
	return in.ID
}

// addIncident seeds an open incident (test use only).
func (f *fakeStore) addIncident(kind model.ResourceKind, id string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextIncidentID++
	f.incidents = append(f.incidents, store.Incident{
		ID:           f.nextIncidentID,
		ResourceKind: kind,
		ResourceID:   id,
		OpenedAt:     at,
		Class:        classForTest(""),
	})
}

// addJob seeds a queued job (test use only).
func (f *fakeStore) addJob(j store.NotificationJob) store.NotificationJob {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextJobID++
	j.ID = f.nextJobID
	if j.State == "" {
		j.State = store.JobQueued
	}
	f.jobs = append(f.jobs, j)
	return j
}

func (f *fakeStore) addSilence(kind model.ResourceKind, id string, until time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.silences = append(f.silences, store.Silence{ResourceKind: kind, ResourceID: id, Until: until})
}

// setJobAttempts overwrites one job's attempt counter (test use only); it seeds
// rows left queued by an older release.
func (f *fakeStore) setJobAttempts(id int64, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.jobs {
		if f.jobs[i].ID == id {
			f.jobs[i].Attempts = n
		}
	}
}

// tickAt runs one dispatcher tick at now after moving its injected fake clock to
// the same instant. Tick's argument is only the due-job label; the wall-clock
// decisions (coalescing window, rate-limit window, delivery and retry
// timestamps) read the clock, so a test that advances the tick must advance the
// clock too.
func tickAt(t *testing.T, d *Dispatcher, now time.Time) {
	t.Helper()
	if fake, ok := d.clk.(*clock.Fake); ok {
		fake.SetWall(now)
	}
	if err := d.Tick(context.Background(), now); err != nil {
		t.Fatalf("Tick(%s): %v", now, err)
	}
}

func (f *fakeStore) incidentList() []store.Incident {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.Incident(nil), f.incidents...)
}

func (f *fakeStore) jobList() []store.NotificationJob {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.NotificationJob(nil), f.jobs...)
}

func (f *fakeStore) countJobs(state string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, j := range f.jobs {
		if j.State == state {
			n++
		}
	}
	return n
}

func (f *fakeStore) openIncidentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, in := range f.incidents {
		if in.ResolvedAt.IsZero() {
			n++
		}
	}
	return n
}

// fakeProvider records every delivery attempt and can fail selected attempts.
type fakeProvider struct {
	mu       sync.Mutex
	calls    []delivery
	failCall map[int]error // 1-based attempt number -> error
	always   error
}

func (p *fakeProvider) send(_ context.Context, req delivery) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, req)
	n := len(p.calls)
	if p.always != nil {
		return p.always
	}
	if err, ok := p.failCall[n]; ok {
		return err
	}
	return nil
}

func (p *fakeProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

// newTestConfig returns a minimal resolved configuration shape.
//
// CoalesceWindow is 0 here as a hand-built-config shortcut: the dispatcher
// treats a non-positive window as "no window", so tests that do not opt into
// coalescing deliver immediately. A loaded config requires a positive window
// (D28).
func newTestConfig() *config.Config {
	return &config.Config{
		Risu:        config.Risu{Name: "edge-1"},
		MonitorByID: map[string]*config.Monitor{},
		GroupByID:   map[string]*config.Group{},
		Notifications: &config.Notifications{
			CoalesceWindow:  0,
			RateLimit:       1000,
			RateLimitWindow: time.Minute,
			MaxAttempts:     3,
			RetryDelay:      10 * time.Second,
			Incidents: config.IncidentRules{
				Monitors: true,
				Groups:   true,
				Degraded: false,
				Unknown:  true,
			},
		},
	}
}

// webhookDest returns a destination usable as a routing target. Dispatcher
// tests replace the provider, so URL and command are only placeholders.
func webhookDest(id string) *config.Destination {
	return &config.Destination{
		ID:          id,
		Type:        config.DestinationTypeWebhook,
		URL:         "http://example.invalid/hook",
		Timeout:     time.Second,
		MaxAttempts: 3,
		RetryDelay:  10 * time.Second,
	}
}

// seedJob writes one queued job whose payload is the canonical JSON of data.
// An `opened` job is attached to the open incident of its resource, creating
// one if the test did not seed it.
func seedJob(t *testing.T, fs *fakeStore, destination, event string, class model.ResultClass, at time.Time, data TemplateData) store.NotificationJob {
	t.Helper()
	data.Event = event
	data.ResultClass = class
	data.Class = classOf(class)
	data.At = at
	payload, err := encodePayload(data)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	incidentID := int64(1)
	if event == "opened" {
		incidentID = fs.ensureOpenIncident(data.ResourceKind, data.ResourceID, at)
	}
	return fs.addJob(store.NotificationJob{
		IncidentID:  incidentID,
		Destination: destination,
		Event:       event,
		State:       store.JobQueued,
		Payload:     payload,
		CreatedAt:   at,
		ResultClass: class,
	})
}

// testData is a complete TemplateData for one transition.
func testData(kind model.ResourceKind, id string, from, to model.State) TemplateData {
	return TemplateData{
		ResourceID:    id,
		ResourceKind:  kind,
		ResourceName:  id,
		PreviousState: from,
		NewState:      to,
		IncidentID:    1,
		Probe:         "edge-1",
		Diagnostic:    "connection refused",
	}
}

func mustErr(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
}

var errBoom = errors.New("boom")
