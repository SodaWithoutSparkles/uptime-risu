// Unit tests for the TCP checker.
//
// Every expectation is a transcription of docs/development/spec.md §5.2 (a successful
// connection is healthy; no further assertions are defined), §5.4.3 (execution
// errors are DOWN; result_class is a diagnostic) and §3.1 (deadlines are
// always enforced), matching the Phase 2 scope in §16.
package check

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// tcpAddr splits a listener's address into the host and port TCPCheck wants.
func tcpAddr(t *testing.T, ln net.Listener) (string, int) {
	t.Helper()
	host, portText, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split listener address %q: %v", ln.Addr(), err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("parse listener port %q: %v", portText, err)
	}
	return host, port
}

// acceptOne accepts a single connection, closes it and reports the acceptance.
func acceptOne(t *testing.T, ln net.Listener) <-chan struct{} {
	t.Helper()
	accepted := make(chan struct{}, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		conn.Close()
		accepted <- struct{}{}
	}()
	return accepted
}

func TestTCP_AcceptedConnectionIsOK(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	accepted := acceptOne(t, ln)
	host, port := tcpAddr(t, ln)

	o := TCP(context.Background(), TCPCheck{AllowPrivate: true, Target: host, Port: port, Timeout: testTimeout})
	checkClass(t, o, model.ResultOK)
	if o.Err != "" {
		t.Errorf("Err = %q, want empty on success", o.Err)
	}
	if o.Latency <= 0 {
		t.Errorf("Latency = %s, want > 0", o.Latency)
	}

	// The connection must actually have reached the listener.
	select {
	case <-accepted:
	case <-time.After(testTimeout):
		t.Fatal("listener never accepted a connection")
	}
}

func TestTCP_ConnectionRefusedIsUnreachable(t *testing.T) {
	// Reserve and release a port so nothing is listening on it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	host, port := tcpAddr(t, ln)
	ln.Close()

	o := TCP(context.Background(), TCPCheck{AllowPrivate: true, Target: host, Port: port, Timeout: testTimeout})
	checkClass(t, o, model.ResultUnreachable)
	if o.Err == "" {
		t.Error("Err is empty; an unreachable target must explain itself")
	}
}

func TestTCP_Timeout(t *testing.T) {
	// The listener stays open but never accepts. A handshake may still complete
	// in the kernel's accept backlog, so availability is deliberately not what
	// this test relies on: it pins enforcement of the deadline, which must fire
	// before a connection can be established.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	host, port := tcpAddr(t, ln)

	t.Run("dial timeout", func(t *testing.T) {
		start := time.Now()
		o := TCP(context.Background(), TCPCheck{
			AllowPrivate: true,
			Target:       host,
			Port:         port,
			Timeout:      time.Nanosecond,
		})
		elapsed := time.Since(start)
		checkClass(t, o, model.ResultTimeout)
		if elapsed > testTimeout {
			t.Fatalf("check took %s; a timeout must return promptly", elapsed)
		}
	})

	t.Run("caller deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		start := time.Now()
		o := TCP(ctx, TCPCheck{AllowPrivate: true, Target: host, Port: port, Timeout: 5 * time.Second})
		elapsed := time.Since(start)
		checkClass(t, o, model.ResultTimeout)
		if elapsed > testTimeout {
			t.Fatalf("check took %s; the earlier context deadline must be honoured", elapsed)
		}
	})
}

// TestTCP_DNSFailureIsUnreachable is environment-dependent: a resolver that
// hangs produces a timeout rather than an answer, in which case the subtest is
// skipped. The mandatory refused case above is hermetic.
func TestTCP_DNSFailureIsUnreachable(t *testing.T) {
	const resolverBudget = 500 * time.Millisecond
	o := TCP(context.Background(), TCPCheck{
		Target:  "does-not-exist.invalid",
		Port:    9,
		Timeout: resolverBudget,
	})
	if o.Class == model.ResultTimeout {
		t.Skipf("resolver did not answer within %s: %s", resolverBudget, o.Err)
	}
	checkClass(t, o, model.ResultUnreachable)
}

func TestTCP_ConfigError(t *testing.T) {
	cases := []struct {
		name string
		c    TCPCheck
	}{
		{"empty target", TCPCheck{Target: "", Port: 80, Timeout: testTimeout}},
		{"blank target", TCPCheck{Target: "   ", Port: 80, Timeout: testTimeout}},
		{"whitespace in target", TCPCheck{Target: "127.0.0.1 x", Port: 80, Timeout: testTimeout}},
		{"host and port mixed", TCPCheck{Target: "example.com:80", Port: 80, Timeout: testTimeout}},
		{"unbalanced bracket", TCPCheck{Target: "[::1", Port: 80, Timeout: testTimeout}},
		{"port zero", TCPCheck{Target: "127.0.0.1", Port: 0, Timeout: testTimeout}},
		{"negative port", TCPCheck{Target: "127.0.0.1", Port: -1, Timeout: testTimeout}},
		{"port too large", TCPCheck{Target: "127.0.0.1", Port: 65536, Timeout: testTimeout}},
		{"negative timeout", TCPCheck{Target: "127.0.0.1", Port: 80, Timeout: -time.Second}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := TCP(context.Background(), tc.c)
			checkClass(t, o, model.ResultConfigError)
			if o.Err == "" {
				t.Error("Err is empty; a config error must explain itself")
			}
			if o.Latency != 0 {
				t.Errorf("Latency = %s, want 0 when no connection was attempted", o.Latency)
			}
		})
	}
}

func TestTCP_UnixSocketAcceptedConnectionIsOK(t *testing.T) {
	path := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	accepted := acceptOne(t, ln)

	o := TCP(context.Background(), TCPCheck{AllowPrivate: true, Socket: path, Timeout: testTimeout})
	checkClass(t, o, model.ResultOK)
	if o.Err != "" {
		t.Errorf("Err = %q, want empty on success", o.Err)
	}
	if o.Latency <= 0 {
		t.Errorf("Latency = %s, want > 0", o.Latency)
	}

	select {
	case <-accepted:
	case <-time.After(testTimeout):
		t.Fatal("unix listener never accepted a connection")
	}
}

func TestTCP_UnixSocketMissingIsUnreachable(t *testing.T) {
	o := TCP(context.Background(), TCPCheck{
		AllowPrivate: true,
		Socket:       filepath.Join(t.TempDir(), "absent.sock"),
		Timeout:      testTimeout,
	})
	checkClass(t, o, model.ResultUnreachable)
	if o.Err == "" {
		t.Error("Err is empty; an unreachable socket must explain itself")
	}
}

// TestTCP_UnixSocketRegularFileIsUnreachable pins the classification of a path
// that exists but is not a socket. Linux answers ECONNREFUSED, which is a
// reachability fault, and the checker must not turn it into a config_error: the
// path is valid and the operator can create the socket there.
func TestTCP_UnixSocketRegularFileIsUnreachable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-socket")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatalf("write regular file: %v", err)
	}

	o := TCP(context.Background(), TCPCheck{AllowPrivate: true, Socket: path, Timeout: testTimeout})
	checkClass(t, o, model.ResultUnreachable)
	if o.Err == "" {
		t.Error("Err is empty; a failed dial must explain itself")
	}
}

// TestTCP_UnixSocketPermissionIsConfigError pins the split between a missing
// socket (unreachable) and one the daemon may not dial (config_error). Root
// bypasses the permission check, so the test is skipped there.
func TestTCP_UnixSocketPermissionIsConfigError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses unix socket permission checks")
	}
	path := filepath.Join(t.TempDir(), "private.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatalf("chmod socket: %v", err)
	}

	o := TCP(context.Background(), TCPCheck{AllowPrivate: true, Socket: path, Timeout: testTimeout})
	checkClass(t, o, model.ResultConfigError)
	if o.Err == "" {
		t.Error("Err is empty; a permission fault must explain itself")
	}
}

// TestTCP_UnixSocketSymlinkLoopIsConfigError pins an unusable path: a symlink
// that points to itself can never resolve, so the classification is a
// configuration fault rather than a reachability failure.
func TestTCP_UnixSocketSymlinkLoopIsConfigError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "loop.sock")
	if err := os.Symlink(path, path); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	o := TCP(context.Background(), TCPCheck{AllowPrivate: true, Socket: path, Timeout: testTimeout})
	checkClass(t, o, model.ResultConfigError)
	if o.Err == "" {
		t.Error("Err is empty; a symlink loop must explain itself")
	}
}

func TestTCP_UnixSocketConfigError(t *testing.T) {
	long := filepath.Join(t.TempDir(), strings.Repeat("a", maxUnixSocketPath))
	cases := []struct {
		name string
		c    TCPCheck
	}{
		{"empty socket with no target", TCPCheck{Socket: "", Timeout: testTimeout}},
		{"socket and target", TCPCheck{Socket: "/run/x.sock", Target: "127.0.0.1", Timeout: testTimeout}},
		{"socket and port", TCPCheck{Socket: "/run/x.sock", Port: 80, Timeout: testTimeout}},
		{"relative path", TCPCheck{Socket: "run/x.sock", Timeout: testTimeout}},
		{"abstract socket", TCPCheck{Socket: "@risu", Timeout: testTimeout}},
		{"whitespace in path", TCPCheck{Socket: "/run/ri su.sock", Timeout: testTimeout}},
		{"NUL in path", TCPCheck{Socket: "/run/x\x00.sock", Timeout: testTimeout}},
		{"path too long", TCPCheck{Socket: long, Timeout: testTimeout}},
		{"negative timeout", TCPCheck{Socket: "/run/x.sock", Timeout: -time.Second}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := TCP(context.Background(), tc.c)
			checkClass(t, o, model.ResultConfigError)
			if o.Err == "" {
				t.Error("Err is empty; a config error must explain itself")
			}
			if o.Latency != 0 {
				t.Errorf("Latency = %s, want 0 when no connection was attempted", o.Latency)
			}
		})
	}
}

func TestTCP_UnixSocketCallerDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	o := TCP(ctx, TCPCheck{AllowPrivate: true, Socket: path, Timeout: 5 * time.Second})
	checkClass(t, o, model.ResultTimeout)
}

func TestTCP_Concurrent(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var joins sync.WaitGroup
	joins.Add(1)
	go func() {
		defer joins.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	host, port := tcpAddr(t, ln)

	const n = 32
	var failures atomic.Int32
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if o := TCP(context.Background(), TCPCheck{AllowPrivate: true, Target: host, Port: port, Timeout: testTimeout}); o.Class != model.ResultOK {
				failures.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := failures.Load(); got != 0 {
		t.Fatalf("%d of %d concurrent checks failed", got, n)
	}
	ln.Close()
	joins.Wait()
}

// TestTCP_PrivateTargetBlocked pins the private-address policy at the TCP
// checker boundary: a loopback listener with allow_private false is a
// configuration fault, not a reachability result.
func TestTCP_PrivateTargetBlocked(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	host, port := tcpAddr(t, ln)
	o := TCP(context.Background(), TCPCheck{
		Target:       host,
		Port:         port,
		Timeout:      testTimeout,
		AllowPrivate: false,
	})
	checkClass(t, o, model.ResultConfigError)
	if !strings.Contains(o.Err, "blocked private address") {
		t.Errorf("Err = %q, want it to contain %q", o.Err, "blocked private address")
	}
}

// TestTCP_PrivateTargetAllowed proves the opt-in restores the connection.
func TestTCP_PrivateTargetAllowed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	accepted := acceptOne(t, ln)
	host, port := tcpAddr(t, ln)

	o := TCP(context.Background(), TCPCheck{
		Target:       host,
		Port:         port,
		Timeout:      testTimeout,
		AllowPrivate: true,
	})
	checkClass(t, o, model.ResultOK)

	select {
	case <-accepted:
	case <-time.After(testTimeout):
		t.Fatal("listener never accepted a connection with allow_private true")
	}
}
