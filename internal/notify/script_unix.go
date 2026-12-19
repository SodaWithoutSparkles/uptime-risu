//go:build unix

package notify

import (
	"os/exec"
	"syscall"
)

// configureProcessGroup starts the child in its own process group so a
// timeout can terminate the script together with any grandchildren it spawned.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup sends SIGKILL to the child's whole process group. The
// caller follows with Wait, which reaps the direct child.
func killProcessGroup(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}
