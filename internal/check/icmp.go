package check

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

const (
	// DefaultICMPCount is the number of echo requests sent when ICMPCheck's
	// Count is zero. Four is the conventional `ping` default and keeps the
	// check short relative to the monitor interval.
	DefaultICMPCount = 4

	// icmpCaptureLimit bounds each captured stream independently, so a
	// misbehaving `ping` cannot make the daemon buffer unbounded output (§3.1).
	// Excess bytes are discarded rather than failing the check; a diagnostic is
	// capped again by bounded.
	icmpCaptureLimit = 64 << 10

	// icmpWaitDelay bounds how long Wait keeps reading the stdout/stderr pipes
	// after the context is done or the process exits. It matters when a killed
	// `ping` leaves a child holding a pipe open: without it, Wait could block
	// past the deadline (§3.1).
	icmpWaitDelay = time.Second
)

// icmpReceivedRe matches the received-count component of the iputils and busybox
// summaries: "4 packets received", "4 received". The digit is compared against
// zero by icmpReplyEvidence, so "0 packets received" is not evidence of a reply.
var icmpReceivedRe = regexp.MustCompile(`([0-9]+)\s+(?:packets?\s+)?received\b`)

// icmpReplyLineRe matches the reply-line shape both iputils and busybox print
// for every echo reply: a byte count followed by "bytes from", e.g.
// "64 bytes from 127.0.0.1: icmp_seq=1 ttl=64 time=0.1 ms". Anchoring on the
// leading byte count rejects prose that merely mentions "bytes from", such as
// "no bytes from 10.0.0.9".
var icmpReplyLineRe = regexp.MustCompile(`(?m)^\s*\d+\s+bytes from\s`)

// ICMPCheck is the type-specific input of an ICMP check (§5.2). It is a plain
// struct, deliberately independent of internal/config, so the engine can fill
// it from a resolved monitor without an import cycle.
//
// The check shells out to `ping` with an explicit argument array. It never
// opens a raw socket and never requires elevated privileges; a missing binary
// or a lost CAP_NET_RAW is an execution error (config_error), not a crash.
type ICMPCheck struct {
	// PingPath is the ping executable to run. "" means look up "ping" in PATH
	// at run time; a bare name (no path separator) is looked up in PATH.
	PingPath string
	// Target is the host or address to ping. It is required; empty is a
	// config_error.
	Target string
	// Count is the number of echo requests. Zero means DefaultICMPCount;
	// negative is a config_error.
	Count int
	// Timeout bounds the whole invocation. Zero means DefaultTimeout; negative
	// is a config_error.
	Timeout time.Duration
	// Dialect is the declared ping output dialect: ICMPDialectIPUtils or
	// ICMPDialectBusyBox. It is consulted only when RichMetadata is true; an
	// unknown or empty dialect is recorded as WarningICMPUnknownPingDialect.
	Dialect string
	// RichMetadata asks for the summary line to be parsed into Metadata. When
	// false no parsing is attempted and Metadata is empty.
	RichMetadata bool
	// AllowPrivate permits the target to resolve to a private address
	// (loopback, RFC1918, CGNAT, link-local, ULA or unspecified). It is the
	// resolved per-monitor allow_private and defaults to false; the guard is
	// applied to the target before ping is invoked.
	AllowPrivate bool
	// Source is passed to ping as -I <address>, selecting the outbound
	// interface or address. nil adds no argument, so ping uses the route
	// default.
	Source *netguard.Source
}

// ICMP executes one ICMP check through the host's `ping` and classifies the
// outcome per §5.2:
//
//   - exit 0 with reply evidence              -> ResultOK, OK=true
//     (a reply line or a positive received
//     count in stdout)
//   - exit 0 with no reply evidence           -> ResultInternalError
//   - non-zero exit with a permission,        -> ResultConfigError, stderr
//     capability, socket or executable-          preserved in Err
//     not-found diagnostic on stderr
//   - any other non-zero exit                  -> ResultUnreachable
//   - deadline exceeded / process killed       -> ResultTimeout
//   - unresolvable target (never pinged)       -> ResultUnreachable,
//     or ResultTimeout when the caller's
//     bound expired during resolution
//   - malformed configuration (empty target,   -> ResultConfigError
//     negative count or timeout, missing ping)
//   - panic inside the checker                 -> ResultInternalError
//
// Classification follows stderr, never the exit code alone (§5.2, invariant
// 11): iputils and busybox both exit non-zero for an unreachable target and for
// a socket that could not be opened. The exit code is only used for the
// diagnostic.
//
// A zero exit is not by itself proof of a reply. §5.2 defines "Replies received
// within count" as "Exit 0, plus parsed reply lines", so the checker demands
// reply evidence before it reports UP. A `ping` that exits 0 without printing a
// reply line or a positive received count is a monitor fault — the §5.4.3
// fail-loud class — never a silent pass.
//
// Rich metadata are parsed only when RichMetadata is true and only with the
// declared dialect. A parse failure sets Warning to
// WarningICMPUnknownPingDialect and leaves OK and Class untouched (§5.5).
//
// The checker is safe for concurrent use: it holds no package-level mutable
// state and performs no retries.
func ICMP(ctx context.Context, c ICMPCheck) (out Outcome) {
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
		return configError("timeout must not be negative")
	case timeout == 0:
		timeout = DefaultTimeout
	}

	count := c.Count
	switch {
	case count < 0:
		return configError("count must not be negative")
	case count == 0:
		count = DefaultICMPCount
	}

	target := strings.TrimSpace(c.Target)
	if target == "" {
		return configError("empty target")
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// The source is judged before any work. A broadcast or other non-unicast
	// address cannot be bound even when ParseSource could not recognise it, and
	// a zone that names no interface cannot be handed to ping; both are
	// configuration faults, not unreachable targets.
	//
	// iputils reads an all-digit -I value as an interface name, so a numeric
	// zone is rendered as the interface's name before it reaches the command.
	src := c.Source
	if src != nil {
		if err := netguard.ValidateSource(src); err != nil {
			return configError(err.Error())
		}
		name, err := netguard.ZoneInterfaceName(src.Zone)
		if err != nil {
			return configError(err.Error())
		}
		if name != src.Zone {
			scoped := *src
			scoped.Zone = name
			src = &scoped
		}
	}

	// The target is resolved and validated here, before the process starts, and
	// ping is handed the pinned numeric address. Passing the name on would let
	// ping resolve it with libc/NSS semantics (decimal spellings such as
	// 2130706433, search domains), reaching an address the policy never saw.
	// That applies with AllowPrivate too: Pin still resolves, it only skips the
	// policy check, so the pinned path is identical in both modes.
	//
	// The configured source also selects the target's family: BusyBox ping
	// silently drops an -I of the other family and probes from the route
	// default, so an answer of the wrong family is refused before the process
	// starts.
	//
	// A resolution failure never falls back to the name. A blocked address is a
	// configuration fault; an expired caller bound is a timeout; anything else
	// (NXDOMAIN, malformed or over-long name, empty answer set) is unreachable,
	// because a resolution failure is not a configuration fault (§5.2).
	ip, err := netguard.Pin(runCtx, target, c.AllowPrivate, c.Source)
	if err != nil {
		if errors.Is(err, netguard.ErrBlockedPrivate) {
			return configError(err.Error())
		}
		if runCtx.Err() != nil ||
			errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return result(model.ResultTimeout, 0, "resolving the target timed out")
		}
		// The lookup itself binds the configured source. A source the host does
		// not carry fails at that bind, which is a configuration fault: no
		// target recovery makes it usable. It is tested before the generic
		// resolution fallback, whose message would hide it as unreachable.
		if netguard.IsBindFailure(err) {
			return configError(err.Error())
		}
		return result(model.ResultUnreachable, 0,
			fmt.Sprintf("resolution failed for %s: %v", target, err))
	}

	path, err := resolvePingPath(c.PingPath)
	if err != nil {
		return configError(err.Error())
	}

	stdout := &cappedWriter{limit: icmpCaptureLimit}
	stderr := &cappedWriter{limit: icmpCaptureLimit}

	cmd := exec.CommandContext(runCtx, path, icmpArgs(count, ip, src)...)
	cmd.Env = scriptEnv()
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = icmpWaitDelay

	start := time.Now()
	err = cmd.Run()
	elapsed := time.Since(start)

	if err == nil {
		// Zero exit is necessary but not sufficient: §5.2 requires reply
		// evidence. Without it the run produced no observation, which is a
		// fault to surface, not a pass to hide (§5.4.3).
		if !icmpReplyEvidence(stdout.String()) {
			return result(model.ResultInternalError, elapsed,
				"ping exited 0 but no reply line or received count was found in its output")
		}
		out = result(model.ResultOK, elapsed, "")
		return withICMPMetadata(out, c.RichMetadata, c.Dialect, stdout.String())
	}

	if runCtx.Err() != nil ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return result(model.ResultTimeout, elapsed, timeoutDiagnostic(timeout, stderr.String()))
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return result(model.ResultTimeout, elapsed, "ping did not close its output before the deadline")
	}

	// A process that never started has no verdict to report: absence, a
	// non-executable file or a bad interpreter is a configuration fault.
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return result(model.ResultConfigError, elapsed, firstNonEmpty(strings.TrimSpace(stderr.String()), err.Error()))
	}

	stderrText := strings.TrimSpace(stderr.String())
	if isICMPConfigFault(stderrText) {
		// Preserve the captured stderr: it is the only evidence that tells a
		// lost capability from an unreachable target (§5.2).
		return result(model.ResultConfigError, elapsed, firstNonEmpty(stderrText, err.Error()))
	}

	return result(model.ResultUnreachable, elapsed,
		unreachableDiagnostic(target, exitErr.ExitCode(), stdout.String(), stderrText))
}

// icmpArgs builds ping's argument array. -I binds the outbound source when one
// is configured; it is inserted before the pinned target because ping accepts
// the option anywhere before the destination, and the target must stay the final
// positional argument.
func icmpArgs(count int, target string, src *netguard.Source) []string {
	args := []string{"-c", strconv.Itoa(count)}
	if src != nil {
		args = append(args, "-I", src.String())
	}
	return append(args, target)
}

// resolvePingPath applies §5.2's "invoke ping from PATH" rule. An explicit path
// is used verbatim; a bare name goes through exec.LookPath so a missing binary
// produces the cli.md-style `exec: "ping": executable file not found in $PATH`
// diagnostic rather than a fork error.
func resolvePingPath(configured string) (string, error) {
	path := configured
	if path == "" {
		path = "ping"
	}
	if strings.ContainsRune(path, os.PathSeparator) {
		return path, nil
	}
	return exec.LookPath(path)
}

// withICMPMetadata attaches parsed ping statistics to a successful outcome.
// Extraction is optional and never changes OK or Class (§5.5).
func withICMPMetadata(out Outcome, rich bool, dialect, stdout string) Outcome {
	if !rich {
		return out
	}
	stats, ok := parseICMPSummary(dialect, stdout)
	if !ok {
		out.Warning = WarningICMPUnknownPingDialect
		return out
	}
	out.Metadata = map[string]any{
		"icmp_min_ms": stats.min,
		"icmp_avg_ms": stats.avg,
		"icmp_max_ms": stats.max,
	}
	if stats.hasMdev {
		out.Metadata["icmp_mdev_ms"] = stats.mdev
	}
	// The measured latency is the ping-reported average when it is available;
	// otherwise it stays the wall-clock duration of the invocation.
	out.Latency = time.Duration(stats.avg * float64(time.Millisecond))
	return out
}

// icmpReplyEvidence reports whether ping's stdout carries a §5.2 reply: a
// reply line (a byte count followed by "bytes from", the shape both iputils and
// busybox print for every echo reply) or a positive received count. It is the
// evidence a zero exit must be backed by before the check may report UP.
func icmpReplyEvidence(stdout string) bool {
	if icmpReplyLineRe.MatchString(stdout) {
		return true
	}
	for _, m := range icmpReceivedRe.FindAllStringSubmatch(stdout, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return true
		}
	}
	return false
}

// isICMPConfigFault reports whether stderr carries a permission, capability,
// socket or missing-executable diagnostic (§5.2). The match is textual because
// ping implementations do not expose structured errors; it is deliberately
// limited to phrases an unreachable-target message does not contain.
func isICMPConfigFault(stderr string) bool {
	msg := strings.ToLower(stderr)
	if msg == "" {
		return false
	}
	for _, phrase := range []string{
		"operation not permitted",
		"permission denied",
		"cap_net_raw",
		"cannot create socket",
		"socket: operation not permitted",
		"raw socket",
		"must be root",
		"executable file not found",
		"not found in $path",
		"no such file or directory",
		"no such file",
		// A configured source address that is absent from the host fails at
		// bind. It is a configuration fault, not an unreachable target.
		"cannot assign requested address",
		"can't assign requested address",
		"invalid source address",
		"bind: invalid argument",
		"no such device",
	} {
		if strings.Contains(msg, phrase) {
			return true
		}
	}
	return false
}

// unreachableDiagnostic builds the bounded detail for a completed ping with no
// replies. stderr wins when non-empty; otherwise the loss summary is pulled
// from stdout, which is where iputils prints it. The fallback names the target
// and the exit code so the operator can still tell what happened.
func unreachableDiagnostic(target string, exitCode int, stdout, stderr string) string {
	if stderr != "" {
		return stderr
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.Contains(line, "packet loss") || strings.Contains(line, "packets received") {
			return line
		}
	}
	return fmt.Sprintf("0 replies from %s (ping exited %d)", target, exitCode)
}

// timeoutDiagnostic names the time bound that was exceeded, keeping any output
// ping managed to write.
func timeoutDiagnostic(timeout time.Duration, stderr string) string {
	msg := fmt.Sprintf("ping timed out after %s", timeout)
	if extra := strings.TrimSpace(stderr); extra != "" {
		return msg + ": " + extra
	}
	return msg
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// cappedWriter keeps at most limit bytes and silently discards the rest. It
// never returns an error, so a chatty child is not killed by a closed pipe; the
// daemon simply stops buffering. It is not safe for concurrent writes, which is
// fine because os/exec uses one copying goroutine per stream.
type cappedWriter struct {
	buf   bytes.Buffer
	limit int
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if remaining := w.limit - w.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			w.buf.Write(p[:remaining])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

func (w *cappedWriter) String() string { return w.buf.String() }
