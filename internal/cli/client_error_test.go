package cli

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The exact diagnostics cli.md fixes for an authentication and an authorization
// failure (§16 Phase 6). They are asserted verbatim, not by substring: the
// whole point of one shared mapping helper is that every command prints the
// same line.
const (
	wantAuthRequired = "authentication required (--token, $RISU_TOKEN or client.toml)"
	wantForbidden    = "forbidden: token lacks the required permission"
)

// TestClientAuthDiagnostics pins 401 and 403 for every daemon-querying command
// family: risu status, risu get, risu incidents and risuc status. All four use
// the shared helper, so all four exit 3 with the same stderr line.
func TestClientAuthDiagnostics(t *testing.T) {
	cases := []struct {
		name string
		args []string
		prog string
	}{
		{"risu status", []string{"status"}, "risu"},
		{"risu get", []string{"get", "api"}, "risu"},
		{"risu incidents", []string{"incidents"}, "risu"},
		{"risuc status", []string{"status"}, "risuc"},
	}
	statuses := []struct {
		name string
		code int
		want string
	}{
		{"unauthorized", http.StatusUnauthorized, wantAuthRequired},
		{"forbidden", http.StatusForbidden, wantForbidden},
	}

	for _, st := range statuses {
		t.Run(st.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(st.code)
					}))
					defer srv.Close()

					args := append(append([]string{}, tc.args...), "--url", srv.URL)
					h := newHarness(t)
					var code int
					if tc.prog == "risuc" {
						code = risuc(h.env, args)
					} else {
						code = risu(h.env, args)
					}

					wantExit(t, code, ExitAuth, h)
					if got := h.stderrText(); got != st.want+"\n" {
						t.Errorf("stderr = %q, want %q", got, st.want+"\n")
					}
					if got := h.stdoutText(); got != "" {
						t.Errorf("stdout = %q, want nothing", got)
					}
				})
			}
		})
	}
}

// TestClientErrorOtherMappingsUnchanged: the shared helper must not change the
// mappings that already existed — 404 stays 1, 400 stays 2, a transport error
// stays 3 — and must still print one non-empty diagnostic for each.
func TestClientErrorOtherMappingsUnchanged(t *testing.T) {
	cases := []struct {
		name string
		code int
		want int
	}{
		{"not found", http.StatusNotFound, ExitFailure},
		{"bad request", http.StatusBadRequest, ExitUsage},
		{"internal error", http.StatusInternalServerError, ExitAuth},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
			}))
			defer srv.Close()

			h := newHarness(t)
			code := risu(h.env, []string{"status", "--url", srv.URL})
			wantExit(t, code, tc.want, h)
			if h.stderrText() == "" {
				t.Error("stderr is empty, want one diagnostic")
			}
		})
	}
}
