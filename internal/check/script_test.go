//go:build unix

// Unit tests for the script checker.
//
// Every expectation is a transcription of docs/development/spec.md §5.3 (script execution
// contract), §5.4.3 (execution errors are DOWN; result_class is a diagnostic)
// and §3.1 (bounded output, deadlines). The tests write real /bin/sh scripts
// into t.TempDir() and invoke them by absolute path.
package check

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// writeScript creates an executable /bin/sh script in a fresh temp dir and
// returns its absolute path.
func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "check.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	// WriteFile honours the umask; make the executable bit explicit.
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("chmod script: %v", err)
	}
	return path
}

func TestScript_ExitCodes(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    model.ResultClass
		wantErr string
	}{
		{name: "exit 0", body: "exit 0", want: model.ResultOK},
		{name: "exit 1", body: "exit 1", want: model.ResultAssertionFailed, wantErr: "1"},
		{name: "exit 70", body: "exit 70", want: model.ResultAssertionFailed, wantErr: "70"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := Script(context.Background(), ScriptCheck{
				Command: writeScript(t, tt.body),
				Timeout: 2 * time.Second,
			})
			checkClass(t, o, tt.want)
			if tt.wantErr != "" && !strings.Contains(o.Err, tt.wantErr) {
				t.Errorf("Err = %q, want it to contain %q", o.Err, tt.wantErr)
			}
			if tt.want == model.ResultOK && o.Err != "" {
				t.Errorf("Err = %q, want empty on success", o.Err)
			}
			if o.Latency <= 0 {
				t.Errorf("Latency = %s, want > 0", o.Latency)
			}
		})
	}
}

func TestScript_StartFailures(t *testing.T) {
	nonExecutable := filepath.Join(t.TempDir(), "not-executable.sh")
	if err := os.WriteFile(nonExecutable, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(nonExecutable, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	badInterpreter := filepath.Join(t.TempDir(), "bad-interp.sh")
	if err := os.WriteFile(badInterpreter, []byte("#!/nonexistent/interp\n"), 0o755); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(badInterpreter, 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	missing := filepath.Join(t.TempDir(), "does-not-exist")

	tests := []struct {
		name   string
		script ScriptCheck
	}{
		{name: "missing path", script: ScriptCheck{Command: missing}},
		{name: "not executable", script: ScriptCheck{Command: nonExecutable}},
		{name: "bad interpreter", script: ScriptCheck{Command: badInterpreter}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.script.Timeout = 2 * time.Second
			o := Script(context.Background(), tt.script)
			checkClass(t, o, model.ResultConfigError)
			if !strings.Contains(o.Err, tt.script.Command) {
				t.Errorf("Err = %q, want it to name the command %q", o.Err, tt.script.Command)
			}
		})
	}
}

func TestScript_InvalidConfiguration(t *testing.T) {
	script := writeScript(t, "exit 0")
	tests := []struct {
		name string
		c    ScriptCheck
	}{
		{name: "negative timeout", c: ScriptCheck{Command: script, Timeout: -time.Second}},
		{name: "negative output limit", c: ScriptCheck{Command: script, OutputLimit: -1}},
		{name: "empty command", c: ScriptCheck{Command: ""}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := Script(context.Background(), tt.c)
			checkClass(t, o, model.ResultConfigError)
			if o.Err == "" {
				t.Error("Err is empty; a config error must carry a diagnostic")
			}
		})
	}
}

func TestScript_Timeout(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child.pid")
	script := writeScript(t, fmt.Sprintf("echo $$ > %q\nsleep 30 &\necho $! > %q\nwait", pidFile, childFile))

	start := time.Now()
	o := Script(context.Background(), ScriptCheck{Command: script, Timeout: 100 * time.Millisecond})
	elapsed := time.Since(start)

	checkClass(t, o, model.ResultTimeout)
	if elapsed > 2*time.Second {
		t.Errorf("Script took %s with a 100ms timeout; want a prompt return", elapsed)
	}
	waitGone(t, readPID(t, pidFile))
	waitGone(t, readPID(t, childFile))
}

func TestScript_Cancellation(t *testing.T) {
	script := writeScript(t, "sleep 30")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	o := Script(ctx, ScriptCheck{Command: script, Timeout: 10 * time.Second})
	elapsed := time.Since(start)

	checkClass(t, o, model.ResultTimeout)
	if elapsed > 2*time.Second {
		t.Errorf("Script took %s after cancellation; want a prompt return", elapsed)
	}
}

func TestScript_OutputBounded(t *testing.T) {
	// 1 MiB of stdout, then a failing verdict, so the output participates in
	// the diagnostic and its cap is observable.
	script := writeScript(t, "dd if=/dev/zero bs=1024 count=1024 2>/dev/null | tr '\\000' 'x'\nexit 1")

	o := Script(context.Background(), ScriptCheck{Command: script, Timeout: 10 * time.Second})
	checkClass(t, o, model.ResultAssertionFailed)
	if len(o.Err) > 200 {
		t.Errorf("len(Err) = %d, want <= 200 (bounded diagnostic)", len(o.Err))
	}

	// The retained-output bound and the truncation marker live in the capped
	// writer, below the diagnostic's own cap, so pin them directly: exactly
	// `limit` bytes are kept, the flag is set, and the suffix is appended.
	b := &cappedBuffer{limit: 16}
	n, err := b.Write([]byte(strings.Repeat("x", 64)))
	if n != 64 || err != nil {
		t.Fatalf("Write = (%d, %v), want (64, nil)", n, err)
	}
	if got := b.buf.Len(); got != 16 {
		t.Errorf("retained bytes = %d, want the 16-byte limit", got)
	}
	if !b.trunc {
		t.Error("trunc = false, want the truncation flag set")
	}
	if got, want := b.text(), strings.Repeat("x", 16)+" [output truncated]"; got != want {
		t.Errorf("text() = %q, want the retained prefix plus the marker %q", got, want)
	}
}

// TestScript_ExitZeroWithLingeringGrandchild covers the WaitDelay fix: a script
// that exits 0 while a backgrounded grandchild inherits stdout must still be OK,
// must return promptly rather than waiting out the deadline, and must not leave
// the grandchild running.
func TestScript_ExitZeroWithLingeringGrandchild(t *testing.T) {
	dir := t.TempDir()
	childFile := filepath.Join(dir, "child.pid")
	// The shell backgrounds a long sleep (which inherits stdout) and exits 0
	// immediately: without WaitDelay, Wait would block until the timeout.
	script := writeScript(t, fmt.Sprintf("sleep 30 &\necho $! > %q\nexit 0", childFile))

	start := time.Now()
	o := Script(context.Background(), ScriptCheck{Command: script, Timeout: 5 * time.Second})
	elapsed := time.Since(start)

	checkClass(t, o, model.ResultOK)
	if elapsed > 3*time.Second {
		t.Errorf("Script took %s, want well under the 5s timeout (WaitDelay is %s)", elapsed, scriptWaitDelay)
	}
	// The lingering process group is reaped, so the grandchild does not outlive
	// the check.
	waitGone(t, readPID(t, childFile))
}

// TestScript_NonZeroExitWithLingeringGrandchild covers the non-zero half of the
// WaitDelay cleanup: a script that exits 1 while a backgrounded grandchild
// inherits stdout must report the assertion failure promptly (WaitDelay bounds
// the pipe wait) and must not leave the grandchild running. os/exec surfaces
// this case as an *exec.ExitError, not exec.ErrWaitDelay.
func TestScript_NonZeroExitWithLingeringGrandchild(t *testing.T) {
	dir := t.TempDir()
	childFile := filepath.Join(dir, "child.pid")
	// The grandchild inherits stdout, so only a process-group kill can reap it
	// after the direct shell has exited 1.
	script := fmt.Sprintf("sleep 30 &\necho $! > %q\nexit 1", childFile)

	start := time.Now()
	o := Script(context.Background(), ScriptCheck{
		Command: "/bin/sh",
		Args:    []string{"-c", script},
		Timeout: 5 * time.Second,
	})
	elapsed := time.Since(start)

	checkClass(t, o, model.ResultAssertionFailed)
	if !strings.Contains(o.Err, "exited with code 1") {
		t.Errorf("Err = %q, want the exit code in the diagnostic", o.Err)
	}
	if elapsed > 3*time.Second {
		t.Errorf("Script took %s, want well under the 5s timeout (WaitDelay is %s)", elapsed, scriptWaitDelay)
	}
	waitGone(t, readPID(t, childFile))
}

func TestCappedBuffer(t *testing.T) {
	b := &cappedBuffer{limit: 4}
	if n, err := b.Write([]byte("abcdef")); n != 6 || err != nil {
		t.Fatalf("Write = (%d, %v), want (6, nil)", n, err)
	}
	if got, want := b.text(), "abcd [output truncated]"; got != want {
		t.Errorf("text() = %q, want %q", got, want)
	}

	exact := &cappedBuffer{limit: 4}
	if _, err := exact.Write([]byte("abcd")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, want := exact.text(), "abcd"; got != want {
		t.Errorf("text() = %q, want %q", got, want)
	}
}

func TestScript_ControlledEnvironment(t *testing.T) {
	// This variable exists in the test process but is not on the allowlist.
	t.Setenv("RISU_SCRIPT_TEST_LEAK", "leak-value")

	script := writeScript(t, `if [ -n "$PATH" ]; then echo PATH_PRESENT; else echo PATH_MISSING; fi
echo "LEAK=${RISU_SCRIPT_TEST_LEAK-unset}"
exit 1`)

	o := Script(context.Background(), ScriptCheck{Command: script, Timeout: 2 * time.Second})
	checkClass(t, o, model.ResultAssertionFailed)
	if !strings.Contains(o.Err, "PATH_PRESENT") {
		t.Errorf("Err = %q, want PATH inherited", o.Err)
	}
	if strings.Contains(o.Err, "leak-value") {
		t.Errorf("Err = %q, want the non-allowlisted variable absent", o.Err)
	}
	if !strings.Contains(o.Err, "LEAK=unset") {
		t.Errorf("Err = %q, want LEAK=unset", o.Err)
	}
}

func TestScript_ExplicitArgv(t *testing.T) {
	script := writeScript(t, `printf '%d:%s\n' "$#" "$*"
exit 1`)

	args := []string{"a b", "c;d", "$(echo pwned)"}
	o := Script(context.Background(), ScriptCheck{
		Command: script,
		Args:    args,
		Timeout: 2 * time.Second,
	})
	checkClass(t, o, model.ResultAssertionFailed)

	want := "3:a b c;d $(echo pwned)"
	if !strings.Contains(o.Err, want) {
		t.Errorf("Err = %q, want it to contain %q (no shell splitting)", o.Err, want)
	}
}

func TestScript_SignalIsAssertionFailure(t *testing.T) {
	o := Script(context.Background(), ScriptCheck{
		Command: writeScript(t, "kill -TERM $$"),
		Timeout: 2 * time.Second,
	})
	checkClass(t, o, model.ResultAssertionFailed)
	if !strings.Contains(o.Err, "signal") || !strings.Contains(o.Err, "terminated") {
		t.Errorf("Err = %q, want the terminating signal in the diagnostic", o.Err)
	}
}

func TestScript_StderrDiagnostic(t *testing.T) {
	t.Run("stderr used when stdout is empty", func(t *testing.T) {
		o := Script(context.Background(), ScriptCheck{
			Command: writeScript(t, "echo 'disk full' >&2\nexit 1"),
			Timeout: 2 * time.Second,
		})
		checkClass(t, o, model.ResultAssertionFailed)
		if !strings.Contains(o.Err, "disk full") {
			t.Errorf("Err = %q, want stderr in the diagnostic", o.Err)
		}
	})

	t.Run("stdout wins over stderr", func(t *testing.T) {
		o := Script(context.Background(), ScriptCheck{
			Command: writeScript(t, "echo 'stdout note'\necho 'stderr note' >&2\nexit 1"),
			Timeout: 2 * time.Second,
		})
		checkClass(t, o, model.ResultAssertionFailed)
		if !strings.Contains(o.Err, "stdout note") {
			t.Errorf("Err = %q, want stdout in the diagnostic", o.Err)
		}
		if strings.Contains(o.Err, "stderr note") {
			t.Errorf("Err = %q, want stderr omitted when stdout is non-empty", o.Err)
		}
	})
}

// TestScript_JSONMetadata covers the script wiring of §5.5: stdout is parsed
// when rich_metadata: json is configured, and the exit code still decides
// health.
func TestScript_JSONMetadata(t *testing.T) {
	o := Script(context.Background(), ScriptCheck{
		Command:      writeScript(t, `printf '{"load":1.5,"ok":true}'`),
		Timeout:      2 * time.Second,
		JSONMetadata: true,
	})
	if !o.OK || o.Class != model.ResultOK {
		t.Fatalf("OK = %v class = %q, want a healthy check", o.OK, o.Class)
	}
	if o.Warning != "" {
		t.Errorf("Warning = %q, want none", o.Warning)
	}
	if got := o.Metadata["ok"]; got != true {
		t.Errorf("metadata[ok] = %#v, want true", got)
	}
	if got := o.Metadata["load"]; got != json.Number("1.5") {
		t.Errorf("metadata[load] = %#v, want json.Number(\"1.5\")", got)
	}
}

// TestScript_NonJSONStdoutIsStillHealthy covers the failure path: a script that
// prints ordinary text keeps its normal verdict, records no metadata and
// reports one warning.
func TestScript_NonJSONStdoutIsStillHealthy(t *testing.T) {
	o := Script(context.Background(), ScriptCheck{
		Command:      writeScript(t, `echo "all systems nominal"`),
		Timeout:      2 * time.Second,
		JSONMetadata: true,
	})
	if !o.OK || o.Class != model.ResultOK {
		t.Fatalf("OK = %v class = %q, want the exit code to decide health", o.OK, o.Class)
	}
	if len(o.Metadata) != 0 {
		t.Errorf("Metadata = %#v, want empty", o.Metadata)
	}
	if o.Warning != WarningJSONMetadataInvalid {
		t.Errorf("Warning = %q, want %q", o.Warning, WarningJSONMetadataInvalid)
	}
}

// TestScript_TruncatedStdoutRefusesExtraction is the regression for parsing a
// truncated capture: the retained prefix is exactly a valid object, but stdout
// continued past the cap. The discarded tail may have continued the document,
// so extraction must refuse it rather than record values selected by the cap.
func TestScript_TruncatedStdoutRefusesExtraction(t *testing.T) {
	o := Script(context.Background(), ScriptCheck{
		Command:      writeScript(t, `printf '{"a":1}     '`),
		Timeout:      2 * time.Second,
		OutputLimit:  int64(len(`{"a":1}`)),
		JSONMetadata: true,
	})
	if !o.OK || o.Class != model.ResultOK {
		t.Fatalf("OK = %v class = %q, want the exit code to decide health", o.OK, o.Class)
	}
	if o.Warning != WarningJSONMetadataInvalid {
		t.Errorf("Warning = %q, want %q: a truncated capture is not a complete object", o.Warning, WarningJSONMetadataInvalid)
	}
	if len(o.Metadata) != 0 {
		t.Errorf("Metadata = %#v, want empty for a truncated capture", o.Metadata)
	}

	// The same output that ends at the limit is complete, so it is not refused.
	o = Script(context.Background(), ScriptCheck{
		Command:      writeScript(t, `printf '{"a":1}'`),
		Timeout:      2 * time.Second,
		OutputLimit:  int64(len(`{"a":1}`)),
		JSONMetadata: true,
	})
	if o.Warning != "" {
		t.Errorf("Warning = %q, want none for output that ends exactly at the limit", o.Warning)
	}
	if got := o.Metadata["a"]; got != json.Number("1") {
		t.Errorf("metadata[a] = %#v, want json.Number(\"1\")", got)
	}
}

// readPID reads a PID written by a test script.
func readPID(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("parse pid file %s: %v", path, err)
	}
	return pid
}

// waitGone fails the test if the process still exists shortly after the check
// returned. Wait has already reaped the direct child; this also covers
// grandchildren killed through the process group.
func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still alive after the check returned", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
