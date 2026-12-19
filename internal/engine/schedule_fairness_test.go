package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/bus"
	"github.com/sodawithoutsparkles/uptime-risu/internal/clock"
	"github.com/sodawithoutsparkles/uptime-risu/internal/store"
)

// fairnessYAML is the shape of the starvation defect: two monitors that are due
// at the same instant, one global concurrency slot, and a timeout equal to the
// interval, so the monitor holding the slot can still be working when its own
// next slot becomes due.
const fairnessYAML = `
risu:
  name: engine-test
  concurrency: 1

defaults:
  interval: 30s
  timeout: 30s

monitors:
  - id: hog
    type: http
    url: %s
    allow_private: true
  - id: fast
    type: http
    url: %s
    allow_private: true
`

// newAdmissionEngine builds an engine the harness way (real loader, fake clock,
// temporary store) but does not start Run, so the test can drive startDue
// itself.
//
// Driving the admission pass directly is what makes the starvation window
// deterministic: the defect is that a monitor which just used the only slot is
// re-admitted ahead of a monitor that has been waiting since before that
// execution. In the Run loop the clock must move between the execution's
// completion and the wake-driven pass, and clock.Fake cannot be advanced inside
// that window without racing the loop.
func newAdmissionEngine(t *testing.T, yaml string) (*Engine, *clock.Fake, *store.DB) {
	t.Helper()

	clk := clock.NewFake(base)
	db, err := store.OpenWithClock(filepath.Join(t.TempDir(), "risu.db"), clk)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	eng, err := New(writeConfig(t, yaml), db, bus.New(), clk, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return eng, clk, db
}

// TestAdmissionScanRotatesPastTheMonitorThatJustRan reproduces the starvation
// defect of §7: with a global concurrency of one, startDue always scanned the
// monitor order from the first element, so the monitor at the head of the order
// re-admitted itself on every pass in which it was due. A monitor later in the
// order whose check timed out at its interval therefore never got the slot.
//
// The test admits [hog, fast] once with the hog holding the only slot, moves the
// clock to the hog's next slot, lets the first execution finish, and runs the
// next admission pass. That pass must start fast; starting the hog again is the
// defect.
func TestAdmissionScanRotatesPastTheMonitorThatJustRan(t *testing.T) {
	hogTarget := newBlockedTarget(t)
	hogTarget.hold.Store(true)
	fastTarget := newBlockedTarget(t)
	fastTarget.hold.Store(true)

	eng, clk, db := newAdmissionEngine(t, fmt.Sprintf(fairnessYAML, hogTarget.server.URL, fastTarget.server.URL))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		eng.wg.Wait()
	})

	running := func(id string) bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.monitors[id].running
	}
	hogResults := func() int {
		return queryInt(t, db, `SELECT COUNT(*) FROM results WHERE monitor_id = 'hog'`)
	}

	// First admission pass: both monitors are due, the single slot goes to the
	// first in configuration order, and the other stays due but blocked.
	eng.startDue(ctx)
	select {
	case <-hogTarget.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the hog's first execution never reached the target")
	}
	if got := running("fast"); got {
		t.Fatal("fast started while the hog held the only slot")
	}

	// Time reaches the hog's own next slot while its first execution is still
	// in flight. Nothing is admitted yet: the hog is running and fast is
	// saturation-blocked, so the loop has no timer to fire.
	clk.Advance(interval)

	// The first execution finishes, freeing the slot at the exact instant the
	// hog's next slot is due. Both monitors are now due.
	hogTarget.open()
	if !poll(func() bool { return !running("hog") }, 5*time.Second) {
		t.Fatal("the hog's first execution did not finish")
	}

	// Second admission pass. The slot must go to fast, which has been due since
	// before the hog's first execution ran, not back to the hog.
	eng.startDue(ctx)

	if got := running("fast"); !got {
		t.Fatalf("fast was not admitted: the freed slot went back to the monitor that just ran (hog results = %d)", hogResults())
	}
	if got := running("hog"); got {
		t.Error("the hog started again while fast was due and waiting")
	}
	if got := hogResults(); got != 1 {
		t.Errorf("hog executions = %d, want 1: a saturated monitor must not take the slot twice while a due monitor waits", got)
	}
}

// blockedFirstYAML is the shape of the blocked-monitor starvation defect: the
// global cap leaves room for fast, which needs no subprocess slot, while the
// subprocess cap is fully consumed by slow, and waiting is due behind both.
const blockedFirstYAML = `
risu:
  name: engine-test
  concurrency: 2
  script_concurrency: 1

defaults:
  interval: 30s
  timeout: 20s

monitors:
  - id: slow
    type: script
    command: %s
  - id: waiting
    type: script
    command: %s
  - id: fast
    type: http
    url: %s
    allow_private: true
`

// TestAdmissionStartsAtTheBlockedMonitor reproduces the D11.1 starvation: a
// due monitor that cannot get the subprocess slot must not be skipped over by
// an admission later in the same pass. With concurrency 2, script_concurrency
// 1 and order [slow script, waiting script, fast HTTP], fast is admitted using
// the second global slot while waiting is blocked on the subprocess slot. If
// the cursor then resumes after the last admission (fast), fast's index wraps
// the scan back to slow, and slow — due again the moment it finishes — takes
// the subprocess slot ahead of waiting on every pass. Waiting never runs.
//
// The test drives startDue directly (as the admission test above does), so the
// interleaving is deterministic: hold slow, let fast run twice, release slow,
// and assert the next pass starts waiting rather than slow.
func TestAdmissionStartsAtTheBlockedMonitor(t *testing.T) {
	dir := t.TempDir()
	barrierScript := func(id, release string) string {
		return fmt.Sprintf(`#!/bin/sh
: > %q
while [ ! -e %q ]; do sleep 0.02; done
exit 0
`, filepath.Join(dir, id+".started"), release)
	}
	slowRelease := filepath.Join(dir, "slow.release")
	waitingRelease := filepath.Join(dir, "waiting.release")
	slowScript := filepath.Join(dir, "slow.sh")
	waitingScript := filepath.Join(dir, "waiting.sh")
	writeExecutable(t, slowScript, barrierScript("slow", slowRelease))
	writeExecutable(t, waitingScript, barrierScript("waiting", waitingRelease))

	fastTarget := newBlockedTarget(t)
	fastTarget.hold.Store(true)

	eng, clk, db := newAdmissionEngine(t, fmt.Sprintf(blockedFirstYAML, slowScript, waitingScript, fastTarget.server.URL))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		// Let any script still parked in its barrier leave before the drain.
		if err := os.WriteFile(waitingRelease, []byte("go"), 0o600); err != nil {
			t.Errorf("release waiting script: %v", err)
		}
		if err := os.WriteFile(slowRelease, []byte("go"), 0o600); err != nil {
			t.Errorf("release slow script: %v", err)
		}
		cancel()
		eng.wg.Wait()
	})

	running := func(id string) bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.monitors[id].running
	}
	blocked := func(id string) bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.monitors[id].blocked
	}
	started := func(id string) bool {
		_, err := os.Stat(filepath.Join(dir, id+".started"))
		return err == nil
	}
	results := func(id string) int {
		return queryInt(t, db, `SELECT COUNT(*) FROM results WHERE monitor_id = ?`, id)
	}

	// First pass: every monitor is due. slow takes the only subprocess slot,
	// waiting cannot get one, and fast takes the second global slot.
	eng.startDue(ctx)
	if !poll(func() bool { return started("slow") }, 5*time.Second) {
		t.Fatal("the slow script never started")
	}
	select {
	case <-fastTarget.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the HTTP monitor never started")
	}
	if !blocked("waiting") {
		t.Fatal("waiting is not flagged as blocked on the subprocess slot")
	}
	if running("waiting") {
		t.Fatal("waiting started while slow held the only subprocess slot")
	}

	// fast finishes and frees one global slot; slow still holds the
	// subprocess slot. Time reaches the next interval, so fast is due again
	// and is admitted in the second pass while waiting is still blocked.
	fastTarget.open()
	if !poll(func() bool { return !running("fast") }, 5*time.Second) {
		t.Fatal("the HTTP check did not finish")
	}
	clk.Advance(interval)
	eng.startDue(ctx)
	if !poll(func() bool { return results("fast") == 2 }, 5*time.Second) {
		t.Fatalf("fast was not admitted in the second pass (results = %d)", results("fast"))
	}
	if !blocked("waiting") {
		t.Fatal("waiting stopped being flagged blocked while it still could not start")
	}

	// Release slow. Its next slot is due at this same instant, so a scan that
	// resumes at the head of the order re-admits it ahead of waiting. The scan
	// must resume at waiting — the monitor that was due and blocked — instead.
	// waiting blocks on its own release, so it keeps the subprocess slot for
	// the rest of the test and slow cannot be admitted behind it.
	if err := os.WriteFile(slowRelease, []byte("go"), 0o600); err != nil {
		t.Fatalf("release slow script: %v", err)
	}
	if !poll(func() bool { return !running("slow") }, 5*time.Second) {
		t.Fatal("the slow script did not finish")
	}

	eng.startDue(ctx)
	if !running("waiting") {
		t.Fatalf("waiting was not admitted after slow released the subprocess slot (slow results = %d, fast results = %d)",
			results("slow"), results("fast"))
	}
	if !poll(func() bool { return started("waiting") }, 5*time.Second) {
		t.Fatal("the waiting script was admitted but never ran")
	}
	if got := results("slow"); got != 1 {
		t.Errorf("slow executions = %d, want 1: slow was re-admitted ahead of the monitor that had been blocked", got)
	}
	if running("slow") {
		t.Error("slow is running again: the freed subprocess slot went back to the monitor that had just run instead of waiting")
	}
	if !blocked("slow") {
		t.Error("slow is not flagged blocked: waiting should hold the subprocess slot now")
	}
}

// rotationFirstYAML is the shape of the scan-order starvation defect: three
// monitors due together with one global slot. The two blocking monitors are
// first in configuration order; the fast one is last.
const rotationFirstYAML = `
risu:
  name: engine-test
  concurrency: 1

defaults:
  interval: 30s
  timeout: 20s

monitors:
  - id: slow-a
    type: http
    url: %s
    allow_private: true
  - id: slow-b
    type: http
    url: %s
    allow_private: true
  - id: fast
    type: http
    url: %s
    allow_private: true
`

// TestAdmissionResumesAtTheFirstBlockedMonitorInScanOrder reproduces the W12.1
// starvation: with a global concurrency of one and order [slow-a, slow-b, fast],
// both blocking monitors are always due when a slot frees, so selecting the
// lowest blocked configuration index as the next cursor always resumed at
// slow-a or slow-b. fast, which is blocked at a higher index, never became the
// cursor and never ran.
//
// The test drives startDue directly and holds each target, so the interleaving
// is deterministic. Each pass frees exactly one slot; within three admissions
// every monitor must have run once, including the last in scan order.
func TestAdmissionResumesAtTheFirstBlockedMonitorInScanOrder(t *testing.T) {
	aTarget := newBlockedTarget(t)
	aTarget.hold.Store(true)
	bTarget := newBlockedTarget(t)
	bTarget.hold.Store(true)
	cTarget := newBlockedTarget(t)
	cTarget.hold.Store(true)

	eng, clk, db := newAdmissionEngine(t, fmt.Sprintf(rotationFirstYAML,
		aTarget.server.URL, bTarget.server.URL, cTarget.server.URL))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		// Release every target so no check is parked in its handler at drain.
		aTarget.open()
		bTarget.open()
		cTarget.open()
		cancel()
		eng.wg.Wait()
	})

	running := func(id string) bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.monitors[id].running
	}
	blocked := func(id string) bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.monitors[id].blocked
	}
	results := func(id string) int {
		return queryInt(t, db, `SELECT COUNT(*) FROM results WHERE monitor_id = ?`, id)
	}
	entered := func(target *blockedTarget) bool {
		select {
		case <-target.entered:
			return true
		default:
			return false
		}
	}

	// First pass: slow-a takes the only slot; slow-b and fast stay due and
	// blocked. The scan resumes at slow-b, the first blocked monitor in scan
	// order.
	eng.startDue(ctx)
	if !poll(func() bool { return entered(aTarget) }, 5*time.Second) {
		t.Fatal("slow-a never started")
	}
	if running("slow-b") || running("fast") {
		t.Fatal("a monitor started while slow-a held the only slot")
	}
	if !blocked("slow-b") || !blocked("fast") {
		t.Fatal("the due monitors behind slow-a are not flagged blocked")
	}

	// slow-a finishes, freeing the slot. Time reaches its own next slot, so it
	// is due again in the next pass; slow-b is still due from the boot slot.
	aTarget.open()
	if !poll(func() bool { return !running("slow-a") }, 5*time.Second) {
		t.Fatal("slow-a did not finish")
	}
	clk.Advance(interval)

	// Second pass: the cursor resumed at slow-b, so slow-b is admitted. slow-a,
	// due again and blocked, is at the lowest configuration index — the scan
	// order, not the index, must pick the next cursor.
	eng.startDue(ctx)
	if !poll(func() bool { return entered(bTarget) }, 5*time.Second) {
		t.Fatal("slow-b was not admitted after slow-a freed the slot")
	}
	if running("slow-a") {
		t.Errorf("slow-a was re-admitted ahead of the monitors that waited behind it (results = %d)", results("slow-a"))
	}
	if running("fast") {
		t.Fatal("fast started while slow-b held the only slot")
	}
	if !blocked("fast") {
		t.Fatal("fast stopped being flagged blocked while it still could not start")
	}

	// slow-b finishes. The first blocked monitor in the scan order that started
	// at slow-b is fast (slow-a comes after it only by wrapping), so the next
	// pass must resume at fast rather than at the lowest blocked index.
	bTarget.open()
	if !poll(func() bool { return !running("slow-b") }, 5*time.Second) {
		t.Fatal("slow-b did not finish")
	}

	// Third pass: fast is admitted. With the lowest-index rule the cursor
	// returned to slow-a and fast never ran.
	eng.startDue(ctx)
	if !poll(func() bool { return entered(cTarget) }, 5*time.Second) {
		t.Fatalf("fast was starved: it was not admitted within three passes (results = %d)", results("fast"))
	}
	if !running("fast") {
		t.Fatal("fast was admitted but is not running")
	}

	// Let fast finish so the result is recorded; all three monitors must have
	// run exactly once by now.
	cTarget.open()
	if !poll(func() bool { return results("fast") == 1 }, 5*time.Second) {
		t.Fatalf("fast results = %d, want 1", results("fast"))
	}
	if got := results("slow-a"); got != 1 {
		t.Errorf("slow-a results = %d, want 1", got)
	}
	if got := results("slow-b"); got != 1 {
		t.Errorf("slow-b results = %d, want 1", got)
	}
}
