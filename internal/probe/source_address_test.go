package probe

// `risu probe` builds the same check structs as the daemon, so it must bind the
// monitor's effective source address too (Phase 19).

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

func TestRunInvalidSourceIsConfigError(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := loadConfig(t, `
monitors:
  - id: api
    type: http
    url: `+srv.URL+`
    allow_private: true
`)
	// A hand-built configuration outside Load can carry a value the loader
	// rejected. The probe must fail closed, not silently use the route default.
	cfg.MonitorByID["api"].SourceAddress = "not-an-ip"

	report := Run(context.Background(), cfg, Options{Concurrency: 1})
	if report.Err != nil {
		t.Fatalf("probe: %v", report.Err)
	}
	if len(report.Probed) != 1 {
		t.Fatalf("probe results = %+v, want one", report.Probed)
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("target saw %d request(s), want 0: the check must not execute with an invalid source", got)
	}
	got := report.Probed[0]
	if got.State != model.StateDown {
		t.Errorf("State = %q, want DOWN", got.State)
	}
	if got.Class != model.ResultConfigError {
		t.Errorf("Class = %q, want config_error", got.Class)
	}
	const want = "source_address is not a valid address; the configuration layer rejected it"
	if got.Detail != want {
		t.Errorf("Detail = %q, want %q", got.Detail, want)
	}
}

func TestRunProbesFromEffectiveSourceAddress(t *testing.T) {
	cases := []struct {
		name   string
		global string
		value  string
		want   string
	}{
		{"global default", "127.0.0.2", "", "127.0.0.2"},
		{"monitor override", "127.0.0.3", "127.0.0.2", "127.0.0.2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				host, _, _ := net.SplitHostPort(r.RemoteAddr)
				seen <- host
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			globalBlock := ""
			if tc.global != "" {
				globalBlock = fmt.Sprintf("risu:\n  networking:\n    outbound_source_address: %s\n", tc.global)
			}
			override := ""
			if tc.value != "" {
				override = fmt.Sprintf("    source_address: %s\n", tc.value)
			}
			cfg := loadConfig(t, globalBlock+`
monitors:
  - id: api
    type: http
    url: `+srv.URL+`
    allow_private: true
`+override)

			report := Run(context.Background(), cfg, Options{Concurrency: 1})
			if report.Err != nil {
				t.Fatalf("probe: %v", report.Err)
			}
			if len(report.Probed) != 1 || report.Probed[0].State != model.StateUp {
				t.Fatalf("probe results = %+v, want one UP", report.Probed)
			}
			if got := <-seen; got != tc.want {
				t.Errorf("server saw source %q, want %q", got, tc.want)
			}
		})
	}
}
