package api

// Independent Phase 4 API verification (§10.2, §11.3, §14.2). Every route is
// exercised through the real authz.Router and the real handlers; only the
// incident/silence stores and the snapshot provider are fakes.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

var pvAPIBase = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

// pvSnapshot declares one monitor and one group so silence creation can resolve
// either kind.
type pvSnapshot struct{}

func (pvSnapshot) Snapshot(context.Context) (engine.Snapshot, error) {
	return engine.Snapshot{
		GeneratedAt: pvAPIBase,
		Monitors:    []engine.MonitorView{{ID: "api", Name: "api", State: model.StateDown, Enabled: true}},
		Groups:      []engine.GroupView{{ID: "edge", Name: "edge", State: model.StateUp, Policy: model.PolicyAll}},
	}, nil
}

// pvGrants grants exactly the permissions present in the set.
type pvGrants map[authz.Permission]bool

func (g pvGrants) Authorize(_ context.Context, _ authz.Principal, perm authz.Permission, _ authz.ResourceRef) error {
	if g[perm] {
		return nil
	}
	return authz.ErrDenied
}

type pvInc struct {
	mu   sync.Mutex
	byID map[int64]*store.Incident
	acks []int64
}

func (p *pvInc) Incidents(context.Context, store.IncidentFilter) ([]store.Incident, error) {
	return nil, nil
}

func (p *pvInc) IncidentByID(_ context.Context, id int64) (*store.Incident, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	in, ok := p.byID[id]
	if !ok {
		return nil, store.ErrIncidentNotFound
	}
	return in, nil
}

func (p *pvInc) AcknowledgeIncident(_ context.Context, id int64, at time.Time) (*store.Incident, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	in, ok := p.byID[id]
	if !ok {
		return nil, store.ErrIncidentNotFound
	}
	p.acks = append(p.acks, id)
	if in.AcknowledgedAt.IsZero() {
		in.AcknowledgedAt = at.UTC().Truncate(time.Second)
	}
	return in, nil
}

func (p *pvInc) acked() []int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int64(nil), p.acks...)
}

type pvSil struct {
	rows      []store.Silence
	deleteErr error

	mu      sync.Mutex
	created []store.Silence
	deleted []int64
	nextID  int64
}

func (p *pvSil) CreateSilence(_ context.Context, s store.Silence) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.created = append(p.created, s)
	p.nextID++
	return p.nextID, nil
}

func (p *pvSil) SilencesPage(_ context.Context, f store.SilenceFilter) ([]store.Silence, error) {
	return pageFixture(p.rows, f.Limit, f.Offset), nil
}

func (p *pvSil) SilenceByID(_ context.Context, id int64) (*store.Silence, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.rows {
		if p.rows[i].ID == id {
			si := p.rows[i]
			return &si, nil
		}
	}
	return nil, nil
}

func (p *pvSil) DeleteSilence(_ context.Context, id int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deleted = append(p.deleted, id)
	return p.deleteErr
}

func (p *pvSil) createdSilences() []store.Silence {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]store.Silence(nil), p.created...)
}

func (p *pvSil) deletedIDs() []int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int64(nil), p.deleted...)
}

func pvServer(t *testing.T, inc IncidentStore, sil SilenceStore, auth authz.Authorizer) *Server {
	t.Helper()
	srv := New(Deps{
		Provider:   pvSnapshot{},
		Authorizer: auth, Authenticator: authz.AllowAll{}, Access: authz.AllowAll{},
		Incidents: inc,
		Silences:  sil,
		Log:       discardLogger(),
	})
	srv.now = func() time.Time { return pvAPIBase }
	return srv
}

func pvDo(t *testing.T, srv *Server, method, path, body string) (int, []byte) {
	t.Helper()
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)

	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body of %s %s: %v", method, path, err)
	}
	return resp.StatusCode, raw
}

func pvFixtures() (*pvInc, *pvSil) {
	in := store.Incident{
		ID: 1, ResourceKind: model.KindMonitor, ResourceID: "api",
		OpenedAt: pvAPIBase.Add(-time.Hour), ResultClass: model.ResultUnreachable,
		Cause: model.CauseCheck, Class: "target_unreachable",
	}
	return &pvInc{byID: map[int64]*store.Incident{1: &in}}, &pvSil{}
}

// 8a. Every new route denies under authz.DenyAll.
func TestPVPhase4RoutesDenyAll(t *testing.T) {
	inc, sil := pvFixtures()
	srv := pvServer(t, inc, sil, authz.DenyAll{})

	cases := []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/incidents", ""},
		{http.MethodGet, "/api/v1/incidents/1", ""},
		{http.MethodPost, "/api/v1/incidents/1/acknowledge", ""},
		{http.MethodPost, "/api/v1/alerts/silence", `{"resource":"api","kind":"monitor","duration":"1h"}`},
		{http.MethodGet, "/api/v1/alerts/silences", ""},
		{http.MethodDelete, "/api/v1/alerts/silences/1", ""},
	}
	for _, c := range cases {
		status, body := pvDo(t, srv, c.method, c.path, c.body)
		if status != http.StatusForbidden {
			t.Errorf("%s %s under DenyAll = %d, want 403; body=%q", c.method, c.path, status, body)
		}
	}
	// A denied request must not have reached a store.
	if got := len(inc.acked()); got != 0 {
		t.Errorf("acknowledge ran under DenyAll: %v", inc.acked())
	}
	if got := len(sil.createdSilences()); got != 0 {
		t.Errorf("silence create ran under DenyAll: %v", got)
	}
}

// 8b. An undeclared /api/v1 path is 404.
func TestPVUndeclaredIncidentPathsAre404(t *testing.T) {
	inc, sil := pvFixtures()
	srv := pvServer(t, inc, sil, pvGrants{
		authz.PermIncidentRead:        true,
		authz.PermIncidentAcknowledge: true,
		authz.PermAlertSilence:        true,
	})
	for _, path := range []string{
		"/api/v1/incidents/1/bogus",
		"/api/v1/alerts/silence/1", // no such route shape
		"/api/v1/nope",
	} {
		status, _ := pvDo(t, srv, http.MethodGet, path, "")
		if status != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, status)
		}
	}
}

// 8c. Acknowledge requires BOTH incident.read and incident.acknowledge.
func TestPVAckRequiresBothPermissions(t *testing.T) {
	cases := []struct {
		name   string
		grants pvGrants
		want   int
	}{
		{"read only", pvGrants{authz.PermIncidentRead: true}, http.StatusForbidden},
		{"acknowledge only", pvGrants{authz.PermIncidentAcknowledge: true}, http.StatusForbidden},
		{"neither", pvGrants{}, http.StatusForbidden},
		{"both", pvGrants{authz.PermIncidentRead: true, authz.PermIncidentAcknowledge: true}, http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inc, sil := pvFixtures()
			srv := pvServer(t, inc, sil, c.grants)
			status, body := pvDo(t, srv, http.MethodPost, "/api/v1/incidents/1/acknowledge", "")
			if status != c.want {
				t.Fatalf("status = %d, want %d; body=%q", status, c.want, body)
			}
			if c.want == http.StatusOK {
				if got := inc.acked(); len(got) != 1 || got[0] != 1 {
					t.Errorf("acknowledge calls = %v, want [1]", got)
				}
			} else if got := inc.acked(); len(got) != 0 {
				t.Errorf("acknowledge ran despite denial: %v", got)
			}
		})
	}
}

// 8d. Silence POST rejects both/neither of until|duration and durations over
// 90 days; a valid duration is accepted.
func TestPVSilenceCreateValidation(t *testing.T) {
	inc, sil := pvFixtures()
	srv := pvServer(t, inc, sil, pvGrants{authz.PermAlertSilence: true})

	cases := []struct {
		name string
		body string
		want int
	}{
		{"neither", `{"resource":"api","kind":"monitor"}`, http.StatusBadRequest},
		{"both", `{"resource":"api","kind":"monitor","until":"2026-10-19T13:00:00Z","duration":"1h"}`, http.StatusBadRequest},
		{"over 90d", `{"resource":"api","kind":"monitor","duration":"2161h"}`, http.StatusBadRequest},
		{"negative duration", `{"resource":"api","kind":"monitor","duration":"-1h"}`, http.StatusBadRequest},
		{"past until", `{"resource":"api","kind":"monitor","until":"2026-10-19T11:00:00Z"}`, http.StatusBadRequest},
		{"valid duration", `{"resource":"api","kind":"monitor","duration":"1h"}`, http.StatusCreated},
		{"valid until", `{"resource":"api","kind":"monitor","until":"2026-10-19T13:00:00Z"}`, http.StatusCreated},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, body := pvDo(t, srv, http.MethodPost, "/api/v1/alerts/silence", c.body)
			if status != c.want {
				t.Fatalf("status = %d, want %d; body=%q", status, c.want, body)
			}
		})
	}
	if got := len(sil.createdSilences()); got != 2 {
		t.Errorf("created silences = %d, want 2 (the valid cases)", got)
	}
}

// 8e. DELETE resolves the row before touching it: an absent silence is 404 and
// nothing is deleted; a visible row deletes with 204; a real fault is 500.
func TestPVDeleteSilenceVisibility(t *testing.T) {
	inc, sil := pvFixtures()
	srv := pvServer(t, inc, sil, pvGrants{authz.PermAlertSilence: true})

	if status, body := pvDo(t, srv, http.MethodDelete, "/api/v1/alerts/silences/7", ""); status != http.StatusNotFound {
		t.Fatalf("absent delete = %d, want 404; body=%q", status, body)
	}
	if got := sil.deletedIDs(); len(got) != 0 {
		t.Errorf("delete calls = %v, want none for an absent silence", got)
	}

	sil.rows = []store.Silence{{
		ID: 7, ResourceKind: model.KindMonitor, ResourceID: "api",
		CreatedAt: pvAPIBase, Until: pvAPIBase.Add(time.Hour),
	}}
	if status, body := pvDo(t, srv, http.MethodDelete, "/api/v1/alerts/silences/7", ""); status != http.StatusNoContent {
		t.Fatalf("visible delete = %d, want 204; body=%q", status, body)
	}
	if got := sil.deletedIDs(); len(got) != 1 || got[0] != 7 {
		t.Errorf("delete calls = %v, want [7]", got)
	}

	// A real fault is not swallowed.
	sil.deleteErr = context.DeadlineExceeded
	if status, _ := pvDo(t, srv, http.MethodDelete, "/api/v1/alerts/silences/7", ""); status != http.StatusInternalServerError {
		t.Errorf("failing delete = %d, want 500", status)
	}
}
