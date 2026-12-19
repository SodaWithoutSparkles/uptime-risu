//go:build !unix

package notify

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
