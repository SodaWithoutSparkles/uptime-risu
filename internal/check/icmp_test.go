// Unit tests for the ICMP checker.
//
// Every expectation is a transcription of docs/development/spec.md §5.2 (ICMP exit-code and
// stderr contract, ping dialects), §5.4.3 (execution errors are DOWN;
// result_class is a diagnostic), §4.3 (stable warning identifiers), §5.5 (rich
// metadata never affect state) and invariant 11 (stderr decides, not the exit
// code). The tests are hermetic: they install fake `ping` scripts in a temp
// directory and never touch the network.
package check

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
	"github.com/sodawithoutsparkles/uptime-risu/internal/netguard"
)

// fakePing writes an executable /bin/sh script that emits stdout and stderr
// verbatim and exits with code. It returns the script's path.
func fakePing(t *testing.T, stdout, stderr string, code int) string {
	t.Helper()

	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	if stdout != "" {
		if !strings.HasSuffix(stdout, "\n") {
			stdout += "\n"
		}
		b.WriteString("cat <<'RISU_STDOUT'\n")
		b.WriteString(stdout)
		b.WriteString("RISU_STDOUT\n")
	}
	if stderr != "" {
		if !strings.HasSuffix(stderr, "\n") {
			stderr += "\n"
		}
		b.WriteString("cat >&2 <<'RISU_STDERR'\n")
		b.WriteString(stderr)
		b.WriteString("RISU_STDERR\n")
	}
	fmt.Fprintf(&b, "exit %d\n", code)

	return writeICMPPingFile(t, b.String())
}

// writeICMPPingFile installs script as an executable file in a temp directory.
func writeICMPPingFile(t *testing.T, script string) string {
	t.Helper()

	f, err := os.CreateTemp(t.TempDir(), "ping-*")
	if err != nil {
		t.Fatalf("create fake ping: %v", err)
	}
	if _, err := f.WriteString(script); err != nil {
		f.Close()
		t.Fatalf("write fake ping: %v", err)
	}
	if err := f.Chmod(0o755); err != nil {
		f.Close()
		t.Fatalf("chmod fake ping: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close fake ping: %v", err)
	}
	return f.Name()
}

// fakePingArgv is fakePing plus an argv recording: the script writes each
// argument on its own line to argvPath before emitting stdout. It lets a test
// prove which target the checker actually passed to ping.
func fakePingArgv(t *testing.T, stdout, argvPath string) string {
	t.Helper()

	if !strings.HasSuffix(stdout, "\n") {
		stdout += "\n"
	}
	script := "#!/bin/sh\n" +
		fmt.Sprintf("printf '%%s\\n' \"$@\" > %s\n", shellQuote(argvPath)) +
		"cat <<'RISU_STDOUT'\n" + stdout + "RISU_STDOUT\n" +
		"exit 0\n"
	return writeICMPPingFile(t, script)
}

// icmpFixture reads one ping-output fixture.
func icmpFixture(t *testing.T, name string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("testdata", "icmp", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(data)
}

// checkICMPClass asserts the class and the OK invariant.
func checkICMPClass(t *testing.T, o Outcome, want model.ResultClass) {
	t.Helper()
	if o.Class != want {
		t.Fatalf("Class = %q, want %q (err %q)", o.Class, want, o.Err)
	}
	if wantOK := want == model.ResultOK; o.OK != wantOK {
		t.Fatalf("OK = %v with class %q, want %v", o.OK, want, wantOK)
	}
}

func TestICMP_OKIPUtilsRichMetadata(t *testing.T) {
	ping := fakePing(t, icmpFixture(t, "iputils.txt"), "", 0)

	o := ICMP(context.Background(), ICMPCheck{
		AllowPrivate: true,
		PingPath:     ping,
		Target:       "10.0.0.9",
		Timeout:      2 * time.Second,
		Dialect:      ICMPDialectIPUtils,
		RichMetadata: true,
	})
	checkICMPClass(t, o, model.ResultOK)
	if o.Err != "" {
		t.Errorf("Err = %q, want empty on success", o.Err)
	}
	if o.Warning != "" {
		t.Errorf("Warning = %q, want empty when metadata parsed", o.Warning)
	}

	for key, want := range map[string]float64{
		"icmp_min_ms":  10.123,
		"icmp_avg_ms":  12.456,
		"icmp_max_ms":  15.789,
		"icmp_mdev_ms": 1.234,
	} {
		got, ok := o.Metadata[key].(float64)
		if !ok {
			t.Fatalf("Metadata[%q] = %#v, want float64", key, o.Metadata[key])
		}
		if got != want {
			t.Errorf("Metadata[%q] = %v, want %v", key, got, want)
		}
	}
	if len(o.Metadata) != 4 {
		t.Errorf("Metadata = %v, want exactly the four iputils keys", o.Metadata)
	}
	// The latency is the ping-reported average.
	if want := 12456 * time.Microsecond; o.Latency != want {
		t.Errorf("Latency = %s, want %s (parsed average RTT)", o.Latency, want)
	}
}

func TestICMP_OKBusyBoxRichMetadata(t *testing.T) {
	ping := fakePing(t, icmpFixture(t, "busybox.txt"), "", 0)

	o := ICMP(context.Background(), ICMPCheck{
		AllowPrivate: true,
		PingPath:     ping,
		Target:       "10.0.0.9",
		Timeout:      2 * time.Second,
		Dialect:      ICMPDialectBusyBox,
		RichMetadata: true,
	})
	checkICMPClass(t, o, model.ResultOK)
	if o.Warning != "" {
		t.Errorf("Warning = %q, want empty when metadata parsed", o.Warning)
	}
	if _, ok := o.Metadata["icmp_mdev_ms"]; ok {
		t.Errorf("Metadata = %v: busybox has no mdev", o.Metadata)
	}
	for key, want := range map[string]float64{
		"icmp_min_ms": 10.123,
		"icmp_avg_ms": 12.456,
		"icmp_max_ms": 15.789,
	} {
		got, ok := o.Metadata[key].(float64)
		if !ok || got != want {
			t.Errorf("Metadata[%q] = %#v, want %v", key, o.Metadata[key], want)
		}
	}
	if want := 12456 * time.Microsecond; o.Latency != want {
		t.Errorf("Latency = %s, want %s (parsed average RTT)", o.Latency, want)
	}
}

func TestICMP_NoMetadataRequest(t *testing.T) {
	ping := fakePing(t, icmpFixture(t, "iputils.txt"), "", 0)

	o := ICMP(context.Background(), ICMPCheck{
		AllowPrivate: true,
		PingPath:     ping,
		Target:       "10.0.0.9",
		Timeout:      2 * time.Second,
		Dialect:      ICMPDialectIPUtils,
	})
	checkICMPClass(t, o, model.ResultOK)
	if len(o.Metadata) != 0 {
		t.Errorf("Metadata = %v, want empty when RichMetadata is false", o.Metadata)
	}
	if o.Warning != "" {
		t.Errorf("Warning = %q, want empty when no extraction was requested", o.Warning)
	}
	if o.Latency <= 0 {
		t.Errorf("Latency = %s, want the wall duration > 0", o.Latency)
	}
}

// TestICMP_StderrDecides classifies two invocations with the SAME non-zero exit
// code differently, which is invariant 11: stderr decides, not the exit code.
func TestICMP_StderrDecides(t *testing.T) {
	const code = 1

	hostile := fakePing(t, "", "ping: socket: Operation not permitted\n", code)
	silent := fakePing(t, "", "4 packets transmitted, 0 packets received, 100% packet loss\n", code)
	noReplies := fakePing(t, "", "0 packets received\n", code)

	t.Run("permission diagnostic is config_error", func(t *testing.T) {
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: hostile, Target: "10.0.0.9", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultConfigError)
		if !strings.Contains(o.Err, "Operation not permitted") {
			t.Errorf("Err = %q, want the captured stderr preserved", o.Err)
		}
	})

	t.Run("packet loss is unreachable", func(t *testing.T) {
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: silent, Target: "10.0.0.9", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultUnreachable)
		if !strings.Contains(o.Err, "100% packet loss") {
			t.Errorf("Err = %q, want the packet-loss summary preserved", o.Err)
		}
	})

	t.Run("zero packets received is unreachable", func(t *testing.T) {
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: noReplies, Target: "10.0.0.9", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultUnreachable)
	})

	t.Run("unexplained non-zero is unreachable", func(t *testing.T) {
		other := fakePing(t, "", "something odd happened\n", code)
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: other, Target: "10.0.0.9", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultUnreachable)
	})

	// A hostname that merely contains a config-fault-looking word must not be
	// reclassified: the tokens are unambiguous phrases, never bare words. The
	// target is numeric because the checker never hands a name to ping; the
	// classification is still read from stderr.
	t.Run("unknown host named socket is unreachable", func(t *testing.T) {
		ping := fakePing(t, "", "ping: unknown host socket.example.com\n", code)
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: ping, Target: "10.0.0.9", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultUnreachable)
		if !strings.Contains(o.Err, "socket.example.com") {
			t.Errorf("Err = %q, want the resolvable diagnostic preserved", o.Err)
		}
	})

	t.Run("unknown host not found is unreachable", func(t *testing.T) {
		ping := fakePing(t, "", "ping: unknown host not found\n", code)
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: ping, Target: "10.0.0.9", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultUnreachable)
	})

	t.Run("socket permission diagnostic stays config_error", func(t *testing.T) {
		ping := fakePing(t, "", "ping: socket: Operation not permitted\n", code)
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: ping, Target: "10.0.0.9", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultConfigError)
	})

	t.Run("permission denied is config_error", func(t *testing.T) {
		ping := fakePing(t, "", "ping: permission denied\n", code)
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: ping, Target: "10.0.0.9", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultConfigError)
		if !strings.Contains(o.Err, "permission denied") {
			t.Errorf("Err = %q, want the captured stderr preserved", o.Err)
		}
	})
}

func TestICMP_MissingPing(t *testing.T) {
	t.Run("explicit path does not exist", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "ping")
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: missing, Target: "10.0.0.9", Timeout: time.Second})
		checkICMPClass(t, o, model.ResultConfigError)
		if o.Err == "" {
			t.Error("Err is empty, want the start diagnostic")
		}
	})

	t.Run("ping absent from PATH", func(t *testing.T) {
		// An empty PATH makes the LookPath branch deterministic.
		t.Setenv("PATH", t.TempDir())
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, Target: "10.0.0.9", Timeout: time.Second})
		checkICMPClass(t, o, model.ResultConfigError)
		if want := `executable file not found in $PATH`; !strings.Contains(o.Err, want) {
			t.Errorf("Err = %q, want it to contain %q", o.Err, want)
		}
	})
}

func TestICMP_InvalidConfig(t *testing.T) {
	tests := []struct {
		name string
		c    ICMPCheck
	}{
		{"empty target", ICMPCheck{Target: "  ", Timeout: time.Second}},
		{"negative count", ICMPCheck{Target: "10.0.0.9", Count: -1, Timeout: time.Second}},
		{"negative timeout", ICMPCheck{Target: "10.0.0.9", Timeout: -time.Second}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := ICMP(context.Background(), tt.c)
			checkICMPClass(t, o, model.ResultConfigError)
			if o.Err == "" {
				t.Error("Err is empty, want a diagnostic")
			}
		})
	}
}

func TestICMP_DefaultCountInArgv(t *testing.T) {
	ping := writeICMPPingFile(t, `#!/bin/sh
if [ "$1" = "-c" ] && [ "$2" = "4" ] && [ "$3" = "10.0.0.9" ]; then
  echo '64 bytes from 10.0.0.9: icmp_seq=1 ttl=64 time=2.000 ms'
  echo 'rtt min/avg/max/mdev = 1.000/2.000/3.000/0.500 ms'
  exit 0
fi
echo "unexpected argv: $*" >&2
exit 9
`)

	o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: ping, Target: "10.0.0.9", Timeout: 2 * time.Second})
	checkICMPClass(t, o, model.ResultOK)
	if DefaultICMPCount != 4 {
		t.Errorf("DefaultICMPCount = %d, want 4", DefaultICMPCount)
	}
}

// TestICMP_ZeroExitWithoutReplyEvidence covers §5.2 ("Exit 0, plus parsed reply
// lines") and §5.4.3: a zero exit that carries no reply line and no positive
// received count is a monitor fault, never a silent UP.
func TestICMP_ZeroExitWithoutReplyEvidence(t *testing.T) {
	tests := []struct {
		name   string
		stdout string
	}{
		{"empty output", ""},
		{"unrelated output", "PING sent, awaiting a reply\n"},
		{"zero received count", "4 packets transmitted, 0 packets received, 100% packet loss\n"},
		{"no bytes from is prose", "no bytes from 10.0.0.9\n"},
		{"bare zero received count", "0 packets received\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ping := fakePing(t, tt.stdout, "", 0)
			o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: ping, Target: "10.0.0.9", Timeout: 2 * time.Second})
			checkICMPClass(t, o, model.ResultInternalError)
			if o.Err == "" {
				t.Error("Err is empty, want a bounded diagnostic")
			}
			if !strings.Contains(o.Err, "no reply line") {
				t.Errorf("Err = %q, want it to name the missing reply evidence", o.Err)
			}
		})
	}
}

// TestICMP_ReplyEvidenceForms pins the two evidence shapes §5.2 accepts: a
// reply line from either dialect, and a positive received count.
func TestICMP_ReplyEvidenceForms(t *testing.T) {
	// iputils-style reply line, with no summary at all.
	replyOnly := fakePing(t, "64 bytes from 127.0.0.1: icmp_seq=1 ttl=64 time=0.1 ms\n", "", 0)

	t.Run("reply line is evidence", func(t *testing.T) {
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: replyOnly, Target: "127.0.0.1", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultOK)
	})

	t.Run("indented reply line is evidence", func(t *testing.T) {
		ping := fakePing(t, " 64 bytes from 1.2.3.4: icmp_seq=1 ttl=64 time=0.1 ms\n", "", 0)
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: ping, Target: "1.2.3.4", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultOK)
	})

	t.Run("positive received count is evidence", func(t *testing.T) {
		ping := fakePing(t, "3 packets transmitted, 3 packets received, 0% packet loss\n", "", 0)
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: ping, Target: "127.0.0.1", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultOK)
	})

	t.Run("bare positive received count is evidence", func(t *testing.T) {
		ping := fakePing(t, "1 received\n", "", 0)
		o := ICMP(context.Background(), ICMPCheck{AllowPrivate: true, PingPath: ping, Target: "127.0.0.1", Timeout: 2 * time.Second})
		checkICMPClass(t, o, model.ResultOK)
	})
}

func TestICMP_Timeout(t *testing.T) {
	// exec replaces the shell with sleep, so the process the daemon kills is the
	// one holding the pipes; the script cannot leak a child and hang the test.
	ping := writeICMPPingFile(t, "#!/bin/sh\nexec sleep 5\n")

	start := time.Now()
	o := ICMP(context.Background(), ICMPCheck{
		AllowPrivate: true,
		PingPath:     ping,
		Target:       "10.0.0.9",
		Timeout:      100 * time.Millisecond,
	})
	elapsed := time.Since(start)

	checkICMPClass(t, o, model.ResultTimeout)
	if elapsed > 3*time.Second {
		t.Errorf("ICMP took %s, want it bounded near the 100ms timeout", elapsed)
	}
}

func TestICMP_CancelledContext(t *testing.T) {
	ping := fakePing(t, icmpFixture(t, "iputils.txt"), "", 0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	o := ICMP(ctx, ICMPCheck{AllowPrivate: true, PingPath: ping, Target: "10.0.0.9", Timeout: time.Second})
	checkICMPClass(t, o, model.ResultTimeout)
}

func TestICMP_UnparsableMetadataKeepsOutcome(t *testing.T) {
	tests := []struct {
		name    string
		stdout  string
		dialect string
	}{
		{"unparsable output", "PING ok\n64 bytes from 10.0.0.9: icmp_seq=1 ttl=64 time=1.000 ms\nbut no summary here\n", ICMPDialectIPUtils},
		{"unknown dialect", icmpFixture(t, "iputils.txt"), ""},
		{"other dialect", icmpFixture(t, "iputils.txt"), ICMPDialectBusyBox},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ping := fakePing(t, tt.stdout, "", 0)
			o := ICMP(context.Background(), ICMPCheck{
				AllowPrivate: true,
				PingPath:     ping,
				Target:       "10.0.0.9",
				Timeout:      2 * time.Second,
				Dialect:      tt.dialect,
				RichMetadata: true,
			})
			checkICMPClass(t, o, model.ResultOK)
			if o.Warning != WarningICMPUnknownPingDialect {
				t.Errorf("Warning = %q, want %q", o.Warning, WarningICMPUnknownPingDialect)
			}
			if len(o.Metadata) != 0 {
				t.Errorf("Metadata = %v, want empty when extraction fails", o.Metadata)
			}
			if o.Latency <= 0 {
				t.Errorf("Latency = %s, want the wall duration", o.Latency)
			}
		})
	}
}

// TestICMP_TargetPinnedToNumericAddress proves ping is handed the address the
// policy validated, not a name it would re-resolve.
func TestICMP_TargetPinnedToNumericAddress(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath:     ping,
		Target:       "localhost",
		Timeout:      time.Second,
		Dialect:      ICMPDialectIPUtils,
		AllowPrivate: true,
	})
	checkICMPClass(t, o, model.ResultOK)

	want, err := netguard.Pin(context.Background(), "localhost", true, nil)
	if err != nil {
		t.Fatalf("Pin(localhost): %v", err)
	}
	got := readArgv(t, argvPath)
	if len(got) == 0 || got[len(got)-1] != want {
		t.Errorf("ping argv = %q, want the last element %q (the pinned address)", got, want)
	}
}

// TestICMP_PrivateLiteralPassesThroughUnchanged: an allowed literal is already
// numeric, so ping receives it byte for byte.
func TestICMP_PrivateLiteralPassesThroughUnchanged(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath:     ping,
		Target:       "10.0.0.9",
		Timeout:      time.Second,
		Dialect:      ICMPDialectIPUtils,
		AllowPrivate: true,
	})
	checkICMPClass(t, o, model.ResultOK)

	got := readArgv(t, argvPath)
	if len(got) == 0 || got[len(got)-1] != "10.0.0.9" {
		t.Errorf("ping argv = %q, want the last element 10.0.0.9", got)
	}
}

// TestICMP_PrivateTargetBlocked pins the policy for ICMP: the target is checked
// before ping is invoked, and a blocked target is a configuration fault.
func TestICMP_PrivateTargetBlocked(t *testing.T) {
	ping := fakePing(t, icmpFixture(t, "iputils.txt"), "", 0)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath:     ping,
		Target:       "10.0.0.9",
		Timeout:      time.Second,
		Dialect:      ICMPDialectIPUtils,
		AllowPrivate: false,
	})
	checkICMPClass(t, o, model.ResultConfigError)
	if !strings.Contains(o.Err, "blocked private address") {
		t.Errorf("Err = %q, want it to contain %q", o.Err, "blocked private address")
	}
}

// TestICMP_PrivateTargetAllowed proves the opt-in runs the fake ping.
func TestICMP_PrivateTargetAllowed(t *testing.T) {
	ping := fakePing(t, icmpFixture(t, "iputils.txt"), "", 0)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath:     ping,
		Target:       "10.0.0.9",
		Timeout:      time.Second,
		Dialect:      ICMPDialectIPUtils,
		AllowPrivate: true,
	})
	checkICMPClass(t, o, model.ResultOK)
	if o.Err != "" {
		t.Errorf("Err = %q, want empty when allow_private is true", o.Err)
	}
}

// requireNoInvocation fails when the fake external tool recorded an invocation,
// i.e. when it ran at all. Unlike readArgv it treats a missing argv file as the
// expected state rather than an error.
func requireNoInvocation(t *testing.T, argvPath string) {
	t.Helper()

	if _, err := os.Stat(argvPath); err == nil {
		t.Fatalf("external tool ran; argv = %q, want no invocation", readArgv(t, argvPath))
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat recorded argv: %v", err)
	}
}

// TestICMP_UnresolvableTargetIsNotInvoked: a name the resolver rejects is
// `unreachable` and ping is never started. Passing the name on would let ping
// resolve it with libc semantics, bypassing the address policy. An over-long
// name is rejected by the resolver before any network access, so the test stays
// hermetic.
func TestICMP_UnresolvableTargetIsNotInvoked(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath: ping,
		Target:   strings.Repeat("a", 300),
		Timeout:  testTimeout,
	})
	checkICMPClass(t, o, model.ResultUnreachable)
	requireNoInvocation(t, argvPath)
	if !strings.Contains(o.Err, "resolution failed") {
		t.Errorf("Err = %q, want a resolution diagnostic", o.Err)
	}
}

// TestICMP_UnresolvableTargetIsNotInvokedWhenAllowed: allow_private changes the
// policy verdict, not the pinning rule, so an unresolvable name is still never
// handed to ping.
func TestICMP_UnresolvableTargetIsNotInvokedWhenAllowed(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath:     ping,
		Target:       strings.Repeat("a", 300),
		Timeout:      testTimeout,
		AllowPrivate: true,
	})
	checkICMPClass(t, o, model.ResultUnreachable)
	requireNoInvocation(t, argvPath)
}

// TestICMP_DecimalLoopbackSpellingIsNotPinged is the regression for the
// reported vector: "2130706433" is 127.0.0.1 to libc but a name to the Go
// resolver. Whether the host resolver maps the spelling is environment
// dependent, so only the invariant is asserted: the check fails closed and ping
// never receives the spelling.
func TestICMP_DecimalLoopbackSpellingIsNotPinged(t *testing.T) {
	argvPath := filepath.Join(t.TempDir(), "argv")
	ping := fakePingArgv(t, icmpFixture(t, "iputils.txt"), argvPath)

	o := ICMP(context.Background(), ICMPCheck{
		PingPath:     ping,
		Target:       "2130706433",
		Timeout:      testTimeout,
		AllowPrivate: false,
	})
	if o.OK {
		t.Fatalf("Class = %q, want a failing class", o.Class)
	}
	if o.Class != model.ResultConfigError && o.Class != model.ResultUnreachable {
		t.Fatalf("Class = %q, want %q or %q (err %q)",
			o.Class, model.ResultConfigError, model.ResultUnreachable, o.Err)
	}
	requireNoInvocation(t, argvPath)
}

// fakePingEnvProbe is fakePing with an environment report: the script records
// whether RISU_CHECK_ENV_MARKER reached it in reportPath, then emits stdout and
// exits with code. The report path is passed through the script instead of the
// environment, which is itself under test.
func fakePingEnvProbe(t *testing.T, stdout string, code int, reportPath string) string {
	t.Helper()

	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	fmt.Fprintf(&b,
		"if [ -n \"${RISU_CHECK_ENV_MARKER+x}\" ]; then printf '%%s' \"$RISU_CHECK_ENV_MARKER\" > %s; else printf 'unset' > %s; fi\n",
		shellQuote(reportPath), shellQuote(reportPath))
	if stdout != "" {
		if !strings.HasSuffix(stdout, "\n") {
			stdout += "\n"
		}
		b.WriteString("cat <<'RISU_STDOUT'\n")
		b.WriteString(stdout)
		b.WriteString("RISU_STDOUT\n")
	}
	fmt.Fprintf(&b, "exit %d\n", code)

	return writeICMPPingFile(t, b.String())
}

// TestICMP_PingEnvironmentIsAllowlisted pins the child environment: a variable
// the daemon sets but the §5.3 allowlist omits must never reach ping. The stub
// records what it saw and still emits a reply line, so the check must pass.
func TestICMP_PingEnvironmentIsAllowlisted(t *testing.T) {
	t.Setenv("RISU_CHECK_ENV_MARKER", "test-marker-value")

	reportPath := filepath.Join(t.TempDir(), "env-report")
	ping := fakePingEnvProbe(t, icmpFixture(t, "iputils.txt"), 0, reportPath)

	o := ICMP(context.Background(), ICMPCheck{
		AllowPrivate: true,
		PingPath:     ping,
		Target:       "10.0.0.9",
		Timeout:      testTimeout,
	})
	checkICMPClass(t, o, model.ResultOK)

	report, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read env report: %v", err)
	}
	if got := string(report); got != "unset" {
		t.Errorf("ping saw RISU_CHECK_ENV_MARKER = %q, want it stripped by the allowlist", got)
	}
}
