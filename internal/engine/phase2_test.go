package engine

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/check"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/state"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// writeExecutable creates an executable file with the given body. It is how the
// tests supply a fake `ping`, a script check and a blocking script without
// depending on the host's tools.
func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write executable %s: %v", path, err)
	}
}

// resultMetadata returns a monitor's latest stored metadata column (§5.5). An
// absent value reads as "", which is how metadataJSON stores "no metadata".
func resultMetadata(t *testing.T, db *store.DB, id string) string {
	t.Helper()
	var md sql.NullString
	err := db.ReadDB().QueryRowContext(context.Background(),
		`SELECT metadata FROM results WHERE monitor_id = ? ORDER BY id DESC LIMIT 1`, id).Scan(&md)
	if err != nil {
		t.Fatalf("query metadata for %s: %v", id, err)
	}
	if !md.Valid {
		return ""
	}
	return md.String
}

// TestEveryMonitorTypeIsScheduledAndTransitions covers §5.2 and §16 Phase 2:
// each active-probe type is dispatched to its checker, runs at boot and records
// a first (none) → UP transition with cause check. A push monitor is
// deliberately unscheduled: until its first heartbeat it records no result and
// no transition, and it has no next_check_at.
func TestEveryMonitorTypeIsScheduledAndTransitions(t *testing.T) {
	// ICMP resolves `ping` from PATH; a fake one keeps the test independent of
	// the host binary and of privileges. It prints a real reply line, because
	// §5.2 accepts exit 0 only with reply evidence.
	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "ping"), `#!/bin/sh
echo '64 bytes from 127.0.0.1: icmp_seq=1 ttl=64 time=0.1 ms'
echo '1 packets received'
exit 0
`)
	// DNS resolves `dig` from PATH the same way. A fake one emits the +yaml
	// message the checker parses, so the test never touches a resolver.
	writeExecutable(t, filepath.Join(binDir, "dig"), `#!/bin/sh
cat <<'RISU_DIG'
- type: MESSAGE
  message:
    socket_protocol: UDP
    response_address: "127.0.0.1"
    response_message_data:
      status: NOERROR
      flags: qr rd ra
      ANSWER: 1
      ANSWER_SECTION:
        - 'example.com. 300 IN A 93.184.216.34'
RISU_DIG
exit 0
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port

	target := newFlakyTarget(t, true)
	script := filepath.Join(t.TempDir(), "ok.sh")
	writeExecutable(t, script, "#!/bin/sh\nexit 0\n")

	h := newHarness(t, fmt.Sprintf(`
risu:
  name: engine-test

defaults:
  interval: 30s
  timeout: 10s

monitors:
  - id: web
    type: http
    url: %s
    allow_private: true
  - id: db
    type: tcp
    target: 127.0.0.1
    allow_private: true
    port: %d
  - id: pinger
    type: icmp
    target: 127.0.0.1
    allow_private: true
    count: 1
  - id: resolver
    type: dns
    target: example.com
    rich_metadata: dns
  - id: job
    type: script
    command: %s
  - id: heartbeat
    type: push
    interval: 30s
    push:
      token: push-token-0123456789abcdef0123456789
`, target.server.URL, port, script))

	ids := []string{"web", "db", "pinger", "resolver", "job"}
	h.waitFor("all five active monitor types in this fixture to run and report UP", func() bool {
		for _, id := range ids {
			if h.monitorState(id) != model.StateUp {
				return false
			}
		}
		return true
	})

	if got := h.resultCount(); got != len(ids) {
		t.Errorf("results = %d, want %d: every active type must execute", got, len(ids))
	}
	for _, id := range ids {
		rows := transitionsOf(t, h.db, model.KindMonitor, id)
		if len(rows) != 1 {
			t.Fatalf("%s transitions = %d, want 1: %+v", id, len(rows), rows)
		}
		if rows[0].from.Valid || rows[0].to != string(model.StateUp) || rows[0].cause != string(model.CauseCheck) {
			t.Errorf("%s transition = %q → %s cause %s, want (none) → UP/check",
				id, rows[0].from.String, rows[0].to, rows[0].cause)
		}
	}

	// §5.5: rich_metadata: dns records the parsed dig fields in the results
	// row; a monitor without it stores no metadata.
	md := resultMetadata(t, h.db, "resolver")
	for _, want := range []string{`"dns_status":"NOERROR"`, `"dns_server":"127.0.0.1"`, `"dns_answer_count":1`} {
		if !strings.Contains(md, want) {
			t.Errorf("resolver metadata = %q, want it to contain %s", md, want)
		}
	}
	if md := resultMetadata(t, h.db, "web"); md != "" {
		t.Errorf("web metadata = %q, want no rich metadata when rich_metadata is unset", md)
	}

	// §5.2: push is reported, not probed. By the time every active check has
	// completed, a push monitor that had been scheduled would already have been
	// dispatched at boot. It must have no timer, no result and no transition.
	view := monitorView(t, h.snapshot(), "heartbeat")
	if view.State != model.StateUnknown {
		t.Errorf("push state before its first heartbeat = %s, want UNKNOWN", view.State)
	}
	if !view.NextCheckAt.IsZero() {
		t.Errorf("push monitor next_check_at = %s, want the zero time: push is not scheduled", view.NextCheckAt)
	}
	if got := queryInt(t, h.db, `SELECT COUNT(*) FROM results WHERE monitor_id = 'heartbeat'`); got != 0 {
		t.Errorf("push results before its first heartbeat = %d, want 0", got)
	}
	if rows := transitionsOf(t, h.db, model.KindMonitor, "heartbeat"); len(rows) != 0 {
		t.Errorf("push transitions before its first heartbeat = %d, want 0: %+v", len(rows), rows)
	}
}

// twoCapYAML is two HTTP monitors against one target with a global cap of 1.
const twoCapYAML = `
risu:
  name: engine-test
  concurrency: 1

defaults:
  interval: 30s
  timeout: 20s

monitors:
  - id: a
    type: http
    url: %s
    allow_private: true
  - id: b
    type: http
    url: %s
    allow_private: true
`

// blockedTarget is an HTTP target that holds every request until release is
// closed while hold is set, and answers immediately otherwise. It reports how
// many requests were ever concurrent.
type blockedTarget struct {
	server     *httptest.Server
	hold       atomic.Bool
	entered    chan struct{}
	release    chan struct{}
	active     atomic.Int32
	maxActive  atomic.Int32
	enterOnce  sync.Once
	releaseOne sync.Once
}

func newBlockedTarget(t *testing.T) *blockedTarget {
	t.Helper()
	b := &blockedTarget{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := b.active.Add(1)
		defer b.active.Add(-1)
		for {
			old := b.maxActive.Load()
			if n <= old || b.maxActive.CompareAndSwap(old, n) {
				break
			}
		}
		if !b.hold.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		b.enterOnce.Do(func() { close(b.entered) })
		select {
		case <-b.release:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(b.server.Close)
	return b
}

func (b *blockedTarget) open() { b.releaseOne.Do(func() { close(b.release) }) }

// blocked reports whether the engine is holding the monitor due because it
// could not acquire a concurrency slot.
func (h *harness) blocked(id string) bool {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	return h.eng.monitors[id].blocked
}

// TestGlobalConcurrencyCapRunsLateOnce covers §3.1 and §7: with a global cap of
// one, the second due monitor cannot start, stays due (its next_check_at does
// not advance and it is not marked running), and runs exactly once, late, when
// the first execution frees the slot. The snapshot reports the lag.
func TestGlobalConcurrencyCapRunsLateOnce(t *testing.T) {
	target := newBlockedTarget(t)
	h := newHarness(t, fmt.Sprintf(twoCapYAML, target.server.URL, target.server.URL))

	// Let both monitors complete their boot execution first, so the saturation
	// case below is an ordinary missed slot rather than the boot slot (which
	// deliberately reports no lag, §7).
	h.waitFor("both boot checks to be recorded", func() bool { return h.resultCount() >= 2 })
	slot := h.nextCheckAt("b")
	h.waitFor("the next check timer", func() bool {
		return !h.isRunning("a") && !h.isRunning("b") && h.clk.HasTimerAt(slot)
	})

	// From now on the target holds requests: one monitor takes the only slot,
	// the other is due but cannot start.
	target.hold.Store(true)
	h.clk.Advance(interval + 10*time.Second)
	select {
	case <-target.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the held check never reached the target")
	}

	// Exactly one execution is in flight, and it is the first configured
	// monitor: acquisition is non-blocking and in configuration order.
	if got := target.active.Load(); got != 1 {
		t.Fatalf("concurrent executions = %d, want 1", got)
	}
	if !h.isRunning("a") || h.isRunning("b") {
		t.Fatalf("running = a:%v b:%v, want a:true b:false", h.isRunning("a"), h.isRunning("b"))
	}
	h.waitFor("the blocked monitor to be flagged", func() bool { return h.blocked("b") })
	if got := h.nextCheckAt("b"); !got.Equal(slot) {
		t.Errorf("next_check_at(b) = %s, want %s: a saturation-blocked monitor stays due", got, slot)
	}

	// Let both complete: b runs once, late, against the slot it missed.
	target.open()
	h.waitFor("both saturated checks to be recorded", func() bool { return h.resultCount() >= 4 })

	if got := target.maxActive.Load(); got != 1 {
		t.Errorf("peak concurrent executions = %d, want 1: the cap must hold", got)
	}
	if got := h.monitorState("a"); got != model.StateUp {
		t.Errorf("a state = %s, want UP", got)
	}
	if got := h.monitorState("b"); got != model.StateUp {
		t.Errorf("b state = %s, want UP", got)
	}
	// b ran once, late, against the slot it was promised.
	view := monitorView(t, h.snapshot(), "b")
	if view.SchedulerLag != 10*time.Second {
		t.Errorf("scheduler_lag(b) = %s, want 10s", view.SchedulerLag)
	}
	if n := h.resultCount(); n != 4 {
		t.Errorf("results = %d, want 4: a missed interval is skipped, not queued", n)
	}
}

// TestSaturatedSchedulerDoesNotBusySpin covers §7's "the loop must not spin":
// when every due monitor is blocked on a full concurrency cap, the run loop
// waits for a completion signal instead of arming a zero-delay timer. The
// assertion is that startDue is not re-entered while the saturation persists.
func TestSaturatedSchedulerDoesNotBusySpin(t *testing.T) {
	target := newBlockedTarget(t)
	target.hold.Store(true)
	var passes atomic.Int64
	h := newHarnessWith(t, fmt.Sprintf(twoCapYAML, target.server.URL, target.server.URL), func(e *Engine) {
		e.onStartDue = func() { passes.Add(1) }
	})

	select {
	case <-target.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first check never reached the target")
	}
	h.waitFor("the blocked monitor to be flagged", func() bool { return h.blocked("b") })

	// Everything that can run is running; the only other due monitor cannot
	// acquire a slot. A spinning loop would re-enter startDue thousands of
	// times a second; a correct one is parked on ctx/wake.
	time.Sleep(100 * time.Millisecond)
	before := passes.Load()
	time.Sleep(200 * time.Millisecond)
	if after := passes.Load(); after != before {
		t.Errorf("startDue re-entered %d times while every due monitor was saturation-blocked; want 0", after-before)
	}

	target.open()
	h.waitFor("both checks to be recorded", func() bool { return h.resultCount() >= 2 })
	if got := target.maxActive.Load(); got != 1 {
		t.Errorf("peak concurrent executions = %d, want 1", got)
	}
}

// TestSubprocessCapIsIndependentOfGlobalCap covers §3.1: script_concurrency
// bounds only the child-process subset. With a global cap of 3, a subprocess cap
// of 1 and two barrier scripts, only one script runs, the second stays blocked,
// and an HTTP monitor — which spawns no child — still runs.
//
// The scripts are deterministic barriers: each signals that it has started,
// then blocks on a release file the test creates, so no execution overlaps
// another unless the cap is broken. Each script records whether it acquired an
// exclusive mkdir lock; a violated cap would make the second script record
// OVERLAP, so the assertion is on the exact maximum overlap rather than on a
// sleep-based sample.
func TestSubprocessCapIsIndependentOfGlobalCap(t *testing.T) {
	target := newBlockedTarget(t)
	target.hold.Store(true)

	dir := t.TempDir()
	releasePath := filepath.Join(dir, "release")
	barrierScript := func(id string) string {
		return fmt.Sprintf(`#!/bin/sh
dir=%q
if mkdir "$dir/lock" 2>/dev/null; then
  echo START >> "$dir/%s.log"
  acquired=1
else
  echo OVERLAP >> "$dir/%s.log"
  acquired=0
fi
: > "$dir/%s.started"
while [ ! -e "$dir/release" ]; do sleep 0.02; done
if [ "$acquired" = 1 ]; then rmdir "$dir/lock" 2>/dev/null; fi
exit 0
`, dir, id, id, id)
	}

	s1 := filepath.Join(dir, "s1.sh")
	s2 := filepath.Join(dir, "s2.sh")
	writeExecutable(t, s1, barrierScript("s1"))
	writeExecutable(t, s2, barrierScript("s2"))

	h := newHarness(t, fmt.Sprintf(`
risu:
  name: engine-test
  concurrency: 3
  script_concurrency: 1

defaults:
  interval: 30s
  timeout: 20s

monitors:
  - id: s1
    type: script
    command: %s
  - id: s2
    type: script
    command: %s
  - id: web
    type: http
    url: %s
    allow_private: true
`, s1, s2, target.server.URL))

	// s1 has started, so it holds the only child-process slot. The HTTP monitor
	// runs alongside it: the caps are independent.
	h.waitFor("the first script to start and hold the subprocess slot", func() bool {
		_, err := os.Stat(filepath.Join(dir, "s1.started"))
		return err == nil
	})
	select {
	case <-target.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the HTTP monitor never ran while a script held the subprocess slot")
	}
	// s2 was attempted and denied the slot, so it never started.
	h.waitFor("the second script to be blocked", func() bool { return h.blocked("s2") })
	if !h.isRunning("s1") {
		t.Error("s1 is not running: the first script should hold the subprocess slot")
	}
	if h.isRunning("s2") {
		t.Error("s2 started while s1 held the only subprocess slot")
	}

	// Release the scripts; s2 runs only once s1 has finished and freed the slot.
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatalf("release scripts: %v", err)
	}
	h.waitFor("the second script to run after the slot is freed", func() bool {
		_, err := os.Stat(filepath.Join(dir, "s2.started"))
		return err == nil
	})
	target.open()
	h.waitFor("all three checks to finish", func() bool {
		return h.monitorState("s1") == model.StateUp &&
			h.monitorState("s2") == model.StateUp &&
			h.monitorState("web") == model.StateUp
	})

	// Exact maximum overlap: each script acquired the exclusive lock once, and
	// neither ever found it held. A broken cap would have recorded OVERLAP.
	for _, id := range []string{"s1", "s2"} {
		data, err := os.ReadFile(filepath.Join(dir, id+".log"))
		if err != nil {
			t.Fatalf("read %s log: %v", id, err)
		}
		log := string(data)
		if strings.Contains(log, "OVERLAP") {
			t.Errorf("%s recorded an overlap: script_concurrency is a hard cap (log %q)", id, log)
		}
		if got := strings.Count(log, "START"); got != 1 {
			t.Errorf("%s START records = %d, want 1 (log %q)", id, got, log)
		}
	}
	if got := h.resultCount(); got != 3 {
		t.Errorf("results = %d, want 3 (two scripts and one HTTP check)", got)
	}
}

// TestDNSHoldsSubprocessCap covers §3.1: the child-process cap applies to the
// dns check as well, because dig is a child process like ping and script. Two
// DNS monitors with script_concurrency: 1 must not run their dig concurrently:
// the first holds the slot, the second is blocked, and the exclusive lock
// proves no overlap ever occurred.
func TestDNSHoldsSubprocessCap(t *testing.T) {
	dir := t.TempDir()
	// The fake dig keys its barrier on the queried target, which the checker
	// passes as the value of -q, so one executable serves both monitors without
	// sharing state.
	digScript := fmt.Sprintf(`#!/bin/sh
id=
while [ "$#" -gt 0 ]; do
  case "$1" in
    -q) id="$2"; shift 2 ;;
    *) shift ;;
  esac
done
dir=%q
if mkdir "$dir/$id.lock" 2>/dev/null; then
  echo START >> "$dir/$id.log"
  acquired=1
else
  echo OVERLAP >> "$dir/$id.log"
  acquired=0
fi
: > "$dir/$id.started"
while [ ! -e "$dir/release" ]; do sleep 0.02; done
if [ "$acquired" = 1 ]; then rmdir "$dir/$id.lock" 2>/dev/null; fi
cat <<'RISU_DIG'
- type: MESSAGE
  message:
    socket_protocol: UDP
    response_address: "127.0.0.1"
    response_message_data:
      status: NOERROR
      flags: qr rd ra
      ANSWER: 1
      ANSWER_SECTION:
        - 'example.com. 300 IN A 93.184.216.34'
RISU_DIG
exit 0
`, dir)
	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "dig"), digScript)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	h := newHarness(t, `
risu:
  name: engine-test
  concurrency: 3
  script_concurrency: 1

defaults:
  interval: 30s
  timeout: 20s

monitors:
  - id: resolver-a
    type: dns
    target: a.example.com
  - id: resolver-b
    type: dns
    target: b.example.com
`)

	targets := []string{"a.example.com", "b.example.com"}
	started := func(target string) bool {
		_, err := os.Stat(filepath.Join(dir, target+".started"))
		return err == nil
	}
	h.waitFor("the first DNS check to start and hold the subprocess slot", func() bool {
		return started(targets[0]) || started(targets[1])
	})

	first, second := targets[0], targets[1]
	if !started(first) {
		first, second = second, first
	}
	monitorID := map[string]string{
		"a.example.com": "resolver-a",
		"b.example.com": "resolver-b",
	}
	h.waitFor("the second DNS check to be blocked on the subprocess slot", func() bool {
		return h.blocked(monitorID[second])
	})
	if !h.isRunning(monitorID[first]) {
		t.Errorf("%s is not running: the first DNS check should hold the subprocess slot", monitorID[first])
	}
	if h.isRunning(monitorID[second]) {
		t.Errorf("%s started while another dig held the only subprocess slot", monitorID[second])
	}

	// Release the barrier; the second dig runs only after the first has freed
	// the slot.
	if err := os.WriteFile(filepath.Join(dir, "release"), []byte("go"), 0o600); err != nil {
		t.Fatalf("release dig: %v", err)
	}
	h.waitFor("both DNS checks to finish", func() bool {
		return h.monitorState("resolver-a") == model.StateUp &&
			h.monitorState("resolver-b") == model.StateUp
	})

	for _, target := range targets {
		data, err := os.ReadFile(filepath.Join(dir, target+".log"))
		if err != nil {
			t.Fatalf("read %s log: %v", target, err)
		}
		log := string(data)
		if strings.Contains(log, "OVERLAP") {
			t.Errorf("%s recorded an overlap: dns counts against script_concurrency (log %q)", target, log)
		}
		if got := strings.Count(log, "START"); got != 1 {
			t.Errorf("%s START records = %d, want 1 (log %q)", target, got, log)
		}
	}
	if got := h.resultCount(); got != 2 {
		t.Errorf("results = %d, want 2 DNS checks", got)
	}
}

// newSweepHarness builds an engine without starting Run, so a test can drive
// sweepStale directly and deterministically. Checks never execute, so the
// observation age is whatever the test sets.
func newSweepHarness(t *testing.T, yaml string) *Engine {
	t.Helper()
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	eng, err := New(writeConfig(t, yaml), db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng
}

// observe marks a monitor as observed now with the given state, which is what
// one applied result does to the engine's bookkeeping.
func (e *Engine) observeAt(now clock.Mono, id string, st model.State) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.monitors[id]
	m.ms = state.MonitorState{State: st}
	m.observed = true
	m.observedMono = now
}

// stalenessYAML is a single-monitor configuration with staleness enabled and a
// max_age small enough for a test to step across exactly.
func stalenessYAML(maxAge string) string {
	return fmt.Sprintf(`
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: m
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: %s
`, maxAge)
}

// TestStalenessIsMonotonicNotWall covers §5.4.4/invariant 9: a wall-clock step,
// forward or backward, changes neither the state nor the age; only monotonic
// elapsed time can expire an observation.
func TestStalenessIsMonotonicNotWall(t *testing.T) {
	eng := newSweepHarness(t, stalenessYAML("30s"))
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	eng.observeAt(clk.Monotonic(), "m", model.StateUp)

	for _, wall := range []time.Time{base.Add(5 * time.Hour), base.Add(-5 * time.Hour)} {
		clk.SetWall(wall)
		if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
			t.Fatalf("sweep after SetWall(%s) = %d, want 0: a wall step must not expire an observation", wall, n)
		}
		if got := eng.monitors["m"].ms.State; got != model.StateUp {
			t.Fatalf("state = %s after a wall step, want UP", got)
		}
	}
	if n := queryInt(t, eng.st, `SELECT COUNT(*) FROM transitions`); n != 0 {
		t.Fatalf("transitions after wall steps = %d, want 0", n)
	}

	clk.Advance(31 * time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("sweep after Advance(31s) = %d, want 1", n)
	}
	if got := eng.monitors["m"].ms.State; got != model.StateUnknown {
		t.Errorf("state = %s, want UNKNOWN", got)
	}
}

// TestStalenessExactBoundary covers §5.4.4: an observation is stale only once
// it has aged PAST max_age. elapsed == max_age is not stale.
func TestStalenessExactBoundary(t *testing.T) {
	eng := newSweepHarness(t, stalenessYAML("30s"))
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	eng.observeAt(clk.Monotonic(), "m", model.StateUp)
	clk.Advance(30 * time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("sweep at elapsed == max_age = %d, want 0", n)
	}
	if got := eng.monitors["m"].ms.State; got != model.StateUp {
		t.Fatalf("state at the boundary = %s, want UP", got)
	}

	clk.Advance(time.Nanosecond)
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("sweep at elapsed > max_age = %d, want 1", n)
	}
	// One transition, cause staleness, from UP to UNKNOWN.
	rows := transitionsOf(t, eng.st, model.KindMonitor, "m")
	if len(rows) != 1 || rows[0].from.String != string(model.StateUp) ||
		rows[0].to != string(model.StateUnknown) || rows[0].cause != string(model.CauseStaleness) {
		t.Errorf("transitions = %+v, want one UP → UNKNOWN cause staleness", rows)
	}
}

// TestStalenessWritesNothingForDisabledOrUnknown covers the two exclusions of
// §5.4.4/§5.4.5: a disabled monitor is never aged, and an already-UNKNOWN
// monitor produces no second row.
func TestStalenessWritesNothingForDisabledOrUnknown(t *testing.T) {
	eng := newSweepHarness(t, `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: off
    type: http
    enabled: false
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 30s
  - id: unknown
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 30s
`)
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	eng.observeAt(clk.Monotonic(), "off", model.StateUp)
	eng.observeAt(clk.Monotonic(), "unknown", model.StateUnknown)
	clk.Advance(31 * time.Second)

	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("sweep = %d, want 0: neither a disabled nor an already-UNKNOWN monitor is aged", n)
	}
	if got := queryInt(t, eng.st, `SELECT COUNT(*) FROM transitions`); got != 0 {
		t.Errorf("transitions = %d, want 0", got)
	}
	if got := eng.monitors["off"].ms.State; got != model.StateUp {
		t.Errorf("disabled monitor state = %s, want it untouched", got)
	}
}

// TestStalenessWriteFaultRetries covers §3.2/invariant 4: a failed staleness
// transition keeps the previous state (and writes nothing), and the next tick
// retries it.
func TestStalenessWriteFaultRetries(t *testing.T) {
	eng := newSweepHarness(t, stalenessYAML("30s"))
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	eng.observeAt(clk.Monotonic(), "m", model.StateUp)
	clk.Advance(31 * time.Second)

	apply := eng.applyTransition
	var faults atomic.Int64
	eng.applyTransition = func(context.Context, model.Transition, *store.SinkWork) (int64, error) {
		faults.Add(1)
		return 0, fmt.Errorf("boom")
	}

	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("sweep with a failing write = %d, want 0", n)
	}
	if got := eng.monitors["m"].ms.State; got != model.StateUp {
		t.Errorf("state after a failed write = %s, want UP: a storage fault must not change state", got)
	}
	if got := queryInt(t, eng.st, `SELECT COUNT(*) FROM transitions`); got != 0 {
		t.Errorf("transitions after a failed write = %d, want 0", got)
	}

	eng.applyTransition = apply
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("retry sweep = %d, want 1", n)
	}
	if got := eng.monitors["m"].ms.State; got != model.StateUnknown {
		t.Errorf("state after the retry = %s, want UNKNOWN", got)
	}
	if got := faults.Load(); got != 1 {
		t.Errorf("applyTransition faults = %d, want 1", got)
	}
}

// TestUnknownBypassAfterStaleness covers §5.4.4/invariant 10: the first
// successful check after a staleness UNKNOWN resolves directly to UP without
// consuming recovery_threshold, even when that threshold is 10.
func TestUnknownBypassAfterStaleness(t *testing.T) {
	eng := newSweepHarness(t, `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: m
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 30s
    recovery_threshold: 10
`)
	clk := eng.clk.(*clock.Fake)
	ctx := context.Background()

	eng.observeAt(clk.Monotonic(), "m", model.StateDown)
	clk.Advance(31 * time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("sweep = %d, want 1", n)
	}
	if got := eng.monitors["m"].ms.State; got != model.StateUnknown {
		t.Fatalf("state = %s, want UNKNOWN", got)
	}

	eng.applyOutcome(ctx, eng.monitors["m"], eng.monitors["m"].cfg, clk.Now(), check.Outcome{
		OK: true, Class: model.ResultOK, Latency: time.Millisecond,
	})
	if got := eng.monitors["m"].ms.State; got != model.StateUp {
		t.Errorf("state after one success = %s, want UP: UNKNOWN bypasses hysteresis", got)
	}
	rows := transitionsOf(t, eng.st, model.KindMonitor, "m")
	if len(rows) != 2 {
		t.Fatalf("transitions = %d, want 2: %+v", len(rows), rows)
	}
	if last := rows[1]; last.from.String != string(model.StateUnknown) || last.to != string(model.StateUp) {
		t.Errorf("recovery transition = %q → %s, want UNKNOWN → UP", last.from.String, last.to)
	}
}

// TestBootAgingExpiresPersistedObservation covers §5.4.4 "Boot": before the
// first snapshot, a restored UP/DOWN observation older than max_age becomes
// UNKNOWN with cause staleness, closing its interval in the same transaction; a
// fresh observation is kept and its residual age continues on the monotonic
// axis.
func TestBootAgingExpiresPersistedObservation(t *testing.T) {
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	seedDown := func(id string, at time.Time) {
		t.Helper()
		if _, err := db.ApplyTransition(ctx, model.Transition{
			ResourceKind: model.KindMonitor, ResourceID: id,
			ToState: model.StateDown, At: at, ConfigGeneration: 1, Cause: model.CauseCheck,
		}); err != nil {
			t.Fatalf("seed %s transition: %v", id, err)
		}
		if err := db.RecordCheck(ctx, store.CheckResult{
			MonitorID: id, At: at, Class: model.ResultAssertionFailed, OK: false,
		}); err != nil {
			t.Fatalf("seed %s result: %v", id, err)
		}
	}
	seedDown("old", base.Add(-10*time.Minute))
	seedDown("fresh", base.Add(-5*time.Second))

	eng, err := New(writeConfig(t, `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s
  max_age: 30s

monitors:
  - id: old
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
  - id: fresh
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
`), db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// The first snapshot is already aged: no check has run yet.
	snap, err := eng.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if got := monitorView(t, snap, "old").State; got != model.StateUnknown {
		t.Errorf("old state in the first snapshot = %s, want UNKNOWN", got)
	}
	if got := monitorView(t, snap, "fresh").State; got != model.StateDown {
		t.Errorf("fresh state in the first snapshot = %s, want DOWN", got)
	}

	// The staleness transition is durable and carries the cause, and the
	// interval it leaves was closed in the same transaction.
	rows := transitionsOf(t, db, model.KindMonitor, "old")
	if len(rows) != 2 {
		t.Fatalf("old transitions = %d, want 2 (seeded DOWN + boot staleness): %+v", len(rows), rows)
	}
	staleRow := rows[1]
	if staleRow.from.String != string(model.StateDown) || staleRow.to != string(model.StateUnknown) {
		t.Errorf("boot transition = %q → %s, want DOWN → UNKNOWN", staleRow.from.String, staleRow.to)
	}
	if staleRow.cause != string(model.CauseStaleness) {
		t.Errorf("boot transition cause = %q, want staleness", staleRow.cause)
	}
	intervals := intervalsOf(t, db, model.KindMonitor, "old")
	if len(intervals) != 2 {
		t.Fatalf("old intervals = %d, want 2: %+v", len(intervals), intervals)
	}
	if intervals[0].state != string(model.StateDown) || intervals[0].end.String != staleRow.at {
		t.Errorf("closed interval = %+v, want the DOWN interval closed at %s", intervals[0], staleRow.at)
	}
	if intervals[1].state != string(model.StateUnknown) || intervals[1].end.Valid {
		t.Errorf("open interval = %+v, want an open UNKNOWN interval", intervals[1])
	}

	// The fresh monitor keeps the residual: it has 5s of its 30s max_age
	// already elapsed, so it expires after 25 more monotonic seconds, not 30.
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("sweep immediately after boot = %d, want 0", n)
	}
	clk.Advance(25 * time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 0 {
		t.Fatalf("sweep at elapsed == max_age from boot = %d, want 0 (the boundary is exclusive)", n)
	}
	clk.Advance(time.Second)
	if n := eng.sweepStale(ctx, clk.Now()); n != 1 {
		t.Fatalf("sweep after the residual expired = %d, want 1", n)
	}
	if got := eng.monitors["fresh"].ms.State; got != model.StateUnknown {
		t.Errorf("fresh state after the residual expired = %s, want UNKNOWN", got)
	}
}

// TestBootAgingSkipsDisabledAndStalenessOff covers §5.4.5 and §5.4.2 at boot: a
// disabled monitor is never expired, and max_age: 0 keeps the restored state
// indefinitely.
func TestBootAgingSkipsDisabledAndStalenessOff(t *testing.T) {
	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	for _, id := range []string{"off", "forever"} {
		if _, err := db.ApplyTransition(ctx, model.Transition{
			ResourceKind: model.KindMonitor, ResourceID: id,
			ToState: model.StateDown, At: base.Add(-10 * time.Minute), ConfigGeneration: 1, Cause: model.CauseCheck,
		}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	eng, err := New(writeConfig(t, `
risu:
  name: engine-test

defaults:
  interval: 5s
  timeout: 1s

monitors:
  - id: off
    type: http
    enabled: false
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 30s
  - id: forever
    type: http
    url: http://127.0.0.1:1/health
    allow_private: true
    max_age: 0
`), db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if n := queryInt(t, db, `SELECT COUNT(*) FROM transitions`); n != 2 {
		t.Errorf("transitions after boot = %d, want the 2 seeded rows: neither monitor may be aged", n)
	}
	if got := eng.monitors["off"].ms.State; got != model.StateDown {
		t.Errorf("disabled monitor state = %s, want its restored state", got)
	}
	if got := eng.monitors["forever"].ms.State; got != model.StateDown {
		t.Errorf("max_age: 0 monitor state = %s, want its restored state", got)
	}
}

func TestReloadEnablesExpiryFromPersistedObservation(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("enabled_at_boot=%t", enabled), func(t *testing.T) {
			eng, db, clk, _ := newReconfigureEngine(t, stalenessYAML("0"))
			reconfigureApply(t, eng, eng.monitors["m"], clk.Now(), true)
			clk.Advance(25 * time.Second)
			cfg := writeConfig(t, stalenessYAML("0")+fmt.Sprintf("    enabled: %t\n", enabled))
			restarted, err := New(cfg, db, bus.New(), clk, testLogger())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := restarted.Reconfigure(t.Context(), writeConfig(t, stalenessYAML("30s"))); err != nil {
				t.Fatal(err)
			}
			clk.Advance(5 * time.Second)
			restarted.sweepStale(t.Context(), clk.Now())
			if got := restarted.monitors["m"].ms.State; got != model.StateUp {
				t.Fatalf("state at max_age = %s, want UP", got)
			}
			clk.Advance(time.Second)
			restarted.sweepStale(t.Context(), clk.Now())
			if got := restarted.monitors["m"].ms.State; got != model.StateUnknown {
				t.Fatalf("state 31s after observation = %s, want UNKNOWN", got)
			}
		})
	}

	t.Run("already_expired_at_boot", func(t *testing.T) {
		eng, db, clk, _ := newReconfigureEngine(t, stalenessYAML("0"))
		reconfigureApply(t, eng, eng.monitors["m"], clk.Now(), true)
		clk.Advance(time.Hour)
		restarted, err := New(writeConfig(t, stalenessYAML("0")), db, bus.New(), clk, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		if got := restarted.monitors["m"].ms.State; got != model.StateUp {
			t.Fatalf("state at boot with max_age 0 = %s, want UP", got)
		}
		if _, err := restarted.Reconfigure(t.Context(), writeConfig(t, stalenessYAML("30s"))); err != nil {
			t.Fatal(err)
		}
		restarted.sweepStale(t.Context(), clk.Now())
		if got := restarted.monitors["m"].ms.State; got != model.StateUnknown {
			t.Fatalf("state after reload to max_age 30s = %s, want UNKNOWN", got)
		}
	})

	t.Run("disabled_pruned_results_fallback_to_interval_start", func(t *testing.T) {
		clk := clock.NewFake(base)
		db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		// Seed only the open UP transition with no result rows so boot falls
		// back to intervalStart when computing the persisted observation age.
		if _, err := db.ApplyTransition(t.Context(), model.Transition{
			ResourceKind: model.KindMonitor, ResourceID: "m",
			ToState: model.StateUp, At: base, ConfigGeneration: 1, Cause: model.CauseCheck,
		}); err != nil {
			t.Fatalf("seed transition: %v", err)
		}
		clk.Advance(25 * time.Second)
		cfg := writeConfig(t, stalenessYAML("0")+"    enabled: false\n")
		restarted, err := New(cfg, db, bus.New(), clk, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restarted.Reconfigure(t.Context(), writeConfig(t, stalenessYAML("30s"))); err != nil {
			t.Fatal(err)
		}
		clk.Advance(5 * time.Second)
		restarted.sweepStale(t.Context(), clk.Now())
		if got := restarted.monitors["m"].ms.State; got != model.StateUp {
			t.Fatalf("state at max_age from interval start = %s, want UP", got)
		}
		clk.Advance(time.Second)
		restarted.sweepStale(t.Context(), clk.Now())
		if got := restarted.monitors["m"].ms.State; got != model.StateUnknown {
			t.Fatalf("state 31s after interval start = %s, want UNKNOWN", got)
		}
	})

	t.Run("backward_clock_skew_at_boot_clamps_age_to_zero", func(t *testing.T) {
		eng, db, clk, _ := newReconfigureEngine(t, stalenessYAML("0"))
		reconfigureApply(t, eng, eng.monitors["m"], clk.Now(), true)
		clk.SetWall(base.Add(-10 * time.Minute))
		restarted, err := New(writeConfig(t, stalenessYAML("0")), db, bus.New(), clk, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restarted.Reconfigure(t.Context(), writeConfig(t, stalenessYAML("30s"))); err != nil {
			t.Fatal(err)
		}
		clk.Advance(30 * time.Second)
		restarted.sweepStale(t.Context(), clk.Now())
		if got := restarted.monitors["m"].ms.State; got != model.StateUp {
			t.Fatalf("state at 30s after clamped boot age = %s, want UP", got)
		}
		clk.Advance(time.Second)
		restarted.sweepStale(t.Context(), clk.Now())
		if got := restarted.monitors["m"].ms.State; got != model.StateUnknown {
			t.Fatalf("state 31s after clamped boot age = %s, want UNKNOWN", got)
		}
	})
}

// TestStalePassRunsUnderRun covers the wiring of §5.4.4: Run starts the stale
// pass exactly once, and on its cadence it expires an observation that no check
// refreshes, with cause staleness.
func TestStalePassRunsUnderRun(t *testing.T) {
	target := newFlakyTarget(t, true)

	// A long interval means no check refreshes the observation after boot; a
	// short max_age makes the expiry reachable by stepping the fake clock.
	h := newHarness(t, fmt.Sprintf(`
risu:
  name: engine-test

defaults:
  interval: 1h
  timeout: 1s

monitors:
  - id: web
    type: http
    url: %s
    allow_private: true
    max_age: 5s
`, target.server.URL))

	h.waitFor("the boot check to observe UP", func() bool { return h.monitorState("web") == model.StateUp })

	// Step the clock in cadence-sized increments until the pass expires the
	// observation; the check is not due for an hour.
	for i := 0; i < 20 && h.monitorState("web") != model.StateUnknown; i++ {
		h.clk.Advance(time.Second)
		poll(func() bool { return h.monitorState("web") == model.StateUnknown }, 250*time.Millisecond)
	}
	if got := h.monitorState("web"); got != model.StateUnknown {
		t.Fatalf("state = %s, want UNKNOWN: the run loop must start the staleness pass", got)
	}

	rows := transitionsOf(t, h.db, model.KindMonitor, "web")
	last := rows[len(rows)-1]
	if last.to != string(model.StateUnknown) || last.cause != string(model.CauseStaleness) {
		t.Errorf("last transition = %s cause %s, want UNKNOWN/staleness", last.to, last.cause)
	}
}
