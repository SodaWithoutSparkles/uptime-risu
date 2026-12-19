package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// p7Snapshot is the fixed snapshot the reload tests serve. It carries one
// QUORUM group so the documented quorum_threshold comes from configuration,
// which is what a reload must be able to change.
func p7Snapshot() engine.Snapshot {
	return engine.Snapshot{
		GeneratedAt: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC),
		Monitors: []engine.MonitorView{
			{ID: "a", Name: "A", State: model.StateUp, Enabled: true},
			{ID: "b", Name: "B", State: model.StateUp, Enabled: true},
		},
		Groups: []engine.GroupView{
			{ID: "q-g", Name: "q-g", State: model.StateUp, Policy: model.PolicyQuorum,
				Children: []string{"a", "b"}},
		},
	}
}

func p7Config(probe string, threshold int) *config.Config {
	return &config.Config{
		Risu: config.Risu{Name: probe},
		GroupByID: map[string]*config.Group{
			"q-g": {ID: "q-g", Policy: model.PolicyQuorum, QuorumThreshold: threshold},
		},
	}
}

// p7Server builds a server whose configuration and public switch are supplied
// by the caller, since a reload test owns both.
func p7Server(t *testing.T, cfg *config.Config, public bool) *Server {
	t.Helper()
	return New(Deps{
		Provider:      &fakeProvider{snap: p7Snapshot()},
		Authorizer:    allowAll{},
		Authenticator: authz.AllowAll{},
		Access:        authz.AllowAll{},
		PublicStatus:  public,
		Config:        cfg,
		Log:           discardLogger(),
	})
}

// p7Do performs one anonymous request against the complete Handler, so the
// public status route is reachable alongside the protected surface.
func p7Do(t *testing.T, ts *httptest.Server, path string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body of GET %s: %v", path, err)
	}
	return resp.StatusCode, raw
}

// p7DecodeProbe returns the probe id and name of a state document.
func p7DecodeProbe(t *testing.T, raw []byte) (string, string) {
	t.Helper()
	var doc struct {
		Probe probeReport `json:"probe"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode state document: %v; raw=%s", err, raw)
	}
	return doc.Probe.ID, doc.Probe.Name
}

// TestPhase7SetConfigSwapsReportedValues covers Phase 7 reload: the two
// presentation values Deps.Config supplies — the probe name (D17) and a QUORUM
// group's quorum_threshold (§12.1) — must follow a live SetConfig without a new
// server and without restarting the listener.
func TestPhase7SetConfigSwapsReportedValues(t *testing.T) {
	srv := p7Server(t, p7Config("edge-1", 2), false)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	assert := func(wantProbe string, wantThreshold int) {
		t.Helper()
		status, raw := p7Do(t, ts, "/api/v1/state")
		if status != http.StatusOK {
			t.Fatalf("state = %d; body=%s", status, raw)
		}
		id, name := p7DecodeProbe(t, raw)
		if id != wantProbe || name != wantProbe {
			t.Errorf("probe = %q/%q, want %q/%q", id, name, wantProbe, wantProbe)
		}
		groups := decodeGroups(t, raw)
		if got := intField(t, groupByID(t, groups, "q-g"), "quorum_threshold"); got != wantThreshold {
			t.Errorf("q-g quorum_threshold = %d, want %d", got, wantThreshold)
		}
	}

	assert("edge-1", 2)

	srv.SetConfig(p7Config("edge-2", 3))

	assert("edge-2", 3)
}

// TestPhase7SetPublicStatusTogglesRoute covers the live public-view switch: the
// same server answers 404 while disabled and 200 while enabled, in both
// directions, without rebuilding the handler.
func TestPhase7SetPublicStatusTogglesRoute(t *testing.T) {
	srv := p7Server(t, nil, false)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	if status, _ := p7Do(t, ts, "/api/v1/status"); status != http.StatusNotFound {
		t.Errorf("disabled public status = %d, want 404", status)
	}

	srv.SetPublicStatus(true)
	if status, raw := p7Do(t, ts, "/api/v1/status"); status != http.StatusOK {
		t.Errorf("enabled public status = %d; body=%s", status, raw)
	}

	srv.SetPublicStatus(false)
	if status, _ := p7Do(t, ts, "/api/v1/status"); status != http.StatusNotFound {
		t.Errorf("re-disabled public status = %d, want 404", status)
	}
}

// TestPhase7ReloadRace flips the configuration and the public switch while
// /state and /status are served concurrently. The point is that no handler
// observes a partially written value: `go test -race` must stay clean, and every
// response must belong to one of the two published configurations.
func TestPhase7ReloadRace(t *testing.T) {
	cfgs := []*config.Config{p7Config("edge-1", 2), p7Config("edge-2", 3)}
	srv := p7Server(t, cfgs[0], false)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	var stop atomic.Bool
	var flipper sync.WaitGroup
	flipper.Add(1)
	go func() {
		defer flipper.Done()
		for i := 0; !stop.Load(); i++ {
			srv.SetConfig(cfgs[i%2])
			srv.SetPublicStatus(i%2 == 0)
		}
	}()

	var readers sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for j := 0; j < 40; j++ {
				resp, err := http.Get(ts.URL + "/api/v1/state")
				if err != nil {
					errCh <- err
					return
				}
				raw, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					errCh <- err
					return
				}
				if resp.StatusCode != http.StatusOK {
					errCh <- &p7StatusError{path: "/state", code: resp.StatusCode}
					return
				}
				var doc struct {
					Probe  probeReport                  `json:"probe"`
					Groups []map[string]json.RawMessage `json:"groups"`
				}
				if err := json.Unmarshal(raw, &doc); err != nil {
					errCh <- err
					return
				}
				if doc.Probe.ID != "edge-1" && doc.Probe.ID != "edge-2" {
					errCh <- &p7ValueError{what: "probe", got: doc.Probe.ID}
					return
				}
				if len(doc.Groups) != 1 {
					errCh <- &p7ValueError{what: "groups", got: "wrong count"}
					return
				}
				var threshold int
				if err := json.Unmarshal(doc.Groups[0]["quorum_threshold"], &threshold); err != nil {
					errCh <- err
					return
				}
				if threshold != 2 && threshold != 3 {
					errCh <- &p7ValueError{what: "quorum_threshold", got: "not a published value"}
					return
				}

				resp, err = http.Get(ts.URL + "/api/v1/status")
				if err != nil {
					errCh <- err
					return
				}
				raw, err = io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					errCh <- err
					return
				}
				if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
					errCh <- &p7StatusError{path: "/status", code: resp.StatusCode}
					return
				}
				if resp.StatusCode == http.StatusOK {
					var pub struct {
						Probe probeReport `json:"probe"`
					}
					if err := json.Unmarshal(raw, &pub); err != nil {
						errCh <- err
						return
					}
					if pub.Probe.ID != "edge-1" && pub.Probe.ID != "edge-2" {
						errCh <- &p7ValueError{what: "public probe", got: pub.Probe.ID}
						return
					}
				}
			}
		}()
	}

	readers.Wait()
	stop.Store(true)
	flipper.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

type p7StatusError struct {
	path string
	code int
}

func (e *p7StatusError) Error() string {
	return "GET " + e.path + ": unexpected status"
}

type p7ValueError struct {
	what string
	got  string
}

func (e *p7ValueError) Error() string {
	return e.what + ": unexpected value " + e.got
}

// TestSetConfigSwapsPublicURL covers risu.public_url on reload: the probe object
// follows a live SetConfig, and because public_url is presentation rather than
// evaluation, the document's config_generation does not move.
func TestSetConfigSwapsPublicURL(t *testing.T) {
	first := &config.Config{Risu: config.Risu{Name: "edge-1", PublicURL: "https://one.example"}}
	second := &config.Config{Risu: config.Risu{Name: "edge-1", PublicURL: "https://two.example"}}
	srv := p7Server(t, first, false)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	assert := func(want string) {
		t.Helper()
		status, raw := p7Do(t, ts, "/api/v1/state")
		if status != http.StatusOK {
			t.Fatalf("state = %d; body=%s", status, raw)
		}
		var doc struct {
			Probe  probeReport `json:"probe"`
			Groups []struct {
				ConfigGeneration int64 `json:"config_generation"`
			} `json:"groups"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode state document: %v; raw=%s", err, raw)
		}
		if doc.Probe.PublicURL != want {
			t.Errorf("probe.public_url = %q, want %q", doc.Probe.PublicURL, want)
		}
		for _, g := range doc.Groups {
			if g.ConfigGeneration != 0 {
				t.Errorf("config_generation = %d, want 0: public_url must not bump it", g.ConfigGeneration)
			}
		}
	}

	assert("https://one.example")
	srv.SetConfig(second)
	assert("https://two.example")
}
