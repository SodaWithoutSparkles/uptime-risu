// Package phase7verify holds the tester's independent Phase 7 re-verification.
//
// These tests deliberately do not call the fix round's own test helpers. They
// build configurations through the shared loader, drive the public engine, API,
// store, notify and maintenance APIs, and assert observable behaviour: HTTP
// status/body, rows in SQLite, snapshot fields, generation values, transitions,
// bus events and rollup rows.
package phase7verify

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/api"
	"github.com/sodawithoutsparkles/uptime-risu/internal/authz"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/engine"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

var verifyBase = time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)

func at(d time.Duration) time.Time { return verifyBase.Add(d) }

// writeConfig loads a YAML document through the one shared loader and fails the
// test on any structural diagnostic.
func writeConfig(t *testing.T, yaml string) *config.Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "risu.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, diags := config.Load(path, config.Options{})
	if cfg == nil || diags.HasErrors() {
		t.Fatalf("load config: %+v", diags)
	}
	return cfg
}

func openVerifyStore(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "risu.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// staticProvider serves one fixed snapshot, which is all the history handler
// needs for the existence check.
type staticProvider struct{ snap engine.Snapshot }

func (p staticProvider) Snapshot(context.Context) (engine.Snapshot, error) { return p.snap, nil }

// fixedScope returns a pre-built visibility scope.
type fixedScope struct{ scope authz.Scope }

func (f fixedScope) Scope(context.Context, authz.Principal) (authz.Scope, error) {
	return f.scope, nil
}

func verifySnapshot() engine.Snapshot {
	return engine.Snapshot{
		GeneratedAt: verifyBase,
		Monitors: []engine.MonitorView{
			{ID: "m", Name: "m", State: model.StateUp, Enabled: true},
		},
		Groups: []engine.GroupView{
			{ID: "g", Name: "g", State: model.StateUp, Policy: model.PolicyAll},
		},
	}
}

// newVerifyAPI builds the real API server over db with a full-visibility
// principal and a fixed snapshot.
func newVerifyAPI(t *testing.T, db *store.DB) *api.Server {
	t.Helper()
	return apiWithScope(t, db, authz.Scope{All: true})
}

// apiWithScope builds the same server with an explicit resource scope.
func apiWithScope(t *testing.T, db *store.DB, scope authz.Scope) *api.Server {
	t.Helper()
	return api.New(api.Deps{
		Provider:      staticProvider{snap: verifySnapshot()},
		Authorizer:    authz.AllowAll{},
		Authenticator: authz.AllowAll{},
		Access:        fixedScope{scope: scope},
		History:       db,
		Log:           discardLogger(),
	})
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func get(t *testing.T, h http.Handler, path string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func decodeJSON(t *testing.T, body []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(body, dst); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
}

func applyTransition(t *testing.T, db *store.DB, kind model.ResourceKind, id string, from, to model.State, when time.Time) {
	t.Helper()
	if _, err := db.ApplyTransition(context.Background(), model.Transition{
		ResourceKind: kind,
		ResourceID:   id,
		FromState:    from,
		ToState:      to,
		At:           when,
		Cause:        model.CauseCheck,
	}); err != nil {
		t.Fatalf("ApplyTransition(%s %s at %s): %v", kind, id, when, err)
	}
}

func recordResult(t *testing.T, db *store.DB, monitorID string, when time.Time, ok bool) {
	t.Helper()
	class := model.ResultOK
	if !ok {
		class = model.ResultAssertionFailed
	}
	if err := db.RecordCheck(context.Background(), store.CheckResult{
		MonitorID: monitorID, At: when, Class: class, OK: ok,
	}); err != nil {
		t.Fatalf("RecordCheck(%s at %s): %v", monitorID, when, err)
	}
}

func scalarInt(t *testing.T, db *store.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.ReadDB().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return n
}

func configGeneration(t *testing.T, db *store.DB) int64 {
	t.Helper()
	gen, err := db.ConfigGeneration(context.Background())
	if err != nil {
		t.Fatalf("ConfigGeneration: %v", err)
	}
	return gen
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
