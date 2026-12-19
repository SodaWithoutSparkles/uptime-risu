package cli

// Independent Phase 4 CLI verification (cli.md exit codes, stable JSON shapes).
// The daemon is an httptest server; the CLI runs through the same entrypoint
// the binary uses.

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

const pvIncidentJSON = `{"id":1,"resource":{"id":"api","kind":"monitor"},` +
	`"opened_at":"2026-10-19T11:00:00Z","resolved_at":null,"acknowledged_at":null,` +
	`"result_class":"unreachable","class":"target_unreachable","cause":"check",` +
	`"duration_seconds":3600,"open":true}`

const pvIncidentListJSON = `{"incidents":[` + pvIncidentJSON + `]}`

const pvSilenceJSON = `{"id":3,"resource":{"id":"api","kind":"monitor"},` +
	`"created_at":"2026-10-19T12:00:00Z","until":"2026-10-19T13:00:00Z",` +
	`"reason":"maintenance","active":true}`

const pvSilenceListJSON = `{"silences":[` + pvSilenceJSON + `]}`

// pvStatusServer answers every request with one status and no body.
func pvStatusServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// pvBodyServer answers every request with one JSON document.
func pvBodyServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// pvDeadURL returns a URL nothing listens on.
func pvDeadURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return "http://" + addr
}

// 9a. The documented exit codes: 404→1, 400→2, 401/403/network→3, malformed
// --for→2.
func TestPVIncidentSilenceExitCodes(t *testing.T) {
	notFound := pvStatusServer(t, http.StatusNotFound)
	badRequest := pvStatusServer(t, http.StatusBadRequest)
	unauthorized := pvStatusServer(t, http.StatusUnauthorized)
	forbidden := pvStatusServer(t, http.StatusForbidden)
	dead := pvDeadURL(t)

	cases := []struct {
		name string
		args []string
		want int
	}{
		{"404 show", []string{"incidents", "show", "42", "--url", notFound.URL}, ExitFailure},
		{"404 silence remove", []string{"silence", "remove", "42", "--url", notFound.URL}, ExitFailure},
		{"400 list", []string{"incidents", "--url", badRequest.URL}, ExitUsage},
		{"400 silence add", []string{"silence", "add", "api", "--for", "1h", "--url", badRequest.URL}, ExitUsage},
		{"401", []string{"incidents", "--url", unauthorized.URL}, ExitAuth},
		{"403", []string{"incidents", "show", "42", "--url", forbidden.URL}, ExitAuth},
		{"network", []string{"incidents", "--url", dead}, ExitAuth},
		{"malformed --for", []string{"silence", "add", "api", "--for", "nonsense", "--url", dead}, ExitUsage},
		{"malformed --for empty unit", []string{"silence", "add", "api", "--for", "2", "--url", dead}, ExitUsage},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			wantExit(t, risu(h.env, c.args), c.want, h)
		})
	}
}

// 9b. `--format json` republishes the daemon document verbatim, so the wire
// shapes stay stable.
func TestPVIncidentSilenceJSONShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		args []string
		key  string
	}{
		{"incident list", pvIncidentListJSON, []string{"incidents", "--format", "json"}, "incidents"},
		{"incident detail", pvIncidentJSON, []string{"incidents", "show", "1", "--format", "json"}, ""},
		{"silence list", pvSilenceListJSON, []string{"silence", "--format", "json"}, "silences"},
		{"silence add", pvSilenceJSON, []string{"silence", "add", "api", "--for", "1h", "--format", "json"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := pvBodyServer(t, c.body)
			h := newHarness(t)
			args := append(append([]string{}, c.args...), "--url", srv.URL)
			wantExit(t, risu(h.env, args), ExitOK, h)

			got := h.stdoutText()
			if got != c.body+"\n" {
				t.Fatalf("stdout = %q, want the daemon document verbatim %q", got, c.body+"\n")
			}

			var obj map[string]json.RawMessage
			if err := json.Unmarshal([]byte(got), &obj); err != nil {
				t.Fatalf("stdout is not a JSON object: %v", err)
			}
			if c.key != "" {
				if _, ok := obj[c.key]; !ok {
					t.Errorf("top-level key %q missing from %v", c.key, keysOfRaw(obj))
				}
				return
			}
			// Single-document shapes: the documented incident keys.
			if c.name == "incident detail" {
				for _, k := range []string{"id", "resource", "opened_at", "resolved_at",
					"acknowledged_at", "result_class", "class", "cause",
					"duration_seconds", "open"} {
					if _, ok := obj[k]; !ok {
						t.Errorf("incident document missing key %q (have %v)", k, keysOfRaw(obj))
					}
				}
			}
		})
	}
}

func keysOfRaw(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
