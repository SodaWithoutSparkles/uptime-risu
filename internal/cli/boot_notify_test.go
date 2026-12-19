package cli

// Real-daemon regression for boot-aged transitions (phase 5 diagnostic).
//
// The engine ages persisted observations inside engine.New, before the daemon
// runtime starts. The incident manager is therefore handed to the engine at
// construction (engine.WithTransitionSink). This test proves the whole path
// through a restart:
//
//  1. run 1 persists a push monitor's UP observation and stops before it ages;
//  2. run 2 starts with the observation past max_age and must, before it serves
//     the first snapshot, open a DOWN/deadline incident and queue its
//     notification job;
//  3. the dispatcher started after boot delivers that job;
//  4. a later heartbeat resolves the incident and delivers the resolved event.
//
// Step 4 also covers the runtime's sink swap: Start replaces the boot sink with
// the manager for the dispatcher generation, and the recovery must still resolve
// the incident the boot sink opened.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite" // the "sqlite" driver p7OpenReadOnly opens with
)

const (
	bootNotifyAdminToken = "boot-notify-admin-token-0123456789ab"
	bootNotifyPushToken  = "boot-notify-push-token-0123456789abcdef"
)

// bootNotifyHook records every delivered webhook body.
type bootNotifyHook struct {
	mu     sync.Mutex
	bodies []string
}

func (h *bootNotifyHook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	h.mu.Lock()
	h.bodies = append(h.bodies, string(body))
	h.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (h *bootNotifyHook) snapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.bodies...)
}

// events returns the decoded "event" of every delivered body, oldest first.
func (h *bootNotifyHook) events() []string {
	var out []string
	for _, body := range h.snapshot() {
		var payload struct {
			Event string `json:"event"`
			Cause string `json:"cause"`
		}
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			out = append(out, "invalid:"+body)
			continue
		}
		out = append(out, payload.Event)
	}
	return out
}

func bootNotifyCount(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

// bootNotifyMonitorState returns one monitor's state from the daemon snapshot,
// or "" when the snapshot is not available yet.
func bootNotifyMonitorState(addr, id string) string {
	req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/api/v1/state", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "Bearer "+bootNotifyAdminToken)
	resp, err := p7HTTPClient().Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var doc struct {
		Monitors []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"monitors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return ""
	}
	for _, m := range doc.Monitors {
		if m.ID == id {
			return m.State
		}
	}
	return ""
}

func bootNotifyPush(t *testing.T, addr string) {
	t.Helper()
	resp, err := p7HTTPClient().Get("http://" + addr + "/api/v1/push/beat?auth=" + bootNotifyPushToken)
	if err != nil {
		t.Fatalf("push heartbeat: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("push heartbeat = %d, want 200", resp.StatusCode)
	}
}

func TestBootAgedPushDeadlineOpensIncidentAndNotifies(t *testing.T) {
	hook := &bootNotifyHook{}
	hookServer := httptest.NewServer(hook)
	defer hookServer.Close()

	bin := p7BuildDaemon(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "risu.yaml")
	dataDir := filepath.Join(dir, "state")
	listen := p7FreePort(t)

	cfgText := fmt.Sprintf(`risu:
  name: boot-notify
  listen: 127.0.0.1:0

defaults:
  interval: 1h
  timeout: 2s
  max_age: 4s

monitors:
  - id: beat
    type: push
    interval: 1s
    max_age: 4s
    push:
      token: %s

notifications:
  coalesce_window: 1ms
  destinations:
    - id: hook
      type: webhook
      url: %s
      allow_private: true

access:
  tokens:
    - name: admin
      role: admin
      token: %s
`, bootNotifyPushToken, hookServer.URL, bootNotifyAdminToken)
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}

	// --- Run 1: persist UP, then stop before the observation ages. -----------
	d := p7StartDaemon(t, bin, cfgPath, dataDir, listen)
	bootNotifyPush(t, d.addr)
	d.poll(t, "monitor beat to reach UP", 10*time.Second, func() bool {
		return bootNotifyMonitorState(d.addr, "beat") == "UP"
	})
	d.stop(t)

	db := p7OpenReadOnly(t, filepath.Join(dataDir, DatabaseFile))
	if n := bootNotifyCount(t, db, `SELECT COUNT(*) FROM transitions WHERE to_state = 'DOWN'`); n != 0 {
		t.Fatalf("run 1 wrote %d DOWN transitions; the observation aged at runtime, invalidating the setup", n)
	}
	if n := bootNotifyCount(t, db, `SELECT COUNT(*) FROM incidents`); n != 0 {
		t.Fatalf("run 1 has %d incidents, want 0", n)
	}

	// Age the observation while the daemon is stopped.
	time.Sleep(5 * time.Second)

	// --- Run 2: boot aging must open the incident before the API is served. --
	d2 := p7StartDaemon(t, bin, cfgPath, dataDir, listen)

	// waitForAddress returned, so risud's Start ran; boot ran before that.
	// The incident and its job must already be durable.
	if n := bootNotifyCount(t, db, `SELECT COUNT(*) FROM incidents`); n != 1 {
		t.Fatalf("incidents after restart = %d, want 1 opened at boot", n)
	}
	if n := bootNotifyCount(t, db,
		`SELECT COUNT(*) FROM incidents WHERE resource_kind = 'monitor' AND resource_id = 'beat'
		   AND cause = 'deadline' AND resolved_at IS NULL`); n != 1 {
		t.Fatalf("open DOWN/deadline incident for beat = %d, want 1", n)
	}
	if n := bootNotifyCount(t, db,
		`SELECT COUNT(*) FROM notification_jobs WHERE event = 'opened'`); n != 1 {
		t.Fatalf("opened notification jobs = %d, want 1 queued at boot", n)
	}
	if got := bootNotifyMonitorState(d2.addr, "beat"); got != "DOWN" {
		t.Fatalf("snapshot beat = %q, want DOWN", got)
	}

	// The dispatcher starts after boot, so the job is queued but not necessarily
	// delivered yet; it must drain without another transition.
	d2.poll(t, "the boot-queued notification to be delivered", 10*time.Second, func() bool {
		return bootNotifyCount(t, db,
			`SELECT COUNT(*) FROM notification_jobs
			  WHERE event = 'opened' AND state = 'delivered'`) == 1
	})
	d2.poll(t, "the opened webhook delivery", 10*time.Second, func() bool {
		return len(hook.events()) == 1
	})
	if events := hook.events(); len(events) != 1 || events[0] != "opened" {
		t.Fatalf("delivered events = %v, want [opened]", events)
	}
	if bodies := hook.snapshot(); len(bodies) != 1 ||
		!containsAll(bodies[0], `"kind":"monitor"`, `"id":"beat"`, `"cause":"deadline"`, `"new_state":"DOWN"`) {
		t.Errorf("opened payload = %v, want monitor beat DOWN cause deadline", bodies)
	}

	// --- Recovery: a heartbeat resolves the incident the boot sink opened. ---
	bootNotifyPush(t, d2.addr)
	d2.poll(t, "monitor beat to recover to UP", 10*time.Second, func() bool {
		return bootNotifyMonitorState(d2.addr, "beat") == "UP"
	})
	d2.poll(t, "the incident to be resolved", 10*time.Second, func() bool {
		return bootNotifyCount(t, db,
			`SELECT COUNT(*) FROM incidents WHERE resolved_at IS NOT NULL`) == 1
	})
	d2.poll(t, "the resolved notification to be delivered", 10*time.Second, func() bool {
		return bootNotifyCount(t, db,
			`SELECT COUNT(*) FROM notification_jobs
			  WHERE event = 'resolved' AND state = 'delivered'`) == 1 &&
			len(hook.events()) == 2
	})
	if events := hook.events(); len(events) != 2 || events[0] != "opened" || events[1] != "resolved" {
		t.Fatalf("delivered events = %v, want [opened resolved] from one incident", events)
	}
	// Both events belong to the same incident: the recovery crossed the sink
	// swap from the boot manager to the dispatcher-generation manager and
	// resolved the row the boot manager opened.
	var openedID, resolvedID int64
	if err := db.QueryRow(
		`SELECT id FROM incidents ORDER BY id LIMIT 1`).Scan(&openedID); err != nil {
		t.Fatalf("read incident id: %v", err)
	}
	if err := db.QueryRow(
		`SELECT incident_id FROM notification_jobs WHERE event = 'resolved'`).Scan(&resolvedID); err != nil {
		t.Fatalf("read resolved job incident id: %v", err)
	}
	if resolvedID != openedID {
		t.Errorf("resolved job incident = %d, want the boot incident %d", resolvedID, openedID)
	}
	if n := bootNotifyCount(t, db, `SELECT COUNT(*) FROM incidents`); n != 1 {
		t.Errorf("incidents after recovery = %d, want 1 (the boot incident, now resolved)", n)
	}
	if n := bootNotifyCount(t, db, `SELECT COUNT(*) FROM notification_jobs`); n != 2 {
		t.Errorf("notification jobs = %d, want exactly 2 (opened and resolved), no duplicates", n)
	}

	d2.stop(t)
}

// containsAll reports whether s contains every substring.
func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}
