package check

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// DefaultOutputLimit is the per-stream output cap used when ScriptCheck's
// OutputLimit is zero (§5.3: output is bounded and truncated safely and
// response-body-style limits are mandatory, §3.1).
const DefaultOutputLimit int64 = 64 << 10

// scriptWaitDelay bounds how long the check waits for the inherited stdout and
// stderr pipes to close after the direct process has exited. Without it a
// backgrounded grandchild that inherited those pipes keeps them open and Wait
// blocks until the deadline, misclassifying "the script exited 0" as a timeout.
// One second is far longer than the pipe drain a well-behaved script needs and
// far shorter than any real timeout. When a real deadline or cancellation
// fires, the process group is killed as before, so the timeout classification
// is unchanged.
const scriptWaitDelay = time.Second

// ScriptCheck is the type-specific input of a script check (§5.2). It is a
// plain struct, deliberately independent of internal/config, so the engine can
// fill it from a resolved monitor without an import cycle.
type ScriptCheck struct {
	// Command is the executable to run. It is passed to exec.Command as an
	// executable path and is never interpreted by a shell: shell behaviour
	// only happens when the operator names an interpreter (for example
	// "/bin/sh") and puts the script in Args. An absent, non-executable or
	// otherwise unstartable command is a config_error (§5.3).
	Command string
	// Args is the explicit argument vector. No interpolation or word
	// splitting is applied; each element is passed verbatim.
	Args []string
	// Timeout bounds the whole execution. Zero means DefaultTimeout;
	// negative is a config_error.
	Timeout time.Duration
	// OutputLimit is the maximum number of bytes retained from each of stdout
	// and stderr. Zero means DefaultOutputLimit; negative is a config_error.
	// Bytes beyond the limit are discarded, not buffered.
	OutputLimit int64
	// JSONMetadata asks for the retained stdout to be parsed as one JSON object
	// and its top-level string, number and boolean values recorded in Metadata
	// (§5.5). It is set from `rich_metadata: json`. A parse failure records a
	// warning and no metadata; it never changes OK or Class.
	JSONMetadata bool
}

// Script executes one script check and classifies the outcome per §5.3 and
// §5.4.3:
//
//   - exit code 0                            -> ResultOK, OK=true
//   - any other exit code the process chose  -> ResultAssertionFailed, with
//     (1, 70, anything)                        the code in the diagnostic
//   - terminated by a signal it chose        -> ResultAssertionFailed, with
//     (a crash)                                the signal in the diagnostic
//   - could not start at all (absent, not    -> ResultConfigError, naming the
//     executable, bad interpreter, spawn       command
//     failure)
//   - exceeded its timeout or was killed by  -> ResultTimeout
//     the daemon
//   - any other unexpected fault, a panic    -> ResultInternalError
//
// Classification follows how the process terminated, not what the script
// author intended (§5.3): a process that ran and exited non-zero reported a
// verdict, while a process that never started reported nothing. There is no
// per-monitor exit-code reclassification table in the MVP.
//
// Output handling. Stdout and stderr are captured separately through capped
// writers: the first OutputLimit bytes are retained, the rest are read and
// discarded so the child never blocks on a full pipe, and truncation is
// flagged in the retained text. On a failure the diagnostic is the exit
// code/signal, followed by stdout when it is non-empty and by stderr only when
// stdout is empty. The stored Err is capped by the package bounded helper.
// When JSONMetadata is set, the retained stdout of a successful check is parsed
// as one JSON object (§5.5); an unparsable or truncated object is a warning and
// never changes the verdict.
//
// Environment. The child receives a controlled environment. Only PATH, HOME,
// TMPDIR, LANG and LC_ALL are inherited from the daemon's environment; no
// other variable is forwarded, so unrelated daemon secrets cannot leak into
// scripts by accident.
//
// Process cleanup. The child is started in its own process group on unix.
// When the timeout elapses or the parent context is cancelled, the whole group
// is killed and Wait is called, so a script's grandchildren are terminated
// too. When the direct process exits on its own but a backgrounded grandchild
// keeps the inherited output pipes open, WaitDelay bounds the wait, the group
// is killed to reap the lingering grandchild, and the script's own exit status
// still decides the verdict (a zero exit stays OK, a non-zero exit stays an
// assertion failure). Any other failure likewise reaps the group before the
// outcome is returned, so no failure path leaks a grandchild. Other platforms
// provide a portable kill of the direct process only.
//
// Script does no retries, holds no package-level mutable state and is safe for
// concurrent use.
func Script(ctx context.Context, c ScriptCheck) (out Outcome) {
	// §3.2: a monitor fault must not crash the daemon. A panic inside the
	// checker surfaces as the §5.4.3 internal_error class instead.
	defer func() {
		if r := recover(); r != nil {
			out = result(model.ResultInternalError, 0, fmt.Sprintf("panic: %v", r))
		}
	}()

	if ctx == nil {
		ctx = context.Background()
	}

	timeout := c.Timeout
	switch {
	case timeout < 0:
		return configError("script " + c.Command + ": timeout must not be negative")
	case timeout == 0:
		timeout = DefaultTimeout
	}

	limit := c.OutputLimit
	switch {
	case limit < 0:
		return configError("script " + c.Command + ": output limit must not be negative")
	case limit == 0:
		limit = DefaultOutputLimit
	}

	if c.Command == "" {
		return configError("script: empty command")
	}

	// Deriving the deadline here guarantees a bound even when the caller's
	// context has none (§3.1).
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := runCtx.Err(); err != nil {
		return result(model.ResultTimeout, 0,
			fmt.Sprintf("script %s: not started: %v", c.Command, err))
	}

	cmd := exec.Command(c.Command, c.Args...)
	cmd.Env = scriptEnv()
	configureProcessGroup(cmd)

	stdout := &cappedBuffer{limit: limit}
	stderr := &cappedBuffer{limit: limit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = scriptWaitDelay

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return result(model.ResultConfigError, time.Since(start),
			fmt.Sprintf("script %s: %v", c.Command, err))
	}

	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	var waitErr error
	killed := false
	select {
	case waitErr = <-waited:
	case <-runCtx.Done():
		// The daemon is terminating this execution: kill the whole group
		// before Wait so grandchildren holding the output pipes go away too.
		killed = true
		killProcessGroup(cmd.Process.Pid)
		waitErr = <-waited
	}
	latency := time.Since(start)

	// A daemon kill is a timeout, never an assertion failure, even when the
	// wait error looks like an ordinary non-zero exit. Check it before
	// inspecting the exit status.
	if killed {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return result(model.ResultTimeout, latency,
				fmt.Sprintf("script %s: timed out after %s", c.Command, timeout))
		}
		return result(model.ResultTimeout, latency,
			fmt.Sprintf("script %s: killed: %v", c.Command, runCtx.Err()))
	}

	if waitErr == nil {
		return scriptOK(latency, c.JSONMetadata, stdout)
	}

	// WaitDelay bounded the wait for the inherited output pipes, and the direct
	// process had already exited 0: os/exec.Cmd.Wait only surfaces
	// exec.ErrWaitDelay when the process itself exited successfully (a non-zero
	// exit yields an *exec.ExitError instead). A backgrounded grandchild
	// therefore held stdout open past the process's exit; the script's verdict
	// is still its zero exit, not a timeout. Reap the leftover process group so
	// the grandchild does not outlive the check, then keep OK. A real deadline
	// that fired at the same instant still wins.
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		killProcessGroup(cmd.Process.Pid)
		if runCtx.Err() != nil || ctx.Err() != nil {
			return result(model.ResultTimeout, latency,
				fmt.Sprintf("script %s: timed out after %s", c.Command, timeout))
		}
		return scriptOK(latency, c.JSONMetadata, stdout)
	}

	// Every other wait error is a failure verdict or an internal fault, but
	// WaitDelay may still have bounded the wait for inherited output pipes: a
	// backgrounded grandchild held them open, and the direct process exited
	// non-zero, which os/exec reports as an *exec.ExitError rather than
	// exec.ErrWaitDelay. Reap the leftover process group before returning so
	// no failure path leaks a grandchild.
	killProcessGroup(cmd.Process.Pid)

	// A signal the process chose (a crash) is still a verdict it reported.
	if sig, ok := waitSignal(waitErr); ok {
		msg := fmt.Sprintf("script %s: terminated by signal: %s", c.Command, sig)
		return result(model.ResultAssertionFailed, latency, withOutput(msg, stdout, stderr))
	}

	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		code := exitErr.ExitCode()
		if code < 0 {
			return result(model.ResultInternalError, latency,
				fmt.Sprintf("script %s: %v", c.Command, waitErr))
		}
		msg := fmt.Sprintf("script %s: exited with code %d", c.Command, code)
		return result(model.ResultAssertionFailed, latency, withOutput(msg, stdout, stderr))
	}

	return result(model.ResultInternalError, latency,
		fmt.Sprintf("script %s: %v", c.Command, waitErr))
}

// scriptOK builds a successful outcome, optionally attaching the rich metadata
// extracted from stdout (§5.5). Extraction never changes OK or Class.
func scriptOK(latency time.Duration, rich bool, stdout *cappedBuffer) Outcome {
	out := result(model.ResultOK, latency, "")
	if !rich {
		return out
	}
	// A truncated capture is refused even when the retained prefix parses: the
	// discarded tail may have continued the document, so a value ending at the
	// cap is not necessarily the value the script meant to publish.
	if stdout.trunc {
		out.Warning = WarningJSONMetadataInvalid
		return out
	}
	out.Metadata, out.Warning = jsonMetadata(stdout.bytes())
	return out
}

// scriptEnv builds the controlled child environment. Only the variables named
// in the §5.3 allowlist are inherited from the daemon; everything else is
// omitted. A variable the daemon does not set is not invented.
func scriptEnv() []string {
	allow := [...]string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL"}
	env := make([]string, 0, len(allow))
	for _, key := range allow {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return env
}

// cappedBuffer is a concurrency-safe-by-exclusion output sink that keeps the
// first limit bytes written to it and discards the rest. Writes always report
// success for the whole slice: a short write would make os/exec stop copying
// and could kill the child with SIGPIPE, and the point of the cap is to bound
// memory, not to stop the process.
type cappedBuffer struct {
	limit int64
	buf   bytes.Buffer
	trunc bool
}

// Write retains the first limit bytes and discards the remainder.
func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - int64(b.buf.Len()); room > 0 {
		if int64(len(p)) > room {
			b.buf.Write(p[:room])
			b.trunc = true
		} else {
			b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.trunc = true
	}
	return len(p), nil
}

// text returns the retained prefix, flagging truncation when bytes were
// discarded.
func (b *cappedBuffer) text() string {
	s := b.buf.String()
	if b.trunc {
		s += " [output truncated]"
	}
	return s
}

// bytes returns the retained prefix without the truncation marker. A JSON
// extractor needs the raw output: the marker would make the document look
// malformed for the wrong reason. Callers must check trunc first, because a
// truncated prefix is never a complete document to them.
func (b *cappedBuffer) bytes() []byte {
	return b.buf.Bytes()
}

// withOutput appends the captured output to a diagnostic. Stdout is the
// script's own message; stderr is a fallback used only when stdout is empty,
// so a chatty error stream cannot bury the verdict.
func withOutput(msg string, stdout, stderr *cappedBuffer) string {
	detail := strings.TrimSpace(stdout.text())
	if detail == "" {
		detail = strings.TrimSpace(stderr.text())
	}
	if detail == "" {
		return msg
	}
	return msg + ": " + detail
}
