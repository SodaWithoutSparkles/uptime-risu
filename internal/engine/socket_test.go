package engine

import (
	"fmt"
	"net"
	"path/filepath"
	"testing"

	"github.com/sodawithoutsparkles/uptime-risu/internal/model"
)

// TestTCPMonitorUnixSocketIsUp drives a socket-mode tcp monitor through the
// engine: the check dials the socket, the connection completes, and the monitor
// becomes UP. The listener accepts in a loop so more than one interval can run.
func TestTCPMonitorUnixSocketIsUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	h := newHarness(t, fmt.Sprintf(`
risu:
  name: socket-test

defaults:
  interval: 30s
  timeout: 5s

monitors:
  - id: app
    type: tcp
    socket: %s
`, path))

	h.waitFor("the socket-mode tcp monitor to report UP", func() bool {
		return h.monitorState("app") == model.StateUp
	})
	if got := h.resultCount(); got != 1 {
		t.Errorf("results = %d, want 1", got)
	}
}
