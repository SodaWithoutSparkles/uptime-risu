package engine

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// TestOldGenerationCheckCompletingAfterReloadIsNotRestored covers D12.2, the
// per-result generation.
//
// A check admitted under generation 1 completes after a reload bumped the
// generation to 2, in the reload's own wall second. Its result id is above the
// boundary watermark and its truncated at equals the boundary instant, so both
// of the D11.2 compatibility bounds accept it. Only the generation it was
// admitted under proves it belongs to the previous configuration: a restart must
// not count it, but the genuine gen-2 failure recorded after the reload must
// survive, so one more new-target failure is what reaches threshold 2.
func TestOldGenerationCheckCompletingAfterReloadIsNotRestored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg1 := writeConfig(t, phase10BootYAML("http://127.0.0.1:1/health", "    failure_threshold: 2"))
	eng1, err := New(cfg1, db1, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	m := eng1.monitors["web"]
	if got := executionGeneration(eng1); got != 1 {
		t.Fatalf("config generation after boot = %d, want 1", got)
	}

	// Prime UP so a failure below the threshold is held by hysteresis instead of
	// resolving the first observation directly (§5.4.4).
	if _, err := eng1.applyOutcome(ctx, m, m.cfg, base, check.Outcome{
		OK: true, Class: model.ResultOK, Latency: time.Millisecond,
	}); err != nil {
		t.Fatalf("initial success: %v", err)
	}
	if got := m.ms.State; got != model.StateUp {
		t.Fatalf("state after the success = %s, want UP", got)
	}

	// The old check is in flight when the reload lands: startDue admits it under
	// generation 1 and stamps the run, and the running flag is what a reload
	// leaves alone.
	oldCfg := m.cfg
	eng1.mu.Lock()
	m.running = true
	eng1.mu.Unlock()

	// The semantic reload happens in the same wall second, so only the
	// generation — not the timestamp or the watermark — can separate the old
	// check's result from the new configuration's evidence.
	cfg2 := writeConfig(t, phase10BootYAML("http://127.0.0.1:1/health-v2", "    failure_threshold: 2"))
	applied, err := eng1.Reconfigure(ctx, cfg2)
	if err != nil || !applied {
		t.Fatalf("Reconfigure = (%t, %v), want applied", applied, err)
	}
	if eng1.configGeneration != 2 {
		t.Fatalf("config generation after the reload = %d, want 2", eng1.configGeneration)
	}

	// The old check completes: its row is history, its state is not adopted. The
	// generation it was admitted under travels with it, as startDue would pass
	// it.
	if _, err := eng1.applyOutcomeWithGeneration(ctx, m, oldCfg, base, check.Outcome{
		OK: false, Class: model.ResultAssertionFailed, Latency: time.Millisecond, Err: "old target",
	}, 1); err != nil {
		t.Fatalf("old check outcome: %v", err)
	}
	if got := m.ms.ConsecutiveFail; got != 0 {
		t.Fatalf("ConsecutiveFail after the discarded old check = %d, want 0", got)
	}
	// The repro's whole point: the rejected row is above the boundary watermark
	// and sits in the boundary second, so both D11.2 bounds accept it.
	if got := queryInt(t, db1,
		`SELECT COUNT(*) FROM results WHERE monitor_id = 'web' AND config_generation = 1 AND id > ? AND at = ?`,
		eng1.generationResultID, store.FormatTime(base)); got != 1 {
		t.Fatalf("old-check rows above the watermark in the boundary second = %d, want 1", got)
	}

	// A failure against the new configuration, recorded in the same second.
	if _, err := eng1.applyOutcome(ctx, m, m.cfg, base, check.Outcome{
		OK: false, Class: model.ResultAssertionFailed, Latency: time.Millisecond, Err: "new target",
	}); err != nil {
		t.Fatalf("post-reload failure: %v", err)
	}
	if got := m.ms.ConsecutiveFail; got != 1 {
		t.Fatalf("ConsecutiveFail after the post-reload failure = %d, want 1", got)
	}

	wantGens := []int64{1, 1, 2}
	gens := resultGenerations(t, db1, "web")
	if len(gens) != len(wantGens) {
		t.Fatalf("result generations = %v, want %v", gens, wantGens)
	}
	for i := range wantGens {
		if gens[i] != wantGens[i] {
			t.Fatalf("result generations = %v, want %v", gens, wantGens)
		}
	}

	// Restart: the boundary is unchanged, so the old check's row passes the
	// timestamp and id bounds and only its generation excludes it.
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}
	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	eng2, err := New(cfg2, db2, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}
	if eng2.configGeneration != 2 {
		t.Fatalf("config generation after restart = %d, want 2", eng2.configGeneration)
	}
	got := eng2.monitors["web"].ms
	if got.State != model.StateUp {
		t.Fatalf("restored state = %q, want UP: the rejected failure must not reach the threshold", got.State)
	}
	if got.ConsecutiveFail != 1 {
		t.Fatalf("restored ConsecutiveFail = %d, want 1 (only the gen-2 failure)", got.ConsecutiveFail)
	}

	// One more new-target failure is the second gen-2 failure: now it is DOWN.
	if _, err := eng2.applyOutcome(ctx, eng2.monitors["web"], eng2.monitors["web"].cfg, base.Add(time.Second),
		check.Outcome{OK: false, Class: model.ResultAssertionFailed, Latency: time.Millisecond, Err: "new target"}); err != nil {
		t.Fatalf("second post-reload failure: %v", err)
	}
	if got := eng2.monitors["web"].ms.State; got != model.StateDown {
		t.Errorf("state after the second gen-2 failure = %s, want DOWN", got)
	}
}

// TestPushHeartbeatRecordsCurrentGeneration covers the push half of D12.2: a
// heartbeat has no scheduler admission, so it is judged against the
// configuration in force and its result carries that generation — including
// after a reload bumped it.
func TestPushHeartbeatRecordsCurrentGeneration(t *testing.T) {
	eng := newSweepHarness(t, pushYAML("30s", "    failure_threshold: 2"))
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	if accepted, err := eng.RecordPush(ctx, "beat", true, nil, clk.Now()); err != nil || !accepted {
		t.Fatalf("RecordPush before the reload = (%t, %v), want accepted", accepted, err)
	}

	clk.Advance(10 * time.Second)
	applied, err := eng.Reconfigure(ctx, writeConfig(t, pushYAML("30s", "    failure_threshold: 3")))
	if err != nil || !applied {
		t.Fatalf("Reconfigure = (%t, %v), want applied", applied, err)
	}
	if eng.configGeneration != 2 {
		t.Fatalf("config generation after the reload = %d, want 2", eng.configGeneration)
	}

	if accepted, err := eng.RecordPush(ctx, "beat", false, nil, clk.Now()); err != nil || !accepted {
		t.Fatalf("RecordPush after the reload = (%t, %v), want accepted", accepted, err)
	}

	gens := resultGenerations(t, eng.st, "beat")
	if len(gens) != 2 || gens[0] != 1 || gens[1] != 2 {
		t.Errorf("result generations = %v, want [1 2]", gens)
	}
}

// TestRemovedRunLateResultKeepsAdmissionGeneration covers the blocker D12.2's
// first cut left open: a removed run keeps its configuration pointer, so
// "m.cfg == cfg" cannot mean "the observation belongs to the configuration now
// in force". The generation captured at admission must travel with the check.
//
// The whole sequence is in ONE wall second, so the compatibility bounds cannot
// help: the late row is written after the re-add's boundary, giving it an id
// above the boundary watermark and an at equal to the boundary instant. Only its
// stored config_generation keeps it out of the re-added monitor's restored
// hysteresis counters.
func TestRemovedRunLateResultKeepsAdmissionGeneration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	withWeb := writeConfig(t, phase12MonitorsYAML(true))
	eng1, err := New(withWeb, db1, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	m := eng1.monitors["web"]
	oldCfg := m.cfg
	if got := executionGeneration(eng1); got != 1 {
		t.Fatalf("config generation after boot = %d, want 1", got)
	}

	// The run holds UP under generation 1, so a restored failure streak would be
	// visible as a counter rather than as a state.
	if _, err := eng1.applyOutcome(ctx, m, m.cfg, base, check.Outcome{
		OK: true, Class: model.ResultOK, Latency: time.Millisecond,
	}); err != nil {
		t.Fatalf("initial success: %v", err)
	}
	if got := m.ms.State; got != model.StateUp {
		t.Fatalf("state after the success = %s, want UP", got)
	}

	// The check is in flight with generation 1 captured, as startDue does.
	admitted := executionGeneration(eng1)
	eng1.mu.Lock()
	m.running = true
	eng1.mu.Unlock()

	// The reload removes the monitor: generation 2. The run object stays with the
	// old configuration pointer, which is exactly the shape that used to look
	// "current".
	applied, err := eng1.Reconfigure(ctx, writeConfig(t, phase12MonitorsYAML(false)))
	if err != nil || !applied {
		t.Fatalf("Reconfigure (remove) = (%t, %v), want applied", applied, err)
	}
	if eng1.configGeneration != 2 {
		t.Fatalf("config generation after the removal = %d, want 2", eng1.configGeneration)
	}

	// Re-add the monitor: generation 3, boundary stamped before the late row is
	// written.
	applied, err = eng1.Reconfigure(ctx, writeConfig(t, phase12MonitorsYAML(true)))
	if err != nil || !applied {
		t.Fatalf("Reconfigure (re-add) = (%t, %v), want applied", applied, err)
	}
	if eng1.configGeneration != 3 {
		t.Fatalf("config generation after the re-add = %d, want 3", eng1.configGeneration)
	}
	if got := m.cfg; got != oldCfg {
		t.Fatal("the removed run's configuration pointer changed; this test no longer covers the blocker")
	}

	// The old check completes against the configuration it started with.
	recorded, err := eng1.applyOutcomeWithGeneration(ctx, m, oldCfg, base, check.Outcome{
		OK: false, Class: model.ResultAssertionFailed, Latency: time.Millisecond, Err: "old target",
	}, admitted)
	if err != nil {
		t.Fatalf("old check outcome: %v", err)
	}
	if recorded {
		t.Fatal("the removed monitor's outcome was adopted")
	}
	if got := resultGenerations(t, db1, "web"); len(got) != 2 || got[0] != 1 || got[1] != 1 {
		t.Fatalf("result generations = %v, want [1 1]", got)
	}

	// The late row sits above the re-add's watermark, in its wall second: both
	// compatibility bounds accept it, so the generation is the only exclusion.
	if got := queryInt(t, db1,
		`SELECT COUNT(*) FROM results WHERE monitor_id = 'web' AND config_generation = 1 AND id > ? AND at = ?`,
		eng1.generationResultID, store.FormatTime(base)); got != 1 {
		t.Fatalf("old-check rows above the re-add watermark in its second = %d, want 1", got)
	}

	// Restart under the re-added configuration: no bump, so the generation-3
	// boundary and watermark survive exactly as the re-add left them.
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}
	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	eng2, err := New(writeConfig(t, phase12MonitorsYAML(true)), db2, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}
	if eng2.configGeneration != 3 {
		t.Fatalf("config generation after restart = %d, want 3", eng2.configGeneration)
	}
	got := eng2.monitors["web"].ms
	if got.State != model.StateUp {
		t.Fatalf("restored state = %q, want the persisted UP", got.State)
	}
	if got.ConsecutiveFail != 0 {
		t.Errorf("restored ConsecutiveFail = %d, want 0: the removed run's late result is not gen-3 evidence", got.ConsecutiveFail)
	}
}

// TestPushHeartbeatJudgedBeforeReloadKeepsGeneration covers the push half of the
// blocker: RecordPush captures the generation under e.mu together with the
// configuration it judges the heartbeat against, so a reload landing before the
// outcome is applied cannot relabel the row.
//
// The window reproduced here is the one RecordPush documents: the guard reads the
// monitor and its configuration, and a reload may land before the apply path
// runs. The reload REMOVES the monitor, so the run's configuration pointer still
// equals the captured one — the shape the old fallback mistook for "current".
func TestPushHeartbeatJudgedBeforeReloadKeepsGeneration(t *testing.T) {
	eng := newSweepHarness(t, phase12PushYAML(true))
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	// The ingest capture, under the same lock RecordPush holds.
	eng.mu.Lock()
	m := eng.monitors["beat"]
	cfg := m.cfg
	judgedGeneration := eng.configGeneration
	eng.mu.Unlock()
	if judgedGeneration != 1 {
		t.Fatalf("generation at ingest = %d, want 1", judgedGeneration)
	}

	// A semantic reload removes the monitor between judgment and apply.
	applied, err := eng.Reconfigure(ctx, writeConfig(t, phase12PushYAML(false)))
	if err != nil || !applied {
		t.Fatalf("Reconfigure = (%t, %v), want applied", applied, err)
	}
	if eng.configGeneration != 2 {
		t.Fatalf("config generation after the reload = %d, want 2", eng.configGeneration)
	}
	if m.cfg != cfg {
		t.Fatal("the removed run's configuration pointer changed; this test no longer covers the blocker")
	}

	if _, err := eng.applyOutcomeWithGeneration(ctx, m, cfg, clk.Now(), check.Outcome{
		OK: false, Class: model.ResultAssertionFailed, Latency: 0, Err: "",
	}, judgedGeneration); err != nil {
		t.Fatalf("apply the judged heartbeat: %v", err)
	}

	gens := resultGenerations(t, eng.st, "beat")
	if len(gens) != 1 || gens[0] != 1 {
		t.Errorf("result generations = %v, want [1]: the heartbeat was judged against gen 1", gens)
	}
}

// resultGenerations returns the config_generation of a monitor's result rows in
// insertion order.
func resultGenerations(t *testing.T, db *store.DB, monitorID string) []int64 {
	t.Helper()
	rows, err := db.ReadDB().Query(
		`SELECT config_generation FROM results WHERE monitor_id = ? ORDER BY id`, monitorID)
	if err != nil {
		t.Fatalf("read result generations: %v", err)
	}
	defer rows.Close()

	out := make([]int64, 0)
	for rows.Next() {
		var gen int64
		if err := rows.Scan(&gen); err != nil {
			t.Fatalf("scan result generation: %v", err)
		}
		out = append(out, gen)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate result generations: %v", err)
	}
	return out
}

// phase12MonitorsYAML is a two-monitor fixture. withWeb=false removes the `web`
// monitor, so a reload can remove it and a later reload can re-add it under a
// new generation. `keep` is only there so the configuration stays valid with the
// monitor absent.
func phase12MonitorsYAML(withWeb bool) string {
	web := ""
	if withWeb {
		web = `
  - id: web
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    failure_threshold: 2
`
	}
	return `
risu:
  name: engine-test

defaults:
  interval: 10s
  timeout: 5s

monitors:
  - id: keep
    type: http
    url: http://127.0.0.1:1/keep
    allow_private: true
` + web
}

// phase12PushYAML is a two-monitor fixture with an optional push monitor, so a
// reload can remove the push monitor between a heartbeat's judgment and its
// apply.
func phase12PushYAML(withBeat bool) string {
	beat := ""
	if withBeat {
		beat = `
  - id: beat
    type: push
    max_age: 30s
    push:
      token: ` + pushToken + `
`
	}
	return `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: keep
    type: http
    url: http://127.0.0.1:1/keep
    allow_private: true
` + beat
}
