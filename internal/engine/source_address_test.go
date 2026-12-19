package engine

// The engine resolves a monitor's effective source address from the resolved
// configuration and fills the check struct with it (Phase 19). The monitor value
// wins; otherwise the global default applies. A script or push monitor never
// binds, because validation rejects the key there.

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

func sourceAddressEngineConfig(t *testing.T, global, monitorValue, url string) string {
	t.Helper()
	globalBlock := ""
	if global != "" {
		globalBlock = fmt.Sprintf("risu:\n  networking:\n    outbound_source_address: %s\n", global)
	}
	override := ""
	if monitorValue != "" {
		override = fmt.Sprintf("    source_address: %s\n", monitorValue)
	}
	return globalBlock + `
monitors:
  - id: mon
    type: http
    url: ` + url + `
    allow_private: true
` + override
}

func TestRunCheckInvalidSourceIsConfigError(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	eng, db, _, _ := newReconfigureEngine(t, sourceAddressEngineConfig(t, "", "", srv.URL))
	m := eng.monitors["mon"]
	if m == nil {
		t.Fatal("monitor did not build a run")
	}
	// Hand-built configuration sits outside Load, so it can carry a value the
	// loader would have rejected. The engine must fail closed, not silently use
	// the route default.
	m.cfg.SourceAddress = "not-an-ip"

	eng.runCheck(context.Background(), m, m.cfg, base, executionGeneration(eng))

	if got := hits.Load(); got != 0 {
		t.Errorf("target saw %d request(s), want 0: the check must not execute with an invalid source", got)
	}

	var class, detail string
	if err := db.ReadDB().QueryRowContext(context.Background(), `
		SELECT result_class, error FROM results WHERE monitor_id = 'mon' ORDER BY id DESC LIMIT 1`).
		Scan(&class, &detail); err != nil {
		t.Fatalf("query result: %v", err)
	}
	if class != string(model.ResultConfigError) {
		t.Errorf("result_class = %q, want config_error", class)
	}
	const want = "source_address is not a valid address; the configuration layer rejected it"
	if detail != want {
		t.Errorf("detail = %q, want %q", detail, want)
	}
}

func TestRunCheckUsesEffectiveSourceAddress(t *testing.T) {
	cases := []struct {
		name         string
		global       string
		monitorValue string
		want         string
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

			eng, _, _, _ := newReconfigureEngine(t, sourceAddressEngineConfig(t, tc.global, tc.monitorValue, srv.URL))
			m := eng.monitors["mon"]
			if m == nil {
				t.Fatal("monitor did not build a run")
			}

			eng.runCheck(context.Background(), m, m.cfg, base, executionGeneration(eng))

			select {
			case got := <-seen:
				if got != tc.want {
					t.Errorf("server saw source %q, want %q", got, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the check did not reach the server")
			}
		})
	}
}
