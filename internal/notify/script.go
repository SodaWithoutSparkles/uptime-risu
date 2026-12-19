package notify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/config"
)

// scriptWaitDelay bounds how long the delivery waits for the inherited stdout
// and stderr pipes to close after the direct process has exited. Without it a
// backgrounded grandchild that inherited those pipes keeps them open and Run
// blocks until the deadline, stalling the dispatcher and misclassifying "the
// script exited 0" as a timeout. One second is far longer than the pipe drain
// a well-behaved script needs and far shorter than any real timeout. When a
// real deadline or cancellation fires, the process group is killed, so the
// timeout classification is unchanged.
const scriptWaitDelay = time.Second

// deliverScript runs one notification executable (§9.2, §9.3).
//
// The command is an executable with an explicit argv, never a shell line; only
// an operator who names an interpreter gets shell behaviour (invariant 11's
// spirit applied to delivery, §5.3). Each argument is templated. The canonical
// JSON event is written to stdin and mirrored in the environment, and combined
// output is bounded. Exit 0 is a successful delivery; any other exit, a signal,
// or a timeout is a failed attempt carrying the bounded output.
func (d *Dispatcher) deliverScript(ctx context.Context, req delivery) error {
	dest := req.destination

	args := make([]string, 0, len(dest.Args))
	for i, raw := range dest.Args {
		arg, err := renderTemplate(fmt.Sprintf("arg %d", i), raw, req.data)
		if err != nil {
			return err
		}
		args = append(args, arg)
	}

	// The destination's timeout is only the fallback bound; the attempt is
	// bounded by the delivery's absolute send deadline, read at the charge. The
	// argv rendering above has already consumed part of that allowance.
	timeout := dest.Timeout
	if timeout <= 0 {
		timeout = config.DefaultNotificationTimeout
	}
	runCtx, cancel := providerContext(ctx, req.sendDeadline, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, dest.Command, args...)
	configureProcessGroup(cmd)
	cmd.WaitDelay = scriptWaitDelay
	// On timeout or cancellation kill the whole group, not just the direct
	// child, so grandchildren holding the output pipes cannot outlive the
	// attempt. Returning nil means the signal was delivered and Wait should
	// report the process's own exit status.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		killProcessGroup(cmd.Process.Pid)
		return nil
	}
	cmd.Stdin = strings.NewReader(req.payload)
	cmd.Env = append(scriptEnv(),
		"RISU_EVENT_JSON="+req.payload,
		"RISU_EVENT="+req.data.Event,
		"RISU_RESOURCE_ID="+req.data.ResourceID,
		"RISU_INCIDENT_ID="+strconv.FormatInt(req.data.IncidentID, 10),
	)
	out := &limitedBuffer{limit: maxProviderOutput}
	cmd.Stdout = out
	cmd.Stderr = out

	err := cmd.Run()
	if err == nil {
		return nil
	}
	// WaitDelay bounded the wait for the inherited output pipes and the direct
	// process had already exited 0: os/exec.Cmd.Wait only surfaces
	// exec.ErrWaitDelay when the process itself exited successfully (a non-zero
	// exit yields an *exec.ExitError instead). A backgrounded grandchild held
	// stdout open past that exit, so the delivery succeeded; reap the leftover
	// group so it does not outlive the attempt. A real deadline that fired at
	// the same instant still wins.
	if errors.Is(err, exec.ErrWaitDelay) {
		if cmd.Process != nil {
			killProcessGroup(cmd.Process.Pid)
		}
		if runCtx.Err() != nil {
			return scriptTimeoutError(dest, req.sendDeadline, timeout)
		}
		return nil
	}
	// Any other error is a failed attempt. WaitDelay may still have bounded the
	// wait for inherited output pipes: a backgrounded grandchild held them
	// open, and the direct process exited non-zero, which os/exec reports as
	// an *exec.ExitError rather than exec.ErrWaitDelay. Reap the leftover group
	// so no failure path leaves a grandchild running.
	if cmd.Process != nil {
		killProcessGroup(cmd.Process.Pid)
	}
	if runCtx.Err() == context.DeadlineExceeded {
		return scriptTimeoutError(dest, req.sendDeadline, timeout)
	}
	output := strings.TrimSpace(out.String())
	if output == "" {
		return fmt.Errorf("notify: script %s failed: %s", dest.ID, err)
	}
	return fmt.Errorf("notify: script %s failed: %s: %s", dest.ID, err, output)
}

// scriptTimeoutError names the bound that fired. The delivery deadline is an
// absolute instant read at the charge, so this call may have had less than the
// destination's full timeout left and naming that duration would overstate it.
// Only the zero-deadline fallback (a direct call that never charged) can name a
// duration.
func scriptTimeoutError(dest *config.Destination, deadline time.Time, fallback time.Duration) error {
	if deadline.IsZero() {
		return fmt.Errorf("notify: script %s timed out after %s", dest.ID, fallback)
	}
	return fmt.Errorf("notify: script %s timed out", dest.ID)
}

// scriptEnv builds the notification script's child environment. It is the same
// §5.3 allowlist the monitor scripts get — PATH, HOME, TMPDIR, LANG, LC_ALL,
// inherited only when the daemon has them — so a credential exported in the
// daemon's own environment (an AWS key, a repository token) never reaches an
// operator-supplied delivery script. The RISU_* event variables are added by the
// caller. A variable the daemon does not set is not invented.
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

// limitedBuffer accumulates at most limit bytes. Excess output is discarded but
// counted as written, so a chatty script never blocks on a full pipe and never
// grows the daemon's memory without bound.
type limitedBuffer struct {
	buf   strings.Builder
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if len(p) <= remaining {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:remaining])
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }
