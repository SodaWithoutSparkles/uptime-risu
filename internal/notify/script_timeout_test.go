package notify

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// deliverScriptForTest runs one delivery against a shell script destination.
func deliverScriptForTest(t *testing.T, timeout time.Duration, script string) error {
	t.Helper()
	dest := &config.Destination{
		ID:      "script",
		Type:    config.DestinationTypeScript,
		Command: "sh",
		Args:    []string{"-c", script},
		Timeout: timeout,
	}
	d := &Dispatcher{log: discardLogger()}
	return d.deliverScript(context.Background(),
		delivery{destination: dest, data: testData(model.KindMonitor, "web", model.StateUp, model.StateDown), payload: `{}`})
}

// readPID reads a pid written by a test script.
func readPID(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", b, err)
	}
	return pid
}

// waitPIDGone waits until the process no longer exists. A process-group kill
// should reap it promptly; the bounded wait keeps a leaked child from hanging
// the test forever.
func waitPIDGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := exec.Command("sh", "-c", fmt.Sprintf("kill -0 %d 2>/dev/null", pid)).Run(); err != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process %d still running after the delivery returned", pid)
}

// TestDeliverScriptExitZeroWithLingeringGrandchild covers the WaitDelay fix: a
// script that exits 0 while a backgrounded grandchild inherits stdout must still
// be a successful delivery, must return promptly rather than waiting out the
// deadline, and must not leave the grandchild running.
func TestDeliverScriptExitZeroWithLingeringGrandchild(t *testing.T) {
	dir := t.TempDir()
	childFile := filepath.Join(dir, "child.pid")
	// The shell backgrounds a long sleep (which inherits stdout) and exits 0
	// immediately: without WaitDelay, Run would block until the timeout.
	script := fmt.Sprintf("sleep 30 &\necho $! > %s\nexit 0", shellQuote(childFile))

	start := time.Now()
	err := deliverScriptForTest(t, 5*time.Second, script)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("deliverScript: %v, want the exit-0 delivery to succeed", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("deliverScript took %s, want well under the 5s timeout (WaitDelay is %s)", elapsed, scriptWaitDelay)
	}
	// The lingering process group is reaped, so the grandchild does not outlive
	// the attempt.
	waitPIDGone(t, readPID(t, childFile))
}

// TestDeliverScriptNonZeroExitWithLingeringGrandchild covers the non-zero half
// of the WaitDelay cleanup: a script that exits 1 while a backgrounded
// grandchild inherits stdout must still fail promptly and must not leave the
// grandchild running. os/exec surfaces this case as an *exec.ExitError, not
// exec.ErrWaitDelay.
func TestDeliverScriptNonZeroExitWithLingeringGrandchild(t *testing.T) {
	dir := t.TempDir()
	childFile := filepath.Join(dir, "child.pid")
	script := fmt.Sprintf("sleep 30 &\necho $! > %s\nexit 1", shellQuote(childFile))

	start := time.Now()
	err := deliverScriptForTest(t, 5*time.Second, script)
	elapsed := time.Since(start)

	mustErr(t, err)
	if !strings.Contains(err.Error(), "exit status 1") {
		t.Errorf("error = %v, want the non-zero exit status", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("deliverScript took %s, want well under the 5s timeout (WaitDelay is %s)", elapsed, scriptWaitDelay)
	}
	waitPIDGone(t, readPID(t, childFile))
}

// TestDeliverScriptTimeoutReturnsPromptly covers the timeout path: a script
// that outlives its destination timeout fails as a timeout and returns promptly
// with the whole process group killed.
func TestDeliverScriptTimeoutReturnsPromptly(t *testing.T) {
	dir := t.TempDir()
	childFile := filepath.Join(dir, "child.pid")
	// A backgrounded grandchild inherits stdout, so killing only the direct
	// child would leave the pipe open and block Run.
	script := fmt.Sprintf("sleep 30 &\necho $! > %s\nwait", shellQuote(childFile))

	start := time.Now()
	err := deliverScriptForTest(t, 200*time.Millisecond, script)
	elapsed := time.Since(start)

	mustErr(t, err)
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %v, want a timeout", err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("deliverScript took %s, want a prompt return after the 200ms timeout", elapsed)
	}
	waitPIDGone(t, readPID(t, childFile))
}

// TestDeliverScriptKilledGroupLeavesNoBlockingChild covers the third cleanup
// requirement: a killed script's process group leaves no zombie or lingering
// child that blocks the caller, so the call returns and the pid is gone.
func TestDeliverScriptKilledGroupLeavesNoBlockingChild(t *testing.T) {
	dir := t.TempDir()
	childFile := filepath.Join(dir, "child.pid")
	// The direct process writes its child's pid, then both sleep. The timeout
	// kills the group; without a group kill the grandchild keeps stdout open
	// and the delivery would stall.
	script := fmt.Sprintf("sleep 30 &\necho $! > %s\nsleep 30", shellQuote(childFile))

	returned := make(chan error, 1)
	go func() { returned <- deliverScriptForTest(t, 200*time.Millisecond, script) }()

	select {
	case err := <-returned:
		mustErr(t, err)
		if !strings.Contains(err.Error(), "timed out") {
			t.Errorf("error = %v, want a timeout", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("deliverScript did not return within 3s of the timeout")
	}

	waitPIDGone(t, readPID(t, childFile))
}
