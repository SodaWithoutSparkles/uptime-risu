package cli

// Independent Phase 4 CLI gap-filling verification (cli.md exit codes and
// stable JSON documents). Additive only. The daemon is an httptest server.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 1. `incidents ack` and `silence remove` keep the documented behaviour:
// JSON output is the daemon document verbatim (ack) or the stable
// {id,removed} object (remove), and the exit-code mapping still holds.
func TestPVGapAckAndRemoveJSON(t *testing.T) {
	t.Run("ack json verbatim", func(t *testing.T) {
		srv := pvBodyServer(t, pvIncidentJSON)
		h := newHarness(t)
		wantExit(t, risu(h.env,
			[]string{"incidents", "ack", "1", "--format", "json", "--url", srv.URL}), ExitOK, h)
		if got := h.stdoutText(); got != pvIncidentJSON+"\n" {
			t.Fatalf("stdout = %q, want the daemon document verbatim", got)
		}
	})

	t.Run("ack 404 is runtime failure", func(t *testing.T) {
		srv := pvStatusServer(t, http.StatusNotFound)
		h := newHarness(t)
		wantExit(t, risu(h.env,
			[]string{"incidents", "ack", "42", "--url", srv.URL}), ExitFailure, h)
	})

	t.Run("ack 403 is auth failure", func(t *testing.T) {
		srv := pvStatusServer(t, http.StatusForbidden)
		h := newHarness(t)
		wantExit(t, risu(h.env,
			[]string{"incidents", "ack", "42", "--url", srv.URL}), ExitAuth, h)
	})

	t.Run("remove json shape", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete {
				t.Errorf("method = %s, want DELETE", r.Method)
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(srv.Close)

		h := newHarness(t)
		wantExit(t, risu(h.env,
			[]string{"silence", "remove", "7", "--format", "json", "--url", srv.URL}), ExitOK, h)

		var obj struct {
			ID      int64 `json:"id"`
			Removed bool  `json:"removed"`
		}
		if err := json.Unmarshal(h.stdout.Bytes(), &obj); err != nil {
			t.Fatalf("stdout is not JSON: %v; raw=%q", err, h.stdoutText())
		}
		if obj.ID != 7 || !obj.Removed {
			t.Errorf("remove JSON = %+v, want {id:7 removed:true}", obj)
		}
	})

	t.Run("remove 404 is runtime failure", func(t *testing.T) {
		srv := pvStatusServer(t, http.StatusNotFound)
		h := newHarness(t)
		wantExit(t, risu(h.env,
			[]string{"silence", "remove", "42", "--url", srv.URL}), ExitFailure, h)
	})

	t.Run("malformed id is usage", func(t *testing.T) {
		h := newHarness(t)
		wantExit(t, risu(h.env,
			[]string{"incidents", "ack", "abc", "--url", "http://127.0.0.1:1"}), ExitUsage, h)
	})
}
