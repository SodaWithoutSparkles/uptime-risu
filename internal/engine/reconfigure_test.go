package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// newReconfigureEngine builds an engine without starting Run, so a test drives
// reloads and outcomes deterministically. The fake clock is the package's base
// instant.
func newReconfigureEngine(t *testing.T, yaml string) (*Engine, *store.DB, *clock.Fake, *bus.Bus) {
	t.Helper()
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	b := bus.New()
	eng, err := New(writeConfig(t, yaml), db, b, clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng, db, clk, b
}

// reconfigureApply drives one synthetic result through the real apply path.
func reconfigureApply(t *testing.T, eng *Engine, m *monitorRun, at time.Time, ok bool) {
	t.Helper()
	class := model.ResultAssertionFailed
	if ok {
		class = model.ResultOK
	}
	eng.applyOutcome(context.Background(), m, m.cfg, at, check.Outcome{
		OK: ok, Class: class, Latency: 5 * time.Millisecond,
	})
}

// executionGeneration returns the configuration generation in force: the value
// startDue captures when it admits a check (D12.2). Tests that drive runCheck
// directly pass it so the simulated execution is attributed like a scheduled
// one.
func executionGeneration(eng *Engine) int64 {
	eng.mu.Lock()
	defer eng.mu.Unlock()
	return eng.configGeneration
}

func reconfigureAssertState(t *testing.T, db *store.DB, wantGen int64) {
	t.Helper()
	gen, _, has, err := db.ConfigState(context.Background())
	if err != nil {
		t.Fatalf("ConfigState: %v", err)
	}
	if gen != wantGen {
		t.Errorf("stored config_generation = %d, want %d", gen, wantGen)
	}
	if !has {
		t.Errorf("stored config fingerprint is absent, want present")
	}
}

func webOnlyYAML() string {
	return `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
`
}

func webGroupYAML(members string) string {
	return webOnlyYAML() + `
groups:
  - id: edge
    policy: all
    members: [` + members + `]
`
}

func webAndAPIYAML(edgeMembers string) string {
	return `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
  - id: api
    name: api
    type: http
    url: http://127.0.0.1:1/
    allow_private: true

groups:
  - id: edge
    policy: all
    members: [` + edgeMembers + `]
`
}

// TestReconfigureNoOpChangesNothing is the idempotence half of D-REL: an
// identical configuration is accepted by the loader but must not bump the
// generation, touch a transition or replace the running configuration.
func TestReconfigureNoOpChangesNothing(t *testing.T) {
	eng, db, _, _ := newReconfigureEngine(t, webGroupYAML("web"))
	before := eng.cfg
	genBefore := eng.configGeneration

	applied, err := eng.Reconfigure(context.Background(), writeConfig(t, webGroupYAML("web")))
	if err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if applied {
		t.Error("Reconfigure applied an identical configuration, want a no-op")
	}
	if eng.cfg != before {
		t.Error("Reconfigure replaced e.cfg on a no-op")
	}
	if eng.configGeneration != genBefore {
		t.Errorf("config_generation = %d, want %d", eng.configGeneration, genBefore)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM transitions`); n != 0 {
		t.Errorf("transitions = %d, want 0", n)
	}
	reconfigureAssertState(t, db, genBefore)
}

// TestReconfigureNoOpRefreshesWarnings covers the one thing a no-op reload can
// still change: environmental warnings are not part of either fingerprint, so a
// reload that found the same configuration must still serve the diagnostics the
// most recent load produced. The configuration pointer and generation stay put.
func TestReconfigureNoOpRefreshesWarnings(t *testing.T) {
	eng, db, _, _ := newReconfigureEngine(t, webGroupYAML("web"))
	before := eng.cfg
	genBefore := eng.configGeneration

	next := writeConfig(t, webGroupYAML("web"))
	next.Warnings = []config.Diagnostic{
		{
			ID:       config.WarnExecMissingDependency,
			Severity: config.SeverityWarning,
			Path:     "monitors[0]",
			Message:  "not found in PATH: /opt/risu/checks/nag.sh",
		},
	}

	applied, err := eng.Reconfigure(context.Background(), next)
	if err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if applied {
		t.Error("Reconfigure applied an identical configuration, want a no-op")
	}
	if eng.cfg != before {
		t.Error("Reconfigure replaced e.cfg on a no-op")
	}
	if eng.configGeneration != genBefore {
		t.Errorf("config_generation = %d, want %d", eng.configGeneration, genBefore)
	}
	warnings := eng.Warnings()
	if len(warnings) != 1 || warnings[0].ID != config.WarnExecMissingDependency {
		t.Fatalf("Warnings() = %v, want the incoming exec.missing_dependency", warnings)
	}
	// The engine owns its copy: mutating the caller's slice after the reload
	// must not change what the route serves.
	next.Warnings[0].ID = "caller-mutated"
	if got := eng.Warnings(); got[0].ID != config.WarnExecMissingDependency {
		t.Errorf("Warnings() aliases the caller's slice: id = %q", got[0].ID)
	}
	if n := queryInt(t, db, `SELECT COUNT(*) FROM transitions`); n != 0 {
		t.Errorf("transitions = %d, want 0", n)
	}
	reconfigureAssertState(t, db, genBefore)
}

// TestReconfigureNameOnlyChangeAppliesWithoutBump covers a cosmetic reload: the
// name is part of the presented configuration even though it changes nothing
// about a check, so it must apply — but it must not bump config_generation,
// because no transition or interval depends on it (§6.6, D-REL).
func TestReconfigureNameOnlyChangeAppliesWithoutBump(t *testing.T) {
	eng, db, _, _ := newReconfigureEngine(t, webGroupYAML("web"))
	fingerprintBefore := eng.configFingerprint

	renamed := `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web-renamed
    type: http
    url: http://127.0.0.1:1/
    allow_private: true

groups:
  - id: edge
    policy: all
    members: [web]
`
	applied, err := eng.Reconfigure(context.Background(), writeConfig(t, renamed))
	if err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if !applied {
		t.Fatal("a name-only reload was treated as a no-op, want applied")
	}
	if eng.configGeneration != 1 {
		t.Errorf("config_generation = %d, want 1 (a rename is presentation only)", eng.configGeneration)
	}
	reconfigureAssertState(t, db, 1)
	if eng.configFingerprint != fingerprintBefore {
		t.Errorf("semantic fingerprint = %s, want %s (unchanged by a rename)", eng.configFingerprint, fingerprintBefore)
	}
	if gen, fingerprint, has, err := db.ConfigState(context.Background()); err != nil {
		t.Fatalf("ConfigState: %v", err)
	} else if gen != 1 || !has || fingerprint != fingerprintBefore {
		t.Errorf("stored state = (%d, %q, %t), want (1, %q, true): a presentation reload must not rewrite it",
			gen, fingerprint, has, fingerprintBefore)
	}

	snap, err := eng.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if view := monitorView(t, snap, "web"); view.Name != "web-renamed" {
		t.Errorf("snapshot name = %q, want the renamed monitor", view.Name)
	}
}

// TestReconfigurePublishedOnlyChangeAppliesWithoutBump covers the other
// presentation-only field: toggling published changes the public view (§12.1)
// and must apply, but it is not semantics.
func TestReconfigurePublishedOnlyChangeAppliesWithoutBump(t *testing.T) {
	eng, db, _, _ := newReconfigureEngine(t, webGroupYAML("web"))
	published := `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    published: true

groups:
  - id: edge
    policy: all
    published: true
    members: [web]
`
	applied, err := eng.Reconfigure(context.Background(), writeConfig(t, published))
	if err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if !applied {
		t.Fatal("a published-only reload was treated as a no-op, want applied")
	}
	if eng.configGeneration != 1 {
		t.Errorf("config_generation = %d, want 1 (published is presentation only)", eng.configGeneration)
	}
	reconfigureAssertState(t, db, 1)

	snap, err := eng.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if view := monitorView(t, snap, "web"); !view.Published {
		t.Error("snapshot monitor is not published; the new configuration was not applied")
	}
	if view := groupView(t, snap, "edge"); !view.Published {
		t.Error("snapshot group is not published; the new configuration was not applied")
	}
}

// TestReconfigureAllowPrivateFlipsGeneration is the regression for the
// allow_private fingerprint omission: a reload that flips only this key changes
// whether the check may reach its target, so it must bump the generation and
// apply the new value rather than being judged presentation-only.
func TestReconfigureAllowPrivateFlipsGeneration(t *testing.T) {
	allowPrivateYAML := func(allow bool) string {
		return `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: ` + strconv.FormatBool(allow) + `
`
	}

	eng, db, _, _ := newReconfigureEngine(t, allowPrivateYAML(false))
	genBefore := eng.configGeneration
	if eng.monitors["web"].cfg.AllowPrivate {
		t.Fatal("fixture started with AllowPrivate true, want false")
	}

	applied, err := eng.Reconfigure(context.Background(), writeConfig(t, allowPrivateYAML(true)))
	if err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if !applied {
		t.Fatal("an allow_private-only reload was treated as a no-op, want applied")
	}
	if got := eng.configGeneration; got != genBefore+1 {
		t.Errorf("config_generation = %d, want %d (allow_private is semantic)", got, genBefore+1)
	}
	reconfigureAssertState(t, db, genBefore+1)
	if !eng.monitors["web"].cfg.AllowPrivate {
		t.Error("applied monitor still has AllowPrivate false; the new value was not applied")
	}
}

// TestReconfigureSemanticChangeBumpsGeneration covers the fields the reviewer
// called out: a URL change and a threshold-only change both alter evaluation,
// so each bumps exactly once.
func TestReconfigureSemanticChangeBumpsGeneration(t *testing.T) {
	variants := map[string]string{
		"url": `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:2/
    allow_private: true
`,
		"failure threshold": `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    failure_threshold: 3
`,
	}
	for name, yaml := range variants {
		t.Run(name, func(t *testing.T) {
			eng, db, _, _ := newReconfigureEngine(t, webOnlyYAML())
			applied, err := eng.Reconfigure(context.Background(), writeConfig(t, yaml))
			if err != nil {
				t.Fatalf("Reconfigure: %v", err)
			}
			if !applied {
				t.Fatal("semantic change was treated as a no-op")
			}
			if eng.configGeneration != 2 {
				t.Errorf("config_generation = %d, want 2", eng.configGeneration)
			}
			reconfigureAssertState(t, db, 2)
			if gen, stored, has, err := db.ConfigState(context.Background()); err != nil {
				t.Fatalf("ConfigState: %v", err)
			} else if gen != 2 || !has || stored != eng.configFingerprint {
				t.Errorf("stored state = (%d, %q, %t), want (2, %q, true)", gen, stored, has, eng.configFingerprint)
			}
		})
	}
}

// TestReconfigureAddsMonitorDueImmediately covers a new monitor and the group
// pass that follows: the monitor is due now, and the group adopts the verdict
// its new member implies with exactly one transition.
func TestReconfigureAddsMonitorDueImmediately(t *testing.T) {
	eng, db, clk, _ := newReconfigureEngine(t, webGroupYAML("web"))
	reconfigureApply(t, eng, eng.monitors["web"], base, true)
	if got := eng.groups["edge"].state; got != model.StateUp {
		t.Fatalf("group state before reload = %s, want UP", got)
	}
	groupTransitionsBefore := len(transitionsOf(t, db, model.KindGroup, "edge"))

	applied, err := eng.Reconfigure(context.Background(), writeConfig(t, webAndAPIYAML("web, api")))
	if err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if !applied {
		t.Fatal("Reconfigure reported a no-op, want applied")
	}

	api := eng.monitors["api"]
	if api == nil {
		t.Fatal("new monitor api is not in the runtime map")
	}
	if !api.next.Equal(clk.Now()) || !api.firstDue {
		t.Errorf("new monitor scheduling = next %s firstDue %t, want due now and first", api.next, api.firstDue)
	}
	found := false
	for _, id := range eng.monitorOrder {
		if id == "api" {
			found = true
		}
	}
	if !found {
		t.Errorf("monitorOrder = %v, want api", eng.monitorOrder)
	}

	// ALL over UP(web) and UNKNOWN(api) is UNKNOWN (§6.2).
	if got := eng.groups["edge"].state; got != model.StateUnknown {
		t.Errorf("group state after reload = %s, want UNKNOWN", got)
	}
	rows := transitionsOf(t, db, model.KindGroup, "edge")
	if len(rows) != groupTransitionsBefore+1 {
		t.Fatalf("group transitions = %d, want %d (one change)", len(rows), groupTransitionsBefore+1)
	}
	last := rows[len(rows)-1]
	if last.cause != string(model.CauseReload) || last.to != string(model.StateUnknown) || last.generation != 2 {
		t.Errorf("reload group transition = %+v, want cause reload, to UNKNOWN, generation 2", last)
	}
	if eng.configGeneration != 2 {
		t.Errorf("config_generation = %d, want 2", eng.configGeneration)
	}
	reconfigureAssertState(t, db, 2)
}

// TestReconfigureRemovesMonitor covers the removal semantics: the schedule no
// longer contains it, its group membership disappears, and an execution that
// was already in flight records a result but cannot resurrect it.
func TestReconfigureRemovesMonitor(t *testing.T) {
	eng, db, clk, b := newReconfigureEngine(t, webAndAPIYAML("web, api"))
	reconfigureApply(t, eng, eng.monitors["web"], base, true)
	reconfigureApply(t, eng, eng.monitors["api"], base, true)
	if got := eng.groups["edge"].state; got != model.StateUp {
		t.Fatalf("group state before reload = %s, want UP", got)
	}
	groupBefore := len(transitionsOf(t, db, model.KindGroup, "edge"))
	apiBefore := len(transitionsOf(t, db, model.KindMonitor, "api"))
	oldAPI := eng.monitors["api"]

	if _, err := eng.Reconfigure(context.Background(), writeConfig(t, webGroupYAML("web"))); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	if eng.monitors["api"] != nil {
		t.Error("removed monitor api is still in the runtime map")
	}
	for _, id := range eng.monitorOrder {
		if id == "api" {
			t.Errorf("monitorOrder = %v, want api removed", eng.monitorOrder)
		}
	}
	if got := eng.groups["edge"].members; len(got) != 1 || got[0].id != "web" {
		t.Errorf("group members = %+v, want only web", got)
	}
	if got := eng.groups["edge"].state; got != model.StateUp {
		t.Errorf("group state after removal = %s, want UP (unchanged)", got)
	}
	if rows := transitionsOf(t, db, model.KindGroup, "edge"); len(rows) != groupBefore {
		t.Errorf("group transitions = %d, want %d (no change)", len(rows), groupBefore)
	}

	// An in-flight execution of the removed monitor: the result row is kept,
	// no state change is adopted and nothing is published (D-REL).
	_, events, unsubscribe := b.Subscribe()
	defer unsubscribe()
	resultsBefore := queryInt(t, db, `SELECT COUNT(*) FROM results`)
	reconfigureApply(t, eng, oldAPI, clk.Now(), false)
	if got := oldAPI.ms.State; got != model.StateUp {
		t.Errorf("detached run state = %s, want its previous UP", got)
	}
	if rows := transitionsOf(t, db, model.KindMonitor, "api"); len(rows) != apiBefore {
		t.Errorf("removed monitor transitions = %d, want %d (no transition)", len(rows), apiBefore)
	}
	if got := queryInt(t, db, `SELECT COUNT(*) FROM results`); got != resultsBefore+1 {
		t.Errorf("results = %d, want %d (the completed check is kept)", got, resultsBefore+1)
	}
	select {
	case e := <-events:
		t.Errorf("published event %+v for a removed monitor, want none", e)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestReconfigureDisablesMonitorKeepsState pins §5.4.5 on the reload path: a
// disabled monitor stays configured and keeps its state but is unschedulable
// and excluded from its group.
func TestReconfigureDisablesMonitorKeepsState(t *testing.T) {
	eng, _, _, _ := newReconfigureEngine(t, webAndAPIYAML("web, api"))
	reconfigureApply(t, eng, eng.monitors["web"], base, true)
	reconfigureApply(t, eng, eng.monitors["api"], base, true)
	transitionsBefore := len(transitionsOf(t, eng.st, model.KindGroup, "edge"))

	disabled := `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
  - id: api
    name: api
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    enabled: false

groups:
  - id: edge
    policy: all
    members: [web, api]
`
	if _, err := eng.Reconfigure(context.Background(), writeConfig(t, disabled)); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}

	api := eng.monitors["api"]
	if api == nil {
		t.Fatal("disabled monitor is not in the runtime map")
	}
	if api.cfg.Enabled || api.schedulable() {
		t.Errorf("disabled monitor schedulable = %t, want false", api.schedulable())
	}
	if api.ms.State != model.StateUp {
		t.Errorf("disabled monitor state = %s, want its retained UP", api.ms.State)
	}
	if got := eng.groups["edge"].members; len(got) != 1 || got[0].id != "web" {
		t.Errorf("group members = %+v, want only web", got)
	}
	if got := eng.groups["edge"].state; got != model.StateUp {
		t.Errorf("group state = %s, want UP (disabled child excluded)", got)
	}
	if rows := transitionsOf(t, eng.st, model.KindGroup, "edge"); len(rows) != transitionsBefore {
		t.Errorf("group transitions = %d, want %d (no change)", len(rows), transitionsBefore)
	}

	snap, err := eng.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if view := monitorView(t, snap, "api"); view.State != model.StateExcluded {
		t.Errorf("snapshot state = %s, want EXCLUDED", view.State)
	}
}

// TestReconfigureReschedulesChangedInterval pins the scheduling rule: a changed
// cadence starts from the last observation, floored at now, and a timeout or
// max_age change reschedules the same way.
func TestReconfigureReschedulesChangedInterval(t *testing.T) {
	t.Run("interval", func(t *testing.T) {
		eng, _, clk, _ := newReconfigureEngine(t, webOnlyYAML())
		reconfigureApply(t, eng, eng.monitors["web"], base, true)

		clk.Advance(10 * time.Second)
		withInterval := `
risu:
  name: engine-test

defaults:
  interval: 60s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
`
		if _, err := eng.Reconfigure(context.Background(), writeConfig(t, withInterval)); err != nil {
			t.Fatalf("Reconfigure: %v", err)
		}
		if want := base.Add(60 * time.Second); !eng.monitors["web"].next.Equal(want) {
			t.Errorf("next_check_at = %s, want %s (last observation + new interval)", eng.monitors["web"].next, want)
		}

		shorter := `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
`
		if _, err := eng.Reconfigure(context.Background(), writeConfig(t, shorter)); err != nil {
			t.Fatalf("Reconfigure: %v", err)
		}
		if want := clk.Now(); !eng.monitors["web"].next.Equal(want) {
			t.Errorf("next_check_at = %s, want now %s (the interval elapsed)", eng.monitors["web"].next, want)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		eng, _, _, _ := newReconfigureEngine(t, webOnlyYAML())
		reconfigureApply(t, eng, eng.monitors["web"], base, true)
		before := eng.monitors["web"].next

		withTimeout := `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 9s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
`
		if _, err := eng.Reconfigure(context.Background(), writeConfig(t, withTimeout)); err != nil {
			t.Fatalf("Reconfigure: %v", err)
		}
		next := eng.monitors["web"].next
		if next.Equal(before) {
			t.Errorf("next_check_at = %s, want rescheduled after a timeout change", next)
		}
		if want := base.Add(30 * time.Second); !next.Equal(want) {
			t.Errorf("next_check_at = %s, want %s", next, want)
		}
	})
}

// TestReconfigureMembershipWritesOneTransitionPerChangedGroup covers the reload
// group pass: each changed group writes exactly one transition, and an
// unchanged group writes nothing.
func TestReconfigureMembershipWritesOneTransitionPerChangedGroup(t *testing.T) {
	initial := `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
  - id: api
    name: api
    type: http
    url: http://127.0.0.1:1/
    allow_private: true

groups:
  - id: edge
    policy: all
    members: [web]
  - id: other
    policy: all
    members: [web]
`
	joined := `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
  - id: api
    name: api
    type: http
    url: http://127.0.0.1:1/
    allow_private: true

groups:
  - id: edge
    policy: all
    members: [web, api]
  - id: other
    policy: all
    members: [web]
`
	eng, db, _, _ := newReconfigureEngine(t, initial)
	reconfigureApply(t, eng, eng.monitors["web"], base, true)
	reconfigureApply(t, eng, eng.monitors["api"], base, false)
	edgeBefore := len(transitionsOf(t, db, model.KindGroup, "edge"))
	otherBefore := len(transitionsOf(t, db, model.KindGroup, "other"))

	// Adding the DOWN api changes edge (UP → DOWN) and leaves other alone.
	if _, err := eng.Reconfigure(context.Background(), writeConfig(t, joined)); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	edgeRows := transitionsOf(t, db, model.KindGroup, "edge")
	if len(edgeRows) != edgeBefore+1 {
		t.Fatalf("edge transitions = %d, want exactly one new", len(edgeRows))
	}
	if last := edgeRows[len(edgeRows)-1]; last.cause != string(model.CauseReload) ||
		last.from.String != string(model.StateUp) || last.to != string(model.StateDown) {
		t.Errorf("edge reload transition = %+v, want UP → DOWN with cause reload", last)
	}
	if rows := transitionsOf(t, db, model.KindGroup, "other"); len(rows) != otherBefore {
		t.Errorf("other transitions = %d, want %d (membership unchanged)", len(rows), otherBefore)
	}

	// Removing api restores edge to UP: again exactly one transition.
	if _, err := eng.Reconfigure(context.Background(), writeConfig(t, initial)); err != nil {
		t.Fatalf("Reconfigure (revert): %v", err)
	}
	edgeRows = transitionsOf(t, db, model.KindGroup, "edge")
	if len(edgeRows) != edgeBefore+2 {
		t.Fatalf("edge transitions = %d, want two new", len(edgeRows))
	}
	if last := edgeRows[len(edgeRows)-1]; last.from.String != string(model.StateDown) || last.to != string(model.StateUp) {
		t.Errorf("edge revert transition = %+v, want DOWN → UP", last)
	}
	if rows := transitionsOf(t, db, model.KindGroup, "other"); len(rows) != otherBefore {
		t.Errorf("other transitions = %d, want %d after revert", len(rows), otherBefore)
	}
}

// TestReconfigureGenerationBumpsExactlyOnce covers the generation contract and
// the rejected-write path: an accepted change moves the counter once, a no-op
// never moves it, and a store failure leaves every piece of runtime state
// untouched.
func TestReconfigureGenerationBumpsExactlyOnce(t *testing.T) {
	eng, db, _, _ := newReconfigureEngine(t, webOnlyYAML())
	if eng.configGeneration != 1 {
		t.Fatalf("boot generation = %d, want 1", eng.configGeneration)
	}

	changed := writeConfig(t, webGroupYAML("web"))
	applied, err := eng.Reconfigure(context.Background(), changed)
	if err != nil || !applied {
		t.Fatalf("Reconfigure = (%t, %v), want (true, nil)", applied, err)
	}
	if eng.configGeneration != 2 {
		t.Errorf("config_generation = %d, want 2", eng.configGeneration)
	}
	reconfigureAssertState(t, db, 2)

	if applied, err := eng.Reconfigure(context.Background(), writeConfig(t, webGroupYAML("web"))); err != nil || applied {
		t.Fatalf("no-op Reconfigure = (%t, %v), want (false, nil)", applied, err)
	}
	if eng.configGeneration != 2 {
		t.Errorf("config_generation after no-op = %d, want 2", eng.configGeneration)
	}

	// Force the store write to fail: nothing may be mutated.
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	rejected := writeConfig(t, webAndAPIYAML("web, api"))
	applied, err = eng.Reconfigure(context.Background(), rejected)
	if err == nil {
		t.Fatal("Reconfigure with a closed store returned nil error")
	}
	if applied {
		t.Error("Reconfigure reported applied after a failed store write")
	}
	if eng.cfg != changed {
		t.Error("e.cfg was replaced although the store write failed")
	}
	if eng.configGeneration != 2 {
		t.Errorf("config_generation = %d, want 2 (unchanged)", eng.configGeneration)
	}
	if eng.monitors["api"] != nil {
		t.Error("monitor map was mutated although the store write failed")
	}
}

// TestBootBumpsGenerationWhenConfigurationChanged covers the restart half of
// D-REL: a process that starts under a different configuration bumps once, and
// a later restart under that same configuration does not bump again.
func TestBootBumpsGenerationWhenConfigurationChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	eng1, err := New(writeConfig(t, webOnlyYAML()), db1, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if eng1.configGeneration != 1 {
		t.Errorf("first boot generation = %d, want 1", eng1.configGeneration)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}

	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	eng2, err := New(writeConfig(t, webGroupYAML("web")), db2, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New after change: %v", err)
	}
	if eng2.configGeneration != 2 {
		t.Errorf("generation after a changed restart = %d, want 2", eng2.configGeneration)
	}
	gen, fingerprint, has, err := db2.ConfigState(ctx)
	if err != nil {
		t.Fatalf("ConfigState: %v", err)
	}
	if gen != 2 || !has || fingerprint != eng2.configFingerprint {
		t.Errorf("stored state = (%d, %q, %t), want (2, %q, true)", gen, fingerprint, has, eng2.configFingerprint)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("close second store: %v", err)
	}

	db3, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store again: %v", err)
	}
	t.Cleanup(func() { _ = db3.Close() })
	eng3, err := New(writeConfig(t, webGroupYAML("web")), db3, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New on unchanged restart: %v", err)
	}
	if eng3.configGeneration != 2 {
		t.Errorf("generation after an unchanged restart = %d, want 2", eng3.configGeneration)
	}
}

// bootGroupOverWebYAML is configuration A of the boot group tests: group edge
// is ALL over the active probe web.
func bootGroupOverWebYAML() string {
	return `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    type: http
    url: http://127.0.0.1:1/
    allow_private: true

groups:
  - id: edge
    policy: all
    members: [web]
`
}

// bootGroupOverPushYAML is configuration B: the only member of edge is the push
// monitor beat, which observes nothing after boot and so cannot correct the
// group on its own.
func bootGroupOverPushYAML() string {
	return `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: beat
    type: push
    interval: 1s
    max_age: 5s
    push:
      token: engine-boot-group-token-0123456789ab

groups:
  - id: edge
    policy: all
    members: [beat]
`
}

// TestBootWritesGroupTransitionWhenConfigurationChanged covers the changed half
// of the boot group pass: the semantic configuration moved while the process was
// stopped, so boot re-evaluates the groups as a reload does and records a
// changed verdict with cause reload (§5.4.4 "Reload re-evaluation", §6.6).
// Without that pass a group whose new sole member is an already-DOWN push
// monitor would keep its old UP verdict, because nothing produces a later
// observation.
func TestBootWritesGroupTransitionWhenConfigurationChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	// Configuration A adopts generation 1 and its fingerprint.
	if _, err := New(writeConfig(t, bootGroupOverWebYAML()), db1, bus.New(), clk, testLogger()); err != nil {
		t.Fatalf("New under configuration A: %v", err)
	}
	// The graph A left behind: edge UP over web, and beat (which B will make the
	// only member of edge) already DOWN with cause deadline.
	for _, seedTransition := range []model.Transition{
		{ResourceKind: model.KindMonitor, ResourceID: "web", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "edge", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindMonitor, ResourceID: "beat", ToState: model.StateDown, At: base, ConfigGeneration: 1, Cause: model.CauseDeadline},
	} {
		if _, err := db1.ApplyTransition(ctx, seedTransition); err != nil {
			t.Fatalf("seed %s/%s: %v", seedTransition.ResourceKind, seedTransition.ResourceID, err)
		}
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}

	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	sink := &recordingSink{}
	eng, err := New(writeConfig(t, bootGroupOverPushYAML()), db2, bus.New(), clk, testLogger(),
		WithTransitionSink(sink))
	if err != nil {
		t.Fatalf("New under configuration B: %v", err)
	}
	if eng.configGeneration != 2 {
		t.Fatalf("generation after the changed restart = %d, want 2", eng.configGeneration)
	}

	snap, err := eng.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var edge *GroupView
	for i := range snap.Groups {
		if snap.Groups[i].ID == "edge" {
			edge = &snap.Groups[i]
		}
	}
	if edge == nil {
		t.Fatal("snapshot has no group edge")
	}
	if edge.State != model.StateDown {
		t.Errorf("snapshot group edge state = %q, want DOWN", edge.State)
	}
	// The snapshot reports the generation of the configuration the transition
	// was committed under, not the generation the restored row carried (§6.6).
	if edge.ConfigGeneration != 2 {
		t.Errorf("snapshot group edge config_generation = %d, want 2", edge.ConfigGeneration)
	}

	// Exactly one transition is written by this boot, and it is the group
	// verdict, dated this boot and attributed to the applied configuration.
	rows, err := db2.TransitionsAfter(ctx, 0, 100)
	if err != nil {
		t.Fatalf("read transitions: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("transitions = %d, want 4 (3 seeds + 1 boot transition): %+v", len(rows), rows)
	}
	var bootRows []model.Transition
	for _, r := range rows {
		if r.ConfigGeneration == 2 {
			bootRows = append(bootRows, r)
		}
	}
	if len(bootRows) != 1 {
		t.Fatalf("boot transitions = %d, want 1 (the group verdict): %+v", len(bootRows), bootRows)
	}
	got := bootRows[0]
	if got.ResourceKind != model.KindGroup || got.ResourceID != "edge" {
		t.Errorf("boot transition = %s/%s, want group/edge", got.ResourceKind, got.ResourceID)
	}
	if got.FromState != model.StateUp || got.ToState != model.StateDown {
		t.Errorf("boot transition = %q -> %q, want UP -> DOWN", got.FromState, got.ToState)
	}
	if got.Cause != model.CauseReload {
		t.Errorf("boot transition cause = %q, want reload", got.Cause)
	}
	if got.ConfigGeneration != 2 {
		t.Errorf("boot transition config_generation = %d, want 2", got.ConfigGeneration)
	}
	if !got.At.Equal(base) {
		t.Errorf("boot transition at = %s, want %s (bootAt)", got.At, base)
	}

	calls := sink.snapshot()
	if len(calls) != 1 {
		t.Fatalf("boot sink calls = %d, want 1: %+v", len(calls), calls)
	}
	if calls[0].t.ResourceID != "edge" || calls[0].t.Cause != model.CauseReload {
		t.Errorf("sink saw %s/%s cause %q, want group/edge cause reload",
			calls[0].t.ResourceKind, calls[0].t.ResourceID, calls[0].t.Cause)
	}
}

// TestBootWritesNoGroupTransitionWhenConfigurationUnchanged covers the ordinary
// restart: the stored semantic fingerprint matches, so the group pass a reload
// would run does not run and boot writes no group transition (§5.4.4 "Boot").
func TestBootWritesNoGroupTransitionWhenConfigurationUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, err := New(writeConfig(t, bootGroupOverWebYAML()), db1, bus.New(), clk, testLogger()); err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, seedTransition := range []model.Transition{
		{ResourceKind: model.KindMonitor, ResourceID: "web", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
		{ResourceKind: model.KindGroup, ResourceID: "edge", ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck},
	} {
		if _, err := db1.ApplyTransition(ctx, seedTransition); err != nil {
			t.Fatalf("seed %s/%s: %v", seedTransition.ResourceKind, seedTransition.ResourceID, err)
		}
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}

	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	sink := &recordingSink{}
	eng, err := New(writeConfig(t, bootGroupOverWebYAML()), db2, bus.New(), clk, testLogger(),
		WithTransitionSink(sink))
	if err != nil {
		t.Fatalf("New on an unchanged restart: %v", err)
	}
	if eng.configGeneration != 1 {
		t.Errorf("generation after an unchanged restart = %d, want 1", eng.configGeneration)
	}
	if rows, err := db2.TransitionsAfter(ctx, 0, 100); err != nil {
		t.Fatalf("read transitions: %v", err)
	} else if len(rows) != 2 {
		t.Errorf("transitions after boot = %d, want the 2 seeds only: %+v", len(rows), rows)
	}
	if calls := sink.snapshot(); len(calls) != 0 {
		t.Errorf("boot sink calls = %d, want 0: %+v", len(calls), calls)
	}
}

// TestBootIgnoresPresentationOnlyChange covers the restart half of the split: a
// monitor name or published flag that changed while the process was stopped is
// applied to the snapshot but is not a configuration generation. Only a semantic
// difference bumps at boot.
func TestBootIgnoresPresentationOnlyChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "risu.db")
	clk := clock.NewFake(base)
	ctx := context.Background()

	db1, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	eng1, err := New(writeConfig(t, webOnlyYAML()), db1, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if eng1.configGeneration != 1 {
		t.Fatalf("first boot generation = %d, want 1", eng1.configGeneration)
	}
	_, fingerprintBefore, _, err := db1.ConfigState(ctx)
	if err != nil {
		t.Fatalf("ConfigState: %v", err)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}

	renamed := `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web-renamed
    type: http
    url: http://127.0.0.1:1/
    allow_private: true
    published: true
`
	db2, err := store.OpenWithClock(path, clk)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	eng2, err := New(writeConfig(t, renamed), db2, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New after rename: %v", err)
	}
	if eng2.configGeneration != 1 {
		t.Errorf("generation after a presentation-only restart = %d, want 1", eng2.configGeneration)
	}
	gen, fingerprint, has, err := db2.ConfigState(ctx)
	if err != nil {
		t.Fatalf("ConfigState: %v", err)
	}
	if gen != 1 || !has || fingerprint != fingerprintBefore {
		t.Errorf("stored state = (%d, %q, %t), want (1, %q, true): boot must not rewrite it",
			gen, fingerprint, has, fingerprintBefore)
	}
	if eng2.configFingerprint != fingerprintBefore {
		t.Errorf("engine semantic fingerprint = %s, want %s", eng2.configFingerprint, fingerprintBefore)
	}

	snap, err := eng2.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if view := monitorView(t, snap, "web"); view.Name != "web-renamed" || !view.Published {
		t.Errorf("snapshot monitor = %+v, want the renamed, published monitor", view)
	}
}

// check goroutines: a monitor is added (and runs immediately) and then removed
// while Run is active. The race detector is the assertion that every runtime
// map, order and configuration pointer is guarded by e.mu.
func TestReconfigureWhileRunning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	one := `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: ` + srv.URL + `
    allow_private: true

groups:
  - id: edge
    policy: all
    members: [web]
`
	two := `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: ` + srv.URL + `
    allow_private: true
  - id: api
    name: api
    type: http
    url: ` + srv.URL + `
    allow_private: true

groups:
  - id: edge
    policy: all
    members: [web, api]
`
	h := newHarness(t, one)
	h.waitFor("the first check to run", func() bool { return h.resultCount() >= 1 })

	applied, err := h.eng.Reconfigure(context.Background(), writeConfig(t, two))
	if err != nil || !applied {
		t.Fatalf("Reconfigure = (%t, %v), want (true, nil)", applied, err)
	}
	h.waitFor("the added monitor to run", func() bool {
		return queryInt(t, h.db, `SELECT COUNT(*) FROM results WHERE monitor_id = 'api'`) >= 1
	})

	applied, err = h.eng.Reconfigure(context.Background(), writeConfig(t, one))
	if err != nil || !applied {
		t.Fatalf("Reconfigure (remove) = (%t, %v), want (true, nil)", applied, err)
	}
	h.eng.mu.Lock()
	_, stillThere := h.eng.monitors["api"]
	h.eng.mu.Unlock()
	if stillThere {
		t.Error("removed monitor api is still in the runtime map")
	}
}

// TestInFlightCheckCannotResurrectAReplacedRun forces the apply seam to swap
// the run between deciding and writing, which is exactly the window a reload's
// in-flight rule covers (D-REL). The result row is kept; nothing else is.
func TestInFlightCheckCannotResurrectAReplacedRun(t *testing.T) {
	t.Run("removed", func(t *testing.T) {
		eng, db, _, b := newReconfigureEngine(t, webGroupYAML("web"))
		_, events, unsubscribe := b.Subscribe()
		defer unsubscribe()

		m := eng.monitors["web"]
		eng.beforeApplyTransition = func() { delete(eng.monitors, "web") }
		reconfigureApply(t, eng, m, base, true)
		eng.beforeApplyTransition = nil

		if m.ms.State != "" {
			t.Errorf("detached run state = %q, want unobserved", m.ms.State)
		}
		if n := queryInt(t, db, `SELECT COUNT(*) FROM transitions`); n != 0 {
			t.Errorf("transitions = %d, want 0", n)
		}
		if n := queryInt(t, db, `SELECT COUNT(*) FROM results`); n != 1 {
			t.Errorf("results = %d, want 1 (the committed result is kept)", n)
		}
		select {
		case e := <-events:
			t.Errorf("published event %+v, want none", e)
		case <-time.After(50 * time.Millisecond):
		}
	})

	t.Run("replaced", func(t *testing.T) {
		eng, db, _, b := newReconfigureEngine(t, webGroupYAML("web"))
		_, events, unsubscribe := b.Subscribe()
		defer unsubscribe()

		m := eng.monitors["web"]
		replacement := &monitorRun{cfg: m.cfg, next: base}
		eng.beforeApplyTransition = func() { eng.monitors["web"] = replacement }
		reconfigureApply(t, eng, m, base, true)
		eng.beforeApplyTransition = nil

		if m.ms.State != "" {
			t.Errorf("replaced run adopted a state: %q", m.ms.State)
		}
		if replacement.ms.State != "" {
			t.Errorf("replacement adopted the old run's state: %q", replacement.ms.State)
		}
		if n := queryInt(t, db, `SELECT COUNT(*) FROM transitions`); n != 0 {
			t.Errorf("transitions = %d, want 0", n)
		}
		select {
		case e := <-events:
			t.Errorf("published event %+v, want none", e)
		case <-time.After(50 * time.Millisecond):
		}
	})
}

// inFlightYAML is one HTTP monitor whose URL and trailing monitor keys the test
// supplies. extra is appended at the monitor's indentation (for example a
// failure_threshold line).
func inFlightYAML(url, extra string) string {
	return `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: ` + url + `
    allow_private: true
` + extra
}

func TestLatePushCannotReleaseRunningProbeAfterReload(t *testing.T) {
	eng := newSweepHarness(t, strings.Replace(pushYAML("30s", ""), "id: beat", "id: web", 1))
	m := eng.monitors["web"]
	push, generation := m.cfg, eng.configGeneration
	eng.mu.Lock()
	m.lag = 5 * time.Second
	eng.mu.Unlock()

	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseCheck := func() {
		releaseOnce.Do(func() { close(release) })
	}
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		releaseCheck()
		eng.wg.Wait()
	})
	ctx := t.Context()
	next := inFlightYAML(server.URL, "    interval: 5s\n    timeout: 1s\n    max_age: 30s\n")
	if applied, err := eng.Reconfigure(ctx, writeConfig(t, next)); err != nil || !applied {
		t.Fatalf("reload = (%v, %v)", applied, err)
	}
	eng.mu.Lock()
	lag := m.lag
	eng.mu.Unlock()
	if lag != 0 {
		t.Errorf("reload to active monitor kept %s of lag, want 0", lag)
	}
	eng.startDue(ctx)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		releaseCheck()
		eng.wg.Wait()
		t.Fatal("HTTP check did not start")
	}

	eng.mu.Lock()
	lag = m.lag
	eng.mu.Unlock()
	if lag != 0 {
		t.Errorf("first scheduled check reported %s of lag", lag)
	}

	// A heartbeat admitted before the reload finishes during the HTTP check.
	accepted, err := eng.applyOutcomeWithGeneration(ctx, m, push, base, check.Outcome{OK: true, Class: model.ResultOK}, generation)
	if accepted || err != nil {
		t.Errorf("late heartbeat = (%v, %v), want discarded", accepted, err)
	}
	eng.startDue(ctx)
	releaseCheck()
	eng.wg.Wait()
	if n := hits.Load(); n != 1 {
		t.Errorf("HTTP checks started in one slot = %d, want 1", n)
	}
}

func TestDiscardedCheckStaysHistoryAfterRestart(t *testing.T) {
	const url = "http://127.0.0.1:1/health"
	yaml := inFlightYAML(url, "    failure_threshold: 2\n    max_age: 60s\n")
	for _, tc := range []struct {
		name string
		next string
		wait time.Duration
	}{
		{"rename", strings.Replace(yaml, "engine-test", "renamed", 1), time.Second},
		{"new target", strings.Replace(yaml, url, url+"-v2", 1), 31 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			eng, db, clk, _ := newReconfigureEngine(t, yaml)
			m := eng.monitors["web"]
			reconfigureApply(t, eng, m, clk.Now(), true)
			clk.Advance(30 * time.Second)
			old, generation := m.cfg, eng.configGeneration
			cfg := writeConfig(t, tc.next)
			if applied, err := eng.Reconfigure(ctx, cfg); !applied || err != nil {
				t.Fatalf("reload = %v, %v", applied, err)
			}
			failure := check.Outcome{Class: model.ResultAssertionFailed, Err: "old check"}
			if adopted, err := eng.applyOutcomeWithGeneration(ctx, m, old, clk.Now(), failure, generation); adopted || err != nil {
				t.Fatalf("late check = %v, %v", adopted, err)
			}
			if rows, err := db.ResultsBetween(ctx, "web", base, clk.Now(), 2); err != nil || len(rows) != 2 || rows[0].Err != failure.Err {
				t.Fatalf("late check missing from history: %v, %v", rows, err)
			}

			clk.Advance(tc.wait)
			restarted, err := New(cfg, db, bus.New(), clk, testLogger())
			if err != nil {
				t.Fatal(err)
			}
			web := restarted.monitors["web"]
			if !web.lastAt.Equal(base) || web.lastClass != model.ResultOK {
				t.Errorf("restored last check = %s at %s, want initial success", web.lastClass, web.lastAt)
			}
			if tc.name == "new target" {
				if web.ms.State != model.StateUnknown {
					t.Errorf("state 61s after the last accepted check = %s, want UNKNOWN", web.ms.State)
				}
				return
			}
			reconfigureApply(t, restarted, web, clk.Now(), false)
			if web.ms.State != model.StateUp || web.ms.ConsecutiveFail != 1 {
				t.Errorf("first accepted failure after rename = %+v, want UP with one failure", web.ms)
			}
		})
	}
}

// TestInFlightCheckAfterReconfigureIsDiscarded covers the second half of the
// in-flight rule (D-REL): a check that started under the old configuration must
// not adopt state under the new one. Its result row is history; the state
// machine, the transition log and the bus stay untouched. The run is then
// scheduled again under the configuration actually in force.
func TestInFlightCheckAfterReconfigureIsDiscarded(t *testing.T) {
	t.Run("url change", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		oldServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			entered <- struct{}{}
			<-release
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(oldServer.Close)

		var newHits atomic.Int64
		newServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			newHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(newServer.Close)

		eng, db, clk, b := newReconfigureEngine(t, inFlightYAML(oldServer.URL, ""))
		_, events, unsubscribe := b.Subscribe()
		defer unsubscribe()

		m := eng.monitors["web"]
		oldCfg := m.cfg
		eng.mu.Lock()
		m.running = true
		m.firstDue = false
		m.next = base.Add(oldCfg.Interval)
		admitted := eng.configGeneration
		eng.mu.Unlock()

		done := make(chan struct{})
		go func() {
			defer close(done)
			defer eng.finish(m)
			eng.runCheck(context.Background(), m, oldCfg, base, admitted)
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the held check never reached the old target")
		}

		if _, err := eng.Reconfigure(context.Background(), writeConfig(t, inFlightYAML(newServer.URL, ""))); err != nil {
			t.Fatalf("Reconfigure: %v", err)
		}
		close(release)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the held check did not finish")
		}

		if n := queryInt(t, db, `SELECT COUNT(*) FROM results`); n != 1 {
			t.Errorf("results = %d, want 1 (the completed check is history)", n)
		}
		if rows := transitionsOf(t, db, model.KindMonitor, "web"); len(rows) != 0 {
			t.Errorf("transitions = %+v, want none from a check started under the old URL", rows)
		}
		select {
		case e := <-events:
			t.Errorf("published event %+v, want none", e)
		case <-time.After(50 * time.Millisecond):
		}

		eng.mu.Lock()
		state, running, next := m.ms.State, m.running, m.next
		eng.mu.Unlock()
		if state != "" {
			t.Errorf("monitor state = %q, want unobserved", state)
		}
		if running {
			t.Error("the run is still flagged in flight after its check finished")
		}
		if !next.Equal(clk.Now()) {
			t.Errorf("next_check_at = %s, want now %s: a never-observed monitor is due under the new configuration", next, clk.Now())
		}

		// The next check runs against the new configuration: it reaches the new
		// target and its result is the first real observation, so it transitions
		// UP under the new generation.
		eng.mu.Lock()
		current := m.cfg
		currentGen := eng.configGeneration
		eng.mu.Unlock()
		eng.runCheck(context.Background(), m, current, base.Add(current.Interval), currentGen)
		if got := newHits.Load(); got != 1 {
			t.Errorf("new target hits = %d, want 1: the next check must use the new URL", got)
		}
		rows := transitionsOf(t, db, model.KindMonitor, "web")
		if len(rows) != 1 {
			t.Fatalf("transitions = %d, want exactly the next check's one", len(rows))
		}
		if last := rows[0]; last.to != string(model.StateUp) || last.generation != 2 {
			t.Errorf("next-check transition = %+v, want UP at generation 2", last)
		}
	})

	t.Run("threshold change", func(t *testing.T) {
		release := make(chan struct{})
		entered := make(chan struct{})
		var requests atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch requests.Add(1) {
			case 1:
				w.WriteHeader(http.StatusOK)
			case 2:
				entered <- struct{}{}
				<-release
				w.WriteHeader(http.StatusInternalServerError)
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		t.Cleanup(srv.Close)

		eng, db, _, b := newReconfigureEngine(t, inFlightYAML(srv.URL, ""))

		// The monitor must already hold UP, or the first result would bypass
		// hysteresis (§5.4.4) and the threshold change would prove nothing.
		m := eng.monitors["web"]
		eng.runCheck(context.Background(), m, m.cfg, base, executionGeneration(eng))
		if got := m.ms.State; got != model.StateUp {
			t.Fatalf("monitor state after the priming check = %s, want UP", got)
		}
		primedTransitions := len(transitionsOf(t, db, model.KindMonitor, "web"))

		_, events, unsubscribe := b.Subscribe()
		defer unsubscribe()

		oldCfg := m.cfg
		eng.mu.Lock()
		m.running = true
		m.firstDue = false
		m.next = base.Add(oldCfg.Interval)
		admitted := eng.configGeneration
		eng.mu.Unlock()

		done := make(chan struct{})
		go func() {
			defer close(done)
			defer eng.finish(m)
			eng.runCheck(context.Background(), m, oldCfg, base.Add(interval), admitted)
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the held check never reached the target")
		}

		if _, err := eng.Reconfigure(context.Background(), writeConfig(t, inFlightYAML(srv.URL, "    failure_threshold: 3\n"))); err != nil {
			t.Fatalf("Reconfigure: %v", err)
		}
		close(release)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the held check did not finish")
		}

		if n := queryInt(t, db, `SELECT COUNT(*) FROM results`); n != 2 {
			t.Errorf("results = %d, want 2", n)
		}
		if rows := transitionsOf(t, db, model.KindMonitor, "web"); len(rows) != primedTransitions {
			t.Errorf("transitions = %d, want %d (no transition from the in-flight failure)", len(rows), primedTransitions)
		}
		select {
		case e := <-events:
			t.Errorf("published event %+v, want none", e)
		case <-time.After(50 * time.Millisecond):
		}
		eng.mu.Lock()
		state, fails, running, next := m.ms.State, m.ms.ConsecutiveFail, m.running, m.next
		eng.mu.Unlock()
		if state != model.StateUp || fails != 0 {
			t.Errorf("state = %s with %d consecutive failures, want the primed UP and no counter", state, fails)
		}
		if running {
			t.Error("the run is still flagged in flight after its check finished")
		}
		if want := base.Add(interval); !next.Equal(want) {
			t.Errorf("next_check_at = %s, want %s (rescheduled from the last observation)", next, want)
		}

		// Under the new threshold a single failure is held; with the old one it
		// would already be DOWN, so the counter proves the new config is in use.
		eng.mu.Lock()
		current := m.cfg
		currentGen := eng.configGeneration
		eng.mu.Unlock()
		eng.runCheck(context.Background(), m, current, base.Add(2*interval), currentGen)
		eng.mu.Lock()
		state, fails = m.ms.State, m.ms.ConsecutiveFail
		eng.mu.Unlock()
		if state != model.StateUp {
			t.Errorf("state under failure_threshold 3 = %s, want the held UP", state)
		}
		if fails != 1 {
			t.Errorf("consecutive failures = %d, want 1 (held below the new threshold)", fails)
		}
		if rows := transitionsOf(t, db, model.KindMonitor, "web"); len(rows) != primedTransitions {
			t.Errorf("transitions = %d, want %d: a held result writes none", len(rows), primedTransitions)
		}
	})
}

func TestSupersededInFlightCheckReportsNoLagAfterUnrelatedReload(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch hits.Add(1) {
		case 1:
			w.WriteHeader(http.StatusOK)
		case 2:
			close(entered)
			<-release
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	eng, db, clk, _ := newReconfigureEngine(t, inFlightYAML(srv.URL, ""))
	released := false
	releaseCheck := func() {
		if !released {
			released = true
			close(release)
		}
	}
	t.Cleanup(func() {
		releaseCheck()
		eng.wg.Wait()
	})
	ctx := t.Context()

	// Prime the monitor so lastAt is base and firstDue is false.
	eng.startDue(ctx)
	eng.wg.Wait()
	m := eng.monitors["web"]
	eng.mu.Lock()
	state, firstDue, lastAt := m.ms.State, m.firstDue, m.lastAt
	eng.mu.Unlock()
	if state != model.StateUp || firstDue || !lastAt.Equal(base) {
		t.Fatalf("after priming: state=%s firstDue=%t lastAt=%s, want UP/false/%s", state, firstDue, lastAt, base)
	}

	// Start the second check at its scheduled slot and hold it in flight.
	clk.Advance(interval)
	eng.startDue(ctx)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		releaseCheck()
		eng.wg.Wait()
		t.Fatal("the second check did not start")
	}

	// Advance past lastAt + interval so reschedule clamps next to now, then
	// trigger an unrelated reload while the old check is still draining.
	eng.mu.Lock()
	m.lag = 7 * time.Second
	eng.mu.Unlock()
	clk.Advance(10 * time.Second)
	unrelated := inFlightYAML(srv.URL, "") + "\ngroups:\n  - id: edge\n    policy: all\n    members: [web]\n"
	if applied, err := eng.Reconfigure(ctx, writeConfig(t, unrelated)); err != nil || !applied {
		t.Fatalf("unrelated Reconfigure = (%t, %v), want (true, nil)", applied, err)
	}
	eng.mu.Lock()
	next, firstDue, lag := m.next, m.firstDue, m.lag
	eng.mu.Unlock()
	if !next.Equal(clk.Now()) || !firstDue || lag != 0 {
		t.Fatalf("after unrelated reload: next=%s firstDue=%t lag=%s, want %s/true/0",
			next, firstDue, lag, clk.Now())
	}

	// Advance further before the superseded check finishes; waiting for it
	// must not be charged as scheduler lag when the replacement check runs.
	clk.Advance(10 * time.Second)
	releaseCheck()
	eng.wg.Wait()

	eng.mu.Lock()
	state, running := m.ms.State, m.running
	eng.mu.Unlock()
	if state != model.StateUp || running {
		t.Fatalf("after superseded check finished: state=%s running=%t, want UP/false", state, running)
	}
	if rows := transitionsOf(t, db, model.KindMonitor, "web"); len(rows) != 1 {
		t.Fatalf("transitions = %d, want 1 (superseded check discarded)", len(rows))
	}

	eng.startDue(ctx)
	eng.wg.Wait()
	if got := hits.Load(); got != 3 {
		t.Errorf("check hits = %d, want 3", got)
	}
	eng.mu.Lock()
	firstDue, lag, lastAt = m.firstDue, m.lag, m.lastAt
	eng.mu.Unlock()
	if firstDue || lag != 0 || !lastAt.Equal(clk.Now()) {
		t.Errorf("after replacement check: firstDue=%t lag=%s lastAt=%s, want false/0/%s",
			firstDue, lag, lastAt, clk.Now())
	}
}

func TestActiveDisableEnableWhileInFlight(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch hits.Add(1) {
		case 1:
			w.WriteHeader(http.StatusOK)
		case 2:
			close(entered)
			<-release
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(srv.Close)

	eng, db, clk, _ := newReconfigureEngine(t, inFlightYAML(srv.URL, ""))
	released := false
	releaseCheck := func() {
		if !released {
			released = true
			close(release)
		}
	}
	t.Cleanup(func() {
		releaseCheck()
		eng.wg.Wait()
	})
	ctx := t.Context()

	enabledYAML := inFlightYAML(srv.URL, "    enabled: true\n")
	disabledYAML := inFlightYAML(srv.URL, "    enabled: false\n")

	// Prime the monitor at base so lastAt is base and future reloads have
	// lastAt + interval > now.
	eng.startDue(ctx)
	eng.wg.Wait()
	m := eng.monitors["web"]

	// Toggle off and back on so the second probe starts immediately while
	// lastAt is still base.
	clk.Advance(time.Second)
	if applied, err := eng.Reconfigure(ctx, writeConfig(t, disabledYAML)); err != nil || !applied {
		t.Fatalf("disable Reconfigure = (%t, %v), want (true, nil)", applied, err)
	}
	clk.Advance(time.Second)
	if applied, err := eng.Reconfigure(ctx, writeConfig(t, enabledYAML)); err != nil || !applied {
		t.Fatalf("enable Reconfigure = (%t, %v), want (true, nil)", applied, err)
	}
	eng.startDue(ctx)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		releaseCheck()
		eng.wg.Wait()
		t.Fatal("the second check did not start")
	}

	// Seed a non-zero lag, then cycle active -> disabled -> active while the
	// old probe is still running.
	eng.mu.Lock()
	m.lag = 5 * time.Second
	eng.mu.Unlock()
	clk.Advance(time.Second)
	if applied, err := eng.Reconfigure(ctx, writeConfig(t, disabledYAML)); err != nil || !applied {
		t.Fatalf("second disable Reconfigure = (%t, %v), want (true, nil)", applied, err)
	}
	clk.Advance(time.Second)
	if applied, err := eng.Reconfigure(ctx, writeConfig(t, enabledYAML)); err != nil || !applied {
		t.Fatalf("second enable Reconfigure = (%t, %v), want (true, nil)", applied, err)
	}
	eng.mu.Lock()
	next, firstDue, lag, running := m.next, m.firstDue, m.lag, m.running
	eng.mu.Unlock()
	if !next.Equal(clk.Now()) || !firstDue || lag != 0 || !running {
		t.Fatalf("after re-enable: next=%s firstDue=%t lag=%s running=%t, want %s/true/0/true",
			next, firstDue, lag, running, clk.Now())
	}

	// A third unrelated reload while still running keeps next immediate rather
	// than pushing it out to lastAt + interval.
	clk.Advance(time.Second)
	unrelated := enabledYAML + "\ngroups:\n  - id: edge\n    policy: all\n    members: [web]\n"
	if applied, err := eng.Reconfigure(ctx, writeConfig(t, unrelated)); err != nil || !applied {
		t.Fatalf("unrelated Reconfigure = (%t, %v), want (true, nil)", applied, err)
	}
	eng.mu.Lock()
	next, firstDue, lag, running = m.next, m.firstDue, m.lag, m.running
	eng.mu.Unlock()
	if !next.Equal(clk.Now()) || !firstDue || lag != 0 || !running {
		t.Fatalf("after unrelated reload: next=%s firstDue=%t lag=%s running=%t, want %s/true/0/true",
			next, firstDue, lag, running, clk.Now())
	}

	// A timeout edit (with interval unchanged) while still draining preserves
	// the pending immediate replacement check rather than pushing it out from lastAt.
	clk.Advance(time.Second)
	timeoutChanged := inFlightYAML(srv.URL, "    enabled: true\n    timeout: 3s\n") +
		"\ngroups:\n  - id: edge\n    policy: all\n    members: [web]\n"
	if applied, err := eng.Reconfigure(ctx, writeConfig(t, timeoutChanged)); err != nil || !applied {
		t.Fatalf("timeout Reconfigure = (%t, %v), want (true, nil)", applied, err)
	}
	eng.mu.Lock()
	next, firstDue, lag, running = m.next, m.firstDue, m.lag, m.running
	eng.mu.Unlock()
	if !next.Equal(clk.Now()) || !firstDue || lag != 0 || !running {
		t.Fatalf("after timeout reload: next=%s firstDue=%t lag=%s running=%t, want %s/true/0/true",
			next, firstDue, lag, running, clk.Now())
	}

	// startDue must wait for the in-flight probe to finish.
	eng.startDue(ctx)
	if got := hits.Load(); got != 2 {
		t.Fatalf("check hits while old probe in flight = %d, want 2", got)
	}

	// Release the old probe: its 500 outcome must be discarded and running cleared.
	clk.Advance(time.Second)
	releaseCheck()
	eng.wg.Wait()
	eng.mu.Lock()
	state, fails, running, lastAt := m.ms.State, m.ms.ConsecutiveFail, m.running, m.lastAt
	eng.mu.Unlock()
	if state != model.StateUp || fails != 0 || running || !lastAt.Equal(base) {
		t.Fatalf("after old probe finished: state=%s fails=%d running=%t lastAt=%s, want UP/0/false/%s",
			state, fails, running, lastAt, base)
	}
	if rows := transitionsOf(t, db, model.KindMonitor, "web"); len(rows) != 1 {
		t.Fatalf("transitions = %d, want 1 (old probe discarded)", len(rows))
	}

	// Once released, startDue launches the replacement check immediately with no lag.
	eng.startDue(ctx)
	eng.wg.Wait()
	if got := hits.Load(); got != 3 {
		t.Errorf("check hits after release = %d, want 3", got)
	}
	eng.mu.Lock()
	firstDue, lag, lastAt = m.firstDue, m.lag, m.lastAt
	eng.mu.Unlock()
	if firstDue || lag != 0 || !lastAt.Equal(clk.Now()) {
		t.Errorf("after replacement check: firstDue=%t lag=%s lastAt=%s, want false/0/%s",
			firstDue, lag, lastAt, clk.Now())
	}
}

func TestConcurrentStartDueAndReconfigureHasNoLagRace(t *testing.T) {
	ctx := t.Context()
	entered, release := make(chan struct{}), make(chan struct{})
	var hold, held atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hold" && hold.Load() && held.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	makeYAML := func(failureThreshold int) string {
		return `
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 2s

monitors:
  - id: web
    name: web
    type: http
    url: ` + srv.URL + `/hold
    allow_private: true
    failure_threshold: ` + strconv.Itoa(failureThreshold) + `
  - id: api
    name: api
    type: http
    url: ` + srv.URL + `/fast
    allow_private: true
    failure_threshold: ` + strconv.Itoa(failureThreshold) + `
`
	}

	eng, _, clk, _ := newReconfigureEngine(t, makeYAML(2))
	var releaseOnce sync.Once
	releaseCheck := func() {
		releaseOnce.Do(func() { close(release) })
	}
	defer func() {
		releaseCheck()
		eng.wg.Wait()
	}()

	cfgA := writeConfig(t, makeYAML(2))
	cfgB := writeConfig(t, makeYAML(3))

	// Prime both monitors at base so lastAt is base and firstDue is false.
	eng.startDue(ctx)
	eng.wg.Wait()

	web := eng.monitors["web"]
	api := eng.monitors["api"]

	// Hold a late check on web in flight while leaving api free to be admitted
	// repeatedly with non-zero lag.
	hold.Store(true)
	clk.Advance(10 * time.Second)
	now := clk.Now()
	eng.mu.Lock()
	web.firstDue = false
	web.next = now.Add(-10 * time.Second)
	eng.mu.Unlock()

	eng.startDue(ctx)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the held check did not start")
	}

	// Reload while web is in flight with lastAt + interval > now: stale lag
	// is cleared while firstDue stays false so future slots report lag.
	if applied, err := eng.Reconfigure(ctx, cfgB); err != nil || !applied {
		t.Fatalf("initial Reconfigure = (%t, %v), want (true, nil)", applied, err)
	}
	eng.mu.Lock()
	next, firstDue, lag, running := web.next, web.firstDue, web.lag, web.running
	eng.mu.Unlock()
	if !next.Equal(base.Add(interval)) || firstDue || lag != 0 || !running {
		t.Fatalf("after reload with future replacement slot: next=%s firstDue=%t lag=%s running=%t, want %s/false/0/true",
			next, firstDue, lag, running, base.Add(interval))
	}

	stop := make(chan struct{})
	started := make(chan struct{})
	var startWG sync.WaitGroup
	startWG.Add(1)
	go func() {
		defer startWG.Done()
		close(started)
		for {
			select {
			case <-stop:
				return
			default:
			}
			eng.mu.Lock()
			if !api.running {
				api.firstDue = false
				api.next = now.Add(-10 * time.Second)
			}
			eng.mu.Unlock()
			eng.startDue(ctx)
			runtime.Gosched()
		}
	}()
	defer startWG.Wait()
	defer close(stop)

	<-started
	cfgs := []*config.Config{cfgA, cfgB}
	for i := 0; i < 64; i++ {
		if applied, err := eng.Reconfigure(ctx, cfgs[i%len(cfgs)]); err != nil || !applied {
			t.Fatalf("Reconfigure %d = (%t, %v), want (true, nil)", i, applied, err)
		}
	}
}
