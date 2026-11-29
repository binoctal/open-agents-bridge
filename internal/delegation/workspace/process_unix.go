//go:build !windows

package workspace

import (
	"errors"
	"os/exec"
	"syscall"
)

// setProcessGroup starts the command in a process group of its own, so that
// a timeout can take down the whole tool chain and not only the shell.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup kills that group. "No such process" only means the group
// is gone already.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		_ = cmd.Process.Kill()
	}
}
