//go:build !unix

package check

import (
	"os"
	"os/exec"
)

// configureProcessGroup is a no-op on platforms without unix process groups.
func configureProcessGroup(*exec.Cmd) {}

// killProcessGroup kills only the direct child. Grandchildren may survive on
// platforms without process groups; this is the portable fallback.
func killProcessGroup(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// waitSignal is not meaningful on platforms that report termination as an
// exit code rather than a signal.
func waitSignal(error) (string, bool) {
	return "", false
}
